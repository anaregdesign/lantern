package graphread

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graph"
)

type traversalFixture struct {
	TraversalView[string]
	result TraversalResult[string]
}

func (v traversalFixture) Community(context.Context, InfluenceQuery) (TraversalResult[string], error) {
	return v.result, nil
}

func TestTraversalResultUsesTheFinalCertifiedCut(t *testing.T) {
	first, final := graph.NewGraph[string, string](), graph.NewGraph[string, string]()
	first.Vertices["stale"] = "previous cut"
	final.Vertices["seed"] = "current cut"
	fault := errors.New("interrupted publication")
	for _, readErr := range []error{nil, fault} {
		borrow := func(_ context.Context, visit func(TraversalView[string]) error) error {
			if err := visit(traversalFixture{result: TraversalResult[string]{Graph: first}}); err != nil {
				return err
			}
			if err := visit(traversalFixture{result: TraversalResult[string]{Graph: final}}); err != nil {
				return err
			}
			return readErr
		}
		result, err := Traverse(t.Context(), borrow, func(ctx context.Context, view TraversalView[string]) (TraversalResult[string], error) {
			return view.Community(ctx, InfluenceQuery{Seed: "seed"})
		})
		if readErr != nil {
			if !errors.Is(err, fault) || result.Graph != nil {
				t.Fatalf("failed cut returned result %+v, %v", result, err)
			}
		} else if err != nil || result.Graph != final {
			t.Fatalf("successful cut returned result %+v, %v", result, err)
		}
	}
}

func TestTraversalReductionKeepsCommunityMembersAndDeadlines(t *testing.T) {
	initial := graph.NewGraph[string, string]()
	initial.Vertices["seed"] = "a"
	initial.Vertices["member"] = "b"
	deadline := time.Unix(100, 0)
	input := TraversalResult[string]{Graph: initial, Expirations: map[string]map[string]time.Time{
		"seed": {"member": deadline},
	}}
	reduce := func(_ context.Context, _ *graph.Graph[string, string], seed string, _ *graph.TreeWorkspace) (*graph.Graph[string, string], error) {
		reduced := graph.NewGraph[string, string]()
		reduced.Vertices[seed] = initial.Vertices[seed]
		return reduced, nil
	}
	workspace := graph.NewTreeWorkspace(func(uint64) error { return nil })
	result, err := input.Reduce(t.Context(), "seed", reduce, true, workspace)
	if err != nil || result.Graph.Vertices["member"] != "b" || len(result.Graph.Edges) != 0 || !result.Expirations["seed"]["member"].Equal(deadline) {
		t.Fatalf("reduced Community = %+v, %v", result, err)
	}
	if workspace.ResultBytes() == 0 {
		t.Fatal("the isolated member was retained without a charge")
	}
	refusal := errors.New("workspace exhausted")
	workspace = graph.NewTreeWorkspace(func(uint64) error { return refusal })
	if result, err := input.Reduce(t.Context(), "seed", reduce, true, workspace); !errors.Is(err, refusal) || result.Graph != nil {
		t.Fatalf("isolated member refusal returned a partial graph: %+v, %v", result, err)
	}
}
