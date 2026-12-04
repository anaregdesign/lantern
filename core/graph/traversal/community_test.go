package traversal

import (
	"errors"
	"iter"
	"reflect"
	"slices"
	"testing"
)

func TestSweepCommunityConductance(t *testing.T) {
	touched := []string{"seed", "a", "b", "c"}
	mass := map[string]float64{"seed": 4, "a": 3, "b": 2, "c": 1}
	degree := map[string]float64{"seed": 1, "a": 1, "b": 1, "c": 1}
	for _, tc := range []struct {
		name    string
		volume  float64
		n, cap  int
		weights [4]float64
		want    []string
	}{
		{"equal", 20, 4, 0, [4]float64{2, 2, 2, 2}, touched},
		{"decreasing", 20, 4, 0, [4]float64{2}, touched},
		{"increasing to infinity", 4, 4, 0, [4]float64{1, 1, 1, 1}, touched},
		{"reversal ending in infinity", 4, 4, 0, [4]float64{1}, touched[:2]},
		{"tiny", 4, 2, 0, [4]float64{1}, touched[:2]},
		{"short sweep", 4, 4, 2, [4]float64{1}, touched[:2]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outgoing := func(key string) iter.Seq2[Edge[string], error] {
				return func(yield func(Edge[string], error) bool) {
					for i, member := range touched {
						if member == key && tc.weights[i] != 0 {
							yield(Edge[string]{Head: "outside", Weight: tc.weights[i]}, nil)
							return
						}
					}
				}
			}
			got, err := SweepCommunity("seed", tc.cap, touched[:tc.n], mass, degree, tc.volume, outgoing)
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("sweep = %v, %v, want %v", got, err, tc.want)
			}
		})
	}
}

func TestSweepCommunityAdmitsWorkspaceBeforeUsingIt(t *testing.T) {
	touched := []string{"seed", "p:z", "p:a", "p:b"}
	mass := map[string]float64{"seed": 2, "p:z": 1, "p:a": 1, "p:b": 1}
	degree := map[string]float64{"seed": 1, "p:z": 1, "p:a": 2, "p:b": 1}
	refused := errors.New("prefix workspace unavailable")
	calls := 0
	outgoing := func(string) iter.Seq2[Edge[string], error] {
		calls++
		return EdgesFromSlice[string](nil)
	}
	var admitted [][2]int
	reserve := func(order, prefix int) error {
		admitted = append(admitted, [2]int{order, prefix})
		return nil
	}
	selected, err := SweepCommunityWithWorkspace("seed", 2, touched, mass, degree, 6, outgoing, reserve)
	if err != nil || !slices.Equal(selected, []string{"seed", "p:a"}) || !slices.Equal(admitted, [][2]int{{5, 0}, {5, 2}}) || calls != 2 {
		t.Fatalf("degenerate sweep = %v/%v, admitted %v, adjacency calls %d", selected, err, admitted, calls)
	}
	calls = 0
	selected, err = SweepCommunityWithWorkspace("seed", 2, touched, mass, degree, 6, outgoing, func(_, prefix int) error {
		if prefix != 0 {
			return refused
		}
		return nil
	})
	if selected != nil || !errors.Is(err, refused) || calls != 0 {
		t.Fatalf("refused sweep used the prefix maps: %v/%v, adjacency calls %d", selected, err, calls)
	}
}
