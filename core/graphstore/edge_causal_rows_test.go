package graphstore

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestEdgeCausalRecordsJoinAllFamiliesOnOneCut(t *testing.T) {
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
	a := EdgeKey[string]{Tail: "t\x00", Head: "a"}
	b := EdgeKey[string]{Tail: a.Tail, Head: "a\x00b"}
	c := EdgeKey[string]{Tail: a.Tail, Head: "c"}
	d := EdgeKey[string]{Tail: a.Tail, Head: "d"}
	stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
	deadline := time.Unix(111, 222).UTC()
	floor := Floor{HLC: stamp(3), Expiration: deadline}
	header := Edge{HLC: stamp(4), LastOrdinal: 8}
	d3 := func(key EdgeKey[string]) FloorKey[string] {
		return FloorKey[string]{Kind: EdgeBarrier, Tail: key.Tail, Head: key.Head}
	}
	d4 := func(key EdgeKey[string]) FloorKey[string] {
		return FloorKey[string]{Kind: EdgeTombstone, Tail: key.Tail, Head: key.Head}
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		return errors.Join(
			rows.PutEdge(w, gen, a, Edge{LastOrdinal: 2}),
			rows.PutEdge(w, gen, b, header),
			rows.PutFloor(w, gen, d3(b), Floor{HLC: stamp(2)}),
			rows.PutFloor(w, gen, d4(b), floor),
			rows.PutFloor(w, gen, d3(c), Floor{HLC: stamp(2)}),
			rows.PutFloor(w, gen, d4(d), floor),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	want := []EdgeCausalRecord[string]{
		{Key: a, Header: Edge{LastOrdinal: 2}, HeaderPresent: true},
		{Key: b, Header: header, HeaderPresent: true, Floors: EdgeCausalFloors{Barrier: stamp(2), Tombstone: floor}},
		{Key: c, Floors: EdgeCausalFloors{Barrier: stamp(2)}},
		{Key: d, Floors: EdgeCausalFloors{Tombstone: floor}},
	}
	check := func(view *ReadView, expected []EdgeCausalRecord[string]) error {
		t.Helper()
		var records []EdgeCausalRecord[string]
		for record, err := range rows.EdgeCausalRecords(ctx, view.Rows()) {
			if err != nil {
				return err
			}
			records = append(records, record)
		}
		if !slices.Equal(records, expected) {
			t.Fatalf("joined Edge floors = %+v, want %+v", records, expected)
		}
		return nil
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		return rows.DeleteFloor(w, gen, d4(d))
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *ReadView) error { return check(view, want[:3]) }); err != nil {
		t.Fatal(err)
	}
	if err := check(old, want); err != nil {
		t.Fatal(err)
	}
}
