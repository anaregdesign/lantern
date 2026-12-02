package graphcache

import (
	"context"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
)

// StoredSnapshotVertexReplay shares one committed base across live Snapshot
// frames. It is single-owner. The caller excludes competing graph publication
// until Close, and only this replay changes the applied graph in that interval.
// Replayed effects remain in the applied graph until generation publication.
type StoredSnapshotVertexReplay[S comparable, T any] struct {
	ctx   context.Context
	cache *GraphCache[S, T]
	store *storageResidency[S, T]
	view  *graphstore.ReadView
}

// BeginStoredSnapshotVertexReplay pins the cold portion of the applied graph
// after the serving owner has entered its checked Snapshot install boundary.
// An unbound cache returns nil and continues using its RAM replay methods.
func (c *GraphCache[S, T]) BeginStoredSnapshotVertexReplay(ctx context.Context) (*StoredSnapshotVertexReplay[S, T], error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if err := ctx.Err(); err != nil || c.storage == nil {
		return nil, err
	}
	if err := c.StorageError(); err != nil {
		return nil, err
	}
	view, err := c.storage.read()
	if err != nil {
		return nil, c.storage.fence(err)
	}
	return &StoredSnapshotVertexReplay[S, T]{ctx: ctx, cache: c, store: c.storage, view: view}, nil
}

// Close releases the replay's pin before the publisher selects a generation.
func (r *StoredSnapshotVertexReplay[S, T]) Close() error {
	if r.view == nil {
		return nil
	}
	view := r.view
	r.view = nil
	if err := view.Close(); err != nil {
		return r.store.fence(err)
	}
	return nil
}

// Put applies the Snapshot Vertex using the same HLC and Search rules as RAM.
func (r *StoredSnapshotVertexReplay[S, T]) Put(key S, value T, expiration time.Time, stamp hlc.Timestamp) error {
	_, err := r.cache.putVertexWithExpirationHLC(key, value, expiration, stamp, func() (storedVertexBefore, error) { return r.beforeLocked(key) })
	return err
}

// ApplyBarrier applies the Snapshot's permanent causal floor.
func (r *StoredSnapshotVertexReplay[S, T]) ApplyBarrier(key S, stamp hlc.Timestamp) error {
	_, err := r.cache.applyVertexCausalBarrierHLC(key, stamp, func() (storedVertexBefore, error) { return r.beforeLocked(key) })
	return err
}

// ApplyTombstone applies the Snapshot's exact retained Delete deadline.
func (r *StoredSnapshotVertexReplay[S, T]) ApplyTombstone(key S, stamp hlc.Timestamp, expiration time.Time) error {
	return r.cache.applySnapshotVertexTombstoneHLC(key, stamp, expiration, func() (storedVertexBefore, error) { return r.beforeLocked(key) })
}

func (r *StoredSnapshotVertexReplay[S, T]) beforeLocked(key S) (storedVertexBefore, error) {
	if err := r.ctx.Err(); err != nil {
		return storedVertexBefore{}, err
	}
	if r.view == nil || r.cache.storage != r.store {
		return storedVertexBefore{}, graphstore.ErrGenerationChanged
	}
	if err := r.cache.StorageError(); err != nil {
		return storedVertexBefore{}, err
	}
	_, expiration, present, cold := r.cache.vertices.PeekResident(key)
	return r.cache.appliedVertexPreimageLocked(r.view, key, expiration, present, cold)
}

func (c *GraphCache[S, T]) vertexReplayStateLocked(key S, readBefore func() (storedVertexBefore, error)) (causalState, bool, error) {
	if readBefore != nil {
		item, err := readBefore()
		return item.causalState(), item.coldClocked, err
	}
	before, err := c.appliedVertexPreimagesLocked(context.Background(), []S{key})
	return c.vertexStateAtCut(key, before), before[key].coldClocked, err
}
