package graph

import (
	"math"
	"time"
)

// EdgeKey identifies one directed logical Edge.
type EdgeKey[K comparable] struct {
	Tail K
	Head K
}

// EdgeDetail reports the live weight and expiration at the observed cut.
// Found is false for absent, expired, zero-sum or dangling Edges.
type EdgeDetail struct {
	Weight     float32
	Expiration time.Time
	Found      bool
}

// IsFiniteEdgeSourceWeight reports whether a Put base or Add contribution has
// a finite float32 weight. Derived Edge weights and authoritative receipt
// results can be non-finite.
func IsFiniteEdgeSourceWeight(weight float32) bool {
	return weight >= -math.MaxFloat32 && weight <= math.MaxFloat32
}

// EdgeSummary folds a caller-selected set of sources in canonical float32
// accumulation order. Reads select sources live at their observation time.
// Recovery can also fold retained rows before TTL reclamation.
type EdgeSummary struct {
	Weight    float32   // Sum, including cancellation and non-finite results.
	Count     int       // Number of sources, independent of their weight.
	Earliest  time.Time // First finite deadline, or zero if none can expire.
	Latest    time.Time // Last finite deadline, or zero if none can expire.
	Permanent bool      // At least one source has no deadline.
	Explicit  bool      // At least one source carries an original Add identity.
}

func (s *EdgeSummary) AddSource(weight float32, deadline time.Time, explicit bool) {
	s.Count++
	s.Weight += weight
	s.Explicit = s.Explicit || explicit
	if deadline.IsZero() {
		s.Permanent = true
		return
	}
	if s.Earliest.IsZero() || deadline.Before(s.Earliest) {
		s.Earliest = deadline
	}
	if s.Latest.IsZero() || deadline.After(s.Latest) {
		s.Latest = deadline
	}
}

// Expiration bounds the lifetime of all selected sources. Zero is unbounded
// for a nonempty set containing a permanent source.
func (s *EdgeSummary) Expiration() time.Time {
	if s.Permanent {
		return time.Time{}
	}
	return s.Latest
}

// Reclaimable reports whether dropping the live sources can lose Add dedup
// evidence or change the weight after a future expiry. Cancelling sources
// with different deadlines may stop cancelling before they all expire.
// The caller handles causal floors and endpoint history separately.
func (s *EdgeSummary) Reclaimable() bool {
	if s.Weight != 0 || s.Explicit {
		return false
	}
	return s.Earliest.IsZero() || !s.Permanent && s.Earliest.Equal(s.Latest)
}
