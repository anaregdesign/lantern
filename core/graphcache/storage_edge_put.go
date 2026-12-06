package graphcache

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

type storedEdgePutScope uint8

const (
	storedEdgePutSelected storedEdgePutScope = iota
	storedEdgePutDisjoint
	storedEdgePutAbsentBarriers
)

// BeginStoredLocalEdgePuts prepares ordered Edge resets. Nil
// declines the whole request without changing the graph.
func (c *GraphCache[S, T]) BeginStoredLocalEdgePuts(
	ctx context.Context, items []EdgeItem[S], stamp hlc.Timestamp, admission *WriteAdmission,
) (*EdgeResetTransaction[S, T], error) {
	return c.beginStoredSettledEdgePuts(ctx, items, stamp, true, admission, storedEdgePutSelected, nil)
}

// BeginStoredPeerEdgePuts prepares ordered Edge resets under peer replay
// rules. A supported batch with no accepted effects still has a transaction.
func (c *GraphCache[S, T]) BeginStoredPeerEdgePuts(
	ctx context.Context, items []EdgeItem[S], stamp hlc.Timestamp,
) (*EdgeResetTransaction[S, T], error) {
	return c.beginStoredSettledEdgePuts(ctx, items, stamp, false, nil, storedEdgePutSelected, nil)
}

// BeginStoredDisjointEdgePuts requires every target to be unprojected or
// have a proved absence on the selected cut. The caller proves pending
// Originals leave those Edges and endpoint rows unchanged while holding
// publication. Only GraphOnly may borrow protected headers or proceed
// beside a detached Reset.
func (c *GraphCache[S, T]) BeginStoredDisjointEdgePuts(
	ctx context.Context, items []EdgeItem[S], stamp hlc.Timestamp, local bool, admission *WriteAdmission,
	owners []*StoredEdgeAddOwner[S, T],
) (*EdgeResetTransaction[S, T], error) {
	return c.beginStoredSettledEdgePuts(ctx, items, stamp, local, admission, storedEdgePutDisjoint, owners)
}

// BeginStoredPeerEdgeBarriersOnAbsentPairs stages only causal floors, with
// no Vertex or topology effects. The caller proves that unpublished owners
// leave every target Edge pair unchanged.
func (c *GraphCache[S, T]) BeginStoredPeerEdgeBarriersOnAbsentPairs(
	ctx context.Context, items []EdgeItem[S], stamp hlc.Timestamp,
) (*EdgeResetTransaction[S, T], error) {
	if slices.ContainsFunc(items, func(item EdgeItem[S]) bool { return !item.CausalBarrier || !item.NoEndpointCreation }) {
		return nil, nil
	}
	return c.beginStoredSettledEdgePuts(ctx, items, stamp, false, nil, storedEdgePutAbsentBarriers, nil)
}

func (c *GraphCache[S, T]) beginStoredSettledEdgePuts(
	ctx context.Context, items []EdgeItem[S], stamp hlc.Timestamp, local bool, admission *WriteAdmission, scope storedEdgePutScope,
	addOwners []*StoredEdgeAddOwner[S, T],
) (*EdgeResetTransaction[S, T], error) {
	if len(items) == 0 || stamp == (hlc.Timestamp{}) || c.publicationGate == nil {
		return nil, nil
	}
	c.mu.Lock()
	store := c.storage
	if store == nil || store.expectedGeneration != 0 || store.graphSnapshotReplay {
		c.mu.Unlock()
		return nil, nil
	}
	durableHeaders := c.usesSettledUnprojectedEdgeHeadersLocked()
	receipt := store.receiptVertexHeaders && store.topologyRequired && store.sourceOrderVerified.Load() && c.readsCertifiedServingEdgeFloorsLocked()
	disjoint := scope != storedEdgePutSelected
	canStageDisjoint := durableHeaders && (!store.receiptVertexHeaders ||
		scope == storedEdgePutDisjoint && len(addOwners) == 0 && !store.hasDetachedReset.Load())
	if !durableHeaders && !receipt || disjoint && !canStageDisjoint {
		c.mu.Unlock()
		return nil, nil
	}
	c.publicationGate.Lock()
	transferred := false
	var retirementBudget *graphstore.EdgeSourceRetirementBudget
	if !disjoint {
		retirementBudget = graphstore.NewEdgeSourceRetirementBudget()
	}
	defer func() {
		if !transferred {
			_ = retirementBudget.Close()
			c.releaseStagedEdges()
		}
	}()
	view, err := c.storedEdgeResetView(ctx)
	if err != nil || view == nil {
		return nil, err
	}
	now := c.applicationTime()
	plans, outcomes, err := c.planStoredSettledEdgePutsLocked(ctx, view, items, stamp, now, local, admission, scope, retirementBudget)
	if errors.Is(err, graphstore.ErrSourceRetirementStagedLimit) {
		// The candidate stages only the survivor rows. Planning repeats on
		// the original selected cut and application time.
		err = retirementBudget.Close()
		retirementBudget = nil
		if err == nil {
			retirementBudget, err = c.storage.db.BeginEdgeSourceCandidate(ctx)
			if err != nil {
				err = c.onlineStorageError(ctx, err)
			} else {
				plans, outcomes, err = c.planStoredSettledEdgePutsLocked(ctx, view, items, stamp, now, local, admission, scope, retirementBudget)
			}
		}
	}
	var endpoints *storedEdgePutEndpoints[S, T]
	if err == nil && outcomes != nil {
		var projectedNew []EdgeKey[S]
		if !durableHeaders {
			for _, plan := range plans {
				owner := plan.reader.reset
				if !owner.before.present && owner.after.present {
					projectedNew = append(projectedNew, plan.key)
				}
			}
		}
		endpoints, err = c.planStoredEdgePutEndpointsLocked(ctx, view, items, outcomes, now, projectedNew, addOwners, disjoint)
		if errors.Is(err, ErrStoredEdgePutEndpointUnproved) {
			return nil, errors.Join(ctx.Err(), view.Close())
		}
	}
	if err := errors.Join(err, ctx.Err(), view.Close()); err != nil || outcomes == nil {
		return nil, err
	}
	unprojected := 0
	var owners StoredEdgeResetBatch[S, T]
	if len(plans) != 0 {
		owners = make(StoredEdgeResetBatch[S, T], 0, len(plans))
	}
	for _, plan := range plans {
		if plan.reader.reset.unprojected {
			unprojected++
		}
		plan.reader.reset.cache = c
		owners = append(owners, plan.reader.reset)
	}
	if err := c.checkUnprojectedEdgeRetirementsLocked(unprojected); err != nil {
		return nil, c.storage.fence(err)
	}
	if endpoints != nil && len(owners) != 0 {
		owners[0].putEndpoints = endpoints
	}
	transferred = true
	return &EdgeResetTransaction[S, T]{
		cache: c, plans: plans, outcomes: outcomes, owners: owners, retirementBudget: retirementBudget,
	}, nil
}

// A batch has one HLC and application time. Successive slots can change
// the zero-ID replacement and D3/D4, but they filter the same named Sources.
type storedEdgePutSlots[S comparable, T any] struct {
	owner             *StoredEdgeResetOwner[S, T]
	bucket            *weight
	changed           bool
	hasSuffix         bool
	checkedSuffix     bool
	checkedRetirement bool
	lifetime          lifetimeBefore
	checkedLifetime   bool
}

func (c *GraphCache[S, T]) planStoredSettledEdgePutsLocked(
	ctx context.Context, view *graphstore.ReadView, items []EdgeItem[S], stamp hlc.Timestamp, now time.Time,
	local bool, admission *WriteAdmission, scope storedEdgePutScope, retirementBudget *graphstore.EdgeSourceRetirementBudget,
) ([]plannedStoredEdgeReset[S, T], []PutOutcome, error) {
	if slices.ContainsFunc(items, func(item EdgeItem[S]) bool { return item.DerivedAggregate }) {
		return nil, nil, nil
	}
	var endpointProofs map[S]storedEdgeEndpointBefore
	var denied []bool
	if admission != nil {
		denied = admission.DenyLifecycleReduction
		if admission.RequireLiveEndpoints {
			if err := c.checkStoredProtectedEdgePutCut(ctx, view); err != nil {
				return nil, nil, err
			}
			endpointProofs = make(map[S]storedEdgeEndpointBefore)
			for _, item := range items {
				key := EdgeKey[S]{Tail: item.Tail, Head: item.Head}
				live, err := c.storedResetEndpointsLive(ctx, view, key, now, endpointProofs, true)
				if err != nil {
					return nil, nil, err
				}
				if !live {
					return nil, nil, ErrEdgeEndpointNotLive
				}
			}
		}
	}
	if len(denied) != 0 && len(denied) != len(items) {
		return nil, nil, errors.New("graphcache: lifecycle admission is not input-aligned")
	}
	byKey := make(map[EdgeKey[S]]*storedEdgePutSlots[S, T], len(items))
	order := make([]EdgeKey[S], 0, len(items))
	outcomes := make([]PutOutcome, len(items))
	for i, item := range items {
		key := EdgeKey[S]{Tail: item.Tail, Head: item.Head}
		slots := byKey[key]
		if slots == nil {
			var err error
			slots, err = c.readStoredEdgePutSlotsLocked(ctx, view, key, stamp, now)
			if errors.Is(err, errStoredEdgeAddNeedsOwner) {
				return nil, nil, nil
			}
			if err != nil {
				return nil, nil, c.onlineStorageError(ctx, err)
			}
			if scope != storedEdgePutSelected && slots.bucket != nil ||
				scope == storedEdgePutAbsentBarriers && slots.owner.before.present {
				return nil, nil, nil
			}
			order = append(order, key)
			byKey[key] = slots
		}
		owner := slots.owner
		effect := owner.after.state().transition(putWriteAt(item.Expiration, item.CausalBarrier, now), stamp, now)
		outcomes[i] = effect.putOutcome()
		if effect == supersededWrite {
			continue
		}
		if len(denied) != 0 {
			if err := slots.checkLifecycle(ctx, view, item, now, denied[i]); err != nil {
				if errors.Is(err, ErrLifecycleEffectDenied) {
					return nil, nil, err
				}
				return nil, nil, c.onlineStorageError(ctx, err)
			}
		}
		if endpointProofs != nil && owner.protectedEndpoints == nil {
			owner.protectedEndpoints = &[2]storedEdgeEndpointBefore{endpointProofs[item.Tail], endpointProofs[item.Head]}
		}
		if effect == installPayload && item.NoEndpointCreation && owner.protectedEndpoints == nil {
			proof, err := c.readStoredPutEndpoints(ctx, view, key, now, local || !c.retainDanglingEdgeHistory)
			if errors.Is(err, ErrEdgeEndpointNotLive) {
				return nil, nil, nil
			}
			if err != nil {
				return nil, nil, err
			}
			owner.protectedEndpoints = proof
		}
		if err := slots.apply(ctx, view, item, stamp, effect, retirementBudget); err != nil {
			return nil, nil, c.onlineStorageError(ctx, err)
		}
	}
	plans := make([]plannedStoredEdgeReset[S, T], 0, len(order))
	growth, retiringScopes := 0, 0
	for _, key := range order {
		slots := byKey[key]
		if !slots.changed {
			continue
		}
		owner := slots.owner
		if local && !owner.before.state().hasEdgeCausalIdentity() {
			growth++
		}
		plan, err := slots.finish(ctx, view, key, retirementBudget)
		if err != nil {
			return nil, nil, c.onlineStorageError(ctx, err)
		}
		plans = append(plans, plan)
		if owner.retirement != nil {
			retiringScopes++
		}
	}
	if err := retirementBudget.CheckSourceRetirementCapacity(ctx, view, retiringScopes); err != nil {
		return nil, nil, c.onlineStorageError(ctx, err)
	}
	if err := c.checkEdgeCausalGrowthLocked(growth); err != nil {
		return nil, nil, err
	}
	return plans, outcomes, nil
}

func (c *GraphCache[S, T]) readStoredEdgePutSlotsLocked(
	ctx context.Context, view *graphstore.ReadView, key EdgeKey[S], stamp hlc.Timestamp, now time.Time,
) (*storedEdgePutSlots[S, T], error) {
	bucket := c.edges.bucket(key.Tail, key.Head)
	before, err := c.readSettledEdgePutPreimageLocked(ctx, view, key, bucket)
	if err != nil {
		return nil, err
	}
	owner := &StoredEdgeResetOwner[S, T]{
		cache: c, store: c.storage, key: graphstore.EdgeKey[S](key), lineage: view.Lineage(),
		certifiedTopology: true, unprojected: bucket == nil && before.present,
		reelideAfterAck: bucket == nil && c.usesSettledUnprojectedEdgeHeadersLocked(),
		effect:          storedEdgeResetEffect{dropThrough: stamp, pruneThrough: now},
	}
	owner.before.edgeCausalPreimage = before
	if before.present {
		owner.before.reset.row, owner.before.reset.present, err = c.storage.rows.GetSource(view.Snapshot, view.Generation, owner.key, graphstore.SourceID{})
		if err != nil {
			return nil, err
		}
	}
	owner.after = owner.before
	return &storedEdgePutSlots[S, T]{owner: owner, bucket: bucket}, nil
}

func (s *storedEdgePutSlots[S, T]) checkLifecycle(ctx context.Context, view *graphstore.ReadView, item EdgeItem[S], now time.Time, denied bool) error {
	if denied {
		if !s.checkedLifetime && s.owner.before.present {
			old, err := s.owner.store.rows.Recovery(view.Rows()).SummarizeEdgeSources(ctx, s.owner.key, s.owner.before.header, now)
			if err != nil {
				return err
			}
			s.lifetime = lifetimeBefore{expiration: old.Expiration(), live: old.Count != 0}
		}
		if lifecycleReduction(s.lifetime, item.Expiration, now) {
			return ErrLifecycleEffectDenied
		}
	}
	s.checkedLifetime = true
	s.lifetime = lifetimeBefore{expiration: item.Expiration, live: edgeItemLiveAt(item, now)}
	return nil
}

func (s *storedEdgePutSlots[S, T]) apply(ctx context.Context, view *graphstore.ReadView, item EdgeItem[S], stamp hlc.Timestamp, effect causalEffect,
	budget *graphstore.EdgeSourceRetirementBudget,
) error {
	owner := s.owner
	after := &owner.after
	after.tombstone = tombstoneEntry{}
	if effect == installPayload {
		after.present = true
		after.header.HLC = stamp
		after.barrier = hlc.Timestamp{}
		after.reset = storedResetSource{
			row: graphstore.Source{HLC: stamp, Weight: item.Weight, Expiration: item.Expiration}, present: true,
		}
	} else {
		if !s.checkedSuffix && owner.before.present {
			if err := s.prepareRetirement(ctx, view, budget); err != nil {
				return err
			}
			if owner.retirement != nil {
				s.hasSuffix = owner.retirement.HasSurvivors()
			} else {
				var err error
				s.hasSuffix, err = owner.hasSurvivingSource(ctx, view)
				if err != nil {
					return err
				}
			}
		}
		s.checkedSuffix = true
		after.barrier = stamp
		after.reset = storedResetSource{}
		after.present = s.hasSuffix
		if after.present {
			after.header.HLC = stamp
		} else {
			after.header = graphstore.Edge{}
		}
	}
	s.changed = true
	return ctx.Err()
}

func (s *storedEdgePutSlots[S, T]) prepareRetirement(ctx context.Context, view *graphstore.ReadView, budget *graphstore.EdgeSourceRetirementBudget) error {
	owner := s.owner
	if s.checkedRetirement || budget == nil || !owner.unprojected || owner.store.settledEdgeHeaderLineage == 0 {
		return nil
	}
	s.checkedRetirement = true
	return owner.prepareMaskedRetirement(ctx, view, budget)
}

func (s *storedEdgePutSlots[S, T]) finish(ctx context.Context, view *graphstore.ReadView, key EdgeKey[S], budget *graphstore.EdgeSourceRetirementBudget) (plannedStoredEdgeReset[S, T], error) {
	owner := s.owner
	owner.effect.header = owner.after.header
	owner.effect.replacement = owner.after.reset
	owner.effect.requiresSurvivingSource = owner.after.present && !owner.after.reset.present
	owner.effect.removeHeader = !owner.after.present
	if err := s.prepareRetirement(ctx, view, budget); err != nil {
		return plannedStoredEdgeReset[S, T]{}, err
	}
	reader := &pendingStoredEdgeReader[S, T]{
		base:       &storedEdgeReader[S, T]{store: owner.store, key: owner.key},
		generation: view.Generation, lineage: view.Lineage(), revision: view.Revision,
		header: owner.before.header, appliedAt: owner.effect.pruneThrough,
		reset: owner, resetPending: true, reelideAfterAck: owner.reelideAfterAck,
	}
	var summary graph.EdgeSummary
	if owner.retirement != nil {
		var replacement *graphstore.Source
		if owner.after.reset.present {
			replacement = &owner.after.reset.row
		}
		var err error
		summary, err = owner.retirement.Summary(ctx, replacement)
		if err != nil {
			return plannedStoredEdgeReset[S, T]{}, err
		}
	} else if owner.after.present {
		err := reader.walkReset(ctx, view, owner.before.header, owner.before.present, func(id graphstore.SourceID, source graphstore.Source) error {
			summary.AddSource(source.Weight, source.Expiration, id.ContribID != (ContribID{}))
			return nil
		})
		if err != nil {
			return plannedStoredEdgeReset[S, T]{}, err
		}
	}
	return plannedStoredEdgeReset[S, T]{key: key, bucket: s.bucket, reader: reader, summary: summary}, nil
}

func (c *GraphCache[S, T]) planSettledEdgePutLocked(
	ctx context.Context, view *graphstore.ReadView, key EdgeKey[S], bucket *weight, item EdgeItem[S], stamp hlc.Timestamp, op causalWrite, now time.Time,
) (plannedStoredEdgeReset[S, T], PutOutcome, error) {
	var plan plannedStoredEdgeReset[S, T]
	before, err := c.readSettledEdgePutPreimageLocked(ctx, view, key, bucket)
	if errors.Is(err, errStoredEdgeAddNeedsOwner) {
		return plan, 0, nil
	}
	if err != nil {
		return plan, 0, c.onlineStorageError(ctx, err)
	}
	if !before.present {
		return plan, 0, nil
	}
	effect := before.state().transition(op, stamp, now)
	if effect == supersededWrite {
		return plan, effect.putOutcome(), nil
	}
	if !before.header.HLC.Less(stamp) {
		return plan, 0, nil // Equal peer resets retain their existing replay rules.
	}

	var endpoints *[2]storedEdgeEndpointBefore
	if op == resetWrite {
		requireLive := !item.NoEndpointCreation || !c.retainDanglingEdgeHistory
		endpoints, err = c.readStoredPutEndpoints(ctx, view, key, now, requireLive)
		if errors.Is(err, ErrEdgeEndpointNotLive) {
			return plan, 0, nil
		}
		if err != nil {
			return plan, 0, err
		}
	}
	physical := graphstore.EdgeKey[S](key)

	reset := storedReset{dropThrough: stamp, watermark: stamp}
	if op == resetWrite {
		reset.hasReplacement = true
		reset.replacement = weightValue{value: item.Weight, expiration: item.Expiration, hlc: stamp}
	}
	base := &pendingStoredEdgeReader[S, T]{
		base:       &storedEdgeReader[S, T]{store: c.storage, key: physical},
		generation: view.Generation, lineage: view.Lineage(), revision: view.Revision,
		header: before.header, appliedAt: now,
	}
	reader, summary, err := base.planOverlappingReset(ctx, view, reset, before, op, now, time.Time{}, false)
	if err != nil {
		return plan, 0, c.onlineStorageError(ctx, err)
	}
	if reader == nil {
		return plan, 0, nil
	}
	reader.reset.unprojected = bucket == nil
	reader.reset.certifiedTopology = true
	reader.reset.protectedEndpoints = endpoints
	return plannedStoredEdgeReset[S, T]{key: key, bucket: bucket, reader: reader, summary: summary, effect: effect}, effect.putOutcome(), nil
}

func (c *GraphCache[S, T]) readSettledEdgePutPreimageLocked(
	ctx context.Context, view *graphstore.ReadView, key EdgeKey[S], bucket *weight,
) (edgeCausalPreimage, error) {
	if bucket == nil && c.usesSettledUnprojectedEdgeHeadersLocked() {
		header, present, err := c.readSettledUnprojectedEdgeHeaderLocked(ctx, view, key)
		if err != nil {
			return edgeCausalPreimage{}, err
		}
		return readStoredEdgeCausalFloors(ctx, c.storage.rows, view, graphstore.EdgeKey[S](key), header, present)
	}
	applied := c.appliedEdgeHeaderLocked(key, bucket)
	if applied.kind != appliedEdgeUnprojected && (applied.kind != appliedEdgeCold || !c.storage.ownsEdgeReaders(c.edges)) {
		return edgeCausalPreimage{}, errStoredEdgeAddNeedsOwner
	}
	before, err := c.readSettledEdgeWritePreimageLocked(ctx, view, key)
	if err != nil {
		return before, err
	}
	if err := before.requireCompleteProjection(applied); err != nil {
		return before, err
	}
	return before, checkStoredEdgeTopology(ctx, c.storage.rows, view, graphstore.EdgeKey[S](key), before.present)
}

func (c *GraphCache[S, T]) readStoredPutEndpoints(
	ctx context.Context, view *graphstore.ReadView, key EdgeKey[S], now time.Time, requireLive bool,
) (*[2]storedEdgeEndpointBefore, error) {
	if err := c.checkStoredProtectedEdgePutCut(ctx, view); err != nil {
		return nil, err
	}
	var endpoints [2]storedEdgeEndpointBefore
	for i, endpoint := range [...]S{key.Tail, key.Head} {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if i == 1 && key.Tail == key.Head {
			endpoints[i] = endpoints[0]
			break
		}
		proof, err := c.readStoredResetEndpoint(ctx, view, endpoint, true)
		if err != nil {
			return nil, c.onlineStorageError(ctx, err)
		}
		if requireLive && (!proof.present || !cache.IsLiveAt(proof.meta.Expiration, now)) {
			return nil, ErrEdgeEndpointNotLive
		}
		endpoints[i] = proof
	}
	return &endpoints, nil
}

func (c *GraphCache[S, T]) qualifiesStoredProtectedEdgePutLocked(items []EdgeItem[S]) bool {
	if !c.storage.readsOmittedVertexSlots() || c.storage.expectedGeneration != 0 || c.storage.recoveryExpired {
		return false
	}
	for _, item := range items {
		if !item.NoEndpointCreation {
			return false
		}
	}
	return true
}

func (c *GraphCache[S, T]) prepareStoredProtectedEdgePutEndpointsLocked(
	ctx context.Context, view *graphstore.ReadView, items []EdgeItem[S], now time.Time, admission *WriteAdmission,
) (map[S]storedLogicalEndpoint, omittedEdgeEndpoints[S], error) {
	if err := c.checkStoredProtectedEdgePutCut(ctx, view); err != nil {
		return nil, nil, err
	}
	requireLive := admission != nil && admission.RequireLiveEndpoints
	endpoints := make(map[S]storedLogicalEndpoint)
	var promotions omittedEdgeEndpoints[S]
	for _, item := range items {
		for _, key := range [...]S{item.Tail, item.Head} {
			if _, checked := endpoints[key]; checked {
				continue
			}
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
			proof, err := c.readStoredLogicalEndpointLocked(ctx, view, key, now, !requireLive, endpointIncidenceCommitted)
			if err != nil {
				return nil, nil, err
			}
			if proof.ownedAbsence {
				return nil, nil, ErrStoredVertexAbsencePending
			}
			if requireLive && !proof.liveAt(now) {
				return nil, nil, ErrEdgeEndpointNotLive
			}
			endpoints[key] = proof
			if proof.promote {
				if promotions == nil {
					promotions = make(omittedEdgeEndpoints[S])
				}
				promotions[key] = proof.before
			}
		}
	}
	return endpoints, promotions, nil
}

func (c *GraphCache[S, T]) checkStoredProtectedEdgePutEndpoints(
	ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView,
	keys map[EdgeKey[S]]struct{}, endpoints map[S]storedLogicalEndpoint,
) error {
	if err := c.checkStoredProtectedEdgePutCut(ctx, view); err != nil {
		return err
	}
	checked := make(map[S]struct{}, len(endpoints))
	for edge := range keys {
		for _, key := range [...]S{edge.Tail, edge.Head} {
			if _, done := checked[key]; done {
				continue
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			proof, found := endpoints[key]
			if !found {
				return fmt.Errorf("%w: protected Edge Put has no endpoint preimage", graphstore.ErrInvalidRow)
			}
			if err := checkStoredProtectedEdgeEndpointPreimage(ctx, rows, view, key, proof.before, proof.degree != nil); err != nil {
				return err
			}
			// Incidence certified the slot miss at admission. A disjoint
			// Edge can legitimately change it during repair, and this writer
			// owns only the exact predecessor of its accepted Edge.
			checked[key] = struct{}{}
		}
	}
	return nil
}

func checkStoredProtectedEdgeEndpointPreimage[S comparable, T any](
	ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, key S, before storedEdgeEndpointBefore, checkPrimary bool,
) error {
	err := verifyStoredProtectedEdgeEndpointPreimage(ctx, rows, view, key, before, checkPrimary)
	if _, mismatch := err.(*storedWritePreimageMismatch); mismatch {
		return &tarp.OpError{Operation: "stage protected Edge Put", Phase: "prepare", Outcome: tarp.NotApplied, Err: err}
	}
	return err
}

func verifyStoredProtectedEdgeEndpointPreimage[S comparable, T any](
	ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, key S, before storedEdgeEndpointBefore, checkPrimary bool,
) error {
	meta, present, err := rows.GetVertexMetadata(view.Snapshot, view.Generation, key)
	if err != nil {
		return err
	}
	if !before.matches(meta, present) {
		return &storedWritePreimageMismatch{cause: fmt.Errorf("%w: protected Edge Put endpoint changed", graphstore.ErrGenerationChanged)}
	}
	if before.receiptHeader != nil {
		_, err = readVertexHeaderMatching(ctx, rows, view.Snapshot, view.Generation, key, before)
	} else if checkPrimary {
		_, err = readVertexPrimaryMatching(rows, view.Snapshot, view.Generation, key, meta, present)
	}
	return err
}

func (c *GraphCache[S, T]) checkStoredProtectedEdgePutCut(ctx context.Context, view *graphstore.ReadView) error {
	if !c.AppliedVertexTombstoneWitness().Certified() || !c.appliedEdgeTombstoneWitness().Certified() {
		return fmt.Errorf("%w: protected Edge Put requires certified Vertex and Edge cuts", graphstore.ErrInvalidRow)
	}
	return c.checkAppliedVertexTombstoneWitness(ctx, view)
}
