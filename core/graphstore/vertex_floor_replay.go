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
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

// VertexFloorReplayOverlay is the mutable causal view of a private replay.
// It keeps only changed keys in an unselectable generation, independent of
// the source spool and the candidate generation's publication lifetime.
type VertexFloorReplayOverlay[K comparable, V any] struct {
	db       *DB
	rows     *Rows[K, V]
	base     VertexTombstoneWitness
	barriers *ReadView
	id       uint64
	closed   atomic.Bool
}

// BeginVertexFloorReplay reserves scratch on the applied tombstone witness.
// When requested, it pins the settled Barrier preimage until selection or
// close. The allocation leaves the application revision and selector alone.
func (r *Rows[K, V]) BeginVertexFloorReplay(ctx context.Context, db *DB, base VertexTombstoneWitness, settledBarriers bool) (*VertexFloorReplayOverlay[K, V], error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	if err := db.available(); err != nil {
		return nil, err
	}
	if !base.Certified() || base.db != db {
		return nil, ErrGenerationChanged
	}
	if db.vertexFloorReplay != 0 {
		return nil, ErrGenerationBusy
	}
	next := db.head
	if next.allocated == math.MaxUint64 {
		return nil, errors.New("graphstore: exhausted generation IDs")
	}
	next.allocated++
	owner := &VertexFloorReplayOverlay[K, V]{db: db, rows: r, base: base, id: next.allocated}
	view, err := db.Read()
	if err != nil {
		return nil, err
	}
	defer func() {
		if db.vertexFloorReplayPin != view {
			_ = view.Close()
		}
	}()
	witness, err := view.VertexTombstoneWitness(ctx)
	if err != nil {
		return nil, err
	}
	if witness != base {
		return nil, ErrGenerationChanged
	}
	db.interruptKeyOrder()
	var batch tarp.WriteBatch
	batch.Put(generationMarker(owner.id), nil)
	if err := db.commit(next, &batch); err != nil {
		return nil, err
	}
	db.vertexFloorReplay = owner.id
	if settledBarriers {
		owner.barriers = view
		db.vertexFloorReplayPin = view
	}
	return owner, nil
}

// Close retires the unpublished scratch range for ordinary generation cleanup.
// A refused Snapshot marker must keep the overlay available for replay retry.
func (o *VertexFloorReplayOverlay[K, V]) Close() {
	o.db.mu.Lock()
	defer o.db.mu.Unlock()
	o.closed.Store(true)
	if o.db.vertexFloorReplay == o.id {
		o.db.vertexFloorReplay = 0
		if o.barriers != nil {
			_ = o.barriers.Close()
			o.db.vertexFloorReplayPin = nil
		}
		o.db.requestReclamation()
	}
}

func (o *VertexFloorReplayOverlay[K, V]) read(ctx context.Context, inspect func(*ReadView) error) error {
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

// GetTombstone resolves the replay's effective D4, including elapsed retained rows.
// An explicit empty scratch row masks a deletion from the original cut.
func (o *VertexFloorReplayOverlay[K, V]) GetTombstone(ctx context.Context, key K) (floor Floor, err error) {
	return o.getFloor(ctx, FloorKey[K]{Kind: VertexTombstone, Key: key})
}

// TracksBarriers reports whether this replay owns an immutable Barrier cut.
func (o *VertexFloorReplayOverlay[K, V]) TracksBarriers() bool {
	return o != nil && o.barriers != nil
}

// GetBarrier resolves an edited or originally applied permanent floor.
func (o *VertexFloorReplayOverlay[K, V]) GetBarrier(ctx context.Context, key K) (hlc.Timestamp, error) {
	if !o.TracksBarriers() {
		return hlc.Timestamp{}, ErrGenerationChanged
	}
	floor, err := o.getFloor(ctx, FloorKey[K]{Kind: VertexBarrier, Key: key})
	return floor.HLC, err
}

func (o *VertexFloorReplayOverlay[K, V]) getFloor(ctx context.Context, key FloorKey[K]) (floor Floor, err error) {
	overlayKey, err := o.rows.floorKey(o.id, key)
	if err != nil {
		return floor, err
	}
	err = o.read(ctx, func(view *ReadView) error {
		raw, err := view.Snapshot.GetContext(ctx, overlayKey)
		if errors.Is(err, tarp.ErrNotFound) {
			if key.Kind == VertexTombstone {
				floor, _, err = o.rows.CertifiedVertexTombstone(ctx, view.Rows(), key.Key)
				return err
			}
			primary, err := o.rows.floorKey(o.barriers.Generation, key)
			if err != nil {
				return err
			}
			raw, err = o.barriers.Snapshot.GetContext(ctx, primary)
			if errors.Is(err, tarp.ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			floor, err = decodeFloor(key.Kind, raw)
			return err
		}
		if err != nil || len(raw) == 0 {
			return err
		}
		floor, err = decodeFloor(key.Kind, raw)
		return err
	})
	return floor, err
}

// PutTombstone replaces one exact unpublished replay D4 postimage. A zero Floor is a
// clear. Scratch membership and its deadline order publish together.
func (o *VertexFloorReplayOverlay[K, V]) PutTombstone(ctx context.Context, key K, floor Floor) error {
	return o.putFloor(ctx, FloorKey[K]{Kind: VertexTombstone, Key: key}, floor)
}

// PutBarrier installs the permanent floor postimage, including zero clears.
func (o *VertexFloorReplayOverlay[K, V]) PutBarrier(ctx context.Context, key K, stamp hlc.Timestamp) error {
	if !o.TracksBarriers() {
		return ErrGenerationChanged
	}
	return o.putFloor(ctx, FloorKey[K]{Kind: VertexBarrier, Key: key}, Floor{HLC: stamp})
}

func (o *VertexFloorReplayOverlay[K, V]) putFloor(ctx context.Context, key FloorKey[K], floor Floor) error {
	db := o.db
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.vertexFloorReplay != o.id {
		return ErrGenerationClosed
	}
	primary, err := o.rows.floorKey(o.id, key)
	if err != nil {
		return err
	}
	var encoded []byte
	if floor != (Floor{}) {
		if err := validateFloor(key.Kind, floor); err != nil {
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
		if key.Kind == VertexTombstone && len(previous) != 0 {
			old, err := decodeFloor(VertexTombstone, previous)
			if err != nil {
				return err
			}
			batch.Delete(vertexDeadlineKey(o.id, primary, old.Expiration))
		}
		batch.Put(primary, encoded)
		if key.Kind == VertexTombstone && len(encoded) != 0 {
			batch.Put(vertexDeadlineKey(o.id, primary, floor.Expiration), nil)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return db.apply(&batch)
	})
}

// VisitTombstones merges the D4 primary and scratch edits in tuple order. It visits
// each effective floor once and retains at most one row from each stream.
func (o *VertexFloorReplayOverlay[K, V]) VisitTombstones(ctx context.Context, emit func(K, Floor) error) error {
	return o.visitFloors(ctx, VertexTombstone, emit)
}

// VisitBarriers verifies the unchanged active Barrier base before export,
// then streams the effective ordered rows. A service-only commit can change
// the manifest revision without changing that base.
func (o *VertexFloorReplayOverlay[K, V]) VisitBarriers(ctx context.Context, emit func(K, hlc.Timestamp) error) error {
	if !o.TracksBarriers() {
		return ErrGenerationChanged
	}
	return o.visitFloors(ctx, VertexBarrier, func(key K, floor Floor) error { return emit(key, floor.HLC) })
}

func (o *VertexFloorReplayOverlay[K, V]) visitFloors(ctx context.Context, kind FloorKind, emit func(K, Floor) error) error {
	return o.read(ctx, func(view *ReadView) error {
		original := view
		if kind == VertexBarrier {
			original = o.barriers
			if err := checkReplayBarrierPreimage(ctx, original, view); err != nil {
				return err
			}
		}
		base := vertexDeadlinePrefix(original.Generation, byte(kind))
		scratch := vertexDeadlinePrefix(o.id, byte(kind))
		next, stop := iter.Pull2(view.Snapshot.ScanPrefix(ctx, scratch))
		defer stop()
		edit, editErr, more := next()
		visit := func(row tarp.Entry) error {
			if len(row.Value) == 0 {
				return nil
			}
			key, err := o.rows.decodeFloorKey(kind, row.Key)
			if err != nil {
				return err
			}
			floor, err := decodeFloor(kind, row.Value)
			if err != nil {
				return err
			}
			return emit(key.Key, floor)
		}
		for row, err := range original.Snapshot.ScanPrefix(ctx, base) {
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

func checkReplayBarrierPreimage(ctx context.Context, original, current *ReadView) error {
	if original.Revision == current.Revision {
		return ctx.Err()
	}
	base := vertexDeadlinePrefix(original.Generation, byte(VertexBarrier))
	active := vertexDeadlinePrefix(current.Generation, byte(VertexBarrier))
	next, stop := iter.Pull2(current.Snapshot.ScanPrefix(ctx, active))
	defer stop()
	for old, err := range original.Snapshot.ScanPrefix(ctx, base) {
		if err != nil {
			return err
		}
		row, err, found := next()
		if err != nil {
			return err
		}
		if !found || !bytes.Equal(old.Key[len(base):], row.Key[len(active):]) || !bytes.Equal(old.Value, row.Value) {
			return ErrGenerationChanged
		}
	}
	if _, err, found := next(); err != nil {
		return err
	} else if found {
		return ErrGenerationChanged
	}
	return ctx.Err()
}

// OldestTombstone reports the exact effective minimum on one borrowed cut. Only
// masked earlier deadlines and the leading visible index rows are read.
func (o *VertexFloorReplayOverlay[K, V]) OldestTombstone(ctx context.Context) (oldest time.Time, err error) {
	index := tombstoneDeadlineIndexes[vertexDeadlineIndex]
	err = o.read(ctx, func(view *ReadView) error {
		snap := view.Snapshot
		scratchPrefix := vertexDeadlinePrefix(o.id, rowcodec.VertexTombstoneDeadlineFamily)
		lower, upper := tarp.PrefixRange(scratchPrefix)
		for row, err := range snap.ScanRange(ctx, append(lower, 0), upper) {
			if err != nil {
				return err
			}
			_, oldest, err = index.readPrimary(ctx, snap, o.id, row)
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
			primary, deadline, err := index.readPrimary(ctx, snap, view.Generation, row)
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
