package provider

import (
	"time"

	"github.com/anaregdesign/lantern/server/internal/peerauth"
)

// PeerIdentityConfig is operator-owned, independent of public Bearer/session
// configuration. Composition supplies its own auth mode, namespace, generation
// and writer trust rather than accepting them from a peer.
type PeerIdentityConfig struct {
	AuthMode           string
	Deployment         [16]byte
	SecurityGeneration [16]byte
	WriterPublicKey    [32]byte
	CurrentProfile     string
	// Generated provisioning pins the original data trust independently of the
	// renewable manifest and its replaceable verification inputs.
	ExpectedDomain      peerauth.Domain
	ExpectedOperatorKey [32]byte
	FixedMembers        []peerauth.Member
	CAFile              string
	OperatorKeyFile     string
	ManifestFile        string
	StateFile           string
	StateMode           string
	CertFile            string
	KeyFile             string
	SelfIdentity        string
	Now                 func() time.Time
	TimeBounds          func() (low, high time.Time, err error)
	Time                func() (peerauth.TimeObservation, error)
}

// fixedSingleton uses immutable, provisioned membership. An empty observed
// roster or a dynamic roster currently containing one member proves nothing.
func (c PeerIdentityConfig) fixedSingleton() bool {
	return c.AuthMode == "oidc" && len(c.FixedMembers) == 1 && c.FixedMembers[0].Identity == c.SelfIdentity
}

// PeerTimeObservation is the narrow trusted-composition observation port.
// Production obtains it only from its owned or borrowed native-time view.
type PeerTimeObservation = peerauth.TimeObservation
