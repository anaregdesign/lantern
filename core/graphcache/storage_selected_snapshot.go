package graphcache

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
)

// SelectedStorageRebuild keeps the old projection untouched through
// the durable selector. After selection its local rebuild retires the old
// descriptors before allocating the new ones. The caller owns the serving
// publication fence until the rebuild has completed.
type SelectedStorageRebuild[S comparable, T any] struct {
	stage            *WholeStateInstall[S, T]
	candidate        *GraphCache[S, T]
	target           *graphstore.Generation
	at               time.Time
	mode             storageRestoreMode
	partitioned      bool
	receiptPartition bool
	replayVertices   *GraphOnlyReplayVertexProjection[S, T]
	detached         *GraphOnlyDetachedProjection[S, T]
}

// GraphOnlyDetachedProjection owns a sealed whole-state candidate without
// reusing any applied descriptors. Its Edge census transfers only after the
// selector acknowledges the exact sealed Graph.
type GraphOnlyDetachedProjection[S comparable, T any] struct {
	receiver           *GraphCache[S, T]
	candidate          *GraphCache[S, T]
	target             *graphstore.Generation
	edge               *graphstore.EdgeFloorCensus
	topology           *graphstore.TopologyStats
	predecessorLineage uint64
	omitsEdgeDeadlines bool
}

// PrepareSealedGraphOnlyDetachedProjection stages a detached replacement for
// a serving owner that verifies pending effects at the selector. A caller
// without durable D3 ownership keeps its ordinary detached path.
func (c *GraphCache[S, T]) PrepareSealedGraphOnlyDetachedProjection(ctx context.Context, rows *graphstore.Rows[S, T],
	target *graphstore.Generation, at time.Time,
) (*GraphOnlyDetachedProjection[S, T], error) {
	c.mu.RLock()
	eligible := c.storage != nil && c.storage.requestsSettledEdgeBarrierOmission &&
		c.readsCertifiedServingEdgeFloorsLocked() && c.searchIndex == nil
	mode := restoreStorageGraphOnlySnapshot | c.storage.vertexOmissionPolicy()
	var lineage uint64
	var omitDeadlines bool
	if eligible && c.usesSettledUnprojectedEdgeHeadersLocked() && c.storage.omitsPermanentConnectedVertices &&
		c.AppliedVertexTombstoneWitness().Certified() && c.AppliedContributionTombstoneWitness().Certified() {
		lineage = c.storage.settledEdgeHeaderLineage
		omitDeadlines = c.storage.requestsSettledEdgeTombstoneDeadlineOmission
	}
	c.mu.RUnlock()
	if !eligible {
		return nil, nil
	}
	candidate := c.NewStorageSnapshotCandidate()
	if !candidate.supportsSparseStorageRestore() {
		return nil, nil
	}
	if err := rows.SealStagedGraph(ctx, target, at); err != nil {
		return nil, err
	}
	p := &GraphOnlyDetachedProjection[S, T]{receiver: c, target: target}
	var retryWithBuckets bool
	restore := func(candidate *GraphCache[S, T], tryTopology bool) error {
		return candidate.restoreStagedStorageFromCut(ctx, rows, target, func(cut graphstore.GenerationRows) error {
			census, err := cut.EdgeFloorCensus(ctx)
			if err != nil {
				return err
			}
			restoreMode := mode
			omitHeaders := tryTopology && (census.OldestDeadline.IsZero() || at.Before(census.OldestDeadline))
			deferFloors := restoreEdgeFloorDeferral{barriers: true, deadlines: omitHeaders && omitDeadlines}
			if omitHeaders {
				restoreMode |= restoreStorageOmitSelectedEdgeHeaders
			}
			recovery := rows.Recovery(cut)
			if err := candidate.restoreStorageRowsFromCut(ctx, recovery, at, restoreMode, nil, nil, deferFloors); err != nil {
				return err
			}
			if omitHeaders && candidate.storage.recoveryExpired {
				// The compatibility candidate owns locally normalized rows.
				retryWithBuckets = true
				return nil
			}
			candidate.storage.omitsPermanentIsolatedVertices = mode.sparse()
			candidate.storage.omitsFiniteIsolatedVertices = mode.finite()
			omit := !candidate.storage.recoveryExpired && candidate.storage.sourceOrderVerified.Load()
			if omitHeaders {
				// Sealing verified the full topology. Its Graph rows can no
				// longer change, so this read needs only the certified census.
				stats, ready, err := recovery.GetTopologyStats()
				if err != nil {
					return err
				}
				if !omit || !ready || stats.Edges != uint64(candidate.storage.unprojectedEdgeCount) || candidate.edges.count() != 0 {
					return fmt.Errorf("%w: sealed detached Edge census differs from its topology", graphstore.ErrInvalidRow)
				}
				p.topology, p.predecessorLineage = &stats, lineage
				p.omitsEdgeDeadlines = deferFloors.deadlines
			}
			if err := candidate.restoreSelectedEdgeBarriers(ctx, cut, census, at, omit, omitHeaders); err != nil {
				return err
			}
			if omit {
				p.edge = &census
			}
			p.candidate = candidate
			return nil
		})
	}
	if err := restore(candidate, lineage != 0); err != nil {
		return nil, err
	}
	if retryWithBuckets {
		if err := restore(c.NewStorageSnapshotCandidate(), false); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// Candidate supplies the detached projection for the serving owner's policy.
func (p *GraphOnlyDetachedProjection[S, T]) Candidate() *GraphCache[S, T] { return p.candidate }

// Begin reserves the receiver's original projection until this sealed
// candidate has been selected. Abort restores the old state under the same
// graph lock as the ordinary detached install.
func (p *GraphOnlyDetachedProjection[S, T]) Begin(c *GraphCache[S, T], target *graphstore.Generation) (*SelectedStorageRebuild[S, T], error) {
	if p == nil || p.receiver != c || p.target != target {
		return nil, graphstore.ErrGenerationChanged
	}
	stage, err := c.beginWholeStateInstall(p.candidate, nil, target, p.predecessorLineage)
	if err != nil {
		return nil, err
	}
	if err := c.StorageError(); err != nil {
		stage.Abort()
		return nil, err
	}
	return &SelectedStorageRebuild[S, T]{stage: stage, candidate: p.candidate, target: target, detached: p}, nil
}

// BeginSelectedGraphOnlyStorageRebuild reserves the same live Graph locks as
// an equivalent install but expects a separately verified replacement image.
// Abort leaves the old projection in place until the selector has succeeded.
func (c *GraphCache[S, T]) BeginSelectedGraphOnlyStorageRebuild(
	base *ColdVertexSnapshotBase, target *graphstore.Generation, at time.Time,
) (*SelectedStorageRebuild[S, T], error) {
	return c.beginSelectedStorageRebuild(c.NewStorageSnapshotCandidate(), base, target, at, restoreStorageGraphOnlySnapshot)
}

// BeginSelectedReceiptStorageRebuild reserves the Receipt projection using
// the receiver's storage policy. The incoming codec supplies its empty cache.
func (c *GraphCache[S, T]) BeginSelectedReceiptStorageRebuild(
	candidate *GraphCache[S, T], base *ColdVertexSnapshotBase, target *graphstore.Generation, at time.Time,
) (*SelectedStorageRebuild[S, T], error) {
	return c.beginSelectedStorageRebuild(candidate, base, target, at, restoreStorageDefault)
}

func (c *GraphCache[S, T]) beginSelectedStorageRebuild(
	candidate *GraphCache[S, T], base *ColdVertexSnapshotBase, target *graphstore.Generation, at time.Time, mode storageRestoreMode,
) (*SelectedStorageRebuild[S, T], error) {
	if base == nil || target == nil || base.db != target.Database() || at.IsZero() || candidate == nil || candidate == c {
		return nil, graphstore.ErrGenerationChanged
	}
	candidate.mu.RLock()
	empty := candidate.storage == nil && candidate.vertices.Count() == 0 && candidate.edges.count() == 0
	supportsSparse := candidate.supportsSparseStorageRestore()
	candidate.mu.RUnlock()
	if !empty {
		return nil, graphstore.ErrGenerationChanged
	}
	if !base.reuseDescriptors && base.edgePartition == nil {
		return nil, fmt.Errorf("%w: selected rebuild has no certified storage projection", graphstore.ErrGenerationChanged)
	}
	stage, err := c.beginWholeStateInstall(candidate, base, nil, 0)
	if err != nil {
		return nil, err
	}
	if err := c.StorageError(); err != nil {
		stage.Abort()
		return nil, err
	}
	omission := c.storage.vertexOmissionPolicy()
	if c.storage.graphSnapshotReplay || omission.sparse() && !supportsSparse {
		stage.Abort()
		return nil, graphstore.ErrGenerationChanged
	}
	partition := base.edgePartition
	receiptPartition := partition != nil && mode == restoreStorageDefault
	if mode == restoreStorageDefault && (!receiptPartition || !c.storage.receiptVertexHeaders) {
		omission &^= restoreStorageOmitFiniteConnected
	}
	if partition != nil || c.storage.settledEdgeHeaderLineage != 0 {
		var matches bool
		if base.coveredAddReplacement == nil {
			matches = c.cleanUnprojectedEdgeSnapshotLocked()
		} else {
			matches = mode == restoreStorageGraphOnlySnapshot && base.coveredAddReplacement(c)
		}
		if partition == nil || !matches ||
			receiptPartition && !completeSelectedTopologyWitnesses(c.AppliedTombstoneWitnesses()) ||
			partition.lineage != c.storage.settledEdgeHeaderLineage ||
			partition.unprojected != c.storage.unprojectedEdgeCount || partition.projected != c.edges.count() {
			stage.Abort()
			return nil, graphstore.ErrGenerationChanged
		}
	}
	if receiptPartition {
		// The codec supplies an empty cache. Carry forward the receiver's
		// verified Contribution-floor ownership into the private rebuild.
		if err := candidate.EnableDurableContributionTombstoneRecovery(); err != nil {
			stage.Abort()
			return nil, err
		}
	}
	return &SelectedStorageRebuild[S, T]{stage: stage, candidate: candidate, target: target, at: at,
		mode: mode | omission, partitioned: partition != nil, receiptPartition: receiptPartition}, nil
}

func completeSelectedTopologyWitnesses(witnesses graphstore.TombstoneWitnesses) bool {
	return witnesses.Vertex.Certified() && witnesses.Contribution.Certified() && witnesses.Edge.Certified()
}

// Abort releases the held cut without touching the projection.
func (s *SelectedStorageRebuild[S, T]) Abort() {
	s.stage.Abort()
}

// Complete reads the one exactly selected Graph. A failure after the confirmed
// marker fences this runtime, so the committed rows can be recovered on reopen.
func (s *SelectedStorageRebuild[S, T]) Complete(ctx context.Context) error {
	return s.complete(ctx, func() (*graphstore.ReadView, error) {
		return s.target.PinSelectedSealedGraph(ctx)
	}, graphstore.TombstoneWitnesses{}, graphstore.TombstoneWitnesses{})
}

// CompletePinned consumes the exact pin taken under the selector's writer
// gate, or fences the runtime if selection succeeded without obtaining it.
// A later active Service revision leaves this immutable Graph cut valid.
func (s *SelectedStorageRebuild[S, T]) CompletePinned(ctx context.Context, view *graphstore.ReadView, pinErr error) error {
	return s.CompletePinnedWithTombstoneWitnesses(ctx, view, pinErr, graphstore.TombstoneWitnesses{}, graphstore.TombstoneWitnesses{})
}

// CompletePinnedWithTombstoneWitnesses adopts the replacement projection and
// its certified floor witnesses under the same publication fence and read pin.
func (s *SelectedStorageRebuild[S, T]) CompletePinnedWithTombstoneWitnesses(ctx context.Context, view *graphstore.ReadView, pinErr error,
	previous, published graphstore.TombstoneWitnesses,
) error {
	if s.stage.closed && view != nil {
		return errors.Join(graphstore.ErrGenerationChanged, view.Close())
	}
	return s.complete(ctx, func() (*graphstore.ReadView, error) {
		if pinErr != nil {
			return view, pinErr
		}
		if !s.target.MatchesSelectedRead(view) {
			return view, graphstore.ErrGenerationChanged
		}
		return view, nil
	}, previous, published)
}

func (s *SelectedStorageRebuild[S, T]) complete(ctx context.Context, pin func() (*graphstore.ReadView, error),
	previous, published graphstore.TombstoneWitnesses,
) (err error) {
	if s.stage.closed {
		return graphstore.ErrGenerationChanged
	}
	c := s.stage.cache
	completed := false
	defer func() {
		if completed && s.detached != nil {
			s.stage.Commit()
		} else {
			s.Abort()
		}
	}()
	defer func() {
		if !completed {
			if err == nil {
				_ = c.storage.fence(errors.New("graphcache: committed Snapshot projection rebuild interrupted"))
			} else {
				_ = c.storage.fence(err)
			}
		}
	}()
	view, err := pin()
	if view != nil {
		defer func() {
			if closeErr := view.Close(); closeErr != nil {
				completed = false
				err = errors.Join(err, closeErr)
			}
		}()
	}
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.receiptPartition &&
		(!completeSelectedTopologyWitnesses(previous) || !completeSelectedTopologyWitnesses(published)) {
		return fmt.Errorf("%w: selected Receipt topology requires all floor witnesses", graphstore.ErrInvalidRow)
	}
	if previous.Certified() {
		if previous != c.AppliedTombstoneWitnesses() {
			return fmt.Errorf("%w: selected Graph has a different predecessor floor cut", graphstore.ErrInvalidRow)
		}
		if err := checkSelectedVertexAndContributionWitnesses(ctx, view, previous, published); err != nil {
			return err
		}
	}
	omitConnected, err := s.qualifySelectedConnectedCut(ctx, view, previous, published)
	if err != nil {
		return err
	}
	readsSettledEdgeBarriers := c.storage.readsSettledEdgeBarrierPoints
	omittedEdgeBarriers := c.storage.omitsSettledEdgeBarriers
	var omittedEdgeDeadlines bool
	if s.detached != nil {
		omittedEdgeBarriers = s.detached.edge != nil
		omittedEdgeDeadlines = s.detached.omitsEdgeDeadlines
		if omittedEdgeBarriers {
			census, err := selectedEdgeFloorCensus(ctx, view, previous.Edge, published.Edge)
			if err != nil {
				return err
			}
			if census == nil || *census != *s.detached.edge {
				return fmt.Errorf("%w: selected Edge floors differ from the sealed detached candidate", graphstore.ErrInvalidRow)
			}
		}
		if topology := s.detached.topology; topology != nil {
			if !previous.Vertex.Certified() || !previous.Contribution.Certified() ||
				!published.Vertex.Certified() || !published.Contribution.Certified() {
				return fmt.Errorf("%w: sealed detached topology requires selected floor witnesses", graphstore.ErrInvalidRow)
			}
			stats, ready, err := c.storage.rows.GetTopologyStats(view.Snapshot, view.Generation)
			if err != nil {
				return err
			}
			if !ready || stats != *topology {
				return fmt.Errorf("%w: selected Edge topology differs from the sealed detached candidate", graphstore.ErrInvalidRow)
			}
		}
		// Install the candidate's Vertex floor policy before acknowledging
		// the witnesses, and keep the Graph locks through that transition.
		s.stage.finishStorageGenerationLocked()
		err = c.StorageError()
	} else if s.replayVertices != nil {
		if omittedEdgeBarriers {
			census, err := selectedEdgeFloorCensus(ctx, view, previous.Edge, published.Edge)
			if err != nil {
				return err
			}
			accounting := s.replayVertices.edgeCausal
			if census == nil || accounting == nil || *census != accounting.census {
				return fmt.Errorf("%w: selected Edge floors do not acknowledge replay ownership", graphstore.ErrInvalidRow)
			}
		}
		err = s.replayVertices.complete(ctx, view, omitConnected)
		if err == nil && !omittedEdgeBarriers {
			c.storageGenerationPublishedLocked(materializedVertexFloors{})
			err = c.StorageError()
		}
	} else {
		omittedEdgeBarriers, omittedEdgeDeadlines, err = s.rebuildSelected(ctx, view, omitConnected, previous.Edge, published.Edge)
	}
	if err != nil {
		return err
	}
	if err := c.acknowledgeSelectedStorageFloorsLocked(ctx, view, previous, published); err != nil {
		return err
	}
	if s.replayVertices != nil {
		if omittedEdgeBarriers {
			// The sealed export owns the scratch's acknowledged postimages.
			// Close scratch only after that exact cut owns serving reads.
			c.storageGenerationPublishedLocked(materializedVertexFloors{})
			if err := c.StorageError(); err != nil {
				return err
			}
		}
	} else {
		c.storage.omitsSettledEdgeTombstoneDeadlines = omittedEdgeDeadlines
	}
	if omittedEdgeBarriers {
		if !c.readsCertifiedServingEdgeFloorsLocked() || c.edgeCausalBarriers != nil {
			return fmt.Errorf("%w: selected Graph cannot serve omitted Edge barriers", graphstore.ErrInvalidRow)
		}
		c.storage.omitsSettledEdgeBarriers = true
		c.storage.readsSettledEdgeBarrierPoints = true
	} else if s.detached == nil && s.replayVertices == nil {
		c.storage.readsSettledEdgeBarrierPoints = readsSettledEdgeBarriers && !s.candidate.storage.recoveryExpired &&
			previous.Edge.Certified() && published.Edge.Certified() && c.readsCertifiedServingEdgeFloorsLocked()
	}
	if s.partitioned {
		c.storage.settledEdgeHeaderLineage = s.candidate.storage.settledEdgeHeaderLineage
		c.storage.unprojectedEdgeCount = s.candidate.storage.unprojectedEdgeCount
	}
	if s.detached != nil && s.detached.topology != nil {
		c.storage.settledEdgeHeaderLineage = view.Lineage()
		c.storage.unprojectedEdgeCount = s.candidate.storage.unprojectedEdgeCount
	}
	if s.replayVertices != nil && s.replayVertices.durableEdgeBase {
		c.storage.settledEdgeHeaderLineage = view.Lineage()
	}
	completed = true
	return nil
}

// A GraphOnly replacement or a partitioned Receipt replacement may carry
// forward the previously qualified connected omission policy. The selected
// cut must supply its own co-published floor witnesses.
func (s *SelectedStorageRebuild[S, T]) qualifySelectedConnectedCut(ctx context.Context, view *graphstore.ReadView,
	previous, published graphstore.TombstoneWitnesses,
) (bool, error) {
	store := s.stage.cache.storage
	graphOnly := s.replayVertices != nil || s.mode&restoreStorageGraphOnlySnapshot != 0
	if !store.omitsPermanentConnectedVertices || !store.omitsPermanentIsolatedVertices ||
		(!graphOnly && !s.receiptPartition) ||
		!previous.Vertex.Certified() || !previous.Edge.Certified() || !published.Vertex.Certified() || !published.Edge.Certified() {
		return false, nil
	}
	if s.replayVertices != nil && s.replayVertices.contributions != nil &&
		(!previous.Contribution.Certified() || !published.Contribution.Certified()) {
		return false, nil
	}
	// The selected Vertex witness was already checked above. Check Edge's
	// witness before the old map is released or a descriptor is omitted.
	edge, err := view.EdgeTombstoneWitness(ctx)
	if err != nil {
		return false, err
	}
	if edge != published.Edge {
		return false, fmt.Errorf("%w: selected Graph has a different Edge floor cut", graphstore.ErrInvalidRow)
	}
	return true, nil
}

func (s *SelectedStorageRebuild[S, T]) rebuildSelected(
	ctx context.Context, view *graphstore.ReadView, omitConnected bool, previous, published graphstore.EdgeTombstoneWitness,
) (omitBarriers, omitDeadlines bool, err error) {
	c := s.stage.cache
	var census *graphstore.EdgeFloorCensus
	var deferFloors restoreEdgeFloorDeferral
	omitCertifiedBarriers := c.storage.requestsSettledEdgeBarrierOmission || c.storage.omitsSettledEdgeBarriers
	if omitCertifiedBarriers || c.storage.requestsSettledEdgeTombstoneDeadlineOmission {
		census, err = selectedEdgeFloorCensus(ctx, view, previous, published)
		if err != nil {
			return false, false, err
		}
		if c.storage.requestsSettledEdgeTombstoneDeadlineOmission && census == nil {
			return false, false, fmt.Errorf("%w: selected Graph does not acknowledge Edge deadline ownership", graphstore.ErrInvalidRow)
		}
		if census != nil && (census.OldestDeadline.IsZero() || s.at.Before(census.OldestDeadline)) {
			deferFloors.barriers = omitCertifiedBarriers
			deferFloors.deadlines = c.storage.requestsSettledEdgeTombstoneDeadlineOmission
		}
	}
	rows := c.storage.rows
	recovery := rows.Recovery(view.Rows())
	useDurableVertexBarriers := c.storage.tracksVertexBarrierEdits()
	if useDurableVertexBarriers && !s.target.SelectedGraphNormalizedAt(view, s.at) {
		// An elapsed Vertex can synthesize a D3 absent from the selected
		// Graph. Only keep D3 wholly durable when this sealed cut needs no
		// such normalization at the rebuild's application time.
		for _, err := range recovery.ExpiredVertices(ctx, s.at) {
			if err != nil {
				return false, false, err
			}
			useDurableVertexBarriers = false
			break
		}
	}
	candidate := s.candidate
	var connectedCut *graphstore.ReadView
	if omitConnected {
		connectedCut = view
	}
	mode := s.mode
	var stats graphstore.TopologyStats
	if s.partitioned {
		if census == nil {
			return false, false, fmt.Errorf("%w: selected Edge topology has no acknowledged floor cut", graphstore.ErrInvalidRow)
		}
		if s.receiptPartition {
			// The Receipt planner sealed the entire hidden Graph, including
			// this topology, before the final Receipt/Origin selector.
			var ready bool
			stats, ready, err = rows.GetTopologyStats(view.Snapshot, view.Generation)
			if err == nil && !ready {
				err = fmt.Errorf("%w: sealed Receipt Graph has no topology stats", graphstore.ErrInvalidRow)
			}
		} else {
			stats, err = view.Rows().VerifyTopology(ctx)
		}
		if err != nil {
			return false, false, err
		}
		if omitConnected && deferFloors.barriers {
			mode |= restoreStorageOmitSelectedEdgeHeaders
		}
	}
	empty := candidate.wholeStateLocked()
	empty.preserveLifetimeLocked(c)
	empty.vertexHLCHighWater = max(empty.vertexHLCHighWater, len(c.vertexHLC))
	c.installWholeStateLocked(empty)
	c.resetStorageGenerationMaintenanceLocked()
	// All references reachable from the receiver now name the empty
	// projection. The old durable Backup pins do not own its descriptors.
	restore := func(candidate *GraphCache[S, T], mode storageRestoreMode) error {
		if err := candidate.bindStorage(rows, view.Database()); err != nil {
			return err
		}
		candidate.storage.expectedGeneration = view.Generation
		candidate.storage.trackVertexBarrierEdits = useDurableVertexBarriers
		return candidate.restoreStorageRowsFromCut(ctx, recovery, s.at, mode, nil, connectedCut, deferFloors)
	}
	if err := restore(candidate, mode); err != nil {
		return false, false, err
	}
	if mode&restoreStorageOmitSelectedEdgeHeaders != 0 {
		if candidate.storage.recoveryExpired {
			// Normalization may synthesize local floors or remove a physical
			// header. Restore that compatibility postimage in a fresh cache.
			candidate = candidate.NewStorageSnapshotCandidate()
			s.candidate = candidate
			if err := restore(candidate, s.mode); err != nil {
				return false, false, err
			}
		} else {
			if stats.Edges != uint64(candidate.storage.unprojectedEdgeCount) || candidate.edges.count() != 0 {
				return false, false, fmt.Errorf("%w: selected unprojected Edge census differs from its topology", graphstore.ErrInvalidRow)
			}
			candidate.storage.settledEdgeHeaderLineage = view.Lineage()
		}
	}
	omitBarriers = deferFloors.barriers && !candidate.storage.recoveryExpired && candidate.storage.sourceOrderVerified.Load()
	omitDeadlines = deferFloors.deadlines && !candidate.storage.recoveryExpired
	if deferFloors.barriers {
		if err := candidate.restoreSelectedEdgeBarriers(ctx, view.Rows(), *census, s.at, omitBarriers, candidate.storage.settledEdgeHeaderLineage != 0); err != nil {
			return false, false, err
		}
	}
	if !omitBarriers && deferFloors.deadlines {
		if err := candidate.restoreSelectedEdgeDeadlines(ctx, view, *census, omitDeadlines); err != nil {
			return false, false, err
		}
	}
	if err := ctx.Err(); err != nil {
		return false, false, err
	}
	next := candidate.wholeStateLocked()
	next.preserveLifetimeLocked(c)
	c.installWholeStateLocked(next)
	c.storageGenerationPublishedLocked(candidate.storage.materializedVertexFloors)
	return omitBarriers, omitDeadlines, c.StorageError()
}

// Materialize the selected D3 only when TTL normalization made the applied
// image differ from its physical rows.
func (c *GraphCache[S, T]) restoreSelectedEdgeBarriers(ctx context.Context, cut graphstore.GenerationRows,
	census graphstore.EdgeFloorCensus, at time.Time, omit, unprojected bool,
) error {
	rows := c.storage.rows
	for row, err := range rows.VerifiedEdgeBarriers(ctx, cut, nil) {
		if err != nil {
			return err
		}
		if !omit {
			c.recordEdgeCausalBarrierLocked(row.Key.Tail, row.Key.Head, row.Floor.HLC)
		}
	}
	if !omit {
		return ctx.Err()
	}
	expectedHeaders := c.edges.count() + c.storage.unprojectedEdgeCount
	accounting, err := c.collectSelectedEdgeCausalAccounting(ctx, cut, census, at, expectedHeaders, func(record graphstore.EdgeCausalRecord[S]) bool {
		key := EdgeKey[S](record.Key)
		header := c.appliedEdgeHeaderLocked(key, c.edges.bucket(key.Tail, key.Head))
		if unprojected {
			return header.kind == appliedEdgeUnprojected
		}
		return header.agreesWithCommitted(record.Header, record.HeaderPresent)
	})
	if err != nil {
		return err
	}
	c.installSelectedEdgeCausalAccountingLocked(accounting)
	return nil
}

// A certified selection must name its co-published Edge witness on this pin.
func selectedEdgeFloorCensus(ctx context.Context, view *graphstore.ReadView,
	previous, published graphstore.EdgeTombstoneWitness,
) (*graphstore.EdgeFloorCensus, error) {
	if !previous.Certified() || !published.Certified() {
		return nil, nil
	}
	witness, err := view.EdgeTombstoneWitness(ctx)
	if err != nil {
		return nil, err
	}
	if witness != published {
		return nil, fmt.Errorf("%w: selected Graph has a different Edge floor cut", graphstore.ErrInvalidRow)
	}
	census, err := view.EdgeFloorCensus(ctx)
	if err != nil {
		return nil, err
	}
	return &census, nil
}

// The base restore deferred D4 until any normalization became known. Keep
// exact logical counts in either case, building a heap if this cut normalized.
func (c *GraphCache[S, T]) restoreSelectedEdgeDeadlines(ctx context.Context, view *graphstore.ReadView,
	expected graphstore.EdgeFloorCensus, omit bool,
) error {
	var streamed graphstore.EdgeFloorCensus
	for row, err := range c.storage.rows.VerifiedEdgeTombstones(ctx, view.Rows()) {
		if err != nil {
			return err
		}
		noteRecoveredEdgeFloors(&streamed, graphstore.EdgeCausalFloors{Tombstone: row.Floor})
		key := EdgeKey[S]{Tail: row.Key.Tail, Head: row.Key.Head}
		if omit {
			c.accountEdgeTombstoneDeadlineLocked(key, time.Time{}, row.Floor.Expiration)
			c.updateEdgeCausalIdentityLocked(key, c.edgeHasCausalStateLocked(key), true)
		} else {
			c.setEdgeTombstoneLocked(key.Tail, key.Head, row.Floor.HLC, row.Floor.Expiration)
		}
	}
	streamed.Barriers = uint64(len(c.edgeCausalBarriers))
	if streamed.Tombstones != expected.Tombstones || !streamed.OldestDeadline.Equal(expected.OldestDeadline) ||
		omit && streamed.Barriers != expected.Barriers {
		return fmt.Errorf("%w: selected Edge floors do not match their certified census", graphstore.ErrInvalidRow)
	}
	return ctx.Err()
}

func checkSelectedVertexAndContributionWitnesses(ctx context.Context, view *graphstore.ReadView,
	previous, published graphstore.TombstoneWitnesses,
) error {
	if previous.Vertex.Certified() {
		witness, err := view.VertexTombstoneWitness(ctx)
		if err != nil {
			return err
		}
		if !witness.Certified() || witness != published.Vertex {
			return fmt.Errorf("%w: selected Graph has a different Vertex floor cut", graphstore.ErrInvalidRow)
		}
	}
	if previous.Contribution.Certified() {
		witness, err := view.ContributionTombstoneWitness(ctx)
		if err != nil {
			return err
		}
		if !witness.Certified() || witness != published.Contribution {
			return fmt.Errorf("%w: selected Graph has a different Contribution floor cut", graphstore.ErrInvalidRow)
		}
	}
	return nil
}

func (c *GraphCache[S, T]) acknowledgeSelectedStorageFloorsLocked(ctx context.Context, view *graphstore.ReadView,
	previous, published graphstore.TombstoneWitnesses,
) error {
	if !previous.Certified() {
		return nil
	}
	if err := c.StorageVertexTombstonesPublished(previous.Vertex, published.Vertex); err != nil {
		return err
	}
	c.releaseSettledVertexTombstoneHeapLocked()
	if err := c.acknowledgeEdgeFloorCutWithRead(ctx, view, previous.Edge, published.Edge, nil); err != nil {
		return err
	}
	if err := c.acknowledgeContributionWitness(previous.Contribution, published.Contribution); err != nil {
		return err
	}
	if !previous.Contribution.Certified() || c.storage.recoveryExpired || c.durableContributionTombstones.active {
		return nil
	}
	return c.releaseSettledContributionTombstonesLocked(ctx, view, false)
}
