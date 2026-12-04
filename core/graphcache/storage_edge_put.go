package graphcache

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

// BeginStoredLocalEdgePuts prepares distinct existing Edge resets. Nil
// declines the whole request without changing the graph.
func (c *GraphCache[S, T]) BeginStoredLocalEdgePuts(
	ctx context.Context, items []EdgeItem[S], stamp hlc.Timestamp, admission *WriteAdmission,
) (*EdgeResetTransaction[S, T], error) {
	return c.beginStoredSettledEdgePuts(ctx, items, stamp, true, admission)
}

// BeginStoredPeerEdgePuts prepares existing Edge resets under peer replay
// rules. A supported batch with no accepted effects still has a transaction.
func (c *GraphCache[S, T]) BeginStoredPeerEdgePuts(
	ctx context.Context, items []EdgeItem[S], stamp hlc.Timestamp,
) (*EdgeResetTransaction[S, T], error) {
	return c.beginStoredSettledEdgePuts(ctx, items, stamp, false, nil)
}

func (c *GraphCache[S, T]) beginStoredSettledEdgePuts(
	ctx context.Context, items []EdgeItem[S], stamp hlc.Timestamp, local bool, admission *WriteAdmission,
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
	if !durableHeaders && !receipt {
		c.mu.Unlock()
		return nil, nil
	}
	c.publicationGate.Lock()
	transferred := false
	defer func() {
		if !transferred {
			c.releaseStagedEdges()
		}
	}()
	hasMissingBucket := slices.ContainsFunc(items, func(item EdgeItem[S]) bool { return c.edges.bucket(item.Tail, item.Head) == nil })
	if durableHeaders && !hasMissingBucket || !durableHeaders && hasMissingBucket {
		return nil, nil
	}
	view, err := c.storedEdgeResetView(ctx)
	if err != nil || view == nil {
		return nil, err
	}
	now := c.applicationTime()
	plans, outcomes, err := c.planStoredSettledEdgePutsLocked(ctx, view, items, stamp, now, local, admission)
	if err := errors.Join(err, ctx.Err(), view.Close()); err != nil || outcomes == nil {
		return nil, err
	}
	unprojected := 0
	var owners StoredEdgeResetBatch[S, T]
	if len(plans) != 0 {
		owners = make(StoredEdgeResetBatch[S, T], 0, len(plans))
	}
	for _, plan := range plans {
		if plan.bucket == nil {
			unprojected++
		}
		plan.reader.reset.cache = c
		owners = append(owners, plan.reader.reset)
	}
	if err := c.checkUnprojectedEdgeRetirementsLocked(unprojected); err != nil {
		return nil, c.storage.fence(err)
	}
	transferred = true
	return &EdgeResetTransaction[S, T]{cache: c, plans: plans, outcomes: outcomes, owners: owners}, nil
}

type localStoredEdgePutAdmission struct {
	endpoints     *[2]storedEdgeEndpointBefore
	denyReduction bool
}

func (c *GraphCache[S, T]) planStoredSettledEdgePutsLocked(
	ctx context.Context, view *graphstore.ReadView, items []EdgeItem[S], stamp hlc.Timestamp, now time.Time, local bool, admission *WriteAdmission,
) ([]plannedStoredEdgeReset[S, T], []PutOutcome, error) {
	seen := make(map[EdgeKey[S]]struct{}, len(items))
	for _, item := range items {
		key := EdgeKey[S]{Tail: item.Tail, Head: item.Head}
		if _, duplicate := seen[key]; duplicate || item.DerivedAggregate {
			return nil, nil, nil
		}
		seen[key] = struct{}{}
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
	plans := make([]plannedStoredEdgeReset[S, T], 0, len(items))
	outcomes := make([]PutOutcome, len(items))
	growth := 0
	for i, item := range items {
		key := EdgeKey[S]{Tail: item.Tail, Head: item.Head}
		var localAdmission *localStoredEdgePutAdmission
		if local {
			localAdmission = &localStoredEdgePutAdmission{denyReduction: len(denied) != 0 && denied[i]}
			if endpointProofs != nil {
				localAdmission.endpoints = &[2]storedEdgeEndpointBefore{endpointProofs[key.Tail], endpointProofs[key.Head]}
			}
		}
		op := putWriteAt(item.Expiration, item.CausalBarrier, now)
		plan, outcome, err := c.planSettledEdgePutLocked(ctx, view, key, c.edges.bucket(key.Tail, key.Head), item, stamp, op, now, localAdmission)
		if err != nil || outcome == 0 {
			return nil, nil, err
		}
		outcomes[i] = outcome
		if plan.reader != nil {
			if local && !plan.reader.reset.before.state().hasEdgeCausalIdentity() {
				growth++
			}
			plans = append(plans, plan)
		}
	}
	if err := c.checkEdgeCausalGrowthLocked(growth); err != nil {
		return nil, nil, err
	}
	return plans, outcomes, nil
}

func (c *GraphCache[S, T]) planSettledEdgePutLocked(
	ctx context.Context, view *graphstore.ReadView, key EdgeKey[S], bucket *weight, item EdgeItem[S], stamp hlc.Timestamp, op causalWrite, now time.Time,
	local *localStoredEdgePutAdmission,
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
	if local == nil && !before.header.HLC.Less(stamp) {
		return plan, 0, nil // Equal peer resets retain their existing replay rules.
	}

	var endpoints *[2]storedEdgeEndpointBefore
	if local != nil {
		endpoints = local.endpoints
	}
	if op == resetWrite && endpoints == nil {
		// Protected replay may keep a dangling Source. A local reset
		// owns no implicit Vertex writes.
		requireLive := local != nil || !item.NoEndpointCreation || !c.retainDanglingEdgeHistory
		endpoints, err = c.readStoredPutEndpoints(ctx, view, key, now, requireLive)
		if errors.Is(err, ErrEdgeEndpointNotLive) {
			return plan, 0, nil // Implicit Vertex writes use the ordinary Put owner.
		}
		if err != nil {
			return plan, 0, err
		}
	}
	physical := graphstore.EdgeKey[S](key)
	if local != nil && local.denyReduction {
		old, err := c.storage.rows.Recovery(view.Rows()).SummarizeEdgeSources(ctx, physical, before.header, now)
		if err != nil {
			return plan, 0, c.onlineStorageError(ctx, err)
		}
		if lifecycleReduction(lifetimeBefore{expiration: old.Expiration(), live: old.Count != 0}, item.Expiration, now) {
			return plan, 0, ErrLifecycleEffectDenied
		}
	}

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
	if bucket == nil {
		header, present, err := c.readSettledUnprojectedEdgeHeaderLocked(ctx, view, key)
		if err != nil || !present {
			return edgeCausalPreimage{}, err
		}
		return readStoredEdgeCausalFloors(ctx, c.storage.rows, view, graphstore.EdgeKey[S](key), header, true)
	}
	applied := c.appliedEdgeHeaderLocked(key, bucket)
	if applied.kind != appliedEdgeCold || !c.storage.ownsEdgeReaders(c.edges) {
		return edgeCausalPreimage{}, errStoredEdgeAddNeedsOwner
	}
	before, err := c.readSettledEdgeWritePreimageLocked(ctx, view, key)
	if err != nil {
		return before, err
	}
	if err := before.requireCompleteProjection(applied); err != nil {
		return before, err
	}
	return before, checkStoredEdgeTopology(ctx, c.storage.rows, view, graphstore.EdgeKey[S](key), true)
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
