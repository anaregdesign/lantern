package graphcache

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestMatchesStorageGenerationDoesNotCollectExpiredState(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	expiry := now.Add(time.Hour)
	ts := hlc.Timestamp{WallNs: 17}
	key := graphstore.EdgeKey[string]{Tail: "x", Head: "y"}
	tomb := graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: "dead", Head: "edge"}
	if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(rows.PutVertex(w, g, "x", graphstore.Vertex[string]{Value: "old", Expiration: expiry, HLC: ts}),
			rows.PutVertex(w, g, "y", graphstore.Vertex[string]{}),
			rows.PutEdge(w, g, key, graphstore.Edge{LastOrdinal: 1}),
			rows.PutSource(w, g, key, graphstore.SourceID{Ordinal: 1}, graphstore.Source{Weight: 3, Expiration: expiry}),
			rows.PutFloor(w, g, tomb, graphstore.Floor{HLC: ts, Expiration: expiry}))
	}); err != nil {
		t.Fatal(err)
	}
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer view.Close()
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	c.applicationClock = func() time.Time { return now }
	if err := c.RestoreStorage(ctx, rows, view); err != nil {
		t.Fatal(err)
	}
	now = expiry.Add(time.Hour)
	equal := func(want bool) {
		t.Helper()
		got, err := c.MatchesStorageGeneration(ctx, rows, view)
		if err != nil || got != want {
			t.Fatalf("matches = %t, %v; want %t", got, err, want)
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if ok, err := c.MatchesStorageGeneration(canceled, rows, view); ok || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled proof = %t, %v", ok, err)
	}
	equal(true)
	c.vertexHLC = map[string]hlc.Timestamp{"x": {WallNs: ts.WallNs + 1}}
	equal(false)
	delete(c.vertexHLC, "x")
	equal(true)
	if _, _, found, cold := c.vertices.PeekResident("x"); !found || !cold || len(c.vertexHLC) != 0 || len(c.vertexCausalBarriers) != 0 {
		t.Fatal("comparison hydrated or collected the expired Vertex")
	}
	w := c.edges.bucket("x", "y")
	floor, _ := c.edgeTombstoneLocked(EdgeKey[string]{Tail: "dead", Head: "edge"})
	if !w.cold || w.values != nil || w.fold.Count != 1 || floor.ts != ts {
		t.Fatal("comparison mutated the expired Source or tombstone")
	}
	w.fold.Weight++
	equal(false)
	w.fold.Weight--
	// A partial Snapshot can change a value without changing the row count,
	// physical key, timestamp or deadline.
	c.vertices.UpsertWithExpiration("x", "partial", expiry)
	equal(false)
	c.vertices.UpsertWithExpiration("x", "old", expiry)
	equal(false)
	c.vertexHLC["x"] = ts
	equal(true)
	w.cold = false
	w.values = []weightValue{{ordinal: 1, value: -3, expiration: expiry}}
	equal(false)
	w.values[0].value = 3
	equal(true)
	c.edgeTombstoneDeadlines.remove(EdgeKey[string]{Tail: "dead", Head: "edge"})
	equal(false)
	c.edgeTombstoneDeadlines.upsert(EdgeKey[string]{Tail: "dead", Head: "edge"}, expiry, ts)
	// A cold descriptor can certify only its own active durable cut.
	if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, b graphstore.Writer) error {
		b.Put(append(graphstore.ServicePrefix(g), 42), []byte("new revision"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	equal(false)
}

func TestMatchesCleanStorageGenerationUsesOrderedColdSources(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	}()
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	expiration := now.Add(time.Hour)
	edge := graphstore.EdgeKey[string]{Tail: "x", Head: "y"}
	const count = 8192
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		if err := errors.Join(rows.PutVertex(w, gen, edge.Tail, graphstore.Vertex[string]{}),
			rows.PutVertex(w, gen, edge.Head, graphstore.Vertex[string]{}),
			rows.PutEdge(w, gen, edge, graphstore.Edge{LastOrdinal: count}),
			rows.MarkSourceOrder(w, gen)); err != nil {
			return err
		}
		for ordinal := uint64(1); ordinal <= count; ordinal++ {
			source := graphstore.Source{HLC: hlc.Timestamp{WallNs: int64(ordinal)}, Weight: float32(ordinal % 5), Expiration: expiration}
			if err := rows.ReplaceSource(w, gen, edge, graphstore.SourceID{Ordinal: ordinal}, nil, &source); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := view.Close(); err != nil {
			t.Error(err)
		}
	}()
	graph := NewGraphCacheWithStaging[string, string](0)
	graph.applicationClock = func() time.Time { return now }
	if err := graph.RestoreStorage(ctx, rows, view); err != nil {
		t.Fatal(err)
	}
	now = expiration.Add(time.Second)
	check := func(want bool) {
		t.Helper()
		if equal, err := graph.MatchesCleanStorageGeneration(ctx, rows, view); err != nil || equal != want {
			t.Fatalf("clean ordered proof = %t, %v, want %t", equal, err, want)
		}
		if equal, err := graph.MatchesStorageGeneration(ctx, rows, view); err != nil || equal != want {
			t.Fatalf("repair ordered proof = %t, %v, want %t", equal, err, want)
		}
	}
	check(true)
	bucket := graph.edges.bucket(edge.Tail, edge.Head)
	if !bucket.cold || bucket.values != nil || bucket.fold.Count != count {
		t.Fatal("comparison changed the retained bucket")
	}
	bucket.changes = sourceChanges{graphstore.SourceID{Ordinal: 1}: {deleted: true}}
	check(false)
	bucket.changes = nil
	bucket.fold.Weight--
	check(false)
	bucket.fold.Weight++
	check(true)
	id := graphstore.SourceID{Ordinal: 1}
	source := graphstore.Source{HLC: hlc.Timestamp{WallNs: 1}, Weight: 1, Expiration: expiration}
	bucket.changes = sourceChanges{id: {source: source}}
	if equal, err := graph.MatchesStorageGeneration(ctx, rows, view); err != nil || !equal {
		t.Fatalf("published edit repair proof = %t, %v", equal, err)
	}
	bucket.changes[id] = sourceChange{source: graphstore.Source{HLC: source.HLC, Weight: 2, Expiration: expiration}}
	check(false)
	bucket.changes = nil
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		w.Put(append(graphstore.ServicePrefix(gen), 42), []byte("new revision"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	check(false)
}

func TestCertifyColdVertexSnapshotBaseChecksOmittedDescriptors(t *testing.T) {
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
	now := time.Unix(6000, 0)
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, "permanent", graphstore.Vertex[string]{Value: "permanent", HLC: hlc.Timestamp{WallNs: 9}}),
			rows.PutVertex(w, gen, "finite", graphstore.Vertex[string]{Value: "finite", Expiration: now.Add(time.Hour)}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](0)
	graph.applicationClock = func() time.Time { return now }
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return graph.RestoreStorageForServing(ctx, rows, view)
	}); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	graph.storage.omitsPermanentIsolatedVertices = true
	if !graph.vertices.Detach("permanent") {
		t.Fatal("missing original permanent descriptor")
	}
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = view.Close() }()
	base, err := graph.CertifyColdVertexSnapshotBase(ctx, rows, view)
	if err != nil || !base.CanReuseDescriptors(view) {
		t.Fatalf("exact active cut with an omitted permanent descriptor was refused: %v", err)
	}
	if base.CanReuseVertexReplacementDescriptors(view) {
		t.Fatal("existing descriptor rewrite path accepted a sparse comparison")
	}
	if !graph.vertices.Detach("finite") {
		t.Fatal("missing original finite descriptor")
	}
	if base, err := graph.CertifyColdVertexSnapshotBase(ctx, rows, view); err != nil || base != nil {
		t.Fatalf("mismatch with an omitted finite descriptor certified an active cut: %v/%v", base, err)
	}
}
