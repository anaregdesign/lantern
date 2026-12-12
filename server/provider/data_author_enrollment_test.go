package provider

import (
	"crypto/ed25519"
	"fmt"
	"os"
	"testing"

	"github.com/anaregdesign/lantern/server/internal/historycoverage"
)

func TestReadDataAuthorEnrollmentUsesSignedRosterAndPublicCertificate(t *testing.T) {
	identity, manifest, _ := generatedPeerIdentityFixture(t, 1)
	key, err := ReadDataAuthorSigningKey(identity.KeyFile)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(key)
	raw, err := os.ReadFile(identity.ManifestFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(identity.KeyFile); err != nil {
		t.Fatal(err)
	}
	peer := PeerPlaneConfig{ListenAddress: "127.0.0.1:0", Identity: identity}
	enrollment, err := ReadDataAuthorEnrollment(peer)
	if err != nil {
		t.Fatal(err)
	}
	expected := DataAuthorEnrollment{
		DomainSHA256: fmt.Sprintf("%x", manifest.Domain.Digest()),
		MemberID:     fmt.Sprintf("%x", manifest.Members[0].ID),
		PublicKey:    fmt.Sprintf("%x", key.Public().(ed25519.PublicKey)),
		RosterSHA256: fmt.Sprintf("%x", historycoverage.RosterDigest(raw)),
	}
	if enrollment != expected {
		t.Fatalf("verified enrollment = %+v, want %+v", enrollment, expected)
	}
	if _, err := os.Stat(identity.StateFile); !os.IsNotExist(err) {
		t.Fatalf("read-only enrollment changed workload custody: %v", err)
	}
	foreign, _, _ := generatedPeerIdentityFixture(t, 1)
	peer.Identity.CertFile = foreign.CertFile
	if _, err := ReadDataAuthorEnrollment(peer); err == nil {
		t.Fatal("accepted a public certificate outside the selected signed roster")
	}
}
