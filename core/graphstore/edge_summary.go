package graphstore

import "time"

// EdgeSummary describes the set of sources supplied to a fold, independently
// of endpoint liveness and storage residency. For a read, only sources live
// at the admitted observation time participate. Recovery can also summarize
// all retained rows, including expired sources.
type EdgeSummary struct {
	// Earliest and Latest are the first and last finite source deadlines.
	Earliest, Latest time.Time
	// Count distinguishes empty summaries from zero-weight or permanent ones.
	Count int
	// Weight is the float32 sum in canonical source order.
	Weight float32
	// Explicit records whether any source carries a replicated Add identity.
	Explicit bool
	// Permanent records whether any source lacks a deadline.
	Permanent bool
}

// AddSource incorporates one source in the caller's canonical order.
func (s *EdgeSummary) AddSource(weight float32, expiration time.Time, explicit bool) {
	s.Weight += weight
	s.Count++
	s.Explicit = s.Explicit || explicit
	if expiration.IsZero() {
		s.Permanent = true
		return
	}
	if s.Earliest.IsZero() || expiration.Before(s.Earliest) {
		s.Earliest = expiration
	}
	if s.Latest.IsZero() || expiration.After(s.Latest) {
		s.Latest = expiration
	}
}

// Expiration bounds the lifetime of a live summary's sources. It is zero
// for an empty summary or a summary with at least one permanent source.
func (s EdgeSummary) Expiration() time.Time {
	if s.Permanent {
		return time.Time{}
	}
	return s.Latest
}

// Reclaimable reports whether the sum can be discarded without losing a
// replicated identity or a weight that can reappear after a source expires.
// A zero sum with one common lifetime stays zero throughout that lifetime.
// Endpoint and causal-floor policies remain independent.
func (s EdgeSummary) Reclaimable() bool {
	if s.Weight != 0 || s.Explicit {
		return false
	}
	return s.Earliest.IsZero() || !s.Permanent && s.Earliest.Equal(s.Latest)
}

func (s EdgeSummary) detail() EdgeDetail {
	return EdgeDetail{Weight: s.Weight, Expiration: s.Expiration(), Found: s.Weight != 0}
}

func (s EdgeSummary) backupDetail() EdgeDetail {
	return EdgeDetail{Weight: s.Weight, Expiration: s.Latest, Found: s.Weight != 0}
}
