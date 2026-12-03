package ranking

import (
	"math"
	"slices"
	"testing"

	"github.com/anaregdesign/lantern/core/graph"
)

func TestDegreeRankingNumericBoundaries(t *testing.T) {
	// Counts above 2^53 have distinct integer ranks even when they round to
	// the same float64. Recovered non-finite weights also have a stable order.
	candidates := []graph.DegreeEntry[string]{
		{Key: "b", Degree: 1<<53 + 1, WeightedDegree: math.NaN()},
		{Key: "c", Degree: 1 << 53, WeightedDegree: math.Inf(-1)},
		{Key: "a", Degree: 1 << 53, WeightedDegree: math.NaN()},
		{Key: "d", Degree: 0, WeightedDegree: math.Inf(1)},
	}
	for _, tc := range []struct {
		weighted bool
		want     []string
	}{{false, []string{"b", "a", "c"}}, {true, []string{"d", "c", "a"}}} {
		ranking := NewDegreeRanker(3, tc.weighted, func(key string) string { return key })
		for _, entry := range candidates {
			ranking.Add(entry)
		}
		var got []string
		for _, entry := range ranking.Sorted() {
			got = append(got, entry.Key)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("weighted=%t: keys = %v, want %v", tc.weighted, got, tc.want)
		}
	}
}
