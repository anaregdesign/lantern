package historycoverage

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/url"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
)

func TestVerifyCoverageRequiresEveryPredecessorAndExactSelectedCut(t *testing.T) {
	fixture := makeCoverageFixture(t)
	certificate := fixture.certificate
	raw := fixture.sign(t, certificate)
	verified, err := Verify(raw, fixture.trust, fixture.now, fixture.now.Add(time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	lookup := func(origin hlc.NodeID) (OriginPoint, error) { return fixture.points[origin], nil }
	if err := verified.CheckCut(certificate.Cut, lookup); err != nil {
		t.Fatal(err)
	}
	if verified.Epoch() != certificate.Epoch || verified.Digest() != sha256.Sum256(raw) || !bytes.Equal(verified.Bytes(), raw) ||
		verified.Donor().ID != certificate.Donor || verified.Deadline().UnixNano() != certificate.Ends {
		t.Fatal("verified owner differs from the signed certificate")
	}
	anchor := verified.Anchor()
	anchor.Authors[0] = Author{}
	if verified.Anchor().Authors[0] != certificate.Authors[0] {
		t.Fatal("caller mutated the selected verified authority")
	}
	if _, ok := verified.Member(verified.Donor()); !ok {
		t.Fatal("verified donor lost its active workload binding")
	}
	replacement := verified.Donor()
	replacement.Identity += "-replacement"
	if _, ok := verified.Member(replacement); ok {
		t.Fatal("different workload inherited its old active Graph Origin")
	}

	t.Run("ordinary quorum omits a removed predecessor", func(t *testing.T) {
		quorum := certificate
		quorum.Fences = quorum.Fences[:2]
		if _, err := Verify(fixture.sign(t, quorum), fixture.trust, fixture.now, fixture.now); !errors.Is(err, ErrInvalid) {
			t.Fatalf("accepted only two out of three predecessor fences: %v", err)
		}
	})
	t.Run("same roster key cannot substitute a predecessor Graph Origin", func(t *testing.T) {
		changed := certificate
		changed.Fences = slices.Clone(certificate.Fences)
		fence := &changed.Fences[0]
		fence.Binding.Origin = hlc.NodeID{0x99}
		fence.LastHLC.NodeID = fence.Binding.Origin
		copy(fence.Signature[:], ed25519.Sign(fixture.keys[fence.Binding.Member], changed.FenceSigningMessage(*fence)))
		if _, err := Verify(fixture.sign(t, changed), fixture.trust, fixture.now, fixture.now); !errors.Is(err, ErrInvalid) {
			t.Fatalf("accepted an Origin absent from the previous immutable authority: %v", err)
		}
	})
	for _, tc := range []struct {
		name string
		edit func(OriginPoint) OriginPoint
	}{
		{"missing", func(OriginPoint) OriginPoint { return OriginPoint{} }},
		{"beyond last acknowledged sequence", func(point OriginPoint) OriginPoint { point.LastSeq++; return point }},
		{"different exact HLC", func(point OriginPoint) OriginPoint { point.LastHLC.Logical++; return point }},
	} {
		t.Run("removed predecessor "+tc.name, func(t *testing.T) {
			removed := certificate.Fences[2].Binding.Origin
			if err := verified.CheckCut(certificate.Cut, func(origin hlc.NodeID) (OriginPoint, error) {
				point := fixture.points[origin]
				if origin == removed {
					point = tc.edit(point)
				}
				return point, nil
			}); !errors.Is(err, ErrInvalid) {
				t.Fatalf("selected a different predecessor point: %v", err)
			}
		})
	}
	t.Run("new author already authored in donor cut", func(t *testing.T) {
		added := certificate.Authors[2].Binding.Origin
		if err := verified.CheckCut(certificate.Cut, func(origin hlc.NodeID) (OriginPoint, error) {
			if origin == added {
				return OriginPoint{LastSeq: 1, LastHLC: hlc.Timestamp{WallNs: fixture.now.UnixNano(), NodeID: added}}, nil
			}
			return lookup(origin)
		}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("accepted active starting position that disagreed with the selected donor: %v", err)
		}
	})
	for _, edit := range []func(*Cut){func(c *Cut) { c.Generation++ }, func(c *Cut) { c.Revision++ },
		func(c *Cut) { c.OriginDigest[0]++ }, func(c *Cut) { c.RetirementDigest[0]++ }, func(c *Cut) { c.SnapshotDigest[0]++ }} {
		different := certificate.Cut
		edit(&different)
		if err := verified.CheckCut(different, lookup); !errors.Is(err, ErrInvalid) {
			t.Fatalf("accepted unauthenticated donor cut: %+v/%v", different, err)
		}
	}
}

func TestCoverageRejectsWrongTimeLineageAndSignatures(t *testing.T) {
	fixture := makeCoverageFixture(t)
	raw := fixture.sign(t, fixture.certificate)
	at := time.Unix(0, fixture.certificate.Starts)
	end := time.Unix(0, fixture.certificate.Ends)
	verified, err := Verify(raw, fixture.trust, at, end.Add(-time.Nanosecond))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		low, high time.Time
	}{
		{at.Add(-time.Nanosecond), at}, {end.Add(-time.Nanosecond), end}, {at, at.Add(-time.Nanosecond)},
	} {
		if verified.ValidAt(tc.low, tc.high) {
			t.Fatalf("accepted a trusted interval with an endpoint outside coverage: %+v", tc)
		}
		if _, err := Verify(raw, fixture.trust, tc.low, tc.high); !errors.Is(err, ErrInvalid) {
			t.Fatalf("accepted coverage outside the trusted interval: %+v/%v", tc, err)
		}
	}
	for _, mutate := range []func(*Trust){
		func(trust *Trust) { trust.Domain.AuthMode = "oidc" },
		func(trust *Trust) { trust.Domain.NamespaceFormat = "another-format" },
		func(trust *Trust) { trust.Domain.Deployment[0]++ },
		func(trust *Trust) { trust.ActiveRoster = trust.PredecessorRoster },
		func(trust *Trust) { trust.Prior = verified.Anchor() },
		func(trust *Trust) { trust.Prior.Starts = fixture.certificate.Starts + 1 },
	} {
		wrong := fixture.trust
		mutate(&wrong)
		if _, err := Verify(raw, wrong, fixture.now, fixture.now); !errors.Is(err, ErrInvalid) {
			t.Fatalf("accepted wrong authority: %v", err)
		}
	}
	badDonor := slices.Clone(raw)
	badDonor[len(raw)-signaturesSize] ^= 1
	body := badDonor[:len(raw)-ed25519.SignatureSize]
	copy(badDonor[len(body):], ed25519.Sign(fixture.operator, signedMessage(operatorSignatureDomain, body)))
	badOperator := slices.Clone(raw)
	badOperator[len(raw)-1] ^= 1
	badCount := slices.Clone(raw)
	badCount[certificateHeader-4] = 0xff
	for _, malformed := range [][]byte{badDonor, badOperator, badCount, raw[:len(raw)-1], append(slices.Clone(raw), 0), make([]byte, MaxCertificateBytes+1)} {
		if _, err := Verify(malformed, fixture.trust, fixture.now, fixture.now); !errors.Is(err, ErrInvalid) {
			t.Fatalf("accepted invalid signatures or framing: %v", err)
		}
	}
	badFence := fixture.certificate
	badFence.Fences = slices.Clone(badFence.Fences)
	badFence.Fences[2].Signature[0] ^= 1
	if _, err := Verify(fixture.sign(t, badFence), fixture.trust, fixture.now, fixture.now); !errors.Is(err, ErrInvalid) {
		t.Fatalf("donor and operator accepted a missing predecessor signature: %v", err)
	}
}

func TestCoverageFollowsLiveLeaseWithoutRenewingAuthorOrHistory(t *testing.T) {
	fixture := makeCoverageFixture(t)
	certificate := fixture.certificate
	certificate.Ends = fixture.now.Add(10 * time.Minute).UnixNano()
	certificate.Fences = slices.Clone(certificate.Fences)
	for i := range certificate.Fences {
		fence := &certificate.Fences[i]
		copy(fence.Signature[:], ed25519.Sign(fixture.keys[fence.Binding.Member], certificate.FenceSigningMessage(*fence)))
	}
	raw := fixture.sign(t, certificate)
	operator, domain := fixture.trust.OperatorKey, fixture.trust.Domain
	manifest, err := peerauth.VerifyManifest(fixture.trust.ActiveRoster, operator, domain)
	if err != nil {
		t.Fatal(err)
	}
	now := fixture.now
	options := peerauth.StoreOptions{Path: filepath.Join(t.TempDir(), "lease"), Key: operator,
		Domain: domain, Now: func() time.Time { return now }}
	store, err := peerauth.CreateStore(options, fixture.trust.ActiveRoster)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	verify := func() *Verified {
		t.Helper()
		verified, err := Verify(raw, fixture.trust, now, now)
		if err != nil {
			t.Fatal(err)
		}
		return verified
	}
	verified := verify()
	donor := verified.Donor()
	uri, err := url.Parse(donor.Identity)
	if err != nil {
		t.Fatal(err)
	}
	spki, err := x509.MarshalPKIXPublicKey(fixture.keys[donor.ID].Public())
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{RawSubjectPublicKeyInfo: spki, URIs: []*url.URL{uri},
		NotBefore: fixture.now.Add(-time.Hour), NotAfter: fixture.now.Add(time.Hour)}
	connection := &tls.ConnectionState{Version: tls.VersionTLS13,
		PeerCertificates: []*x509.Certificate{leaf}, VerifiedChains: [][]*x509.Certificate{{leaf}}}
	admit := func() *peerauth.Admission {
		t.Helper()
		admission, err := store.Admit(connection, donor.Origin)
		if err != nil {
			t.Fatal(err)
		}
		return admission
	}
	old := admit()
	first, err := verified.CheckAdmission(t.Context(), old)
	if err != nil || first.Binding.Origin != verified.Cut().HLC.NodeID {
		t.Fatalf("initial short lease did not admit the certified donor: %+v, %v", first, err)
	}
	apply := func(revision uint64, issued time.Time) {
		t.Helper()
		manifest.CohortRevision = revision
		manifest.Version++
		manifest.IssuedAt, manifest.ExpiresAt = issued, issued.Add(5*time.Minute)
		signed, err := peerauth.SignManifest(manifest, fixture.operator)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Apply(signed); err != nil {
			t.Fatal(err)
		}
	}
	stable := manifest.CohortRevision
	issued := manifest.ExpiresAt.Add(-30 * time.Second)
	now = manifest.ExpiresAt.Add(time.Second)
	apply(stable, issued)
	verified = verify()
	if _, err := verified.CheckAdmission(t.Context(), old); err == nil {
		t.Fatal("renewal extended an already expired transport admission")
	}
	if got, err := verified.CheckAdmission(t.Context(), admit()); err != nil || got != first {
		t.Fatalf("same-cohort renewal changed the signed author binding: %+v, %v", got, err)
	}

	// The store observes a return to the same members without seeing the
	// intervening removal. The persisted revision prevents old epoch reuse.
	apply(stable+2, issued.Add(time.Second))
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = peerauth.ResumeStore(options)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := verified.CheckAdmission(t.Context(), admit()); !errors.Is(err, ErrInvalid) {
		t.Fatalf("old history attached to a later cohort after restart: %v", err)
	}
}

func TestRestoreSelectedAuthorityRequiresIndependentSelection(t *testing.T) {
	fixture := makeCoverageFixture(t)
	certificate := fixture.sign(t, fixture.certificate)
	verified, err := Verify(certificate, fixture.trust, fixture.now, fixture.now)
	if err != nil {
		t.Fatal(err)
	}
	after := verified.Deadline().Add(time.Hour)
	if _, err := Verify(certificate, fixture.trust, after, after); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expired certificate was admitted for selection: %v", err)
	}
	selection := Selection{Epoch: verified.Epoch(), Certificate: verified.Digest(), ActiveRoster: verified.ActiveRosterDigest()}
	restored, err := RestoreSelected(certificate, fixture.trust.Domain, fixture.trust.OperatorKey, fixture.trust.ActiveRoster, selection)
	if err != nil {
		t.Fatal(err)
	}
	want, got := verified.Anchor(), restored.Anchor()
	if got.Certificate != want.Certificate || got.Domain != want.Domain ||
		got.Roster != want.Roster || got.Cohort != want.Cohort || got.Epoch != want.Epoch ||
		got.Starts != want.Starts || !slices.Equal(got.Authors, want.Authors) || restored.ValidAt(after, after) {
		t.Fatalf("restored anchor = %+v, want %+v for expired history", got, want)
	}
	for name, mutate := range map[string]func(*Selection){
		"certificate": func(s *Selection) { s.Certificate[0] ^= 1 },
		"roster":      func(s *Selection) { s.ActiveRoster[0] ^= 1 },
		"epoch":       func(s *Selection) { s.Epoch++ },
		"missing":     func(s *Selection) { *s = Selection{} },
	} {
		t.Run(name, func(t *testing.T) {
			changed := selection
			mutate(&changed)
			if _, err := RestoreSelected(certificate, fixture.trust.Domain, fixture.trust.OperatorKey, fixture.trust.ActiveRoster, changed); !errors.Is(err, ErrInvalid) {
				t.Fatalf("restored selection without exact independent %s: %v", name, err)
			}
		})
	}
	if _, err := RestoreSelected(certificate, fixture.trust.Domain, fixture.trust.OperatorKey, fixture.trust.PredecessorRoster, selection); !errors.Is(err, ErrInvalid) {
		t.Fatalf("restored the previous signed roster as the selected active roster: %v", err)
	}
	wrongDomain := fixture.trust.Domain
	wrongDomain.AuthMode = "oidc"
	if _, err := RestoreSelected(certificate, wrongDomain, fixture.trust.OperatorKey, fixture.trust.ActiveRoster, selection); !errors.Is(err, ErrInvalid) {
		t.Fatalf("restored certificate across AuthMode: %v", err)
	}
}
