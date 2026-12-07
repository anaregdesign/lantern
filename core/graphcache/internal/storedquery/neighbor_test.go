package storedquery

import (
	"context"
	"errors"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graph/traversal"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestStoredNeighborChargesActualWorkspace(t *testing.T) {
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
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for _, key := range []string{"seed", "head", "leaf"} {
			if err := rows.PutVertex(w, gen, key, graphstore.Vertex[string]{Value: key}); err != nil {
				return err
			}
		}
		for _, key := range []graphstore.EdgeKey[string]{{Tail: "seed", Head: "head"}, {Tail: "head", Head: "leaf"}} {
			if err := putTestResetEdge(rows, w, gen, key, graphstore.Edge{}, graphstore.Source{Weight: 2, Expiration: deadline}); err != nil {
				return err
			}
		}
		return rows.MarkSourceOrder(w, gen)
	}); err != nil {
		t.Fatal(err)
	}
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = view.Close() })
	initial := uint64(traversalGraphBytes + traversalVertexBytes + len("seed"))
	frontier := uint64(traversalKeySlotBytes)
	heap := uint64(neighborSelectionSlotBytes)
	row := uint64(traversalRowBytes + traversalEdgeBytes)
	head := uint64(len("head"))
	want := []uint64{
		initial, initial + frontier, initial + frontier + heap + head,
		initial + frontier + heap + head + row,
		initial + frontier + heap + head + row + traversalVertexBytes,
		initial + 2*frontier + heap + head + row + traversalVertexBytes,
		initial + 2*frontier + heap + 2*head + row + traversalVertexBytes,
		initial + 2*frontier + heap + 2*head + 2*row + traversalVertexBytes,
		initial + 2*frontier + heap + 2*head + 2*row + 2*traversalVertexBytes,
	}
	newReader := func() *Traversal[string] { return NewTraversal(rows, view, now, nil, traversal.PPRWorkBudget{}) }
	reader := newReader()
	var growth []uint64
	var resultBytes uint64
	reader.WithWorkspace(func(peak, retained uint64) error {
		if len(growth) == 0 || retained != growth[len(growth)-1] {
			growth = append(growth, retained)
			if (retained == want[2] || retained == want[6]) && peak <= retained {
				t.Errorf("selected Edge lost its live read scratch: peak=%d retained=%d", peak, retained)
			}
		}
		return nil
	}, func(bytes uint64) { resultBytes = bytes })
	walk, expirations, err := reader.Neighbor(ctx, "seed", "", 2, math.MaxInt, false)
	if err != nil || walk.Edges["seed"]["head"] != 2 || walk.Edges["head"]["leaf"] != 2 || !expirations["head"]["leaf"].Equal(deadline) {
		t.Fatalf("admitted walk = %v/%v/%v", walk, expirations, err)
	}
	if !slices.Equal(growth, want) || resultBytes != want[len(want)-1]-heap-2*frontier {
		t.Fatalf("BFS retained capacity = %v (result %d), want %v", growth, resultBytes, want)
	}
	failure := errors.New("workspace unavailable")
	for _, deny := range []uint64{want[2], want[3], want[5]} {
		reader = newReader()
		refusals := 0
		reader.WithWorkspace(func(_, retained uint64) error {
			if retained == deny {
				refusals++
				return failure
			}
			return nil
		}, func(uint64) { t.Error("refused walk retained partial output") })
		if walk, expires, err := reader.Neighbor(ctx, "seed", "", 2, math.MaxInt, false); walk != nil || expires != nil || !errors.Is(err, failure) || refusals != 1 {
			t.Fatalf("denied at retained size %d: %v/%v/%v, %d refusals", deny, walk, expires, err, refusals)
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	defer cancel()
	reader = newReader()
	calls := 0
	reader.WithWorkspace(func(_, _ uint64) error { calls++; cancel(); return nil }, func(uint64) { t.Error("canceled walk retained a result") })
	if walk, expires, err := reader.Neighbor(canceled, "seed", "", 2, math.MaxInt, false); walk != nil || expires != nil || !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("canceled walk: %v/%v/%v, %d calls", walk, expires, err, calls)
	}
}
