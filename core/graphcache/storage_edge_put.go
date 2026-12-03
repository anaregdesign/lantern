package graphcache

import (
	"context"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/tarp"
)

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
