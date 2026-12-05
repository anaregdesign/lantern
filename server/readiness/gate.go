// Package readiness implements the load-balancer drain hook (#188): a Gate
// observes per-peer replication lag plus a one-shot "bootstrap done" event,
// and drives the overall ("") gRPC health status from SERVING to
// NOT_SERVING when the local node is too far behind the cluster.
//
// Single-instance mode bypasses replication readiness. Native serving
// permission and the permanent drain signal apply in both modes.
package readiness

import (
	"sync"
	"sync/atomic"

	"connectrpc.com/grpchealth"
)

// HealthSetter is the narrow surface of *grpchealth.StaticChecker (wrapped
// by *provider.HealthChecker) consumed by Gate. Defined here so the
// readiness package stays free of any concrete health-server dependency.
type HealthSetter interface {
	SetServingStatus(service string, status grpchealth.Status)
}

// Gate tracks readiness state for the overall ("") gRPC health entry.
//
// Lifecycle:
//   - Constructed via NewGate with the lag threshold, the peer-mode flag,
//     and the *health.Server.
//   - In single-instance mode (hasPeers=false) the Gate starts ready and
//     ignores replication observations.
//   - In multi-peer mode the Gate starts NOT_SERVING and flips to SERVING
//     after MarkBootstrapped() has fired AND no observed (peer, origin)
//     lag exceeds MaxLag. It flips back to NOT_SERVING whenever the lag
//     constraint is violated again.
//   - BeginDrain() forces NOT_SERVING permanently regardless of mode, lag,
//     or bootstrap state (the graceful-shutdown drain signal, #768). It is
//     one-way: once draining, no later SetLag / MarkBootstrapped can flip
//     the Gate back to SERVING.
type Gate struct {
	maxLag   uint64
	hasPeers bool
	health   HealthSetter

	mu                sync.Mutex
	bootstrapped      bool
	draining          bool
	servingPermission bool
	lags              map[string]uint64 // key = peer + "\x00" + origin
	searchConfig      map[string]bool   // peer -> fingerprint match
	current           grpchealth.Status

	// ready is a lock-free mirror of the current status so HTTP probes
	// can answer without contending with readiness updates.
	ready atomic.Bool
}

// NewGate constructs a Gate. maxLag is the per-(peer, origin) seq gap
// above which the node reports NOT_SERVING. hasPeers selects single-
// instance vs multi-peer mode. hs receives the SetServingStatus("", ...)
// transitions and may be nil in tests.
func NewGate(maxLag uint64, hasPeers bool, hs HealthSetter) *Gate {
	g := &Gate{
		maxLag:            maxLag,
		hasPeers:          hasPeers,
		health:            hs,
		lags:              make(map[string]uint64),
		searchConfig:      make(map[string]bool),
		current:           grpchealth.StatusNotServing,
		servingPermission: true,
	}
	if !hasPeers {
		// Single-instance: ready immediately. Surface SERVING via the
		// health setter so probes see green from t=0.
		g.bootstrapped = true
		g.current = grpchealth.StatusServing
		g.ready.Store(true)
		if hs != nil {
			hs.SetServingStatus("", grpchealth.StatusServing)
		}
	}
	return g
}

// MarkBootstrapped is the one-shot "we have seen the cluster at least once"
// signal. In multi-peer mode the Gate refuses to report SERVING until this
// has fired (and the lag constraint is satisfied). Repeated calls are
// no-ops. In single-instance mode this is a no-op.
func (g *Gate) MarkBootstrapped() {
	if !g.hasPeers {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.bootstrapped {
		return
	}
	g.bootstrapped = true
	g.evaluateLocked()
}

// BeginDrain flips the Gate to NOT_SERVING and latches it there for the
// rest of the process lifetime (#768). It is the graceful-shutdown drain
// signal: on SIGTERM the server calls BeginDrain so the overall ("")
// gRPC health entry and the /readyz HTTP probe report NOT_SERVING
// immediately — load balancers deregister the instance and stop routing
// new requests — while the listener keeps serving for the drain window.
// It applies in single-instance mode too (that node still has a /readyz)
// and is idempotent.
func (g *Gate) BeginDrain() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.draining {
		return
	}
	g.draining = true
	g.evaluateLocked()
}

// UpdateMaxLag stages a new threshold against existing observations without
// changing bootstrap, search, native authority or the one-way drain state.
// Zero requires every observed row to be caught up; it does not disable checks.
func (g *Gate) UpdateMaxLag(maxLag uint64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.maxLag = maxLag
	g.evaluateLocked()
}

// MaxLag reports the actual installed threshold without exposing mutable state.
func (g *Gate) MaxLag() uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.maxLag
}

// ReplacePeerLag applies one signed workload's current graph Origin sample
// at once. A previous Origin must not keep blocking readiness after the
// same current member starts reporting a different certified graph Origin.
func (g *Gate) ReplacePeerLag(peer, previous, origin string, gap uint64) {
	if !g.hasPeers {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if previous != "" && previous != origin {
		delete(g.lags, peer+"\x00"+previous)
	}
	key := peer + "\x00" + origin
	if gap == 0 {
		delete(g.lags, key)
	} else {
		g.lags[key] = gap
	}
	g.evaluateLocked()
}

// ForgetPeer discards observations only after the signed member was retired.
func (g *Gate) ForgetPeer(peer, origin string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.lags, peer+"\x00"+origin)
	delete(g.searchConfig, peer)
	g.evaluateLocked()
}

// SetLag records the latest observed lag for a (peer, origin) row in
// mutation-seq units. A value of 0 clears the row (caught up). In
// single-instance mode this is a no-op.
func (g *Gate) SetLag(peer, origin string, gap uint64) {
	if !g.hasPeers {
		return
	}
	k := peer + "\x00" + origin
	g.mu.Lock()
	defer g.mu.Unlock()
	if gap == 0 {
		if _, ok := g.lags[k]; !ok {
			return
		}
		delete(g.lags, k)
	} else {
		if prev, ok := g.lags[k]; ok && prev == gap {
			return
		}
		g.lags[k] = gap
	}
	g.evaluateLocked()
}

// SetSearchConfig records whether a peer reports the exact local search
// capability fingerprint. Any observed mismatch keeps a replicated node out
// of readiness; single-instance deployments bypass the check.
func (g *Gate) SetSearchConfig(peer string, matched bool) {
	if !g.hasPeers {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if previous, ok := g.searchConfig[peer]; ok && previous == matched {
		return
	}
	g.searchConfig[peer] = matched
	g.evaluateLocked()
}

// Ready reports the current readiness verdict without taking the lock.
// Safe to call from HTTP probe handlers on every request.
func (g *Gate) Ready() bool { return g.ready.Load() }

// SetServingPermission is an additional generic runtime condition. It can
// withdraw serving in single-instance mode without changing replication state.
func (g *Gate) SetServingPermission(allowed bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.servingPermission = allowed
	g.evaluateLocked()
}

func (g *Gate) readyLocked() bool {
	if !g.servingPermission {
		return false
	}
	// Draining wins over every other consideration, including
	// single-instance mode's always-ready shortcut.
	if g.draining {
		return false
	}
	if !g.hasPeers {
		return true
	}
	if !g.bootstrapped {
		return false
	}
	for _, v := range g.lags {
		if v > g.maxLag {
			return false
		}
	}
	for _, matched := range g.searchConfig {
		if !matched {
			return false
		}
	}
	return true
}

func (g *Gate) evaluateLocked() {
	want := grpchealth.StatusNotServing
	if g.readyLocked() {
		want = grpchealth.StatusServing
	}
	if want == g.current {
		return
	}
	g.current = want
	g.ready.Store(want == grpchealth.StatusServing)
	if g.health != nil {
		g.health.SetServingStatus("", want)
	}
}
