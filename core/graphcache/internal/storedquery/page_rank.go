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
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	topN, err := ranking.PPRResultLimit(topN)
	if err != nil {
		return nil, err
	}
	if !r.scope.Vertex(seed) {
		return graph.NewGraph[string, V](), nil
	}
	value, present, err := r.vertex(seed)
	if err != nil || !present {
		return graph.NewGraph[string, V](), err
	}
	mass, _, err := r.pageRankMass(ctx, seed, headPrefix, alpha, epsilon)
	if err != nil {
		return nil, err
	}
	edges, result, err := r.selectPageRankScores(ctx, seed, topN, mass)
	if err != nil {
		return nil, err
	}
	g := graph.NewGraph[string, V]()
	g.Vertices[seed] = value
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
	err = ctx.Err()
	if err == nil && r.retainWorkResult != nil {
		r.retainWorkResult(result)
	}
	return g, err
}

// Only the mass survives forward-push for PageRank. Ranking borrows its
// keys, then transfers the selected keys and topology to payload hydration.
func (r *Traversal[V]) selectPageRankScores(ctx context.Context, seed string, topN int, mass map[string]float64) (map[string]float32, uint64, error) {
	const selectionSlotBytes = 24 // string header, float32 and padding
	var working, heapBytes uint64
	var admit func(string, bool, int, int) error
	if r.reserveWork != nil {
		for key := range mass {
			if err := ctx.Err(); err != nil {
				return nil, 0, err
			}
			working += storedPPRMassEntryBytes + uint64(len(key))
		}
		admit = func(_ string, _ bool, oldSlots, newSlots int) error {
			if oldSlots == newSlots {
				return nil
			}
			peak := working + uint64(oldSlots+newSlots)*selectionSlotBytes
			retained := working + uint64(newSlots)*selectionSlotBytes
			if err := chargeWorkspace(ctx, r.reserveWork, peak, retained); err != nil {
				return err
			}
			heapBytes = retained - working
			return nil
		}
	}
	selected := pq.NewSelection[string, float32](topN, false, traversal.LessKey[string])
	for key, score := range mass {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		if key != seed && score > 0 {
			if err := selected.AddAdmitted(key, float32(score), admit); err != nil {
				return nil, 0, err
			}
		}
	}
	result := traversalGraphBytes + traversalVertexBytes + uint64(len(seed))
	if selected.Len() > 0 {
		result += traversalRowBytes + uint64(selected.Len())*(traversalEdgeBytes+traversalVertexBytes)
	}
	var keys uint64
	if r.reserveWork != nil {
		selected.Visit(func(key string, _ float32) { keys += uint64(len(key)) })
	}
	if err := chargeWorkspace(ctx, r.reserveWork, working+heapBytes+result, result+keys); err != nil {
		return nil, 0, err
	}
	edges := make(map[string]float32, selected.Len())
	selected.Visit(func(key string, weight float32) { edges[key] = weight })
	return edges, result + keys, nil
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

const (
	storedPPRRowShellBytes  = 128 // row and propagation closure
	storedPPRCacheSlotBytes = 128 // key, row and cache map growth
	storedPPRNeighborBytes  = 24  // string header and float64
	storedPPRMassEntryBytes = 96
)

func (c storedPPRCache) retainedBytes() uint64 {
	return uint64(maxStoredPPRBytes-c.bytesLeft) + uint64(len(c.rows))*(storedPPRRowShellBytes+storedPPRCacheSlotBytes)
}

// The current row may be live while forward-push grows the solver. Once
// inserted into the cache it is counted there instead of as transient work.
type storedPPRWorkspace struct {
	cache                 storedPPRCache
	reserve               func(peak, retained uint64) error
	reserveKey            func(peak, retained uint64) error
	solverBytes, rowBytes uint64
}

func (w *storedPPRWorkspace) bytes() uint64 {
	return w.solverBytes + w.cache.retainedBytes() + w.rowBytes
}

func (w *storedPPRWorkspace) admitRow(ctx context.Context, bytes uint64) error {
	total := w.solverBytes + w.cache.retainedBytes() + bytes
	if err := chargeWorkspace(ctx, w.reserve, total, total); err != nil {
		return err
	}
	w.rowBytes = bytes
	return nil
}

func (w *storedPPRWorkspace) admitSolver(peak, retained uint64, takeKey bool) error {
	other := w.cache.retainedBytes() + w.rowBytes
	reserve := w.reserve
	if takeKey && w.reserveKey != nil {
		reserve = w.reserveKey
	}
	if err := reserve(other+peak, other+retained); err != nil {
		return err
	}
	w.solverBytes = retained
	return nil
}

func (r *Traversal[V]) readPageRankRow(ctx context.Context, tail, headPrefix string, visit func(uint64) error, workspace *storedPPRWorkspace) (traversal.Row[string], error) {
	var row traversal.Row[string]
	if err := ctx.Err(); err != nil {
		return row, err
	}
	// Forward-push consumes (or declines) the previous row before reading
	// its next tail. Nothing but the cache can still retain that row.
	workspace.rowBytes = 0
	r.workspace.retained = workspace.bytes()
	cache := &workspace.cache
	if cached, ok := cache.rows[tail]; ok {
		return cached.Row, visit(cached.retainedOut)
	}
	degree, err := r.topologyDegree(ctx, tail)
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
	canCloneTail := len(cache.rows) < maxStoredPPRRows && len(tail) <= cache.bytesLeft
	tailBytes := 0
	if canCloneTail {
		tailBytes = len(tail)
	}
	slots := min(int(degree.Out), maxStoredPPRNeighbors)
	bufferBytes := storedPPRNeighborBytes * slots
	rowBytes := uint64(storedPPRRowShellBytes + tailBytes)
	if err := workspace.admitRow(ctx, rowBytes+uint64(bufferBytes)); err != nil {
		return row, err
	}
	if canCloneTail {
		tail = strings.Clone(tail)
	}
	edges := positiveEdges(r.scoredOutgoing(ctx, tail, int(degree.Out), r.outgoing(ctx, tail, headPrefix)))
	buffer := make([]traversal.Edge[string], 0, slots)
	// On overflow retain only the normalizer and stream propagation.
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
			workspace.rowBytes = rowBytes
			r.workspace.retained = workspace.bytes()
			continue
		}
		bufferBytes += len(edge.Head)
		if err := workspace.admitRow(ctx, rowBytes+uint64(bufferBytes)); err != nil {
			return traversal.Row[string]{}, err
		}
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
		if err := workspace.admitRow(ctx, rowBytes+uint64(bufferBytes)+storedPPRCacheSlotBytes); err != nil {
			return traversal.Row[string]{}, err
		}
		if cache.rows == nil {
			cache.rows = make(map[string]storedPPRRow)
		}
		cache.rows[tail] = storedPPRRow{Row: row, retainedOut: degree.Out}
		cache.bytesLeft -= len(tail) + bufferBytes
		workspace.rowBytes = 0
	} else if !stream {
		// The buffered propagation closure owns only its neighbors.
		workspace.rowBytes -= uint64(tailBytes)
	}
	r.workspace.retained = workspace.bytes()
	return row, nil
}

// Account for the retained key, residual state and potential result-mass
// entry (including map overhead and table growth). FIFO slots are charged
// separately against the actual selected capacity.
const storedPPRStateBytes = 256

func storedPushWorkspace(ctx context.Context, reserve func(peak, retained uint64, takeKey bool) error) traversal.PageRankWorkspace[string] {
	if reserve == nil {
		return traversal.PageRankWorkspace[string]{}
	}
	var statesBytes, queueBytes uint64
	charge := func(peak, retained uint64, takeKey bool) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return reserve(peak, retained, takeKey)
	}
	return traversal.PageRankWorkspace[string]{
		ReserveState: func(key string) error {
			next := statesBytes + storedPPRStateBytes + uint64(len(key))
			if err := charge(next+queueBytes, next+queueBytes, true); err != nil {
				return err
			}
			statesBytes = next
			return nil
		},
		ResizeQueue: func(oldSlots, newSlots int) error {
			oldBytes, newBytes := uint64(oldSlots)*traversalKeySlotBytes, uint64(newSlots)*traversalKeySlotBytes
			retained := statesBytes + newBytes
			if err := charge(retained+oldBytes, retained, false); err != nil {
				return err
			}
			queueBytes = newBytes
			return nil
		},
	}
}

func (r *Traversal[V]) pageRankMass(ctx context.Context, seed, headPrefix string, alpha, epsilon float64) (map[string]float64, storedPPRCache, error) {
	if err := r.loadTopology(); err != nil {
		return nil, storedPPRCache{}, err
	}
	// Scope these rows to this exact cut, weighting, head prefix and ACL.
	workspace := storedPPRWorkspace{cache: storedPPRCache{bytesLeft: maxStoredPPRBytes}, reserve: r.reserveWork, reserveKey: r.workspace.admitKey}
	var admitSolver func(peak, retained uint64, takeKey bool) error
	if r.reserveWork != nil {
		admitSolver = workspace.admitSolver
	}
	mass, err := traversal.PushPageRankWithWorkspace(ctx, seed, alpha, epsilon, r.budget, r.budget.MaxPushes, func(tail string, visit func(uint64) error) (traversal.Row[string], error) {
		return r.readPageRankRow(ctx, tail, headPrefix, visit, &workspace)
	}, storedPushWorkspace(ctx, admitSolver))
	if err == traversal.ErrRetainedStateLimit {
		err = &storedTraversalBudgetError{storedTraversalVertices, r.budget.MaxPushes}
	}
	if err != nil {
		return nil, storedPPRCache{}, err
	}
	return mass, workspace.cache, nil
}
