package graphcache

import (
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestStoredEdgeMutationsRequireMatchingSelectedProjection(t *testing.T) {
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
	key := EdgeKey[string]{Tail: "a", Head: "b"}
	physical := graphstore.EdgeKey[string](key)
	first, second := ContribID{1}, ContribID{2}
	write := func(g uint64, w graphstore.Writer) error {
		if err := rows.PutEdge(w, g, physical, graphstore.Edge{}); err != nil {
			return err
		}
		if err := rows.ReplaceSource(w, g, physical, graphstore.SourceID{ContribID: first}, nil, &graphstore.Source{
			HLC: hlc.Timestamp{WallNs: 1}, Weight: 7,
		}); err != nil {
			return err
		}
		if err := rows.ReplaceSource(w, g, physical, graphstore.SourceID{ContribID: second}, nil, &graphstore.Source{
			HLC: hlc.Timestamp{WallNs: 2}, Weight: -7,
		}); err != nil {
			return err
		}
		return errors.Join(rows.MarkIncomingEdgeIndex(w, g), rows.MarkSourceOrder(w, g))
	}
	if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error { return write(g, w) }); err != nil {
		t.Fatal(err)
	}
	hidden, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer hidden.Abort()
	if err := hidden.Apply(write); err != nil {
		t.Fatal(err)
	}
	if err := hidden.BuildTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(100, 0)
	stamp := hlc.Timestamp{WallNs: 3}
	tests := []struct {
		name string
		plan func(*GraphCache[string, string]) error
	}{
		{name: "Add", plan: func(graph *GraphCache[string, string]) error {
			tx, err := graph.TryStoredEdgeAppend(ctx, []EdgeItem[string]{{
				Tail: key.Tail, Head: key.Head, Weight: 3, ContribID: ContribID{3}, NoEndpointCreation: true,
			}}, stamp, nil)
			if tx != nil {
				tx.Abort()
			}
			return err
		}},
		{name: "EdgeDelete", plan: func(graph *GraphCache[string, string]) error {
			tx, err := graph.PrepareStoredEdgeDelete(ctx, []EdgeKey[string]{key}, stamp, now.Add(time.Hour), true)
			if tx != nil {
				tx.Abort()
			}
			return err
		}},
		{name: "ContributionDelete", plan: func(graph *GraphCache[string, string]) error {
			tx, err := graph.PrepareStoredEdgeContributionDelete(ctx, []EdgeContributionKey[string]{{
				Tail: key.Tail, Head: key.Head, ContribID: first,
			}}, stamp, now.Add(time.Hour))
			if tx != nil {
				tx.Abort()
			}
			return err
		}},
	}
	active, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := active.Close(); err != nil {
			t.Error(err)
		}
	}()
	newGraph := func() *GraphCache[string, string] {
		graph := NewGraphCacheWithStaging[string, string](time.Hour)
		graph.applicationClock = func() time.Time { return now }
		graph.RetainDanglingEdgeHistory()
		return graph
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			graph := newGraph()
			if err := graph.RestoreStagedStorage(ctx, rows, hidden, now); err != nil {
				t.Fatal(err)
			}
			before := graph.edges.bucket(key.Tail, key.Head)
			if before == nil || before.fold.Count != 2 || before.fold.Weight != 0 {
				t.Fatalf("candidate missing retained zero-sum bucket: %+v", before)
			}
			// The selected graph has byte-identical header and Sources. These
			// bytes do not authorize mutation of the unselected projection.
			if err := test.plan(graph); !errors.Is(err, graphstore.ErrGenerationChanged) {
				t.Fatalf("stored Edge mutation used the wrong graph cut: %v", err)
			}
			if err := graph.StorageError(); !errors.Is(err, graphstore.ErrGenerationChanged) {
				t.Fatalf("wrong graph cut did not fence the candidate: %v", err)
			}
			serving := newGraph()
			if err := serving.RestoreStorage(ctx, rows, active); err != nil {
				t.Fatal(err)
			}
			if err := test.plan(serving); err != nil {
				t.Fatalf("selected zero-sum Edge failed planning: %v", err)
			}
			if bucket, _, _ := serving.edges.delete(key.Tail, key.Head); bucket == nil {
				t.Fatal("failed to simulate a missing complete-projection descriptor")
			}
			if err := test.plan(serving); !errors.Is(err, graphstore.ErrInvalidRow) {
				t.Fatalf("missing descriptor in a complete projection matched a committed Edge: %v", err)
			}
			if _, present, err := rows.GetEdge(active.Snapshot, active.Generation, physical); err != nil || !present {
				t.Fatalf("retained zero-sum Edge missing from old pin: %t/%v", present, err)
			}
		})
	}
	t.Run("PendingTerminalOwner", func(t *testing.T) {
		graph := newGraph()
		if err := graph.RestoreStorage(ctx, rows, active); err != nil {
			t.Fatal(err)
		}
		owner, err := graph.TryApplyStoredTerminalEdgePut(ctx, EdgeItem[string]{
			Tail: key.Tail, Head: key.Head, NoEndpointCreation: true, CausalBarrier: true,
		}, hlc.Timestamp{WallNs: 2})
		if owner == nil || err != nil {
			t.Fatalf("failed to establish exact terminal owner: %v", err)
		}
		for _, test := range tests[1:] {
			if err := test.plan(graph); !errors.Is(err, errStoredEdgeAddNeedsOwner) {
				t.Fatalf("%s did not defer for the original owner: %v", test.name, err)
			}
			if err := graph.StorageError(); err != nil {
				t.Fatalf("%s fenced the original owner: %v", test.name, err)
			}
		}
		if err := db.UpdateRows(ctx, func(g uint64, snapshot *tarp.Snapshot, w graphstore.Writer) error {
			return owner.StoreRows(ctx, rows, snapshot, w, g, StorageKeys[string]{Edges: []EdgeKey[string]{key}})
		}); err != nil {
			t.Fatal(err)
		}
		owner.StoragePublished()
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			return rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, physical)
		}); err != nil {
			t.Fatal(err)
		}
		if _, present, err := rows.GetEdge(active.Snapshot, active.Generation, physical); err != nil || !present {
			t.Fatalf("original Edge disappeared from old pin: %t/%v", present, err)
		}
	})
}
