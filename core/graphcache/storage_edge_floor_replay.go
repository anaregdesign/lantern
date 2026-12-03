package graphcache

import (
	"context"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
)

func (c *GraphCache[S, T]) residentEdgeFloorsLocked(key EdgeKey[S]) graphstore.EdgeCausalFloors {
	tombstone, _ := c.edgeTombstoneLocked(key)
	return graphstore.EdgeCausalFloors{Barrier: c.edgeCausalBarriers[key], Tombstone: tombstone.floor()}
}

func (c *GraphCache[S, T]) hasEdgeFloorReplayLocked() bool {
	return c.storage != nil && c.storage.edgeFloorReplay != nil
}

// The replay owns the current bucket and the scratch owns its D3/D4.
// Keep this preimage local to the affected key and use it for both the
// causal decision and the corresponding scratch replacement.
func (c *GraphCache[S, T]) replayedEdgePreimageLocked(key EdgeKey[S]) (edgeCausalPreimage, error) {
	if err := c.StorageError(); err != nil {
		return edgeCausalPreimage{}, err
	}
	floors, err := c.storage.edgeFloorReplay.Floors(context.Background(), graphstore.EdgeKey[S](key))
	if err != nil {
		return edgeCausalPreimage{}, c.storage.fence(err)
	}
	header, present := c.appliedEdgeBucketHeaderLocked(key)
	return edgeCausalPreimage{
		header: header, present: present, barrier: floors.Barrier,
		tombstone: tombstoneEntry{ts: floors.Tombstone.HLC, expiration: floors.Tombstone.Expiration},
	}, nil
}

func (c *GraphCache[S, T]) storeReplayedEdgeFloorsLocked(key EdgeKey[S], before, after graphstore.EdgeCausalFloors) bool {
	if c.storage == nil || c.storage.edgeFloorReplay == nil {
		return true
	}
	if c.StorageError() != nil {
		return false
	}
	if err := c.storage.edgeFloorReplay.Replace(context.Background(), graphstore.EdgeKey[S](key), before, after); err != nil {
		_ = c.storage.fence(err)
		return false
	}
	return true
}

func (c *GraphCache[S, T]) writeStorageGenerationEdgeBarriers(
	ctx context.Context, rows *graphstore.Rows[S, T], chunk *graphstore.GenerationBatch,
) error {
	emit := func(key graphstore.EdgeKey[S], stamp hlc.Timestamp) error {
		chunk.Check(rows.PutFloor(chunk, chunk.ID(),
			graphstore.FloorKey[S]{Kind: graphstore.EdgeBarrier, Tail: key.Tail, Head: key.Head}, graphstore.Floor{HLC: stamp}))
		return chunk.Err()
	}
	if c.storage != nil && c.storage.edgeFloorReplay != nil {
		return c.storage.edgeFloorReplay.VisitBarriers(ctx, emit)
	}
	for key, stamp := range c.edgeCausalBarriers {
		if err := emit(graphstore.EdgeKey[S](key), stamp); err != nil {
			return err
		}
	}
	return chunk.Err()
}

func (c *GraphCache[S, T]) writeStorageGenerationEdgeTombstones(
	ctx context.Context, rows *graphstore.Rows[S, T], chunk *graphstore.GenerationBatch, now time.Time,
) error {
	emit := func(key graphstore.EdgeKey[S], floor graphstore.Floor) error {
		if floor.Expiration.After(now) {
			chunk.Check(rows.PutFloor(chunk, chunk.ID(),
				graphstore.FloorKey[S]{Kind: graphstore.EdgeTombstone, Tail: key.Tail, Head: key.Head}, floor))
		}
		return chunk.Err()
	}
	if c.storage != nil && c.storage.edgeFloorReplay != nil {
		return c.storage.edgeFloorReplay.VisitTombstones(ctx, emit)
	}
	for _, entry := range c.edgeTombstoneDeadlines.entries {
		floor := graphstore.Floor{HLC: entry.value, Expiration: entry.deadline}
		if err := emit(graphstore.EdgeKey[S](entry.key), floor); err != nil {
			return err
		}
	}
	return chunk.Err()
}

// The selected image omitted elapsed D4 at the original export sample.
// Normalize the remaining resident projection only after the selector commits.
func (c *GraphCache[S, T]) finishReplayEdgeFloorProjectionLocked(at time.Time) {
	for c.edgeTombstoneDeadlines.Len() != 0 {
		first := c.edgeTombstoneDeadlines.entries[0]
		if first.deadline.After(at) {
			return
		}
		c.removeEdgeTombstoneProjectionLocked(first.key, first.deadline)
	}
}
