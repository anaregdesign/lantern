// Package ranking implements result selection shared by RAM and stored queries.
package ranking

import (
	"cmp"
	"container/heap"
	"slices"
)

// DegreeDirection selects which incident edges count toward a vertex's degree
// in TopVerticesByDegree.
type DegreeDirection uint8

const (
	// DegreeOut counts edges leaving the vertex (the vertex as tail).
	DegreeOut DegreeDirection = iota
	// DegreeIn counts edges entering the vertex (the vertex as head).
	DegreeIn
	// DegreeBoth counts edges in either direction. A reciprocal pair
	// contributes to both endpoints independently, and a self-loop counts
	// twice for its vertex (once as out, once as in).
	DegreeBoth
)

// DegreeEntry is one ranked vertex in a TopVerticesByDegree result: the vertex
// key, its live edge count in the chosen direction (Degree), and the summed
// live edge weight in that direction (WeightedDegree).
type DegreeEntry[S comparable] struct {
	Key            S
	Degree         uint64
	WeightedDegree float64
}

// DegreeRanker keeps the weakest retained entry at the heap root. The same
// total order decides both membership at the limit and final result order.
type DegreeRanker[S comparable] struct {
	entries  []DegreeEntry[S]
	limit    int
	weighted bool
	keyBytes func(S) string
}

// NewDegreeRanker retains at most limit results. It uses keyBytes to break
// numeric ties in ascending byte order.
func NewDegreeRanker[S comparable](limit int, weighted bool, keyBytes func(S) string) DegreeRanker[S] {
	return DegreeRanker[S]{limit: limit, weighted: weighted, keyBytes: keyBytes}
}

func (r *DegreeRanker[S]) compare(a, b DegreeEntry[S]) int {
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
func (r *DegreeRanker[S]) Add(entry DegreeEntry[S]) {
	if len(r.entries) < r.limit {
		r.entries = append(r.entries, entry)
		if len(r.entries) == r.limit {
			heap.Init(r)
		}
	} else if len(r.entries) != 0 && r.compare(entry, r.entries[0]) < 0 {
		r.entries[0] = entry
		heap.Fix(r, 0)
	}
}

// Sorted returns the retained entries in ranked order.
func (r *DegreeRanker[S]) Sorted() []DegreeEntry[S] {
	slices.SortFunc(r.entries, r.compare)
	return r.entries
}

func (r *DegreeRanker[S]) Len() int           { return len(r.entries) }
func (r *DegreeRanker[S]) Less(i, j int) bool { return r.compare(r.entries[i], r.entries[j]) > 0 }
func (r *DegreeRanker[S]) Swap(i, j int)      { r.entries[i], r.entries[j] = r.entries[j], r.entries[i] }
func (r *DegreeRanker[S]) Push(x any)         { r.entries = append(r.entries, x.(DegreeEntry[S])) }
func (r *DegreeRanker[S]) Pop() any {
	last := r.entries[len(r.entries)-1]
	r.entries = r.entries[:len(r.entries)-1]
	return last
}
