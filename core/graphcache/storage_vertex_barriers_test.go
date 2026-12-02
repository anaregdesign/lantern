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

func TestStorageVertexBarrierEditsKeepStageAbortAndWALRepairDistinct(t *testing.T) {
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
	old, write, other := hlc.Timestamp{WallNs: 1}, hlc.Timestamp{WallNs: 2}, hlc.Timestamp{WallNs: 3}
	at := time.Now()
	const key = "same"
	floor := func(k string) graphstore.FloorKey[string] {
		return graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: k}
	}
	tombstone := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: key}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(rows.PutFloor(w, gen, floor(key), graphstore.Floor{HLC: old}),
			rows.PutFloor(w, gen, tombstone, graphstore.Floor{HLC: old, Expiration: at.Add(time.Hour)}))
	}); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](0)
	if err := db.WithReadView(func(view *graphstore.ReadView) error { return graph.RestoreStorageForServing(ctx, rows, view) }); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if graph.vertexCausalBarriers != nil || graph.vertexBarrierEdits != nil || graph.CausalMetadataStats().VertexEntries != 1 {
		t.Fatal("settled D3+D4 did not share one identity")
	}
	if !graph.ApplyVertexCausalBarrierHLC("other", other) {
		t.Fatal("could not retain the independent Vertex floor")
	}
	keys := StorageKeys[string]{Vertices: []string{key}}
	begin := func() *VertexPutTransaction[string, string] {
		t.Helper()
		tx, err := graph.BeginVertexPut([]VertexItem[string, string]{{Key: key, Value: "live"}}, write, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tx.Abort)
		if stamp, changed := graph.vertexBarrierEdits[key]; !changed || stamp != (hlc.Timestamp{}) {
			t.Fatalf("applied stage did not explicitly clear D3: %+v", graph.vertexBarrierEdits)
		}
		return tx
	}
	publish := func(w StorageRowWriter[string, string], keys StorageKeys[string], reject error) error {
		return db.UpdateRows(ctx, func(g uint64, snap *tarp.Snapshot, batch graphstore.Writer) error {
			return errors.Join(w.StoreRows(ctx, rows, snap, batch, g, keys), reject)
		})
	}
	reject := errors.New("reject D3 WAL")
	tx := begin()
	if err := publish(tx, keys, reject); !errors.Is(err, reject) {
		t.Fatalf("staged rejection = %v", err)
	}
	tx.Abort()
	if len(graph.vertexBarrierEdits) != 1 || graph.vertexBarrierEdits["other"] != other || graph.vertexCausalBarriers != nil {
		t.Fatalf("stage abort changed the dirty overlay: edits=%+v, floors=%+v", graph.vertexBarrierEdits, graph.vertexCausalBarriers)
	}
	tx = begin()
	if err := publish(tx, keys, reject); !errors.Is(err, reject) {
		t.Fatalf("graph-first rejection = %v", err)
	}
	tx.Commit()
	graph.mu.Lock()
	graph.acknowledgeVertexBarrierEditsLocked(keys.Vertices, nil) // The old D3 rejects a premature floor ACK.
	graph.mu.Unlock()
	if _, changed := graph.vertexBarrierEdits[key]; !changed {
		t.Fatal("uncommitted floor clear was acknowledged")
	}
	if err := publish(graph, keys, nil); err != nil {
		t.Fatal(err)
	}
	graph.StorageVertexRowsPublished(keys.Vertices)
	if len(graph.vertexBarrierEdits) != 1 || graph.vertexBarrierEdits["other"] != other || graph.CausalMetadataStats().VertexEntries != 2 {
		t.Fatalf("repair did not acknowledge only its selected floor edit: %+v", graph.vertexBarrierEdits)
	}
	graph.StorageVertexBarrierPublished("other", old)
	if graph.vertexBarrierEdits["other"] != other {
		t.Fatal("an obsolete owned ACK released the later floor")
	}
	if err := publish(graph, StorageKeys[string]{Vertices: []string{"other"}}, nil); err != nil {
		t.Fatal(err)
	}
	graph.StorageVertexBarrierPublished("other", other)
	if graph.vertexBarrierEdits != nil {
		t.Fatalf("exact terminal floor ACK retained edits: %+v", graph.vertexBarrierEdits)
	}
	if err := db.WithReadView(func(v *graphstore.ReadView) error {
		for _, removed := range []graphstore.FloorKey[string]{floor(key), tombstone} {
			if _, found, err := rows.GetFloor(v.Snapshot, v.Generation, removed); err != nil || found {
				t.Fatalf("cleared floor selected: %+v/%t/%v", removed, found, err)
			}
		}
		var b tarp.WriteBatch
		if err := graph.StoreRows(ctx, rows, v.Snapshot, &b, v.Generation, StorageKeys[string]{Vertices: []string{"other"}}); err != nil {
			return err
		}
		if b.Len() != 3 { // Vertex primary and projection deletion, plus absent D4.
			t.Fatalf("ordinary work rewrote a settled D3: %d row edits", b.Len())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	stageKeys := StorageKeys[string]{Vertices: []string{"stage-terminal"}}
	stage, err := graph.BeginReplicatedVertexPut([]VertexItem[string, string]{{Key: "stage-terminal", CausalBarrier: true}}, write)
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Abort()
	if err := publish(stage, stageKeys, nil); err != nil {
		t.Fatal(err)
	}
	stage.StorageVerticesPublished(stageKeys)
	stage.Commit()
	if graph.vertexBarrierEdits != nil || graph.vertexCausalBarriers != nil {
		t.Fatal("staged success retained a settled D3")
	}
	barriers := graph.SnapshotCausalBarriers()
	if len(barriers.Vertices) != 2 || barriers.Vertices[1] != (SnapshotVertexCausalBarrier[string]{Key: "stage-terminal", HLC: write}) {
		t.Fatalf("staged D3 unavailable from the selected cut: %+v", barriers.Vertices)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := graph.BeginStorageGraphSnapshotReplay(canceled); !errors.Is(err, context.Canceled) ||
		graph.storage.graphSnapshotReplay || graph.vertexCausalBarriers != nil {
		t.Fatal("a canceled whole-generation replay changed serving floor authority")
	}
	if err := graph.BeginStorageGraphSnapshotReplay(ctx); err != nil {
		t.Fatal(err)
	}
	if graph.vertexCausalBarriers["stage-terminal"] != write {
		t.Fatal("materialized replay lost a settled D3")
	}
	if !graph.ApplyVertexCausalBarrierHLC("replay", write) || graph.vertexBarrierEdits != nil {
		t.Fatal("whole-generation replay created ordinary WAL journal entries")
	}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if err := graph.WriteStorageGeneration(ctx, rows, target); err != nil {
		t.Fatal(err)
	}
	if err := target.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	graph.StorageGenerationPublished()
	if graph.vertexCausalBarriers != nil || graph.ApplyVertexCausalBarrierHLC("replay", old) {
		t.Fatal("selection did not release the temporary mirror or lost the replayed floor")
	}
	if !graph.ApplyVertexCausalBarrierHLC("post-replay", other) || graph.vertexBarrierEdits["post-replay"] != other {
		t.Fatal("ordinary floor journaling did not resume after durable selection")
	}
}

func TestAppliedVertexBarrierPreimagesUseCommittedFloorsAndExplicitClears(t *testing.T) {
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
	stamp, later := hlc.Timestamp{WallNs: 4}, hlc.Timestamp{WallNs: 5}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: "absent"}, graphstore.Floor{HLC: stamp}),
			rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: "cold"}, graphstore.Floor{HLC: stamp}),
			rows.PutVertex(w, gen, "cold", graphstore.Vertex[string]{Value: "before", HLC: later}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](0)
	if err := db.WithReadView(func(view *graphstore.ReadView) error { return graph.RestoreStorageForServing(ctx, rows, view) }); err != nil {
		t.Fatal(err)
	}
	if graph.vertexCausalBarriers != nil {
		t.Fatal("serving recovery retained committed D3")
	}
	if graph.PutVertexWithExpirationHLC("absent", "stale", time.Time{}, hlc.Timestamp{WallNs: 3}) {
		t.Fatal("an absent Vertex bypassed its committed D3")
	}
	graph.vertexBarrierEdits = map[string]hlc.Timestamp{"absent": {}, "pending": later}
	before, err := graph.appliedVertexPreimagesLocked(ctx, []string{"absent", "pending", "cold", "cold"})
	if err != nil {
		t.Fatal(err)
	}
	if len(before) != 3 || before["absent"].hasFloors() || before["pending"].barrier.HLC != later || before["cold"].barrier.HLC != stamp ||
		before["cold"].meta.HLC != later || !before["cold"].coldClocked {
		t.Fatalf("invalid applied D3/Vertex preimages: %+v", before)
	}
	if !takeStoredVertexClock(before, "cold") || takeStoredVertexClock(before, "cold") || before["cold"].barrier.HLC != stamp {
		t.Fatal("duplicate slot consumption lost the earlier floor witness")
	}
}

func TestServingVertexBarrierGenerationWritesExactAppliedOverlay(t *testing.T) {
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
	old := hlc.Timestamp{WallNs: 10}
	put := hlc.Timestamp{WallNs: 11}
	floor := func(key string) graphstore.FloorKey[string] {
		return graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: key}
	}
	if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutFloor(w, g, floor("clear"), graphstore.Floor{HLC: old}),
			rows.PutFloor(w, g, floor("keep"), graphstore.Floor{HLC: old}),
			rows.PutFloor(w, g, floor("raise"), graphstore.Floor{HLC: old}),
			rows.PutVertex(w, g, "clear", graphstore.Vertex[string]{Value: "original", HLC: old}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	before, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := before.Close(); err != nil {
			t.Error(err)
		}
	}()
	graph := NewGraphCacheWithStaging[string, string](0)
	EnableStorageKeyPrefixIndex(graph)
	if err := graph.RestoreStorageForServing(ctx, rows, before); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if graph.vertexCausalBarriers != nil || graph.CausalMetadataStats().VertexEntries != 3 {
		t.Fatal("initial full D3 map or duplicate causal membership")
	}
	if victims, err := graph.DeleteByPrefixFromCommittedCut(ctx, "clear", 1, hlc.Timestamp{}, time.Time{}, func([]string) error { return nil }); err != nil || len(victims) != 1 {
		t.Fatalf("prefix Delete victims = %v/%v", victims, err)
	}
	if !graph.ApplyVertexCausalBarrierHLC("raise", put) || !graph.ApplyVertexCausalBarrierHLC("new", put) ||
		graph.CausalMetadataStats().VertexEntries != 3 || graph.vertexBarrierCount != 3 {
		t.Fatalf("incorrect applied causal union: %+v", graph.CausalMetadataStats())
	}
	if eq, err := graph.MatchesStorageGeneration(ctx, rows, before); err != nil || eq {
		t.Fatalf("unpublished floor edits incorrectly matched the old cut: %t/%v", eq, err)
	}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if err := graph.WriteStorageGeneration(ctx, rows, target); err != nil {
		t.Fatal(err)
	}
	if err := target.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	graph.StorageGenerationPublished()
	if graph.vertexCausalBarriers != nil || graph.vertexBarrierEdits != nil {
		t.Fatal("new active cut retained settled fields")
	}
	if prior, found, err := rows.GetFloor(before.Snapshot, before.Generation, floor("raise")); err != nil || !found || prior.HLC != old {
		t.Fatalf("pinned older floor changed: %+v/%t/%v", prior, found, err)
	}
	if err := db.WithReadView(func(v *graphstore.ReadView) error {
		for key, want := range map[string]hlc.Timestamp{"clear": {}, "raise": put, "new": put, "keep": old} {
			f, ok, err := rows.GetFloor(v.Snapshot, v.Generation, floor(key))
			if err != nil || f.HLC != want || ok != (want != (hlc.Timestamp{})) {
				t.Fatalf("selected %s = %+v/%t/%v, want %v", key, f, ok, err, want)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
