package graphstore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestRecoveryRowsMergeVertexAndPermanentFloorOrder(t *testing.T) {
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
	stamp := hlc.Timestamp{WallNs: 3}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		for _, key := range []string{"m", "m\x00", "n"} {
			if err := rows.PutVertex(w, gen, key, Vertex[string]{Value: key, HLC: stamp}); err != nil {
				return err
			}
		}
		for _, key := range []string{"a", "m\x00", "m\x00\x00", "z"} {
			if err := rows.PutFloor(w, gen, FloorKey[string]{Kind: VertexBarrier, Key: key}, Floor{HLC: stamp}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *ReadView) error {
		recovery := rows.Recovery(view.Rows())
		var seen []string
		vertex := func(entry VertexEntry[string, string], barrier bool) error {
			if entry.Vertex.HLC != stamp || entry.Vertex.Value != entry.Key || barrier != (entry.Key == "m\x00") {
				t.Fatalf("merged Vertex = %+v, shared floor = %t", entry, barrier)
			}
			seen = append(seen, "v/"+entry.Key)
			return nil
		}
		permanent := func(entry FloorEntry[string]) error {
			if entry.Floor.HLC != stamp || entry.Key.Kind != VertexBarrier {
				t.Fatalf("merged floor = %+v", entry)
			}
			seen = append(seen, "b/"+entry.Key.Key)
			return nil
		}
		if err := recovery.VisitVerticesWithBarriers(ctx, vertex, permanent); err != nil {
			return err
		}
		want := []string{"b/a", "v/m", "b/m\x00", "v/m\x00", "b/m\x00\x00", "v/n", "b/z"}
		if !slices.Equal(seen, want) {
			t.Fatalf("merged order = %q, want %q", seen, want)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRecoveryRowsSelectHiddenGraph(t *testing.T) {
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
	now := time.Unix(1000, 0).UTC()
	edge := EdgeKey[string]{Tail: "one", Head: "absent"}
	floor := FloorKey[string]{Kind: ContributionTombstone, Tail: edge.Tail, Head: edge.Head, ContribID: [24]byte{9}}
	stamp := func(n int) hlc.Timestamp { return hlc.Timestamp{WallNs: int64(n), NodeID: hlc.NodeID{1}} }
	write := func(gen uint64, w Writer, n int) error {
		if err := rows.PutVertex(w, gen, "one", Vertex[string]{Value: fmt.Sprint(n), HLC: stamp(n), Expiration: now}); err != nil {
			return err
		}
		if err := rows.PutEdge(w, gen, edge, Edge{LastOrdinal: 2}); err != nil {
			return err
		}
		for ordinal, source := range []Source{{Weight: float32(n)}, {Weight: 3, Expiration: now}} {
			if err := rows.ReplaceSource(w, gen, edge, SourceID{Ordinal: uint64(ordinal + 1)}, nil, &source); err != nil {
				return err
			}
		}
		if err := rows.PutFloor(w, gen, floor, Floor{HLC: stamp(n), Expiration: now}); err != nil {
			return err
		}
		return errors.Join(rows.MarkSourceOrder(w, gen), rows.MarkIncomingEdgeIndex(w, gen))
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error { return write(gen, w, 2) }); err != nil {
		t.Fatal(err)
	}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if err := target.Apply(func(gen uint64, w Writer) error { return write(gen, w, 7) }); err != nil {
		t.Fatal(err)
	}
	if err := target.BuildTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	var closed RecoveryRows[string, string]
	if err := target.Inspect(ctx, func(active, staged GenerationRows) error {
		target.Abort()
		if err := db.Reclaim(ctx); err != nil {
			return err
		}
		closed = rows.Recovery(staged)
		for _, tc := range []struct {
			cut GenerationRows
			n   int
		}{{active, 2}, {staged, 7}} {
			read := rows.Recovery(tc.cut)
			var vertices, edges, floors int
			for v, err := range read.Vertices(ctx) {
				if err != nil {
					return err
				}
				if v.Key != "one" || v.Vertex.Value != fmt.Sprint(tc.n) || v.Vertex.HLC != stamp(tc.n) || !v.Vertex.Expiration.Equal(now) {
					t.Fatalf("generation %d recovered %+v", tc.cut.ID(), v)
				}
				vertices++
			}
			for e, err := range read.Edges(ctx, now) {
				if err != nil {
					return err
				}
				if e.Key != edge || e.Edge.LastOrdinal != 2 || e.Weight != float32(tc.n) || e.Count != 1 || e.Retained.Count != 2 || e.Retained.Weight != float32(tc.n+3) || !e.Expired {
					t.Fatalf("generation %d recovered %+v", tc.cut.ID(), e)
				}
				edges++
			}
			for f, err := range read.Floors(ctx) {
				if err != nil {
					return err
				}
				if f.Key != floor || f.Floor.HLC != stamp(tc.n) || !f.Floor.Expiration.Equal(now) {
					t.Fatalf("generation %d recovered %+v", tc.cut.ID(), f)
				}
				floors++
			}
			if vertices != 1 || edges != 1 || floors != 1 {
				t.Fatalf("generation %d recovered %d/%d/%d rows", tc.cut.ID(), vertices, edges, floors)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var readErr error
	for _, err := range closed.Vertices(ctx) {
		readErr = err
	}
	if !errors.Is(readErr, tarp.ErrClosed) {
		t.Fatalf("borrowed recovery after scope = %v", readErr)
	}
}

func TestRecoveryRowsRejectHiddenProjectionDrift(t *testing.T) {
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
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if err := target.Apply(func(id uint64, w Writer) error {
		if err := rows.PutVertex(w, id, "partial", Vertex[string]{Value: "value"}); err != nil {
			return err
		}
		k, err := rows.vertexKey(id, rowcodec.VertexMetadataFamily, "partial")
		if err != nil {
			return err
		}
		w.Delete(k)
		if err := rows.PutEdge(w, id, EdgeKey[string]{Tail: "a", Head: "b"}, Edge{LastOrdinal: 1}); err != nil {
			return err
		}
		if err := rows.PutSource(w, id, EdgeKey[string]{Tail: "a", Head: "b"}, SourceID{Ordinal: 1}, Source{Weight: 5}); err != nil {
			return err
		}
		return rows.MarkSourceOrder(w, id)
	}); err != nil {
		t.Fatal(err)
	}
	if err := target.Inspect(ctx, func(_, staged GenerationRows) error {
		recovery := rows.Recovery(staged)
		var vErr, eErr, legacyErr error
		for _, err := range recovery.Vertices(ctx) {
			vErr = err
		}
		for _, err := range recovery.Edges(ctx, time.Time{}) {
			eErr = err
		}
		for _, err := range recovery.LegacyEdgeBuckets(ctx) {
			legacyErr = err
		}
		if !errors.Is(vErr, ErrInvalidRow) || !errors.Is(eErr, ErrInvalidRow) || !errors.Is(legacyErr, ErrInvalidRow) {
			t.Fatalf("invalid generation had Vertex error %v, Source error %v, fallback error %v", vErr, eErr, legacyErr)
		}
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		var floorErr error
		for _, err := range recovery.Floors(cancelled) {
			floorErr = err
		}
		if !errors.Is(floorErr, context.Canceled) {
			t.Fatalf("cancelled Floor scan: %v", floorErr)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
