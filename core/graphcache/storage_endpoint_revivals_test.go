package graphcache

import (
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestStorageEdgeEndpointRevivalRequiresExactPostimage(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	stamp := hlc.Timestamp{WallNs: 1}
	start := time.Now()
	elapsed, deadline := start.Add(-time.Second), start.Add(time.Hour)
	writeVertex := func(row graphstore.Vertex[string]) {
		t.Helper()
		if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
			return rows.PutVertex(w, gen, "revived", row)
		}); err != nil {
			t.Fatal(err)
		}
	}
	writeVertex(graphstore.Vertex[string]{Value: "before", HLC: stamp, Expiration: elapsed})
	graph := NewGraphCacheWithStaging[string, string](0)
	now := elapsed.Add(-time.Second)
	graph.applicationClock = func() time.Time { return now }
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(graph.RestoreStorage(ctx, rows, old), old.Close()); err != nil {
		t.Fatal(err)
	}
	now = start
	edge := EdgeItem[string]{Tail: "revived", Head: "new", ContribID: ContribID{1}, Weight: 3, Expiration: deadline}
	result, captured, err := graph.AddEdgesCapturingEndpointRevivals([]EdgeItem[string]{edge}, hlc.Timestamp{WallNs: 2}, nil)
	if err != nil || len(result) != 1 || !result[0].Accepted || len(captured) != 1 {
		t.Fatalf("applied Add = %+v with revival %+v, err=%v", result, captured, err)
	}
	keys := StorageKeys[string]{Edges: []EdgeKey[string]{{Tail: edge.Tail, Head: edge.Head}}}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return rows.PutVertex(w, gen, edge.Head, graphstore.Vertex[string]{Expiration: deadline})
	}); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []graphstore.Vertex[string]{
		{Expiration: deadline.Add(time.Second), HLC: stamp},
		{Expiration: deadline, HLC: hlc.Timestamp{WallNs: 3}},
		{Expiration: deadline, HLC: stamp, Value: "different"},
	} {
		writeVertex(bad)
		graph.StorageEdgeEndpointRevivalsPublished(keys, captured)
		if value, expiry, present, cold := graph.vertices.PeekResident(edge.Tail); value != "" || !expiry.Equal(deadline) || !present || cold || graph.vertexHLC[edge.Tail] != stamp {
			t.Fatalf("mismatched durable row %+v released the applied Vertex: %q/%v/%t/%t", bad, value, expiry, present, cold)
		}
	}
	if err := db.UpdateRows(ctx, func(gen uint64, snapshot *tarp.Snapshot, w graphstore.Writer) error {
		return graph.StoreRows(ctx, rows, snapshot, w, gen, keys)
	}); err != nil {
		t.Fatal(err)
	}
	graph.StorageEdgeEndpointRevivalsPublished(keys, captured)
	if _, expiry, present, cold := graph.vertices.PeekResident(edge.Tail); !expiry.Equal(deadline) || !present || !cold || graph.VertexHLCCount() != 0 {
		t.Fatalf("matched durable row failed to release the Vertex: %v/%t/%t", expiry, present, cold)
	}
}
