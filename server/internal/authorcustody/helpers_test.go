package authorcustody

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"path/filepath"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
)

type custodyFixture struct {
	now          time.Time
	path         string
	id           Identity
	signer       ed25519.PrivateKey
	operator     ed25519.PrivateKey
	trust        historycoverage.Trust
	genesis      *historycoverage.Verified
	empty, first Cut
}

func newCustodyFixture(t *testing.T) custodyFixture {
	t.Helper()
	return newCustodyFixtureFor(t, pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT)
}

func newCustodyFixtureFor(t *testing.T, format pb.SnapshotFormat) custodyFixture {
	t.Helper()
	f := custodyFixture{
		now:      time.Unix(2_000_000_000, 0),
		path:     filepath.Join(t.TempDir(), "author"),
		signer:   ed25519.NewKeyFromSeed(bytesForSeed(4)),
		operator: ed25519.NewKeyFromSeed(bytesForSeed(5)),
	}
	f.trust = historycoverage.Trust{
		Domain:      peerauth.Domain{Deployment: [16]byte{1}, NamespaceFormat: keyspace.Version, AuthMode: "off", TrustDigest: [32]byte{1}},
		OperatorKey: f.operator.Public().(ed25519.PublicKey), Genesis: true,
	}
	public := f.signer.Public().(ed25519.PublicKey)
	spki, err := x509.MarshalPKIXPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	member := peerauth.Member{ID: [16]byte{1}, Identity: "spiffe://author.local/one", SPKI: sha256.Sum256(spki), Origin: "https://127.0.0.1:12001"}
	manifest := peerauth.Manifest{
		Version: 1, CohortRevision: 1, Domain: f.trust.Domain, IssuedAt: f.now.Add(-time.Minute), ExpiresAt: f.now.Add(2 * time.Minute),
		Members: []peerauth.Member{member},
	}
	f.trust.ActiveRoster, err = peerauth.SignManifest(manifest, f.operator)
	if err != nil {
		t.Fatal(err)
	}
	f.id = Identity{Domain: f.trust.Domain.Digest(), Member: member.ID, Origin: hlc.NodeID{7}, Key: [32]byte(public)}
	binding, err := historycoverage.BindAuthor(manifest.Cohort(), member, f.id.Origin, public)
	if err != nil {
		t.Fatal(err)
	}
	certificate := historycoverage.Certificate{
		Domain: f.id.Domain, Epoch: 1, ActiveRoster: historycoverage.RosterDigest(f.trust.ActiveRoster),
		Starts: f.now.Add(-time.Second).UnixNano(), Ends: f.now.Add(time.Minute).UnixNano(),
		Donor: member.ID, Authors: []historycoverage.Author{{Binding: binding, FirstSeq: 1}},
		Cut: historycoverage.Cut{
			Format: format, Generation: 1, Revision: 1,
			HLC:          hlc.Timestamp{WallNs: f.now.UnixNano(), NodeID: f.id.Origin},
			OriginDigest: [32]byte{1}, RetirementDigest: [32]byte{2}, SnapshotDigest: [32]byte{3},
		},
	}
	f.genesis = f.verify(t, certificate, f.trust)
	f.empty = Cut{
		Generation: 1, Revision: 1, Graph: [32]byte{1}, Rows: [32]byte{2}, Clock: certificate.Cut.HLC,
	}
	if format == pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT {
		f.empty.Receipt = ReceiptCut{Epoch: mutationreceipt.Epoch{1}, PolicyFingerprint: [32]byte{1}, Generation: [16]byte{1}, HighWaterMillis: 1}
	}
	f.first = f.empty
	f.first.Generation, f.first.Revision, f.first.Graph, f.first.Rows = 2, 2, [32]byte{2}, [32]byte{3}
	return f
}

func bytesForSeed(value byte) []byte {
	seed := [ed25519.SeedSize]byte{value}
	return seed[:]
}

func (f custodyFixture) verify(t *testing.T, certificate historycoverage.Certificate, trust historycoverage.Trust) *historycoverage.Verified {
	t.Helper()
	body, err := certificate.DonorSigningMessage()
	if err != nil {
		t.Fatal(err)
	}
	copy(certificate.DonorSignature[:], ed25519.Sign(f.signer, body))
	body, err = certificate.OperatorSigningMessage()
	if err != nil {
		t.Fatal(err)
	}
	copy(certificate.OperatorSignature[:], ed25519.Sign(f.operator, body))
	raw, err := certificate.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	verified, err := historycoverage.Verify(raw, trust, f.now, f.now)
	if err != nil {
		t.Fatal(err)
	}
	return verified
}

func knownOrigin(point historycoverage.OriginPoint) func(hlc.NodeID) (historycoverage.OriginPoint, error) {
	return func(hlc.NodeID) (historycoverage.OriginPoint, error) { return point, nil }
}

func (f custodyFixture) createActive(t *testing.T) (*Owner, State) {
	t.Helper()
	owner, err := CreateUnenrolled(f.path, f.id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = owner.Close() })
	if err := owner.BeginSelection(f.genesis, f.genesis.Cut(), knownOrigin(f.empty.Origin), f.empty, f.first); err != nil {
		t.Fatal(err)
	}
	if err := owner.FinishSelection(f.genesis, f.first, f.now, f.now); err != nil {
		t.Fatal(err)
	}
	state, err := owner.State()
	if err != nil {
		t.Fatal(err)
	}
	return owner, state
}

func (f custodyFixture) nextOriginal(before Cut) (Intent, Cut) {
	after := before.publication()
	after.Revision++
	after.LocalSeq++
	after.Origin.LastSeq++
	after.Origin.LastHLC = hlc.Timestamp{WallNs: before.Clock.WallNs + 1, NodeID: f.id.Origin}
	after.Clock = after.Origin.LastHLC
	after.Original = [32]byte{9, byte(after.Origin.LastSeq)}
	after.Relay = [32]byte{8, byte(after.LocalSeq)}
	after.Graph = [32]byte{7, byte(after.Revision)}
	return Intent{Digest: after.Original, Origin: after.Origin, After: after}, after
}
