package storedquery

import (
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graph/traversal"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestStoredCommunityAdmitsSweepAndInducedTopology(t *testing.T) {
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
	now := time.Now().UTC()
	deadline := now.Add(time.Hour)
	const seed, smallest, other = "seed", "p:a", "p:b"
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for _, key := range []string{seed, smallest, other} {
			if err := rows.PutVertex(w, gen, key, graphstore.Vertex[string]{Value: key}); err != nil {
				return err
			}
		}
		for _, key := range []graphstore.EdgeKey[string]{{Tail: seed, Head: smallest}, {Tail: seed, Head: other},
			{Tail: smallest, Head: seed}, {Tail: other, Head: seed}} {
			if err := putTestResetEdge(rows, w, gen, key, graphstore.Edge{}, graphstore.Source{Weight: 2, Expiration: deadline}); err != nil {
				return err
			}
		}
		return errors.Join(rows.MarkSourceOrder(w, gen), rows.MarkIncomingEdgeIndex(w, gen))
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = view.Close() })
	newReader := func() *Traversal[string] { return NewTraversal(rows, view, now, nil, traversal.PPRWorkBudget{}) }
	reader := newReader()
	keysBytes := uint64(len(seed) + len(smallest))
	wantResult := traversalGraphBytes + 2*(traversalVertexBytes+traversalRowBytes+traversalEdgeBytes) + 2*keysBytes
	var growth [][2]uint64
	var resultBytes uint64
	reader.WithWorkspace(func(peak, retained uint64) error {
		if len(growth) == 0 || growth[len(growth)-1][1] != retained {
			growth = append(growth, [2]uint64{peak, retained})
		}
		return nil
	}, func(bytes uint64) { resultBytes = bytes })
	got, expires, err := reader.Community(ctx, seed, "p:", 2, 0.5, 0.01)
	if err != nil || len(got.Vertices) != 2 || got.Vertices[smallest] != smallest ||
		got.Edges[seed][smallest] != 2 || got.Edges[smallest][seed] != 2 || !expires[smallest][seed].Equal(deadline) {
		t.Fatalf("admitted community = %v/%v/%v", got, expires, err)
	}
	if len(growth) < 5 || resultBytes != wantResult || growth[len(growth)-1][1] != wantResult+2*traversalKeySlotBytes {
		t.Fatalf("community capacity = %v, retained result = %d, want %d", growth, resultBytes, wantResult)
	}
	transition := growth[len(growth)-4]
	if transition[1] != keysBytes+2*traversalKeySlotBytes || transition[0] <= transition[1] {
		t.Fatalf("community kept sweep workspace into result hydration: %v", growth)
	}
	refused := errors.New("community capacity refused")
	for _, deny := range []uint64{growth[len(growth)-5][1], growth[len(growth)-1][1]} {
		reader = newReader()
		refusals := 0
		reader.WithWorkspace(func(_, retained uint64) error {
			if retained == deny {
				refusals++
				return refused
			}
			return nil
		}, func(uint64) { t.Error("refused community retained a partial graph") })
		if result, deadlines, err := reader.Community(ctx, seed, "p:", 2, 0.5, 0.01); result != nil || deadlines != nil || !errors.Is(err, refused) || refusals != 1 {
			t.Fatalf("rejection at retained size %d: %v/%v/%v, refusals %d", deny, result, deadlines, err, refusals)
		}
	}
}
