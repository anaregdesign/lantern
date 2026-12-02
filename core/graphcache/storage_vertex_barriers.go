package graphcache

import (
	"context"
	"errors"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
)

func (s *storageResidency[S, T]) tracksVertexBarrierEdits() bool {
	return s != nil && s.trackVertexBarrierEdits && !s.graphSnapshotReplay
}

// The serving cache reads acknowledged D3 from its active cut. Private
// recovery, materialized replay and a detached image whose floors require
// physical expiry normalization still use the in-memory projection.
func (s *storageResidency[S, T]) readsSettledVertexBarriers() bool {
	return s.tracksVertexBarrierEdits() && !s.materializedVertexFloors.barriers
}

func (s *storageResidency[S, T]) tracksVertexTombstoneEdits() bool {
	return s.tracksVertexBarrierEdits() && !s.recoveryExpired && !s.materializedVertexFloors.tombstones
}

type appliedVertexBarrier[S comparable] struct {
	key   S
	stamp hlc.Timestamp
	known bool
}

// applyVertexBarrierPreimageLocked installs the exact D3 for one key while
// its causal state is changing. Ordinary operations discard the working value
// after applying; only an actual edit belongs in the WAL overlay.
func (c *GraphCache[S, T]) applyVertexBarrierPreimageLocked(key S, stamp hlc.Timestamp) {
	if c.storage.readsSettledVertexBarriers() {
		if edited, ok := c.vertexBarrierEdits[key]; ok {
			stamp = edited
		}
		c.applyingVertexBarrier = appliedVertexBarrier[S]{key: key, stamp: stamp, known: true}
	}
}

func (c *GraphCache[S, T]) releaseVertexBarrierPreimageLocked() {
	if c.storage.readsSettledVertexBarriers() {
		c.applyingVertexBarrier = appliedVertexBarrier[S]{}
	}
}

func (c *GraphCache[S, T]) vertexBarrierForApplyLocked(key S) hlc.Timestamp {
	if c.storage.readsSettledVertexBarriers() {
		if c.applyingVertexBarrier.known && c.applyingVertexBarrier.key == key {
			return c.applyingVertexBarrier.stamp
		}
		return c.vertexBarrierEdits[key]
	}
	return c.vertexCausalBarriers[key]
}

// installSettledVertexBarrierLocked handles startup and committed expiry.
// Their before/after floor proof already belongs to the durable store.
func (c *GraphCache[S, T]) installSettledVertexBarrierLocked(key S, before, after hlc.Timestamp, knownIdentity bool) {
	if !c.storage.readsSettledVertexBarriers() {
		c.installVertexCausalBarrierLocked(key, after, knownIdentity)
		return
	}
	if stamp, edited := c.vertexBarrierEdits[key]; edited {
		if stamp == after {
			c.releaseVertexBarrierEditLocked(key, stamp)
		}
		return
	}
	if before != (hlc.Timestamp{}) || after == (hlc.Timestamp{}) {
		return
	}
	c.vertexBarrierCount++
	_, clocked := c.vertexHLC[key]
	_, tombstone := c.vertexTombstones[key]
	c.updateVertexCausalIdentityLocked(key, knownIdentity || clocked || tombstone, true)
}

func (c *GraphCache[S, T]) appliedVertexBarrierOverrideLocked(key S) (graphstore.Floor, bool) {
	if !c.storage.readsSettledVertexBarriers() {
		return graphstore.Floor{HLC: c.vertexCausalBarriers[key]}, true
	}
	stamp, changed := c.vertexBarrierEdits[key]
	return graphstore.Floor{HLC: stamp}, changed
}

func (c *GraphCache[S, T]) appliedVertexBarrierFromCutLocked(view *graphstore.ReadView, key S) (graphstore.Floor, error) {
	if floor, overridden := c.appliedVertexBarrierOverrideLocked(key); overridden {
		return floor, nil
	}
	if c.vertexBarrierCount == 0 {
		return graphstore.Floor{}, nil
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

// The retained D4 projection still owns membership and deadline accounting.
// Apply takes the retained floor's value from the same cut as D3 and the
// Vertex row. Startup and detached normalization may exclude elapsed D4
// even while their older physical rows still await reclamation.
func (c *GraphCache[S, T]) appliedVertexTombstoneOverrideLocked(key S) (graphstore.Floor, bool) {
	retained, present := c.vertexTombstones[key]
	if !c.storage.tracksVertexTombstoneEdits() {
		return retained.floor(), true
	}
	if edit, edited := c.vertexTombstoneEdits[key]; edited {
		return edit.floor(), true
	}
	return graphstore.Floor{}, !present
}

func (c *GraphCache[S, T]) appliedVertexTombstoneFromCutLocked(view *graphstore.ReadView, key S) (graphstore.Floor, error) {
	if floor, overridden := c.appliedVertexTombstoneOverrideLocked(key); overridden {
		return floor, nil
	}
	if view == nil {
		return graphstore.Floor{}, c.storage.fence(graphstore.ErrGenerationChanged)
	}
	floor, _, err := c.storage.rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[S]{Kind: graphstore.VertexTombstone, Key: key})
	if err != nil {
		return graphstore.Floor{}, c.storage.fence(err)
	}
	return c.checkedSettledVertexTombstoneLocked(key, floor)
}

func (c *GraphCache[S, T]) checkedSettledVertexTombstoneLocked(key S, floor graphstore.Floor) (graphstore.Floor, error) {
	if !c.vertexTombstones[key].matchesFloor(floor) {
		return graphstore.Floor{}, c.storage.fence(graphstore.ErrInvalidRow)
	}
	return floor, nil
}

func (c *GraphCache[S, T]) trackVertexTombstoneEditLocked(key S, entry tombstoneEntry) {
	if !c.storage.tracksVertexTombstoneEdits() {
		return
	}
	if c.vertexTombstoneEdits == nil {
		c.vertexTombstoneEdits = make(map[S]tombstoneEntry)
	}
	c.vertexTombstoneEdits[key] = entry
}

func (old tombstoneEntry) floor() graphstore.Floor {
	return graphstore.Floor{HLC: old.ts, Expiration: old.expiration}
}

func (old tombstoneEntry) matchesFloor(floor graphstore.Floor) bool {
	return old.ts == floor.HLC && old.expiration.Equal(floor.Expiration)
}

// BeginStorageGraphSnapshotReplay reconstructs the mutable floor state needed
// by legacy materialized replay, then suspends the ordinary WAL journal. The
// serving owner excludes graph traffic until a full generation is selected.
func (c *GraphCache[S, T]) BeginStorageGraphSnapshotReplay(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx.Err() != nil || c.storage == nil || c.storage.graphSnapshotReplay {
		return ctx.Err()
	}
	if c.storage.readsSettledVertexBarriers() && c.vertexBarrierCount != 0 {
		floors := make(map[S]hlc.Timestamp, c.vertexBarrierCount)
		if err := c.visitVertexBarriersLocked(ctx, nil, func(key S, stamp hlc.Timestamp) error {
			floors[key] = stamp
			return nil
		}); err != nil {
			return err
		}
		if len(floors) != c.vertexBarrierCount {
			return c.storage.fence(graphstore.ErrInvalidRow)
		}
		c.vertexCausalBarriers = floors
	}
	c.storage.graphSnapshotReplay = true
	return nil
}

// visitVertexBarriersLocked streams the settled floor family with the exact
// applied WAL edits. Only pending identities need scratch membership.
func (c *GraphCache[S, T]) visitVertexBarriersLocked(ctx context.Context, view *graphstore.ReadView, visit func(S, hlc.Timestamp) error) (err error) {
	if !c.storage.readsSettledVertexBarriers() {
		for key, stamp := range c.vertexCausalBarriers {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := visit(key, stamp); err != nil {
				return err
			}
		}
		return ctx.Err()
	}
	if c.vertexBarrierCount == 0 {
		return ctx.Err()
	}
	if view == nil {
		view, err = c.storage.read()
		if err != nil {
			return c.storage.fence(err)
		}
		defer func() {
			if closeErr := view.Close(); closeErr != nil {
				err = errors.Join(err, c.storage.fence(closeErr))
			}
		}()
	}
	var seen map[S]struct{}
	for row, err := range c.storage.rows.FloorsOfKind(ctx, view.Snapshot, view.Generation, graphstore.VertexBarrier) {
		if err != nil {
			return c.onlineStorageError(ctx, err)
		}
		key, stamp := row.Key.Key, row.Floor.HLC
		if edited, changed := c.vertexBarrierEdits[key]; changed {
			if seen == nil {
				seen = make(map[S]struct{})
			}
			seen[key] = struct{}{}
			stamp = edited
		}
		if stamp != (hlc.Timestamp{}) {
			if err := visit(key, stamp); err != nil {
				return err
			}
		}
	}
	for key, stamp := range c.vertexBarrierEdits {
		if _, done := seen[key]; !done && stamp != (hlc.Timestamp{}) {
			if err := visit(key, stamp); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

// StorageVertexFloorPublished acknowledges the exact terminal floor selected
// by an independently owned WAL writer. The absolute deadline distinguishes
// a D4 tombstone from a permanent D3 barrier and is part of the proof.
func (c *GraphCache[S, T]) StorageVertexFloorPublished(key S, floor graphstore.Floor) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if floor.Expiration.IsZero() {
		c.releaseVertexBarrierEditLocked(key, floor.HLC)
	} else {
		c.releaseVertexTombstoneEditLocked(key, floor)
	}
}

func (c *GraphCache[S, T]) releaseVertexBarrierEditLocked(key S, stamp hlc.Timestamp) {
	if current, found := c.vertexBarrierEdits[key]; found && current == stamp {
		delete(c.vertexBarrierEdits, key)
		if len(c.vertexBarrierEdits) == 0 {
			c.vertexBarrierEdits = nil
		}
	}
}

func (c *GraphCache[S, T]) releaseVertexTombstoneEditLocked(key S, floor graphstore.Floor) {
	if current, found := c.vertexTombstoneEdits[key]; found && current.matchesFloor(floor) {
		delete(c.vertexTombstoneEdits, key)
		if len(c.vertexTombstoneEdits) == 0 {
			c.vertexTombstoneEdits = nil
		}
	}
}

// Generic writers witness both floor families on one selected cut. Hold only
// request-sized matched keys and preserve pending edits on a failed read.
func (c *GraphCache[S, T]) acknowledgeVertexFloorEditsLocked(keys []S, admitted func(S) bool) {
	if len(c.vertexBarrierEdits) == 0 && len(c.vertexTombstoneEdits) == 0 {
		return
	}
	type floorAck struct {
		key                S
		barrier, tombstone bool
	}
	var view *graphstore.ReadView
	var matched []floorAck
	var readErr error
	for _, key := range keys {
		stamp, barrierEdited := c.vertexBarrierEdits[key]
		tombstone, tombstoneEdited := c.vertexTombstoneEdits[key]
		if !barrierEdited && !tombstoneEdited || admitted != nil && !admitted(key) {
			continue
		}
		if view == nil {
			view, readErr = c.storage.read()
			if readErr != nil {
				return
			}
		}
		ack := floorAck{key: key}
		if barrierEdited {
			floor, found, err := c.storage.rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[S]{Kind: graphstore.VertexBarrier, Key: key})
			if err != nil {
				readErr = err
				break
			}
			ack.barrier = stamp == floor.HLC && found == (stamp != (hlc.Timestamp{}))
		}
		if tombstoneEdited {
			floor, found, err := c.storage.rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[S]{Kind: graphstore.VertexTombstone, Key: key})
			if err != nil {
				readErr = err
				break
			}
			ack.tombstone = tombstone.matchesFloor(floor) && found == (tombstone.ts != (hlc.Timestamp{}))
		}
		if ack.barrier || ack.tombstone {
			matched = append(matched, ack)
		}
	}
	if view == nil || view.Close() != nil || readErr != nil {
		return
	}
	for _, ack := range matched {
		if ack.barrier {
			c.releaseVertexBarrierEditLocked(ack.key, c.vertexBarrierEdits[ack.key])
		}
		if ack.tombstone {
			c.releaseVertexTombstoneEditLocked(ack.key, c.vertexTombstoneEdits[ack.key].floor())
		}
	}
}
