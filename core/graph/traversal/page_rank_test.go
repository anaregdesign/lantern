package traversal

import (
	"errors"
	"maps"
	"slices"
	"testing"
)

func TestPushPageRankAdmitsGrowingWorkspace(t *testing.T) {
	adjacency := map[string][]Edge[string]{
		"a": {{Head: "b", Weight: 1}, {Head: "c", Weight: 1}},
		"b": {{Head: "d", Weight: 1}, {Head: "e", Weight: 1}},
		"c": {{Head: "b", Weight: 1}},
	}
	budget := PPRWorkBudget{MaxPushes: 10, MaxTouchedEdges: 20}
	refusal := errors.New("forward-push workspace unavailable")
	for _, trial := range []string{"accepted", "retained state", "queue backing", "state limit"} {
		t.Run(trial, func(t *testing.T) {
			var admitted, visited []string
			var growth [][2]int
			read := func(key string, touch func(uint64) error) (Row[string], error) {
				visited = append(visited, key)
				edges := adjacency[key]
				if err := touch(uint64(len(edges))); err != nil {
					return Row[string]{}, err
				}
				return Row[string]{Degree: len(edges), Weight: float64(len(edges)), Edges: EdgesFromSlice(edges)}, nil
			}
			workspace := PageRankWorkspace[string]{
				ReserveState: func(key string) error {
					admitted = append(admitted, key)
					if trial == "retained state" && key == "d" {
						return refusal
					}
					return nil
				},
				ResizeQueue: func(oldSlots, newSlots int) error {
					growth = append(growth, [2]int{oldSlots, newSlots})
					if trial == "queue backing" && newSlots == 4 {
						return refusal
					}
					return nil
				},
			}
			limit := 5
			if trial == "state limit" {
				limit = 3
			}
			mass, err := PushPageRankWithWorkspace(t.Context(), "a", 0.5, 0.0625, budget, limit, read, workspace)
			switch trial {
			case "accepted":
				wantMass := map[string]float64{"a": 0.5, "b": 0.1875, "c": 0.125, "d": 0.03125, "e": 0.03125}
				if err != nil || !maps.Equal(mass, wantMass) || !slices.Equal(admitted, []string{"a", "b", "c", "d", "e"}) ||
					!slices.Equal(visited, []string{"a", "b", "c", "d", "e", "b", "d", "e"}) || !slices.Equal(growth, [][2]int{{0, 1}, {1, 2}, {2, 4}}) {
					t.Fatalf("mass %v, admitted %v, visit %v, growth %v, error %v", mass, admitted, visited, growth, err)
				}
			case "retained state", "queue backing":
				if !errors.Is(err, refusal) || mass != nil || !slices.Equal(visited, []string{"a", "b"}) {
					t.Fatalf("rejected workspace = %v/%v, visited %v", mass, err, visited)
				}
			case "state limit":
				if !errors.Is(err, ErrRetainedStateLimit) || mass != nil || !slices.Equal(admitted, []string{"a", "b", "c"}) {
					t.Fatalf("existing state limit = %v/%v, admitted %v", mass, err, admitted)
				}
			}
		})
	}
}
