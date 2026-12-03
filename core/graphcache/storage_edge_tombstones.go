package graphcache

import (
	"context"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

type appliedEdgeFloorCut struct {
	witness graphstore.EdgeTombstoneWitness
	census  graphstore.EdgeFloorCensus
	oldest  time.Time // Applied deadline after pending D4 edits.
}

func (c *GraphCache[S, T]) readsCertifiedServingEdgeFloorsLocked() bool {
	store := c.storage
	return store != nil && store.expectedGeneration == 0 && !store.recoveryExpired &&
		!store.graphSnapshotReplay && c.appliedEdgeTombstoneWitness().Certified()
}

// CertifyStorageEdgeTombstones records the exact private startup cut after
// normalizing expired rows and completing the ordered deadline projection.
func (c *GraphCache[S, T]) CertifyStorageEdgeTombstones(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.storage == nil || c.storage.recoveryExpired || c.storage.graphSnapshotReplay || c.storage.edgeFloors.Load() != nil {
		return graphstore.ErrGenerationChanged
	}
	startup := c.storage.startupEdgeFloors
	if startup != nil && startup.handoff == nil {
		return graphstore.ErrGenerationChanged
	}
	freshBarrierOmission := startup == nil && c.storage.requestsSettledEdgeBarrierOmission
	freshDeadlineOmission := startup == nil && c.storage.requestsSettledEdgeTombstoneDeadlineOmission
	freshOmission := freshBarrierOmission || freshDeadlineOmission
	emptyTopology := c.storage.startupEmptyEdgeTopology
	if freshOmission {
		if c.storage.db.CommittedRevision() == 0 {
			return graphstore.ErrGenerationChanged
		}
		// The empty topology path requires CompleteStorageRecovery and
		// verifies its Source-order marker on the selected bootstrap cut.
		if emptyTopology == nil {
			if err := c.storage.rows.EnsureSourceOrder(ctx, c.storage.db); err != nil {
				return err
			}
		}
	}
	omitBarriers := freshBarrierOmission || startup != nil && startup.omitBarriers
	omitDeadlines := freshDeadlineOmission || startup != nil && startup.omitDeadlines
	var topology *startupEdgeTopology
	if startup != nil {
		topology = startup.topology
	}
	var certified *appliedEdgeFloorCut
	var lineage uint64
	err := c.storage.db.WithReadView(func(view *graphstore.ReadView) error {
		if err := c.storage.checkReadView(view); err != nil {
			return err
		}
		witness, err := view.EdgeTombstoneWitness(ctx)
		if err != nil {
			return err
		}
		if !witness.Certified() {
			return fmt.Errorf("%w: applied Edge has no certified tombstone projection", graphstore.ErrInvalidRow)
		}
		census, err := view.EdgeFloorCensus(ctx)
		if err != nil {
			return err
		}
		if freshOmission && (c.edges.count() != 0 || census.Barriers != 0 || census.Tombstones != 0) {
			return fmt.Errorf("%w: fresh Edge floor cut is not empty", graphstore.ErrInvalidRow)
		}
		if startup != nil && (view.Generation != startup.handoff.generation || view.Revision != startup.handoff.revision ||
			witness != startup.witness || !sameEdgeFloorCensus(census, startup.normalized)) {
			return fmt.Errorf("%w: omitted Edge floor cut drifted after private recovery", graphstore.ErrInvalidRow)
		}
		if topology != nil {
			if err := c.checkStartupEdgeTopologyHandoffLocked(view, topology); err != nil {
				return err
			}
			lineage = topology.lineage
		} else if emptyTopology != nil {
			if !freshBarrierOmission || !freshDeadlineOmission {
				return graphstore.ErrGenerationChanged
			}
			if err := c.checkStartupEmptyEdgeTopologyLocked(ctx, view, emptyTopology); err != nil {
				return err
			}
			lineage = emptyTopology.lineage
		} else if c.storage.omitsPermanentConnectedVertices && c.storage.topologyRequired {
			topology, err := view.Rows().VerifyTopology(ctx)
			if err != nil {
				return err
			}
			if freshOmission && topology.Edges != 0 {
				return fmt.Errorf("%w: fresh Edge topology is not empty", graphstore.ErrInvalidRow)
			}
		}
		if emptyTopology == nil {
			if err := c.verifyEdgeCausalCensusLocked(ctx, view, census, omitBarriers, omitDeadlines, topology != nil); err != nil {
				return err
			}
		}
		certified = &appliedEdgeFloorCut{witness: witness, census: census, oldest: census.OldestDeadline}
		return nil
	})
	if err != nil {
		return err
	}
	c.storage.requestsSettledEdgeTombstoneDeadlineOmission = omitDeadlines
	c.storage.omitsSettledEdgeTombstoneDeadlines = omitDeadlines
	c.storage.readsSettledEdgeBarrierPoints = omitBarriers
	c.storage.omitsSettledEdgeBarriers = omitBarriers
	c.storage.startupEdgeFloors = nil
	c.storage.startupEmptyEdgeTopology = nil
	c.storage.edgeFloors.Store(certified)
	if lineage != 0 {
		c.storage.settledEdgeHeaderLineage = lineage
	}
	return nil
}

// verifyEdgeCausalCensusLocked checks both per-key projections and the
// cardinality-independent usage that a storage-owning reader will rely on.
func (c *GraphCache[S, T]) verifyEdgeCausalCensusLocked(ctx context.Context, view *graphstore.ReadView, census graphstore.EdgeFloorCensus, omitBarriers, omitDeadlines, omitHeaders bool) error {
	expectedHeaders := c.edges.count()
	if omitHeaders {
		expectedHeaders = c.storage.unprojectedEdgeCount
	}
	var headers, barriers, tombstones, identities int
	var usageBytes, deadlineBytes uint64
	var oldest time.Time
	for record, err := range c.storage.rows.EdgeCausalRecords(ctx, view.Rows()) {
		if err != nil {
			return err
		}
		key := EdgeKey[S](record.Key)
		want := edgeCausalPreimage{
			present: record.HeaderPresent, header: record.Header, barrier: record.Floors.Barrier,
			tombstone: tombstoneEntry{ts: record.Floors.Tombstone.HLC, expiration: record.Floors.Tombstone.Expiration},
		}
		applied := c.appliedEdgePreimageLocked(key, c.edges.bucket(key.Tail, key.Head))
		matchesHeader := applied.agreesWithCommitted(want.header, want.present)
		if omitHeaders {
			matchesHeader = applied.kind == appliedEdgeUnprojected
		}
		if !matchesHeader || !omitBarriers && applied.barrier != want.barrier ||
			!omitDeadlines && !applied.tombstone.matchesFloor(want.tombstone.floor()) {
			return fmt.Errorf("%w: selected Edge differs from the recovered causal state", graphstore.ErrInvalidRow)
		}
		if want.present {
			headers++
		}
		if want.barrier != (hlc.Timestamp{}) {
			barriers++
		}
		if !want.tombstone.expiration.IsZero() {
			tombstones++
			deadlineBytes += edgeTombstoneEstimatedBytes(key)
			if oldest.IsZero() || want.tombstone.expiration.Before(oldest) {
				oldest = want.tombstone.expiration
			}
		}
		if want.state().hasEdgeCausalIdentity() {
			identities++
			usageBytes += causalEdgeEstimatedBytes(key)
		}
	}
	deadlines := &c.edgeTombstoneDeadlines
	deadlineProjectionMatches := deadlines.entries == nil && deadlines.positions == nil && deadlines.peak == 0
	if !omitDeadlines {
		deadlineProjectionMatches = tombstones == deadlines.Len() && oldest.Equal(c.edgeTombstoneMinimumLocked())
	}
	barrierProjectionMatches := barriers == len(c.edgeCausalBarriers)
	if omitBarriers {
		barrierProjectionMatches = c.edgeCausalBarriers == nil
	}
	if headers != expectedHeaders || !barrierProjectionMatches || !deadlineProjectionMatches ||
		identities != c.edgeCausalIdentityCount || usageBytes != c.edgeCausalUsageBytes || deadlineBytes != c.edgeTombstoneDeadlineBytes ||
		uint64(barriers) != census.Barriers ||
		uint64(tombstones) != census.Tombstones || !oldest.Equal(census.OldestDeadline) {
		return fmt.Errorf("%w: selected Edge differs from the recovered causal census", graphstore.ErrInvalidRow)
	}
	return nil
}

// AppliedTombstoneWitnesses collects independently acknowledged floor cuts.
// The mutation or selection owner holds the serving publication gate.
func (c *GraphCache[S, T]) AppliedTombstoneWitnesses() graphstore.TombstoneWitnesses {
	return graphstore.TombstoneWitnesses{
		Vertex:       c.AppliedVertexTombstoneWitness(),
		Contribution: c.AppliedContributionTombstoneWitness(),
		Edge:         c.appliedEdgeTombstoneWitness(),
	}
}

func (c *GraphCache[S, T]) appliedEdgeTombstoneWitness() graphstore.EdgeTombstoneWitness {
	if c.storage != nil {
		if edge := c.storage.edgeFloors.Load(); edge != nil {
			return edge.witness
		}
	}
	return graphstore.EdgeTombstoneWitness{}
}

// VerifyStoredEdgeFloorCapture checks the requested pin against the
// acknowledged Edge floors before the owning publisher releases its cut.
// The caller retains the immutable pin for the subsequent capture.
func (c *GraphCache[S, T]) VerifyStoredEdgeFloorCapture(ctx context.Context, view *graphstore.ReadView) error {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if err := c.StorageError(); err != nil {
		return err
	}
	if view == nil || !c.readsCertifiedServingEdgeFloorsLocked() || view.Database() != c.storage.db || len(c.storage.pendingEdgeFloors) != 0 {
		return graphstore.ErrGenerationChanged
	}
	return c.storage.checkAppliedEdgeTombstoneCut(ctx, view)
}

func (s *storageResidency[S, T]) checkAppliedEdgeTombstoneCut(ctx context.Context, view *graphstore.ReadView) error {
	expected := s.edgeFloors.Load()
	if expected == nil {
		return nil
	}
	found, err := view.EdgeTombstoneWitness(ctx)
	if err != nil {
		return err
	}
	if found != expected.witness {
		return fmt.Errorf("%w: selected Edge floor cut differs from the applied witness", graphstore.ErrInvalidRow)
	}
	census, err := view.EdgeFloorCensus(ctx)
	if err != nil {
		return err
	}
	if census != expected.census {
		return fmt.Errorf("%w: selected Edge floor census differs from the applied witness", graphstore.ErrInvalidRow)
	}
	return nil
}

func (s *storageResidency[S, T]) withBorrowedEdgeFloorCut(ctx context.Context, snapshot *tarp.Snapshot, generation uint64,
	write func(*graphstore.ReadView) error,
) error {
	if fault := s.fault.Load(); fault != nil {
		return *fault
	}
	return s.withBorrowedRows(snapshot, generation, func(view *graphstore.ReadView) error {
		if err := s.checkAppliedEdgeTombstoneCut(ctx, view); err != nil {
			return err
		}
		return write(view)
	})
}

// StorageEdgeTombstonesPublished acknowledges a durable Edge writer or
// generation selection while the serving owner excludes other publications.
func (c *GraphCache[S, T]) StorageEdgeTombstonesPublished(previous, published graphstore.EdgeTombstoneWitness) error {
	return c.acknowledgeEdgeFloorCut(previous, published, nil)
}

func (c *GraphCache[S, T]) acknowledgeEdgeFloorCut(previous, published graphstore.EdgeTombstoneWitness,
	verify func(*graphstore.ReadView, graphstore.EdgeFloorCensus, graphstore.EdgeFloorCensus) error,
) error {
	return c.acknowledgeEdgeFloorCutWithRead(context.Background(), nil, previous, published, verify)
}

func (c *GraphCache[S, T]) acknowledgeEdgeFloorCutWithRead(ctx context.Context,
	selected *graphstore.ReadView, previous, published graphstore.EdgeTombstoneWitness,
	verify func(*graphstore.ReadView, graphstore.EdgeFloorCensus, graphstore.EdgeFloorCensus) error,
) error {
	if !previous.Certified() {
		return nil
	}
	if c.storage == nil {
		return graphstore.ErrGenerationChanged
	}
	c.storage.edgeDeadlineMu.Lock()
	defer c.storage.edgeDeadlineMu.Unlock()
	current := c.storage.edgeFloors.Load()
	if current == nil || current.witness != previous || !published.Certified() {
		return c.storage.fence(fmt.Errorf("%w: Edge floor publication does not acknowledge the applied cut", graphstore.ErrInvalidRow))
	}
	if published == previous && verify == nil {
		return nil
	}
	check := func(view *graphstore.ReadView) error {
		witness, err := view.EdgeTombstoneWitness(ctx)
		if err != nil {
			return err
		}
		if witness != published {
			return fmt.Errorf("%w: Edge floor publication no longer names the selected cut", graphstore.ErrInvalidRow)
		}
		census, err := view.EdgeFloorCensus(ctx)
		if err != nil {
			return err
		}
		if verify != nil {
			if err := verify(view, current.census, census); err != nil {
				return err
			}
		}
		oldest, err := c.storage.edgeMinimumOnCutLocked(ctx, view, census)
		if err != nil {
			return err
		}
		if witness != previous && !c.storage.edgeFloors.CompareAndSwap(current, &appliedEdgeFloorCut{witness: witness, census: census, oldest: oldest}) {
			return fmt.Errorf("%w: Edge floor publication does not acknowledge the applied cut", graphstore.ErrInvalidRow)
		}
		return nil
	}
	var err error
	if selected != nil {
		err = check(selected)
	} else {
		err = c.storage.db.WithReadView(check)
	}
	if err != nil {
		return c.storage.fence(err)
	}
	return nil
}
