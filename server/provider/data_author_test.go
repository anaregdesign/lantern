package provider

import (
	"crypto/ed25519"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
)

func TestDataAuthorSuccessorManifestRequiresExactConfiguredWorkload(t *testing.T) {
	cfg, manifest, _ := generatedPeerIdentityFixture(t, 1)
	key, err := ReadDataAuthorSigningKey(cfg.KeyFile)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(key)
	member := manifest.Members[0]
	author := authorcustody.Identity{Domain: manifest.Domain.Digest(), Member: member.ID,
		Origin: hlc.NodeID{8}, Key: [32]byte(key.Public().(ed25519.PublicKey))}
	binding, err := historycoverage.BindAuthor(manifest.Cohort(), member, author.Origin, author.Key[:])
	if err != nil {
		t.Fatal(err)
	}
	epoch := authorcustody.Epoch{Cohort: manifest.Cohort(), Binding: binding}
	cfg.Now = func() time.Time {
		t.Fatal("reading the signed successor workload started a time observation")
		return time.Time{}
	}
	for _, tc := range []struct {
		name   string
		change func(*PeerIdentityConfig, *authorcustody.Identity, *authorcustody.Epoch)
	}{
		{name: "exact"},
		{name: "different configured identity", change: func(cfg *PeerIdentityConfig, _ *authorcustody.Identity, _ *authorcustody.Epoch) {
			cfg.SelfIdentity = "spiffe://different.test/node"
		}},
		{name: "different cohort", change: func(_ *PeerIdentityConfig, _ *authorcustody.Identity, epoch *authorcustody.Epoch) {
			epoch.Cohort.Revision++
		}},
		{name: "different enrollment key", change: func(_ *PeerIdentityConfig, author *authorcustody.Identity, _ *authorcustody.Epoch) {
			author.Key[0] ^= 1
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input, local, selected := cfg, author, epoch
			if tc.change != nil {
				tc.change(&input, &local, &selected)
			}
			got, err := dataAuthorSuccessorManifest(input, local, selected)
			if (err != nil) != (tc.change != nil) {
				t.Fatalf("current configured manifest check: %v", err)
			}
			if err == nil && got.Cohort() != selected.Cohort {
				t.Fatal("returned a different signed data cohort")
			}
		})
	}
}
