package graphcache

import (
	"context"
	"fmt"
	"math"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/tarp"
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
	ctx context.Context, view *graphstore.ReadView,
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
	stats, err := view.Rows().VerifyTopology(ctx)
	if err != nil {
		return nil, err
	}
	if stats.Edges > uint64(math.MaxInt) {
		return nil, fmt.Errorf("%w: startup Edge count exceeds the supported occupancy", graphstore.ErrInvalidRow)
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

// Startup only counts headers that have a live Source at the fixed sample.
// The expiry writer owns terminal physical headers; its selected degree can
// release a cold finite descriptor that was connected on the original cut.
func (c *GraphCache[S, T]) planStartupEndpointReleaseLocked(ctx context.Context, snap *tarp.Snapshot, gen uint64, edges []graphstore.EdgeExpiry[S]) ([]S, error) {
	if len(edges) == 0 {
		return nil, nil
	}
	terminal := func(yield func(graphstore.EdgeKey[S]) bool) {
		for _, effect := range edges {
			if !yield(effect.Key) {
				return
			}
		}
	}
	topology, err := c.readTerminalEdgeTopology(ctx, snap, gen, terminal)
	if err != nil {
		return nil, err
	}
	var release []S
	err = c.storage.withBorrowedRows(snap, gen, func(view *graphstore.ReadView) (err error) {
		release, err = c.planCertifiedTerminalEndpointReleaseLocked(ctx, view, topology, terminal)
		return err
	})
	return release, err
}

func (c *GraphCache[S, T]) advanceStartupExpiryCutLocked(ctx context.Context, startup *startupEdgeFloorRecovery, selected graphstore.TombstoneWitnesses, removed int) error {
	return c.storage.db.WithReadView(func(view *graphstore.ReadView) error {
		// A nonempty chunk advances one application revision, including
		// when its writer replaces the physical generation.
		if view.Revision != startup.writerCut.revision+1 {
			return fmt.Errorf("%w: private Edge barrier recovery cut drifted after expiry", graphstore.ErrInvalidRow)
		}
		if topology := startup.topology; topology != nil {
			if err := c.advanceStartupEdgeTopologyLocked(ctx, view, topology, selected, removed); err != nil {
				return err
			}
		}
		startup.writerCut = startupEdgeFloorHandoff{generation: view.Generation, revision: view.Revision}
		return nil
	})
}

func (c *GraphCache[S, T]) advanceStartupEdgeTopologyLocked(ctx context.Context, view *graphstore.ReadView,
	topology *startupEdgeTopology, selected graphstore.TombstoneWitnesses, removed int,
) error {
	if view.Lineage() != topology.lineage || view.Snapshot.Sequence() <= topology.sequence {
		return graphstore.ErrGenerationChanged
	}
	vertex, err := view.VertexTombstoneWitness(ctx)
	if err != nil {
		return err
	}
	contribution, err := view.ContributionTombstoneWitness(ctx)
	if err != nil {
		return err
	}
	edge, err := view.EdgeTombstoneWitness(ctx)
	if err != nil {
		return err
	}
	if (graphstore.TombstoneWitnesses{Vertex: vertex, Contribution: contribution, Edge: edge}) != selected {
		return fmt.Errorf("%w: startup expiry floor publications differ from the selected cut", graphstore.ErrInvalidRow)
	}
	stats, ready, err := c.storage.rows.GetTopologyStats(view.Snapshot, view.Generation)
	if err != nil {
		return err
	}
	if !ready || uint64(removed) > topology.stats.Edges || stats.Edges != topology.stats.Edges-uint64(removed) {
		return fmt.Errorf("%w: startup expiry did not publish its terminal Edge delta", graphstore.ErrInvalidRow)
	}
	topology.stats = stats
	topology.generation, topology.revision, topology.sequence = view.Generation, view.Revision, view.Snapshot.Sequence()
	topology.vertex, topology.contribution = vertex, contribution
	return nil
}

// Native initialization writes the first application revision on the same
// generation and lineage. Its subsequent empty index builds are derived
// writes. They need no new application transaction to certify the topology.
type startupEmptyEdgeTopology struct {
	generation, lineage uint64
}

func (c *GraphCache[S, T]) checkStartupEmptyEdgeTopologyLocked(ctx context.Context, view *graphstore.ReadView, topology *startupEmptyEdgeTopology) error {
	store := c.storage
	if view.Generation != topology.generation || view.Lineage() != topology.lineage || view.Revision != 1 ||
		!store.topologyRequired || !store.sourceOrderVerified.Load() {
		return graphstore.ErrGenerationChanged
	}
	vertex, err := view.VertexTombstoneWitness(ctx)
	if err != nil {
		return err
	}
	contribution, err := view.ContributionTombstoneWitness(ctx)
	if err != nil {
		return err
	}
	if !vertex.Certified() || vertex != c.AppliedVertexTombstoneWitness() ||
		!contribution.Certified() || contribution != c.AppliedContributionTombstoneWitness() {
		return graphstore.ErrGenerationChanged
	}
	stats, err := checkSettledEdgeHeaderIndexes(ctx, store.rows, view)
	if err != nil {
		return err
	}
	empty, err := view.Rows().EmptyGraph(ctx)
	if err != nil {
		return err
	}
	if !empty || stats != (graphstore.TopologyStats{}) || store.unprojectedEdgeCount != 0 ||
		c.vertexCountLocked() != 0 || c.edgeCausalEntriesLocked() != 0 || c.vertexCausalIdentityCount != 0 ||
		c.edgeCausalUsageBytes != 0 || c.edgeTombstoneDeadlineBytes != 0 || c.edgeCausalBarriers != nil ||
		c.edgeTombstoneDeadlines.entries != nil || c.edgeTombstoneDeadlines.positions != nil || c.edgeTombstoneDeadlines.peak != 0 {
		return fmt.Errorf("%w: bootstrap storage does not own empty Graph topology", graphstore.ErrInvalidRow)
	}
	return nil
}
