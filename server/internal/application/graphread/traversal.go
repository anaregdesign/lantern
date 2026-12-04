package graphread

import (
	"context"
	"time"

	"github.com/anaregdesign/lantern/core/graph"
)

// TraversalView evaluates one walk on the admitted cut, under the caller's
// selected weighting and work budget. Results are owned after the cut closes.
type TraversalView[V any] interface {
	Neighborhood(context.Context, NeighborhoodQuery) (TraversalResult[V], error)
	PageRank(context.Context, InfluenceQuery) (TraversalResult[V], error)
	Community(context.Context, InfluenceQuery) (TraversalResult[V], error)
}

type NeighborhoodQuery struct {
	Seed, Prefix   string
	Step, FanOut   int
	SelectSmallest bool
}

type InfluenceQuery struct {
	Seed, Prefix   string
	Limit          int
	Alpha, Epsilon float64
}

type TraversalResult[V any] struct {
	Graph       *graph.Graph[string, V]
	Expirations map[string]map[string]time.Time
}

type BorrowTraversal[V any] func(context.Context, func(TraversalView[V]) error) error
type Walk[V any] func(context.Context, TraversalView[V]) (TraversalResult[V], error)
type Reduction[V any] func(context.Context, *graph.Graph[string, V], string, *graph.TreeWorkspace) (*graph.Graph[string, V], error)

// Traverse returns the result of the final, certified attempt, if any.
func Traverse[V any](ctx context.Context, borrow BorrowTraversal[V], walk Walk[V]) (TraversalResult[V], error) {
	var result TraversalResult[V]
	err := borrow(ctx, func(view TraversalView[V]) error {
		// Drop the rejected cut's detached graph before building its replacement.
		result = TraversalResult[V]{}
		var err error
		result, err = walk(ctx, view)
		return err
	})
	if err != nil {
		return TraversalResult[V]{}, err
	}
	return result, nil
}

// Reduce runs on the detached result. A Community can include members that
// the reduced tree cannot reach from the seed; they remain isolated Vertices.
func (r TraversalResult[V]) Reduce(ctx context.Context, seed string, reduce Reduction[V], keepUnreachable bool, workspace *graph.TreeWorkspace) (TraversalResult[V], error) {
	result, err := reduce(ctx, r.Graph, seed, workspace)
	if err != nil {
		return TraversalResult[V]{}, err
	}
	if keepUnreachable {
		if err := result.KeepTreeMembers(ctx, r.Graph, workspace); err != nil {
			return TraversalResult[V]{}, err
		}
	}
	r.Graph = result
	return r, nil
}
