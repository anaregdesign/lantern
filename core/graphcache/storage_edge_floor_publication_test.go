package graphcache

import (
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestPendingEdgeFloorPublicationHandoffIsOperationScoped(t *testing.T) {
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
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	graph := NewGraphCacheWithStaging[string, string](time.Hour)
	now := time.Unix(2000, 0).UTC()
	graph.applicationClock = func() time.Time { return now }
	if err := graph.RestoreStorage(ctx, rows, old); err != nil {
		t.Fatal(err)
	}
	if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	first := EdgeKey[string]{Tail: "t", Head: "barrier"}
	second := EdgeKey[string]{Tail: "t", Head: "tombstone"}
	firstStamp := hlc.Timestamp{WallNs: 5}
	secondStamp := hlc.Timestamp{WallNs: 6}
	deadline := now.Add(time.Hour)
	_, put, err := graph.PutEdgesCapturingStorageEffects(ctx, []EdgeItem[string]{
		{Tail: first.Tail, Head: first.Head, CausalBarrier: true},
		{Tail: first.Tail, Head: first.Head, CausalBarrier: true},
	}, firstStamp, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	_, deleteScope, err := graph.DeleteEdgesCapturingRemovals(ctx, []EdgeKey[string]{second}, secondStamp, deadline, true)
	if err != nil {
		t.Fatal(err)
	}
	firstKeys := StorageKeys[string]{Edges: []EdgeKey[string]{first, first}, EdgeRemovals: put.Removals, SkipImplicitVertices: true}
	secondKeys := StorageKeys[string]{Edges: []EdgeKey[string]{second}, EdgeRemovals: deleteScope, SkipImplicitVertices: true}
	if len(graph.storage.pendingEdgeFloors) != 2 || put.Removals.floorOwner == deleteScope.floorOwner {
		t.Fatalf("independent pending floor effects = %+v", graph.storage.pendingEdgeFloors)
	}
	if _, _, err := graph.AddEdgesCapturingStorageEffects(ctx, []EdgeItem[string]{
		{Tail: first.Tail, Head: first.Head, Weight: 7, ContribID: ContribID{4}},
	}, hlc.Timestamp{WallNs: 10}, nil); !errors.Is(err, errStoredEdgeAddNeedsOwner) || graph.StorageError() != nil {
		t.Fatalf("Add crossed unacknowledged floor ownership: %v", err)
	}
	write := func(keys StorageKeys[string], reject error) error {
		t.Helper()
		expected := graph.AppliedTombstoneWitnesses()
		published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := graph.StoreRows(ctx, rows, snap, w, gen, keys); err != nil {
				return err
			}
			return reject
		}, nil, expected)
		if err != nil {
			return err
		}
		return graph.StorageEdgeWritePublished(expected.Edge, published.Edge, keys)
	}
	wrong := firstKeys
	wrong.EdgeRemovals.floorOwner = &edgeFloorPublication{}
	if err := write(wrong, nil); !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("unrelated WAL owner staged the same payload: %v", err)
	}
	rejected := errors.New("definite WAL refusal")
	if err := write(firstKeys, rejected); !errors.Is(err, rejected) || len(graph.storage.pendingEdgeFloors) != 2 {
		t.Fatalf("refusal released a pending floor: %v, edits %+v", err, graph.storage.pendingEdgeFloors)
	}
	if err := write(secondKeys, nil); err != nil {
		t.Fatal(err)
	}
	if len(graph.storage.pendingEdgeFloors) != 1 || !graph.storage.hasPendingEdgeFloor(first) {
		t.Fatalf("independent publication released the wrong effect: %+v", graph.storage.pendingEdgeFloors)
	}
	if got := graph.storage.edgeFloors.Load().census; got != (graphstore.EdgeFloorCensus{Tombstones: 1, OldestDeadline: deadline}) {
		t.Fatalf("committed census included the other pending owner: %+v", got)
	}
	if err := write(firstKeys, nil); err != nil {
		t.Fatal(err)
	}
	if graph.storage.pendingEdgeFloors != nil {
		t.Fatal("repaired Edge floor ownership remained resident")
	}
	want := graphstore.EdgeFloorCensus{Barriers: 1, Tombstones: 1, OldestDeadline: deadline}
	if got := graph.storage.edgeFloors.Load().census; got != want {
		t.Fatalf("acknowledged Edge census = %+v, want %+v", got, want)
	}
	if got, err := old.EdgeFloorCensus(ctx); err != nil || got != (graphstore.EdgeFloorCensus{}) {
		t.Fatalf("old pin census = %+v/%v", got, err)
	}

	third := EdgeKey[string]{Tail: "t", Head: "third"}
	_, thirdScope, err := graph.DeleteEdgesCapturingRemovals(ctx, []EdgeKey[string]{third},
		hlc.Timestamp{WallNs: 7}, deadline, true)
	if err != nil {
		t.Fatal(err)
	}
	thirdKeys := StorageKeys[string]{Edges: []EdgeKey[string]{third}, EdgeRemovals: thirdScope, SkipImplicitVertices: true}
	expected := graph.AppliedTombstoneWitnesses()
	published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		if err := graph.StoreRows(ctx, rows, snap, w, gen, thirdKeys); err != nil {
			return err
		}
		rogue := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: "t", Head: "unexpected"}
		return rows.PutFloor(w, gen, rogue, graphstore.Floor{HLC: firstStamp})
	}, nil, expected)
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.StorageEdgeWritePublished(expected.Edge, published.Edge, thirdKeys); !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("writer acknowledged a census with an unrelated barrier: %v", err)
	}
	if !graph.storage.hasPendingEdgeFloor(third) || graph.storage.edgeFloors.Load().census != want || graph.StorageError() == nil {
		t.Fatal("mismatched census changed applied ownership or left storage healthy")
	}
}
