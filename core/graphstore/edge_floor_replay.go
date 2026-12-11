package graphstore

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/hlc"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/tarp"
)

// EdgeFloorReplayOverlay owns changed D3 and D4 and exact removed headers
// in a private generation that cannot be selected.
type EdgeFloorReplayOverlay[K comparable, V any] struct {
	db   *DB
	rows *Rows[K, V]
	base EdgeTombstoneWitness
	id   uint64
}

// BeginEdgeFloorReplay reserves scratch without changing the selected Edge cut.
func (r *Rows[K, V]) BeginEdgeFloorReplay(ctx context.Context, db *DB, base EdgeTombstoneWitness) (*EdgeFloorReplayOverlay[K, V], error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	if err := db.available(); err != nil {
		return nil, err
	}
	if !base.Certified() || base.db != db {
		return nil, ErrGenerationChanged
	}
	if db.edgeFloorReplay != 0 {
		return nil, ErrGenerationBusy
	}
	next := db.head
	if next.allocated == math.MaxUint64 {
		return nil, errors.New("graphstore: exhausted generation IDs")
	}
	next.allocated++
	owner := &EdgeFloorReplayOverlay[K, V]{db: db, rows: r, base: base, id: next.allocated}
	view, err := db.Read()
	if err != nil {
		return nil, err
	}
	adopted := false
	defer func() {
		if !adopted {
			_ = view.Close()
		}
	}()
	if err := owner.checkWitness(ctx, view); err != nil {
		return nil, err
	}
	db.interruptKeyOrder()
	var batch tarp.WriteBatch
	batch.Put(generationMarker(owner.id), nil)
	if err := db.commit(next, &batch); err != nil {
		return nil, err
	}
	db.edgeFloorReplay = owner.id
	db.edgeFloorReplayPin = view
	adopted = true
	return owner, nil
}

// Close releases the scratch generation after successful selection. A refused
// selector leaves the same owner available for the next replay attempt.
func (o *EdgeFloorReplayOverlay[K, V]) Close() {
	o.db.mu.Lock()
	defer o.db.mu.Unlock()
	if o.db.edgeFloorReplay == o.id {
		o.db.edgeFloorReplay = 0
		if pin := o.db.edgeFloorReplayPin; pin != nil {
			o.db.edgeFloorReplayPin = nil
			_ = pin.Close()
		}
		o.db.requestReclamation()
	}
}

func (o *EdgeFloorReplayOverlay[K, V]) checkBase(ctx context.Context) error {
	return o.read(ctx, func(*ReadView) error { return ctx.Err() })
}

// Validate confirms a retry still owns scratch on the original Edge cut.
func (o *EdgeFloorReplayOverlay[K, V]) Validate(ctx context.Context) error {
	o.db.mu.Lock()
	defer o.db.mu.Unlock()
	if o.db.edgeFloorReplay != o.id {
		return ErrGenerationClosed
	}
	return o.checkBase(ctx)
}

func (o *EdgeFloorReplayOverlay[K, V]) read(ctx context.Context, inspect func(*ReadView) error) error {
	return o.db.WithReadView(func(view *ReadView) error {
		if err := o.checkWitness(ctx, view); err != nil {
			return err
		}
		return inspect(view)
	})
}

func (o *EdgeFloorReplayOverlay[K, V]) checkWitness(ctx context.Context, view *ReadView) error {
	if view == nil || view.Database() != o.db {
		return ErrGenerationChanged
	}
	witness, err := view.EdgeTombstoneWitness(ctx)
	if err != nil {
		return err
	}
	if witness != o.base {
		return ErrGenerationChanged
	}
	return ctx.Err()
}

// ValidateExportBase admits the export's exact base and its scratch rows.
// A service-only revision may advance without changing the replay's Graph.
func (o *EdgeFloorReplayOverlay[K, V]) ValidateExportBase(ctx context.Context, view *ReadView) error {
	o.db.mu.Lock()
	defer o.db.mu.Unlock()
	base := o.db.edgeFloorReplayPin
	if o.db.edgeFloorReplay != o.id || base == nil {
		return ErrGenerationClosed
	}
	if err := o.checkWitness(ctx, view); err != nil {
		return err
	}
	if base.Generation != view.Generation {
		return ErrGenerationChanged
	}
	if base.Revision == view.Revision {
		return nil
	}
	same, err := base.Rows().EqualGraph(ctx, view.Rows())
	if err == nil && !same {
		err = fmt.Errorf("%w: selected Graph changed during Edge replay", ErrInvalidRow)
	}
	return err
}

// RemovedHeader reads the committed predecessor masked by an accepted replay
// effect. The caller has validated this exact export base, including scratch.
func (o *EdgeFloorReplayOverlay[K, V]) RemovedHeader(view *ReadView, key EdgeKey[K]) (Edge, bool, error) {
	return o.rows.GetEdge(view.Snapshot, o.id, key)
}

// VerifyBaseTopology certifies the original pin that supplies replay
// preimages for a durable-only Edge projection.
func (o *EdgeFloorReplayOverlay[K, V]) VerifyBaseTopology(ctx context.Context, lineage uint64) (TopologyStats, error) {
	o.db.mu.Lock()
	defer o.db.mu.Unlock()
	base := o.db.edgeFloorReplayPin
	if o.db.edgeFloorReplay != o.id || base == nil {
		return TopologyStats{}, ErrGenerationClosed
	}
	if base.Lineage() != lineage {
		return TopologyStats{}, ErrGenerationChanged
	}
	return base.Rows().VerifyTopology(ctx)
}

// ReadEdgeBase borrows the original replay pin and the effective scratch
// floors for one key. An exact retirement masks its original header. The
// visitor must not retain the view or write to this store.
func (o *EdgeFloorReplayOverlay[K, V]) ReadEdgeBase(ctx context.Context, key EdgeKey[K],
	visit func(*ReadView, Edge, bool, EdgeCausalFloors) error,
) error {
	o.db.mu.Lock()
	defer o.db.mu.Unlock()
	base := o.db.edgeFloorReplayPin
	if o.db.edgeFloorReplay != o.id || base == nil {
		return ErrGenerationClosed
	}
	return o.read(ctx, func(current *ReadView) error {
		header, found, err := o.rows.GetEdge(base.Snapshot, base.Generation, key)
		if err != nil {
			return err
		}
		removed, retired, err := o.RemovedHeader(current, key)
		if err != nil {
			return err
		}
		if retired && (!found || removed != header) {
			return fmt.Errorf("%w: replay retirement differs from the original header", ErrInvalidRow)
		}
		if found {
			err = o.rows.CheckIncomingEdge(base.Snapshot, base.Generation, key)
		} else {
			err = o.rows.VerifyNoEdgeRows(ctx, base.Snapshot, base.Generation, key)
		}
		if err != nil {
			return err
		}
		floors, err := o.floorsOnCut(ctx, current, key)
		if err != nil {
			return err
		}
		if retired {
			header, found = Edge{}, false
		}
		return visit(base, header, found, floors)
	})
}

// Floors resolves the effective D3 and D4 under the original Edge witness.
func (o *EdgeFloorReplayOverlay[K, V]) Floors(ctx context.Context, edge EdgeKey[K]) (floors EdgeCausalFloors, err error) {
	o.db.mu.Lock()
	defer o.db.mu.Unlock()
	if o.db.edgeFloorReplay != o.id {
		return floors, ErrGenerationClosed
	}
	err = o.read(ctx, func(view *ReadView) error {
		floors, err = o.floorsOnCut(ctx, view, edge)
		return err
	})
	return floors, err
}

func (o *EdgeFloorReplayOverlay[K, V]) floorsOnCut(ctx context.Context, view *ReadView, edge EdgeKey[K]) (EdgeCausalFloors, error) {
	floors, err := o.rows.ReadEdgeCausalFloors(ctx, view.Rows(), edge)
	if err != nil {
		return EdgeCausalFloors{}, err
	}
	barrier, err := o.scratchFloor(ctx, view, edge, EdgeBarrier, Floor{HLC: floors.Barrier})
	if err != nil {
		return EdgeCausalFloors{}, err
	}
	tombstone, err := o.scratchFloor(ctx, view, edge, EdgeTombstone, floors.Tombstone)
	return EdgeCausalFloors{Barrier: barrier.HLC, Tombstone: tombstone}, err
}

func (o *EdgeFloorReplayOverlay[K, V]) scratchFloor(ctx context.Context, view *ReadView, edge EdgeKey[K], kind FloorKind, selected Floor) (Floor, error) {
	key, err := o.rows.floorKey(o.id, FloorKey[K]{Kind: kind, Tail: edge.Tail, Head: edge.Head})
	if err != nil {
		return Floor{}, err
	}
	row, err := tarpstorage.GraphRecords.Read(ctx, view.Snapshot, key, checkReplayFloorWidth)
	if errors.Is(err, tarp.ErrNotFound) {
		return selected, nil
	}
	if err != nil || len(row) == 0 {
		return Floor{}, err
	}
	return decodeFloor(kind, row)
}

// Replace stores one checked Edge floor transition. An explicit zero masks a
// row from the selected base. Both changed families belong to one Tarp batch.
func (o *EdgeFloorReplayOverlay[K, V]) Replace(ctx context.Context, edge EdgeKey[K], before, after EdgeCausalFloors) error {
	return o.replace(ctx, edge, before, after, false)
}

// Retire masks a committed header removed by an accepted replay effect and
// replaces its floors in the same scratch batch. Replay-created headers
// have no committed predecessor to mask.
func (o *EdgeFloorReplayOverlay[K, V]) Retire(ctx context.Context, edge EdgeKey[K], before, after EdgeCausalFloors) error {
	return o.replace(ctx, edge, before, after, true)
}

func (o *EdgeFloorReplayOverlay[K, V]) replace(ctx context.Context, edge EdgeKey[K], before, after EdgeCausalFloors, retire bool) error {
	db := o.db
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.edgeFloorReplay != o.id || db.edgeFloorReplayPin == nil {
		return ErrGenerationClosed
	}
	return o.read(ctx, func(view *ReadView) error {
		current, err := o.floorsOnCut(ctx, view, edge)
		if err != nil {
			return err
		}
		if current.Barrier != before.Barrier || !sameReplayFloor(current.Tombstone, before.Tombstone) {
			return fmt.Errorf("%w: Edge replay floor differs from its predecessor", ErrInvalidRow)
		}
		var batch tarp.WriteBatch
		if retire {
			base := db.edgeFloorReplayPin
			header, present, err := o.rows.GetEdge(base.Snapshot, base.Generation, edge)
			if err != nil {
				return err
			}
			if present {
				key, err := o.rows.edgeKey(o.id, rowcodec.EdgeFamily, edge)
				if err != nil {
					return err
				}
				// The replay range owns no Source rows or serving incarnation.
				// Its private header witnesses only the predecessor's floor.
				batch.Put(key, encodeScopedEdge(selectedSourceHeader{edge: header, incarnation: 1, revision: 1}))
			}
		}
		if before.Barrier != after.Barrier {
			if err := o.putFloor(ctx, view.Snapshot, &batch, edge, EdgeBarrier, Floor{HLC: after.Barrier}); err != nil {
				return err
			}
		}
		if !sameReplayFloor(before.Tombstone, after.Tombstone) {
			if err := o.putFloor(ctx, view.Snapshot, &batch, edge, EdgeTombstone, after.Tombstone); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if batch.Len() == 0 {
			return nil
		}
		return db.apply(&batch)
	})
}

func sameReplayFloor(a, b Floor) bool {
	return a.HLC == b.HLC && a.Expiration.Equal(b.Expiration)
}

func (o *EdgeFloorReplayOverlay[K, V]) putFloor(ctx context.Context, snap *tarp.Snapshot,
	batch *tarp.WriteBatch, edge EdgeKey[K], kind FloorKind, floor Floor,
) error {
	key, err := o.rows.floorKey(o.id, FloorKey[K]{Kind: kind, Tail: edge.Tail, Head: edge.Head})
	if err != nil {
		return err
	}
	var row []byte
	if floor != (Floor{}) {
		if err := validateFloor(kind, floor); err != nil {
			return err
		}
		row = rowcodec.AppendMetadata(nil, floor.Expiration, floor.HLC)
	}
	if kind == EdgeTombstone {
		index := tombstoneDeadlineIndexes[edgeDeadlineIndex]
		previous, err := tarpstorage.GraphRecords.Read(ctx, snap, key, checkReplayFloorWidth)
		if err != nil && !errors.Is(err, tarp.ErrNotFound) {
			return err
		}
		if len(previous) != 0 {
			old, err := decodeFloor(EdgeTombstone, previous)
			if err != nil {
				return err
			}
			if err := index.checkCompanion(ctx, snap, o.id, key, old.Expiration); err != nil {
				return err
			}
			projected, err := index.key(o.id, key, old.Expiration)
			if err != nil {
				return err
			}
			batch.Delete(projected)
		}
		if len(row) != 0 {
			projected, err := index.key(o.id, key, floor.Expiration)
			if err != nil {
				return err
			}
			batch.Put(projected, nil)
		}
	}
	batch.Put(key, row)
	return nil
}

// OldestTombstone reads the effective replay minimum from the selected and
// scratch deadline streams on one verified cut.
func (o *EdgeFloorReplayOverlay[K, V]) OldestTombstone(ctx context.Context) (oldest time.Time, err error) {
	o.db.mu.Lock()
	defer o.db.mu.Unlock()
	if o.db.edgeFloorReplay != o.id {
		return time.Time{}, ErrGenerationClosed
	}
	index := tombstoneDeadlineIndexes[edgeDeadlineIndex]
	err = o.read(ctx, func(view *ReadView) error {
		oldest, err = index.oldestWithScratch(ctx, view.Snapshot, view.Generation, o.id)
		return err
	})
	return oldest, err
}

// VisitBarriers streams the effective Edge D3 in key order.
func (o *EdgeFloorReplayOverlay[K, V]) VisitBarriers(ctx context.Context, emit func(EdgeKey[K], hlc.Timestamp) error) error {
	return o.visit(ctx, EdgeBarrier, func(entry FloorEntry[K]) error {
		return emit(EdgeKey[K]{Tail: entry.Key.Tail, Head: entry.Key.Head}, entry.Floor.HLC)
	})
}

// VisitTombstones streams the effective Edge D4, including retained elapsed rows.
func (o *EdgeFloorReplayOverlay[K, V]) VisitTombstones(ctx context.Context, emit func(EdgeKey[K], Floor) error) error {
	return o.visit(ctx, EdgeTombstone, func(entry FloorEntry[K]) error {
		return emit(EdgeKey[K]{Tail: entry.Key.Tail, Head: entry.Key.Head}, entry.Floor)
	})
}

func (o *EdgeFloorReplayOverlay[K, V]) visit(ctx context.Context, kind FloorKind, emit func(FloorEntry[K]) error) (err error) {
	// Pin the active plus scratch rows while the scratch is still owned.
	o.db.mu.Lock()
	if o.db.edgeFloorReplay != o.id {
		o.db.mu.Unlock()
		return ErrGenerationClosed
	}
	view, err := o.db.Read()
	o.db.mu.Unlock()
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, view.Close()) }()
	witness, err := view.EdgeTombstoneWitness(ctx)
	if err != nil {
		return err
	}
	if witness != o.base {
		return ErrGenerationChanged
	}
	count, expected := uint64(0), witness.barriers
	if kind == EdgeTombstone {
		expected = witness.tombstones
	}
	verify := func(row tarp.Entry) error {
		count++
		if kind == EdgeTombstone {
			floor, err := decodeFloor(kind, row.Value)
			if err != nil {
				return err
			}
			return tombstoneDeadlineIndexes[edgeDeadlineIndex].checkCompanion(ctx, view.Snapshot, view.Generation, row.Key, floor.Expiration)
		}
		return nil
	}
	if err := o.rows.visitReplayFloors(ctx, view, view.Snapshot, o.id, kind, verify, emit); err != nil {
		return err
	}
	if count != expected {
		return fmt.Errorf("%w: Edge replay base has %d floors in family %d, expected %d", ErrInvalidRow, count, kind, expected)
	}
	return nil
}
