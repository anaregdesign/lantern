package storedquery

import (
	"context"
	"fmt"
	"iter"
	"math"
	"strings"

	"github.com/anaregdesign/lantern/core/collection/pq"
	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graph/traversal"
	"github.com/anaregdesign/lantern/core/graphcache/internal/ranking"
	"github.com/anaregdesign/lantern/core/graphstore"
)

// PageRank runs forward-push on the pinned graph. Small rows are reused
// for normalization and propagation. Large rows are scanned again as a
// stream so fan-out cannot grow the normalizer's workspace.
// topN bounds non-seed results. Zero uses ranking.DefaultPPRResultLimit, and a negative
// limit returns ranking.ErrInvalidPPRResultLimit.
func (r *Traversal[V]) PageRank(ctx context.Context, seed, headPrefix string, topN int, alpha, epsilon float64) (*graph.Graph[string, V], error) {
	g := graph.NewGraph[string, V]()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	topN, err := ranking.PPRResultLimit(topN)
	if err != nil {
		return nil, err
	}
	if !r.scope.Vertex(seed) {
		return g, nil
	}
	value, present, err := r.vertex(seed)
	if err != nil || !present {
		return g, err
	}
	g.Vertices[seed] = value
	mass, _, err := r.pageRankMass(ctx, seed, headPrefix, alpha, epsilon)
	if err != nil {
		return nil, err
	}
	selected := pq.NewSelection[string, float32](topN, false, traversal.LessKey[string])
	for key, score := range mass {
		if key != seed && score > 0 {
			selected.Add(key, float32(score))
		}
	}
	edges := make(map[string]float32)
	selected.Visit(func(key string, weight float32) { edges[key] = weight })
	for key := range edges {
		value, found, err := r.vertex(key)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, fmt.Errorf("%w: missing Vertex payload for a PageRank result", graphstore.ErrInvalidRow)
		}
		g.Vertices[key] = value
	}
	if len(edges) != 0 {
		g.Edges[seed] = edges
	}
	return g, ctx.Err()
}

func positiveEdges(edges iter.Seq2[graphstore.FoldedEdge[string], error]) iter.Seq2[traversal.Edge[string], error] {
	return func(yield func(traversal.Edge[string], error) bool) {
		for edge, err := range edges {
			if err != nil {
				yield(traversal.Edge[string]{}, err)
				return
			}
			if edge.Detail.Weight <= 0 {
				continue
			}
			if !yield(traversal.Edge[string]{Head: edge.Key.Head, Weight: float64(edge.Detail.Weight)}, nil) {
				return
			}
		}
	}
}

type storedPPRRow struct {
	traversal.Row[string]
	retainedOut uint64 // logical work before liveness, ACL and prefix filtering
}

type storedPPRCache struct {
	rows      map[string]storedPPRRow
	bytesLeft int
}

func (r *Traversal[V]) readPageRankRow(ctx context.Context, tail, headPrefix string, visit func(uint64) error, cache *storedPPRCache) (traversal.Row[string], error) {
	var row traversal.Row[string]
	if err := ctx.Err(); err != nil {
		return row, err
	}
	if cached, ok := cache.rows[tail]; ok {
		return cached.Row, visit(cached.retainedOut)
	}
	degree, err := r.topologyDegree(tail)
	if err != nil {
		return row, err
	}
	if degree.Out > r.topology.Edges || degree.Out > math.MaxInt {
		return row, fmt.Errorf("%w: invalid topology out-degree", graphstore.ErrInvalidRow)
	}
	if err := visit(degree.Out); err != nil {
		return row, err
	}

	// Cache keys and streamed iterators must not pin a larger string owned by a key codec.
	if len(cache.rows) < maxStoredPPRRows && len(tail) <= cache.bytesLeft {
		tail = strings.Clone(tail)
	}
	edges := positiveEdges(r.scoredOutgoing(tail, int(degree.Out), r.outgoing(ctx, tail, headPrefix)))
	buffer := make([]traversal.Edge[string], 0, min(int(degree.Out), maxStoredPPRNeighbors))
	// Reserve the backing array (a string header and float64 per slot).
	// On overflow retain only the normalizer and stream propagation.
	bufferBytes := 24 * cap(buffer)
	stream := false
	for edge, err := range edges {
		if err != nil {
			return traversal.Row[string]{}, err
		}
		row.Weight += edge.Weight
		row.Degree++
		if row.Degree > int(degree.Out) {
			return traversal.Row[string]{}, fmt.Errorf("%w: invalid topology out-degree", graphstore.ErrInvalidRow)
		}
		if stream {
			continue
		}
		if row.Degree > cap(buffer) || len(edge.Head) > maxStoredPPRRowBytes-bufferBytes {
			stream, buffer, bufferBytes = true, nil, 0
			continue
		}
		bufferBytes += len(edge.Head)
		// A custom key codec can return a substring of a larger allocation.
		edge.Head = strings.Clone(edge.Head)
		buffer = append(buffer, edge)
	}
	if stream {
		row.Edges = edges
	} else {
		row.Edges = func(yield func(traversal.Edge[string], error) bool) {
			if err := ctx.Err(); err != nil {
				yield(traversal.Edge[string]{}, err)
				return
			}
			traversal.EdgesFromSlice(buffer)(yield)
		}
	}
	if len(cache.rows) < maxStoredPPRRows && len(tail) <= cache.bytesLeft-bufferBytes {
		cache.rows[tail] = storedPPRRow{Row: row, retainedOut: degree.Out}
		cache.bytesLeft -= len(tail) + bufferBytes
	}
	return row, nil
}

// Account for the retained key, residual state and potential result-mass
// entry (including map overhead and table growth). FIFO slots are charged
// separately against the actual selected capacity.
const (
	storedPPRStateBytes    = 256
	storedPPRQueueKeyBytes = 16 // two native words on 64-bit builds
)

func storedPushWorkspace(ctx context.Context, reserve func(peak, retained uint64) error) traversal.PageRankWorkspace[string] {
	if reserve == nil {
		return traversal.PageRankWorkspace[string]{}
	}
	var statesBytes, queueBytes uint64
	charge := func(peak, retained uint64) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return reserve(peak, retained)
	}
	return traversal.PageRankWorkspace[string]{
		ReserveState: func(key string) error {
			next := statesBytes + storedPPRStateBytes + uint64(len(key))
			if err := charge(next+queueBytes, next+queueBytes); err != nil {
				return err
			}
			statesBytes = next
			return nil
		},
		ResizeQueue: func(oldSlots, newSlots int) error {
			oldBytes, newBytes := uint64(oldSlots)*storedPPRQueueKeyBytes, uint64(newSlots)*storedPPRQueueKeyBytes
			retained := statesBytes + newBytes
			if err := charge(retained+oldBytes, retained); err != nil {
				return err
			}
			queueBytes = newBytes
			return nil
		},
	}
}

func (r *Traversal[V]) pageRankMass(ctx context.Context, seed, headPrefix string, alpha, epsilon float64) (map[string]float64, map[string]storedPPRRow, error) {
	if err := r.loadTopology(); err != nil {
		return nil, nil, err
	}
	// Scope these rows to this exact cut, weighting, head prefix and ACL.
	cache := storedPPRCache{rows: make(map[string]storedPPRRow), bytesLeft: maxStoredPPRBytes}
	mass, err := traversal.PushPageRankWithWorkspace(ctx, seed, alpha, epsilon, r.budget, r.budget.MaxPushes, func(tail string, visit func(uint64) error) (traversal.Row[string], error) {
		return r.readPageRankRow(ctx, tail, headPrefix, visit, &cache)
	}, storedPushWorkspace(ctx, r.reservePushWork))
	if err == traversal.ErrRetainedStateLimit {
		err = &storedTraversalBudgetError{storedTraversalVertices, r.budget.MaxPushes}
	}
	return mass, cache.rows, err
}
