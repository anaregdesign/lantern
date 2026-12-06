package graphcache

import (
	"context"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
)

type durableVertexTombstoneStats struct {
	active bool
	count  int
	oldest time.Time
}

// CertifyStorageVertexTombstones binds the restored private cache to its
// active D4 image after its normalization and before admitting mutations.
func (c *GraphCache[S, T]) CertifyStorageVertexTombstones(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.storage == nil || c.storage.recoveryExpired || c.storage.graphSnapshotReplay ||
		c.hasPendingVertexAbsencesLocked() || len(c.vertexTombstoneEdits) != 0 {
		return graphstore.ErrGenerationChanged
	}
	if c.storage.vertexD4.Load() != nil {
		return graphstore.ErrGenerationChanged
	}
	return c.storage.db.WithReadView(func(view *graphstore.ReadView) error {
		if err := c.storage.checkReadView(view); err != nil {
			return err
		}
		witness, err := view.VertexTombstoneWitness(ctx)
		if err != nil {
			return err
		}
		if !witness.Certified() {
			return fmt.Errorf("%w: applied Vertex tombstone image has no certified witness", graphstore.ErrInvalidRow)
		}
		c.storage.vertexD4.Store(&witness)
		c.releaseSettledVertexTombstoneHeapLocked()
		return nil
	})
}

// StorageVertexTombstoneGenerationPublished belongs to the Snapshot owner
// after the selected graph's descriptors have been committed or rebuilt.
func (c *GraphCache[S, T]) StorageVertexTombstoneGenerationPublished(previous, published graphstore.VertexTombstoneWitness) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.StorageVertexTombstonesPublished(previous, published); err != nil {
		return err
	}
	c.releaseSettledVertexTombstoneHeapLocked()
	return nil
}

func (c *GraphCache[S, T]) releaseSettledVertexTombstoneHeapLocked() {
	if c.durableVertexTombstones.active || !c.AppliedVertexTombstoneWitness().Certified() ||
		!c.readsSettledVertexTombstones() || c.hasPendingVertexAbsencesLocked() || len(c.vertexTombstoneEdits) != 0 {
		return
	}
	count := c.vertexTombstoneDeadlines.Len()
	c.durableVertexTombstones = durableVertexTombstoneStats{active: true, count: count}
	if count != 0 {
		c.durableVertexTombstones.oldest = c.vertexTombstoneDeadlines.entries[0].deadline
	}
	c.vertexTombstoneDeadlines = indexedCausalDeadlineHeap[S, struct{}]{}
}

func (c *GraphCache[S, T]) refreshDurableVertexTombstoneOldestLocked() error {
	wanted := c.AppliedVertexTombstoneWitness()
	ctx := context.Background()
	return c.storage.db.WithReadView(func(view *graphstore.ReadView) error {
		witness, err := view.VertexTombstoneWitness(ctx)
		if err != nil {
			return err
		}
		if witness != wanted {
			return fmt.Errorf("%w: retained Vertex tombstone minimum is on a different applied cut", graphstore.ErrInvalidRow)
		}
		var pending time.Time
		for _, edit := range c.vertexTombstoneEdits {
			if !edit.expiration.IsZero() && (pending.IsZero() || edit.expiration.Before(pending)) {
				pending = edit.expiration
			}
		}
		var excluded func(S) bool
		if len(c.vertexTombstoneEdits) != 0 {
			excluded = func(key S) bool {
				_, masked := c.vertexTombstoneEdits[key]
				return masked
			}
		}
		oldest, certified, err := c.storage.rows.OldestVertexTombstoneDeadlineExcluding(ctx, view.Rows(), excluded)
		if err != nil {
			return err
		}
		if !certified {
			return graphstore.ErrInvalidRow
		}
		if !pending.IsZero() && (oldest.IsZero() || pending.Before(oldest)) {
			oldest = pending
		}
		c.durableVertexTombstones.oldest = oldest
		return nil
	})
}

func (c *GraphCache[S, T]) vertexTombstoneFromReplayLocked(key S) (graphstore.Floor, error) {
	floor, err := c.storage.vertexFloorReplay.GetTombstone(context.Background(), key)
	if err != nil {
		return graphstore.Floor{}, c.storage.fence(err)
	}
	return floor, nil
}

func (c *GraphCache[S, T]) storeReplayedVertexTombstoneLocked(key S, previous time.Time, entry tombstoneEntry) {
	overlay := c.storage.vertexFloorReplay
	ctx := context.Background()
	if err := overlay.PutTombstone(ctx, key, entry.floor()); err != nil {
		_ = c.storage.fence(err)
		return
	}
	c.setVertexTombstoneDeadlineLocked(key, previous, entry.expiration, !entry.expiration.IsZero())
	oldest := c.durableVertexTombstones.oldest
	if !previous.IsZero() && oldest.Equal(previous) && !oldest.Equal(entry.expiration) {
		replacement, err := overlay.OldestTombstone(ctx)
		if err != nil {
			_ = c.storage.fence(err)
			return
		}
		c.durableVertexTombstones.oldest = replacement
	}
}

// AppliedVertexTombstoneWitness returns the last D4 state acknowledged by
// the serving owner. The owner serializes graph publication around this
// observation and advances it after applying the associated effects.
func (c *GraphCache[S, T]) AppliedVertexTombstoneWitness() graphstore.VertexTombstoneWitness {
	if c.storage != nil {
		if witness := c.storage.vertexD4.Load(); witness != nil {
			return *witness
		}
	}
	return graphstore.VertexTombstoneWitness{}
}

// StorageVertexTombstonesPublished acknowledges a successful write or selected
// generation after its exact effects joined the graph publication.
func (c *GraphCache[S, T]) StorageVertexTombstonesPublished(previous, published graphstore.VertexTombstoneWitness) error {
	if !previous.Certified() {
		return nil
	}
	if c.storage == nil {
		return graphstore.ErrGenerationChanged
	}
	current := c.storage.vertexD4.Load()
	if current == nil || *current != previous || !published.Certified() ||
		published != previous && !c.storage.vertexD4.CompareAndSwap(current, &published) {
		return c.storage.fence(fmt.Errorf("%w: Vertex tombstone publication does not acknowledge the applied cut", graphstore.ErrInvalidRow))
	}
	return nil
}

func (c *GraphCache[S, T]) checkAppliedVertexTombstoneWitness(ctx context.Context, view *graphstore.ReadView) error {
	want := c.AppliedVertexTombstoneWitness()
	if !want.Certified() {
		return nil
	}
	got, err := view.VertexTombstoneWitness(ctx)
	if err != nil {
		return c.onlineStorageError(ctx, err)
	}
	if got != want {
		return c.storage.fence(fmt.Errorf("%w: selected Vertex tombstone cut differs from the applied witness", graphstore.ErrInvalidRow))
	}
	return nil
}
