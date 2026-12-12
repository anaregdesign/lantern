package graphcache

import (
	"errors"
	"strings"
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
	if err := rows.BuildSourceOrder(t.Context(), db); err != nil {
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
	if err := rows.BuildSourceOrder(ctx, db); err != nil {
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

func TestSparseReceiptOmitsLargeIsolatedVertexDescriptors(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	node := hlc.NodeID{1}
	db, err := graphstore.Open(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	deadline := now.Add(time.Hour)
	small := strings.Repeat("s", 8<<10)
	larger := strings.Repeat("m", 16<<10)
	large := strings.Repeat("l", GraphMutationMaxScratchBytes+1)
	alpha := hlc.Timestamp{WallNs: 10, NodeID: node}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, "large", graphstore.Vertex[string]{Value: large, Expiration: deadline, HLC: alpha}),
			rows.PutVertex(w, gen, "small", graphstore.Vertex[string]{Value: small, Expiration: deadline, HLC: alpha}),
			rows.MarkSourceOrder(w, gen),
		)
	}); err != nil {
		t.Fatal(err)
	}
	restore := func() *GraphCache[string, string] {
		t.Helper()
		graph := NewGraphCacheWithStaging[string, string](time.Hour)
		graph.applicationClock = func() time.Time { return now }
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			return graph.RestoreReceiptStorageForServing(ctx, rows, view)
		}); err != nil {
			t.Fatal(err)
		}
		if err := graph.CompleteStorageRecovery(ctx); err != nil {
			t.Fatal(err)
		}
		return graph
	}
	graph := restore()
	check := func(key string, resident bool) {
		t.Helper()
		value, expiry, present, cold := graph.vertices.PeekResident(key)
		if present != resident || cold != resident || value != "" ||
			(present && !expiry.Equal(deadline)) {
			t.Fatalf("Vertex %q slot present=%t cold=%t value size=%d deadline=%v", key,
				present, cold, len(value), expiry)
		}
	}
	check("large", false)
	check("small", false)
	if graph.VertexCount() != 2 || graph.VertexHLCCount() != 0 {
		t.Fatalf("startup count=%d, resident HLCs=%d", graph.VertexCount(), graph.VertexHLCCount())
	}

	// The old isolated tail by itself exceeds all mixed mutation scratch.
	// The checked Vertex header fits the existing mixed request workspace.
	edge := EdgeKey[string]{Tail: "large", Head: "small"}
	keys := StorageKeys[string]{Vertices: []string{"small"}, Edges: []EdgeKey[string]{edge}}
	beforeCommit := errors.New("definite rejection")
	publish := func(writer StorageRowWriter[string, string], keys StorageKeys[string], reject error) error {
		return db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := writer.StoreRows(ctx, rows, snap, w, gen, keys); err != nil {
				return err
			}
			return reject
		})
	}
	writeLarge := func(value string) {
		t.Helper()
		if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
			return rows.PutVertex(w, gen, "large", graphstore.Vertex[string]{Value: value, Expiration: deadline, HLC: alpha})
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, reject := range []error{beforeCommit, ErrStoredVertexWriterPreimage, nil} {
		tx, err := graph.BeginStoredGraphMutation(ctx,
			[]VertexItem[string, string]{{Key: "small", Value: small, Expiration: deadline}},
			[]EdgeItem[string]{{Tail: edge.Tail, Head: edge.Head, Weight: 2, ContribID: ContribID{1}}},
			hlc.Timestamp{WallNs: 11, NodeID: node}, 0, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tx.Abort)
		refusal := reject
		if reject == ErrStoredVertexWriterPreimage {
			// Change only the committed digest. The mixed writer must
			// reject this even when the size, expiration and clock match.
			writeLarge("x" + large[1:])
			refusal = nil
		}
		if reject == nil {
			revision := db.CommittedRevision()
			if err := db.Update(func(gen uint64, _ *tarp.Snapshot, w *tarp.WriteBatch) error {
				w.Put(append(graphstore.ServicePrefix(gen), 1), []byte("independent service update"))
				return nil
			}); err != nil || db.CommittedRevision() != revision+1 {
				t.Fatalf("unrelated service update: revision %d, error %v", db.CommittedRevision(), err)
			}
		}
		if err := publish(tx, keys, refusal); !errors.Is(err, reject) {
			t.Fatalf("mixed selection=%v, want %v", err, reject)
		}
		if reject != nil {
			tx.Abort()
			if reject == ErrStoredVertexWriterPreimage {
				writeLarge(large)
			}
			check("large", false)
			check("small", false)
			if _, found := graph.GetWeight(edge.Tail, edge.Head); found {
				t.Fatal("rejection left the first Edge")
			}
			continue
		}
		tx.StorageVerticesPublished(keys)
		tx.Commit()
	}
	check("large", true)
	check("small", true)
	if weight, found := graph.GetWeight(edge.Tail, edge.Head); !found || weight != 2 {
		t.Fatalf("mixed Edge=%v/%t", weight, found)
	}
	removeEdge, err := graph.PrepareStoredEdgeDelete(ctx, keys.Edges, hlc.Timestamp{WallNs: 12, NodeID: node}, deadline, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(removeEdge.Abort)
	removeEdge.Apply()
	if err := publish(removeEdge, StorageKeys[string]{Edges: keys.Edges}, nil); err != nil {
		t.Fatal(err)
	}
	removeEdge.StorageEdgesPublished()
	removeEdge.Commit()
	check("large", false)
	check("small", false)

	for i, value := range []string{larger, small} {
		tx, err := graph.BeginVertexPut([]VertexItem[string, string]{{Key: "small", Value: value, Expiration: deadline}}, hlc.Timestamp{WallNs: int64(13 + i), NodeID: node}, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tx.Abort)
		keys := StorageKeys[string]{Vertices: []string{"small"}}
		if err := publish(tx, keys, nil); err != nil {
			t.Fatal(err)
		}
		tx.StorageVerticesPublished(keys)
		tx.Commit()
		check("small", false)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = graphstore.OpenExisting(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	graph = restore()
	check("large", false)
	check("small", false)
	for key, want := range map[string]string{"large": large, "small": small} {
		if value, found, err := graph.ReadVertex(key); err != nil || !found || value != want {
			t.Fatalf("reopen %q payload size=%d, found=%t, err=%v", key, len(value), found, err)
		}
	}
	remove := StorageKeys[string]{Vertices: []string{"large"}}
	for _, reject := range []error{beforeCommit, nil} {
		tx, err := graph.BeginStoredVertexDeleteWithoutTombstones(ctx, remove.Vertices)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tx.Abort)
		if err := publish(tx, remove, reject); !errors.Is(err, reject) {
			t.Fatalf("floor-free selection=%v, want %v", err, reject)
		}
		if reject != nil {
			tx.Abort()
			check("large", false)
			continue
		}
		tx.StorageVerticesPublished(remove)
		tx.Commit()
	}
	check("large", false)
	if graph.VertexCount() != 1 || graph.VertexHLCCount() != 0 || graph.StorageError() != nil {
		t.Fatalf("final count=%d, HLCs=%d, fault=%v", graph.VertexCount(), graph.VertexHLCCount(), graph.StorageError())
	}
}
