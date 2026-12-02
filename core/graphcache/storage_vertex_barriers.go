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
	return s.tracksVertexBarrierEdits() && !s.materializedVertexBarriers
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
