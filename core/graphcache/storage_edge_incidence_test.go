package graphcache

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestFloorFreeEdgeTopologyFollowsOriginalWALOwner(t *testing.T) {
	ctx := t.Context()
	removed := EdgeKey[string]{Tail: "a", Head: "c"}
	inserted := EdgeKey[string]{Tail: "a", Head: "a"}
	stamp := hlc.Timestamp{WallNs: 1}
	graph, db, rows := newStoredEdgeReadTestGraph(t, time.Time{}, func(rows *graphstore.Rows[string, string], gen uint64, w graphstore.Writer, _ graphstore.EdgeKey[string]) error {
		return errors.Join(
			rows.PutVertex(w, gen, removed.Head, graphstore.Vertex[string]{Value: removed.Head}),
			putTestResetEdge(rows, w, gen, graphstore.EdgeKey[string](removed), graphstore.Edge{HLC: stamp}, graphstore.Source{HLC: stamp, Weight: 1}),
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
	t.Cleanup(func() {
		if err := old.Close(); err != nil {
			t.Error(err)
		}
	})

	// Accept the independent insertion first. Both owners share a tail and
	// leave D3/D4 unchanged. Duplicate Deletes still retire one membership.
	outcomes, add, err := graph.AddEdgesCapturingStorageEffects(ctx, []EdgeItem[string]{
		{Tail: inserted.Tail, Head: inserted.Head, NoEndpointCreation: true, ContribID: ContribID{1}, Weight: 2},
	}, hlc.Timestamp{WallNs: 2}, &WriteAdmission{RequireLiveEndpoints: true})
	if err != nil || len(outcomes) != 1 || !outcomes[0].Accepted {
		t.Fatalf("accept floor-free Add: %v/%v", outcomes, err)
	}
	deleted, remove, err := graph.DeleteEdgesCapturingRemovals(ctx, []EdgeKey[string]{removed, removed}, hlc.Timestamp{WallNs: 3}, time.Time{}, true)
	if err != nil || len(deleted) != 2 || !deleted[0].Existed || deleted[1].Existed {
		t.Fatalf("accept repeated floor-free Delete: %v/%v", deleted, err)
	}
	journal := &graph.storage.pendingEdgeTopology
	if len(graph.storage.pendingEdgeFloors) != 0 || len(journal.edits) != 2 || len(journal.byEndpoint["a"]) != 2 || len(journal.byEndpoint["c"]) != 1 {
		t.Fatalf("expected two structural owners and no floor edits: %+v", journal)
	}
	if _, _, err := graph.DeleteEdgesCapturingRemovals(ctx, []EdgeKey[string]{inserted}, hlc.Timestamp{WallNs: 4}, time.Time{}, true); !errors.Is(err, errStoredEdgeAddNeedsOwner) {
		t.Fatalf("another ordinary owner crossed the accepted insertion: %v", err)
	}
	if reset, err := graph.TryApplyStoredTerminalEdgePut(ctx, EdgeItem[string]{Tail: inserted.Tail, Head: inserted.Head, CausalBarrier: true}, hlc.Timestamp{WallNs: 4}); err != nil || reset != nil {
		t.Fatalf("a scoped Reset crossed the accepted insertion: %v/%v", reset, err)
	}
	if outcome, owner, err := graph.ApplyContributionDeletesCapturingRows([]EdgeContributionKey[string]{
		{Tail: inserted.Tail, Head: inserted.Head, ContribID: ContribID{1}},
	}, hlc.Timestamp{WallNs: 4}, time.Now().Add(time.Hour), false); !errors.Is(err, errStoredEdgeAddNeedsOwner) || outcome != nil || owner != nil {
		t.Fatalf("a point Delete crossed the accepted insertion: %v/%v/%v", outcome, owner, err)
	}
	if graph.StorageError() != nil || journal.edits[inserted].owner != add.Floors.floorOwner {
		t.Fatal("an overlapping request changed the original topology owner")
	}
	if !graph.vertices.Detach("a") {
		t.Fatal("expected the compatibility Vertex slot before omission")
	}
	checkApplied := func() {
		t.Helper()
		if got, found, err := graph.ReadVertex("a"); err != nil || !found || got != "" {
			t.Fatalf("Vertex read on the applied topology = %q/%t/%v", got, found, err)
		}
	}
	checkApplied()

	insertKeys := StorageKeys[string]{Edges: []EdgeKey[string]{inserted}, EdgeRemovals: add.Floors, SkipImplicitVertices: true}
	removeKeys := StorageKeys[string]{Edges: []EdgeKey[string]{removed, removed}, EdgeRemovals: remove, SkipImplicitVertices: true}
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
		if published.Edge != expected.Edge {
			t.Fatal("a floor-free operation advanced the Edge floor witness")
		}
		// The physical rows already include this transition even though
		// the acknowledgment has not released the original claim.
		checkApplied()
		return graph.StorageEdgeWritePublished(expected.Edge, published.Edge, keys)
	}
	wrong := removeKeys
	wrong.EdgeRemovals.floorOwner = add.Floors.floorOwner
	if err := write(wrong, nil); !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("wrong owner could stage topology repair: %v", err)
	}
	refused := errors.New("definite WAL refusal")
	if err := write(removeKeys, refused); !errors.Is(err, refused) || len(journal.edits) != 2 {
		t.Fatalf("refusal changed topology ownership: %v, %+v", err, journal)
	}
	if err := write(removeKeys, nil); err != nil {
		t.Fatal(err)
	}
	if len(journal.edits) != 1 || journal.edits[inserted].owner != add.Floors.floorOwner || len(journal.byEndpoint["c"]) != 0 {
		t.Fatalf("the Delete released a different owner: %+v", journal)
	}
	if err := write(insertKeys, nil); err != nil {
		t.Fatal(err)
	}
	if journal.edits != nil || journal.byEndpoint != nil {
		t.Fatalf("repaired topology did not release its journal: %+v", journal)
	}
	if oldDegree, err := rows.GetTopologyDegree(old.Snapshot, old.Generation, "a"); err != nil || oldDegree != (graphstore.TopologyDegree{Out: 2}) {
		t.Fatalf("older pin degree = %+v/%v", oldDegree, err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		degree, err := rows.GetTopologyDegree(view.Snapshot, view.Generation, "a")
		if err != nil || degree != (graphstore.TopologyDegree{Out: 2, In: 1}) {
			t.Fatalf("selected degree = %+v/%v", degree, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestReceiptTopologyFollowsOriginalStructuralAddWALOwner(t *testing.T) {
	ctx := t.Context()
	_, db, rows := newStoredEdgeReadTestGraph(t, time.Time{}, func(rows *graphstore.Rows[string, string], gen uint64, w graphstore.Writer, _ graphstore.EdgeKey[string]) error {
		return errors.Join(
			rows.PutVertex(w, gen, "c", graphstore.Vertex[string]{Value: "independent tail"}),
			rows.PutVertex(w, gen, "d", graphstore.Vertex[string]{Value: "independent head"}),
		)
	})
	graph := recoverTestReceiptTopology(t, db, rows, time.Now)
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := old.Close(); err != nil {
			t.Error(err)
		}
	})
	accept := func(key EdgeKey[string], id byte) StorageKeys[string] {
		t.Helper()
		outcomes, add, err := graph.AddEdgesCapturingStorageEffectsOnCheckedCut(ctx, []EdgeItem[string]{{
			Tail: key.Tail, Head: key.Head, NoEndpointCreation: true, ContribID: ContribID{id}, Weight: 2,
		}}, hlc.Timestamp{WallNs: int64(id) + 1}, &WriteAdmission{RequireLiveEndpoints: true}, nil)
		if err != nil || len(outcomes) != 1 || !outcomes[0].Accepted {
			t.Fatalf("accept structural Add %v: %v/%v", key, outcomes, err)
		}
		return StorageKeys[string]{Edges: []EdgeKey[string]{key}, EdgeRemovals: add.Floors, SkipImplicitVertices: true}
	}
	a, b := EdgeKey[string]{Tail: "a", Head: "a"}, EdgeKey[string]{Tail: "c", Head: "d"}
	first, second := accept(a, 1), accept(b, 2)
	journal := &graph.storage.pendingEdgeTopology
	if len(journal.byEndpoint["a"]) != 1 || len(journal.byEndpoint["c"]) != 1 || len(graph.storage.pendingEdgeFloors) != 0 {
		t.Fatal("floor-free Receipt owners did not preserve their structural incidence")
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
		if published != expected {
			t.Fatal("a floor-free Add advanced a tombstone witness")
		}
		return graph.StorageEdgeWritePublished(expected.Edge, published.Edge, keys)
	}
	refusal := errors.New("definite original structural WAL refusal")
	if err := write(first, refusal); !errors.Is(err, refusal) || len(journal.edits) != 2 {
		t.Fatalf("refusal changed Receipt topology ownership: %v", err)
	}
	if err := write(second, nil); err != nil {
		t.Fatal(err)
	}
	if len(journal.edits) != 1 || journal.edits[a].owner != first.EdgeRemovals.floorOwner {
		t.Fatal("acknowledging the disjoint Add released a different original owner")
	}
	if err := write(first, nil); err != nil {
		t.Fatal(err)
	}
	if journal.edits != nil || journal.byEndpoint != nil || graph.edges.count() != 0 || graph.EdgeCount() != 3 {
		t.Fatalf("published original owners left %d resident Edges of %d and %d pending incidence edits",
			graph.edges.count(), graph.EdgeCount(), len(journal.edits))
	}
	if degree, err := rows.GetTopologyDegree(old.Snapshot, old.Generation, "a"); err != nil || degree != (graphstore.TopologyDegree{Out: 1}) {
		t.Fatalf("old Receipt pin degree = %+v/%v", degree, err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		degree, err := rows.GetTopologyDegree(view.Snapshot, view.Generation, "a")
		if err != nil || degree != (graphstore.TopologyDegree{Out: 2, In: 1}) {
			t.Fatalf("selected Receipt degree = %+v/%v", degree, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestEndpointIncidenceValidatesRemovalsAgainstCommittedDegree(t *testing.T) {
	for _, tc := range []struct {
		name                            string
		degree, removed, inserted, want uint64
		invalid                         bool
	}{
		{name: "addition cannot fund removal", removed: 1, inserted: 1, invalid: true},
		{name: "removal frees space for addition", degree: math.MaxUint64, removed: 1, inserted: 1, want: math.MaxUint64},
		{name: "overflow after removals", degree: math.MaxUint64, removed: 1, inserted: 2, invalid: true},
		{name: "independent exact delta", degree: 7, removed: 3, inserted: 2, want: 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := applyEndpointIncidence(tc.degree, tc.removed, tc.inserted)
			if tc.invalid {
				if !errors.Is(err, graphstore.ErrInvalidRow) {
					t.Fatalf("invalid degree change = %d/%v", got, err)
				}
			} else if got != tc.want || err != nil {
				t.Fatalf("degree change = %d/%v, want %d", got, err, tc.want)
			}
		})
	}
}
