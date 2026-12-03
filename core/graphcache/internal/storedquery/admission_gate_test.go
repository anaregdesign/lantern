package storedquery

import (
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graph/traversal"
	"github.com/anaregdesign/lantern/core/graphcache/internal/queryscope"
	"github.com/anaregdesign/lantern/core/graphcache/internal/ranking"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestStoredTraversalPinnedCutAndAdmission(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(100, 0)
	deadline := now.Add(time.Minute)
	const smallest, other, denied = "v:ä\x00x", "v:東京", "v:hidden"
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for _, key := range []string{"anchor", smallest, other, denied, "v:expired", "v:isolated"} {
			expiration := time.Time{}
			if key == "v:expired" {
				expiration = now
			}
			if err := rows.PutVertex(w, gen, key, graphstore.Vertex[string]{Value: key, Expiration: expiration}); err != nil {
				return err
			}
		}
		put := func(tail, head string, weight float32) error {
			return putTestResetEdge(rows, w, gen, graphstore.EdgeKey[string]{Tail: tail, Head: head}, graphstore.Edge{}, graphstore.Source{Weight: weight, Expiration: deadline})
		}
		return errors.Join(put("anchor", smallest, -2), put("anchor", other, -2),
			put("anchor", denied, -100), put("anchor", "v:expired", -100),
			put("anchor", "v:missing", -100), put(smallest, smallest, 3), put(other, smallest, -4),
			rows.MarkIncomingEdgeIndex(w, gen))
	}); err != nil {
		t.Fatal(err)
	}
	uncertified, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	reader := NewTraversal(rows, uncertified, now, nil, traversal.PPRWorkBudget{})
	unordered, _, unorderedErr := reader.Neighbor(ctx, "anchor", other, 1, 1, false)
	if err := uncertified.Close(); err != nil {
		t.Fatal(err)
	}
	if unordered != nil || !errors.Is(unorderedErr, graphstore.ErrInvalidRow) || reader.storageRows != 4 {
		t.Fatalf("uncertified traversal read Sources: graph=%v, error=%v, rows=%d", unordered, unorderedErr, reader.storageRows)
	}
	if err := rows.BuildSourceOrder(ctx, db); err != nil {
		t.Fatal(err)
	}
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer view.Close()
	admitted := []queryscope.KeyRange{{Lower: "anchor", Upper: "anchor\x00"}, {Lower: "v:expired", Upper: "v:expired\x00"},
		{Lower: "v:isolated", Upper: "w"}}
	scope, err := queryscope.NewView(admitted, admitted)
	if err != nil {
		t.Fatal(err)
	}

	stage, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Abort()
	if err := stage.Publish(ctx, func(_, _ uint64, _ *tarp.Snapshot) error { return nil }); err != nil {
		t.Fatal(err)
	}

	reader = NewTraversal(rows, view, now, scope, traversal.PPRWorkBudget{})
	g, expires, err := reader.Neighbor(ctx, "anchor", "v:", 2, 1, true)
	if err != nil {
		t.Fatal(err)
	}
	if w, ok := g.Edges["anchor"][smallest]; !ok || w != -2 || !expires["anchor"][smallest].Equal(deadline) {
		t.Fatalf("stable top-k from the old cut = %v, %v", g.Edges, expires)
	}
	if len(g.Vertices) != 2 || g.Vertices[smallest] != smallest || g.Edges[smallest][smallest] != 3 {
		t.Fatalf("result after the second hop = %+v", g)
	}

	reader = NewTraversal(rows, view, now, scope, traversal.PPRWorkBudget{})
	degrees, err := reader.Degree(ctx, "v:", 3, graph.DegreeOut, false)
	if err != nil || len(degrees) != 3 {
		t.Fatalf("degrees = %v, %v", degrees, err)
	}
	for _, d := range degrees {
		if d.Key == smallest {
			if d.Degree != 1 || d.WeightedDegree != 3 {
				t.Fatalf("OUT self-loop degree = %+v", d)
			}
		} else if d.Key == other {
			if d.Degree != 1 || d.WeightedDegree != -4 {
				t.Fatalf("OUT negative degree = %+v", d)
			}
		} else if d.Degree != 0 || d.WeightedDegree != 0 {
			t.Fatalf("isolated degree = %+v", d)
		}
	}
	reader = NewTraversal(rows, view, now, scope, traversal.PPRWorkBudget{})
	in, err := reader.Degree(ctx, smallest, 1, graph.DegreeIn, true)
	if err != nil || len(in) != 1 || in[0].Degree != 3 || in[0].WeightedDegree != -3 {
		t.Fatalf("IN degree = %v, %v", in, err)
	}
	reader = NewTraversal(rows, view, now, scope, traversal.PPRWorkBudget{})
	both, err := reader.Degree(ctx, smallest, 1, graph.DegreeBoth, false)
	if err != nil || len(both) != 1 || both[0].Degree != 4 || both[0].WeightedDegree != 0 {
		t.Fatalf("BOTH degree (self-loop contributes twice) = %v, %v", both, err)
	}

	// One row each for the seed, adjacency key, other endpoint metadata,
	// Edge header, reset source and returned neighbor.
	reader = NewTraversal(rows, view, now, scope, traversal.PPRWorkBudget{MaxTouchedEdges: 6})
	if g, _, err := reader.Neighbor(ctx, "anchor", other, 1, 1, false); err != nil || g.Edges["anchor"][other] != -2 {
		t.Fatalf("one reset Edge at the row budget = %v, %v", g, err)
	}

	for _, tc := range []struct {
		budget   traversal.PPRWorkBudget
		resource storedTraversalLimit
		limit    int
	}{
		{traversal.PPRWorkBudget{MaxTouchedEdges: 5}, storedTraversalRows, 5},
		{traversal.PPRWorkBudget{MaxTouchedEdges: 6, MaxPushes: 1}, storedTraversalVertices, 1},
	} {
		reader = NewTraversal(rows, view, now, scope, tc.budget)
		g, _, err := reader.Neighbor(ctx, "anchor", other, 1, 1, false)
		var exhaustion *storedTraversalBudgetError
		if g != nil || !errors.Is(err, ErrStoredTraversalBudgetExceeded) || !errors.As(err, &exhaustion) ||
			exhaustion.resource != tc.resource || exhaustion.limit != tc.limit || reader.storageRows != 5 {
			t.Fatalf("budget exhaustion = %v, %v, after %d rows", g, err, reader.storageRows)
		}
	}
	fresh, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	reader = NewTraversal(rows, fresh, now, scope, traversal.PPRWorkBudget{})
	if err := reader.PrepareWeighting(ranking.WeightingBM25); !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("fresh generation without topology stats = %v", err)
	}
	if got, err := reader.Degree(ctx, "v:", 1, graph.DegreeIn, false); got != nil || !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("fresh generation without incoming projection = %v, %v", got, err)
	}
	if g, _, err := reader.Neighbor(ctx, "anchor", "v:", 1, 1, false); err != nil || len(g.Vertices) != 0 {
		t.Fatalf("new generation = %v, %v", g, err)
	}
}
