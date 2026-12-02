package graphcache

import (
	"context"
	"errors"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
)

// SelectedGraphOnlyStorageRebuild keeps the old projection untouched through
// the durable selector. After selection its local rebuild retires the old
// descriptors before allocating the new ones. The caller owns the serving
// publication fence until the rebuild has completed.
type SelectedGraphOnlyStorageRebuild[S comparable, T any] struct {
	stage     *WholeStateInstall[S, T]
	candidate *GraphCache[S, T]
	target    *graphstore.Generation
	at        time.Time
}

// BeginSelectedGraphOnlyStorageRebuild reserves the same live Graph locks as
// an equivalent install but expects a separately verified replacement image.
// Abort leaves the old projection in place until the selector has succeeded.
func (c *GraphCache[S, T]) BeginSelectedGraphOnlyStorageRebuild(
	base *ColdVertexSnapshotBase, target *graphstore.Generation, at time.Time,
) (*SelectedGraphOnlyStorageRebuild[S, T], error) {
	if base == nil || target == nil || base.db != target.Database() || at.IsZero() {
		return nil, graphstore.ErrGenerationChanged
	}
	candidate := c.NewStorageSnapshotCandidate()
	stage, err := c.beginReusedStorageGenerationInstall(candidate, base, nil)
	if err != nil {
		return nil, err
	}
	if err := c.StorageError(); err != nil {
		stage.Abort()
		return nil, err
	}
	if c.storage.graphSnapshotReplay {
		stage.Abort()
		return nil, graphstore.ErrGenerationChanged
	}
	return &SelectedGraphOnlyStorageRebuild[S, T]{stage: stage, candidate: candidate, target: target, at: at}, nil
}

// Abort releases the held cut without touching the projection.
func (s *SelectedGraphOnlyStorageRebuild[S, T]) Abort() {
	s.stage.Abort()
}

// Complete reads the one exactly selected Graph. A failure after the confirmed
// marker fences this runtime, so the committed rows can be recovered on reopen.
func (s *SelectedGraphOnlyStorageRebuild[S, T]) Complete(ctx context.Context) (err error) {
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
	view, err := s.target.PinSelectedSealedGraph(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := view.Close(); closeErr != nil {
			completed = false
			err = errors.Join(err, closeErr)
		}
	}()

	rows := c.storage.rows
	candidate := s.candidate
	if err := candidate.bindStorage(rows, view.Database()); err != nil {
		return err
	}
	candidate.storage.expectedGeneration = view.Generation
	mode := restoreStorageGraphOnlySnapshot | c.storage.vertexOmissionPolicy()
	empty := candidate.wholeStateLocked()
	empty.preserveLifetimeLocked(c)
	empty.vertexHLCHighWater = max(empty.vertexHLCHighWater, len(c.vertexHLC))
	c.installWholeStateLocked(empty)
	c.resetStorageGenerationMaintenanceLocked()
	// All references reachable from the receiver now name the empty
	// projection. The old durable Backup pins do not own its descriptors.
	if err := candidate.restoreStorageRows(ctx, rows.Recovery(view.Rows()), s.at, mode, nil); err != nil {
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
