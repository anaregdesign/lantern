package provider

import (
	"sync"

	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/replication"
)

type peerObservationReadiness interface {
	SetServingPermission(bool)
	ForgetPeer(peer, origin string)
	ReplacePeerLag(peer, previous, origin string, gap uint64)
}

type peerObservationMetrics interface {
	ForgetReplicationPeer(peer, origin string)
	ForgetReplicationPeerOrigin(peer, origin string)
}

type observedPeer struct {
	member peerauth.Member
	origin string
}

// peerObservations owns the readiness and metric updates for one applied
// signed roster. A work attempt borrows its observedPeer identity before
// calling the network. Pointer identity distinguishes a rejoin even when
// the operator restores the exact same member credentials.
type peerObservations struct {
	mu                sync.Mutex
	peers             map[string]*observedPeer
	readiness         peerObservationReadiness
	metrics           []peerObservationMetrics
	forgetCheckpoints func(string)
}

func (o *peerObservations) reconcile(members []peerauth.Member, localLive bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !localLive {
		// Dropping a blocked peer may otherwise promote Health before the
		// readiness worker sees that this node lost its own signed authority.
		o.readiness.SetServingPermission(false)
	}
	next := make(map[string]*observedPeer, len(members))
	for _, member := range members {
		if observed := o.peers[member.Origin]; observed != nil && observed.member == member {
			next[member.Origin] = observed
		} else {
			next[member.Origin] = &observedPeer{member: member}
		}
	}
	for peer, observed := range o.peers {
		if observed != next[peer] {
			o.forgetCheckpoints(peer)
			o.readiness.ForgetPeer(peer, observed.origin)
			for _, metric := range o.metrics {
				metric.ForgetReplicationPeer(peer, observed.origin)
			}
		}
	}
	o.peers = next
}

func (o *peerObservations) capture(peer string) replication.PeerObservation {
	o.mu.Lock()
	observed := o.peers[peer]
	o.mu.Unlock()
	return func(origin string, gap uint64, record func()) {
		o.mu.Lock()
		defer o.mu.Unlock()
		if observed == nil || observed != o.peers[peer] {
			return
		}
		if origin != "" {
			if observed.origin != "" && observed.origin != origin {
				for _, metric := range o.metrics {
					metric.ForgetReplicationPeerOrigin(peer, observed.origin)
				}
			}
			o.readiness.ReplacePeerLag(peer, observed.origin, origin, gap)
			observed.origin = origin
		}
		record()
	}
}

func bindPeerObservations(resolver *PeerResolver, lifecycle replication.LifecycleObserver, pump replication.Metrics, anti replication.AntiEntropyMetrics, forgetCheckpoints func(string)) error {
	if resolver == nil {
		return nil
	}
	source, signed := resolver.Source.(workloadPeerSource)
	if !signed {
		return nil
	}
	readiness, ok := lifecycle.(peerObservationReadiness)
	if !ok || forgetCheckpoints == nil {
		return errManagedReplication
	}
	o := &peerObservations{readiness: readiness, forgetCheckpoints: forgetCheckpoints}
	for _, metric := range []any{pump, anti} {
		if metric != nil {
			retire, ok := metric.(peerObservationMetrics)
			if !ok {
				return errManagedReplication
			}
			o.metrics = append(o.metrics, retire)
		}
	}
	peer := source.peer
	if peer == nil || peer.store == nil {
		return errManagedReplication
	}
	// Certification has already installed the initial serving permission.
	// Reconciliation only withdraws permission on a later signed update.
	o.reconcile(peer.store.AppliedPeers(), true)
	if !peer.observations.CompareAndSwap(nil, o) {
		return errManagedReplication
	}
	return nil
}
