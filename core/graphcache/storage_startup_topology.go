package graphcache

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
)

// The private startup rebuild retains no Edge buckets. It can publish that
// projection only while the exact verified physical and application cut owns
// the normalized topology and all three tombstone families.
type startupEdgeTopology struct {
	stats                graphstore.TopologyStats
	generation, revision uint64
	sequence, lineage    uint64
	vertex               graphstore.VertexTombstoneWitness
	contribution         graphstore.ContributionTombstoneWitness
}

func (p *startupEdgeTopology) matches(view *graphstore.ReadView) bool {
	return view != nil && view.Snapshot != nil && view.Generation == p.generation && view.Revision == p.revision &&
		view.Snapshot.Sequence() == p.sequence && view.Lineage() == p.lineage
}

func (c *GraphCache[S, T]) qualifyStartupEdgeTopologyLocked(
	ctx context.Context, view *graphstore.ReadView, recovery graphstore.RecoveryRows[S, T], at time.Time,
) (*startupEdgeTopology, error) {
	store := c.storage
	floors := store.startupEdgeFloors
	if view.Revision == 0 || floors == nil || !floors.omitBarriers || !floors.omitDeadlines ||
		!c.dict.edgeOnly || !c.restoreDurableContributionTombstones {
		return nil, nil
	}
	incoming, err := store.rows.HasIncomingEdgeIndex(view.Snapshot, view.Generation)
	if err != nil || !incoming {
		return nil, err
	}
	topology, err := store.rows.HasTopologyStats(view.Snapshot, view.Generation)
	if err != nil || !topology {
		return nil, err
	}
	census, err := view.EdgeFloorCensus(ctx)
	if err != nil || startupDeadlineElapsed(at, census.OldestDeadline) {
		return nil, err
	}
	oldest, certified, err := recovery.OldestVertexTombstoneDeadline(ctx)
	if err != nil || !certified || startupDeadlineElapsed(at, oldest) {
		return nil, err
	}
	oldest, certified, err = recovery.OldestContributionTombstoneDeadline(ctx)
	if err != nil || !certified || startupDeadlineElapsed(at, oldest) {
		return nil, err
	}
	for _, err := range recovery.ExpiredVertices(ctx, at) {
		return nil, err
	}
	var headers uint64
	for entry, err := range recovery.Edges(ctx, at) {
		if err != nil || entry.Expired || entry.Count == 0 {
			return nil, err
		}
		headers++
	}
	stats, err := view.Rows().VerifyTopology(ctx)
	if err != nil {
		return nil, err
	}
	if stats.Edges != headers || stats.Edges > uint64(math.MaxInt) {
		return nil, fmt.Errorf("%w: startup Edge rows differ from verified topology totals", graphstore.ErrInvalidRow)
	}
	vertex, err := view.VertexTombstoneWitness(ctx)
	if err != nil || !vertex.Certified() {
		return nil, err
	}
	contribution, err := view.ContributionTombstoneWitness(ctx)
	if err != nil || !contribution.Certified() {
		return nil, err
	}
	return &startupEdgeTopology{
		stats: stats, generation: view.Generation, revision: view.Revision,
		sequence: view.Snapshot.Sequence(), lineage: view.Lineage(), vertex: vertex, contribution: contribution,
	}, nil
}

func startupDeadlineElapsed(at, deadline time.Time) bool {
	return !deadline.IsZero() && !at.Before(deadline)
}

func (c *GraphCache[S, T]) checkStartupEdgeTopologyHandoffLocked(view *graphstore.ReadView, topology *startupEdgeTopology) error {
	store := c.storage
	if !topology.matches(view) || !store.topologyRequired || !store.sourceOrderVerified.Load() ||
		c.AppliedVertexTombstoneWitness() != topology.vertex || c.AppliedContributionTombstoneWitness() != topology.contribution {
		return graphstore.ErrGenerationChanged
	}
	if c.edges.count() != 0 || uint64(store.unprojectedEdgeCount) != topology.stats.Edges {
		return fmt.Errorf("%w: startup Edge occupancy differs from verified topology", graphstore.ErrInvalidRow)
	}
	return nil
}
