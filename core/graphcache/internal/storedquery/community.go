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

const (
	communityMassEntryBytes   = 96
	communityDegreeEntryBytes = 96
	communityCachedRowBytes   = 128
	communityPrefixEntryBytes = 192 // membership and frontier-weight maps
)

// Community extracts a weighted community from the pinned graph.
// The sweep streams adjacency and keeps only weights for possible members.
func (r *Traversal[V]) Community(ctx context.Context, seed, headPrefix string, maxSize int, alpha, epsilon float64) (*graph.Graph[string, V], map[string]map[string]time.Time, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if !r.scope.Vertex(seed) {
		return graph.NewGraph[string, V](), nil, nil
	}
	value, present, err := r.vertex(seed)
	if err != nil || !present {
		return graph.NewGraph[string, V](), nil, err
	}
	selected, keyBytes, err := r.communityMembers(ctx, seed, headPrefix, maxSize, alpha, epsilon)
	if err != nil {
		return nil, nil, err
	}
	result := traversalGraphBytes + uint64(len(selected))*traversalVertexBytes + keyBytes
	slots := uint64(cap(selected)) * traversalKeySlotBytes
	if err := chargeWorkspace(ctx, r.reserveWork, result+slots, result+slots); err != nil {
		return nil, nil, err
	}
	g := &graph.Graph[string, V]{Vertices: make(map[string]V, len(selected)), Edges: make(map[string]map[string]float32)}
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
			growth := traversalEdgeBytes + uint64(len(edge.Key.Head))
			if weights == nil {
				growth += traversalRowBytes
			}
			if err := chargeWorkspace(ctx, r.reserveWork, result+slots+growth, result+slots+growth); err != nil {
				return nil, nil, err
			}
			if weights == nil {
				weights = make(map[string]float32)
				deadlines = make(map[string]time.Time)
			}
			weights[edge.Key.Head], deadlines[edge.Key.Head] = edge.Detail.Weight, edge.Detail.Expiration
			result += growth
		}
		if weights != nil {
			g.Edges[tail], expirations[tail] = weights, deadlines
		}
	}
	err = ctx.Err()
	if err == nil && r.retainWorkResult != nil {
		r.retainWorkResult(result)
	}
	return g, expirations, err
}

// Keep only the selected member keys after the sweep. The full mass, degree,
// cached adjacency and ordering workspaces end before result hydration.
func (r *Traversal[V]) communityMembers(ctx context.Context, seed, headPrefix string, maxSize int, alpha, epsilon float64) ([]string, uint64, error) {
	mass, cached, err := r.pageRankMass(ctx, seed, headPrefix, alpha, epsilon)
	if err != nil {
		return nil, 0, err
	}
	working := uint64(maxStoredPPRBytes-cached.bytesLeft) + uint64(len(cached.rows))*communityCachedRowBytes
	count := 0
	for key, score := range mass {
		working += communityMassEntryBytes + uint64(len(key))
		if score <= 0 {
			continue
		}
		count++
	}
	working += uint64(count) * (traversalKeySlotBytes + communityDegreeEntryBytes)
	if err := chargeWorkspace(ctx, r.reserveWork, working, working); err != nil {
		return nil, 0, err
	}
	touched := make([]string, 0, count)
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
		row, ok := cached.rows[tail]
		return row, ok && (seedMatches || !r.scope.Edge(tail, seed))
	}
	outgoing := func(tail string) iter.Seq2[traversal.Edge[string], error] {
		if row, ok := sweepRow(tail); ok {
			return row.Edges
		}
		return positiveEdges(r.scoredOutgoing(tail, 0, r.outgoingRanges(ctx, tail, r.communityRanges(tail, headPrefix, seed), nil)))
	}
	degrees := make(map[string]float64, count)
	var volume float64
	for _, tail := range touched {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		row, ok := sweepRow(tail)
		degree := row.Weight
		if !ok {
			degree = 0
			for edge, err := range outgoing(tail) {
				if err != nil {
					return nil, 0, err
				}
				degree += edge.Weight
			}
		}
		degrees[tail] = degree
		volume += degree
	}
	selected, err := traversal.SweepCommunityWithWorkspace(seed, maxSize, touched, mass, degrees, volume, func(tail string) iter.Seq2[traversal.Edge[string], error] {
		if _, touched := degrees[tail]; !touched {
			return traversal.EdgesFromSlice[string](nil)
		}
		return outgoing(tail)
	}, func(orderSlots, prefixEntries int) error {
		bytes := working + uint64(orderSlots)*traversalKeySlotBytes + uint64(prefixEntries)*communityPrefixEntryBytes
		return chargeWorkspace(ctx, r.reserveWork, bytes, bytes)
	})
	if err != nil {
		return nil, 0, err
	}
	var keyBytes uint64
	for _, key := range selected {
		keyBytes += uint64(len(key))
	}
	slots := uint64(len(selected)) * traversalKeySlotBytes
	peak := working + uint64(cap(selected))*traversalKeySlotBytes
	if cap(selected) != len(selected) {
		peak += slots
	}
	if err := chargeWorkspace(ctx, r.reserveWork, max(peak, slots+keyBytes), slots+keyBytes); err != nil {
		return nil, 0, err
	}
	if cap(selected) != len(selected) {
		keys := make([]string, len(selected))
		copy(keys, selected)
		selected = keys
	}
	return selected, keyBytes, nil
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
