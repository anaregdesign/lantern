package dataruntime

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"path/filepath"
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
)

func TestReconcileAuthorSuccessorRequiresExactSelectedNativeCut(t *testing.T) {
	for _, tc := range []struct {
		name    string
		receipt bool
		corrupt bool
	}{
		{name: "GraphOnly"},
		{name: "Receipt", receipt: true},
		{name: "different rows at same native positions", corrupt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			now := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
			root := t.TempDir()
			path, journal := filepath.Join(root, "graph"), filepath.Join(root, "journal")
			db, err := graphstore.Open(ctx, path, hlc.NodeID{})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			var policy *mutationreceipt.Config
			var receiptPolicy historycoverage.ReceiptEpochPolicy
			format := pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1
			if tc.receipt {
				policy = &mutationreceipt.Config{Epoch: mutationreceipt.Epoch{5}, Retention: time.Hour, MaxEntries: 8, MaxBytes: 1 << 20}
				validator, err := mutationreceipt.New(*policy)
				if err != nil {
					t.Fatal(err)
				}
				receiptPolicy = historycoverage.ReceiptEpochPolicy{Epoch: policy.Epoch, Fingerprint: validator.PolicyFingerprint()}
				format = pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT
			}
			operator := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{3}, ed25519.SeedSize))
			workload := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{4}, ed25519.SeedSize))
			public := workload.Public().(ed25519.PublicKey)
			spki, err := x509.MarshalPKIXPublicKey(public)
			if err != nil {
				t.Fatal(err)
			}
			domain := peerauth.Domain{Deployment: [16]byte{8}, AuthMode: "off", NamespaceFormat: keyspace.Version, TrustDigest: [32]byte{9}}
			member := peerauth.Member{ID: [16]byte{1}, Identity: "spiffe://author-reconciliation.test/node",
				Origin: "https://127.0.0.1:17801", SPKI: sha256.Sum256(spki)}
			manifest := peerauth.Manifest{Version: 1, CohortRevision: 1, Domain: domain, Members: []peerauth.Member{member},
				IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Minute)}
			roster, err := peerauth.SignManifest(manifest, operator)
			if err != nil {
				t.Fatal(err)
			}
			id := authorcustody.Identity{Domain: domain.Digest(), Member: member.ID, Origin: db.NodeID(), Key: [32]byte(public)}
			if err := EnrollAuthorCustody(ctx, db, id); err != nil {
				t.Fatal(err)
			}
			if err := InitializeAuthorCustodyCut(ctx, db, keyspace.Version, policy, now); err != nil {
				t.Fatal(err)
			}
			owner, err := authorcustody.CreateUnenrolled(journal, id)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = owner.Close() })
			binding, err := historycoverage.BindAuthor(manifest.Cohort(), member, id.Origin, id.Key[:])
			if err != nil {
				t.Fatal(err)
			}
			genesisCut, err := historycoverage.EmptyGenesisCut(format, id.Origin, receiptPolicy)
			if err != nil {
				t.Fatal(err)
			}
			genesis := historycoverage.Certificate{Domain: id.Domain, Epoch: 1, ActiveRoster: historycoverage.RosterDigest(roster),
				Starts: now.Add(-time.Second).UnixNano(), Ends: now.Add(time.Minute).UnixNano(), Donor: id.Member,
				Cut: genesisCut, Authors: []historycoverage.Author{{Binding: binding, FirstSeq: 1}}}
			sign := func(c historycoverage.Certificate) AuthorCoverageSelection {
				t.Helper()
				body, err := c.DonorSigningMessage()
				if err != nil {
					t.Fatal(err)
				}
				copy(c.DonorSignature[:], ed25519.Sign(workload, body))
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
			initial, err := SelectAuthorGenesis(ctx, db, owner, keyspace.Version, sign(genesis), domain, operator.Public().(ed25519.PublicKey),
				func() (time.Time, time.Time, error) { return now, now, nil })
			if err != nil {
				t.Fatal(err)
			}
			state, err := owner.State()
			if err != nil {
				t.Fatal(err)
			}
			before := state.Acknowledged
			next := genesis
			next.PreviousEpoch, next.Epoch, next.PreviousCertificate, next.PredecessorRoster = 1, 2, initial.Digest(), genesis.ActiveRoster
			next.Starts = now.UnixNano()
			next.Cut = historycoverage.Cut{Format: format, Generation: before.Generation, Revision: before.Revision,
				HLC:          hlc.Timestamp{WallNs: now.UnixNano(), NodeID: id.Origin},
				OriginDigest: sha256.Sum256(nil), RetirementDigest: sha256.Sum256(nil), SnapshotDigest: [32]byte{6}}
			fence, err := owner.Freeze(state.Epoch, before, next.Transition(), workload)
			if err != nil {
				t.Fatal(err)
			}
			next.Fences = []historycoverage.Fence{fence.Fence}
			artifact := sign(next)
			verified, err := historycoverage.Verify(artifact.Certificate, historycoverage.Trust{Domain: domain,
				OperatorKey: operator.Public().(ed25519.PublicKey), Prior: initial.Anchor(),
				ActiveRoster: roster, PredecessorRoster: roster}, now, now)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := artifact.marshal()
			if err != nil {
				t.Fatal(err)
			}
			staged, err := db.BeginGenerationContext(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer staged.Abort()
			if err := staged.ApplyContext(ctx, func(generation uint64, writer graphstore.Writer) error {
				relay := tarpRelayCut{first: 1, floor: before.Clock, receipts: tc.receipt}
				writer.Put(tarpServiceKey(generation, tarpRelayManifest), relay.encode(keyspace.Version))
				writer.Put(tarpServiceKey(generation, tarpAuthorCoverage), raw)
				if tc.receipt {
					ledger := tarpReceiptCut{epoch: policy.Epoch, policy: receiptPolicy.Fingerprint, endpoint: [16]byte{7}, highWater: before.Receipt.HighWaterMillis}
					writer.Put(tarpServiceKey(generation, tarpReceiptManifest), ledger.encode())
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			var after authorcustody.Cut
			var candidate TarpBackupWitness
			stop := errors.New("interrupted after native selection witness")
			validate := func(active, staged uint64, snap *tarp.Snapshot) error {
				var err error
				candidate, err = ReadTarpBackupWitness(ctx, id.Origin, staged, snap, keyspace.Version)
				return err
			}
			prepare := func(w graphstore.GenerationSelectionWitness) error {
				var err error
				if w.Before.Generation != before.Generation || w.Before.Revision != before.Revision || w.Before.Digest != before.Rows {
					return authorcustody.ErrConflict
				}
				after, err = authorCustodyCut(candidate, w.After.Revision)
				if err != nil {
					return err
				}
				after.Rows = w.After.Digest
				if err := owner.BeginSelection(verified, verified.Cut(), func(hlc.NodeID) (historycoverage.OriginPoint, error) {
					return before.Origin, nil
				}, before, after); err != nil {
					return err
				}
				return stop
			}
			if _, err := staged.PublishWithSelectionWitness(ctx, validate, graphstore.TombstoneWitnesses{}, prepare); !errors.Is(err, stop) {
				t.Fatalf("could not interrupt the prepared selection: %v", err)
			}
			reloads, observations := 0, 0
			expired := false
			resolve := func(ctx context.Context, identity authorcustody.Identity, epoch authorcustody.Epoch) (*historycoverage.Verified, error) {
				reloads++
				if identity != id {
					return nil, authorcustody.ErrConflict
				}
				selected, err := ReadAuthorCoverageSelection(ctx, db)
				if err != nil {
					return nil, err
				}
				return historycoverage.RestoreSelected(selected.Certificate, domain, operator.Public().(ed25519.PublicKey),
					selected.Roster, historycoverage.Selection{Epoch: epoch.Number, Certificate: epoch.Certificate, ActiveRoster: epoch.Roster})
			}
			observe := func(context.Context, authorcustody.Identity, authorcustody.Epoch) (time.Time, time.Time, error) {
				observations++
				if expired {
					return now, verified.Deadline(), nil
				}
				return now, now, nil
			}
			reconcile := func() (*historycoverage.Verified, error) {
				return ReconcileAuthorSuccessor(ctx, db, owner, keyspace.Version, policy, resolve, observe)
			}
			if _, err := reconcile(); !errors.Is(err, authorcustody.ErrFrozen) || reloads != 0 || observations != 0 {
				t.Fatalf("predecessor did not stay fenced before any trust or time work: %v", err)
			}
			if tc.corrupt {
				if err := staged.ApplyContext(ctx, func(generation uint64, writer graphstore.Writer) error {
					writer.Put(tarpServiceKey(generation, 80), []byte("different full row witness"))
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := staged.Publish(ctx, nil); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(db.Close(), owner.Close()); err != nil {
				t.Fatal(err)
			}
			db, err = graphstore.OpenExisting(ctx, path, id.Origin)
			if err != nil {
				t.Fatal(err)
			}
			owner, err = authorcustody.Open(journal, id)
			if err != nil {
				t.Fatal(err)
			}
			if tc.corrupt {
				if _, err := reconcile(); !errors.Is(err, authorcustody.ErrConflict) || observations != 0 {
					t.Fatalf("different fully staged rows activated: %v", err)
				}
				return
			}
			expired = true
			if _, err := reconcile(); !errors.Is(err, authorcustody.ErrFrozen) {
				t.Fatalf("expired interval activated the successor: %v", err)
			}
			pending, err := owner.State()
			if err != nil || pending.Phase != authorcustody.Selecting {
				t.Fatalf("expired selection lost its independent fence: %v", err)
			}
			expired = false
			got, err := reconcile()
			if err != nil || got.Digest() != verified.Digest() {
				t.Fatalf("exact selected successor did not activate: %v", err)
			}
			active, err := owner.State()
			if err != nil || active.Phase != authorcustody.Active || active.Acknowledged != after {
				t.Fatalf("successor did not preserve its exact selected cut: %v", err)
			}
		})
	}
}
