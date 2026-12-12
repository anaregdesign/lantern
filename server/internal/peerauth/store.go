package peerauth

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"errors"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/anaregdesign/lantern/core/filewal"
)

type StoreOptions struct {
	Path   string
	Key    ed25519.PublicKey
	Domain Domain
	Self   Member
	Now    func() time.Time
	// FixedMembers pins a trusted composition's immutable workload topology.
	// A renewal may advance its signed interval, never its members or endpoints.
	// Empty preserves the independent generic membership lifecycle.
	FixedMembers []Member
	// Current data membership uses the same qualified interval as current
	// authority. Now remains only its conservative verifier/deadline adapter.
	TimeBounds       func() (low, high time.Time, err error)
	Time             func() (TimeObservation, error)
	SelfCertificates []CertificateWindow
}

// Store owns one complete signed checkpoint under the existing native path
// lease. No request appends history or renews expiry from a local file.
type Store struct {
	mu          sync.Mutex
	options     StoreOptions
	lease       *filewal.FileWALLease
	current     *membershipSnapshot
	lastWall    time.Time
	faulted     bool
	faultReason string
	// Only the typed control constructor sets this. Legacy Domain remains
	// unchanged; no synthetic OFF/OIDC domain represents control membership.
	controlBinding *[32]byte
	timeBounds     func() (low, high time.Time, err error)
	sample         TimeObservation
	sampleLow      time.Time // Same sample as nowLocked's returned high; owned by mu.
}

type membershipSnapshot struct {
	manifest Manifest
	raw      []byte
	digest   [32]byte
	cohort   Cohort
	members  map[string]*appliedMember
}

// An applied member spans uninterrupted membership across signed data
// rosters. An admission borrows only this identity, never the whole roster.
type appliedMember struct{ member Member }

func (m *membershipSnapshot) member(identity string) Member {
	if current := m.members[identity]; current != nil {
		return current.member
	}
	return Member{}
}

func prepareStore(options StoreOptions) (*Store, error) {
	if !filepath.IsAbs(options.Path) || len(options.Key) != ed25519.PublicKeySize || !options.Domain.valid() ||
		options.Domain.CurrentProfile != "" && (options.TimeBounds == nil || options.Now == nil) {
		return nil, ErrMembership
	}
	options.Key = bytes.Clone(options.Key)
	options.FixedMembers = slices.Clone(options.FixedMembers)
	options.SelfCertificates = slices.Clone(options.SelfCertificates)
	if options.Now == nil {
		options.Now = time.Now
	}
	lease, err := filewal.AcquireFileWALLease(options.Path)
	if err != nil {
		return nil, err
	}
	s := &Store{options: options, lease: lease, timeBounds: options.TimeBounds}
	if s.timeBounds == nil && s.options.Time == nil {
		s.lastWall = options.Now()
	}
	return s, nil
}

// CreateStore is explicit genesis and never overwrites a partial/existing cut.
// ResumeStore is mandatory for a previously initialized deployment path.
func CreateStore(options StoreOptions, raw []byte) (*Store, error) {
	m, err := decodeManifest(raw, options.Key, options.Domain)
	if err != nil {
		return nil, err
	}
	if len(options.FixedMembers) != 0 && !slices.Equal(m.Members, options.FixedMembers) {
		return nil, ErrMembership
	}
	s, err := prepareStore(options)
	if err != nil {
		return nil, err
	}
	now, valid := s.nowLocked()
	if !valid || !s.manifestLiveLocked(m, now) || !s.selfLiveLocked(now) {
		return nil, errors.Join(ErrMembership, s.Close())
	}
	if err := writeCheckpoint(options.Path, raw, true); err != nil {
		return nil, errors.Join(err, s.Close())
	}
	s.current = snapshot(m, raw, nil)
	return s, nil
}

func ResumeStore(options StoreOptions) (*Store, error) {
	s, err := prepareStore(options)
	if err != nil {
		return nil, err
	}
	raw, err := readCheckpoint(options.Path)
	if err != nil {
		return nil, errors.Join(err, s.Close())
	}
	m, err := decodeManifest(raw, options.Key, options.Domain)
	if err != nil {
		return nil, errors.Join(err, s.Close())
	}
	if len(s.options.FixedMembers) != 0 && !slices.Equal(m.Members, s.options.FixedMembers) {
		return nil, errors.Join(ErrMembership, s.Close())
	}
	// Expired signed state retains its version floor while accepting no peers.
	// A fresh operator-signed higher revision may restore membership serving.
	s.current = snapshot(m, raw, nil)
	return s, nil
}

func snapshot(m Manifest, raw []byte, previous *membershipSnapshot) *membershipSnapshot {
	cohort := m.Cohort()
	if previous != nil && previous.cohort != cohort {
		previous = nil
	}
	result := &membershipSnapshot{manifest: m, raw: bytes.Clone(raw), digest: sha256.Sum256(raw),
		cohort: cohort, members: make(map[string]*appliedMember, len(m.Members))}
	for _, member := range m.Members {
		var current *appliedMember
		if previous != nil {
			current = previous.members[member.Identity]
		}
		if current == nil || current.member != member {
			current = &appliedMember{member: member}
		}
		result.members[member.Identity] = current
	}
	return result
}

func (s *Store) nowLocked() (time.Time, bool) {
	if s.controlBinding != nil && s.lease.WithPath(func(string) error { return nil }) != nil {
		s.faultLocked("checkpoint_ownership")
	}
	s.sample = nil
	if s.options.Time != nil {
		observation, err := s.options.Time()
		if err != nil || observation == nil {
			return time.Time{}, false
		}
		low, high := observation.Bounds()
		if low.IsZero() || high.IsZero() || low.After(high) {
			return time.Time{}, false
		}
		s.sample, s.sampleLow, s.lastWall = observation, low, high
		return high, !s.faulted
	}
	if s.timeBounds != nil {
		low, high, err := s.timeBounds()
		if err != nil || low.IsZero() || high.IsZero() || low.After(high) {
			return time.Time{}, false
		}
		// A tighter honest interval may lower its high endpoint. The native
		// producer, rather than that endpoint, detects counter/epoch rollback.
		s.sampleLow, s.lastWall = low, high
		return high, !s.faulted
	}
	now := s.options.Now()
	s.sampleLow = now
	if now.UnixNano() < s.lastWall.UnixNano() {
		s.faultLocked("clock_rollback")
	}
	s.lastWall = now
	return now, !s.faulted
}

func (s *Store) faultLocked(reason string) {
	if !s.faulted {
		s.faulted, s.faultReason = true, reason
	}
}

// FaultReason returns a fixed private diagnostic category for an already
// latched fault. Inspection neither samples time nor changes serving authority.
func (s *Store) FaultReason() string {
	if s == nil {
		return "unavailable"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.faulted {
		return "none"
	}
	return s.faultReason
}

// FixedMemberCount reports original trusted composition, not a currently live
// peer count. It grants no membership authority and never samples time.
func (s *Store) FixedMemberCount() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.options.FixedMembers)
}

func (s *Store) liveLocked(now time.Time) bool {
	return s.rosterLiveLocked(now) && s.localMemberSelectedLocked()
}

func (s *Store) rosterLiveLocked(now time.Time) bool {
	return s.current != nil && s.manifestLiveLocked(s.current.manifest, now) && s.selfLiveLocked(now)
}

func (s *Store) localMemberSelectedLocked() bool {
	self := s.options.Self
	return self == (Member{}) || s.current.member(self.Identity) == self
}

func (s *Store) selfLiveLocked(high time.Time) bool {
	for _, window := range s.options.SelfCertificates {
		if !window.Valid(s.sampleLow, high) {
			return false
		}
	}
	return true
}

func (s *Store) manifestLiveLocked(m Manifest, high time.Time) bool {
	return manifestLive(m, high) && (s.timeBounds == nil && s.options.Time == nil || !s.sampleLow.Before(m.IssuedAt))
}

func (s *Store) Apply(raw []byte) error {
	return s.ApplyWithPeerObservation(raw, nil)
}

// ApplyWithPeerObservation informs a local observer after a new signed roster
// is durably applied and before another Store operation can observe it. The
// callback must not call the Store and is never invoked for a refused update.
func (s *Store) ApplyWithPeerObservation(raw []byte, observe func(peers []Member, localLive bool)) error {
	if s == nil {
		return ErrMembership
	}
	m, err := decodeManifest(raw, s.options.Key, s.options.Domain)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.options.FixedMembers) != 0 && !slices.Equal(m.Members, s.options.FixedMembers) {
		s.faultLocked("membership_topology")
		return ErrMembership
	}
	now, valid := s.nowLocked()
	if !valid || !s.manifestLiveLocked(m, now) {
		return ErrMembership
	}
	if m.Version == s.current.manifest.Version && bytes.Equal(raw, s.current.raw) {
		return nil
	}
	previousCohort, nextCohort := s.current.cohort, m.Cohort()
	if m.Version <= s.current.manifest.Version || nextCohort.Revision < previousCohort.Revision ||
		nextCohort.Revision == previousCohort.Revision && nextCohort != previousCohort {
		return ErrMembership
	}
	if err := writeCheckpoint(s.options.Path, raw, false); err != nil {
		s.faultLocked("checkpoint_failure")
		return errors.Join(ErrMembership, err)
	}
	previous := s.current
	if self := s.options.Self; self != (Member{}) &&
		(previous.member(self.Identity) != self || !slices.Contains(m.Members, self)) {
		// Existing admissions also lose continuity when this endpoint
		// leaves the signed roster, even if their remote member stays.
		previous = nil
	}
	s.current = snapshot(m, raw, previous)
	if observe != nil {
		observe(s.appliedPeersLocked(), s.liveLocked(now))
	}
	return nil
}

func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.faultLocked("closed")
	return s.lease.Close()
}

func (s *Store) Member(identity string) (Member, time.Time, error) {
	if s == nil {
		return Member{}, time.Time{}, ErrMembership
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now, valid := s.nowLocked()
	if !valid || !s.liveLocked(now) {
		return Member{}, time.Time{}, ErrMembership
	}
	member := s.current.member(identity)
	if member == (Member{}) {
		return Member{}, time.Time{}, ErrMembership
	}
	return member, s.current.manifest.ExpiresAt.Add(-ClockMargin), nil
}

// LiveCohort returns the current, self-admitted data cohort. The complete
// signed checkpoint restores this identity after process restart.
func (s *Store) LiveCohort() (Cohort, error) {
	if s == nil || s.controlBinding != nil {
		return Cohort{}, ErrMembership
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now, valid := s.nowLocked()
	if !valid || !s.liveLocked(now) {
		return Cohort{}, ErrMembership
	}
	return s.current.cohort, nil
}

// CheckLocalTimeBounds joins the configured local data workload, cohort,
// roster lease, certificate validity and one trusted-time observation. The
// returned values describe this check, not an admission for a later event.
func (s *Store) CheckLocalTimeBounds(ctx context.Context) (Member, Cohort, time.Time, time.Time, error) {
	if s == nil || s.controlBinding != nil || s.options.Self == (Member{}) {
		return Member{}, Cohort{}, time.Time{}, time.Time{}, ErrMembership
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Member{}, Cohort{}, time.Time{}, time.Time{}, err
	}
	high, valid := s.nowLocked()
	if !valid || !s.liveLocked(high) {
		return Member{}, Cohort{}, time.Time{}, time.Time{}, ErrMembership
	}
	return s.options.Self, s.current.cohort, s.sampleLow, high, nil
}

func (s *Store) Domain() Domain { return s.options.Domain }

func (s *Store) wireProfile() (string, [32]byte) {
	if s.controlBinding != nil {
		return ControlHeader, *s.controlBinding
	}
	return DomainHeader, s.Domain().Digest()
}

// AppliedPeers returns the last successfully applied signed roster for observer
// cleanup. It does not check liveness or grant authority. A failed reload
// leaves this roster unchanged.
func (s *Store) AppliedPeers() []Member {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.appliedPeersLocked()
}

func (s *Store) appliedPeersLocked() []Member {
	if self := s.options.Self; self != (Member{}) && s.current.member(self.Identity) != self {
		return nil
	}
	peers := make([]Member, 0, len(s.current.manifest.Members))
	for _, member := range s.current.manifest.Members {
		if member.Identity != s.options.Self.Identity {
			peers = append(peers, member)
		}
	}
	return peers
}

func (s *Store) Origins() ([]string, error) {
	return s.origins(false)
}

// PumpOrigins is for worker scheduling, not authorization. A live signed
// roster that excludes the enrolled local member schedules no workers.
// Unavailable, faulted, or expired membership still returns an error.
func (s *Store) PumpOrigins() ([]string, error) {
	return s.origins(true)
}

func (s *Store) origins(withdrawalMeansEmpty bool) ([]string, error) {
	if s == nil {
		return nil, ErrMembership
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now, valid := s.nowLocked()
	if !valid || !s.rosterLiveLocked(now) {
		return nil, ErrMembership
	}
	if !s.localMemberSelectedLocked() {
		if withdrawalMeansEmpty {
			return nil, nil
		}
		return nil, ErrMembership
	}
	result := make([]string, 0, len(s.current.manifest.Members))
	for _, member := range s.current.manifest.Members {
		if member.Identity != s.options.Self.Identity {
			result = append(result, member.Origin)
		}
	}
	return result, nil
}

// MemberAtOrigin is a local, current operator membership lookup. No network
// discovery or caller-owned identity can expand this set.
func (s *Store) MemberAtOrigin(origin string) (Member, time.Time, error) {
	if s == nil {
		return Member{}, time.Time{}, ErrMembership
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now, valid := s.nowLocked()
	if !valid || !s.liveLocked(now) {
		return Member{}, time.Time{}, ErrMembership
	}
	for _, member := range s.current.manifest.Members {
		if member.Origin == origin {
			return member, s.current.manifest.ExpiresAt.Add(-ClockMargin), nil
		}
	}
	return Member{}, time.Time{}, ErrMembership
}
