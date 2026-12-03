package graphcache

import (
	"context"
	"errors"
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
	})
}

// CompletePinned consumes the exact pin taken under the selector's writer
// gate, or fences the runtime if selection succeeded without obtaining it.
// A later active Service revision leaves this immutable Graph cut valid.
func (s *SelectedStorageRebuild[S, T]) CompletePinned(ctx context.Context, view *graphstore.ReadView, pinErr error) error {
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
	})
}

func (s *SelectedStorageRebuild[S, T]) complete(ctx context.Context, pin func() (*graphstore.ReadView, error)) (err error) {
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
	if s.replayVertices != nil {
		err := s.replayVertices.complete(ctx, view)
		completed = err == nil
		return err
	}

	rows := c.storage.rows
	candidate := s.candidate
	if err := candidate.bindStorage(rows, view.Database()); err != nil {
		return err
	}
	candidate.storage.expectedGeneration = view.Generation
	empty := candidate.wholeStateLocked()
	empty.preserveLifetimeLocked(c)
	empty.vertexHLCHighWater = max(empty.vertexHLCHighWater, len(c.vertexHLC))
	c.installWholeStateLocked(empty)
	c.resetStorageGenerationMaintenanceLocked()
	// All references reachable from the receiver now name the empty
	// projection. The old durable Backup pins do not own its descriptors.
	if err := candidate.restoreStorageRows(ctx, rows.Recovery(view.Rows()), s.at, s.mode, nil); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	next := candidate.wholeStateLocked()
	next.preserveLifetimeLocked(c)
	c.installWholeStateLocked(next)
	c.storageGenerationPublishedLocked(candidate.storage.materializedVertexFloors)
	if err := c.StorageError(); err != nil {
		return err
	}
	completed = true
	return nil
}
