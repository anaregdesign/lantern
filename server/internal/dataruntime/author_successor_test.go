package dataruntime

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/replication"
	"golang.org/x/sys/unix"
)

func TestInstallStoppedAuthorSuccessorSelectsExactNonemptyGraph(t *testing.T) {
	t.Run("uninterrupted", func(t *testing.T) { testStoppedAuthorSuccessorGraph(t, false, false, nil) })
	t.Run("restart prepared selection", func(t *testing.T) { testStoppedAuthorSuccessorGraph(t, true, false, nil) })
	t.Run("new author", func(t *testing.T) { testStoppedAuthorSuccessorGraph(t, false, true, nil) })
}

func TestStoppedAuthorSuccessorPhysicalCustodyENOSPC(t *testing.T) {
	volume := requirePhysicalENOSPCVolume(t)
	volume.requireEmpty(t)
	testStoppedAuthorSuccessorGraph(t, true, false, &volume)
}

func testStoppedAuthorSuccessorGraph(t *testing.T, restart, join bool, custodyVolume *physicalENOSPCVolume) {
	t.Helper()
	ctx := t.Context()
	now := time.Now().UTC()
	after := now.Add(time.Minute)
	observe := func() (time.Time, time.Time, error) { return after, after, nil }
	root := t.TempDir()
	operator := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{10}, ed25519.SeedSize))
	operatorPublic := operator.Public().(ed25519.PublicKey)
	domain := peerauth.Domain{Deployment: [16]byte{11}, NamespaceFormat: keyspace.Version, AuthMode: "off", TrustDigest: [32]byte{12}}
	manifest := peerauth.Manifest{Version: 1, CohortRevision: 1, Domain: domain, IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(3 * time.Minute)}
	type node struct {
		member   peerauth.Member
		key      ed25519.PrivateKey
		spki     []byte
		origin   hlc.NodeID
		dbPath   string
		journal  string
		identity authorcustody.Identity
		db       *graphstore.DB
		owner    *authorcustody.Owner
		coverage *historycoverage.Verified
		runtime  *ServingRuntime
		before   authorcustody.Cut
	}
	donor := &node{origin: hlc.NodeID{1}, dbPath: filepath.Join(root, "donor"), journal: filepath.Join(root, "donor-custody")}
	target := &node{origin: hlc.NodeID{2}, dbPath: filepath.Join(root, "target"), journal: filepath.Join(root, "target-custody")}
	var custodyDirectory string
	if custodyVolume != nil {
		var graphFS unix.Statfs_t
		if err := unix.Statfs(root, &graphFS); err != nil || graphFS.Fsid == custodyVolume.fs.Fsid {
			t.Fatalf("the Graph and custody checkpoints must use different filesystems for this test: %v", err)
		}
		custodyDirectory = custodyVolume.workspace(t)
		target.journal = filepath.Join(custodyDirectory, "custody")
	}
	for n, item := range []*node{donor, target} {
		item.key = ed25519.NewKeyFromSeed(bytes.Repeat([]byte{byte(20 + n)}, ed25519.SeedSize))
		public := item.key.Public().(ed25519.PublicKey)
		spki, err := x509.MarshalPKIXPublicKey(public)
		if err != nil {
			t.Fatal(err)
		}
		item.spki = spki
		item.member = peerauth.Member{ID: [16]byte{byte(n + 1)}, SPKI: sha256.Sum256(spki)}
	}
	donor.member.Identity, donor.member.Origin = "spiffe://successor.test/donor", "https://127.0.0.1:17901"
	target.member.Identity, target.member.Origin = "spiffe://successor.test/target", "https://127.0.0.1:17902"
	manifest.Members = []peerauth.Member{donor.member, target.member}
	roster, err := peerauth.SignManifest(manifest, operator)
	if err != nil {
		t.Fatal(err)
	}
	rosterDigest := historycoverage.RosterDigest(roster)
	genesisCut, err := historycoverage.EmptyGenesisCut(pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, donor.origin, historycoverage.ReceiptEpochPolicy{})
	if err != nil {
		t.Fatal(err)
	}
	genesis := historycoverage.Certificate{Domain: domain.Digest(), Epoch: 1, ActiveRoster: rosterDigest, Donor: donor.member.ID,
		Starts: now.Add(-time.Second).UnixNano(), Ends: now.Add(3 * time.Second).UnixNano(), Cut: genesisCut}
	for _, item := range []*node{donor, target} {
		public := item.key.Public().(ed25519.PublicKey)
		binding, err := historycoverage.BindAuthor(manifest.Cohort(), item.member, item.origin, public)
		if err != nil {
			t.Fatal(err)
		}
		item.identity = authorcustody.Identity{Domain: domain.Digest(), Member: item.member.ID, Origin: item.origin, Key: [32]byte(public)}
		genesis.Authors = append(genesis.Authors, historycoverage.Author{Binding: binding, FirstSeq: 1})
	}
	sign := func(cert historycoverage.Certificate) []byte {
		t.Helper()
		message, err := cert.DonorSigningMessage()
		if err != nil {
			t.Fatal(err)
		}
		copy(cert.DonorSignature[:], ed25519.Sign(donor.key, message))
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
	genesisRaw := sign(genesis)
	author := func(item *node, selected *historycoverage.Verified, qualified time.Time) *AuthorCustodyRuntime {
		return &AuthorCustodyRuntime{
			Owner: item.owner, Coverage: selected,
			Authorize: func(_ context.Context, epoch authorcustody.Epoch) error {
				return CheckAuthorCoverageEpoch(selected, item.identity, epoch)
			},
			SignOriginal: func(_ context.Context, epoch authorcustody.Epoch, original historycoverage.Original) ([]byte, error) {
				return selected.SignOriginal(item.key, original, epoch.Cohort, qualified, qualified)
			},
		}
	}
	newGraph := func() *graphcache.GraphCache[string, *pb.Vertex] {
		graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0)
		graph.RetainDanglingEdgeHistory()
		return graph
	}
	start := func(item *node, selected *historycoverage.Verified, qualified time.Time) (*ServingRuntime, error) {
		graph := newGraph()
		stage, err := RestoreNamespacedGraphOnlyStorage(ctx, graph, item.db)
		if err != nil {
			return nil, err
		}
		return NewTarpGraphServingRuntimeWithAuthor(ctx, graph, item.db, mutationlog.Options{Capacity: 4}, stage, keyspace.Version, author(item, selected, qualified))
	}
	for _, item := range []*node{donor, target} {
		db, err := graphstore.Open(ctx, item.dbPath, item.origin)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		item.db = db
		if err := EnrollAuthorCustody(ctx, item.db, item.identity); err != nil {
			t.Fatal(err)
		}
		if err := InitializeAuthorCustodyCut(ctx, item.db, keyspace.Version, nil, now); err != nil {
			t.Fatal(err)
		}
		owner, err := authorcustody.CreateUnenrolled(item.journal, item.identity)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = owner.Close() })
		item.owner = owner
		item.coverage, err = SelectAuthorGenesis(ctx, item.db, item.owner, keyspace.Version,
			AuthorCoverageSelection{Certificate: genesisRaw, Roster: roster}, domain, operatorPublic,
			func() (time.Time, time.Time, error) { return now, now, nil })
		if err != nil {
			t.Fatal(err)
		}
		runtime, err := start(item, item.coverage, now)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = runtime.Close() })
		item.runtime = runtime
		if err := runtime.CertifyStartupInstallation(runtime.Executor(), runtime.Replication(), 0); err != nil {
			t.Fatal(err)
		}
	}
	opaque := testAuthorOpaqueVertexFields()
	put := func(item *node, key, value string) {
		t.Helper()
		vertex := &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}}
		if _, err := item.runtime.Executor().PutVertex(ctx, &pb.PutVertexRequest{Vertex: vertex}); err != nil {
			t.Fatal(err)
		}
	}
	// Deliver a valid signed Original past the donor's local skew ceiling.
	// Its fixed wall time remains below the later normalization sample.
	if err := target.runtime.Executor().clock.RestoreFloor(hlc.Timestamp{WallNs: now.Add(45 * time.Second).UnixNano(), NodeID: target.origin}); err != nil {
		t.Fatal(err)
	}
	put(target, "data:receiver", "receiver-witness")
	retained, found := target.runtime.log.LookupRetainedReference(1)
	if !found {
		t.Fatal("receiver did not retain its signed Original")
	}
	pin, err := target.runtime.tarp.Pin()
	if err != nil {
		t.Fatal(err)
	}
	entry, err := pin.Read(retained)
	if closeErr := pin.Close(); err != nil || closeErr != nil {
		t.Fatal(errors.Join(err, closeErr))
	}
	wire, err := subscribeMutationFrame(entry.Op)
	if err != nil {
		t.Fatal(err)
	}
	peer, err := peerauth.CreateStore(peerauth.StoreOptions{Path: filepath.Join(root, "membership"), Key: operatorPublic,
		Domain: domain, Self: donor.member, Now: func() time.Time { return now },
		TimeBounds: func() (time.Time, time.Time, error) { return now, now, nil }}, roster)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	uri, err := url.Parse(target.member.Identity)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{URIs: []*url.URL{uri}, RawSubjectPublicKeyInfo: target.spki, NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour)}
	admission, err := peer.Admit(&tls.ConnectionState{Version: tls.VersionTLS13, PeerCertificates: []*x509.Certificate{leaf},
		VerifiedChains: [][]*x509.Certificate{{leaf}}}, target.member.Origin)
	if err != nil {
		t.Fatal(err)
	}
	if err := donor.runtime.Executor().ApplyMutation(peerauth.WithResponseAdmission(ctx, admission), wire.GetMutation()); err != nil {
		t.Fatal(err)
	}
	put(donor, "data:donor", "stable-donor")
	put(donor, "data:retired", "original")
	if _, err := donor.runtime.Executor().WithTombstoneTTL(20*time.Second).DeleteVertices(ctx, &pb.DeleteVerticesRequest{Keys: []string{"data:retired"}}); err != nil {
		t.Fatal(err)
	}
	setTestAuthorOpaqueVertexFields(t, donor.db, "data:donor", opaque)
	successorManifest := manifest
	var joining *node
	if join {
		key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{22}, ed25519.SeedSize))
		public := key.Public().(ed25519.PublicKey)
		spki, err := x509.MarshalPKIXPublicKey(public)
		if err != nil {
			t.Fatal(err)
		}
		member := peerauth.Member{ID: [16]byte{3}, Identity: "spiffe://successor.test/z-new",
			Origin: "https://127.0.0.1:17903", SPKI: sha256.Sum256(spki)}
		joining = &node{key: key, member: member, origin: hlc.NodeID{3}, dbPath: filepath.Join(root, "joined"), journal: filepath.Join(root, "joined-custody")}
		joining.identity = authorcustody.Identity{Domain: domain.Digest(), Origin: joining.origin, Member: member.ID, Key: [32]byte(public)}
		successorManifest.Version++
		successorManifest.CohortRevision++
		successorManifest.Members = append(slices.Clone(manifest.Members), member)
	}
	activeRoster, err := peerauth.SignManifest(successorManifest, operator)
	if err != nil {
		t.Fatal(err)
	}
	next := historycoverage.Certificate{Domain: domain.Digest(), PreviousEpoch: 1, Epoch: 2, PreviousCertificate: donor.coverage.Digest(),
		PredecessorRoster: rosterDigest, ActiveRoster: historycoverage.RosterDigest(activeRoster), Donor: donor.member.ID, Starts: after.Add(-time.Second).UnixNano(), Ends: after.Add(time.Minute).UnixNano()}
	for _, item := range []*node{donor, target} {
		item.before, err = VerifyStoppedAuthorCut(ctx, item.db, keyspace.Version, item.coverage, nil, true)
		if err != nil {
			t.Fatal(err)
		}
		state, err := item.owner.State()
		if err != nil {
			t.Fatal(err)
		}
		fence, err := item.owner.Freeze(state.Epoch, item.before, next.Transition(), item.key)
		if err != nil || fence.Fence.LastSeq == 0 {
			t.Fatalf("could not fence author %x: %+v %v", item.origin, fence, err)
		}
		next.Fences = append(next.Fences, fence.Fence)
		binding, err := historycoverage.BindAuthor(successorManifest.Cohort(), item.member, item.origin, item.identity.Key[:])
		if err != nil {
			t.Fatal(err)
		}
		next.Authors = append(next.Authors, historycoverage.Author{Binding: binding, FirstSeq: fence.Fence.LastSeq + 1})
		if err := item.runtime.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if joining != nil {
		binding, err := historycoverage.BindAuthor(successorManifest.Cohort(), joining.member, joining.origin, joining.identity.Key[:])
		if err != nil {
			t.Fatal(err)
		}
		next.Authors = append(next.Authors, historycoverage.Author{Binding: binding, FirstSeq: 1})
	}
	openStopped := func(item *node) {
		t.Helper()
		db, err := graphstore.OpenExisting(ctx, item.dbPath, item.origin)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		item.db = db
		owner, err := authorcustody.OpenBound(item.journal, item.identity.Digest())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = owner.Close() })
		item.owner = owner
	}
	openStopped(donor)
	var artifact bytes.Buffer
	next.Cut, err = WriteAuthorSnapshotArtifact(ctx, donor.db, donor.owner, keyspace.Version, nil, after, artifactTestLimits, &artifact)
	if err != nil || next.Cut.OriginCount != 2 || next.Cut.RetirementCount != 1 {
		t.Fatalf("signed donor cut lost Origins or retired cell: %+v %v", next.Cut, err)
	}
	if !donor.before.Clock.Less(target.before.Origin.LastHLC) || next.Cut.HLC.NodeID != donor.origin ||
		next.Cut.HLC.Less(target.before.Origin.LastHLC) {
		t.Fatalf("portable HLC %v does not cover remote Origin %v above donor custody clock %v", next.Cut.HLC, target.before.Origin.LastHLC, donor.before.Clock)
	}
	nextRaw := sign(next)
	verified, err := historycoverage.Verify(nextRaw, historycoverage.Trust{Domain: domain, OperatorKey: operatorPublic, Prior: target.coverage.Anchor(),
		PredecessorRoster: roster, ActiveRoster: activeRoster}, after, after)
	if err != nil {
		t.Fatal(err)
	}
	spool, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(spool, 0700); err != nil {
		t.Fatal(err)
	}
	installerReached := false
	var checkSource func(context.Context) error
	install := func(item *node, raw []byte, sample func() (time.Time, time.Time, error)) error {
		installerReached = false
		stream, err := NewAuthorSnapshotArtifactReader(ctx, bytes.NewReader(raw), artifactTestLimits)
		if err != nil {
			return err
		}
		return InstallStoppedAuthorSuccessor(ctx, item.db, newGraph(), keyspace.Version, nil, false,
			AuthorSuccessorSnapshot{Owner: item.owner, Prior: target.coverage, Successor: verified, Roster: activeRoster, Stream: stream, Observe: sample, CheckSource: checkSource},
			func(rt *ServingRuntime) (replication.SnapshotInstaller, error) {
				installerReached = true
				return replication.NewCertifiedGraphOnlySnapshotInstaller(rt.Executor(),
					replication.GraphSnapshotSpoolConfig{Directory: spool, MaxDiskBytes: 2 << 20, MaxFrameBytes: 1 << 20}, rt.GraphStore().VolumeBudget()), nil
			})
	}
	if joining != nil {
		initialize := func(item *node) {
			t.Helper()
			db, err := graphstore.Open(ctx, item.dbPath, item.origin)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			item.db = db
			if err := EnrollAuthorCustody(ctx, db, item.identity); err != nil {
				t.Fatal(err)
			}
			if err := InitializeAuthorCustodyCut(ctx, db, keyspace.Version, nil, now); err != nil {
				t.Fatal(err)
			}
			owner, err := authorcustody.CreateUnenrolled(item.journal, item.identity)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = owner.Close() })
			item.owner = owner
		}
		for _, rejected := range []struct {
			name string
			id   authorcustody.Identity
		}{
			{"old member", authorcustody.Identity{Domain: joining.identity.Domain, Member: target.identity.Member, Origin: hlc.NodeID{4}, Key: target.identity.Key}},
			{"old Origin", authorcustody.Identity{Domain: joining.identity.Domain, Member: joining.identity.Member, Origin: target.origin, Key: joining.identity.Key}},
		} {
			item := &node{origin: rejected.id.Origin, identity: rejected.id, dbPath: filepath.Join(root, rejected.name),
				journal: filepath.Join(root, rejected.name+"-custody")}
			initialize(item)
			if err := install(item, artifact.Bytes(), observe); !errors.Is(err, authorcustody.ErrConflict) || installerReached {
				t.Fatalf("%s admitted as a fresh author: %v", rejected.name, err)
			}
			if item.db.CommittedRevision() != 1 {
				t.Fatalf("%s touched a native cut", rejected.name)
			}
		}
		initialize(joining)
		if err := install(joining, artifact.Bytes(), observe); err != nil {
			t.Fatal(err)
		}
		openStopped(joining)
		state, err := joining.owner.State()
		if err != nil || state.Phase != authorcustody.Active || state.Epoch.Certificate != verified.Digest() ||
			state.Acknowledged.Origin.LastSeq != 0 || state.Acknowledged.Original != ([32]byte{}) || state.Acknowledged.Generation <= 1 {
			t.Fatalf("new author did not start with an exact empty local Origin in the certified successor: %+v %v", state, err)
		}
		rt, err := start(joining, verified, after)
		if err != nil {
			t.Fatal(err)
		}
		joining.runtime = rt
		defer rt.Close()
		if err := rt.CertifyStartupInstallation(rt.Executor(), rt.Replication(), 0); err != nil {
			t.Fatal(err)
		}
		value, err := rt.Executor().GetVertex(ctx, &pb.GetVertexRequest{Key: "data:donor"})
		if err != nil || value.GetVertex().GetString_() != "stable-donor" {
			t.Fatalf("new author did not recover the donor's nonempty Graph: %v %v", value, err)
		}
		if err := rt.Executor().clock.RestoreFloor(hlc.Timestamp{NodeID: joining.origin, WallNs: after.UnixNano()}); err != nil {
			t.Fatal(err)
		}
		put(joining, "data:joined", "new-author")
		live, err := joining.owner.State()
		if err != nil || live.Acknowledged.Origin.LastSeq != 1 || live.Acknowledged.Original == ([32]byte{}) {
			t.Fatalf("new local Original did not start at 1: %+v %v", live, err)
		}
		return
	}
	openStopped(target)
	changed := bytes.Replace(artifact.Bytes(), []byte("stable-donor"), []byte("forged-donor"), 1)
	if bytes.Equal(changed, artifact.Bytes()) {
		t.Fatal("test did not alter the selected Vertex payload")
	}
	if err := install(target, changed, observe); !errors.Is(err, errAuthorHistoryProof) {
		t.Fatalf("altered signed content did not fail its proof (installer reached %t): %v", installerReached, err)
	}
	if err := errors.Join(target.owner.Close(), target.db.Close()); err != nil {
		t.Fatal(err)
	}
	openStopped(target)
	state, err := target.owner.State()
	if err != nil || state.Phase != authorcustody.Frozen || state.Acknowledged != target.before {
		t.Fatalf("failed artifact changed the old fence: %+v %v", state, err)
	}
	if !restart {
		checks := 0
		revoked := errors.New("donor admission revoked at native selection")
		checkSource = func(context.Context) error {
			checks++
			if checks == 2 {
				return revoked
			}
			return nil
		}
		if err := install(target, artifact.Bytes(), observe); !errors.Is(err, revoked) || checks != 2 || !installerReached {
			t.Fatalf("did not refuse at the final source-admission check: checks=%d installer=%t, %v", checks, installerReached, err)
		}
		checkSource = nil
		if err := errors.Join(target.owner.Close(), target.db.Close()); err != nil {
			t.Fatal(err)
		}
		openStopped(target)
		state, err = target.owner.State()
		if err != nil || state.Phase != authorcustody.Frozen || state.Acknowledged != target.before {
			t.Fatalf("revoked donor admission changed the independent fence: %+v %v", state, err)
		}
		actual, err := VerifyStoppedAuthorCut(ctx, target.db, keyspace.Version, target.coverage, nil, false)
		if err != nil || actual != target.before {
			t.Fatalf("revoked donor admission changed the selected native graph: %+v %v", actual, err)
		}
	}
	if custodyVolume != nil {
		frozen := state
		release := custodyVolume.exhaust(t, custodyDirectory)
		if err := install(target, artifact.Bytes(), observe); !errors.Is(err, syscall.ENOSPC) || !installerReached {
			t.Fatalf("fresh stopped selection did not refuse a full custody filesystem: installer=%t, %v", installerReached, err)
		}
		openStopped(target)
		reopened, err := target.owner.State()
		if err != nil || reopened.Phase != authorcustody.Frozen || reopened.Revision != frozen.Revision ||
			reopened.Acknowledged != frozen.Acknowledged || !bytes.Equal(reopened.Fence, frozen.Fence) {
			t.Fatalf("custody refusal changed the predecessor's frozen checkpoint: %+v, %v", reopened, err)
		}
		actual, err := VerifyStoppedAuthorCut(ctx, target.db, keyspace.Version, target.coverage, nil, false)
		if err != nil || actual != target.before {
			t.Fatalf("custody refusal changed the selected native graph: %+v, %v", actual, err)
		}
		release()
	}
	var releaseCustody func()
	var preparedCut *authorcustody.Cut
	if restart {
		stopBeforeCommit := errors.New("interrupted after durable selection preparation")
		interrupt := func() (time.Time, time.Time, error) {
			state, err := target.owner.State()
			if err != nil {
				return time.Time{}, time.Time{}, err
			}
			if state.Phase == authorcustody.Selecting {
				return time.Time{}, time.Time{}, stopBeforeCommit
			}
			return observe()
		}
		if err := install(target, artifact.Bytes(), interrupt); !errors.Is(err, stopBeforeCommit) {
			t.Fatalf("did not interrupt the exact prepared native selector: %v", err)
		}
		if err := errors.Join(target.owner.Close(), target.db.Close()); err != nil {
			t.Fatal(err)
		}
		openStopped(target)
		var custodyEntries []string
		if custodyVolume != nil {
			prepared, err := target.owner.State()
			if err != nil || prepared.Phase != authorcustody.Selecting || prepared.Selection == nil ||
				prepared.Selection.Before != target.before || prepared.Selection.Epoch.Certificate != verified.Digest() {
				t.Fatalf("prepared custody did not retain the exact signed selector: %+v, %v", prepared, err)
			}
			preparedCut = &prepared.Selection.After
			releaseCustody = custodyVolume.exhaust(t, custodyDirectory)
			custodyEntries = stoppedCustodyEntries(t, custodyDirectory)
		}
		verifySelection := func(selected AuthorCoverageSelection, _ authorcustody.Identity, epoch authorcustody.Epoch) (*historycoverage.Verified, error) {
			return historycoverage.RestoreSelected(selected.Certificate, domain, operatorPublic, selected.Roster,
				historycoverage.Selection{Epoch: epoch.Number, Certificate: epoch.Certificate, ActiveRoster: epoch.Roster})
		}
		observeSelection := func(context.Context, authorcustody.Identity, authorcustody.Epoch) (time.Time, time.Time, error) {
			return observe()
		}
		reconcile := func() (*historycoverage.Verified, error) {
			return ReconcileAuthorSuccessor(ctx, target.db, target.owner, keyspace.Version, nil,
				func(ctx context.Context, identity authorcustody.Identity, epoch authorcustody.Epoch) (*historycoverage.Verified, error) {
					selected, err := ReadAuthorCoverageSelection(ctx, target.db)
					if err != nil {
						return nil, err
					}
					return verifySelection(selected, identity, epoch)
				}, observeSelection)
		}
		if _, err := reconcile(); !errors.Is(err, authorcustody.ErrFrozen) {
			t.Fatalf("predecessor reopened before native selector commit: %v", err)
		}
		wrongProfile := mutationreceipt.Config{Epoch: mutationreceipt.Epoch{1}, Retention: time.Hour, MaxEntries: 16, MaxBytes: 4096}
		if err := SelectStoppedAuthorPrepared(ctx, target.db, target.owner, keyspace.Version, &wrongProfile, verifySelection, observeSelection); !errors.Is(err, authorcustody.ErrConflict) {
			t.Fatalf("prepared GraphOnly successor accepted a Receipt policy: %v", err)
		}
		if _, err := reconcile(); !errors.Is(err, authorcustody.ErrFrozen) {
			t.Fatalf("mismatched configuration changed the predecessor: %v", err)
		}
		if err := SelectStoppedAuthorPrepared(ctx, target.db, target.owner, keyspace.Version, nil, verifySelection, observeSelection); err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(target.owner.Close(), target.db.Close()); err != nil {
			t.Fatal(err)
		}
		openStopped(target)
		if custodyVolume != nil {
			var fs unix.Statfs_t
			if err := unix.Statfs(custodyDirectory, &fs); err != nil || fs.Bavail != 0 {
				t.Fatalf("prepared selection must reach custody settlement with zero free blocks: available=%d, %v", fs.Bavail, err)
			}
		}
		if result, err := reconcile(); err != nil || result.Digest() != verified.Digest() {
			t.Fatalf("restarted selector did not activate the exact authority: %v", err)
		}
		if custodyVolume != nil {
			for _, entry := range stoppedCustodyEntries(t, custodyDirectory) {
				if !slices.Contains(custodyEntries, entry) {
					t.Fatalf("custody activation allocated a new directory entry: %s", entry)
				}
			}
		}
	} else if err := install(target, artifact.Bytes(), observe); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(target.owner.Close(), target.db.Close()); err != nil {
		t.Fatal(err)
	}
	openStopped(target)
	state, err = target.owner.State()
	if err != nil || state.Phase != authorcustody.Active || state.Epoch.Number != 2 || state.Acknowledged.Generation <= target.before.Generation ||
		state.Acknowledged.Origin != target.before.Origin || (preparedCut != nil && state.Acknowledged != *preparedCut) {
		t.Fatalf("selected successor's exact local cut did not survive restart: %+v %v", state, err)
	}
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	if err := target.db.WithReadView(func(view *graphstore.ReadView) error {
		for _, item := range []*node{donor, target} {
			raw, err := view.Snapshot.GetContext(ctx, tarpOriginKey(view.Generation, item.origin))
			if err != nil {
				return err
			}
			origin, err := readTarpOrigin(raw, item.origin)
			if err != nil || origin.LastSeq != item.before.Origin.LastSeq || origin.LastHLC != item.before.Origin.LastHLC {
				t.Errorf("cold Origin %x differs from predecessor fence: %+v %v", item.origin, origin, err)
			}
		}
		stamp, found, err := rows.RetiredD4(ctx, view.Rows(), graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: "data:retired"})
		if err != nil || !found || stamp != donor.before.Origin.LastHLC {
			t.Errorf("cold D4 differs from the donor's retired floor: %+v %t %v", stamp, found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	selected, err := ReadAuthorCoverageSelection(ctx, target.db)
	if err != nil || !bytes.Equal(selected.Certificate, nextRaw) || !bytes.Equal(selected.Roster, activeRoster) {
		t.Fatalf("cold selected generation lost signed authority: %+v %v", selected, err)
	}
	if rt, err := start(target, target.coverage, after); err == nil || rt != nil {
		t.Fatal("prior authority reopened the successor")
	}
	cold, err := historycoverage.RestoreSelected(selected.Certificate, domain, operatorPublic, selected.Roster,
		historycoverage.Selection{Epoch: state.Epoch.Number, Certificate: state.Epoch.Certificate, ActiveRoster: state.Epoch.Roster})
	if err != nil {
		t.Fatal(err)
	}
	target.runtime, err = start(target, cold, after)
	if err != nil {
		t.Fatal(err)
	}
	defer target.runtime.Close()
	if err := target.runtime.CertifyStartupInstallation(target.runtime.Executor(), target.runtime.Replication(), 0); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{"data:donor": "stable-donor", "data:receiver": "receiver-witness"} {
		value, err := target.runtime.Executor().GetVertex(ctx, &pb.GetVertexRequest{Key: key})
		if err != nil || value.GetVertex().GetString_() != want {
			t.Fatalf("successor key %q: %v %v", key, value, err)
		}
		if key == "data:donor" && !bytes.Equal(value.GetVertex().ProtoReflect().GetUnknown(), opaque) {
			t.Fatal("cold successor changed donor's opaque Vertex bytes")
		}
	}
	if _, err := target.runtime.Executor().GetVertex(ctx, &pb.GetVertexRequest{Key: "data:retired"}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("retired Vertex was resurrected: %v", err)
	}
	if releaseCustody != nil {
		t.Logf("reopened exact stopped successor generation=%d revision=%d and read certified Graph under the held custody filler",
			state.Acknowledged.Generation, state.Acknowledged.Revision)
		releaseCustody()
	}
	put(target, "data:new-author", "epoch-two")
	coldState, err := target.owner.State()
	if err != nil || coldState.Acknowledged.Origin.LastSeq != next.Authors[1].FirstSeq || coldState.Acknowledged.Original == ([32]byte{}) {
		t.Fatalf("successor write did not progress its fenced local Origin: %+v %v", coldState, err)
	}
}

func stoppedCustodyEntries(t *testing.T, directory string) []string {
	t.Helper()
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}
