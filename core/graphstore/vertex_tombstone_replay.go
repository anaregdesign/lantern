package graphstore

import (
	"bytes"
	"context"
	"errors"
	"iter"
	"math"
	"sync/atomic"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/tarp"
)

// VertexTombstoneReplayOverlay is the mutable D4 view of a private replay.
// It keeps only changed keys in an unselectable generation, independent of
// the source spool and the candidate generation's publication lifetime.
type VertexTombstoneReplayOverlay[K comparable, V any] struct {
	db     *DB
	rows   *Rows[K, V]
	base   VertexTombstoneWitness
	id     uint64
	closed atomic.Bool
}

// BeginVertexTombstoneReplay reserves a scratch range on the applied D4
// witness. It does not reserve the final selector or change its base revision.
// Closing the overlay retires it. After a process restart it is unreachable.
func (r *Rows[K, V]) BeginVertexTombstoneReplay(ctx context.Context, db *DB, base VertexTombstoneWitness) (*VertexTombstoneReplayOverlay[K, V], error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	if err := db.available(); err != nil {
		return nil, err
	}
	if !base.Certified() || base.db != db {
		return nil, ErrGenerationChanged
	}
	if db.vertexTombstoneReplay != 0 {
		return nil, ErrGenerationBusy
	}
	next := db.head
	if next.allocated == math.MaxUint64 {
		return nil, errors.New("graphstore: exhausted generation IDs")
	}
	next.allocated++
	owner := &VertexTombstoneReplayOverlay[K, V]{db: db, rows: r, base: base, id: next.allocated}
	if err := owner.read(ctx, func(*ReadView) error { return nil }); err != nil {
		return nil, err
	}
	db.interruptKeyOrder()
	var batch tarp.WriteBatch
	batch.Put(generationMarker(owner.id), nil)
	if err := db.commit(next, &batch); err != nil {
		return nil, err
	}
	db.vertexTombstoneReplay = owner.id
	return owner, nil
}

// Close retires the unpublished scratch range for ordinary generation cleanup.
// A refused Snapshot marker must keep the overlay available for replay retry.
func (o *VertexTombstoneReplayOverlay[K, V]) Close() {
	o.db.mu.Lock()
	defer o.db.mu.Unlock()
	o.closed.Store(true)
	if o.db.vertexTombstoneReplay == o.id {
		o.db.vertexTombstoneReplay = 0
		o.db.requestReclamation()
	}
}

func (o *VertexTombstoneReplayOverlay[K, V]) read(ctx context.Context, inspect func(*ReadView) error) error {
	if o.closed.Load() {
		return ErrGenerationClosed
	}
	return o.db.WithReadView(func(view *ReadView) error {
		witness, err := view.VertexTombstoneWitness(ctx)
		if err != nil {
			return err
		}
		if witness != o.base {
			return ErrGenerationChanged
		}
		return inspect(view)
	})
}

// Get resolves the replay's effective D4, including elapsed retained rows.
// An explicit empty scratch row masks a deletion from the original cut.
func (o *VertexTombstoneReplayOverlay[K, V]) Get(ctx context.Context, key K) (floor Floor, err error) {
	overlayKey, err := o.rows.floorKey(o.id, FloorKey[K]{Kind: VertexTombstone, Key: key})
	if err != nil {
		return floor, err
	}
	err = o.read(ctx, func(view *ReadView) error {
		raw, err := view.Snapshot.GetContext(ctx, overlayKey)
		if errors.Is(err, tarp.ErrNotFound) {
			floor, _, err = o.rows.CertifiedVertexTombstone(ctx, view.Rows(), key)
			return err
		}
		if err != nil || len(raw) == 0 {
			return err
		}
		floor, err = decodeFloor(VertexTombstone, raw)
		return err
	})
	return floor, err
}

// Put replaces one exact unpublished replay D4 postimage. A zero Floor is a
// clear. Scratch membership and its deadline order publish together.
func (o *VertexTombstoneReplayOverlay[K, V]) Put(ctx context.Context, key K, floor Floor) error {
	db := o.db
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.vertexTombstoneReplay != o.id {
		return ErrGenerationClosed
	}
	primary, err := o.rows.floorKey(o.id, FloorKey[K]{Kind: VertexTombstone, Key: key})
	if err != nil {
		return err
	}
	var encoded []byte
	if floor != (Floor{}) {
		if err := validateFloor(VertexTombstone, floor); err != nil {
			return err
		}
		encoded = rowcodec.AppendMetadata(nil, floor.Expiration, floor.HLC)
	}
	return o.read(ctx, func(view *ReadView) error {
		previous, err := view.Snapshot.GetContext(ctx, primary)
		if err != nil && !errors.Is(err, tarp.ErrNotFound) {
			return err
		}
		if err == nil && bytes.Equal(previous, encoded) {
			return ctx.Err()
		}
		var batch tarp.WriteBatch
		if len(previous) != 0 {
			old, err := decodeFloor(VertexTombstone, previous)
			if err != nil {
				return err
			}
			batch.Delete(vertexDeadlineKey(o.id, primary, old.Expiration))
		}
		batch.Put(primary, encoded)
		if len(encoded) != 0 {
			batch.Put(vertexDeadlineKey(o.id, primary, floor.Expiration), nil)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return db.apply(&batch)
	})
}

// Visit merges the D4 primary and scratch edits in tuple order. It visits
// each effective floor once and retains at most one row from each stream.
func (o *VertexTombstoneReplayOverlay[K, V]) Visit(ctx context.Context, emit func(K, Floor) error) error {
	return o.read(ctx, func(view *ReadView) error {
		base := vertexDeadlinePrefix(view.Generation, byte(VertexTombstone))
		scratch := vertexDeadlinePrefix(o.id, byte(VertexTombstone))
		next, stop := iter.Pull2(view.Snapshot.ScanPrefix(ctx, scratch))
		defer stop()
		edit, editErr, more := next()
		visit := func(row tarp.Entry) error {
			if len(row.Value) == 0 {
				return nil
			}
			key, err := o.rows.decodeFloorKey(VertexTombstone, row.Key)
			if err != nil {
				return err
			}
			floor, err := decodeFloor(VertexTombstone, row.Value)
			if err != nil {
				return err
			}
			return emit(key.Key, floor)
		}
		for row, err := range view.Snapshot.ScanPrefix(ctx, base) {
			if err != nil {
				return err
			}
			var masked bool
			for more {
				if editErr != nil {
					return editErr
				}
				order := bytes.Compare(edit.Key[len(scratch):], row.Key[len(base):])
				if order > 0 {
					break
				}
				if err := visit(edit); err != nil {
					return err
				}
				edit, editErr, more = next()
				if order == 0 {
					masked = true
					break
				}
			}
			if !masked {
				if len(row.Value) == 0 {
					return ErrInvalidRow
				}
				if err := visit(row); err != nil {
					return err
				}
			}
		}
		for more {
			if editErr != nil {
				return editErr
			}
			if err := visit(edit); err != nil {
				return err
			}
			edit, editErr, more = next()
		}
		return ctx.Err()
	})
}

// Oldest reports the exact effective minimum on one borrowed cut. Only
// masked earlier deadlines and the leading visible index rows are read.
func (o *VertexTombstoneReplayOverlay[K, V]) Oldest(ctx context.Context) (oldest time.Time, err error) {
	err = o.read(ctx, func(view *ReadView) error {
		snap := view.Snapshot
		scratchPrefix := vertexDeadlinePrefix(o.id, rowcodec.VertexTombstoneDeadlineFamily)
		lower, upper := tarp.PrefixRange(scratchPrefix)
		for row, err := range snap.ScanRange(ctx, append(lower, 0), upper) {
			if err != nil {
				return err
			}
			_, oldest, err = readVertexDeadline(ctx, snap, o.id, row)
			if err != nil {
				return err
			}
			break
		}
		basePrefix := vertexDeadlinePrefix(view.Generation, rowcodec.VertexTombstoneDeadlineFamily)
		lower, upper = tarp.PrefixRange(basePrefix)
		for row, err := range snap.ScanRange(ctx, append(lower, 0), upper) {
			if err != nil {
				return err
			}
			primary, deadline, err := readVertexDeadline(ctx, snap, view.Generation, row)
			if err != nil {
				return err
			}
			if !oldest.IsZero() && !deadline.Before(oldest) {
				break
			}
			key := vertexDeadlinePrefix(o.id, byte(VertexTombstone))
			key = append(key, primary.Key[len(key):]...)
			if _, err := snap.GetContext(ctx, key); errors.Is(err, tarp.ErrNotFound) {
				oldest = deadline
				break
			} else if err != nil {
				return err
			}
		}
		return ctx.Err()
	})
	return oldest, err
}
