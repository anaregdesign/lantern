package graphstore

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestEdgeFloorReplayOwnsOnlyItsCertifiedCut(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	key := func(head string) EdgeKey[string] { return EdgeKey[string]{Tail: "tail", Head: head} }
	floorKey := func(kind FloorKind, head string) FloorKey[string] {
		k := key(head)
		return FloorKey[string]{Kind: kind, Tail: k.Tail, Head: k.Head}
	}
	old, next := hlc.Timestamp{WallNs: 1}, hlc.Timestamp{WallNs: 2}
	marker := Floor{HLC: old, Expiration: time.Unix(100, 0)}
	oldHeader := Edge{HLC: old, LastOrdinal: 3}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		return errors.Join(
			rows.PutEdge(w, gen, key("a"), oldHeader),
			rows.PutFloor(w, gen, floorKey(EdgeBarrier, "z"), Floor{HLC: old}),
			rows.PutFloor(w, gen, floorKey(EdgeTombstone, "a"), marker),
			rows.PutFloor(w, gen, floorKey(EdgeTombstone, "c"), marker),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	pin, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pin.Close() })
	witness, err := pin.EdgeTombstoneWitness(ctx)
	if err != nil {
		t.Fatal(err)
	}
	replay, err := rows.BeginEdgeFloorReplay(ctx, db, witness)
	if err != nil {
		t.Fatal(err)
	}
	defer replay.Close()
	if _, err := rows.BeginEdgeFloorReplay(ctx, db, witness); !errors.Is(err, ErrGenerationBusy) {
		t.Fatalf("allocated a second Edge scratch owner: %v", err)
	}
	want := EdgeCausalFloors{Barrier: next}
	if err := replay.Retire(ctx, key("a"), EdgeCausalFloors{Tombstone: marker}, want); err != nil {
		t.Fatal(err)
	}
	stale := marker
	stale.Expiration = stale.Expiration.Add(time.Second)
	if err := replay.Replace(ctx, key("c"), EdgeCausalFloors{Tombstone: stale}, want); !errors.Is(err, ErrInvalidRow) {
		t.Fatalf("equal HLC masked a different retained D4 deadline: %v", err)
	}
	if got, err := replay.Floors(ctx, key("a")); got != want || err != nil {
		t.Fatalf("edited floors = %+v/%v, want %+v", got, err, want)
	}
	if got, err := rows.ReadEdgeCausalFloors(ctx, pin.Rows(), key("a")); got.Barrier != (hlc.Timestamp{}) ||
		!sameReplayFloor(got.Tombstone, marker) || err != nil {
		t.Fatalf("scratch changed its base pin: %+v/%v", got, err)
	}
	if err := db.Update(func(gen uint64, _ *tarp.Snapshot, w *tarp.WriteBatch) error {
		w.Put(append(ServicePrefix(gen), 10), []byte("new service revision"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *ReadView) error {
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		if err := replay.ValidateExportBase(cancelled, view); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled export validation = %v", err)
		}
		if err := replay.ValidateExportBase(ctx, view); err != nil {
			return err
		}
		got, found, err := replay.RemovedHeader(view, key("a"))
		if err != nil || !found || got != oldHeader {
			t.Fatalf("replay retirement = %+v/%t/%v, want %+v", got, found, err, oldHeader)
		}
		if _, found, err := replay.RemovedHeader(view, key("z")); err != nil || found {
			t.Fatalf("untouched header recorded a replay retirement: %t/%v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		return rows.PutFloor(w, gen, FloorKey[string]{Kind: VertexBarrier, Key: "unrelated"}, Floor{HLC: next})
	}); err != nil {
		t.Fatal(err)
	}
	if err := replay.Validate(ctx); err != nil {
		t.Fatalf("an unrelated Vertex floor invalidated the Edge witness: %v", err)
	}
	if err := db.WithReadView(func(view *ReadView) error { return replay.ValidateExportBase(ctx, view) }); !errors.Is(err, ErrInvalidRow) {
		t.Fatalf("export borrowed a changed Graph under its old Edge floor witness: %v", err)
	}
	var barriers, tombstones []string
	if err := db.Reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	if err := replay.VisitBarriers(ctx, func(key EdgeKey[string], _ hlc.Timestamp) error {
		barriers = append(barriers, key.Head)
		return nil
	}); err != nil || !slices.Equal(barriers, []string{"a", "z"}) {
		t.Fatalf("ordered effective barriers = %v/%v", barriers, err)
	}
	if err := replay.VisitTombstones(ctx, func(key EdgeKey[string], _ Floor) error {
		tombstones = append(tombstones, key.Head)
		return nil
	}); err != nil || !slices.Equal(tombstones, []string{"c"}) {
		t.Fatalf("ordered effective tombstones = %v/%v", tombstones, err)
	}
	assertMinimum := func(want time.Time) {
		t.Helper()
		if got, err := replay.OldestTombstone(ctx); err != nil || !got.Equal(want) {
			t.Fatalf("effective oldest Edge deadline = %v/%v, want %v", got, err, want)
		}
	}
	assertMinimum(marker.Expiration)
	early := EdgeCausalFloors{Tombstone: Floor{HLC: next, Expiration: marker.Expiration.Add(-time.Second)}}
	late := EdgeCausalFloors{Tombstone: Floor{HLC: next, Expiration: marker.Expiration.Add(time.Second)}}
	if err := replay.Replace(ctx, key("b"), EdgeCausalFloors{}, early); err != nil {
		t.Fatal(err)
	}
	assertMinimum(early.Tombstone.Expiration)
	if err := replay.Replace(ctx, key("b"), early, late); err != nil {
		t.Fatal(err)
	}
	assertMinimum(marker.Expiration)
	if err := replay.Replace(ctx, key("c"), EdgeCausalFloors{Tombstone: marker}, EdgeCausalFloors{}); err != nil {
		t.Fatal(err)
	}
	assertMinimum(late.Tombstone.Expiration)
	if err := replay.Replace(ctx, key("b"), late, EdgeCausalFloors{}); err != nil {
		t.Fatal(err)
	}
	assertMinimum(time.Time{})
	primary, err := rows.floorKey(pin.Generation, floorKey(EdgeTombstone, "a"))
	if err != nil {
		t.Fatal(err)
	}
	companion := requireTombstoneDeadlineKey(t, edgeDeadlineIndex, pin.Generation, primary, marker.Expiration)
	if err := db.raw.Delete(companion); err != nil {
		t.Fatal(err)
	}
	if err := replay.VisitTombstones(ctx, func(EdgeKey[string], Floor) error { return nil }); !errors.Is(err, ErrInvalidRow) {
		t.Fatalf("scratch export accepted a missing D4 companion under a zero mask: %v", err)
	}
	if err := db.raw.Put(companion, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		return rows.PutFloor(w, gen, floorKey(EdgeBarrier, "z"), Floor{HLC: next})
	}, nil, TombstoneWitnesses{Edge: witness}); err != nil {
		t.Fatal(err)
	}
	if err := replay.Validate(ctx); !errors.Is(err, ErrGenerationChanged) {
		t.Fatalf("scratch accepted a different Edge revision: %v", err)
	}
	replay.Close()
	if db.edgeFloorReplayPin != nil {
		t.Fatal("closing replay scratch kept the original Graph pin")
	}
	if _, err := replay.Floors(ctx, key("a")); !errors.Is(err, ErrGenerationClosed) {
		t.Fatalf("released scratch remained readable: %v", err)
	}
	if err := db.Reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.raw.Get(generationMarker(replay.id)); !errors.Is(err, tarp.ErrNotFound) {
		t.Fatalf("released scratch remained allocated: %v", err)
	}
}
