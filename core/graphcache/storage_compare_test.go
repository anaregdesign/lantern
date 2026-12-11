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
	if err := rows.BuildSourceOrder(ctx, db); err != nil {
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
	// A replayed resident bucket can have a different Source slice order.
	// Prove identity equality without sorting the accepted slice in place.
	bucket.cold = false
	bucket.values = make([]weightValue, 0, count)
	for ordinal := uint64(count); ordinal != 0; ordinal-- {
		bucket.values = append(bucket.values, weightValue{ordinal: ordinal, value: float32(ordinal % 5),
			expiration: expiration, hlc: hlc.Timestamp{WallNs: int64(ordinal)}})
	}
	repair := func(want bool) {
		t.Helper()
		if equal, err := graph.MatchesStorageGeneration(ctx, rows, view); err != nil || equal != want {
			t.Fatalf("resident replay proof = %t, %v, want %t", equal, err, want)
		}
	}
	repair(true)
	if bucket.values[0].ordinal != count || bucket.values[count-1].ordinal != 1 {
		t.Fatal("verification changed the resident Source order")
	}
	last := bucket.values[count-1]
	bucket.values[count-1] = bucket.values[0]
	repair(false)
	bucket.values[count-1] = last
	bucket.cold = true
	bucket.values = nil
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

func TestCoveredProtectedAddSnapshotChecksExactReplacementOwners(t *testing.T) {
	ctx := t.Context()
	_, db, rows := newStoredEdgeReadTestGraph(t, time.Time{}, func(rows *graphstore.Rows[string, string], gen uint64, w graphstore.Writer, _ graphstore.EdgeKey[string]) error {
		return errors.Join(rows.PutVertex(w, gen, "c", graphstore.Vertex[string]{Value: "left"}),
			rows.PutVertex(w, gen, "d", graphstore.Vertex[string]{Value: "right"}))
	})
	at := time.Unix(3000, 0).UTC()
	graph := NewGraphCacheWithStaging[string, string](0)
	graph.applicationClock = func() time.Time { return at }
	if err := graph.EnableDurableContributionTombstoneRecovery(); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return graph.RestoreGraphOnlyStorageWithConnectedOmission(ctx, rows, view)
	}); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(graph.CertifyStorageVertexTombstones(ctx), graph.CertifyStorageContributionTombstones(ctx), graph.CertifyStorageEdgeTombstones(ctx)); err != nil {
		t.Fatal(err)
	}
	if !graph.UsesSettledUnprojectedEdgeHeaders() || graph.edges.count() != 0 {
		t.Fatal("fixture did not certify durable topology")
	}

	existing, created := EdgeKey[string]{Tail: "a", Head: "b"}, EdgeKey[string]{Tail: "c", Head: "d"}
	adds := make(map[EdgeContributionKey[string]]StoredEdgeAddSnapshotSource[string, string])
	retain := func(key EdgeKey[string], ids []byte, stamps hlc.Timestamp, overPending bool) {
		t.Helper()
		items := make([]EdgeItem[string], 0, len(ids))
		for _, id := range ids {
			items = append(items, EdgeItem[string]{Tail: key.Tail, Head: key.Head, ContribID: ContribID{id},
				Weight: float32(id), NoEndpointCreation: true})
		}
		var tx *EdgeAddTransaction[string, string]
		var err error
		if overPending {
			tx, err = graph.TryStoredEdgeBatchAppendOverPending(ctx, items, stamps)
		} else {
			tx, err = graph.TryStoredEdgeAppend(ctx, items, stamps, &WriteAdmission{RequireLiveEndpoints: true})
		}
		if err != nil || tx == nil {
			t.Fatalf("stage protected Add %v: %v", key, err)
		}
		defer tx.Abort()
		refused := errors.New("test: definitely refuse exact Graph WAL")
		if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := tx.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{Edges: []EdgeKey[string]{key}, SkipImplicitVertices: true}); err != nil {
				return err
			}
			return refused
		}); !errors.Is(err, refused) {
			t.Fatalf("definite writer refusal %v: %v", key, err)
		}
		if err := tx.RetainStoredEdgeAppend(true); err != nil {
			t.Fatal(err)
		}
		owner := tx.StoredEdgeAddOwner()
		tx.Commit()
		if owner == nil || !owner.WalkSnapshotSources(func(proof StoredEdgeAddSnapshotSource[string, string]) bool {
			key, row, _ := proof.Source()
			adds[EdgeContributionKey[string]{Tail: key.Tail, Head: key.Head, ContribID: row.ID.ContribID}] = proof
			return true
		}) {
			t.Fatalf("missing immutable Source owner for %v", key)
		}
	}
	retain(existing, []byte{2, 3}, hlc.Timestamp{WallNs: 2}, false)
	retain(created, []byte{4}, hlc.Timestamp{WallNs: 3}, true)
	if len(adds) != 3 {
		t.Fatalf("retained Source witnesses = %d", len(adds))
	}

	readBase := func() (*graphstore.ReadView, *ColdVertexSnapshotBase) {
		t.Helper()
		view, err := db.Read()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = view.Close() })
		base, err := graph.CertifyColdVertexSnapshotBaseOverAdds(ctx, rows, view, adds)
		if err != nil || !base.CanRebuildCoveredAddProjection(view) || base.CanReuseDescriptors(view) {
			t.Fatalf("replacement capability did not prove only the exact cut: %v", err)
		}
		return view, base
	}
	_, stale := readBase()
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		w.Put(append(graphstore.ServicePrefix(gen), 42), []byte("unrelated revision"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	old, base := readBase()
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	decline := func(t *testing.T, base *ColdVertexSnapshotBase) {
		t.Helper()
		selected, err := graph.BeginSelectedGraphOnlyStorageRebuild(base, target, at)
		if selected != nil {
			selected.Abort()
			t.Fatal("prepared replacement accepted an unproved predecessor")
		}
		if !errors.Is(err, graphstore.ErrGenerationChanged) || db.CommittedRevision() != old.Revision {
			t.Fatalf("refused replacement changed the selected cut: %v", err)
		}
	}
	if stale.CanRebuildCoveredAddProjection(old) {
		t.Fatal("old capability matched a later revision")
	}
	decline(t, stale)

	builder, eligible, err := BeginVertexGraphSnapshot(ctx, rows, target, at, base)
	if err != nil || !eligible {
		t.Fatalf("begin covered hidden Graph: %t/%v", eligible, err)
	}
	defer func() { _ = builder.Close() }()
	if err := builder.Seed(graph); err != nil {
		t.Fatal(err)
	}
	if err := builder.Finish(); err != nil {
		t.Fatal(err)
	}
	if err := target.BuildTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	if err := rows.SealNormalizedStagedGraph(ctx, target, at); err != nil {
		t.Fatal(err)
	}

	bucket := graph.edges.bucket(existing.Tail, existing.Head)
	pending := bucket.reader.(*pendingStoredEdgeReader[string, string])
	t.Run("wrong frozen header", func(t *testing.T) {
		expected := pending.header
		pending.header.LastOrdinal++
		defer func() { pending.header = expected }()
		decline(t, base)
	})
	t.Run("unordered same-clock Sources", func(t *testing.T) {
		pending.sources[0], pending.sources[1] = pending.sources[1], pending.sources[0]
		defer func() { pending.sources[0], pending.sources[1] = pending.sources[1], pending.sources[0] }()
		decline(t, base)
	})
	witnessID := EdgeContributionKey[string]{Tail: existing.Tail, Head: existing.Head, ContribID: ContribID{2}}
	owned := adds[witnessID]
	t.Run("identical Source with unrelated owner", func(t *testing.T) {
		foreign := *owned.owner
		foreign.token = &storedEdgeAddOwnership{}
		forged := owned
		forged.owner = &foreign
		adds[witnessID] = forged
		defer func() { adds[witnessID] = owned }()
		decline(t, base)
	})
	t.Run("unrelated pending endpoint owner", func(t *testing.T) {
		incidence := &graph.storage.pendingProtectedIncidence
		buckets := incidence.byEndpoint[created.Tail]
		previous := buckets[created]
		buckets[created] = map[*storedEdgeAddOwnership]struct{}{owned.owner.token: {}}
		defer func() { buckets[created] = previous }()
		decline(t, base)
	})

	previous := graph.AppliedTombstoneWitnesses()
	stage, err := graph.BeginSelectedGraphOnlyStorageRebuild(base, target, at)
	if err != nil {
		t.Fatal(err)
	}
	denied := errors.New("test: refuse final selector")
	view, _, selected, err := target.PublishAndPinSealedGraphWithTombstoneWitnesses(ctx,
		func(_, _ uint64, _ *tarp.Snapshot) error { return denied }, previous)
	stage.Abort()
	if view != nil || selected || !errors.Is(err, denied) || graph.AppliedTombstoneWitnesses() != previous ||
		db.CommittedRevision() != old.Revision || graph.edges.bucket(existing.Tail, existing.Head) != bucket {
		t.Fatalf("selector refusal consumed the previous Graph or Original: %t/%v", selected, err)
	}

	stage, err = graph.BeginSelectedGraphOnlyStorageRebuild(base, target, at)
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Abort()
	view, published, selected, err := target.PublishAndPinSealedGraphWithTombstoneWitnesses(ctx, nil, previous)
	if err != nil || !selected {
		t.Fatalf("select covered Graph: %t/%v", selected, err)
	}
	if err := stage.CompletePinnedWithTombstoneWitnesses(ctx, view, nil, previous, published); err != nil {
		t.Fatal(err)
	}
	if !graph.UsesSettledUnprojectedEdgeHeaders() || graph.EdgeCount() != 2 || graph.edges.count() != 0 ||
		graph.AppliedTombstoneWitnesses() != published || graph.storage.settledEdgeHeaderLineage == old.Lineage() {
		t.Fatal("selected Graph lost durable topology or floor ownership")
	}
	if err := db.WithReadView(func(current *graphstore.ReadView) error {
		reset, found, err := rows.GetSource(current.Snapshot, current.Generation, graphstore.EdgeKey[string](existing), graphstore.SourceID{})
		if want := (graphstore.Source{HLC: hlc.Timestamp{WallNs: 1}, Weight: 1 << 24}); err != nil || !found || !reset.Equal(want) {
			t.Fatalf("selected Graph lost the settled reset: %v/%t/%v", reset, found, err)
		}
		for _, owner := range adds {
			key, want, _ := owner.Source()
			if _, found, err := rows.GetSource(old.Snapshot, old.Generation, key, want.ID); err != nil || found {
				t.Fatalf("old pin now contains Original %v: %t/%v", want.ID, found, err)
			}
			got, found, err := rows.GetSource(current.Snapshot, current.Generation, key, want.ID)
			if err != nil || !found || !got.Equal(want.Source) {
				t.Fatalf("selected Graph lost Original %v: %v/%t/%v", want.ID, got, found, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
