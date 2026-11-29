package graphcache

import (
	"cmp"
	"container/heap"
	"context"
	"slices"
	"time"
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

// TopVerticesByDegree ranks the live vertices whose projected key starts with
// prefix by their degree in the requested direction and returns the top k in
// descending order of the ranking metric (WeightedDegree when weighted is
// true, else Degree). It answers the cold-start "which vertices under this
// namespace are most connected?" question without shipping the subgraph to the
// client (#900).
//
// Live-visibility (#750): only live vertices are candidates, and an edge counts
// only when BOTH endpoints are live and the edge has not fully decayed to zero.
//
// All directions observe one graph cut and TTL sample. OUT visits only candidate
// tails. IN/BOTH scans the edge table once because RAM has no reverse index.
// Accumulation uses O(candidates) memory and top-k selection uses a size-k
// heap after releasing the cut. k <= 0 returns nil. Zero-degree candidates
// remain eligible. Ties, including at the k-th boundary, are
// resolved in ascending order of the original key bytes. NaN weighted degrees
// follow numeric weights.
//
// The prefix index must be enabled (EnablePrefixIndex); otherwise the method
// returns nil.
func (c *GraphCache[S, T]) TopVerticesByDegree(prefix string, k int, dir DegreeDirection, weighted bool) []DegreeEntry[S] {
	return c.TopVerticesByDegreeContext(context.Background(), prefix, k, dir, weighted)
}

// TopVerticesByDegreeContext ranks the authorized induced graph only.
func (c *GraphCache[S, T]) TopVerticesByDegreeContext(ctx context.Context, prefix string, k int, dir DegreeDirection, weighted bool) []DegreeEntry[S] {
	view := queryViewFromContext(ctx)
	if k <= 0 {
		return nil
	}

	// A value-typed accumulator carries both metrics (the DegreeEntry result
	// always reports Degree and WeightedDegree regardless of the ranking axis),
	// while avoiding the per-candidate pointer allocation of a map[S]*degreeAcc.
	type degreeAcc struct {
		count  uint64
		weight float64
	}
	accum := make(map[S]degreeAcc)

	countOut := dir == DegreeOut || dir == DegreeBoth
	countIn := dir == DegreeIn || dir == DegreeBoth

	c.lockGraphRead()
	keys := c.prefixKeys
	if keys == nil {
		c.unlockGraphRead()
		return nil
	}

	now := time.Now()
	// 1. Enumerate the live vertices under prefix as ranking candidates.
	c.walkVertexPrefix(ctx, prefix, "", true, false, false, func(projected string) bool {
		if key := keys.decode(projected); c.vertices.HasAt(key, now) {
			if _, seen := accum[key]; !seen {
				accum[key] = degreeAcc{}
			}
		}
		return true
	})
	if len(accum) == 0 {
		c.unlockGraphRead()
		return nil
	}

	// 2. Accumulate live degree per candidate.
	if dir == DegreeOut {
		// OUT-only walks just the candidates' out-edges (O(sum of candidate
		// out-degrees)) — cheap and already scoped — so it stays under the read
		// lock and snapshots the weights in place.
		for tail := range accum {
			if ctx.Err() != nil {
				break
			}
			heads, ok := c.edges.headsOf(tail)
			if !ok {
				continue
			}
			a := accum[tail]
			for headID, w := range heads {
				head, ok := c.edges.resolveID(headID)
				if !ok || !c.vertices.HasAt(head, now) || !c.queryEdgeVisible(view, tail, head) {
					continue
				}
				sum, _, nonZero := w.snapshotAt(now)
				if !nonZero {
					continue
				}
				a.count++
				a.weight += float64(sum)
			}
			accum[tail] = a
		}
	} else {
		c.edges.rangeBuckets(func(tail, head S, w *weight) bool {
			if ctx.Err() != nil {
				return false
			}
			a, tailIn := accum[tail]
			_, headIn := accum[head]
			includeOut, includeIn := countOut && tailIn, countIn && headIn
			if !includeOut && !includeIn || !c.queryEdgeVisible(view, tail, head) ||
				!c.vertices.HasAt(tail, now) || !c.vertices.HasAt(head, now) {
				return true
			}
			sum, _, nonZero := w.snapshotAt(now)
			if !nonZero {
				return true
			}
			if includeOut {
				a.count++
				a.weight += float64(sum)
				accum[tail] = a
			}
			if includeIn {
				// A self-loop adds to the same accumulator twice.
				a := accum[head]
				a.count++
				a.weight += float64(sum)
				accum[head] = a
			}
			return true
		})
	}
	c.unlockGraphRead()
	if ctx.Err() != nil {
		return nil
	}

	// 3. Rank the detached counts and weights after releasing the read cut.
	ranking := degreeRanking[S]{limit: k, weighted: weighted, keyBytes: keys.encode}
	for key, a := range accum {
		ranking.add(DegreeEntry[S]{Key: key, Degree: a.count, WeightedDegree: a.weight})
	}
	return ranking.sorted()
}

// degreeRanking keeps the weakest retained entry at the heap root. The same
// total order decides both membership at the limit and final result order.
type degreeRanking[S comparable] struct {
	entries  []DegreeEntry[S]
	limit    int
	weighted bool
	keyBytes func(S) string
}

func (r *degreeRanking[S]) compare(a, b DegreeEntry[S]) int {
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

func (r *degreeRanking[S]) add(entry DegreeEntry[S]) {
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

func (r *degreeRanking[S]) sorted() []DegreeEntry[S] {
	slices.SortFunc(r.entries, r.compare)
	return r.entries
}

func (r *degreeRanking[S]) Len() int           { return len(r.entries) }
func (r *degreeRanking[S]) Less(i, j int) bool { return r.compare(r.entries[i], r.entries[j]) > 0 }
func (r *degreeRanking[S]) Swap(i, j int)      { r.entries[i], r.entries[j] = r.entries[j], r.entries[i] }
func (r *degreeRanking[S]) Push(x any)         { r.entries = append(r.entries, x.(DegreeEntry[S])) }
func (r *degreeRanking[S]) Pop() any {
	last := r.entries[len(r.entries)-1]
	r.entries = r.entries[:len(r.entries)-1]
	return last
}
