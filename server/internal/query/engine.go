// Package query owns bounded search execution and retained result paging.
// Storage publication and authorization remain with the caller's Reader.
package query

import (
	"context"
	"errors"
	"sync/atomic"

	"golang.org/x/sync/semaphore"
)

// Engine owns one endpoint's search configuration, admission gate and cursor
// sessions. Construct it before serving requests; its execution methods are
// safe for concurrent use.
type Engine[Hit comparable] struct {
	limits            Limits
	configFingerprint string
	gate              *semaphore.Weighted
	sessions          *searchSessionStore[Hit]
}

func New[Hit comparable](limits Limits, hits HitOwnership[Hit]) *Engine[Hit] {
	limits = NormalizeLimits(limits)
	engine := &Engine[Hit]{
		limits:            limits,
		configFingerprint: ConfigFingerprint(limits),
		sessions:          newSearchSessionStore(limits, &searchSessionWorkspace{}, hits),
	}
	if limits.MaxInFlight > 0 {
		engine.gate = semaphore.NewWeighted(int64(limits.MaxInFlight))
	}
	return engine
}

// WithRequestPolicy builds an unpublished engine for a new managed policy.
// Local admission and workspace limits are unchanged, so in-flight work
// keeps drawing from the same endpoint budget across policy versions.
func (s *Engine[Hit]) WithRequestPolicy(policy RequestPolicy) (*Engine[Hit], error) {
	limits, fingerprint, err := policy.Resolve(s.limits)
	if err != nil {
		return nil, err
	}
	return &Engine[Hit]{
		limits:            limits,
		configFingerprint: fingerprint,
		gate:              s.gate,
		sessions:          newSearchSessionStore(limits, s.sessions.workspace, s.sessions.hits),
	}, nil
}

// RetireCursorSessions releases the old engine's retained sessions after the
// owner replaces it. Work already admitted may finish and release its charge.
func (s *Engine[Hit]) RetireCursorSessions() {
	s.sessions.retire()
}

// Limits returns a value copy of the effective, normalized configuration.
func (s *Engine[Hit]) Limits() Limits {
	if s == nil {
		return Limits{}
	}
	return s.limits
}

// ConfigFingerprint is shared by status discovery, peer compatibility and
// signed cursor validation.
func (s *Engine[Hit]) ConfigFingerprint() string {
	if s == nil {
		return ConfigFingerprint(Limits{})
	}
	return s.configFingerprint
}

type freshSearchAdmissionKey struct{}

type freshSearchAdmission[Hit comparable] struct {
	engine *Engine[Hit]
	state  atomic.Uint32
}

const (
	freshSearchReserved uint32 = iota
	freshSearchClaimed
	freshSearchReleased
)

func searchAdmissionSaturated() error {
	return searchFailure(AdmissionSaturated, errors.New("search admission capacity is saturated"))
}

// ReserveFreshSearchWait charges a public request before it waits for an
// active Snapshot install. The caller owns release through the public call,
// and one fresh execution on this engine may claim the same charge.
func (s *Engine[Hit]) ReserveFreshSearchWait(ctx context.Context, request Request) (context.Context, func(), error) {
	if err := ctx.Err(); err != nil {
		return ctx, nil, searchFailure(ContextFailure, err)
	}
	if s.gate == nil {
		return ctx, nil, nil
	}
	if !s.gate.TryAcquire(1) {
		// Invalid or disabled Search requests have priority over admission
		// pressure, as in the ordinary fresh execution path.
		if _, _, _, err := s.validateSearch(request, &Observation{}); err != nil {
			return ctx, nil, err
		}
		return ctx, nil, searchAdmissionSaturated()
	}
	admission := &freshSearchAdmission[Hit]{engine: s}
	return context.WithValue(ctx, freshSearchAdmissionKey{}, admission), func() {
		if admission.state.Swap(freshSearchReleased) != freshSearchReleased {
			s.gate.Release(1)
		}
	}, nil
}

func (s *Engine[Hit]) claimFreshSearchWait(ctx context.Context) bool {
	admission, _ := ctx.Value(freshSearchAdmissionKey{}).(*freshSearchAdmission[Hit])
	return admission != nil && admission.engine == s && admission.state.CompareAndSwap(freshSearchReserved, freshSearchClaimed)
}
