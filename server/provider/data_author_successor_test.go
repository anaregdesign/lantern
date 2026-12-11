package provider

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
)

func TestReviewedAuthorSuccessorPredecessorAdmitsOnlyNewIdentity(t *testing.T) {
	now := time.Now().UTC()
	domain := peerauth.Domain{Deployment: [16]byte{10}, NamespaceFormat: keyspace.Version, AuthMode: "off", TrustDigest: [32]byte{11}}
	operator := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{20}, ed25519.SeedSize))
	public := operator.Public().(ed25519.PublicKey)
	donor := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{21}, ed25519.SeedSize))
	next := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{22}, ed25519.SeedSize))
	member := func(id byte, key ed25519.PrivateKey) peerauth.Member {
		t.Helper()
		spki, err := x509.MarshalPKIXPublicKey(key.Public())
		if err != nil {
			t.Fatal(err)
		}
		return peerauth.Member{ID: [16]byte{id}, Identity: fmt.Sprintf("spiffe://reviewed.test/author-%d", id),
			Origin: fmt.Sprintf("https://127.0.0.1:%d", 17800+int(id)), SPKI: sha256.Sum256(spki)}
	}
	oldMember, newMember := member(1, donor), member(2, next)
	donorOrigin, localOrigin := hlc.NodeID{1}, hlc.NodeID{2}
	local := authorcustody.Identity{Domain: domain.Digest(), Member: newMember.ID, Origin: localOrigin, Key: [32]byte(next.Public().(ed25519.PublicKey))}
	priorManifest := peerauth.Manifest{Version: 1, CohortRevision: 1, Domain: domain, IssuedAt: now.Add(-time.Minute),
		ExpiresAt: now.Add(2 * time.Minute), Members: []peerauth.Member{oldMember}}
	activeManifest := priorManifest
	activeManifest.Version, activeManifest.CohortRevision = 2, 2
	activeManifest.Members = []peerauth.Member{oldMember, newMember}
	priorRoster, err := peerauth.SignManifest(priorManifest, operator)
	if err != nil {
		t.Fatal(err)
	}
	activeRoster, err := peerauth.SignManifest(activeManifest, operator)
	if err != nil {
		t.Fatal(err)
	}
	bind := func(manifest peerauth.Manifest, member peerauth.Member, origin hlc.NodeID, key ed25519.PrivateKey) historycoverage.Binding {
		t.Helper()
		binding, err := historycoverage.BindAuthor(manifest.Cohort(), member, origin, key.Public().(ed25519.PublicKey))
		if err != nil {
			t.Fatal(err)
		}
		return binding
	}
	format := pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1
	empty, err := historycoverage.EmptyGenesisCut(format, donorOrigin, historycoverage.ReceiptEpochPolicy{})
	if err != nil {
		t.Fatal(err)
	}
	priorBinding := bind(priorManifest, oldMember, donorOrigin, donor)
	genesis := historycoverage.Certificate{Domain: domain.Digest(), Epoch: 1, ActiveRoster: historycoverage.RosterDigest(priorRoster),
		Donor: oldMember.ID, Cut: empty, Starts: now.Add(-time.Second).UnixNano(), Ends: now.Add(time.Minute).UnixNano(),
		Authors: []historycoverage.Author{{Binding: priorBinding, FirstSeq: 1}}}
	sign := func(cert historycoverage.Certificate) []byte {
		t.Helper()
		message, err := cert.DonorSigningMessage()
		if err != nil {
			t.Fatal(err)
		}
		copy(cert.DonorSignature[:], ed25519.Sign(donor, message))
		message, err = cert.OperatorSigningMessage()
		if err != nil {
			t.Fatal(err)
		}
		copy(cert.OperatorSignature[:], ed25519.Sign(operator, message))
		raw, err := cert.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	priorRaw := sign(genesis)
	base := genesisPlan{Domain: fmt.Sprintf("%x", domain.Digest()), Donor: fmt.Sprintf("%x", oldMember.ID),
		Format: "graph-only", Starts: now, Ends: now.Add(time.Minute), Authors: []genesisAuthorPlan{
			{Member: fmt.Sprintf("%x", oldMember.ID), Origin: fmt.Sprintf("%x", donorOrigin), Key: fmt.Sprintf("%x", priorBinding.Key)},
			{Member: fmt.Sprintf("%x", local.Member), Origin: fmt.Sprintf("%x", local.Origin), Key: fmt.Sprintf("%x", local.Key)},
		}}
	plan := successorAuthorPlan{genesisPlan: base, PreviousEpoch: 1, Epoch: 2,
		PreviousCertificate: fmt.Sprintf("%x", sha256.Sum256(priorRaw)), PreviousRoster: fmt.Sprintf("%x", genesis.ActiveRoster),
		ActiveRoster: fmt.Sprintf("%x", historycoverage.RosterDigest(activeRoster))}
	root := t.TempDir()
	write := func(name string, raw []byte) string {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	planBytes, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	files := DataAuthorSuccessorPriorFiles{Plan: write("plan.json", planBytes), Certificate: write("prior", priorRaw), Roster: write("roster", priorRoster)}
	prior, roster, reviewed, err := readReviewedSuccessorPredecessor(local, domain, public, files)
	if err != nil || prior.Digest() != sha256.Sum256(priorRaw) || !bytes.Equal(roster, priorRoster) || reviewed.Epoch != 2 {
		t.Fatalf("reviewed prior did not authenticate the exact certificate and roster: %v", err)
	}
	other := genesis
	other.Ends++
	changed := files
	changed.Certificate = write("other-signed-prior", sign(other))
	if _, _, _, err := readReviewedSuccessorPredecessor(local, domain, public, changed); !errors.Is(err, historycoverage.ErrInvalid) {
		t.Fatalf("different operator-signed prior bypassed the reviewed digest: %v", err)
	}
	changed = files
	changed.Roster = write("other-signed-roster", activeRoster)
	if _, _, _, err := readReviewedSuccessorPredecessor(local, domain, public, changed); !errors.Is(err, historycoverage.ErrInvalid) {
		t.Fatalf("different operator-signed roster bypassed the reviewed digest: %v", err)
	}
	reuse := local
	reuse.Origin = donorOrigin
	if _, _, _, err := readReviewedSuccessorPredecessor(reuse, domain, public, files); !errors.Is(err, authorcustody.ErrConflict) {
		t.Fatalf("reused predecessor Origin was treated as new: %v", err)
	}
	reuse = local
	reuse.Member = oldMember.ID
	if _, _, _, err := readReviewedSuccessorPredecessor(reuse, domain, public, files); !errors.Is(err, authorcustody.ErrConflict) {
		t.Fatalf("reused predecessor Member was treated as new: %v", err)
	}
	if _, _, _, err := readInstallSuccessorPredecessor(t.Context(), nil, authorcustody.State{Phase: authorcustody.Frozen},
		PeerIdentityConfig{}, domain, public, files); err == nil {
		t.Fatal("frozen receiver accepted a local predecessor override")
	}
	successor := historycoverage.Certificate{Domain: domain.Digest(), PreviousEpoch: 1, Epoch: 2, PreviousCertificate: prior.Digest(),
		PredecessorRoster: prior.ActiveRosterDigest(), ActiveRoster: historycoverage.RosterDigest(activeRoster), Donor: oldMember.ID,
		Starts: now.UnixNano(), Ends: base.Ends.UnixNano(), Cut: historycoverage.Cut{Format: format, Generation: 1, Revision: 5, LocalSeq: 1,
			HLC: hlc.Timestamp{WallNs: now.UnixNano(), NodeID: donorOrigin}, OriginCount: 1,
			OriginDigest: [32]byte{1}, RetirementDigest: [32]byte{2}, SnapshotDigest: [32]byte{3}},
		Authors: []historycoverage.Author{{Binding: bind(activeManifest, oldMember, donorOrigin, donor), FirstSeq: 2},
			{Binding: bind(activeManifest, newMember, localOrigin, next), FirstSeq: 1}}}
	fence := historycoverage.Fence{Binding: priorBinding, LastSeq: 1, LastHLC: successor.Cut.HLC}
	copy(fence.Signature[:], ed25519.Sign(donor, successor.FenceSigningMessage(fence)))
	successor.Fences = []historycoverage.Fence{fence}
	trust := historycoverage.Trust{Domain: domain, OperatorKey: public, Prior: prior.Anchor(), PredecessorRoster: priorRoster, ActiveRoster: activeRoster}
	verified, err := historycoverage.Verify(sign(successor), trust, now, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkReviewedSuccessor(*reviewed, prior, verified, activeRoster, domain, public, ReceiptConfig{Mode: ReceiptModeGraphOnly}); err != nil {
		t.Fatal(err)
	}
	reviewed.Authors[1].Origin = fmt.Sprintf("%x", hlc.NodeID{3})
	if err := checkReviewedSuccessor(*reviewed, prior, verified, activeRoster, domain, public, ReceiptConfig{Mode: ReceiptModeGraphOnly}); !errors.Is(err, authorcustody.ErrConflict) {
		t.Fatalf("successor's signed author differed from the independently reviewed binding: %v", err)
	}
}
