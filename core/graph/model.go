package graph

import (
	"container/heap"
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/anaregdesign/lantern/core/collection/pq"
	"github.com/anaregdesign/lantern/core/collection/set"
)

// ErrInvalidShortestPathCost reports a cost that violates Dijkstra's
// finite, non-negative cost precondition. Callers can use errors.Is to
// distinguish invalid graph data or a cost transform from cancellation and
// other traversal failures.
var ErrInvalidShortestPathCost = errors.New("shortest-path tree requires finite, non-negative costs")

// InvalidShortestPathCostError identifies the edge cost or candidate distance
// that made a shortest-path-tree traversal unsafe. It unwraps to
// ErrInvalidShortestPathCost so callers need not parse its diagnostic text.
type InvalidShortestPathCostError struct {
	Weight   float32
	Cost     float32
	Distance float32
}

func (e *InvalidShortestPathCostError) Error() string {
	return fmt.Sprintf("%v: weight=%g cost=%g candidate_distance=%g", ErrInvalidShortestPathCost, e.Weight, e.Cost, e.Distance)
}

func (e *InvalidShortestPathCostError) Unwrap() error { return ErrInvalidShortestPathCost }

type Graph[S comparable, T any] struct {
	Vertices map[S]T             `json:"vertices,omitempty"`
	Edges    map[S]map[S]float32 `json:"edges,omitempty"`
}

func NewGraph[S comparable, T any]() *Graph[S, T] {
	return &Graph[S, T]{
		Vertices: make(map[S]T),
		Edges:    make(map[S]map[S]float32),
	}
}

func (g *Graph[S, T]) PutVertex(key S, value T) {
	g.Vertices[key] = value
}

func (g *Graph[S, T]) PutEdge(tail, head S, weight float32) {
	if _, ok := g.Vertices[tail]; !ok {
		var noop T
		g.Vertices[tail] = noop
	}

	if _, ok := g.Vertices[head]; !ok {
		var noop T
		g.Vertices[head] = noop
	}

	if _, ok := g.Edges[tail]; !ok {
		g.Edges[tail] = make(map[S]float32)
	}
	g.Edges[tail][head] = weight
}

func (g *Graph[S, T]) ConnectedGraph(seed S) *Graph[S, T] {
	connected, _ := g.ConnectedGraphContext(context.Background(), seed)
	return connected
}

// ConnectedGraphContext is the context-aware variant of ConnectedGraph.
// It returns ctx.Err() as soon as the context is cancelled or its deadline
// has expired, so callers can short-circuit large traversals.
//
// Implementation: classic FIFO-queue BFS. Each reachable vertex is enqueued
// exactly once, each outgoing edge is visited exactly once, giving O(V+E)
// time and O(V) auxiliary memory. The prior round-based loop re-scanned
// connected.Edges every iteration for O(V·(V+E)).
func (g *Graph[S, T]) ConnectedGraphContext(ctx context.Context, seed S) (*Graph[S, T], error) {
	connected := NewGraph[S, T]()
	connected.PutVertex(seed, g.Vertices[seed])

	seen := set.NewSet[S]()
	seen.Add(seed)

	queue := make([]S, 0, 16)
	queue = append(queue, seed)

	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		tail := queue[0]
		queue = queue[1:]

		for head, weight := range g.Edges[tail] {
			if !seen.Has(head) {
				connected.PutVertex(head, g.Vertices[head])
				seen.Add(head)
				queue = append(queue, head)
			}
			connected.PutEdge(tail, head, weight)
		}
	}

	return connected, nil
}

// MinimumSpanningTree returns the minimum-cost rooted directed arborescence
// over every vertex reachable from seed. Lantern edges are directed, so this
// is not an undirected Prim MST: every non-seed vertex has exactly one
// selected incoming edge and remains reachable from seed in the result.
func (g *Graph[S, T]) MinimumSpanningTree(seed S) *Graph[S, T] {
	mst, _ := g.SpanningTreeWithWorkspace(context.Background(), seed, false, nil)
	return mst
}

// MaximumSpanningTree returns the maximum-weight rooted directed arborescence
// over every vertex reachable from seed. See [Graph.MinimumSpanningTree] for
// the directed semantics.
func (g *Graph[S, T]) MaximumSpanningTree(seed S) *Graph[S, T] {
	mst, _ := g.SpanningTreeWithWorkspace(context.Background(), seed, true, nil)
	return mst
}

// MinimumSpanningTreeContext is the context-aware variant of [Graph.MinimumSpanningTree].
func (g *Graph[S, T]) MinimumSpanningTreeContext(ctx context.Context, seed S) (*Graph[S, T], error) {
	return g.SpanningTreeWithWorkspace(ctx, seed, false, nil)
}

// MaximumSpanningTreeContext is the context-aware variant of [Graph.MaximumSpanningTree].
func (g *Graph[S, T]) MaximumSpanningTreeContext(ctx context.Context, seed S) (*Graph[S, T], error) {
	return g.SpanningTreeWithWorkspace(ctx, seed, true, nil)
}

// SpanningTreeWithWorkspace computes either the minimum (maximize=false) or
// maximum (maximize=true) rooted directed arborescence. It is the shared
// implementation behind the exported MinimumSpanningTree /
// MaximumSpanningTree variants and admits its live allocations when a
// workspace is supplied.
//
// Implementation: Chu–Liu/Edmonds. It selects the best incoming edge for
// every non-root vertex, contracts any selected-edge cycles, recursively
// solves the contracted graph, then expands the cycles by replacing precisely
// the incoming edge where the chosen external edge enters. This gives the
// optimal directed tree over the root-reachable subgraph, unlike Prim (whose
// guarantee applies only to undirected graphs). The worst-case running time
// is O(VE); traversal work limits bound this post-processing at the service
// boundary.
func (g *Graph[S, T]) SpanningTreeWithWorkspace(ctx context.Context, seed S, maximize bool, workspace *TreeWorkspace) (*Graph[S, T], error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	defer workspace.resetScratch(0)
	mst, err := newTreeResult(g, seed, workspace)
	if err != nil {
		return nil, err
	}
	const root = 0
	indexEntryBytes := treeMapEntryBytes[S, int]()
	if err := workspace.addScratch(treeSliceBytes[S](1) + indexEntryBytes); err != nil {
		return nil, err
	}
	vertices := []S{seed}
	index := map[S]int{seed: root}
	var edges []*directedArborescenceEdge
	// vertices doubles as the reachability queue and maps solver IDs back to
	// original keys. Keep only solver edges and the result's Vertex values.
	for from := 0; from < len(vertices); from++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		tail := vertices[from]
		for head, weight := range g.Edges[tail] {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if head == seed || head == tail {
				continue
			}
			to, seen := index[head]
			if !seen {
				if err := workspace.addScratch(indexEntryBytes); err != nil {
					return nil, err
				}
				vertices, err = growTreeSlice(vertices, workspace)
				if err != nil {
					return nil, err
				}
				to = len(vertices)
				index[head] = to
				vertices = append(vertices, head)
				if err := mst.addTreeVertex(head, g.Vertices[head], workspace); err != nil {
					return nil, err
				}
			}
			cost := weight
			if maximize {
				// The solver minimizes. Negating retains the original edge
				// weight for the returned graph while selecting the maximum
				// total-weight arborescence.
				cost = -cost
			}
			if err := workspace.addScratch(treeSliceBytes[directedArborescenceEdge](1)); err != nil {
				return nil, err
			}
			edges, err = growTreeSlice(edges, workspace)
			if err != nil {
				return nil, err
			}
			edges = append(edges, &directedArborescenceEdge{
				from:           from,
				to:             to,
				cost:           cost,
				originalWeight: weight,
			})
		}
	}

	selected, err := minimumDirectedArborescence(ctx, len(vertices), root, edges, workspace)
	if err != nil {
		return nil, err
	}
	// Only the selected edge objects, their array and the original keys
	// are needed to assemble the result.
	workspace.resetScratch(treeSliceBytes[S](cap(vertices)) +
		treeSliceBytes[*directedArborescenceEdge](cap(selected)) +
		treeSliceBytes[directedArborescenceEdge](len(selected)))
	for _, edge := range selected {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := mst.addTreeEdge(vertices[edge.from], vertices[edge.to], edge.originalWeight, workspace); err != nil {
			return nil, err
		}
	}
	return mst, nil
}

// directedArborescenceEdge is an edge in one Chu–Liu/Edmonds contraction
// level. original points to the edge in the preceding level; top-level edges
// have nil original and retain the source graph's endpoints and weight.
type directedArborescenceEdge struct {
	from, to       int
	cost           float32
	originalWeight float32
	original       *directedArborescenceEdge
}

// minimumDirectedArborescence returns a minimum-cost arborescence rooted at
// root. Its callers only pass a root-reachable graph, so every non-root node
// has an incoming edge at every contraction level.
func minimumDirectedArborescence(ctx context.Context, nodeCount, root int, edges []*directedArborescenceEdge, workspace *TreeWorkspace) ([]*directedArborescenceEdge, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	priorScratch := workspace.scratchBytes()
	incomingBytes := treeSliceBytes[*directedArborescenceEdge](nodeCount)
	if err := workspace.addScratch(incomingBytes); err != nil {
		return nil, err
	}
	incoming := make([]*directedArborescenceEdge, nodeCount)
	for _, edge := range edges {
		if edge.to == root {
			continue
		}
		if current := incoming[edge.to]; current == nil || edge.cost < current.cost {
			incoming[edge.to] = edge
		}
	}

	// Find all cycles formed by the selected incoming edges. component is the
	// contracted node ID; -1 marks a node not yet assigned to a component.
	componentBytes := treeSliceBytes[int](nodeCount)
	if err := workspace.addScratch(2 * componentBytes); err != nil {
		return nil, err
	}
	component := make([]int, nodeCount)
	seen := make([]int, nodeCount)
	for i := range component {
		component[i] = -1
		seen[i] = -1
	}
	componentCount := 0
	for start := 0; start < nodeCount; start++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		vertex := start
		for vertex != root && component[vertex] == -1 && seen[vertex] != start {
			seen[vertex] = start
			vertex = incoming[vertex].from
		}
		if vertex == root || component[vertex] != -1 {
			continue
		}
		for cycleVertex := incoming[vertex].from; cycleVertex != vertex; cycleVertex = incoming[cycleVertex].from {
			component[cycleVertex] = componentCount
		}
		component[vertex] = componentCount
		componentCount++
	}

	if componentCount == 0 {
		workspace.resetScratch(priorScratch + incomingBytes)
		return treeEdgesWithoutRoot(incoming, root), nil
	}

	// Give each non-cycle vertex a distinct component after the contracted
	// cycles. The root cannot be in a selected-incoming-edge cycle.
	for vertex := range component {
		if component[vertex] == -1 {
			component[vertex] = componentCount
			componentCount++
		}
	}

	// The cycle search's seen table is dead. The component table remains
	// until all contracted edges and the new root are known.
	workspace.resetScratch(priorScratch + incomingBytes + componentBytes)
	var contracted []*directedArborescenceEdge
	for _, edge := range edges {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if edge.to == root {
			// Root has no selected incoming edge, and no arborescence edge
			// may enter it.
			continue
		}
		from, to := component[edge.from], component[edge.to]
		if from == to {
			continue
		}
		if err := workspace.addScratch(treeSliceBytes[directedArborescenceEdge](1)); err != nil {
			return nil, err
		}
		var err error
		contracted, err = growTreeSlice(contracted, workspace)
		if err != nil {
			return nil, err
		}
		contracted = append(contracted, &directedArborescenceEdge{
			from:     from,
			to:       to,
			cost:     edge.cost - incoming[edge.to].cost,
			original: edge,
		})
	}

	contractedRoot := component[root]
	workspace.releaseScratch(componentBytes)
	selectedContracted, err := minimumDirectedArborescence(ctx, componentCount, contractedRoot, contracted, workspace)
	if err != nil {
		return nil, err
	}
	// Begin with every locally best incoming edge. Each recursively selected
	// contracted edge replaces the incoming edge for its original destination;
	// when it enters a cycle that replacement is exactly the edge that breaks
	// the cycle on expansion.
	for _, edge := range selectedContracted {
		incoming[edge.original.to] = edge.original
	}

	workspace.resetScratch(priorScratch + incomingBytes)
	return treeEdgesWithoutRoot(incoming, root), nil
}

func treeEdgesWithoutRoot(incoming []*directedArborescenceEdge, root int) []*directedArborescenceEdge {
	copy(incoming[root:], incoming[root+1:])
	incoming[len(incoming)-1] = nil
	return incoming[:len(incoming)-1]
}

// ShortestPathTree returns the shortest path tree from seed. The cost function
// maps each reachable Edge weight to a finite, non-negative cost.
func (g *Graph[S, T]) ShortestPathTree(seed S, costFunc func(x float32) float32) (*Graph[S, T], error) {
	return g.ShortestPathTreeContext(context.Background(), seed, costFunc)
}

// ShortestPathTreeContext is the context-aware variant of ShortestPathTree.
func (g *Graph[S, T]) ShortestPathTreeContext(ctx context.Context, seed S, costFunc func(x float32) float32) (*Graph[S, T], error) {
	return g.ShortestPathTreeWithWorkspace(ctx, seed, costFunc, nil)
}

// ShortestPathTreeWithWorkspace admits the solver's live allocations when
// a workspace is supplied.
//
// Implementation: classic Dijkstra with relaxation against the original
// graph. A dist[v] table tracks the best known cost from seed; whenever a
// shorter path is discovered, dist/prev are updated and a new PQ entry is
// pushed. Stale entries (top.Priority worse than the current dist[u]) are
// skipped on pop. Each vertex is therefore settled at most once and each
// edge is relaxed at most once, giving O((V+E) log E) time. The queue can
// hold one entry per successful relaxation while stale entries await pop.
//
// PriorityQueue is a max-heap; priorities are negated so the smallest dist
// surfaces first. costFunc must return finite, non-negative values (Dijkstra
// precondition). Costs and candidate distances are validated before they enter
// the queue: negative costs can otherwise make a reachable cycle relax
// forever, while NaN/Inf makes priority ordering undefined.
func (g *Graph[S, T]) ShortestPathTreeWithWorkspace(ctx context.Context, seed S, costFunc func(x float32) float32, workspace *TreeWorkspace) (*Graph[S, T], error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	defer workspace.resetScratch(0)
	if _, ok := g.Vertices[seed]; !ok {
		return newTreeResult(g, seed, workspace)
	}

	distEntryBytes, prevEntryBytes := treeMapEntryBytes[S, float32](), treeMapEntryBytes[S, S]()
	if err := workspace.addScratch(distEntryBytes); err != nil {
		return nil, err
	}
	dist := map[S]float32{seed: 0}
	prev := make(map[S]S)

	q := make(pq.PriorityQueue[S, float32], 0)
	heap.Init(&q)
	if err := pushTreeCandidate(&q, seed, 0, workspace); err != nil {
		return nil, err
	}

	for q.Len() > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		top := heap.Pop(&q).(*pq.Item[S, float32])
		u, priority := top.Value, top.Priority
		workspace.releaseScratch(treeSliceBytes[pq.Item[S, float32]](1))
		// max-heap: stored priority is -dist[u]; un-negate to compare.
		if -priority > dist[u] {
			continue // stale
		}
		for v, w := range g.Edges[u] {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			cost := costFunc(w)
			if cost < 0 || math.IsNaN(float64(cost)) || math.IsInf(float64(cost), 0) {
				return nil, &InvalidShortestPathCostError{Weight: w, Cost: cost}
			}
			alt := dist[u] + cost
			if math.IsNaN(float64(alt)) || math.IsInf(float64(alt), 0) {
				return nil, &InvalidShortestPathCostError{Weight: w, Cost: cost, Distance: alt}
			}
			if d, ok := dist[v]; !ok || alt < d {
				if !ok {
					if err := workspace.addScratch(distEntryBytes + prevEntryBytes); err != nil {
						return nil, err
					}
				}
				dist[v] = alt
				prev[v] = u
				if err := pushTreeCandidate(&q, v, -alt, workspace); err != nil {
					return nil, err
				}
			}
		}
	}

	workspace.resetScratch(uint64(len(prev)) * prevEntryBytes)
	spt, err := newTreeResult(g, seed, workspace)
	if err != nil {
		return nil, err
	}
	for v := range prev {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := spt.addTreeVertex(v, g.Vertices[v], workspace); err != nil {
			return nil, err
		}
	}
	for v, u := range prev {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := spt.addTreeEdge(u, v, g.Edges[u][v], workspace); err != nil {
			return nil, err
		}
	}
	return spt, nil
}

func pushTreeCandidate[S comparable](q *pq.PriorityQueue[S, float32], key S, priority float32, workspace *TreeWorkspace) error {
	if err := workspace.addScratch(treeSliceBytes[pq.Item[S, float32]](1)); err != nil {
		return err
	}
	queued, err := growTreeSlice([]*pq.Item[S, float32](*q), workspace)
	if err != nil {
		return err
	}
	*q = queued
	heap.Push(q, &pq.Item[S, float32]{Value: key, Priority: priority})
	return nil
}
