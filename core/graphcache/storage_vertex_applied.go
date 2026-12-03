package graphcache

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

type appliedVertexKind uint8

const (
	// A slot miss still means absence in the complete resident projection.
	// Only a proven owner can override a known committed row on a sparse cut.
	appliedVertexMissing appliedVertexKind = iota
	appliedVertexWarm
	appliedVertexOwnedAbsence
	appliedVertexCold
)

type appliedVertexSlot[T any] struct {
	kind       appliedVertexKind
	value      T
	expiration time.Time
}

func (k appliedVertexKind) requiresCut() bool {
	return k == appliedVertexCold || k == appliedVertexOwnedAbsence
}

// Resolve physical membership from the applied graph before consulting a
// payload row. A warm postimage takes priority over its committed preimage.
func (c *GraphCache[S, T]) appliedVertexSlotLocked(key S) appliedVertexSlot[T] {
	value, expiration, present, cold := c.vertices.PeekResident(key)
	return c.appliedVertexSlotFromResidentLocked(key, value, expiration, present, cold)
}

func (c *GraphCache[S, T]) appliedVertexSlotFromResidentLocked(key S, value T, expiration time.Time, present, cold bool) appliedVertexSlot[T] {
	switch {
	case cold:
		return appliedVertexSlot[T]{kind: appliedVertexCold, expiration: expiration}
	case present:
		return appliedVertexSlot[T]{kind: appliedVertexWarm, value: value, expiration: expiration}
	case c.pendingVertexAbsenceLocked(key) != nil:
		return appliedVertexSlot[T]{kind: appliedVertexOwnedAbsence}
	default:
		return appliedVertexSlot[T]{}
	}
}

// Read the physical pair for an eligible missing descriptor. Callers first
// resolve the resident slot and pending absence, then keep this cut pinned.
func (c *GraphCache[S, T]) readOmittedVertexLocked(cut *graphstore.ReadView, key S, before *storedVertexBefore, allowFinite bool) (graphstore.Vertex[[]byte], bool, error) {
	if cut == nil || cut.Database() != c.storage.db {
		return graphstore.Vertex[[]byte]{}, false, graphstore.ErrGenerationChanged
	}
	var meta graphstore.VertexMetadata
	var present bool
	if before == nil {
		var err error
		meta, present, err = c.storage.rows.GetVertexMetadata(cut.Snapshot, cut.Generation, key)
		if err != nil {
			return graphstore.Vertex[[]byte]{}, false, err
		}
	} else {
		meta, present = before.meta, before.present
	}
	vertex, err := readVertexPrimaryMatching(c.storage.rows, cut.Snapshot, cut.Generation, key, meta, present)
	if err != nil || !present {
		return vertex, present, err
	}
	if !c.canOmitVertexDescriptorLocked(key, meta.Expiration, allowFinite) ||
		c.storage.limitOmittedVertexPayload && len(vertex.Value) > maxOmittedReceiptVertexPayload {
		return graphstore.Vertex[[]byte]{}, false, fmt.Errorf("%w: ineligible omitted Vertex descriptor", graphstore.ErrInvalidRow)
	}
	return vertex, true, nil
}

func (c *GraphCache[S, T]) permanentIsolatedVertexLocked(key S, expiration time.Time) bool {
	return c.canOmitVertexDescriptorLocked(key, expiration, false)
}

func (c *GraphCache[S, T]) canOmitVertexDescriptorLocked(key S, expiration time.Time, allowFinite bool) bool {
	if c.storage != nil && c.storage.limitOmittedVertexPayload {
		if _, large := c.storage.largeVertexDescriptors[key]; large {
			return false
		}
	}
	return (expiration.IsZero() || allowFinite) && c.isolatedVertexLocked(key)
}

func (c *GraphCache[S, T]) isolatedVertexLocked(key S) bool {
	_, incident := c.dict.lookup(key)
	return !incident
}

func readVertexPrimaryMatching[S comparable, T any](
	rows *graphstore.Rows[S, T], snap *tarp.Snapshot, gen uint64, key S, meta graphstore.VertexMetadata, present bool,
) (graphstore.Vertex[[]byte], error) {
	vertex, found, err := rows.GetVertexBytes(snap, gen, key)
	if err != nil {
		return graphstore.Vertex[[]byte]{}, err
	}
	if found != present || found && (vertex.HLC != meta.HLC || !vertex.Expiration.Equal(meta.Expiration)) {
		return graphstore.Vertex[[]byte]{}, fmt.Errorf("%w: Vertex primary differs from its projection", graphstore.ErrInvalidRow)
	}
	return vertex, nil
}

func (c *GraphCache[S, T]) appliedVertexPreimagesLocked(ctx context.Context, keys []S) (_ map[S]storedVertexBefore, err error) {
	if c.storage == nil || len(keys) == 0 {
		return nil, ctx.Err()
	}
	if err := c.StorageError(); err != nil {
		return nil, err
	}
	before := make(map[S]storedVertexBefore, len(keys))
	var cut *graphstore.ReadView
	defer func() {
		if cut != nil {
			if closeErr := cut.Close(); closeErr != nil {
				err = errors.Join(err, c.storage.fence(closeErr))
			}
		}
	}()
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if _, exists := before[key]; exists {
			continue
		}
		slot := c.appliedVertexSlotLocked(key)
		_, barrierEdited := c.vertexBarrierEdits[key]
		_, tombstoneEdited := c.vertexTombstoneEdits[key]
		_, tombstoneRetained := c.vertexTombstoneDeadlines.deadline(key)
		tombstoneNeedsCut := c.readsSettledVertexTombstones() && (tombstoneRetained || c.durableVertexTombstones.active) && !tombstoneEdited
		if cut == nil && (slot.kind.requiresCut() || tombstoneNeedsCut || c.storage.readsSettledVertexBarriers() && c.vertexBarrierCount != 0 && !barrierEdited) {
			cut, err = c.storage.read()
			if err != nil {
				return nil, c.storage.fence(err)
			}
		}
		item, err := c.appliedVertexBeforeLocked(cut, key, slot, nil)
		if err != nil {
			return nil, err
		}
		before[key] = item
	}
	return before, ctx.Err()
}

// Resolve an applied preimage without loading a cold payload. An exact peer
// writer already carries the committed preimage from this borrowed cut.
func (c *GraphCache[S, T]) appliedVertexBeforeLocked(cut *graphstore.ReadView, key S, slot appliedVertexSlot[T], committed *storedVertexBefore) (storedVertexBefore, error) {
	if slot.kind == appliedVertexOwnedAbsence {
		owner := c.pendingVertexAbsenceLocked(key)
		if owner == nil || !owner.matchesCut(cut) {
			return storedVertexBefore{}, graphstore.ErrGenerationChanged
		}
		after := owner.afterFloors(key)
		return storedVertexBefore{barrier: after.barrier, tombstone: after.tombstone}, nil
	}
	if slot.kind == appliedVertexCold && committed != nil &&
		(!committed.present || !slot.expiration.Equal(committed.meta.Expiration)) {
		return storedVertexBefore{}, ErrStoredVertexPutPreimage
	}

	var before storedVertexBefore
	var err error
	if committed == nil {
		before.barrier, err = c.appliedVertexBarrierFromCutLocked(cut, key)
		if err != nil {
			return storedVertexBefore{}, err
		}
		before.tombstone, err = c.appliedVertexTombstoneFromCutLocked(cut, key)
	} else {
		before.barrier = committed.barrier
		if c.storage.tracksReplayVertexBarriers() {
			before.barrier, err = c.appliedVertexBarrierFromCutLocked(cut, key)
			if err != nil {
				return storedVertexBefore{}, err
			}
		} else if barrier, overridden := c.appliedVertexBarrierOverrideLocked(key); overridden {
			before.barrier = barrier
		}
		before.tombstone, err = c.appliedVertexTombstoneFromCommittedLocked(key, committed.tombstone)
	}
	if err != nil {
		return storedVertexBefore{}, err
	}

	if slot.kind != appliedVertexCold {
		before.present = slot.kind == appliedVertexWarm
		before.meta = graphstore.VertexMetadata{HLC: c.vertexHLC[key], Expiration: slot.expiration}
		return before, nil
	}
	before.present = true
	if committed == nil {
		before.meta, err = c.storage.readColdVertexMetadata(cut, key, slot.expiration)
		if err != nil {
			return storedVertexBefore{}, err
		}
	} else {
		before.meta = committed.meta
	}
	before.coldClocked = before.meta.HLC != (hlc.Timestamp{})
	return before, nil
}
