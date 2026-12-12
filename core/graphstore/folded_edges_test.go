package graphstore

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestFoldedEdgesMergesOrderedSources(t *testing.T) {
	db, err := tarp.Open(t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(0, 0).UTC()
	later := now.Add(time.Hour)
	k := EdgeKey[string]{Tail: "a\x00", Head: "a"}
	next := EdgeKey[string]{Tail: k.Tail, Head: k.Head + "\x00東"}
	missing := EdgeKey[string]{Tail: "a\x00z", Head: "dangling"}
	var b tarp.WriteBatch
	b.Put([]byte(manifestKey), (manifest{node: hlc.NodeID{1}, active: 1, allocated: 1}).encode())
	var pairCancel = EdgeKey[string]{Tail: "a\x00c", Head: "d"}
	if err := errors.Join(
		rows.PutVertex(&b, 1, k.Tail, Vertex[string]{}),
		rows.PutVertex(&b, 1, k.Head, Vertex[string]{}),
		putResetForTest(rows, &b, 1, EdgeKey[string]{Tail: "a", Head: "outside"}, Edge{}, Source{Weight: 1}),
		putResetForTest(rows, &b, 1, k, Edge{LastOrdinal: 2}, Source{Weight: 1 << 50}),
		putResetForTest(rows, &b, 1, next, Edge{}, Source{Weight: float32(math.Inf(-1)), DerivedAggregate: true}),
		putResetForTest(rows, &b, 1, pairCancel, Edge{LastOrdinal: 2}, Source{Weight: 1}),
		rows.ReplaceSource(&b, 1, pairCancel, SourceID{Ordinal: 2}, nil, &Source{Weight: -1}),
		rows.PutEdge(&b, 1, missing, Edge{LastOrdinal: 1}),
		rows.ReplaceSource(&b, 1, missing, SourceID{Ordinal: 1}, nil, &Source{Weight: 5, Expiration: later}),
		rows.ReplaceSource(&b, 1, k, SourceID{Ordinal: 1}, nil, &Source{Weight: -1 << 50}),
		rows.ReplaceSource(&b, 1, k, SourceID{Ordinal: 2}, nil, &Source{Weight: 1, Expiration: now}),
		rows.ReplaceSource(&b, 1, k, SourceID{ContribID: [24]byte{4}}, nil, &Source{HLC: hlc.Timestamp{WallNs: 3}, Weight: 9, Expiration: later}),
		rows.MarkSourceOrder(&b, 1),
	); err != nil {
		t.Fatal(err)
	}
	if err := db.Apply(&b); err != nil {
		t.Fatal(err)
	}
	snap, err := db.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	view := GenerationRows{&generationCut{snapshot: snap, generation: 1}}
	var found []FoldedEdge[string]
	for row, err := range rows.OrderedFoldedEdges(t.Context(), view, "a\x00", now) {
		if err != nil {
			t.Fatal(err)
		}
		found = append(found, row)
	}
	if len(found) != 3 || found[0].Key != k || found[0].Detail.Weight != 9 || !found[0].Detail.Expiration.IsZero() ||
		found[1].Key != next || !math.IsInf(float64(found[1].Detail.Weight), -1) ||
		found[2].Key != missing || found[2].Detail.Weight != 5 {
		t.Fatalf("folded rows: %+v", found)
	}
	point, err := rows.EdgeAt(t.Context(), view, k, now)
	if err != nil || point != found[0].Detail {
		t.Fatalf("point/scan mismatch: %+v, %v", point, err)
	}
	var orphan tarp.WriteBatch
	if err := rows.ReplaceSource(&orphan, 1, EdgeKey[string]{Tail: "0", Head: "x"}, SourceID{Ordinal: 1}, nil, &Source{Weight: 7}); err != nil {
		t.Fatal(err)
	}
	if err := db.Apply(&orphan); err != nil {
		t.Fatal(err)
	}
	latest, err := db.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer latest.Close()
	latestRows := GenerationRows{&generationCut{snapshot: latest, generation: 1}}
	var scanErr error
	for _, err := range rows.OrderedFoldedEdges(t.Context(), latestRows, "", now) {
		if err == nil {
			t.Fatal("fold yielded an Edge before rejecting the preceding unowned Source")
		}
		scanErr = err
	}
	if !errors.Is(scanErr, ErrInvalidRow) {
		t.Fatalf("unowned source error = %v", scanErr)
	}
}

func TestOrderedFoldedEdgesRequiresSourceOrderOnlyForMatchingSources(t *testing.T) {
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
	key := EdgeKey[string]{Tail: "matching", Head: "endpoint"}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer Writer) error {
		return putResetForTest(rows, writer, gen, key, Edge{}, Source{Weight: 1})
	}); err != nil {
		t.Fatal(err)
	}
	read := func() GenerationRows {
		t.Helper()
		cut, err := db.Read()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cut.Close() })
		return cut.Rows()
	}
	before := read()
	for row, err := range rows.OrderedFoldedEdges(ctx, before, "none", time.Time{}) {
		t.Fatalf("empty prefix returned %+v, %v", row, err)
	}
	checkUnmarked := func() {
		t.Helper()
		var got error
		for _, err := range rows.OrderedFoldedEdges(ctx, before, "match", time.Time{}) {
			got = err
			break
		}
		if !errors.Is(got, ErrInvalidRow) {
			t.Fatalf("unmarked Fold error = %v", got)
		}
	}
	checkUnmarked()
	if err := rows.BuildSourceOrder(ctx, db); err != nil {
		t.Fatal(err)
	}
	var found int
	for row, err := range rows.OrderedFoldedEdges(ctx, read(), "match", time.Time{}) {
		if err != nil || row.Key != key || row.Detail.Weight != 1 {
			t.Fatalf("certified edge = %+v, %v", row, err)
		}
		found++
	}
	if found != 1 {
		t.Fatalf("certified fold returned %d edges", found)
	}
	checkUnmarked()
}
