package graphcache

import (
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
)

func (s *storageResidency[S, T]) tracksVertexBarrierEdits() bool {
	return s != nil && s.trackVertexBarrierEdits && !s.graphSnapshotReplay
}

func (c *GraphCache[S, T]) appliedVertexBarrierOverrideLocked(key S) (graphstore.Floor, bool) {
	if !c.storage.tracksVertexBarrierEdits() {
		return graphstore.Floor{HLC: c.vertexCausalBarriers[key]}, true
	}
	stamp, changed := c.vertexBarrierEdits[key]
	return graphstore.Floor{HLC: stamp}, changed
}

func (c *GraphCache[S, T]) appliedVertexBarrierFromCutLocked(view *graphstore.ReadView, key S) (graphstore.Floor, error) {
	if floor, overridden := c.appliedVertexBarrierOverrideLocked(key); overridden {
		return floor, nil
	}
	if view == nil {
		return graphstore.Floor{}, c.storage.fence(graphstore.ErrGenerationChanged)
	}
	floor, _, err := c.storage.rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[S]{Kind: graphstore.VertexBarrier, Key: key})
	if err != nil {
		return graphstore.Floor{}, c.storage.fence(err)
	}
	return floor, nil
}

func (c *GraphCache[S, T]) trackVertexBarrierEditLocked(key S, stamp hlc.Timestamp) {
	if !c.storage.tracksVertexBarrierEdits() {
		return
	}
	if c.vertexBarrierEdits == nil {
		c.vertexBarrierEdits = make(map[S]hlc.Timestamp)
	}
	c.vertexBarrierEdits[key] = stamp
}

// BeginStorageGraphSnapshotReplay suspends the ordinary WAL journal during
// materialized Snapshot replay. The serving owner keeps its publication fault
// until a certified full generation replaces the replayed graph.
func (c *GraphCache[S, T]) BeginStorageGraphSnapshotReplay() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.storage != nil {
		c.storage.graphSnapshotReplay = true
	}
}

// StorageVertexBarrierPublished acknowledges the exact permanent floor
// selected by an independently owned WAL writer.
func (c *GraphCache[S, T]) StorageVertexBarrierPublished(key S, stamp hlc.Timestamp) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.releaseVertexBarrierEditLocked(key, stamp)
}

func (c *GraphCache[S, T]) releaseVertexBarrierEditLocked(key S, stamp hlc.Timestamp) {
	if current, found := c.vertexBarrierEdits[key]; found && current == stamp {
		delete(c.vertexBarrierEdits, key)
		if len(c.vertexBarrierEdits) == 0 {
			c.vertexBarrierEdits = nil
		}
	}
}

// Generic writers witness selection against the current cut. Hold only
// request-sized matched keys and preserve pending edits on a failed proof.
func (c *GraphCache[S, T]) acknowledgeVertexBarrierEditsLocked(keys []S, admitted func(S) bool) {
	if len(c.vertexBarrierEdits) == 0 {
		return
	}
	var view *graphstore.ReadView
	var matched []S
	var readErr error
	for _, key := range keys {
		stamp, changed := c.vertexBarrierEdits[key]
		if !changed || admitted != nil && !admitted(key) {
			continue
		}
		if view == nil {
			view, readErr = c.storage.read()
			if readErr != nil {
				return
			}
		}
		floor, found, err := c.storage.rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[S]{Kind: graphstore.VertexBarrier, Key: key})
		if err != nil {
			readErr = err
			break
		}
		if stamp == floor.HLC && found == (stamp != (hlc.Timestamp{})) {
			matched = append(matched, key)
		}
	}
	if view == nil || view.Close() != nil || readErr != nil {
		return
	}
	for _, key := range matched {
		c.releaseVertexBarrierEditLocked(key, c.vertexBarrierEdits[key])
	}
}
