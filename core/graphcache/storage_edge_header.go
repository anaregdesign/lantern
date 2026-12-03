package graphcache

import (
	"context"
	"fmt"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/tarp"
)

type settledEdgeHeaderLookup[S comparable] func(EdgeKey[S]) (graphstore.Edge, bool, error)

// An admitted sparse GraphOnly projection may borrow an unprojected Edge
// from its selected image. The lookup is valid only inside this writer
// callback, while the publication gate holds the applied roles stable.
func (c *GraphCache[S, T]) settledWriterEdgeHeaderLookupLocked(
	ctx context.Context, snapshot *tarp.Snapshot, generation uint64,
) settledEdgeHeaderLookup[S] {
	store := c.storage
	lineage := store.settledEdgeHeaderLineage
	if lineage == 0 || !store.topologyRequired || !store.omitsFiniteIsolatedVertices || store.limitOmittedVertexPayload ||
		!store.sourceOrderVerified.Load() || !c.readsCertifiedServingEdgeFloorsLocked() {
		return nil
	}
	return func(key EdgeKey[S]) (header graphstore.Edge, present bool, err error) {
		physical := graphstore.EdgeKey[S](key)
		if err := ctx.Err(); err != nil {
			return header, false, err
		}
		if store.hasPendingEdgeFloor(key) || store.hasContributionEdgeDependencyLocked(key) ||
			store.detachedReset(physical) != nil || c.edges.bucket(key.Tail, key.Head) != nil {
			return header, false, errStoredEdgeAddNeedsOwner
		}
		incidence := &store.pendingProtectedIncidence
		incidence.mu.RLock()
		pending := len(incidence.byEndpoint[key.Tail][key]) != 0
		incidence.mu.RUnlock()
		if pending {
			return header, false, errStoredEdgeAddNeedsOwner
		}
		err = store.withBorrowedEdgeFloorCut(ctx, snapshot, generation, func(view *graphstore.ReadView) error {
			if view.Lineage() != lineage {
				return graphstore.ErrGenerationChanged
			}
			stats, err := checkSettledEdgeHeaderIndexes(ctx, store.rows, view)
			if err != nil {
				return err
			}
			header, present, err = store.rows.GetEdge(snapshot, generation, physical)
			if err != nil {
				return err
			}
			if !present {
				return store.rows.VerifyNoEdgeRows(ctx, snapshot, generation, physical)
			}
			if stats.Edges == 0 || stats.NonemptyTails == 0 {
				return fmt.Errorf("%w: settled Edge differs from its topology census", graphstore.ErrInvalidRow)
			}
			return store.rows.CheckIncomingEdge(snapshot, generation, physical)
		})
		return header, present, err
	}
}

func checkSettledEdgeHeaderIndexes[S comparable, T any](
	ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView,
) (graphstore.TopologyStats, error) {
	stats, topology, err := rows.GetTopologyStats(view.Snapshot, view.Generation)
	if err != nil {
		return stats, err
	}
	incoming, err := rows.HasIncomingEdgeIndex(view.Snapshot, view.Generation)
	if err != nil {
		return stats, err
	}
	ordered, err := rows.Recovery(view.Rows()).HasSourceOrder()
	if err != nil {
		return stats, err
	}
	if !topology || !incoming || !ordered {
		return stats, fmt.Errorf("%w: unprojected Edge requires certified topology and Source order", graphstore.ErrInvalidRow)
	}
	return stats, ctx.Err()
}
