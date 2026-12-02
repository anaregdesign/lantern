package graphcache

import (
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestStoredGraphStagingRestoresColdRowsOnAbort(t *testing.T) {
	db, err := graphstore.Open(t.Context(), t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	k := graphstore.EdgeKey[string]{Tail: "x", Head: "y"}
	if err := db.UpdateRows(t.Context(), func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, "x", graphstore.Vertex[string]{Value: "accepted"}),
			rows.PutVertex(w, gen, "y", graphstore.Vertex[string]{}),
			putTestResetEdge(rows, w, gen, k, graphstore.Edge{}, graphstore.Source{Weight: 3}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(c.RestoreStorage(t.Context(), rows, view), view.Close()); err != nil {
		t.Fatal(err)
	}
	tx, err := c.BeginVertexPut([]VertexItem[string, string]{{Key: "x", Value: "candidate"}}, hlc.Timestamp{WallNs: 10}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	tx.Abort()
	if _, _, present, cold := c.vertices.PeekResident("x"); !present || !cold {
		t.Fatal("aborting a staged Vertex write retained a previous payload")
	}
	if v, ok, err := c.ReadVertex("x"); err != nil || !ok || v != "accepted" {
		t.Fatalf("abort Vertex = %q, %v, %v", v, ok, err)
	}
	add, err := c.BeginEdgeAdd([]EdgeItem[string]{{Tail: "x", Head: "y", Weight: 2, ContribID: ContribID{1}}}, hlc.Timestamp{WallNs: 11}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if result := add.Result(); len(result) != 1 || result[0] != (EdgeAddOutcome{Effective: 5, Accepted: true}) {
		t.Fatalf("staged add = %+v", result)
	}
	add.Abort()
	w := c.edges.bucket("x", "y")
	if !w.cold || len(w.values) != 0 {
		t.Fatal("aborting a staged Edge write retained previous contributions")
	}
	if value, ok := c.GetWeight("x", "y"); !ok || value != 3 {
		t.Fatalf("abort Edge = %v, %v", value, ok)
	}
	// Losing a canonical row while a serving descriptor exists is an error.
	if err := db.UpdateRows(t.Context(), func(g uint64, _ *tarp.Snapshot, b graphstore.Writer) error {
		return rows.DeleteVertex(b, g, "x")
	}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := c.ReadVertex("x"); ok || !errors.Is(err, graphstore.ErrInvalidRow) || !errors.Is(c.StorageError(), graphstore.ErrInvalidRow) {
		t.Fatalf("missing backing row = %v, %v (fence=%v)", ok, err, c.StorageError())
	}
}

func TestSparsePublishedVertexDropsOnlyPermanentIsolatedDescriptor(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	const isolated, endpoint, finite = "isolated", "edge-endpoint", "finite"
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		key := graphstore.EdgeKey[string]{Tail: endpoint, Head: endpoint}
		return errors.Join(rows.PutVertex(w, gen, endpoint, graphstore.Vertex[string]{Value: "before"}),
			putTestResetEdge(rows, w, gen, key, graphstore.Edge{}, graphstore.Source{Weight: 1}))
	}); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](0)
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return graph.restoreActiveStorage(ctx, rows, view, restoreStorageSparseStartup)
	}); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	stamp := hlc.Timestamp{WallNs: 10}
	items := []VertexItem[string, string]{{Key: isolated, Value: "first"}, {Key: endpoint, Value: "updated"},
		{Key: finite, Value: "finite", Expiration: time.Now().Add(time.Hour)}, {Key: isolated, Value: "last"}}
	keys := StorageKeys[string]{Vertices: []string{isolated, endpoint, finite}}
	stage, err := graph.BeginVertexPut(items, stamp, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stage.Abort)
	if value, _, present, cold := graph.vertices.PeekResident(isolated); !present || cold || value != "last" {
		t.Fatalf("unpublished postimage = %q/%t/%t", value, present, cold)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, snapshot *tarp.Snapshot, w graphstore.Writer) error {
		return stage.StoreRows(ctx, rows, snapshot, w, gen, keys)
	}); err != nil {
		t.Fatal(err)
	}
	stage.StorageVerticesPublished(keys)
	stage.Commit()
	if graph.VertexCount() != 3 || graph.VertexHLCCount() != 0 || graph.vertices.Count() != 2 {
		t.Fatalf("published count=%d slots=%d HLCs=%d", graph.VertexCount(), graph.vertices.Count(), graph.VertexHLCCount())
	}
	for _, key := range []string{endpoint, finite} {
		if _, _, present, cold := graph.vertices.PeekResident(key); !present || !cold {
			t.Fatalf("acknowledgement lost required descriptor for %q", key)
		}
	}
	if got, found, err := graph.ReadVertex(isolated); err != nil || !found || got != "last" {
		t.Fatalf("packed read = %q/%t/%v", got, found, err)
	}
	retry, err := graph.BeginVertexPut([]VertexItem[string, string]{{Key: isolated, Value: "ignore"}}, hlc.Timestamp{WallNs: 11}, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := retry.Result().Outcomes; len(got) != 1 || got[0] != PutOutcomeConditionNotMet {
		retry.Abort()
		t.Fatal("conditional Put missed the packed published row")
	}
	retry.Abort()
}
