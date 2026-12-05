package graphcache

import (
	"context"
	"errors"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

// prepareOrdinaryStoredEdgeAppendLocked plans omitted buckets on the same
// cut that certifies their original headers. The ordinary WAL keeps only
// its request's changes and the ordered fold, even for a large base bucket.
func (c *GraphCache[S, T]) prepareOrdinaryStoredEdgeAppendLocked(
	ctx context.Context, items []EdgeItem[S], ts hlc.Timestamp, now time.Time, owner *AppliedEdgeRemovals[S], outcomes EdgeAddOutcomes,
	prepareEndpoints func(*graphstore.ReadView) error,
) ([]bool, error) {
	keys := make([]EdgeKey[S], 0, len(items))
	for _, item := range items {
		keys = append(keys, EdgeKey[S]{Tail: item.Tail, Head: item.Head})
	}
	var handled []bool
	err := c.withAppliedEdgeWriteCutLocked(ctx, func(view *graphstore.ReadView) error {
		if prepareEndpoints != nil {
			if err := prepareEndpoints(view); err != nil {
				return err
			}
		}
		if err := c.captureAppliedEdgeCausalEditsLocked(ctx, view, keys, owner, &now, true); err != nil {
			return err
		}
		var inputs []EdgeItem[S]
		var positions []int
		for i, key := range keys {
			if owner.causal[key].promoted {
				inputs = append(inputs, items[i])
				positions = append(positions, i)
			}
		}
		if len(inputs) == 0 {
			return nil
		}
		// The stored Source planner also checks implicit endpoint liveness
		// on this cut. These already existing buckets own no Vertex rows.
		staged := stagedEdgeAdd[S, T]{cache: c}
		if err := staged.planStoredEdgeAppend(ctx, inputs, ts, now, nil, view, nil, false); err != nil {
			return err
		}
		appendPlan := staged.storedAppend
		if appendPlan == nil {
			return errStoredEdgeAddNeedsOwner
		}
		handled = make([]bool, len(items))
		accepted := make(map[EdgeKey[S]]struct{}, len(appendPlan.unprojected))
		for i, position := range positions {
			result := staged.results[i]
			handled[position] = true
			outcomes[position] = result
			if result.Accepted {
				accepted[keys[position]] = struct{}{}
			}
		}
		for key, edit := range owner.causal {
			if !edit.promoted {
				continue
			}
			if _, found := accepted[key]; !found {
				edit.promoted, edit.settleProjection, edit.projectedBucket = false, false, nil
				owner.causal[key] = edit
			}
		}
		for _, appendBucket := range appendPlan.buckets {
			key := appendBucket.plan.key
			edit := owner.causal[key]
			if !edit.promoted {
				continue
			}
			edit.projectedBucket = c.prepareOrdinaryAppendBucket(appendPlan, appendBucket)
			owner.causal[key] = edit
		}
		return ctx.Err()
	})
	return handled, err
}

func (c *GraphCache[S, T]) prepareOrdinaryAppendBucket(plan *storedEdgeAppend[S], appendBucket *storedEdgeAppendBucket[S]) *weight {
	bucket := appendBucket.plan.after
	bucket.changes = make(sourceChanges, len(appendBucket.sources))
	for _, row := range appendBucket.sources {
		bucket.changes[row.ID] = sourceChange{source: row.Source}
	}
	bucket.reader = &pendingStoredEdgeReader[S, T]{
		base:       &storedEdgeReader[S, T]{store: c.storage, key: graphstore.EdgeKey[S](appendBucket.plan.key)},
		generation: plan.generation, lineage: plan.lineage, revision: plan.revision,
		header: appendBucket.header, appliedAt: plan.appliedAt, sources: appendBucket.sources, pruneExpired: appendBucket.pruneExpired,
		created:      appendBucket.create,
		ordinaryEdit: &ordinaryStoredAppendEdit{changes: bucket.changes},
	}
	return bucket
}

func (s *stagedEdgeAdd[S, T]) planOrdinaryAppendRepair(ctx context.Context, items []EdgeItem[S], endpoints []S, stamp hlc.Timestamp, now time.Time) (err error) {
	c := s.cache
	if !c.usesSettledUnprojectedEdgeHeadersLocked() || c.storage.receiptVertexHeaders || !c.appliedEdgeTombstoneWitness().Certified() {
		return nil
	}
	for _, item := range items {
		key := EdgeKey[S]{Tail: item.Tail, Head: item.Head}
		if item.NoEndpointCreation || c.appliedEdgeHeaderLocked(key, c.edges.bucket(key.Tail, key.Head)).kind != appliedEdgeUnprojected {
			return nil
		}
	}
	view, err := c.storage.read()
	if err != nil {
		return c.storage.fence(err)
	}
	defer func() {
		if closeErr := view.Close(); closeErr != nil {
			err = errors.Join(err, c.storage.fence(closeErr))
		}
	}()
	before := make(map[S]storedVertexBefore, len(endpoints))
	for _, key := range endpoints {
		if err := ctx.Err(); err != nil {
			return err
		}
		meta, present, err := c.storage.rows.GetVertexMetadata(view.Snapshot, view.Generation, key)
		if err != nil {
			return c.storage.fence(err)
		}
		if present && !cache.IsLiveAt(meta.Expiration, now) || !present && c.appliedVertexSlotLocked(key).kind != appliedVertexMissing {
			return nil
		}
		before[key] = storedVertexBefore{meta: meta, present: present}
	}
	if err := s.planStoredEdgeAppend(ctx, items, stamp, now, nil, view, before, false); err != nil {
		return err
	}
	plan := s.storedAppend
	if plan == nil || len(plan.buckets) == 0 || len(plan.unprojected) == 0 || plan.writeDormantEndpoints {
		s.storedAppend = nil
		return nil
	}
	for _, bucket := range plan.buckets {
		if bucket.create {
			ok, err := s.qualifyOrdinaryMixedAppend(ctx, view, items)
			if !ok {
				s.storedAppend = nil
			}
			return err
		}
	}
	for _, key := range endpoints {
		if !plan.endpoints[key] {
			s.storedAppend = nil
			return nil
		}
	}
	if len(plan.buckets) != len(plan.unprojected) {
		s.storedAppend = nil
	}
	return nil
}

func (s *stagedEdgeAdd[S, T]) qualifyOrdinaryMixedAppend(ctx context.Context, view *graphstore.ReadView, items []EdgeItem[S]) (bool, error) {
	c, plan := s.cache, s.storedAppend
	buckets := make(map[EdgeKey[S]]struct{}, len(plan.buckets))
	hasExisting := false
	for _, bucket := range plan.buckets {
		key := bucket.plan.key
		buckets[key] = struct{}{}
		hasExisting = hasExisting || bucket.present
		if len(bucket.sources) == 0 {
			return false, nil
		}
		for _, endpoint := range [...]S{key.Tail, key.Head} {
			if plan.endpoints[endpoint] {
				continue
			}
			if !bucket.create || plan.endpointPreimages[endpoint].present ||
				c.appliedVertexSlotLocked(endpoint).kind != appliedVertexMissing {
				return false, nil
			}
			if _, checked := plan.ordinaryRepairEndpoints[endpoint]; checked {
				continue
			}
			before, err := c.storage.checkedVertexRow(ctx, view, endpoint)
			if err != nil {
				return false, c.storage.fence(err)
			}
			degree, err := c.committedEndpointIncidenceLocked(ctx, view, endpoint)
			if err != nil {
				return false, c.storage.fence(err)
			}
			if before.preimage.present || degree != (graphstore.TopologyDegree{}) || before.preimage.barrier != (graphstore.Floor{}) ||
				before.preimage.tombstone != (graphstore.Floor{}) {
				return false, nil
			}
			if plan.ordinaryRepairEndpoints == nil {
				plan.ordinaryRepairEndpoints = make(map[S]storedVertexPhysicalRow)
			}
			plan.ordinaryRepairEndpoints[endpoint] = before
		}
	}
	for i, item := range items {
		if _, prepared := buckets[EdgeKey[S]{Tail: item.Tail, Head: item.Head}]; s.results[i].Accepted && !prepared {
			return false, nil
		}
	}
	return hasExisting, nil
}

// RetainOrdinaryStoredAppend transfers a definitely rejected stage into the
// custody used by the ordinary Append writer. Existing buckets retain their
// physical Source predecessors for an independent Contribution Delete.
// A successful transfer must be followed by Commit.
func (tx *EdgeAddTransaction[S, T]) RetainOrdinaryStoredAppend() (EdgeAddStorageEffects[S], error) {
	if tx == nil || tx.closed || !tx.ordinaryRecovery || !tx.stage.applied || tx.stage.storedAppend == nil {
		return EdgeAddStorageEffects[S]{}, errStorageStageClosed
	}
	stage := tx.stage
	c, plan := stage.cache, stage.storedAppend
	owner := EdgeAppendsPreservingCausalFloors[S]()
	owner.floorOwner = &edgeFloorPublication{}
	owner.lineage = plan.lineage
	owner.causal = make(map[EdgeKey[S]]appliedEdgeCausalEdit, len(plan.buckets))
	owner.disjointEndpointPreimages = plan.ordinaryRepairEndpoints
	for _, bucket := range plan.buckets {
		owner.causal[bucket.plan.key] = appliedEdgeCausalEdit{
			edgeCausalOverlay: edgeCausalOverlay{before: bucket.floorCut},
			settled:           true, promoted: bucket.present, settleProjection: true,
			projectedBucket: c.prepareOrdinaryAppendBucket(plan, bucket),
		}
	}
	if err := c.installEdgeWritePromotionsLocked(&owner); err != nil {
		return EdgeAddStorageEffects[S]{}, err
	}
	for key, edit := range owner.causal {
		c.recordAppliedEdgeCausalEditLocked(key, &owner, edit.before.withBucket(edit.projectedBucket))
	}
	tx.ordinaryRecovery = false
	return EdgeAddStorageEffects[S]{Floors: owner}, nil
}

// A cold ordinary journal owns the original Source predecessors. An
// independent C2 can remove a predecessor only for a suppressed position.
func (r *pendingStoredEdgeReader[S, T]) checkOrdinaryAppendSources(ctx context.Context, snapshot *tarp.Snapshot, generation uint64) error {
	for _, source := range r.sources {
		if err := ctx.Err(); err != nil {
			return err
		}
		before, found, err := r.base.store.rows.GetSource(snapshot, generation, r.base.key, source.ID)
		if err != nil {
			return err
		}
		if !found && r.allowsAbsentPreimage(source.ID) {
			continue
		}
		if found != (source.before != nil) || found && !before.Equal(*source.before) {
			return errStoredEdgeAddNeedsOwner
		}
	}
	return nil
}
