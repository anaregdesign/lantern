package provider

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"slices"

	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
)

// DataAuthorEnrollment is the public identity input for a stopped Graph
// enrollment. The reviewed plan and offline signatures authorize its use.
type DataAuthorEnrollment struct {
	DomainSHA256 string `json:"domain_sha256"`
	MemberID     string `json:"member_id"`
	PublicKey    string `json:"public_key"`
	RosterSHA256 string `json:"roster_sha256"`
}

// ReadDataAuthorEnrollment verifies the configured signed roster and the
// local workload certificate's binding without opening custody or Graph state.
func ReadDataAuthorEnrollment(peer PeerPlaneConfig) (DataAuthorEnrollment, error) {
	if err := validatePeerPlaneConfig(peer); err != nil {
		return DataAuthorEnrollment{}, err
	}
	if peer.ListenAddress == "" {
		return DataAuthorEnrollment{}, errDataAuthorUnbound
	}
	identity := peer.Identity
	domain, operator, err := configuredAuthorTrust(identity)
	if err != nil {
		return DataAuthorEnrollment{}, err
	}
	raw, err := readSecurityOperatorFile(identity.ManifestFile, false, peerauth.MaxManifestBytes)
	if err != nil {
		return DataAuthorEnrollment{}, err
	}
	roster, err := peerauth.VerifyManifest(raw, operator, domain)
	if err != nil {
		return DataAuthorEnrollment{}, err
	}
	if len(identity.FixedMembers) != 0 && !slices.Equal(roster.Members, identity.FixedMembers) {
		return DataAuthorEnrollment{}, errDataAuthorUnbound
	}
	at := slices.IndexFunc(roster.Members, func(member peerauth.Member) bool {
		return member.Identity == identity.SelfIdentity
	})
	if at < 0 {
		return DataAuthorEnrollment{}, errDataAuthorUnbound
	}
	member := roster.Members[at]
	public, err := readAuthorEnrollmentCertificate(identity.CertFile, member)
	if err != nil {
		return DataAuthorEnrollment{}, err
	}
	digest, rosterDigest := domain.Digest(), historycoverage.RosterDigest(raw)
	return DataAuthorEnrollment{
		DomainSHA256: hex.EncodeToString(digest[:]),
		MemberID:     hex.EncodeToString(member.ID[:]),
		PublicKey:    hex.EncodeToString(public),
		RosterSHA256: hex.EncodeToString(rosterDigest[:]),
	}, nil
}

func readAuthorEnrollmentCertificate(path string, member peerauth.Member) (ed25519.PublicKey, error) {
	raw, err := readSecurityOperatorFile(path, false, 64<<10)
	if err != nil {
		return nil, err
	}
	first, _ := pem.Decode(raw)
	if first == nil || first.Type != "CERTIFICATE" {
		return nil, errDataAuthorUnbound
	}
	leaf, err := x509.ParseCertificate(first.Bytes)
	if err != nil {
		return nil, err
	}
	key, valid := leaf.PublicKey.(ed25519.PublicKey)
	if !valid || len(leaf.URIs) != 1 || leaf.URIs[0].String() != member.Identity ||
		sha256.Sum256(leaf.RawSubjectPublicKeyInfo) != member.SPKI {
		return nil, errDataAuthorUnbound
	}
	return key, nil
}
