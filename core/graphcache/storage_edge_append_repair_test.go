package graphcache

import (
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestPendingOrdinaryAddRebindsOnlyToAcknowledgedC2Retirement(t *testing.T) {
	ctx := t.Context()
	key := EdgeKey[string]{Tail: "a", Head: "b"}
	physical := graphstore.EdgeKey[string](key)
	stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
	target, added := graphstore.SourceID{ContribID: ContribID{1}}, graphstore.SourceID{ContribID: ContribID{2}}
	original := graphstore.Source{HLC: stamp(2), Weight: 2}
	reset := graphstore.Source{HLC: stamp(1), Weight: 1 << 24}
	graph, db, rows := newStoredEdgeReadTestGraph(t, time.Time{}, func(rows *graphstore.Rows[string, string], gen uint64, w graphstore.Writer, edge graphstore.EdgeKey[string]) error {
		return errors.Join(
			rows.ReplaceSource(w, gen, edge, graphstore.SourceID{}, &reset, nil),
			rows.ReplaceSource(w, gen, edge, target, nil, &original),
		)
	})
	if err := graph.CertifyStorageVertexTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	addedSource := graphstore.Source{HLC: stamp(3), Weight: 7}
	outcome, add, err := graph.AddEdgesCapturingStorageEffects(ctx, []EdgeItem[string]{
		{Tail: key.Tail, Head: key.Head, Weight: addedSource.Weight, ContribID: added.ContribID, NoEndpointCreation: true},
	}, addedSource.HLC, &WriteAdmission{RequireLiveEndpoints: true})
	if err != nil || len(outcome) != 1 || !outcome[0].Accepted {
		t.Fatalf("ordinary Add = %v/%v", outcome, err)
	}
	if !graph.vertices.Detach(key.Tail) {
		t.Fatal("expected a retained Vertex slot before test omission")
	}
	keys := StorageKeys[string]{Edges: []EdgeKey[string]{key}, EdgeRemovals: add.Floors, SkipImplicitVertices: true}
	deleteKeys := []EdgeContributionKey[string]{{Tail: key.Tail, Head: key.Head, ContribID: target.ContribID}}
	expiration := time.Now().Add(time.Hour)
	staged, err := graph.PrepareStoredEdgeContributionDelete(ctx, deleteKeys, stamp(4), expiration)
	if staged != nil {
		staged.Abort()
	}
	if staged != nil || !errors.Is(err, errStoredEdgeAddNeedsOwner) || graph.StorageError() != nil {
		t.Fatalf("clean stage borrowed a pending Add owner's header: %v/%v (fault %v)", staged, err, graph.StorageError())
	}
	outcomes, c2, err := graph.ApplyContributionDeletesCapturingRows(deleteKeys, stamp(4), expiration, false)
	if err != nil || len(outcomes) != 1 || !outcomes[0].Existed || c2 == nil {
		t.Fatalf("independent C2 = %v/%v/%v", outcomes, c2, err)
	}
	before := graph.AppliedTombstoneWitnesses()
	after, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return c2.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{})
	}, nil, before)
	if err != nil {
		t.Fatal(err)
	}
	if _, found, err := graph.ReadVertex(key.Tail); !errors.Is(err, ErrStoredVertexPutPreimage) || found || graph.StorageError() != nil {
		t.Fatalf("unacknowledged C2 claimed an applied endpoint: %t/%v (fault %v)", found, err, graph.StorageError())
	}
	if edit := graph.storage.pendingExistingEdgeAppends[key]; edit.retired != nil {
		t.Fatal("a physical cut substituted for the C2 acknowledgment")
	}
	if err := graph.StorageContributionEdgeFloorsPublished(before.Edge, after.Edge, c2); err != nil {
		t.Fatal(err)
	}
	if _, found, err := graph.ReadVertex(key.Tail); err != nil || !found {
		t.Fatalf("the acknowledged C2 lost the possibly unprojected endpoint: %t/%v", found, err)
	}
	addBefore := graph.AppliedTombstoneWitnesses()
	published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return graph.StoreRows(ctx, rows, snap, w, gen, keys)
	}, nil, addBefore)
	if err != nil || addBefore.Edge != published.Edge {
		t.Fatalf("original Add repair changed the C2 floor witness: %v", err)
	}
	graph.StoragePublished(keys)
	if err := graph.StorageEdgeWritePublished(addBefore.Edge, published.Edge, keys); err != nil {
		t.Fatal(err)
	}
	if len(graph.storage.pendingExistingEdgeAppends) != 0 || len(graph.storage.pendingEdgeTopology.edits) != 0 {
		t.Fatal("the repaired Add retained an acknowledged proof")
	}
	wantFloor := graphstore.Floor{HLC: stamp(1)}
	barrier := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: physical.Tail, Head: physical.Head}
	if _, found, err := rows.GetFloor(old.Snapshot, old.Generation, barrier); err != nil || found {
		t.Fatalf("older pin observed the C2 barrier: %t/%v", found, err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		if header, found, err := rows.GetEdge(view.Snapshot, view.Generation, physical); err != nil || !found || header.HLC != wantFloor.HLC {
			t.Fatalf("repaired header = %+v/%t/%v", header, found, err)
		}
		if floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, barrier); err != nil || !found || floor != wantFloor {
			t.Fatalf("repaired C2 barrier = %+v/%t/%v", floor, found, err)
		}
		if source, found, err := rows.GetSource(view.Snapshot, view.Generation, physical, added); err != nil || !found || !source.Equal(addedSource) {
			t.Fatalf("original Add Source = %+v/%t/%v", source, found, err)
		}
		if _, found, err := rows.GetSource(view.Snapshot, view.Generation, physical, target); err != nil || found {
			t.Fatalf("Add repair resurrected the C2 target = %t/%v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
