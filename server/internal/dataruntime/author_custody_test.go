package dataruntime

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/tarp"
)

func TestAuthorCustodyOwnsNativePublicationAndRejectsOldImage(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dataDir, journal := filepath.Join(dir, "data"), filepath.Join(dir, "custody")
	node := hlc.NodeID{0x15}
	db, err := graphstore.Open(ctx, dataDir, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	now := time.Now().UTC()
	identity, owner, verified, private := selectTestAuthorEpoch(t, ctx, db, journal, now)
	t.Cleanup(func() { _ = owner.Close() })
	older := filepath.Join(dir, "old-backup")
	if _, err := db.Backup(ctx, older, nil, func(uint64, uint64, *tarp.Snapshot) error { return nil }); err != nil {
		t.Fatal(err)
	}

	denyAfterPrep := true
	leaseEnded := errors.New("test signed lease ended during checkpoint sync")
	authorize := func(_ context.Context, epoch authorcustody.Epoch) error {
		state, err := owner.State()
		if err != nil {
			return err
		}
		if epoch != state.Epoch || denyAfterPrep && state.Pending != nil {
			return leaseEnded
		}
		return nil
	}
	openRuntime := func(db *graphstore.DB, author *AuthorCustodyRuntime) (*ServingRuntime, error) {
		graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](time.Hour)
		graph.RetainDanglingEdgeHistory()
		stage, err := RestoreNamespacedGraphOnlyStorage(ctx, graph, db)
		if err != nil {
			return nil, err
		}
		return NewTarpGraphServingRuntimeWithAuthor(ctx, graph, db, mutationlog.Options{Capacity: 4}, stage, keyspace.Version, author)
	}
	if runtime, err := openRuntime(db, nil); !errors.Is(err, ErrAuthorCustodyRequired) {
		if runtime != nil {
			_ = runtime.Close()
		}
		t.Fatalf("runtime without independent custody accepted marked image: %v", err)
	}
	author := &AuthorCustodyRuntime{Owner: owner, Coverage: verified, Authorize: authorize,
		SignOriginal: func(_ context.Context, epoch authorcustody.Epoch, original historycoverage.Original) ([]byte, error) {
			return verified.SignOriginal(private, original, epoch.Cohort, now, now)
		},
	}
	runtime, err := openRuntime(db, author)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	runtime.RequireManagedGraphProjection()
	executor := runtime.Executor()
	if err := runtime.CertifyStartupInstallation(executor, runtime.Replication(), 0); err != nil {
		t.Fatal(err)
	}
	put := func() error {
		_, err := executor.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: "data:author"}}})
		return err
	}
	revision := db.CommittedRevision()
	if err := put(); !errors.Is(err, leaseEnded) || db.CommittedRevision() != revision {
		t.Fatalf("lost lease crossed the native commit: revision=%d error=%v", db.CommittedRevision(), err)
	}
	state, err := owner.State()
	if err != nil || state.Pending != nil || state.Acknowledged.Origin.LastSeq != 0 {
		t.Fatalf("definite refusal did not settle the exact intent: %+v %v", state, err)
	}
	denyAfterPrep = false
	live, err := runtime.log.SubscribeTail(1, 4, func(entry mutationlog.Entry) (mutationlog.Entry, error) {
		frame, err := subscribeMutationFrame(entry.Op)
		entry.Op = frame.GetMutation()
		return entry, err
	})
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	if err := put(); err != nil {
		t.Fatal(err)
	}
	state, err = owner.State()
	if err != nil || state.Pending != nil || state.Acknowledged.Origin.LastSeq != 1 || state.Acknowledged.Original == ([32]byte{}) {
		t.Fatalf("acknowledged write does not have a settled native intent: %+v %v", state, err)
	}
	var proof []byte
	select {
	case entry := <-live.Entries():
		mutation, ok := entry.Op.(*pb.Mutation)
		if !ok {
			t.Fatalf("live tail lost the Original: %v", live.Err())
		}
		proof = mutation.GetD4OriginalProof()
		statement, err := incomingOriginalStatement(withoutAuthorProof(mutation), false)
		if err != nil || verified.VerifyRetainedOriginal(statement, proof) != nil {
			t.Fatalf("live tail lost the author's exact proof: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("live tail did not release the Original")
	}
	if err := live.Close(); err != nil {
		t.Fatal(err)
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	owner, err = authorcustody.OpenBound(journal, identity.Digest())
	if err != nil {
		t.Fatal(err)
	}
	author.Owner = owner
	staleDir := filepath.Join(dir, "old-restored")
	if err := graphstore.Restore(ctx, older, staleDir); err != nil {
		t.Fatal(err)
	}
	stale, err := graphstore.OpenExisting(ctx, staleDir, node)
	if err != nil {
		t.Fatal(err)
	}
	defer stale.Close()
	if restored, err := openRuntime(stale, author); !errors.Is(err, authorcustody.ErrConflict) {
		if restored != nil {
			_ = restored.Close()
		}
		t.Fatalf("older Graph image restored prior write authority: %v", err)
	}
	current, err := graphstore.OpenExisting(ctx, dataDir, node)
	if err != nil {
		t.Fatal(err)
	}
	defer current.Close()
	reopened, err := openRuntime(current, author)
	if err != nil {
		t.Fatalf("settled native cut failed to reopen: %v", err)
	}
	defer reopened.Close()
	reader, err := reopened.tarp.Pin()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	ref, ok := reopened.log.LookupRetainedReference(1)
	if !ok {
		t.Fatal("reopen lost the retained Original reference")
	}
	entry, err := reader.Read(ref)
	if err != nil {
		t.Fatal(err)
	}
	frame, err := subscribeMutationFrame(entry.Op)
	if err != nil || !bytes.Equal(frame.GetMutation().GetD4OriginalProof(), proof) {
		t.Fatalf("reopened Relay proof differs from live tail: %v", err)
	}
	if err := errors.Join(reader.Close(), reopened.Close()); err != nil {
		t.Fatal(err)
	}
	stopped, err := graphstore.OpenExisting(ctx, dataDir, node)
	if err != nil {
		t.Fatal(err)
	}
	defer stopped.Close()
	if cut, err := VerifyStoppedAuthorCut(ctx, stopped, keyspace.Version, verified, nil, true); err != nil || cut.Original != state.Acknowledged.Original {
		t.Fatalf("stopped fence lost settled Original: %+v %v", cut, err)
	}
	// Corrupt only the retained signature bytes. The selected manifest and
	// latest local Origin still report their previous, matching evidence.
	if err := stopped.UpdateServiceRows(ctx, func(gen uint64, snap *tarp.Snapshot, writer graphstore.Writer) error {
		key := tarpEntryKey(gen, 1)
		raw, err := snap.GetContext(ctx, key)
		if err != nil {
			return err
		}
		raw[len(raw)-1] ^= 1
		writer.Put(key, raw)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if cut, err := VerifyStoppedAuthorCut(ctx, stopped, keyspace.Version, verified, nil, true); err == nil || cut != (authorcustody.Cut{}) {
		t.Fatalf("stopped fence authorized corrupted retained history: %+v %v", cut, err)
	}
}

func selectTestAuthorEpoch(t *testing.T, ctx context.Context, db *graphstore.DB, journal string, now time.Time) (authorcustody.Identity, *authorcustody.Owner, *historycoverage.Verified, ed25519.PrivateKey) {
	t.Helper()
	operator, operatorPrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	domain := peerauth.Domain{Deployment: [16]byte{7}, NamespaceFormat: keyspace.Version, AuthMode: "off", TrustDigest: [32]byte{8}}
	member := peerauth.Member{ID: [16]byte{9}, Identity: "spiffe://author-custody.test/node-a", Origin: "https://127.0.0.1:17300", SPKI: sha256.Sum256(der)}
	manifest := peerauth.Manifest{Version: 1, CohortRevision: 1, Domain: domain,
		IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(3 * time.Minute), Members: []peerauth.Member{member}}
	roster, err := peerauth.SignManifest(manifest, operatorPrivate)
	if err != nil {
		t.Fatal(err)
	}
	identity := authorcustody.Identity{Domain: domain.Digest(), Member: member.ID, Origin: db.NodeID(), Key: [32]byte(public)}
	if err := EnrollAuthorCustody(ctx, db, identity); err != nil {
		t.Fatal(err)
	}
	if err := InitializeAuthorCustodyCut(ctx, db, keyspace.Version, nil, now); err != nil {
		t.Fatal(err)
	}
	owner, err := authorcustody.CreateUnenrolled(journal, identity)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = owner.Close() })
	binding, err := historycoverage.BindAuthor(manifest.Cohort(), member, db.NodeID(), public)
	if err != nil {
		t.Fatal(err)
	}
	cut, err := historycoverage.EmptyGenesisCut(pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, db.NodeID(), [32]byte{})
	if err != nil {
		t.Fatal(err)
	}
	certificate := historycoverage.Certificate{Domain: domain.Digest(), Epoch: 1, ActiveRoster: historycoverage.RosterDigest(roster),
		Starts: now.Add(-time.Second).UnixNano(), Ends: now.Add(time.Minute).UnixNano(), Donor: member.ID, Cut: cut,
		Authors: []historycoverage.Author{{Binding: binding, FirstSeq: 1}}}
	donorMessage, err := certificate.DonorSigningMessage()
	if err != nil {
		t.Fatal(err)
	}
	certificate.DonorSignature = [ed25519.SignatureSize]byte(ed25519.Sign(private, donorMessage))
	operatorMessage, err := certificate.OperatorSigningMessage()
	if err != nil {
		t.Fatal(err)
	}
	certificate.OperatorSignature = [ed25519.SignatureSize]byte(ed25519.Sign(operatorPrivate, operatorMessage))
	raw, err := certificate.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	verified, err := SelectAuthorGenesis(ctx, db, owner, keyspace.Version, AuthorCoverageSelection{Certificate: raw, Roster: roster}, domain, operator,
		func() (time.Time, time.Time, error) { return now, now, nil })
	if err != nil {
		t.Fatal(err)
	}
	return identity, owner, verified, private
}
