package graphcache

import (
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestDenseGraphOnlyReplayRetainsEdgeFloorScratchThroughSelectorRefusal(t *testing.T) {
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
	stamp := func(wall int64) hlc.Timestamp { return hlc.Timestamp{WallNs: wall} }
	key := func(head string) graphstore.EdgeKey[string] {
		return graphstore.EdgeKey[string]{Tail: "tail", Head: head}
	}
	floorKey := func(kind graphstore.FloorKind, head string) graphstore.FloorKey[string] {
		return graphstore.FloorKey[string]{Kind: kind, Tail: key(head).Tail, Head: head}
	}
	now := time.Now().UTC()
	first, later := now.Add(time.Hour), now.Add(2*time.Hour)
	oldD4 := graphstore.Floor{HLC: stamp(1), Expiration: later}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutFloor(w, gen, floorKey(graphstore.EdgeBarrier, "delete"), graphstore.Floor{HLC: stamp(2)}),
			rows.PutFloor(w, gen, floorKey(graphstore.EdgeTombstone, "barrier"), oldD4),
			rows.PutFloor(w, gen, floorKey(graphstore.EdgeTombstone, "elapsed"), graphstore.Floor{HLC: stamp(1), Expiration: first}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](time.Hour)
	graph.applicationClock = func() time.Time { return now }
	if err := db.WithReadView(func(view *graphstore.ReadView) error { return graph.RestoreStorage(ctx, rows, view) }); err != nil {
		t.Fatal(err)
	}
	if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	_, effects, err := graph.PutEdgesCapturingStorageEffects(ctx, []EdgeItem[string]{
		{Tail: key("unrelated").Tail, Head: "unrelated", CausalBarrier: true},
	}, stamp(5), nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.BeginStorageGraphSnapshotReplay(ctx); !errors.Is(err, graphstore.ErrGenerationChanged) ||
		graph.storage.edgeFloorReplay != nil || graph.StorageError() != nil {
		t.Fatalf("dense replay crossed an unresolved Edge writer: %v", err)
	}
	keys := StorageKeys[string]{Edges: []EdgeKey[string]{key("unrelated")}, EdgeRemovals: effects.Removals, SkipImplicitVertices: true}
	expected := graph.AppliedTombstoneWitnesses()
	published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return graph.StoreRows(ctx, rows, snap, w, gen, keys)
	}, nil, expected)
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.StorageEdgeWritePublished(expected.Edge, published.Edge, keys); err != nil {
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
	replay := graph.storage.edgeFloorReplay
	if replay == nil {
		t.Fatal("dense replay did not acquire a certified Edge scratch")
	}
	graph.ApplySnapshotEdgeTombstoneHLC(key("delete").Tail, "delete", stamp(4), later)
	if !graph.ApplyEdgeCausalBarrierHLC(key("barrier").Tail, "barrier", stamp(3)) || graph.StorageError() != nil {
		t.Fatalf("could not replay Edge barrier: %v", graph.StorageError())
	}
	if graph.AddEdgeWithExpirationContribHLC(key("unrelated").Tail, "unrelated", 2, time.Time{}, ContribID{1}, stamp(4)) {
		t.Fatal("a lower Add bypassed the unrelated retained barrier")
	}
	now = first
	prepare := func() (*graphstore.Generation, *SelectedStorageRebuild[string, string]) {
		t.Helper()
		target, err := db.BeginGeneration()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(target.Abort)
		at, err := graph.WriteGraphOnlyReplayStorageGeneration(ctx, rows, target)
		if err != nil || !at.Equal(first) {
			t.Fatalf("export sample = %v/%v, want %v", at, err, first)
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
		t.Cleanup(stage.Abort)
		return target, stage
	}
	target, stage := prepare()
	refused := errors.New("definite selector refusal")
	if view, selected, err := target.PublishAndPinSealedGraph(ctx, func(uint64, uint64, *tarp.Snapshot) error { return refused }); view != nil || selected || !errors.Is(err, refused) {
		t.Fatalf("first selection = %v/%t/%v", view, selected, err)
	}
	stage.Abort()
	target.Abort()
	if err := db.Reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	if err := graph.BeginStorageGraphSnapshotReplay(ctx); err != nil || graph.storage.edgeFloorReplay != replay {
		t.Fatalf("exact retry lost its original scratch: %v", err)
	}
	if got, err := replay.Floors(ctx, key("delete")); got.Barrier != (hlc.Timestamp{}) ||
		got.Tombstone.HLC != stamp(4) || !got.Tombstone.Expiration.Equal(later) || err != nil {
		t.Fatalf("refused replay lost its D3 clear or D4 postimage: %+v/%v", got, err)
	}
	if !graph.ApplyEdgeCausalBarrierHLC(key("second replay").Tail, "second replay", stamp(6)) {
		t.Fatalf("retry could not accept an independent Edge edit: %v", graph.StorageError())
	}
	target, stage = prepare()
	expected = graph.AppliedTombstoneWitnesses()
	view, published, selected, err := target.PublishAndPinSealedGraphWithTombstoneWitnesses(ctx, nil, expected)
	if err != nil || !selected {
		t.Fatalf("dense replay selector = %t/%v", selected, err)
	}
	if err := stage.CompletePinned(ctx, view, nil); err != nil {
		t.Fatal(err)
	}
	if err := graph.StorageEdgeTombstonesPublished(expected.Edge, published.Edge); err != nil {
		t.Fatal(err)
	}
	if _, err := replay.Floors(ctx, key("barrier")); !errors.Is(err, graphstore.ErrGenerationClosed) || graph.storage.edgeFloorReplay != nil {
		t.Fatalf("selection retained the scratch: %v", err)
	}
	want := graphstore.EdgeFloorCensus{Barriers: 3, Tombstones: 1, OldestDeadline: later}
	if got := graph.storage.edgeFloors.Load().census; got != want || graph.edgeTombstoneDeadlines.Len() != 1 {
		t.Fatalf("selected or resident census = %+v/%d, want %+v", got, graph.edgeTombstoneDeadlines.Len(), want)
	}
	if got, err := rows.ReadEdgeCausalFloors(ctx, old.Rows(), key("barrier")); got.Barrier != (hlc.Timestamp{}) ||
		!got.Tombstone.Expiration.Equal(later) || got.Tombstone.HLC != oldD4.HLC || err != nil {
		t.Fatalf("retry changed the old selected pin: %+v/%v", got, err)
	}
}
