package graphcache

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestStoredSnapshotVertexReplayUsesColdClockAndWarmEffects(t *testing.T) {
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
	now := time.Now().UTC()
	deadline := now.Add(time.Hour)
	old, between, incoming, newer := hlc.Timestamp{WallNs: 10}, hlc.Timestamp{WallNs: 20}, hlc.Timestamp{WallNs: 30}, hlc.Timestamp{WallNs: 40}
	seed := map[string]hlc.Timestamp{
		"newer-put": newer, "newer-d3": newer, "newer-d4": newer,
		"replace": old, "d3": old, "d4": old, "born": old, "zero": {},
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for key, stamp := range seed {
			if err := rows.PutVertex(w, gen, key, graphstore.Vertex[string]{Value: key, HLC: stamp, Expiration: deadline}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	c := NewGraphCacheWithStaging[string, string](0)
	c.applicationClock = func() time.Time { return now }
	base, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(c.RestoreStorage(ctx, rows, base), base.Close()); err != nil {
		t.Fatal(err)
	}
	for key := range seed {
		delete(c.vertexHLC, key)
	}
	replay, err := c.BeginStoredSnapshotVertexReplay(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = replay.Close() }()
	initial := replay.view
	if err := errors.Join(
		replay.ApplyBarrier("newer-d3", incoming), replay.ApplyBarrier("d3", incoming),
		replay.ApplyTombstone("newer-d4", incoming, deadline), replay.ApplyTombstone("d4", incoming, deadline),
		replay.Put("newer-put", "lower", deadline, incoming), replay.Put("d3", "blocked by barrier", deadline, between),
		replay.Put("d4", "blocked by tombstone", deadline, between), replay.Put("replace", "winner", deadline, incoming),
		replay.Put("replace", "blocked by warm", deadline, between), replay.Put("born", "expired at application", now, incoming),
		replay.Put("zero", "clocked", deadline, incoming),
	); err != nil {
		t.Fatal(err)
	}
	if replay.view != initial {
		t.Fatal("replay switched its committed cut between effects")
	}
	if row, found, err := rows.GetVertexMetadata(initial.Snapshot, initial.Generation, "replace"); err != nil || !found || row.HLC != old {
		t.Fatalf("pinned base replace=%+v/%t/%v", row, found, err)
	}
	if err := replay.Close(); err != nil {
		t.Fatal(err)
	}
	if err := replay.ApplyBarrier("replace", newer); !errors.Is(err, graphstore.ErrGenerationChanged) {
		t.Fatalf("effect after Close = %v", err)
	}
	for key, want := range map[string]string{"newer-put": "newer-put", "newer-d3": "newer-d3", "newer-d4": "newer-d4", "replace": "winner", "zero": "clocked"} {
		if got, present, err := c.ReadVertex(key); err != nil || !present || got != want {
			t.Fatalf("applied %q = %q/%t/%v, want %q", key, got, present, err, want)
		}
	}
	for _, key := range []string{"d3", "d4", "born"} {
		if got, present, err := c.ReadVertex(key); err != nil || present {
			t.Fatalf("deleted %q = %q/%t/%v", key, got, present, err)
		}
	}
	if stats := c.CausalMetadataStats(); stats.VertexEntries != len(seed) ||
		c.vertexCausalBarriers["d3"] != incoming || c.vertexCausalBarriers["born"] != incoming ||
		c.vertexTombstones["d4"].ts != incoming || !c.vertexTombstones["d4"].expiration.Equal(deadline) {
		t.Fatalf("applied stats=%+v barriers=%v tombstones=%v", stats, c.vertexCausalBarriers, c.vertexTombstones)
	}
}

func TestStandaloneBoundVertexReplayRejectsOlderColdEffects(t *testing.T) {
	c, cold, _ := newColdSnapshotTestGraph(t)
	old := hlc.Timestamp{WallNs: cold.HLC.WallNs - 1}
	if c.PutVertexWithExpirationHLC(cold.Key, "older", cold.Expiration, old) {
		t.Fatal("an older direct Put replaced the durable cold watermark")
	}
	if c.ApplyVertexCausalBarrierHLC(cold.Key, old) {
		t.Fatal("an older direct D3 replaced the durable cold watermark")
	}
	c.ApplySnapshotVertexTombstoneHLC(cold.Key, old, time.Now().Add(time.Hour))
	if err := c.StorageError(); err != nil {
		t.Fatal(err)
	}
	if got := vertexByKey(c.SnapshotVertices())[cold.Key]; got != cold {
		t.Fatalf("older direct replay changed the cold Vertex: %+v", got)
	}
}

func TestGraphOnlyLegacyReplayQualifiesOmittedConnectedVertices(t *testing.T) {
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
	at := time.Unix(100, 0).UTC()
	initial := hlc.Timestamp{WallNs: 20}
	key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
	originalTail := graphstore.Vertex[string]{Value: "original", HLC: initial}
	originalHead := graphstore.Vertex[string]{Value: "head", HLC: initial, Expiration: at.Add(time.Hour)}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(writer, gen, key.Tail, originalTail),
			rows.PutVertex(writer, gen, key.Head, originalHead),
			putTestResetEdge(rows, writer, gen, key, graphstore.Edge{HLC: initial}, graphstore.Source{HLC: initial, Weight: 3}),
			rows.MarkSourceOrder(writer, gen),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](0)
	graph.applicationClock = func() time.Time { return at }
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return graph.RestoreGraphOnlyStorageForServing(ctx, rows, view)
	}); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	if !graph.vertices.Detach(key.Tail) || !graph.vertices.Detach(key.Head) {
		t.Fatal("test requires both connected slots to be omitted")
	}
	sparse := graph.vertices
	if err := graph.BeginStorageGraphSnapshotReplay(ctx); !errors.Is(err, ErrStoredVertexPutPreimage) ||
		graph.vertices != sparse || graph.storage.graphSnapshotReplay {
		t.Fatalf("uncertified preparation replaced the sparse projection: %v", err)
	}
	if err := graph.CertifyStorageVertexTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	if err := graph.BeginStorageGraphSnapshotReplay(ctx); err != nil {
		t.Fatal(err)
	}
	dense := graph.vertices
	if dense == sparse || dense.Count() != 2 || graph.VertexCount() != 2 {
		t.Fatal("qualified preparation did not construct the two private descriptors")
	}
	replay, err := graph.BeginStoredSnapshotVertexReplay(ctx)
	if err != nil {
		t.Fatal(err)
	}
	older := hlc.Timestamp{WallNs: 10}
	newer := hlc.Timestamp{WallNs: 30}
	const updated = "updated head"
	if err := errors.Join(
		replay.Put(key.Tail, "stale", time.Time{}, older),
		replay.Put(key.Head, updated, originalHead.Expiration, newer),
		replay.Close(),
	); err != nil {
		t.Fatal(err)
	}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	cutoff, err := graph.WriteGraphOnlyReplayStorageGeneration(ctx, rows, target)
	if err != nil {
		t.Fatal(err)
	}
	if err := target.BuildTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	projection, err := graph.PrepareGraphOnlyReplayVertexProjection(ctx, target, cutoff)
	if err != nil {
		t.Fatal(err)
	}
	stage, err := projection.Begin(graph, target)
	if err != nil {
		t.Fatal(err)
	}
	refused := errors.New("selector refused replay generation")
	none, selected, err := target.PublishAndPinSealedGraph(ctx, func(_, _ uint64, _ *tarp.Snapshot) error { return refused })
	stage.Abort()
	if none != nil || selected || !errors.Is(err, refused) || graph.vertices != dense || !graph.storage.graphSnapshotReplay {
		t.Fatalf("refused selector changed the replay projection: %v/%t/%v", none, selected, err)
	}
	stage, err = projection.Begin(graph, target)
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Abort()
	view, selected, err := target.PublishAndPinSealedGraph(ctx, nil)
	if err != nil || !selected {
		t.Fatalf("selector retry: %t/%v", selected, err)
	}
	if err := stage.CompletePinned(ctx, view, nil); err != nil {
		t.Fatal(err)
	}
	if graph.storage.graphSnapshotReplay || graph.vertices.Count() != 2 || graph.VertexCount() != 2 {
		t.Fatal("selection did not leave a valid serving projection")
	}
	check := func(view *graphstore.ReadView, head graphstore.Vertex[string]) {
		t.Helper()
		for endpoint, want := range map[string]graphstore.Vertex[string]{key.Tail: originalTail, key.Head: head} {
			if got, present, err := rows.GetVertex(view.Snapshot, view.Generation, endpoint); err != nil || !present || got != want {
				t.Fatalf("Vertex %q = %+v/%t/%v, want %+v", endpoint, got, present, err, want)
			}
		}
		if row, present, err := rows.GetEdge(view.Snapshot, view.Generation, key); err != nil || !present || row.HLC != initial {
			t.Fatalf("retained Edge = %+v/%t/%v", row, present, err)
		}
	}
	check(old, originalHead)
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		check(view, graphstore.Vertex[string]{Value: updated, HLC: newer, Expiration: originalHead.Expiration})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSparseGraphOnlyLegacyReplaySelectsCompactProjection(t *testing.T) {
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
	at := time.Now().UTC().Truncate(time.Second)
	old, lower, newer := hlc.Timestamp{WallNs: 20}, hlc.Timestamp{WallNs: 10}, hlc.Timestamp{WallNs: 30}
	deadline := at.Add(time.Hour)
	const fillers = 4096
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for i := range fillers {
			key := fmt.Sprintf("isolated-%04d", i)
			if err := rows.PutVertex(w, gen, key, graphstore.Vertex[string]{Value: "stored", HLC: old}); err != nil {
				return err
			}
		}
		return errors.Join(
			rows.PutVertex(w, gen, "keep", graphstore.Vertex[string]{Value: "newest", HLC: old}),
			rows.PutVertex(w, gen, "d4", graphstore.Vertex[string]{Value: "retired", HLC: old}),
			rows.PutVertex(w, gen, "zero", graphstore.Vertex[string]{Value: "zero clock original"}),
			rows.PutVertex(w, gen, "finite", graphstore.Vertex[string]{Value: "bounded", Expiration: deadline, HLC: old}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](0)
	now := at
	graph.applicationClock = func() time.Time { return now }
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return graph.restoreActiveStorage(ctx, rows, view, restoreStorageSparseStartup)
	}); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	original, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = original.Close() }()
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	originalSlots := graph.vertices
	if err := graph.BeginStorageGraphSnapshotReplay(canceled); !errors.Is(err, context.Canceled) || graph.vertices != originalSlots {
		t.Fatalf("canceled preparation changed resident slots: %v", err)
	}
	preReplay, cancelBeforeReplay := context.WithCancel(ctx)
	defer cancelBeforeReplay()
	if err := graph.BeginStorageGraphSnapshotReplay(preReplay); err != nil {
		t.Fatal(err)
	}
	cancelBeforeReplay() // The installer stopped before applying any frames.
	if graph.vertices.Count() != fillers+4 || graph.VertexCount() != fillers+4 {
		t.Fatalf("legacy preimage census: resident=%d applied=%d", graph.vertices.Count(), graph.VertexCount())
	}
	base, err := graph.CertifyColdVertexSnapshotBase(ctx, rows, original)
	if err != nil || !base.Matches(original) || base.CanReuseDescriptors(original) {
		t.Fatalf("retry cannot lose the exact seed or retain temporary dense descriptors: %v/%v", base, err)
	}
	dense := graph.vertices
	if err := graph.BeginStorageGraphSnapshotReplay(ctx); err != nil || graph.vertices != dense {
		t.Fatalf("retry before replay lost its prepared preimage: %v", err)
	}
	replay, err := graph.BeginStoredSnapshotVertexReplay(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = replay.Close() }()
	if err := errors.Join(
		replay.Put("keep", "stale", time.Time{}, lower),
		replay.ApplyTombstone("d4", newer, deadline),
		replay.Put("zero", "born expired", at, hlc.Timestamp{}),
		replay.Put("new", "incoming", time.Time{}, newer),
	); err != nil {
		t.Fatal(err)
	}
	if err := replay.Close(); err != nil {
		t.Fatal(err)
	}
	if value, found, err := graph.ReadVertex("keep"); err != nil || !found || value != "newest" {
		t.Fatalf("older replay Put displaced the original HLC: %q/%t/%v", value, found, err)
	}
	for _, key := range []string{"d4", "zero"} {
		if _, found, err := graph.ReadVertex(key); err != nil || found {
			t.Fatalf("applied replay absence read the old durable row %q: %t/%v", key, found, err)
		}
	}
	key := graphstore.EdgeKey[string]{Tail: "finite", Head: "finite"}
	edgeDeadline := at.Add(time.Second)
	if !graph.PutEdgeWithExpirationHLC(key.Tail, key.Head, 2, edgeDeadline, newer) {
		t.Fatal("legacy replay did not apply the warm Edge")
	}
	bucket := graph.edges.bucket(key.Tail, key.Head)
	if bucket == nil || bucket.cold {
		t.Fatal("expected the legacy replay's warm bucket before export")
	}
	now = edgeDeadline
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	cutoff, err := graph.WriteGraphOnlyReplayStorageGeneration(ctx, rows, target)
	if err != nil || !cutoff.Equal(now) {
		t.Fatalf("normalize materialized replay: %v/%v", cutoff, err)
	}
	if err := target.BuildTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	projection, err := graph.PrepareGraphOnlyReplayVertexProjection(ctx, target, cutoff)
	if err != nil || projection.before != graph.vertices || graph.vertices.Count() < fillers || projection.vertexCount != fillers+3 {
		t.Fatalf("compact fallback restore failed: %v", err)
	}
	install, err := projection.Begin(graph, target)
	if err != nil {
		t.Fatal(err)
	}
	defer install.Abort()
	selectedView, selected, err := target.PublishAndPinSealedGraph(ctx, nil)
	if err != nil || !selected {
		t.Fatalf("selector = %t/%v", selected, err)
	}
	if projection.before != graph.vertices || graph.vertices.Count() < fillers {
		t.Fatal("selector retired the applied descriptors before using the exact pin")
	}
	if err := install.CompletePinned(ctx, selectedView, nil); err != nil {
		t.Fatal(err)
	}
	if projection.before != nil || graph.storage.graphSnapshotReplay || !graph.OmitsPermanentIsolatedVertices() || graph.vertices.Count() != 1 || graph.VertexCount() != fillers+3 {
		t.Fatal("legacy publication retained the temporary dense projection")
	}
	for _, key := range []string{"d4", "zero"} {
		if _, found, err := rows.GetVertex(original.Snapshot, original.Generation, key); err != nil || !found {
			t.Fatalf("old pin lost Vertex %q: %t/%v", key, found, err)
		}
		if _, found, err := graph.ReadVertex(key); err != nil || found {
			t.Fatalf("selected absence returned old Vertex %q: %t/%v", key, found, err)
		}
	}
	if graph.edges.bucket(key.Tail, key.Head) != bucket {
		t.Fatal("legacy selection replaced its retained Edge projection")
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		source, found, err := rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{})
		if err != nil || !found || source.HLC != newer || !source.Expiration.Equal(edgeDeadline) {
			t.Fatalf("legacy export lost the elapsed retained Source: %+v/%t/%v", source, found, err)
		}
		floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: "d4"})
		if err != nil || !found || floor.HLC != newer || !floor.Expiration.Equal(deadline) {
			t.Fatalf("selected D4 changed: %+v/%t/%v", floor, found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestFiniteGraphOnlyReplaySelectsExactVertexAccounting(t *testing.T) {
	ctx, dir, node := t.Context(), t.TempDir(), hlc.NodeID{1}
	open := func() *graphstore.DB {
		t.Helper()
		db, err := graphstore.Open(ctx, dir, node)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	db := open()
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Truncate(time.Second)
	now := at.Add(-time.Minute)
	future := at.Add(time.Hour)
	stamp := func(wall int64) hlc.Timestamp { return hlc.Timestamp{WallNs: wall, NodeID: node} }
	d3 := func(key string) graphstore.FloorKey[string] {
		return graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: key}
	}
	d4 := func(key string) graphstore.FloorKey[string] {
		return graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: key}
	}
	edge := graphstore.EdgeKey[string]{Tail: "endpoint", Head: "head"}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for key, row := range map[string]graphstore.Vertex[string]{
			"elapsed":  {Value: "old with D4", HLC: stamp(2), Expiration: at},
			"clocked":  {Value: "old with clock", HLC: stamp(3), Expiration: at},
			"live":     {Value: "kept", HLC: stamp(4), Expiration: future},
			"remove":   {Value: "stale during replay", HLC: stamp(5), Expiration: future},
			"endpoint": {Value: "retained Edge endpoint", HLC: stamp(6), Expiration: future},
			"head":     {Value: "head"},
		} {
			if err := rows.PutVertex(w, gen, key, row); err != nil {
				return err
			}
		}
		return errors.Join(
			rows.PutFloor(w, gen, d4("elapsed"), graphstore.Floor{HLC: stamp(1), Expiration: future}),
			rows.PutFloor(w, gen, d4("live"), graphstore.Floor{HLC: stamp(1), Expiration: future}),
			rows.PutFloor(w, gen, d4("elapsed-d4-only"), graphstore.Floor{HLC: stamp(1), Expiration: at}),
			rows.PutEdge(w, gen, edge, graphstore.Edge{}),
			rows.ReplaceSource(w, gen, edge, graphstore.SourceID{ContribID: [24]byte{1}}, nil, &graphstore.Source{Weight: 2, HLC: stamp(8)}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	restore := func(db *graphstore.DB) *GraphCache[string, string] {
		t.Helper()
		if err := rows.BuildSourceOrder(ctx, db); err != nil {
			t.Fatal(err)
		}
		graph := NewGraphCacheWithStaging[string, string](0)
		graph.applicationClock = func() time.Time { return now }
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			return graph.restoreActiveStorage(ctx, rows, view, restoreStorageSparseStartup)
		}); err != nil {
			t.Fatal(err)
		}
		if err := graph.CompleteStorageRecovery(ctx); err != nil {
			t.Fatal(err)
		}
		return graph
	}
	graph := restore(db)
	graph.storage.omitsFiniteIsolatedVertices = true
	for _, key := range []string{"elapsed", "clocked", "live", "remove"} {
		if !graph.vertices.Detach(key) {
			t.Fatalf("test could not omit finite descriptor %q", key)
		}
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	bucket := graph.edges.bucket(edge.Tail, edge.Head)
	now = at
	if err := graph.BeginStorageGraphSnapshotReplay(ctx); err != nil {
		t.Fatal(err)
	}
	replay, err := graph.BeginStoredSnapshotVertexReplay(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(replay.ApplyBarrier("remove", stamp(10)), replay.Close()); err != nil {
		t.Fatal(err)
	}
	legacyVertices := graph.vertices
	beforeStats, beforeCount := graph.CausalMetadataStats(), graph.VertexCount()
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	cutoff, err := graph.WriteGraphOnlyReplayStorageGeneration(ctx, rows, target)
	if err != nil || !cutoff.Equal(at) {
		t.Fatalf("flagged replay export sample = %v/%v", cutoff, err)
	}
	if err := target.Apply(func(gen uint64, w graphstore.Writer) error {
		return rows.DeleteFloor(w, gen, d4("live"))
	}); err != nil {
		t.Fatal(err)
	}
	if projection, err := graph.PrepareGraphOnlyReplayVertexProjection(ctx, target, cutoff); projection != nil || !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("missing selected D4 accepted: %v/%v", projection, err)
	}
	if err := target.Apply(func(gen uint64, w graphstore.Writer) error {
		return rows.PutFloor(w, gen, d4("live"), graphstore.Floor{HLC: stamp(1), Expiration: future})
	}); err != nil {
		t.Fatal(err)
	}
	if err := target.BuildTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	projection, err := graph.PrepareGraphOnlyReplayVertexProjection(ctx, target, cutoff)
	if err != nil || projection.before != legacyVertices || projection.vertexCount != 3 || projection.causal.barriers != 3 || projection.causal.identities != 5 {
		t.Fatalf("selected preparation did not prove exact censuses: %v/%v", projection, err)
	}
	begin := func() *SelectedStorageRebuild[string, string] {
		t.Helper()
		stage, err := projection.Begin(graph, target)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(stage.Abort)
		return stage
	}
	refused := errors.New("test: refuse finite replay selection")
	stage := begin()
	if view, selected, err := target.PublishAndPinSealedGraph(ctx, func(_, _ uint64, _ *tarp.Snapshot) error { return refused }); view != nil || selected || !errors.Is(err, refused) {
		t.Fatalf("selector refusal = %v/%t/%v", view, selected, err)
	}
	stage.Abort()
	if graph.vertices != legacyVertices || graph.VertexCount() != beforeCount || graph.vertexBarrierCount != 1 ||
		graph.CausalMetadataStats() != beforeStats || graph.vertexTombstoneDeadlines.Len() != 3 {
		t.Fatal("refused selector changed the legacy Vertex or D4 preimage")
	}
	stage = begin()
	view, selected, err := target.PublishAndPinSealedGraph(ctx, nil)
	if err != nil || !selected {
		t.Fatalf("selector = %t/%v", selected, err)
	}
	if err := stage.CompletePinned(ctx, view, nil); err != nil {
		t.Fatal(err)
	}
	stats := graph.CausalMetadataStats()
	if graph.VertexCount() != 3 || graph.vertices.Count() != 2 || graph.vertexBarrierCount != 3 || stats.VertexEntries != 5 ||
		graph.vertexTombstoneDeadlines.Len() != 2 || !stats.OldestVertexRetentionDeadline.Equal(future) ||
		stats.VertexEntriesHighWater < beforeStats.VertexEntriesHighWater || stats.VertexEstimatedBytesHighWater < beforeStats.VertexEstimatedBytesHighWater {
		t.Fatalf("selected finite replay state: count=%d resident=%d D3=%d stats=%+v", graph.VertexCount(), graph.vertices.Count(), graph.vertexBarrierCount, stats)
	}
	if graph.edges.bucket(edge.Tail, edge.Head) != bucket || graph.storage.graphSnapshotReplay || graph.vertexCausalBarriers != nil || graph.vertexTombstones != nil {
		t.Fatal("selection replaced the Edge graph or retained materialized Vertex history")
	}
	if value, found, err := graph.ReadVertex("live"); err != nil || !found || value != "kept" {
		t.Fatalf("selected finite Vertex = %q/%t/%v", value, found, err)
	}
	if err := db.WithReadView(func(active *graphstore.ReadView) error {
		for _, key := range []string{"clocked", "elapsed", "remove"} {
			if _, found, err := rows.GetVertex(active.Snapshot, active.Generation, key); err != nil || found {
				t.Fatalf("selected retired Vertex %q remains: %t/%v", key, found, err)
			}
		}
		floor, found, err := rows.GetFloor(active.Snapshot, active.Generation, d3("clocked"))
		if err != nil || !found || floor.HLC != stamp(3) {
			t.Fatalf("selected physical expiry D3 = %+v/%t/%v", floor, found, err)
		}
		graph.mu.RLock()
		applied, err := graph.appliedVertexBarrierFromCutLocked(active, "clocked")
		graph.mu.RUnlock()
		if err != nil || applied != floor {
			t.Fatalf("live applied D3 unavailable after selection: %+v/%v", applied, err)
		}
		if mark, err := graphstore.VertexExpiryWatermark(ctx, active.Snapshot, active.Generation); err != nil || !mark.Equal(at) {
			t.Fatalf("selected expiry watermark = %v/%v", mark, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if oldV, found, err := rows.GetVertex(old.Snapshot, old.Generation, "elapsed"); err != nil || !found || oldV.HLC != stamp(2) {
		t.Fatalf("old Backup pin lost its finite row: %+v/%t/%v", oldV, found, err)
	}
	if oldD4, found, err := rows.GetFloor(old.Snapshot, old.Generation, d4("elapsed-d4-only")); err != nil || !found || !oldD4.Expiration.Equal(at) {
		t.Fatalf("old Backup pin lost its D4: %+v/%t/%v", oldD4, found, err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := restore(open())
	current := reopened.CausalMetadataStats()
	if reopened.VertexCount() != graph.VertexCount() || reopened.vertexBarrierCount != graph.vertexBarrierCount || current.VertexEntries != stats.VertexEntries ||
		current.VertexEstimatedBytes != stats.VertexEstimatedBytes || !current.OldestVertexRetentionDeadline.Equal(stats.OldestVertexRetentionDeadline) ||
		reopened.storage.omitsFiniteIsolatedVertices {
		t.Fatalf("reopen accounting differs: selected=%+v reopened=%+v", stats, current)
	}
}

type replayProjectionKeyCodec struct {
	tarp.StringCodec
	decodeErr error
}

func (c *replayProjectionKeyCodec) Decode(data []byte) (string, error) {
	if c.decodeErr != nil {
		return "", c.decodeErr
	}
	return c.StringCodec.Decode(data)
}

func TestSelectedGraphOnlyReplayReadFailureFencesAndReopens(t *testing.T) {
	ctx, dir, node := t.Context(), t.TempDir(), hlc.NodeID{1}
	db, err := graphstore.Open(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	keyCodec := new(replayProjectionKeyCodec)
	rows, err := graphstore.NewRows[string, string](keyCodec, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	const key = "vertex"
	stamp := hlc.Timestamp{WallNs: 1, NodeID: node}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return rows.PutVertex(w, gen, key, graphstore.Vertex[string]{Value: "old", HLC: stamp})
	}); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	graph := NewGraphCacheWithStaging[string, string](0)
	if err := graph.RestoreGraphOnlyStorageForServing(ctx, rows, old); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if err := graph.BeginStorageGraphSnapshotReplay(ctx); err != nil {
		t.Fatal(err)
	}
	replay, err := graph.BeginStoredSnapshotVertexReplay(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stamp.WallNs++
	if err := errors.Join(replay.Put(key, "selected", time.Time{}, stamp), replay.Close()); err != nil {
		t.Fatal(err)
	}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	at, err := graph.WriteGraphOnlyReplayStorageGeneration(ctx, rows, target)
	if err != nil {
		t.Fatal(err)
	}
	if err := target.BuildTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	projection, err := graph.PrepareGraphOnlyReplayVertexProjection(ctx, target, at)
	if err != nil {
		t.Fatal(err)
	}
	stage, err := projection.Begin(graph, target)
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Abort()
	view, selected, err := target.PublishAndPinSealedGraph(ctx, nil)
	if err != nil || !selected {
		t.Fatalf("selector = %t/%v", selected, err)
	}
	fault := errors.New("test: selected Vertex metadata cannot be decoded")
	keyCodec.decodeErr = fault
	err = stage.CompletePinned(ctx, view, nil)
	keyCodec.decodeErr = nil
	if !errors.Is(err, fault) || !errors.Is(graph.StorageError(), fault) || projection.before != nil || graph.vertices.Count() != 0 {
		t.Fatalf("failed rebuild did not retire the dense map and fence the runtime: %v/%v", err, graph.StorageError())
	}
	if vertex, found, err := rows.GetVertex(old.Snapshot, old.Generation, key); err != nil || !found || vertex.Value != "old" {
		t.Fatalf("old pin = %+v/%t/%v", vertex, found, err)
	}
	if err := errors.Join(old.Close(), db.Close()); err != nil {
		t.Fatal(err)
	}
	reopened, err := graphstore.OpenExisting(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	restored := NewGraphCacheWithStaging[string, string](0)
	if err := reopened.WithReadView(func(active *graphstore.ReadView) error {
		if active.Generation != target.ID() {
			t.Fatalf("reopen selected generation %d, want %d", active.Generation, target.ID())
		}
		return restored.RestoreGraphOnlyStorageForServing(ctx, rows, active)
	}); err != nil {
		t.Fatal(err)
	}
	if err := restored.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if value, found, err := restored.ReadVertex(key); err != nil || !found || value != "selected" {
		t.Fatalf("restored selected Vertex = %q/%t/%v", value, found, err)
	}
}
func TestDenseGraphOnlyReplayKeepsDurableFloorsThroughSelection(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	first, second, third := now.Add(time.Minute), now.Add(2*time.Minute), now.Add(3*time.Minute)
	expiredKey := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: "elapsed"}
	keptKey := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: "kept"}
	pendingBarrier := graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: keptKey.Key}
	settledBarrier := graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: "blocked"}
	stamp := hlc.Timestamp{WallNs: 1}
	blockingStamp := hlc.Timestamp{WallNs: 3}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutFloor(w, gen, expiredKey, graphstore.Floor{HLC: stamp, Expiration: first}),
			rows.PutFloor(w, gen, keptKey, graphstore.Floor{HLC: stamp, Expiration: second}),
			rows.PutFloor(w, gen, pendingBarrier, graphstore.Floor{HLC: stamp}),
			rows.PutFloor(w, gen, settledBarrier, graphstore.Floor{HLC: blockingStamp}),
			rows.PutVertex(w, gen, keptKey.Key, graphstore.Vertex[string]{Value: "live", HLC: stamp}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureVertexTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](0)
	graph.applicationClock = func() time.Time { return now }
	original, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = original.Close() }()
	if err := graph.RestoreStorageForServing(ctx, rows, original); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if err := graph.CertifyStorageVertexTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	initial := graph.CausalMetadataStats()
	if initial.VertexEntries != 3 || !initial.OldestVertexRetentionDeadline.Equal(first) {
		t.Fatalf("initial floor stats = %+v", initial)
	}
	changedStamp := hlc.Timestamp{WallNs: 2}
	if !graph.PutVertexWithExpirationHLC(keptKey.Key, "changed", time.Time{}, changedStamp) {
		t.Fatalf("could not stage the original unpublished clear: %v", graph.StorageError())
	}
	if edit, found := graph.vertexTombstoneEdits[keptKey.Key]; !found || edit != (tombstoneEntry{}) {
		t.Fatalf("unpublished D4 clear = %+v/%t", edit, found)
	}
	if edit, found := graph.vertexBarrierEdits[keptKey.Key]; !found || edit != (hlc.Timestamp{}) {
		t.Fatalf("unpublished D3 clear = %+v/%t", edit, found)
	}
	if err := graph.BeginStorageGraphSnapshotReplay(ctx); err != nil {
		t.Fatal(err)
	}
	overlay := graph.storage.vertexFloorReplay
	if overlay == nil || graph.vertexTombstones != nil || graph.vertexTombstoneDeadlines.Len() != 0 ||
		len(graph.vertexTombstoneEdits) != 0 {
		t.Fatal("a certified fallback allocated per-row D4 membership")
	}
	if floor, err := overlay.GetTombstone(ctx, keptKey.Key); err != nil || floor != (graphstore.Floor{}) {
		t.Fatalf("scratch lost the original unpublished clear: %+v/%v", floor, err)
	}
	if !overlay.TracksBarriers() || graph.vertexCausalBarriers != nil || graph.vertexBarrierEdits != nil {
		t.Fatal("a certified fallback allocated per-row D3 state")
	}
	if floor, err := overlay.GetBarrier(ctx, keptKey.Key); err != nil || floor != (hlc.Timestamp{}) {
		t.Fatalf("scratch lost the original unpublished D3 clear: %+v/%v", floor, err)
	}
	replay, err := graph.BeginStoredSnapshotVertexReplay(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = replay.Close() }()
	if err := errors.Join(
		replay.ApplyTombstone("added", changedStamp, third),
		replay.ApplyBarrier("added-barrier", changedStamp),
		replay.Put(settledBarrier.Key, "blocked by applied D3", time.Time{}, changedStamp),
	); err != nil {
		t.Fatal(err)
	}
	if _, _, found, _ := graph.vertices.PeekResident(settledBarrier.Key); found {
		t.Fatal("a lower Snapshot Put bypassed the settled D3")
	}
	if err := replay.Close(); err != nil {
		t.Fatal(err)
	}
	applied := graph.CausalMetadataStats()
	if applied.VertexEntries != 5 || !applied.OldestVertexRetentionDeadline.Equal(first) {
		t.Fatalf("replayed floor stats = %+v", applied)
	}
	now = first
	prepare := func() (*graphstore.Generation, *GraphOnlyReplayVertexProjection[string, string]) {
		t.Helper()
		target, err := db.BeginGeneration()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(target.Abort)
		at, err := graph.WriteGraphOnlyReplayStorageGeneration(ctx, rows, target)
		if err != nil || !at.Equal(first) {
			t.Fatalf("export time = %v/%v, want %v", at, err, first)
		}
		if err := target.BuildTombstoneDeadlines(ctx); err != nil {
			t.Fatal(err)
		}
		projection, err := graph.PrepareGraphOnlyReplayVertexProjection(ctx, target, at)
		if err != nil || projection.before != graph.vertices {
			t.Fatalf("dense replay replaced its Vertex descriptors: %v", err)
		}
		return target, projection
	}
	target, projection := prepare()
	stage, err := projection.Begin(graph, target)
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Abort()
	denied := errors.New("definite selector refusal")
	if view, selected, err := target.PublishAndPinSealedGraph(ctx, func(uint64, uint64, *tarp.Snapshot) error { return denied }); view != nil || selected || !errors.Is(err, denied) {
		t.Fatalf("refused marker = %v/%t/%v", view, selected, err)
	}
	stage.Abort()
	target.Abort()
	if err := db.Reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	if got := graph.CausalMetadataStats(); got != applied || graph.storage.vertexFloorReplay != overlay ||
		graph.vertexTombstones != nil || graph.vertexTombstoneDeadlines.Len() != 0 || graph.vertexCausalBarriers != nil {
		t.Fatalf("selector refusal changed applied floors = %+v, want %+v", got, applied)
	}
	if floor, err := overlay.GetBarrier(ctx, "added-barrier"); err != nil || floor != changedStamp {
		t.Fatalf("selector refusal lost the applied D3: %+v/%v", floor, err)
	}
	target, projection = prepare()
	stage, err = projection.Begin(graph, target)
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Abort()
	expected := graph.AppliedTombstoneWitnesses()
	view, published, selected, err := target.PublishAndPinSealedGraphWithTombstoneWitnesses(ctx, func(_, staged uint64, snap *tarp.Snapshot) error {
		return graphstore.VerifyVertexTombstoneAdmission(ctx, snap, staged, first)
	}, expected)
	if err != nil || !selected {
		t.Fatalf("selector = %t/%v", selected, err)
	}
	if err := db.Update(func(gen uint64, _ *tarp.Snapshot, w *tarp.WriteBatch) error {
		w.Put(append(graphstore.ServicePrefix(gen), 's'), []byte("advanced"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := stage.CompletePinnedWithTombstoneWitnesses(ctx, view, nil, expected, published); err != nil {
		t.Fatal(err)
	}
	if applied := graph.AppliedTombstoneWitnesses(); applied != published || applied.Vertex == expected.Vertex {
		t.Fatalf("applied floor witnesses = %+v, want selected %+v", applied, published)
	}
	after := graph.CausalMetadataStats()
	if after.VertexEntries != 4 || !after.OldestVertexRetentionDeadline.Equal(third) ||
		graph.vertexTombstoneDeadlines.Len() != 0 || graph.vertexTombstones != nil || graph.storage.vertexFloorReplay != nil ||
		graph.vertexCausalBarriers != nil || graph.vertexBarrierCount != 2 {
		t.Fatalf("selected dense replay floors = %+v", after)
	}
	if floor, found, err := rows.GetFloor(original.Snapshot, original.Generation, expiredKey); err != nil || !found || !floor.Expiration.Equal(first) {
		t.Fatalf("prior selected D4 changed: %+v/%t/%v", floor, found, err)
	}
	if floor, found, err := rows.GetFloor(original.Snapshot, original.Generation, pendingBarrier); err != nil || !found || floor.HLC != stamp {
		t.Fatalf("prior selected D3 changed: %+v/%t/%v", floor, found, err)
	}
}
