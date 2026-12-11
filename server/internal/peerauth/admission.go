package peerauth

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"time"
)

const MaxRPCLifetime = 30 * time.Second

// Admission is private workload evidence, never a security Principal/Role.
// Its original expiry cannot be extended by membership reload or local state.
type Admission struct {
	store     *Store
	member    Member
	cohort    Cohort
	applied   *appliedMember
	expiresAt time.Time
	startsAt  time.Time
	budget    rpcBudget
}

func (a *Admission) Member() Member       { return a.member }
func (a *Admission) ExpiresAt() time.Time { return a.expiresAt }

// Cohort identifies the captured data topology. Control admissions have a
// zero data cohort. Check still verifies current authority and original expiry.
func (a *Admission) Cohort() Cohort { return a.cohort }

// SamePeer binds two admissions to the same uninterrupted workload membership.
// It grants no authority: callers must still Check both original lifetimes.
func (a *Admission) SamePeer(other *Admission) bool {
	return a != nil && other != nil && a.store != nil &&
		a.store == other.store && a.member == other.member && a.cohort == other.cohort && a.applied == other.applied
}

func (s *Store) Admit(state *tls.ConnectionState, expectedOrigin string) (*Admission, error) {
	started := time.Now()
	if s == nil || state == nil || state.Version < tls.VersionTLS13 || len(state.VerifiedChains) == 0 ||
		len(state.PeerCertificates) == 0 || len(state.PeerCertificates[0].URIs) != 1 {
		return nil, ErrMembership
	}
	leaf := state.PeerCertificates[0]
	identity := leaf.URIs[0].String()
	s.mu.Lock()
	defer s.mu.Unlock()
	now, valid := s.nowLocked()
	if !valid || !s.liveLocked(now) {
		return nil, ErrMembership
	}
	member := s.current.member(identity)
	if member == (Member{}) || member.SPKI != sha256.Sum256(leaf.RawSubjectPublicKeyInfo) ||
		expectedOrigin != "" && expectedOrigin != member.Origin {
		return nil, ErrMembership
	}
	expiry := s.current.manifest.ExpiresAt.Add(-ClockMargin)
	window, err := SelectCertificateWindow(state.VerifiedChains, leaf, s.sampleLow, now)
	if err != nil {
		return nil, err
	}
	chainExpiry, chainStart := window.End, window.Start
	for _, self := range s.options.SelfCertificates {
		if self.End.Before(chainExpiry) {
			chainExpiry = self.End
		}
		if self.Start.After(chainStart) {
			chainStart = self.Start
		}
	}

	for _, bound := range []time.Time{chainExpiry.Add(-ClockMargin), now.Add(MaxRPCLifetime)} {
		if bound.Before(expiry) {
			expiry = bound
		}
	}
	budget, err := newRPCBudget(started, s.sample, now, expiry)
	if err != nil {
		return nil, err
	}
	return &Admission{store: s, member: member, cohort: s.current.cohort, applied: s.appliedMemberLocked(member), expiresAt: expiry, startsAt: chainStart, budget: budget}, nil
}

// AdmissionDiagnostics contains only fixed local categories and the effective
// original RPC budget. It grants no authority and contains no peer identity.
// RemainingKnown is false when a guard rejects before the budget is evaluated,
// or when a native elapsed proof is unavailable or invalid.
type AdmissionDiagnostics struct {
	Reason                  string
	OriginalBudgetRemaining time.Duration
	RemainingKnown          bool
}

func (a *Admission) Check(ctx context.Context) error {
	_, err := a.CheckWithDiagnostics(ctx)
	return err
}

// CheckWithDiagnostics performs the same check as Check, returning observations
// from that one pass. It never resamples time for diagnostics, refreshes an
// admission, or changes the original errors exposed to callers.
func (a *Admission) CheckWithDiagnostics(ctx context.Context) (AdmissionDiagnostics, error) {
	return a.check(ctx, nil)
}

// CheckTimeBounds verifies the original admission and returns the trusted
// interval sampled under the same membership lock. A failed check supplies
// no time evidence.
func (a *Admission) CheckTimeBounds(ctx context.Context) (lower, upper time.Time, err error) {
	var interval [2]time.Time
	_, err = a.check(ctx, &interval)
	return interval[0], interval[1], err
}

func (a *Admission) check(ctx context.Context, interval *[2]time.Time) (AdmissionDiagnostics, error) {
	if a == nil || a.store == nil {
		return AdmissionDiagnostics{Reason: "admission_missing"}, ErrMembership
	}
	if err := ctx.Err(); err != nil {
		reason := "context_done"
		switch err {
		case context.Canceled:
			reason = "context_canceled"
		case context.DeadlineExceeded:
			reason = "context_deadline"
		}
		return AdmissionDiagnostics{Reason: reason}, err
	}
	s := a.store
	s.mu.Lock()
	defer s.mu.Unlock()
	now, valid := s.nowLocked()
	if !valid {
		reason := "time_unavailable"
		if s.faulted {
			reason = "store_faulted"
		}
		return AdmissionDiagnostics{Reason: reason}, ErrMembership
	}
	if s.sampleLow.Before(a.startsAt) {
		return AdmissionDiagnostics{Reason: "certificate_not_started"}, ErrMembership
	}
	if !now.Before(a.expiresAt) {
		return AdmissionDiagnostics{Reason: "admission_expired"}, ErrMembership
	}
	if !s.liveLocked(now) {
		return AdmissionDiagnostics{Reason: "membership_not_live"}, ErrMembership
	}
	if s.current.cohort != a.cohort || s.current.member(a.member.Identity) != a.member ||
		s.appliedMemberLocked(a.member) != a.applied {
		return AdmissionDiagnostics{Reason: "member_changed"}, ErrMembership
	}
	diagnostic, err := a.budget.remainingWithDiagnostics(s.sample, now, a.expiresAt)
	if err == nil && interval != nil {
		*interval = [2]time.Time{s.sampleLow, now}
	}
	return diagnostic, err
}

func (a *Admission) remaining(ctx context.Context) (time.Duration, error) {
	diagnostics, err := a.CheckWithDiagnostics(ctx)
	return diagnostics.OriginalBudgetRemaining, err
}

func (a *Admission) deadline(ctx context.Context) (time.Time, error) {
	scheduled := time.Now()
	remaining, err := a.remaining(ctx)
	if err != nil {
		return time.Time{}, err
	}
	deadline := scheduled.Add(remaining)
	if a.budget.deadline.Before(deadline) {
		deadline = a.budget.deadline
	}
	return deadline, nil
}

// Restrict to the earliest request capability, never mint a new response budget.
func (a *Admission) restrict(prior *Admission) error {
	if !a.SamePeer(prior) {
		return ErrMembership
	}
	budget, err := a.budget.intersect(prior.budget)
	if err != nil {
		return err
	}
	if prior.expiresAt.Before(a.expiresAt) {
		a.expiresAt = prior.expiresAt
	}
	if prior.startsAt.After(a.startsAt) {
		a.startsAt = prior.startsAt
	}
	a.budget = budget
	return nil
}

type admissionContextKey struct{}

func WithAdmission(ctx context.Context, admission *Admission) context.Context {
	return context.WithValue(ctx, admissionContextKey{}, admission)
}

func AdmissionFromContext(ctx context.Context) (*Admission, bool) {
	a, ok := ctx.Value(admissionContextKey{}).(*Admission)
	return a, ok && a != nil
}

type originalResponseAdmissionKey struct{}

// WithResponseAdmission binds an inbound data response to the evidence captured
// by its workload HTTP client. A nil admission removes inherited evidence from
// an unbound response.
func WithResponseAdmission(ctx context.Context, admission *Admission) context.Context {
	if admission == nil && OriginalResponseAdmission(ctx) == nil {
		return ctx
	}
	return context.WithValue(ctx, originalResponseAdmissionKey{}, admission)
}

// OriginalResponseAdmission returns the original outbound workload admission,
// independently of any admission for an incoming HTTP request.
func OriginalResponseAdmission(ctx context.Context) *Admission {
	admission, _ := ctx.Value(originalResponseAdmissionKey{}).(*Admission)
	return admission
}

type expectedResponsePeerKey struct{}

// WithExpectedResponsePeer binds a follow-up request to a previously verified
// responder. The follow-up keeps its own RPC lifetime.
func WithExpectedResponsePeer(ctx context.Context, prior *Admission) context.Context {
	return context.WithValue(ctx, expectedResponsePeerKey{}, prior)
}

func (s *Store) appliedMemberLocked(member Member) *appliedMember {
	// Control keeps its original fixed-profile binding and renewal contract.
	if s.controlBinding != nil {
		return nil
	}
	return s.current.members[member.Identity]
}

// Capture the outbound lifetime before membership/TLS/response setup. This is
// restricted by the verified peer chain as soon as the handshake completes.
func (s *Store) admitOrigin(origin string, started time.Time) (*Admission, error) {
	if s == nil {
		return nil, ErrMembership
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	high, valid := s.nowLocked()
	if !valid || !s.liveLocked(high) {
		return nil, ErrMembership
	}
	var member Member
	for _, candidate := range s.current.manifest.Members {
		if candidate.Origin == origin {
			member = candidate
			break
		}
	}
	if member == (Member{}) || member.Identity == s.options.Self.Identity {
		return nil, ErrMembership
	}
	expiry := s.current.manifest.ExpiresAt.Add(-ClockMargin)
	var start time.Time
	for _, window := range s.options.SelfCertificates {
		if window.Start.After(start) {
			start = window.Start
		}
		if window.End.Add(-ClockMargin).Before(expiry) {
			expiry = window.End.Add(-ClockMargin)
		}
	}
	if high.Add(MaxRPCLifetime).Before(expiry) {
		expiry = high.Add(MaxRPCLifetime)
	}
	budget, err := newRPCBudget(started, s.sample, high, expiry)
	if err != nil {
		return nil, err
	}
	return &Admission{store: s, member: member, cohort: s.current.cohort, applied: s.appliedMemberLocked(member), expiresAt: expiry, startsAt: start, budget: budget}, nil
}
