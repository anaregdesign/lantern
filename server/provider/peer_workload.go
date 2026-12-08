package provider

import (
	"context"
	"errors"

	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/replication"
)

type workloadPeerSource struct{ peer *PeerIdentityRuntime }

func (s workloadPeerSource) ObservePeer(peer string) replication.PeerObservation {
	if observations := s.peer.observations.Load(); observations != nil {
		return observations.capture(peer)
	}
	return nil
}

func (s workloadPeerSource) Resolve(ctx context.Context) ([]string, error) {
	if err := s.peer.CheckWorkload(ctx); err != nil {
		return nil, err
	}
	return s.peer.ApprovedOrigins()
}

func (s workloadPeerSource) ResolvePumpPeers(ctx context.Context) ([]string, error) {
	if s.peer == nil || s.peer.store == nil {
		return nil, peerauth.ErrMembership
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.peer.store.PumpOrigins()
}

// fixedSingleton distinguishes a verified immutable topology from an empty
// discovery result. Serving authority and continuing membership validity remain
// independently enforced by the security runtime and workers.
func (s workloadPeerSource) fixedSingleton() bool {
	return s.peer != nil && len(s.peer.config.FixedMembers) == 1 &&
		s.peer.config.FixedMembers[0].Identity == s.peer.config.SelfIdentity &&
		s.peer.CheckWorkload(context.Background()) == nil
}

func NewWorkloadPeerResolver(peer *PeerIdentityRuntime) *PeerResolver {
	if peer == nil {
		return &PeerResolver{}
	}
	return &PeerResolver{Source: workloadPeerSource{peer}}
}
func NewWorkloadPeerTransport(peer *PeerIdentityRuntime, limits NetConfig) (*replication.PeerTransport, error) {
	if peer == nil {
		return nil, nil
	}
	approved := func(origin string) bool {
		origins, err := peer.ApprovedOrigins()
		if err != nil {
			return false
		}
		for _, current := range origins {
			if current == origin {
				return true
			}
		}
		return false
	}
	client := peer.HTTPClient()
	_, maxResumeBytes, enabled := peerResumeUploadBounds(limits.MaxRecvMsgBytes, peer.store.Domain().NamespaceFormat, false)
	if !enabled || limits.MaxSendMsgBytes <= 0 {
		return replication.NewVerifiedPeerTransportWithMutationLimit(client, approved, limits.MaxSendMsgBytes)
	}
	resume, err := peerauth.NewHTTP2ClientForProcedure(peer.store, peer.certificate, peer.roots, graphv1connect.LanternNativeResumeServiceSubscribeWithResumeProcedure)
	if err != nil {
		return nil, err
	}
	// Apply already checks that a received mutation is safe to relay with
	// this node's certified frame limit. Enforce it before response decode.
	return replication.NewVerifiedPeerTransportWithResume(client, resume, approved, maxResumeBytes, limits.MaxSendMsgBytes)
}

// bindWorkload joins the exact independently authenticated data-plane profile
// to the security owner before public certification. Consensus has its own owner.
func (r *SecurityRuntime) bindWorkload(peer *PeerIdentityRuntime) error {
	if r == nil || r.peer != nil {
		return errors.New("missing or already-bound security runtime")
	}
	if peer != nil && peer.CheckWorkload(context.Background()) != nil {
		return errors.New("public serving requires a current authenticated data workload")
	}
	if r.mode == "oidc" {
		if r.current == nil {
			return errors.New("OIDC requires its owned quorum authority")
		}
		if peer != nil {
			d, p := peer.store.Domain(), r.current.Profile()
			if d.AuthMode != "oidc" || d.CurrentProfile != p.Binding() || d.SecurityGeneration != p.Generation || d.WriterPublicKey != [32]byte{} {
				return errors.New("data workload authority profile mismatch")
			}
		}
	}
	r.peer = peer
	return nil
}
