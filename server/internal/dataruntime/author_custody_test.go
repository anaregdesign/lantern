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
	identity, owner := selectTestAuthorEpoch(t, ctx, db, journal, now)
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
	runtime, err := openRuntime(db, &AuthorCustodyRuntime{Owner: owner, Authorize: authorize})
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
	if err := put(); err != nil {
		t.Fatal(err)
	}
	state, err = owner.State()
	if err != nil || state.Pending != nil || state.Acknowledged.Origin.LastSeq != 1 || state.Acknowledged.Original == ([32]byte{}) {
		t.Fatalf("acknowledged write does not have a settled native intent: %+v %v", state, err)
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	owner, err = authorcustody.OpenBound(journal, identity.Digest())
	if err != nil {
		t.Fatal(err)
	}
	author := &AuthorCustodyRuntime{Owner: owner, Authorize: authorize}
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
}

// The Ed25519 fixture authorizes activation independently of the native store.
// It supplies the empty cut for testing the local WAL/custody join only.
func selectTestAuthorEpoch(t *testing.T, ctx context.Context, db *graphstore.DB, journal string, now time.Time) (authorcustody.Identity, *authorcustody.Owner) {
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
	var native authorcustody.Cut
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		var err error
		native, err = ReadAuthorCustodyCut(ctx, view, keyspace.Version, true)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	binding, err := historycoverage.BindAuthor(manifest.Cohort(), member, db.NodeID(), public)
	if err != nil {
		t.Fatal(err)
	}
	empty := sha256.Sum256(nil)
	cut := historycoverage.Cut{Format: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, Generation: native.Generation, Revision: native.Revision,
		HLC: hlc.Timestamp{WallNs: now.UnixNano(), NodeID: db.NodeID()}, OriginDigest: empty, RetirementDigest: empty, SnapshotDigest: native.Rows}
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
	verified, err := historycoverage.Verify(raw, historycoverage.Trust{Domain: domain, OperatorKey: operator, Genesis: true, ActiveRoster: roster}, now, now)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(verified.Bytes(), raw) {
		t.Fatal("detached authority changed the signed genesis")
	}
	if err := owner.BeginSelection(verified, cut, func(hlc.NodeID) (historycoverage.OriginPoint, error) {
		return historycoverage.OriginPoint{}, nil
	}, native, native); err != nil {
		t.Fatal(err)
	}
	if err := owner.FinishSelection(verified, native, now, now); err != nil {
		t.Fatal(err)
	}
	return identity, owner
}
