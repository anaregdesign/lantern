package graphcache

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func (c *GraphCache[S, T]) planUnprojectedEdgePutLocked(
	ctx context.Context, view *graphstore.ReadView, key EdgeKey[S], item EdgeItem[S], stamp hlc.Timestamp, op causalWrite, now time.Time,
	local bool, admission *WriteAdmission,
) (plannedStoredEdgeReset[S, T], PutOutcome, error) {
	var plan plannedStoredEdgeReset[S, T]
	header, present, err := c.readSettledUnprojectedEdgeHeaderLocked(ctx, view, key)
	if errors.Is(err, errStoredEdgeAddNeedsOwner) {
		return plan, 0, nil
	}
	if err != nil {
		return plan, 0, c.onlineStorageError(ctx, err)
	}
	if !present {
		return plan, 0, nil
	}
	physical := graphstore.EdgeKey[S](key)
	before, err := readStoredEdgeCausalFloors(ctx, c.storage.rows, view, physical, header, true)
	if err != nil {
		return plan, 0, c.onlineStorageError(ctx, err)
	}
	var endpoints *[2]storedEdgeEndpointBefore
	if local && admission != nil && admission.RequireLiveEndpoints {
		endpoints, err = c.readUnprojectedPutEndpoints(ctx, view, key, now, true)
		if err != nil {
			return plan, 0, err
		}
	}
	if local && admission != nil && len(admission.DenyLifecycleReduction) != 0 && len(admission.DenyLifecycleReduction) != 1 {
		return plan, 0, errors.New("graphcache: lifecycle admission is not input-aligned")
	}
	effect := before.state().transition(op, stamp, now)
	if effect == supersededWrite {
		return plan, effect.putOutcome(), nil
	}
	if !local && !header.HLC.Less(stamp) {
		return plan, 0, nil // Equal peer resets retain their existing replay rules.
	}
	if op == resetWrite && endpoints == nil {
		// Protected replay may keep a dangling Source. A local staged Put
		// owns no implicit Vertex writes and requires live endpoints.
		requireLive := local || !item.NoEndpointCreation || !c.retainDanglingEdgeHistory
		endpoints, err = c.readUnprojectedPutEndpoints(ctx, view, key, now, requireLive)
		if !local && errors.Is(err, ErrEdgeEndpointNotLive) {
			return plan, 0, nil
		}
		if err != nil {
			return plan, 0, err
		}
	}
	if local {
		if admission != nil && len(admission.DenyLifecycleReduction) == 1 && admission.DenyLifecycleReduction[0] {
			old, err := c.storage.rows.Recovery(view.Rows()).SummarizeEdgeSources(ctx, physical, header, now)
			if err != nil {
				return plan, 0, c.onlineStorageError(ctx, err)
			}
			if lifecycleReduction(lifetimeBefore{expiration: old.Expiration(), live: old.Count != 0}, item.Expiration, now) {
				return plan, 0, ErrLifecycleEffectDenied
			}
		}
		if !before.state().hasEdgeCausalIdentity() {
			if err := c.checkEdgeCausalGrowthLocked(1); err != nil {
				return plan, 0, err
			}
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
		header: header, appliedAt: now,
	}
	reader, summary, err := base.planOverlappingReset(ctx, view, reset, before, op, now, time.Time{}, false)
	if err != nil {
		return plan, 0, c.onlineStorageError(ctx, err)
	}
	if reader == nil {
		return plan, 0, nil
	}
	reader.reset.unprojected = true
	reader.reset.protectedEndpoints = endpoints
	return plannedStoredEdgeReset[S, T]{key: key, reader: reader, summary: summary, effect: effect}, effect.putOutcome(), nil
}

func (c *GraphCache[S, T]) readUnprojectedPutEndpoints(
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
		proof, err := c.readStoredResetEndpoint(view, endpoint, true)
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
			if err := checkStoredProtectedEdgeEndpointPreimage(rows, view, key, proof.before, proof.degree != nil); err != nil {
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
	rows *graphstore.Rows[S, T], view *graphstore.ReadView, key S, before storedEdgeEndpointBefore, checkPrimary bool,
) error {
	meta, present, err := rows.GetVertexMetadata(view.Snapshot, view.Generation, key)
	if err != nil {
		return err
	}
	if !before.matches(meta, present) {
		return &tarp.OpError{Operation: "stage protected Edge Put", Phase: "prepare", Outcome: tarp.NotApplied,
			Err: fmt.Errorf("%w: protected Edge Put endpoint changed", graphstore.ErrGenerationChanged)}
	}
	if checkPrimary {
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
