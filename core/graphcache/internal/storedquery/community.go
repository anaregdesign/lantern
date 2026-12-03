package storedquery

import (
	"context"
	"fmt"
	"iter"
	"slices"
	"strings"
	"time"

	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graph/traversal"
	"github.com/anaregdesign/lantern/core/graphcache/internal/queryscope"
	"github.com/anaregdesign/lantern/core/graphstore"
)

// Community extracts a weighted community from the pinned graph.
// The sweep streams adjacency and keeps only weights for possible members.
func (r *Traversal[V]) Community(ctx context.Context, seed, headPrefix string, maxSize int, alpha, epsilon float64) (*graph.Graph[string, V], map[string]map[string]time.Time, error) {
	g := graph.NewGraph[string, V]()
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if !r.scope.Vertex(seed) {
		return g, nil, nil
	}
	value, present, err := r.vertex(seed)
	if err != nil || !present {
		return g, nil, err
	}
	mass, cached, err := r.pageRankMass(ctx, seed, headPrefix, alpha, epsilon)
	if err != nil {
		return nil, nil, err
	}
	touched := make([]string, 0, len(mass))
	for key, score := range mass {
		if score <= 0 {
			continue
		}
		touched = append(touched, key)
	}
	slices.Sort(touched)
	// A prefix-exempt seed can add a back-edge to the sweep that was not
	// eligible for forward-push. Its tail needs the wider range scan.
	seedMatches := strings.HasPrefix(seed, headPrefix)
	sweepRow := func(tail string) (storedPPRRow, bool) {
		row, ok := cached[tail]
		return row, ok && (seedMatches || !r.scope.Edge(tail, seed))
	}
	outgoing := func(tail string) iter.Seq2[traversal.Edge[string], error] {
		if row, ok := sweepRow(tail); ok {
			return row.Edges
		}
		return positiveEdges(r.scoredOutgoing(tail, 0, r.outgoingRanges(ctx, tail, r.communityRanges(tail, headPrefix, seed), nil)))
	}
	degrees := make(map[string]float64, len(touched))
	var volume float64
	for _, tail := range touched {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		row, ok := sweepRow(tail)
		degree := row.Weight
		if !ok {
			degree = 0
			for edge, err := range outgoing(tail) {
				if err != nil {
					return nil, nil, err
				}
				degree += edge.Weight
			}
		}
		degrees[tail] = degree
		volume += degree
	}
	selected, err := traversal.SweepCommunity(seed, maxSize, touched, mass, degrees, volume, func(tail string) iter.Seq2[traversal.Edge[string], error] {
		if _, touched := degrees[tail]; !touched {
			return traversal.EdgesFromSlice[string](nil)
		}
		return outgoing(tail)
	})
	if err != nil {
		return nil, nil, err
	}
	g.Vertices[seed] = value
	for _, member := range selected {
		if member == seed {
			continue
		}
		value, found, err := r.vertex(member)
		if err != nil {
			return nil, nil, err
		}
		if !found {
			return nil, nil, fmt.Errorf("%w: missing Vertex payload for a community member", graphstore.ErrInvalidRow)
		}
		g.Vertices[member] = value
	}
	keep := func(head string) bool {
		_, member := g.Vertices[head]
		return member
	}
	expirations := make(map[string]map[string]time.Time)
	for _, tail := range selected {
		var weights map[string]float32
		var deadlines map[string]time.Time
		for edge, err := range r.scoredOutgoing(tail, 0, r.outgoingRanges(ctx, tail, r.communityRanges(tail, headPrefix, seed), keep)) {
			if err != nil {
				return nil, nil, err
			}
			if edge.Detail.Weight <= 0 {
				continue
			}
			if weights == nil {
				weights = make(map[string]float32)
				deadlines = make(map[string]time.Time)
			}
			weights[edge.Key.Head] = edge.Detail.Weight
			deadlines[edge.Key.Head] = edge.Detail.Expiration
		}
		if weights != nil {
			g.Edges[tail], expirations[tail] = weights, deadlines
		}
	}
	return g, expirations, ctx.Err()
}

// The forward-push prefix excludes nonmatching heads. The subsequent sweep
// and induced graph also admit a permitted edge back to the seed.
func (r *Traversal[V]) communityRanges(tail, prefix, seed string) iter.Seq[queryscope.KeyRange] {
	ranges := r.scope.Ranges(prefix, true, false)
	if strings.HasPrefix(seed, prefix) || !r.scope.Edge(tail, seed) {
		return ranges
	}
	anchor := queryscope.KeyRange{Lower: seed, Upper: seed + "\x00"}
	return func(yield func(queryscope.KeyRange) bool) {
		if seed < prefix && !yield(anchor) {
			return
		}
		for interval := range ranges {
			if !yield(interval) {
				return
			}
		}
		if seed >= prefix {
			yield(anchor)
		}
	}
}
