package graphstore

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestRowsPersistExactGraphAndDifferentiateFailures(t *testing.T) {
	rows, err := NewRows[string, float32](tarp.StringCodec{}, tarp.Float32Codec{})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	db, err := tarp.Open(dir, tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Unix(-44, 567).UTC()
	ts := hlc.Timestamp{WallNs: -2, Logical: 9, NodeID: hlc.NodeID{3}}
	weight := math.Float32frombits(0x7fc00123)
	key := EdgeKey[string]{Tail: "a\x00", Head: "東"}
	base := Source{Weight: weight, HLC: ts, Expiration: deadline, DerivedAggregate: true}
	var b tarp.WriteBatch
	for _, err := range []error{
		rows.PutVertex(&b, 1, key.Tail, Vertex[float32]{weight, deadline, ts}),
		putResetForTest(rows, &b, 1, key, Edge{HLC: ts, LastOrdinal: 2}, base),
		rows.PutSource(&b, 1, key, SourceID{Ordinal: 1}, Source{Weight: 1}),
		rows.PutSource(&b, 1, key, SourceID{Ordinal: 2}, Source{Weight: 2}),
		rows.PutSource(&b, 1, key, SourceID{ContribID: [24]byte{1}}, Source{Weight: 3, HLC: ts}),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Apply(&b); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = tarp.OpenExisting(t.Context(), dir, tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	snap, err := db.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	vertex, found, err := rows.GetVertex(snap, 1, key.Tail)
	if err != nil || !found || vertex.HLC != ts || !vertex.Expiration.Equal(deadline) || math.Float32bits(vertex.Value) != math.Float32bits(weight) {
		t.Fatalf("vertex %#v %v %v", vertex, found, err)
	}
	edge, found, err := rows.GetEdge(snap, 1, key)
	if err != nil || !found || edge != (Edge{HLC: ts, LastOrdinal: 2}) {
		t.Fatalf("edge %#v %v %v", edge, found, err)
	}
	want := []SourceID{{}, {Ordinal: 1}, {Ordinal: 2}, {ContribID: [24]byte{1}}}
	var count int
	for entry, err := range rows.Sources(t.Context(), snap, 1, key) {
		if err != nil || count >= len(want) || entry.ID != want[count] {
			t.Fatalf("source %d = %#v, err=%v", count, entry, err)
		}
		if count == 0 {
			if !entry.Source.Equal(base) {
				t.Fatalf("reset source after reopen = %#v", entry)
			}
		} else if entry.Source.Weight != float32(count) {
			t.Fatalf("Add source %#v", entry)
		}
		point, found, err := rows.GetSource(snap, 1, key, entry.ID)
		if err != nil || !found || !point.Equal(entry.Source) {
			t.Fatalf("point source %#v, found=%t, err=%v", point, found, err)
		}
		count++
	}
	if count != len(want) {
		t.Fatalf("sources=%d", count)
	}
	if _, found, err := rows.GetVertex(snap, 2, key.Tail); err != nil || found {
		t.Fatalf("other generation returned %v %v", found, err)
	}
	if err := rows.PutSource(&b, 1, key, SourceID{ContribID: [24]byte{1}, Ordinal: 1}, Source{}); !errors.Is(err, ErrInvalidRow) {
		t.Fatalf("invalid source %v", err)
	}
	if err := rows.PutSource(&b, 1, key, SourceID{Ordinal: 1}, base); !errors.Is(err, ErrInvalidRow) {
		t.Fatalf("invalid aggregate %v", err)
	}

	b.Reset()
	if err := rows.DeleteSources(t.Context(), snap, &b, 1, key); err != nil {
		t.Fatal(err)
	}
	physical, err := rows.vertexKey(1, rowcodec.VertexFamily, key.Tail)
	if err != nil {
		t.Fatal(err)
	}
	b.Put(physical, []byte("malformed"))
	if err := db.Apply(&b); err != nil {
		t.Fatal(err)
	}
	next, err := db.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if _, found, err := rows.GetVertex(next, 1, key.Tail); found || !errors.Is(err, ErrInvalidRow) {
		t.Fatalf("malformed row returned %v %v", found, err)
	}
	if _, found, err := rows.GetSource(next, 1, key, SourceID{Ordinal: 1}); found || err != nil {
		t.Fatalf("removed source returned %v %v", found, err)
	}
	if _, found, err := rows.GetSource(snap, 1, key, SourceID{Ordinal: 1}); !found || err != nil {
		t.Fatalf("pinned source returned %v %v", found, err)
	}
	if err := next.Close(); err != nil {
		t.Fatal(err)
	}
	if _, found, err := rows.GetVertex(next, 1, key.Tail); found || !errors.Is(err, tarp.ErrClosed) {
		t.Fatalf("closed row returned %v %v", found, err)
	}
}

func TestVerifyNoEdgeRowsChecksPrimaryAndProjections(t *testing.T) {
	ctx := t.Context()
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	db, err := tarp.Open(t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Put([]byte(manifestKey), (manifest{node: hlc.NodeID{1}, active: 1, allocated: 1}).encode()); err != nil {
		t.Fatal(err)
	}
	old, err := db.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	var batch tarp.WriteBatch
	keys := make([]EdgeKey[string], 0, 4)
	for _, family := range [...]byte{rowcodec.EdgeFamily, rowcodec.IncomingEdgeFamily, rowcodec.SourceFamily, rowcodec.SourceOrderFamily} {
		key := EdgeKey[string]{Tail: string(rune('a' + family)), Head: "shared head"}
		keys = append(keys, key)
		switch family {
		case rowcodec.EdgeFamily, rowcodec.IncomingEdgeFamily:
			header, incoming, err := rows.edgeKeys(1, key)
			if err != nil {
				t.Fatal(err)
			}
			if family == rowcodec.EdgeFamily {
				batch.Put(header, encodeEdge(Edge{}))
			} else {
				batch.Put(incoming, nil)
			}
		case rowcodec.SourceFamily, rowcodec.SourceOrderFamily:
			tuple, err := rows.sourceTuple(1, rowcodec.SourceFamily, key, SourceID{ContribID: [24]byte{1}})
			if err != nil {
				t.Fatal(err)
			}
			if family == rowcodec.SourceFamily {
				physical, err := rowcodec.SourceTupleCodec.Encode(tuple)
				if err != nil {
					t.Fatal(err)
				}
				batch.Put(physical, encodeSource(Source{Weight: 1}))
			} else {
				order, err := tuple.OrderKey(hlc.Timestamp{WallNs: 10})
				if err != nil {
					t.Fatal(err)
				}
				batch.Put(order, nil)
			}
		}
	}
	if err := db.Apply(&batch); err != nil {
		t.Fatal(err)
	}
	current, err := db.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer current.Close()
	for _, key := range keys {
		if err := rows.VerifyNoEdgeRows(ctx, old, 1, key); err != nil {
			t.Fatalf("old cut for %+v = %v", key, err)
		}
		if err := rows.VerifyNoEdgeRows(ctx, current, 1, key); !errors.Is(err, ErrInvalidRow) {
			t.Fatalf("incomplete rows for %+v = %v, want invalid row", key, err)
		}
	}
	if err := rows.VerifyNoEdgeRows(ctx, current, 1, EdgeKey[string]{Tail: "other", Head: "shared head"}); err != nil {
		t.Fatal(err)
	}
}
