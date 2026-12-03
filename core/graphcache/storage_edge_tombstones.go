package graphcache

import (
	"context"
	"fmt"

	"github.com/anaregdesign/lantern/core/graphstore"
)

// CertifyStorageEdgeTombstones records the exact private startup cut after
// normalizing expired rows and completing the ordered deadline projection.
func (c *GraphCache[S, T]) CertifyStorageEdgeTombstones(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.storage == nil || c.storage.recoveryExpired || c.storage.graphSnapshotReplay || c.storage.edgeD4.Load() != nil {
		return graphstore.ErrGenerationChanged
	}
	return c.storage.db.WithReadView(func(view *graphstore.ReadView) error {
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
		c.storage.edgeD4.Store(&witness)
		return nil
	})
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
		if witness := c.storage.edgeD4.Load(); witness != nil {
			return *witness
		}
	}
	return graphstore.EdgeTombstoneWitness{}
}

func (s *storageResidency[S, T]) checkAppliedEdgeTombstoneCut(ctx context.Context, view *graphstore.ReadView) error {
	expected := s.edgeD4.Load()
	if expected == nil {
		return nil
	}
	found, err := view.EdgeTombstoneWitness(ctx)
	if err != nil {
		return err
	}
	if found != *expected {
		return fmt.Errorf("%w: selected Edge tombstone cut differs from the applied witness", graphstore.ErrInvalidRow)
	}
	return nil
}

// StorageEdgeTombstonesPublished acknowledges a durable Edge writer or
// generation selection while the serving owner excludes other publications.
func (c *GraphCache[S, T]) StorageEdgeTombstonesPublished(previous, published graphstore.EdgeTombstoneWitness) error {
	if !previous.Certified() {
		return nil
	}
	if c.storage == nil {
		return graphstore.ErrGenerationChanged
	}
	current := c.storage.edgeD4.Load()
	if current == nil || *current != previous || !published.Certified() ||
		published != previous && !c.storage.edgeD4.CompareAndSwap(current, &published) {
		return c.storage.fence(fmt.Errorf("%w: Edge tombstone publication does not acknowledge the applied cut", graphstore.ErrInvalidRow))
	}
	return nil
}
