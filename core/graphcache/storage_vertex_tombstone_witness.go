package graphcache

import (
	"context"
	"fmt"

	"github.com/anaregdesign/lantern/core/graphstore"
)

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
		return nil
	})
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
