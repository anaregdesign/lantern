package historycoverage

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"fmt"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
)

type coverageFixture struct {
	certificate Certificate
	trust       Trust
	now         time.Time
	operator    ed25519.PrivateKey
	keys        map[[16]byte]ed25519.PrivateKey
	points      map[hlc.NodeID]OriginPoint
}

func makeCoverageFixture(t *testing.T) coverageFixture {
	t.Helper()
	fixture := coverageFixture{
		now: time.Unix(2_000_000_000, 0), operator: fixturePrivateKey(0xa0),
		keys: make(map[[16]byte]ed25519.PrivateKey), points: make(map[hlc.NodeID]OriginPoint),
	}
	fixture.trust.OperatorKey = fixture.operator.Public().(ed25519.PublicKey)
	fixture.trust.Domain = peerauth.Domain{Deployment: [16]byte{1}, NamespaceFormat: keyspace.Version, AuthMode: "off", TrustDigest: [32]byte{1}}
	makeRoster := func(version uint64, ids ...byte) ([]byte, []Author) {
		t.Helper()
		manifest := peerauth.Manifest{Version: version, CohortRevision: version - 3, Domain: fixture.trust.Domain,
			IssuedAt: fixture.now.Add(-2 * time.Minute), ExpiresAt: fixture.now.Add(2 * time.Minute)}
		for _, id := range ids {
			key := fixturePrivateKey(id)
			spki, err := x509.MarshalPKIXPublicKey(key.Public())
			if err != nil {
				t.Fatal(err)
			}
			member := peerauth.Member{ID: [16]byte{id}, Identity: fmt.Sprintf("spiffe://history.local/member-%02d", id),
				SPKI: sha256.Sum256(spki), Origin: fmt.Sprintf("https://localhost:%d", 17200+int(id))}
			fixture.keys[member.ID] = key
			manifest.Members = append(manifest.Members, member)
		}
		raw, err := peerauth.SignManifest(manifest, fixture.operator)
		if err != nil {
			t.Fatal(err)
		}
		var authors []Author
		for _, member := range manifest.Members {
			key := fixture.keys[member.ID].Public().(ed25519.PublicKey)
			binding, err := BindAuthor(manifest.Cohort(), member, hlc.NodeID{0x90, member.ID[0]}, key)
			if err != nil {
				t.Fatal(err)
			}
			authors = append(authors, Author{Binding: binding, FirstSeq: 1})
		}
		return raw, authors
	}
	priorRoster, priorAuthors := makeRoster(4, 1, 2, 3)
	activeRoster, activeAuthors := makeRoster(5, 1, 2, 4)
	genesis := Certificate{Domain: fixture.trust.Domain.Digest(), Epoch: 7, ActiveRoster: RosterDigest(priorRoster),
		Starts: fixture.now.Add(-time.Minute).UnixNano(), Ends: fixture.now.Add(time.Minute).UnixNano(),
		Donor: priorAuthors[0].Binding.Member, Authors: priorAuthors,
		Cut: fixtureCut(priorAuthors[0].Binding.Origin, fixture.now),
	}
	created, err := Verify(fixture.sign(t, genesis), Trust{Domain: fixture.trust.Domain, OperatorKey: fixture.trust.OperatorKey,
		Genesis: true, ActiveRoster: priorRoster}, fixture.now, fixture.now)
	if err != nil {
		t.Fatalf("genesis certificate: %v", err)
	}
	fixture.trust.Prior = created.Anchor()
	fixture.trust.PredecessorRoster, fixture.trust.ActiveRoster = priorRoster, activeRoster
	current := Certificate{Domain: created.Anchor().Domain, PreviousEpoch: created.Epoch(), Epoch: created.Epoch() + 1,
		PreviousCertificate: created.Digest(), PredecessorRoster: RosterDigest(priorRoster), ActiveRoster: RosterDigest(activeRoster),
		Starts: fixture.now.Add(-time.Second).UnixNano(), Ends: fixture.now.Add(time.Minute).UnixNano(),
		Donor: activeAuthors[0].Binding.Member, Authors: activeAuthors,
		Cut: fixtureCut(activeAuthors[0].Binding.Origin, fixture.now),
	}
	for i, author := range priorAuthors {
		point := OriginPoint{LastSeq: uint64(i + 10), LastHLC: hlc.Timestamp{
			WallNs: fixture.now.Add(-time.Second).UnixNano(), Logical: uint32(i + 1), NodeID: author.Binding.Origin,
		}}
		fixture.points[author.Binding.Origin] = point
		fence := Fence{Binding: author.Binding, LastSeq: point.LastSeq, LastHLC: point.LastHLC}
		copy(fence.Signature[:], ed25519.Sign(fixture.keys[author.Binding.Member], current.FenceSigningMessage(fence)))
		current.Fences = append(current.Fences, fence)
	}
	for i := range current.Authors {
		current.Authors[i].FirstSeq = fixture.points[current.Authors[i].Binding.Origin].LastSeq + 1
	}
	fixture.certificate = current
	return fixture
}

func fixturePrivateKey(id byte) ed25519.PrivateKey {
	seed := [ed25519.SeedSize]byte{id}
	return ed25519.NewKeyFromSeed(seed[:])
}

func fixtureCut(donor hlc.NodeID, now time.Time) Cut {
	return Cut{Format: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT, Generation: 6, Revision: 25, LocalSeq: 23,
		HLC: hlc.Timestamp{WallNs: now.UnixNano(), NodeID: donor}, OriginCount: 3, RetirementCount: 2,
		OriginDigest: sha256.Sum256([]byte("origin")), RetirementDigest: sha256.Sum256([]byte("retirement")),
		SnapshotDigest: sha256.Sum256([]byte("snapshot"))}
}

func (f coverageFixture) sign(t *testing.T, certificate Certificate) []byte {
	t.Helper()
	body, err := certificate.DonorSigningMessage()
	if err != nil {
		t.Fatal(err)
	}
	copy(certificate.DonorSignature[:], ed25519.Sign(f.keys[certificate.Donor], body))
	body, err = certificate.OperatorSigningMessage()
	if err != nil {
		t.Fatal(err)
	}
	copy(certificate.OperatorSignature[:], ed25519.Sign(f.operator, body))
	raw, err := certificate.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func (f coverageFixture) donorProposal(t *testing.T, certificate Certificate) []byte {
	t.Helper()
	message, err := certificate.DonorSigningMessage()
	if err != nil {
		t.Fatal(err)
	}
	copy(certificate.DonorSignature[:], ed25519.Sign(f.keys[certificate.Donor], message))
	raw, err := certificate.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
