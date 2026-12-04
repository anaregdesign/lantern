package ranking

import (
	"errors"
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

func TestDegreeRankingAdmitsGrowthWithoutChangingNumericOrder(t *testing.T) {
	ranker := NewDegreeRanker(2, true, func(key string) string { return key })
	refused := errors.New("degree ranking workspace unavailable")
	var grown [][2]int
	admit := func(_ graph.DegreeEntry[string], oldSlots, newSlots int) error {
		grown = append(grown, [2]int{oldSlots, newSlots})
		return nil
	}
	if err := ranker.AddAdmitted(graph.DegreeEntry[string]{Key: "b", WeightedDegree: math.NaN()}, admit); err != nil {
		t.Fatal(err)
	}
	if err := ranker.AddAdmitted(graph.DegreeEntry[string]{Key: "a", WeightedDegree: math.NaN()}, func(_ graph.DegreeEntry[string], oldSlots, newSlots int) error {
		if oldSlots != 1 || newSlots != 2 || len(ranker.entries) != 1 || cap(ranker.entries) != 1 {
			t.Fatalf("growth ran before admission: %v", ranker.entries)
		}
		return refused
	}); !errors.Is(err, refused) || len(ranker.entries) != 1 || cap(ranker.entries) != 1 {
		t.Fatalf("refused capacity changed the ranking: %v/%v", ranker.entries, err)
	}
	if err := ranker.AddAdmitted(graph.DegreeEntry[string]{Key: "a", WeightedDegree: math.NaN()}, admit); err != nil {
		t.Fatal(err)
	}
	if err := ranker.AddAdmitted(graph.DegreeEntry[string]{Key: "z", WeightedDegree: math.NaN()}, func(graph.DegreeEntry[string], int, int) error {
		t.Error("ranker admitted a candidate outside the lexical tie boundary")
		return refused
	}); err != nil {
		t.Fatal(err)
	}
	if err := ranker.AddAdmitted(graph.DegreeEntry[string]{Key: "c", WeightedDegree: math.Inf(1)}, func(evicted graph.DegreeEntry[string], oldSlots, newSlots int) error {
		if evicted.Key != "b" || oldSlots != 2 || newSlots != 2 {
			t.Fatalf("replacement %v, capacity %d/%d", evicted, oldSlots, newSlots)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ranked := ranker.Sorted()
	if !slices.Equal(grown, [][2]int{{0, 1}, {1, 2}}) || ranked[0].Key != "c" || ranked[1].Key != "a" {
		t.Fatalf("growth %v changed weighted and lexical order: %v", grown, ranked)
	}
}
