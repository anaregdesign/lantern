package dataruntime

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/server/internal/query"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
)

type SearchRequestPolicy = query.RequestPolicy

func SearchRequestPolicyFromLimits(limits SearchLimits) SearchRequestPolicy {
	return query.RequestPolicyFromLimits(limits)
}

// SearchPolicyVersion binds a managed generation to the complete resolved
// compatibility contract, including excluded local index/session settings.
type SearchPolicyVersion struct {
	Generation  uint64
	Fingerprint string
}

type SearchPolicySnapshot struct {
	Version SearchPolicyVersion
	Policy  SearchRequestPolicy
}

// SearchPolicyAuthority reads the certified desired version from the request's
// current private admission. It must fail closed when that admission is absent,
// stale or unavailable. It is independent of query limits and ACL compilation.
// Nil is reserved for explicitly environment-owned operation.
type SearchPolicyAuthority interface {
	DesiredSearchPolicy(context.Context) (SearchPolicyVersion, error)
}

type searchPolicyEngine struct {
	snapshot SearchPolicySnapshot
	engine   *searchEngine
}

type searchPolicyState struct {
	desired     SearchPolicySnapshot
	effective   *searchPolicyEngine
	invalidated chan struct{}
}

func newSearchPolicyState(desired SearchPolicySnapshot, effective *searchPolicyEngine) *searchPolicyState {
	return &searchPolicyState{desired: desired, effective: effective, invalidated: make(chan struct{})}
}

// SearchPolicyStatus reports the installed engine separately from its staged
// desired settings. Committing a policy alone never reports it applied.
type SearchPolicyStatus struct {
	Desired        SearchPolicySnapshot
	Effective      SearchPolicySnapshot
	PendingRestart bool
}

// SearchPolicyOwner replaces complete query engines while retaining the same
// graph/index Reader and endpoint admission budgets. Old requests pin their
// immutable settings; replacing a policy retires its former cursor sessions.
type SearchPolicyOwner struct {
	baseline  query.Limits
	authority SearchPolicyAuthority
	state     atomic.Pointer[searchPolicyState]
	restartMu sync.Mutex // serializes engine installation and retirement
}

// ResolveSearchPolicy is read-only candidate preflight against the exact local
// baseline. Use its full fingerprint in the native fixed-cohort proof.
func ResolveSearchPolicy(baseline SearchLimits, generation uint64, policy SearchRequestPolicy) (SearchPolicySnapshot, error) {
	_, fingerprint, err := policy.Resolve(baseline)
	if err != nil {
		return SearchPolicySnapshot{}, err
	}
	return SearchPolicySnapshot{Version: SearchPolicyVersion{generation, fingerprint}, Policy: policy}, nil
}

func NewSearchPolicyOwner(baseline SearchLimits, initial SearchPolicySnapshot, authority SearchPolicyAuthority) (*SearchPolicyOwner, error) {
	resolved, fingerprint, err := initial.Policy.Resolve(baseline)
	if err != nil {
		return nil, err
	}
	if initial.Version.Fingerprint != fingerprint {
		return nil, errors.New("search policy local compatibility fingerprint mismatch")
	}
	owner := &SearchPolicyOwner{baseline: baseline, authority: authority}
	owner.state.Store(newSearchPolicyState(initial, &searchPolicyEngine{initial, newSearchEngine(resolved)}))
	return owner, nil
}

// NewBootstrapSearchPolicyOwner preserves an actual normalized legacy engine
// baseline at generation zero. Unmanageable startup values are not silently
// replaced; every managed candidate still passes the strict resolver.
func NewBootstrapSearchPolicyOwner(actual SearchLimits, authority SearchPolicyAuthority) (*SearchPolicyOwner, error) {
	engine := newSearchEngine(actual)
	if engine.Limits() != actual {
		return nil, errors.New("search bootstrap must use actual normalized engine inputs")
	}
	initial := SearchPolicySnapshot{Version: SearchPolicyVersion{Fingerprint: engine.ConfigFingerprint()}, Policy: query.RequestPolicyFromLimits(actual)}
	owner := &SearchPolicyOwner{baseline: actual, authority: authority}
	owner.state.Store(newSearchPolicyState(initial, &searchPolicyEngine{initial, engine}))
	return owner, nil
}

// SearchPolicyInstallation is an opaque identity for one exact installed
// owner/engine pair. It certifies composition only, never request authority.
type SearchPolicyInstallation struct {
	owner     *SearchPolicyOwner
	effective *searchPolicyEngine
}

func (s *Executor) UsesSearchPolicyOwner(owner *SearchPolicyOwner) bool {
	return s != nil && owner != nil && s.searchPolicies == owner
}

func (s *Executor) HasSearchPolicyOwner() bool { return s != nil && s.searchPolicies != nil }

func (s *Executor) CaptureSearchPolicyInstallation(owner *SearchPolicyOwner) (SearchPolicyInstallation, bool) {
	if !s.UsesSearchPolicyOwner(owner) {
		return SearchPolicyInstallation{}, false
	}
	return SearchPolicyInstallation{owner, owner.state.Load().effective}, true
}

func (s *Executor) UsesSearchPolicyInstallation(installation SearchPolicyInstallation) bool {
	return s.UsesSearchPolicyOwner(installation.owner) && installation.effective != nil && installation.owner.state.Load().effective == installation.effective
}

func (o *SearchPolicyOwner) Status() SearchPolicyStatus {
	state := o.state.Load()
	return SearchPolicyStatus{state.desired, state.effective.snapshot, state.desired != state.effective.snapshot}
}

func (o *SearchPolicyOwner) SearchConfigFingerprint() string {
	return o.state.Load().effective.engine.ConfigFingerprint()
}

// StageDesired records a verified committed policy without applying it. New
// Search RPCs remain unavailable until an explicit engine restart is complete.
func (o *SearchPolicyOwner) StageDesired(next SearchPolicySnapshot) error {
	_, fingerprint, err := next.Policy.Resolve(o.baseline)
	if err != nil {
		return err
	}
	if next.Version.Fingerprint != fingerprint {
		return errors.New("search policy local compatibility fingerprint mismatch")
	}
	for {
		previous := o.state.Load()
		if next.Version.Generation < previous.desired.Version.Generation || next.Version.Generation == previous.desired.Version.Generation && next != previous.desired {
			return errors.New("search desired generation conflict")
		}
		if next == previous.desired {
			return nil
		}
		if o.state.CompareAndSwap(previous, newSearchPolicyState(next, previous.effective)) {
			close(previous.invalidated)
			return nil
		}
	}
}

// Restart replaces only the versioned query engine and its bounded cursor
// store. The exact staged snapshot is the CAS token; repeated activation of an
// already effective version preserves its cursor store. It never rebuilds or
// discards graph/index data and does not claim peer worker activation.
func (o *SearchPolicyOwner) Restart(expected SearchPolicySnapshot) error {
	o.restartMu.Lock()
	defer o.restartMu.Unlock()

	previous := o.state.Load()
	if previous.desired != expected {
		return errors.New("search restart desired generation conflict")
	}
	if previous.effective.snapshot == expected {
		return nil
	}
	engine, err := previous.effective.engine.WithRequestPolicy(expected.Policy)
	if err != nil {
		return err
	}
	if engine.ConfigFingerprint() != expected.Version.Fingerprint {
		return errors.New("search policy local compatibility fingerprint mismatch")
	}
	next := newSearchPolicyState(expected, &searchPolicyEngine{expected, engine})
	if !o.state.CompareAndSwap(previous, next) {
		return errors.New("search restart desired generation conflict")
	}
	close(previous.invalidated)
	previous.effective.engine.RetireCursorSessions()
	return nil
}

func (o *SearchPolicyOwner) check(ctx context.Context, effective *searchPolicyEngine) error {
	if err := ctx.Err(); err != nil {
		return rpcwire.ContextError(err)
	}
	state := o.state.Load()
	if state.effective != effective || state.desired != effective.snapshot {
		return connect.NewError(connect.CodeUnavailable, errors.New("search policy requires engine restart"))
	}
	if o.authority != nil {
		desired, err := o.authority.DesiredSearchPolicy(ctx)
		if err != nil {
			return connect.NewError(connect.CodeUnavailable, errors.New("search policy authority unavailable"))
		}
		if desired != effective.snapshot.Version {
			return connect.NewError(connect.CodeUnavailable, errors.New("search effective policy does not match committed authority"))
		}
	}
	if o.state.Load() != state {
		return connect.NewError(connect.CodeUnavailable, errors.New("search policy changed during admission"))
	}
	return nil
}

type searchPolicyLease struct {
	owner       *SearchPolicyOwner
	effective   *searchPolicyEngine
	invalidated <-chan struct{}
}

type searchPolicyContextKey struct{}

func (s *Executor) captureSearchPolicy(ctx context.Context) (context.Context, error) {
	if s.searchPolicies == nil {
		return ctx, nil
	}
	if lease, ok := ctx.Value(searchPolicyContextKey{}).(searchPolicyLease); ok && lease.owner == s.searchPolicies {
		return ctx, lease.owner.check(ctx, lease.effective)
	}
	state := s.searchPolicies.state.Load()
	lease := searchPolicyLease{s.searchPolicies, state.effective, state.invalidated}
	if err := lease.owner.check(ctx, lease.effective); err != nil {
		return nil, err
	}
	return context.WithValue(ctx, searchPolicyContextKey{}, lease), nil
}

func checkSearchPolicyOutput(ctx context.Context) error {
	if lease, ok := ctx.Value(searchPolicyContextKey{}).(searchPolicyLease); ok {
		return lease.owner.check(ctx, lease.effective)
	}
	return nil
}

// WithSearchPolicyOwner is startup composition. The owner must be recovered
// and installed before certification; ordinary graph writes cannot change it.
func (s *Executor) WithSearchPolicyOwner(owner *SearchPolicyOwner) *Executor {
	s.searchPolicies = owner
	return s
}

func (s *Executor) effectiveSearchEngine() *searchEngine {
	if s.searchPolicies != nil {
		return s.searchPolicies.state.Load().effective.engine
	}
	return s.search
}

// SearchPolicyBaseline returns the actual normalized engine inputs for
// read-only candidate resolution. It grants no public management capability.
func (s *Executor) SearchPolicyBaseline() SearchLimits {
	return s.effectiveSearchEngine().Limits()
}

func searchPolicyInvalidated(ctx context.Context) <-chan struct{} {
	lease, _ := ctx.Value(searchPolicyContextKey{}).(searchPolicyLease)
	return lease.invalidated
}
