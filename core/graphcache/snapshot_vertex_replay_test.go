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
	projection, err := graph.PrepareGraphOnlyReplayVertexProjection(ctx, target, cutoff)
	if err != nil || projection.vertices.Count() != 1 || projection.vertexCount != fillers+3 {
		t.Fatalf("compact fallback restore failed: %v", err)
	}
	install, err := projection.Begin(graph, target)
	if err != nil {
		t.Fatal(err)
	}
	defer install.Abort()
	if err := target.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	install.CommitStorageGeneration()
	if graph.storage.graphSnapshotReplay || !graph.OmitsPermanentIsolatedVertices() || graph.vertices.Count() != 1 || graph.VertexCount() != fillers+3 {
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
