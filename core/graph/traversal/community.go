package traversal

import (
	"fmt"
	"iter"
	"math"
	"sort"
)

// SweepCommunity shares the conductance selection across RAM and stored
// graph views. Only heads that can join this sweep need a retained boundary
// weight; all other edges still contribute to the cut.
func SweepCommunity[S comparable](seed S, maxSize int, touched []S, p, dw map[S]float64, volTouched float64, outgoing func(S) iter.Seq2[Edge[S], error]) ([]S, error) {
	return SweepCommunityWithWorkspace(seed, maxSize, touched, p, dw, volTouched, outgoing, nil)
}

// SweepCommunityWithWorkspace admits the order backing and the bounded prefix
// maps before each allocation. During prefix admission the order is still live.
func SweepCommunityWithWorkspace[S comparable](seed S, maxSize int, touched []S, p, dw map[S]float64, volTouched float64,
	outgoing func(S) iter.Seq2[Edge[S], error], reserve func(orderSlots, prefixEntries int) error,
) ([]S, error) {
	// Sweep order: p(v)/max(d_w(v),1) descending, ties by ascending key; the
	// seed is forced to position 0 so it is a member of every prefix.
	slots := len(touched) + 1
	if reserve != nil {
		if err := reserve(slots, 0); err != nil {
			return nil, err
		}
	}
	order := make([]S, 1, slots)
	order[0] = seed
	for _, v := range touched {
		if v != seed {
			order = append(order, v)
		}
	}
	ranked := order[1:]
	rate := func(v S) float64 { return p[v] / math.Max(dw[v], 1) }
	sort.Slice(ranked, func(i, j int) bool {
		ri, rj := rate(ranked[i]), rate(ranked[j])
		if ri != rj {
			return ri > rj
		}
		return LessKey(ranked[i], ranked[j])
	})

	// Incremental sweep. members is the growing prefix S; frontierWeight[x]
	// aggregates Σ_{u∈S} w(u→x) for x∉S so admitting x later removes its
	// incoming boundary weight from cut in O(1).
	limit := len(order)
	if maxSize > 0 && maxSize < limit {
		limit = maxSize
	}
	if reserve != nil {
		if err := reserve(slots, limit); err != nil {
			return nil, err
		}
	}
	// Presence identifies a candidate. The ordered keys also let the sweep
	// keep using their backing instead of retaining newly streamed keys.
	members := make(map[S]int, limit)
	for i, key := range order[:limit] {
		if _, seen := members[key]; !seen {
			members[key] = i
		}
	}
	frontierWeight := make(map[S]float64, limit)
	var cut, vol float64
	bestPhi := math.Inf(1)
	bestLen := 0
	var previousPhi float64
	nonIncreasing, nonDecreasing := true, true
	for i := 0; i < limit; i++ {
		v := order[i]
		cut -= frontierWeight[v]
		delete(frontierWeight, v)
		for edge, err := range outgoing(v) {
			if err != nil {
				return nil, err
			}
			position, candidate := members[edge.Head]
			if candidate && position <= i {
				continue
			}
			cut += edge.Weight
			if candidate {
				frontierWeight[order[position]] += edge.Weight
			}
		}
		vol += dw[v]

		denom := math.Min(vol, volTouched-vol)
		var phi float64
		switch {
		case denom <= 0:
			// The prefix swallowed (at least) the whole touched volume — the
			// trivial "everything" cut. Score it +Inf so the sweep can never
			// select the full universe just because its boundary vanished.
			phi = math.Inf(1)
		case cut == 0:
			// A closed prefix (no boundary at all) is a perfect community.
			phi = 0
		default:
			phi = cut / denom
		}
		if i > 0 {
			if phi > previousPhi {
				nonIncreasing = false
			}
			if phi < previousPhi {
				nonDecreasing = false
			}
		}
		previousPhi = phi
		if phi < bestPhi {
			bestPhi = phi
			bestLen = i + 1
		}
	}

	// Degenerate sweep → fall back to top-maxSize by mass so behaviour
	// degrades to the PPR arm's selection. Degenerate means: too few touched
	// vertices to define a boundary, or a monotone conductance profile (no
	// interior minimum to call the community edge).
	selected := order[:max(bestLen, 1)]
	if len(touched) < 3 || limit < 3 || nonIncreasing || nonDecreasing {
		// Deterministic mass ranking: (p desc, key asc). The pq.Top helper
		// breaks score ties arbitrarily, which would make tied memberships
		// flap across runs — the sweep's determinism contract covers the
		// fallback too.
		// Restore the original input order before applying the alternative
		// comparator on the same backing.
		ranked = ranked[:0]
		for _, v := range touched {
			if v != seed {
				ranked = append(ranked, v)
			}
		}
		sort.Slice(ranked, func(i, j int) bool {
			if p[ranked[i]] != p[ranked[j]] {
				return p[ranked[i]] > p[ranked[j]]
			}
			return LessKey(ranked[i], ranked[j])
		})
		selected = order[:limit]
	}

	return selected, nil
}

// LessKey orders string keys lexicographically. Other comparable keys use
// the same ordering over their formatted representation.
func LessKey[S comparable](a, b S) bool {
	if aString, ok := any(a).(string); ok {
		if bString, ok := any(b).(string); ok {
			return aString < bString
		}
	}
	return fmt.Sprint(a) < fmt.Sprint(b)
}
