package dataruntime

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/tarp"
	"golang.org/x/sys/unix"
)

func TestAuthorGenesisSelectsOneCertificateAcrossCohortAndRestarts(t *testing.T) {
	testAuthorGenesisSelection(t, false)
}

func TestAuthorGenesisPhysicalCustodyENOSPC(t *testing.T) {
	testAuthorGenesisSelection(t, true)
}

func testAuthorGenesisSelection(t *testing.T, physical bool) {
	t.Helper()
	for _, format := range []pb.SnapshotFormat{pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT} {
		t.Run(format.String(), func(t *testing.T) {
			ctx := t.Context()
			now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
			observe := func() (time.Time, time.Time, error) { return now, now, nil }
			root := t.TempDir()
			var heldDir string
			var exhaust func() func()
			if physical {
				heldDir, exhaust = PhysicalENOSPCWorkspace(t)
				var custodyVolume, graphVolume unix.Stat_t
				if err := errors.Join(unix.Stat(heldDir, &custodyVolume), unix.Stat(root, &graphVolume)); err != nil ||
					custodyVolume.Dev == graphVolume.Dev {
					t.Fatalf("genesis custody and Graph require separate filesystems: %v", err)
				}
			}
			domain := peerauth.Domain{AuthMode: "off", Deployment: [16]byte{3}, NamespaceFormat: keyspace.Version, TrustDigest: [32]byte{4}}
			operator := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{1}, ed25519.SeedSize))
			operatorPublic := operator.Public().(ed25519.PublicKey)
			manifest := peerauth.Manifest{Version: 1, CohortRevision: 1, Domain: domain,
				IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Minute)}
			var receipt *mutationreceipt.Config
			var receiptPolicy [32]byte
			var receiptEpoch mutationreceipt.Epoch
			if format == pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT {
				receipt = &mutationreceipt.Config{Epoch: mutationreceipt.Epoch{1}, Retention: time.Hour, MaxEntries: 32, MaxBytes: 1 << 20}
				receiptEpoch = receipt.Epoch
				store, err := mutationreceipt.New(*receipt)
				if err != nil {
					t.Fatal(err)
				}
				receiptPolicy = store.PolicyFingerprint()
			}
			type node struct {
				graph, journal string
				db             *graphstore.DB
				owner          *authorcustody.Owner
				identity       authorcustody.Identity
				workload       ed25519.PrivateKey
			}
			var nodes [2]node
			for i := range nodes {
				n := &nodes[i]
				var err error
				n.graph = filepath.Join(root, fmt.Sprintf("graph-%d", i))
				n.journal = filepath.Join(root, fmt.Sprintf("author-%d", i))
				if physical && i == 0 {
					n.journal = filepath.Join(heldDir, "custody")
				}
				n.db, err = graphstore.Open(ctx, n.graph, hlc.NodeID{})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = n.db.Close() })
				n.workload = ed25519.NewKeyFromSeed(bytes.Repeat([]byte{byte(i + 2)}, ed25519.SeedSize))
				public := n.workload.Public().(ed25519.PublicKey)
				spki, err := x509.MarshalPKIXPublicKey(public)
				if err != nil {
					t.Fatal(err)
				}
				member := peerauth.Member{
					ID: [16]byte{byte(i + 1)}, Identity: fmt.Sprintf("spiffe://genesis.test/node-%d", i),
					Origin: fmt.Sprintf("https://localhost:%d", 16380+i), SPKI: sha256.Sum256(spki),
				}
				manifest.Members = append(manifest.Members, member)
				n.identity = authorcustody.Identity{Domain: domain.Digest(), Member: member.ID, Origin: n.db.NodeID(), Key: [32]byte(public)}
				if err := EnrollAuthorCustody(ctx, n.db, n.identity); err != nil {
					t.Fatal(err)
				}
				if err := InitializeAuthorCustodyCut(ctx, n.db, keyspace.Version, receipt, now.Add(time.Duration(i)*time.Second)); err != nil {
					t.Fatal(err)
				}
				n.owner, err = authorcustody.CreateUnenrolled(n.journal, n.identity)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = n.owner.Close() })
			}
			roster, err := peerauth.SignManifest(manifest, operator)
			if err != nil {
				t.Fatal(err)
			}
			cut, err := historycoverage.EmptyGenesisCut(format, nodes[0].identity.Origin, receiptPolicy)
			if err != nil {
				t.Fatal(err)
			}
			certificate := historycoverage.Certificate{Domain: domain.Digest(), Epoch: 1,
				ActiveRoster: historycoverage.RosterDigest(roster), Donor: nodes[0].identity.Member, Cut: cut,
				Starts: now.Add(-time.Second).UnixNano(), Ends: now.Add(time.Minute).UnixNano()}
			for i, member := range manifest.Members {
				binding, err := historycoverage.BindAuthor(manifest.Cohort(), member, nodes[i].identity.Origin, nodes[i].identity.Key[:])
				if err != nil {
					t.Fatal(err)
				}
				certificate.Authors = append(certificate.Authors, historycoverage.Author{Binding: binding, FirstSeq: 1})
			}
			sign := func(c historycoverage.Certificate) AuthorCoverageSelection {
				t.Helper()
				body, err := c.DonorSigningMessage()
				if err != nil {
					t.Fatal(err)
				}
				copy(c.DonorSignature[:], ed25519.Sign(nodes[0].workload, body))
				body, err = c.OperatorSigningMessage()
				if err != nil {
					t.Fatal(err)
				}
				copy(c.OperatorSignature[:], ed25519.Sign(operator, body))
				raw, err := c.MarshalBinary()
				if err != nil {
					t.Fatal(err)
				}
				return AuthorCoverageSelection{Certificate: raw, Roster: roster}
			}
			signed := sign(certificate)
			activate := func(n node, selected AuthorCoverageSelection, sample func() (time.Time, time.Time, error)) (*historycoverage.Verified, error) {
				return SelectAuthorGenesis(ctx, n.db, n.owner, keyspace.Version, selected, domain, operatorPublic, sample)
			}
			for _, rejected := range []historycoverage.Certificate{
				func() historycoverage.Certificate { v := certificate; v.Authors = v.Authors[:1]; return v }(),
				func() historycoverage.Certificate { v := certificate; v.Cut.SnapshotDigest[0] ^= 1; return v }(),
			} {
				if _, err := activate(nodes[0], sign(rejected), observe); err == nil {
					t.Fatal("partial cohort or mismatched native genesis was accepted")
				}
			}
			if _, err := ReadAuthorCoverageSelection(ctx, nodes[0].db); !errors.Is(err, tarp.ErrNotFound) {
				t.Fatalf("rejected genesis left a selected artifact: %v", err)
			}
			first := &nodes[0]
			var release func()
			if physical {
				raw, err := os.ReadFile(first.journal)
				if err != nil {
					t.Fatal(err)
				}
				clearPressure := exhaust()
				if _, err := activate(*first, signed, observe); !errors.Is(err, syscall.ENOSPC) || first.db.CommittedRevision() != 1 {
					t.Fatalf("genesis with no custody capacity reached native selection: %v", err)
				}
				after, err := os.ReadFile(first.journal)
				if err != nil || !bytes.Equal(after, raw) {
					t.Fatalf("refused preparation changed canonical custody: %v", err)
				}
				if _, err := ReadAuthorCoverageSelection(ctx, first.db); !errors.Is(err, tarp.ErrNotFound) {
					t.Fatalf("refused preparation selected a native artifact: %v", err)
				}
				clearPressure()
			}
			reopenFirst := func() {
				t.Helper()
				if err := errors.Join(first.db.Close(), first.owner.Close()); err != nil {
					t.Fatal(err)
				}
				var err error
				first.db, err = graphstore.OpenExisting(ctx, first.graph, first.identity.Origin)
				if err != nil {
					t.Fatal(err)
				}
				first.owner, err = authorcustody.Open(first.journal, first.identity)
				if err != nil {
					t.Fatal(err)
				}
			}
			beforeAttempt := errors.New("clock unavailable after custody preparation")
			if _, err := activate(*first, signed, func() (time.Time, time.Time, error) {
				state, err := first.owner.State()
				if err != nil {
					return time.Time{}, time.Time{}, err
				}
				if state.IsSelectingGenesis() {
					return time.Time{}, time.Time{}, beforeAttempt
				}
				return observe()
			}); !errors.Is(err, beforeAttempt) || first.db.CommittedRevision() != 1 {
				t.Fatalf("lost preselector authority advanced the native cut: %v", err)
			}
			if _, err := ReadAuthorCoverageSelection(ctx, first.db); !errors.Is(err, tarp.ErrNotFound) {
				t.Fatalf("lost preselector authority selected a certificate: %v", err)
			}
			reopenFirst()
			other := certificate
			other.Ends++
			replacement := sign(other)
			if err := CheckAuthorGenesisPreimage(ctx, first.db, first.owner, keyspace.Version, replacement, format, receiptPolicy, receiptEpoch); !errors.Is(err, authorcustody.ErrConflict) {
				t.Fatalf("replacement genesis passed preflight with the predecessor selected: %v", err)
			}
			if _, err := activate(*first, replacement, observe); !errors.Is(err, authorcustody.ErrConflict) {
				t.Fatalf("prepared custody admitted a different certificate before native selection: %v", err)
			}
			if err := CheckAuthorGenesisPreimage(ctx, first.db, first.owner, keyspace.Version, signed, format, receiptPolicy, receiptEpoch); err != nil {
				t.Fatalf("exact prepared genesis failed retry preflight: %v", err)
			}
			expired := errors.New("clock unavailable after native preparation")
			observations := 0
			if _, err := activate(*first, signed, func() (time.Time, time.Time, error) {
				observations++
				if first.db.CommittedRevision() == 2 {
					return time.Time{}, time.Time{}, expired
				}
				if physical && observations == 2 {
					release = exhaust()
				}
				return observe()
			}); !errors.Is(err, expired) {
				t.Fatalf("expected prepared but inactive genesis: %v", err)
			}
			pending, err := first.owner.State()
			if err != nil || !pending.IsSelectingGenesis() || pending.Selection.Epoch.Certificate != sha256.Sum256(signed.Certificate) ||
				physical && release == nil || first.db.CommittedRevision() != 2 {
				t.Fatalf("activation did not preserve the prepared checkpoint before final trusted sample: %+v, %v", pending, err)
			}
			reopenFirst()
			if err := CheckAuthorGenesisPreimage(ctx, first.db, first.owner, keyspace.Version, replacement, format, receiptPolicy, receiptEpoch); !errors.Is(err, authorcustody.ErrConflict) {
				t.Fatalf("replacement genesis passed stopped startup preflight: %v", err)
			}
			if _, _, err := ReadAuthorGenesisProfile(ctx, first.db, first.owner, keyspace.Version); !errors.Is(err, authorcustody.ErrConflict) {
				t.Fatalf("prepared Graph allowed a new donor attestation: %v", err)
			}
			if err := CheckAuthorGenesisPreimage(ctx, first.db, first.owner, keyspace.Version, signed, format, receiptPolicy, receiptEpoch); err != nil {
				t.Fatalf("exact interrupted selection failed stopped startup preflight: %v", err)
			}
			if _, err := activate(nodes[0], replacement, observe); !errors.Is(err, authorcustody.ErrConflict) {
				t.Fatalf("prepared Graph accepted replacement genesis: %v", err)
			}
			for i := range nodes {
				n := &nodes[i]
				if _, err := activate(*n, signed, observe); err != nil {
					t.Fatal(err)
				}
				if err := errors.Join(n.db.Close(), n.owner.Close()); err != nil {
					t.Fatal(err)
				}
				n.db, err = graphstore.OpenExisting(ctx, n.graph, n.identity.Origin)
				if err != nil {
					t.Fatal(err)
				}
				n.owner, err = authorcustody.Open(n.journal, n.identity)
				if err != nil {
					t.Fatal(err)
				}
				state, err := n.owner.State()
				if err != nil || state.Phase != authorcustody.Active || state.Epoch.Certificate != sha256.Sum256(signed.Certificate) {
					t.Fatalf("did not retain the same active genesis: %+v, %v", state, err)
				}
				if i == 0 && (state.Acknowledged != pending.Selection.After || state.Revision != pending.Revision+1) {
					t.Fatalf("activation after interruption did not select the exact prepared checkpoint: %+v", state)
				}
				selected, err := ReadAuthorCoverageSelection(ctx, n.db)
				if err != nil {
					t.Fatal(err)
				}
				verified, err := historycoverage.RestoreSelected(selected.Certificate, domain, operatorPublic, selected.Roster,
					historycoverage.Selection{Epoch: state.Epoch.Number, Certificate: state.Epoch.Certificate, ActiveRoster: state.Epoch.Roster})
				if err != nil {
					t.Fatal(err)
				}
				if err := CheckAuthorCoverageEpoch(verified, n.identity, state.Epoch); err != nil {
					t.Fatal(err)
				}
			}
			if release != nil {
				release()
				t.Log("genesis settled the exact native postimage after cold reopen with zero available custody blocks")
			}
		})
	}
}
