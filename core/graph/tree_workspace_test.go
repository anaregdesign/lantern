package graph

import (
	"context"
	"errors"
	"testing"
)

func TestTreeWorkspaceSpanningContraction(t *testing.T) {
	g := NewGraph[string, int]()
	g.PutEdge("r", "a", 5)
	g.PutEdge("r", "b", 6)
	g.PutEdge("a", "b", 1)
	g.PutEdge("b", "a", 2)
	g.PutEdge("b", "c", 2)
	g.PutEdge("r", "c", 10)
	var peak uint64
	workspace := NewTreeWorkspace(func(bytes uint64) error {
		peak = max(peak, bytes)
		return nil
	})
	tree, err := g.SpanningTreeWithWorkspace(t.Context(), "r", false, workspace)
	if err != nil {
		t.Fatal(err)
	}
	assertDirectedTree(t, tree, map[string]map[string]float32{"r": {"a": 5}, "a": {"b": 1}, "b": {"c": 2}})
	if peak <= workspace.ResultBytes() || workspace.scratchBytes() != 0 {
		t.Fatalf("contraction ownership = peak %d, result %d, scratch %d", peak, workspace.ResultBytes(), workspace.scratchBytes())
	}

	// Deny the first contracted edge after the exact cycle has been found.
	edges := []*directedArborescenceEdge{
		{from: 0, to: 1, cost: 5}, {from: 0, to: 2, cost: 6},
		{from: 1, to: 2, cost: 1}, {from: 2, to: 1, cost: 2},
	}
	refusal := errors.New("contraction workspace exhausted")
	calls := 0
	workspace = NewTreeWorkspace(func(uint64) error {
		calls++
		if calls == 3 {
			return refusal
		}
		return nil
	})
	if selected, err := minimumDirectedArborescence(t.Context(), 3, 0, edges, workspace); selected != nil || !errors.Is(err, refusal) {
		t.Fatalf("contraction continued after refusal: %v, %v", selected, err)
	}
}

func TestTreeWorkspaceShortestPathCancellation(t *testing.T) {
	g := NewGraph[string, int]()
	g.PutEdge("r", "a", 3)
	g.PutEdge("r", "b", 8)
	g.PutEdge("a", "b", 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	workspace := NewTreeWorkspace(func(uint64) error { return nil })
	tree, err := g.ShortestPathTreeWithWorkspace(ctx, "r", func(weight float32) float32 {
		if weight == 1 {
			cancel() // after the stale direct candidate was queued
		}
		return weight
	}, workspace)
	if tree != nil || !errors.Is(err, context.Canceled) || workspace.scratchBytes() != 0 {
		t.Fatalf("canceled heap work = %v, %v, scratch %d", tree, err, workspace.scratchBytes())
	}
	workspace = NewTreeWorkspace(func(uint64) error { return nil })
	tree, err = g.ShortestPathTreeWithWorkspace(t.Context(), "r", func(weight float32) float32 { return weight }, workspace)
	if err != nil {
		t.Fatal(err)
	}
	assertDirectedTree(t, tree, map[string]map[string]float32{"r": {"a": 3}, "a": {"b": 1}})
}
