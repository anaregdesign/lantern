// Package ranking implements result selection shared by RAM and stored queries.
package ranking

import (
	"cmp"
	"container/heap"
	"slices"

	"github.com/anaregdesign/lantern/core/graph"
)

// DegreeRanker keeps the weakest retained entry at the heap root. The same
// total order decides both membership at the limit and final result order.
type DegreeRanker[S comparable] struct {
	entries  []graph.DegreeEntry[S]
	limit    int
	weighted bool
	keyBytes func(S) string
}

// NewDegreeRanker retains at most limit results. It uses keyBytes to break
// numeric ties in ascending byte order.
func NewDegreeRanker[S comparable](limit int, weighted bool, keyBytes func(S) string) DegreeRanker[S] {
	return DegreeRanker[S]{limit: limit, weighted: weighted, keyBytes: keyBytes}
}

func (r *DegreeRanker[S]) compare(a, b graph.DegreeEntry[S]) int {
	var metric int
	if r.weighted {
		metric = cmp.Compare(b.WeightedDegree, a.WeightedDegree)
	} else {
		metric = cmp.Compare(b.Degree, a.Degree)
	}
	if metric != 0 {
		return metric
	}
	return cmp.Compare(r.keyBytes(a.Key), r.keyBytes(b.Key))
}

// Add considers an entry for the bounded result.
func (r *DegreeRanker[S]) Add(entry graph.DegreeEntry[S]) {
	_ = r.AddAdmitted(entry, nil)
}

// AddAdmitted checks admission before retaining an accepted entry. The
// callback sees an evicted entry only for replacements and counts both
// backing sizes when the heap grows. Refusal leaves the ranking unchanged.
func (r *DegreeRanker[S]) AddAdmitted(entry graph.DegreeEntry[S], admit func(evicted graph.DegreeEntry[S], oldSlots, newSlots int) error) error {
	if len(r.entries) < r.limit {
		if admit != nil {
			oldSlots, newSlots := cap(r.entries), cap(r.entries)
			if len(r.entries) == oldSlots {
				newSlots = oldSlots + max(1, min(oldSlots, r.limit-oldSlots))
			}
			if err := admit(graph.DegreeEntry[S]{}, oldSlots, newSlots); err != nil {
				return err
			}
			if newSlots != oldSlots {
				entries := make([]graph.DegreeEntry[S], len(r.entries), newSlots)
				copy(entries, r.entries)
				r.entries = entries
			}
		}
		r.entries = append(r.entries, entry)
		if len(r.entries) == r.limit {
			heap.Init(r)
		}
	} else if len(r.entries) != 0 && r.compare(entry, r.entries[0]) < 0 {
		if admit != nil {
			slots := cap(r.entries)
			if err := admit(r.entries[0], slots, slots); err != nil {
				return err
			}
		}
		r.entries[0] = entry
		heap.Fix(r, 0)
	}
	return nil
}

// Sorted returns the retained entries in ranked order.
func (r *DegreeRanker[S]) Sorted() []graph.DegreeEntry[S] {
	slices.SortFunc(r.entries, r.compare)
	return r.entries
}

func (r *DegreeRanker[S]) Len() int           { return len(r.entries) }
func (r *DegreeRanker[S]) Less(i, j int) bool { return r.compare(r.entries[i], r.entries[j]) > 0 }
func (r *DegreeRanker[S]) Swap(i, j int)      { r.entries[i], r.entries[j] = r.entries[j], r.entries[i] }
func (r *DegreeRanker[S]) Push(x any)         { r.entries = append(r.entries, x.(graph.DegreeEntry[S])) }
func (r *DegreeRanker[S]) Pop() any {
	last := r.entries[len(r.entries)-1]
	r.entries = r.entries[:len(r.entries)-1]
	return last
}
