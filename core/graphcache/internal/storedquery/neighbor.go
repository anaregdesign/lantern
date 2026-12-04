package storedquery

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/anaregdesign/lantern/core/collection/pq"
	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphstore"
)

// Neighbor performs breadth-first traversal. Each adjacency scan retains
// only the selected edges. Prefix and authorization filters apply before
// weight selection; the seed is exempt only from the frontier prefix.
func (r *Traversal[V]) Neighbor(ctx context.Context, seed, headPrefix string, steps, fanOut int, smallest bool) (*graph.Graph[string, V], map[string]map[string]time.Time, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if !r.scope.Vertex(seed) {
		return graph.NewGraph[string, V](), nil, nil
	}
	value, present, err := r.vertex(seed)
	if err != nil {
		return nil, nil, err
	}
	if !present {
		return graph.NewGraph[string, V](), nil, nil
	}
	workspace := neighborWorkspace{ctx: ctx, reserve: r.reserveWork}
	if err := workspace.addResult(neighborGraphBytes + neighborVertexBytes + uint64(len(seed))); err != nil {
		return nil, nil, err
	}
	g := graph.NewGraph[string, V]()
	g.Vertices[seed] = value
	expirations := make(map[string]map[string]time.Time)
	var frontier, next []string
	if steps > 0 {
		frontier, err = workspace.appendFrontier(frontier, seed)
		if err != nil {
			return nil, nil, err
		}
	}
	selected := pq.NewSelection[neighborCandidate, float32](fanOut, smallest, func(a, b neighborCandidate) bool {
		return a.head < b.head
	})
	for step := range steps {
		if len(frontier) == 0 {
			break
		}
		for _, tail := range frontier {
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
			for edge, err := range r.scoredOutgoing(tail, 0, r.outgoing(ctx, tail, headPrefix)) {
				if err != nil {
					return nil, nil, err
				}
				candidate := neighborCandidate{head: edge.Key.Head, expiration: edge.Detail.Expiration}
				if err := selected.AddAdmitted(candidate, edge.Detail.Weight, func(evicted neighborCandidate, _ bool, oldSlots, newSlots int) error {
					return workspace.selectEdge(candidate, evicted, oldSlots, newSlots)
				}); err != nil {
					return nil, nil, err
				}
			}
			if selected.Len() == 0 {
				continue
			}
			if err := workspace.addRow(selected.Len()); err != nil {
				return nil, nil, err
			}
			edges := make(map[string]float32, selected.Len())
			deadlines := make(map[string]time.Time, selected.Len())
			selected.Visit(func(edge neighborCandidate, weight float32) {
				edges[edge.head], deadlines[edge.head] = weight, edge.expiration
			})
			selected.Clear()
			g.Edges[tail], expirations[tail] = edges, deadlines
			for head := range edges {
				if _, seen := g.Vertices[head]; seen {
					continue
				}
				if len(g.Vertices) >= r.budget.MaxPushes {
					return nil, nil, &storedTraversalBudgetError{storedTraversalVertices, r.budget.MaxPushes}
				}
				if err := workspace.addResult(neighborVertexBytes); err != nil {
					return nil, nil, err
				}
				value, present, err := r.vertex(head)
				if err != nil {
					return nil, nil, err
				}
				if !present {
					return nil, nil, fmt.Errorf("%w: missing Vertex payload after an admitted Edge", graphstore.ErrInvalidRow)
				}
				g.Vertices[head] = value
				if step+1 < steps {
					next, err = workspace.appendFrontier(next, head)
					if err != nil {
						return nil, nil, err
					}
				}
			}
		}
		clear(frontier)
		frontier, next = next, frontier[:0]
	}
	err = ctx.Err()
	if err == nil && r.retainWorkResult != nil {
		r.retainWorkResult(workspace.result)
	}
	return g, expirations, err
}

type neighborCandidate struct {
	head       string
	expiration time.Time
}

const (
	neighborFrontierSlotBytes  = 16 // native string header on 64-bit builds
	neighborSelectionSlotBytes = 48 // string, time.Time, float32 and padding
	// Allow map entry/table overhead and growth. Decoded Vertex bodies are
	// accounted for independently by the pinned Vertex reader.
	neighborGraphBytes  = 256
	neighborVertexBytes = 128
	neighborRowBytes    = 256
	neighborEdgeBytes   = 128 // weight and expiry entries share the head key
)

type neighborWorkspace struct {
	ctx                               context.Context
	reserve                           func(peak, retained uint64) error
	frontiers, heap, heapKeys, result uint64
}

func (w *neighborWorkspace) charge(peak, retained uint64) error {
	if w.reserve == nil {
		return nil
	}
	if err := w.ctx.Err(); err != nil {
		return err
	}
	return w.reserve(peak, retained)
}

func (w *neighborWorkspace) bytes() uint64 {
	return w.frontiers + w.heap + w.heapKeys + w.result
}

func (w *neighborWorkspace) addResult(bytes uint64) error {
	retained := w.bytes() + bytes
	if err := w.charge(retained, retained); err != nil {
		return err
	}
	w.result += bytes
	return nil
}

func (w *neighborWorkspace) appendFrontier(frontier []string, key string) ([]string, error) {
	if len(frontier) == cap(frontier) {
		if cap(frontier) > math.MaxInt/2 {
			return nil, &storedTraversalBudgetError{storedTraversalVertices, math.MaxInt}
		}
		slots := max(1, cap(frontier)*2)
		oldBytes, newBytes := uint64(cap(frontier))*neighborFrontierSlotBytes, uint64(slots)*neighborFrontierSlotBytes
		peak := w.bytes() + newBytes
		if err := w.charge(peak, peak-oldBytes); err != nil {
			return nil, err
		}
		next := make([]string, len(frontier), slots)
		copy(next, frontier)
		frontier = next
		w.frontiers += newBytes - oldBytes
	}
	return append(frontier, key), nil
}

func (w *neighborWorkspace) selectEdge(candidate, evicted neighborCandidate, oldSlots, newSlots int) error {
	added, removed := uint64(len(candidate.head)), uint64(len(evicted.head))
	newHeapBytes := uint64(newSlots) * neighborSelectionSlotBytes
	peak := w.bytes() + added
	if oldSlots != newSlots {
		peak += newHeapBytes
	}
	retained := w.frontiers + w.result + newHeapBytes + w.heapKeys + added - removed
	if err := w.charge(peak, retained); err != nil {
		return err
	}
	w.heap, w.heapKeys = newHeapBytes, w.heapKeys+added-removed
	return nil
}

func (w *neighborWorkspace) addRow(edges int) error {
	if err := w.addResult(neighborRowBytes + uint64(edges)*neighborEdgeBytes); err != nil {
		return err
	}
	// The two graphs keep the same immutable head strings already held by
	// the selection. Transfer that charge before clearing the reused heap.
	w.result += w.heapKeys
	w.heapKeys = 0
	return nil
}
