package graphcache

import (
	"context"
	"fmt"
	"math"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/tarp"
)

type settledEdgeHeaderLookup[S comparable] func(EdgeKey[S]) (graphstore.Edge, bool, error)

// UsesSettledUnprojectedEdgeHeaders reports whether the current GraphOnly
// storage cut may serve Edge headers with no compatibility bucket.
func (c *GraphCache[S, T]) UsesSettledUnprojectedEdgeHeaders() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.usesSettledUnprojectedEdgeHeadersLocked()
}

func (c *GraphCache[S, T]) usesSettledUnprojectedEdgeHeadersLocked() bool {
	store := c.storage
	return store != nil && store.settledEdgeHeaderLineage != 0 && store.topologyRequired &&
		store.omitsFiniteIsolatedVertices && !store.limitOmittedVertexPayload &&
		store.sourceOrderVerified.Load() && c.readsCertifiedServingEdgeFloorsLocked()
}

// Check the durable-only occupancy before an accepted writer consumes it.
func (c *GraphCache[S, T]) checkUnprojectedEdgeRetirementsLocked(count int) error {
	if count != 0 && (!c.usesSettledUnprojectedEdgeHeadersLocked() || count > c.storage.unprojectedEdgeCount) {
		return fmt.Errorf("%w: terminal Edges exceed unprojected occupancy", graphstore.ErrInvalidRow)
	}
	return nil
}

// The acknowledged writer proved that this exact temporary bucket still
// has a retained durable header and that no pending effect needs its slot.
func (c *GraphCache[S, T]) reelideSettledEdgeLocked(key EdgeKey[S], bucket *weight, lineage uint64) error {
	store := c.storage
	if !c.usesSettledUnprojectedEdgeHeadersLocked() || store.settledEdgeHeaderLineage != lineage {
		return graphstore.ErrGenerationChanged
	}
	if store.unprojectedEdgeCount == math.MaxInt || c.edges.bucket(key.Tail, key.Head) != bucket {
		return fmt.Errorf("%w: acknowledged Edge does not own its temporary projection", graphstore.ErrInvalidRow)
	}
	c.removeEdgeBucketLocked(key.Tail, key.Head)
	store.unprojectedEdgeCount++
	return nil
}

// The writer borrows its current snapshot with its exact sequence and lineage.
func (c *GraphCache[S, T]) settledWriterEdgeHeaderLookupLocked(
	ctx context.Context, snapshot *tarp.Snapshot, generation uint64,
) settledEdgeHeaderLookup[S] {
	if !c.usesSettledUnprojectedEdgeHeadersLocked() {
		return nil
	}
	return func(key EdgeKey[S]) (header graphstore.Edge, present bool, err error) {
		if err := ctx.Err(); err != nil {
			return header, false, err
		}
		err = c.storage.withBorrowedEdgeFloorCut(ctx, snapshot, generation, func(view *graphstore.ReadView) error {
			header, present, err = c.readSettledUnprojectedEdgeHeaderLocked(ctx, view, key)
			return err
		})
		return header, present, err
	}
}

// The caller owns the graph publication gate and the checked floor cut.
// A mutation prepared on a read view must recheck this proof on its writer.
func (c *GraphCache[S, T]) readSettledUnprojectedEdgeHeaderLocked(
	ctx context.Context, view *graphstore.ReadView, key EdgeKey[S],
) (graphstore.Edge, bool, error) {
	if c.storage == nil {
		return graphstore.Edge{}, false, graphstore.ErrGenerationChanged
	}
	incidence := &c.storage.pendingProtectedIncidence
	incidence.mu.RLock()
	defer incidence.mu.RUnlock()
	return c.readSettledEdgeHeaderWithIncidenceLocked(ctx, view, key)
}

func (c *GraphCache[S, T]) readSettledEdgeHeaderWithIncidenceLocked(
	ctx context.Context, view *graphstore.ReadView, key EdgeKey[S],
) (graphstore.Edge, bool, error) {
	store := c.storage
	if !c.usesSettledUnprojectedEdgeHeadersLocked() || view == nil || view.Database() != store.db ||
		view.Lineage() != store.settledEdgeHeaderLineage {
		return graphstore.Edge{}, false, graphstore.ErrGenerationChanged
	}
	if err := ctx.Err(); err != nil {
		return graphstore.Edge{}, false, err
	}
	physical := graphstore.EdgeKey[S](key)
	if store.hasPendingEdgeFloor(key) || store.pendingEdgeTopology.edits[key].owner != nil ||
		store.hasContributionEdgeDependencyLocked(key) ||
		store.detachedReset(physical) != nil || c.edges.bucket(key.Tail, key.Head) != nil {
		return graphstore.Edge{}, false, errStoredEdgeAddNeedsOwner
	}
	if len(store.pendingProtectedIncidence.byEndpoint[key.Tail][key]) != 0 {
		return graphstore.Edge{}, false, errStoredEdgeAddNeedsOwner
	}
	stats, err := checkSettledEdgeHeaderIndexes(ctx, store.rows, view)
	if err != nil {
		return graphstore.Edge{}, false, err
	}
	header, present, err := store.rows.GetEdge(view.Snapshot, view.Generation, physical)
	if err != nil {
		return graphstore.Edge{}, false, err
	}
	if !present {
		return header, false, store.rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, physical)
	}
	if stats.Edges == 0 || stats.NonemptyTails == 0 {
		return graphstore.Edge{}, false, fmt.Errorf("%w: settled Edge differs from its topology census", graphstore.ErrInvalidRow)
	}
	return header, true, store.rows.CheckIncomingEdge(view.Snapshot, view.Generation, physical)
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
