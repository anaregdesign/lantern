package graphcache

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphcache/internal/ranking"
)

// DegreeDirection selects which incident edges count toward a vertex's degree.
type DegreeDirection = graph.DegreeDirection

const (
	// DegreeOut counts edges leaving the vertex.
	DegreeOut = graph.DegreeOut
	// DegreeIn counts edges entering the vertex.
	DegreeIn = graph.DegreeIn
	// DegreeBoth counts incoming and outgoing edges, including a self-loop twice.
	DegreeBoth = graph.DegreeBoth
)

// DegreeEntry describes one ranked vertex and the sum of its live edge weights.
type DegreeEntry[S comparable] = graph.DegreeEntry[S]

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
// All directions observe one graph cut and TTL sample. The weighted sum adds
// outgoing heads in ascending key order, followed by incoming tails in
// ascending key order. Temporary storage retains only candidates, the largest
// candidate adjacency, or candidate-incident tails. Top-k selection uses a
// size-k heap. The result is sorted after releasing the cut. k <= 0 returns nil. Zero-degree candidates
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
	if k <= 0 || ctx.Err() != nil {
		return nil
	}
	c.lockGraphRead()
	keys := c.prefixKeys
	if keys == nil {
		c.unlockGraphRead()
		return nil
	}
	ranker := ranking.NewDegreeRanker(k, weighted, keys.encode)
	if c.storage == nil {
		c.rankDegreeLocked(ctx, prefix, dir, &ranker)
	} else {
		c.rankStoredDegreeFallbackLocked(ctx, prefix, dir, &ranker)
	}
	c.unlockGraphRead()
	if ctx.Err() != nil {
		return nil
	}
	ranked := ranker.Sorted()
	if ctx.Err() != nil {
		return nil
	}
	return ranked
}

type degreeAccum struct {
	count  uint64
	weight float64
}

func (a degreeAccum) add(value float32) degreeAccum {
	if value != 0 {
		a.count++
		a.weight += float64(value)
	}
	return a
}

type degreeHead[S comparable] struct {
	key       S
	projected string
	id        vertexID
	bucket    *weight
}

// rankDegreeLocked uses the RAM topology and one application time. Each
// candidate sees its outgoing heads in original key order followed by its
// incoming tails in original key order, matching the stored traversal.
func (c *GraphCache[S, T]) rankDegreeLocked(ctx context.Context, prefix string, dir DegreeDirection, ranker *ranking.DegreeRanker[S]) {
	scope := queryViewFromContext(ctx)
	now := c.applicationTime()
	accum := make(map[vertexID]degreeAccum)
	c.walkVertexPrefix(ctx, prefix, "", true, false, false, func(projected string) bool {
		key := c.prefixKeys.decode(projected)
		if id, ok := c.dict.lookup(key); ok && c.vertices.HasAt(key, now) {
			accum[id] = degreeAccum{}
		}
		return true
	})
	if len(accum) == 0 {
		return
	}

	if dir == DegreeOut || dir == DegreeBoth {
		c.foldDegreeOut(ctx, scope, now, accum)
	}
	if dir == DegreeIn || dir == DegreeBoth {
		c.foldDegreeIn(ctx, scope, now, accum)
	}
	if ctx.Err() != nil {
		return
	}

	// Every candidate has a live vertex reference until the graph cut
	// is released. Detach just the retained top-k from that dictionary.
	c.dict.mu.RLock()
	defer c.dict.mu.RUnlock()
	for id, a := range accum {
		ranker.Add(DegreeEntry[S]{Key: c.dict.reverse[id], Degree: a.count, WeightedDegree: a.weight})
	}
}

// Storage-bound fallback views use the same folds, but isolated Vertices
// can lack a dictionary ID because the durable dictionary owns only Edges.
func (c *GraphCache[S, T]) rankStoredDegreeFallbackLocked(ctx context.Context, prefix string, dir DegreeDirection, ranker *ranking.DegreeRanker[S]) {
	scope := queryViewFromContext(ctx)
	now := c.applicationTime()
	accum := make(map[vertexID]degreeAccum)
	c.walkVertexPrefix(ctx, prefix, "", true, false, false, func(projected string) bool {
		if ctx.Err() != nil {
			return false
		}
		key := c.prefixKeys.decode(projected)
		if c.vertices.HasAt(key, now) {
			if id, ok := c.dict.lookup(key); ok {
				accum[id] = degreeAccum{}
			} else {
				ranker.Add(DegreeEntry[S]{Key: key})
			}
		}
		return true
	})
	if len(accum) == 0 {
		return
	}
	if dir == DegreeOut || dir == DegreeBoth {
		c.foldDegreeOut(ctx, scope, now, accum)
	}
	if dir == DegreeIn || dir == DegreeBoth {
		c.foldDegreeIn(ctx, scope, now, accum)
	}
	if ctx.Err() != nil {
		return
	}
	c.dict.mu.RLock()
	defer c.dict.mu.RUnlock()
	for id, a := range accum {
		ranker.Add(DegreeEntry[S]{Key: c.dict.reverse[id], Degree: a.count, WeightedDegree: a.weight})
	}
}

func (c *GraphCache[S, T]) foldDegreeOut(ctx context.Context, scope *QueryView, now time.Time, accum map[vertexID]degreeAccum) {
	var scratch [32]degreeHead[S]
	heads := scratch[:0]
	encode := c.prefixKeys.encode
	for tailID, a := range accum {
		if ctx.Err() != nil {
			return
		}
		adjacent := c.edges.tf[tailID]
		if adjacent.count() == 0 {
			continue
		}
		heads = heads[:0]
		c.dict.mu.RLock()
		tail := c.dict.reverse[tailID]
		for id, bucket := range adjacent.all {
			key := c.dict.reverse[id]
			heads = append(heads, degreeHead[S]{key: key, projected: encode(key), id: id, bucket: bucket})
		}
		c.dict.mu.RUnlock()
		slices.SortFunc(heads, func(a, b degreeHead[S]) int {
			return cmp.Compare(a.projected, b.projected)
		})
		for _, head := range heads {
			if ctx.Err() != nil {
				return
			}
			_, candidate := accum[head.id]
			if (candidate || c.vertices.HasAt(head.key, now)) && c.queryEdgeVisible(scope, tail, head.key) {
				a = a.add(head.bucket.degreeWeightAt(now, c.edges.edgeReader(tail, head.key).load))
			}
		}
		accum[tailID] = a
	}
}

func (c *GraphCache[S, T]) foldDegreeIn(ctx context.Context, scope *QueryView, now time.Time, accum map[vertexID]degreeAccum) {
	var scratch [32]vertexID
	tails := scratch[:0]
	for tailID, heads := range c.edges.tf {
		if ctx.Err() != nil {
			return
		}
		for headID := range heads.all {
			if _, candidate := accum[headID]; candidate {
				tails = append(tails, tailID)
				break
			}
		}
	}
	if len(tails) > 1 {
		c.dict.mu.RLock()
		keys, encode := c.dict.reverse, c.prefixKeys.encode
		slices.SortFunc(tails, func(a, b vertexID) int {
			return cmp.Compare(encode(keys[a]), encode(keys[b]))
		})
		c.dict.mu.RUnlock()
	}
	needsHeadKeys := scope != nil || c.edges.readerBinding.Load() != nil
	for _, tailID := range tails {
		if ctx.Err() != nil {
			return
		}
		tail, resolved := c.edges.resolveID(tailID)
		_, candidate := accum[tailID]
		if !resolved || (!candidate && !c.vertices.HasAt(tail, now)) {
			continue
		}
		// Each head receives at most one contribution from this tail,
		// so the per-tail map's order cannot change any accumulator.
		for headID, bucket := range c.edges.tf[tailID].all {
			if ctx.Err() != nil {
				return
			}
			if a, candidate := accum[headID]; candidate {
				var load weightReaderLoader
				if needsHeadKeys {
					head, resolved := c.edges.resolveID(headID)
					if !resolved || (scope != nil && !c.queryEdgeVisible(scope, tail, head)) {
						continue
					}
					load = c.edges.edgeReader(tail, head).load
				}
				accum[headID] = a.add(bucket.degreeWeightAt(now, load))
			}
		}
	}
}

// degreeWeightAt needs only the effective weight. A single resident source
// has no causal summation order or latest expiry to compute.
func (w *weight) degreeWeightAt(now time.Time, load weightReaderLoader) float32 {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.cold && len(w.values) == 1 {
		source := w.values[0]
		if cache.IsLiveAt(source.expiration, now) {
			return source.value
		}
		return 0
	}
	sum, _, _ := w.snapshotLockedAt(now, load)
	return sum
}
