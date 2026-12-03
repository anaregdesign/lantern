package storedquery

import (
	"context"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/collection/pq"
	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphstore"
)

// Neighbor performs breadth-first traversal. Each adjacency scan retains
// only the selected edges. Prefix and authorization filters apply before
// weight selection; the seed is exempt only from the frontier prefix.
func (r *Traversal[V]) Neighbor(ctx context.Context, seed, headPrefix string, steps, fanOut int, smallest bool) (*graph.Graph[string, V], map[string]map[string]time.Time, error) {
	g := graph.NewGraph[string, V]()
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if !r.scope.Vertex(seed) {
		return g, nil, nil
	}
	value, present, err := r.vertex(seed)
	if err != nil {
		return nil, nil, err
	}
	if !present {
		return g, nil, nil
	}
	g.Vertices[seed] = value
	expirations := make(map[string]map[string]time.Time)
	frontier := []string{seed}
	for range steps {
		if len(frontier) == 0 {
			break
		}
		var next []string
		for _, tail := range frontier {
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
			selected := pq.NewSelection[graphstore.FoldedEdge[string], float32](fanOut, smallest, func(a, b graphstore.FoldedEdge[string]) bool {
				return a.Key.Head < b.Key.Head
			})
			for edge, err := range r.scoredOutgoing(tail, 0, r.outgoing(ctx, tail, headPrefix)) {
				if err != nil {
					return nil, nil, err
				}
				selected.Add(edge, edge.Detail.Weight)
			}
			edges := make(map[string]float32)
			deadlines := make(map[string]time.Time)
			selected.Visit(func(edge graphstore.FoldedEdge[string], weight float32) {
				edges[edge.Key.Head] = weight
				deadlines[edge.Key.Head] = edge.Detail.Expiration
			})
			if len(edges) == 0 {
				continue
			}
			g.Edges[tail], expirations[tail] = edges, deadlines
			for head := range edges {
				if _, seen := g.Vertices[head]; seen {
					continue
				}
				if len(g.Vertices) >= r.budget.MaxPushes {
					return nil, nil, &storedTraversalBudgetError{storedTraversalVertices, r.budget.MaxPushes}
				}
				value, present, err := r.vertex(head)
				if err != nil {
					return nil, nil, err
				}
				if !present {
					return nil, nil, fmt.Errorf("%w: missing Vertex payload after an admitted Edge", graphstore.ErrInvalidRow)
				}
				g.Vertices[head] = value
				next = append(next, head)
			}
		}
		frontier = next
	}
	return g, expirations, ctx.Err()
}
