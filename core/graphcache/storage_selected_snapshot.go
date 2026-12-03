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
	stage          *WholeStateInstall[S, T]
	candidate      *GraphCache[S, T]
	target         *graphstore.Generation
	at             time.Time
	mode           storageRestoreMode
	replayVertices *GraphOnlyReplayVertexProjection[S, T]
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
	stage, err := c.beginReusedStorageGenerationInstall(candidate, base, nil)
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
	return &SelectedStorageRebuild[S, T]{stage: stage, candidate: candidate, target: target, at: at, mode: mode | omission}, nil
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
	defer s.Abort()
	completed := false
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
	if s.replayVertices != nil {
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
	} else if s.replayVertices == nil {
		c.storage.readsSettledEdgeBarrierPoints = readsSettledEdgeBarriers && !s.candidate.storage.recoveryExpired &&
			previous.Edge.Certified() && published.Edge.Certified() && c.readsCertifiedServingEdgeFloorsLocked()
	}
	completed = true
	return nil
}

// Only the GraphOnly routes can borrow the startup's connected omission
// policy. Every selection supplies its own co-published floor witnesses.
func (s *SelectedStorageRebuild[S, T]) qualifySelectedConnectedCut(ctx context.Context, view *graphstore.ReadView,
	previous, published graphstore.TombstoneWitnesses,
) (bool, error) {
	store := s.stage.cache.storage
	if !store.omitsPermanentConnectedVertices || !store.omitsPermanentIsolatedVertices ||
		(s.replayVertices == nil && s.mode&restoreStorageGraphOnlySnapshot == 0) ||
		!previous.Vertex.Certified() || !previous.Edge.Certified() || !published.Vertex.Certified() || !published.Edge.Certified() {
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
	candidate := s.candidate
	if err := candidate.bindStorage(rows, view.Database()); err != nil {
		return false, false, err
	}
	candidate.storage.expectedGeneration = view.Generation
	empty := candidate.wholeStateLocked()
	empty.preserveLifetimeLocked(c)
	empty.vertexHLCHighWater = max(empty.vertexHLCHighWater, len(c.vertexHLC))
	c.installWholeStateLocked(empty)
	c.resetStorageGenerationMaintenanceLocked()
	// All references reachable from the receiver now name the empty
	// projection. The old durable Backup pins do not own its descriptors.
	var connectedCut *graphstore.ReadView
	if omitConnected {
		connectedCut = view
	}
	if err := candidate.restoreStorageRowsFromCut(ctx, rows.Recovery(view.Rows()), s.at, s.mode, nil, connectedCut, deferFloors); err != nil {
		return false, false, err
	}
	omitBarriers = deferFloors.barriers && !candidate.storage.recoveryExpired && candidate.storage.sourceOrderVerified.Load()
	omitDeadlines = deferFloors.deadlines && !candidate.storage.recoveryExpired
	if deferFloors.barriers {
		// Check the canonical D3 membership even when the ordered union
		// can count it without a resident descriptor. If TTL normalization
		// synthesized a floor, preserve that applied postimage on fallback.
		for row, err := range rows.VerifiedEdgeBarriers(ctx, view.Rows(), nil) {
			if err != nil {
				return false, false, err
			}
			if !omitBarriers {
				candidate.recordEdgeCausalBarrierLocked(row.Key.Tail, row.Key.Head, row.Floor.HLC)
			}
		}
	}
	if omitBarriers {
		accounting, err := candidate.collectSelectedEdgeCausalAccounting(ctx, view.Rows(), *census, s.at, func(record graphstore.EdgeCausalRecord[S]) bool {
			key := EdgeKey[S](record.Key)
			header := candidate.appliedEdgeHeaderLocked(key, candidate.edges.bucket(key.Tail, key.Head))
			return header.agreesWithCommitted(record.Header, record.HeaderPresent)
		})
		if err != nil {
			return false, false, err
		}
		candidate.installSelectedEdgeCausalAccountingLocked(accounting)
	} else if deferFloors.deadlines {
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
