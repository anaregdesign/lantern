package traversal

import (
	"iter"
	"reflect"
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
