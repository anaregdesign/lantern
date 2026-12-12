package dataruntime

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/replication"
)

const originSuccessorCount = 257

type originSuccessorMember struct {
	member   peerauth.Member
	key      ed25519.PrivateKey
	spki     []byte
	identity authorcustody.Identity
	graph    string
	custody  string
}

type originSuccessorEpoch struct {
	members  []originSuccessorMember
	manifest peerauth.Manifest
	at       time.Time
	roster   []byte
	raw      []byte
	selected *historycoverage.Verified
	cert     historycoverage.Certificate
	artifact []byte
	prior    *originSuccessorEpoch
}

func (e *originSuccessorEpoch) observe() (time.Time, time.Time, error) {
	return e.at, e.at, nil
}

func TestStoppedAuthorSuccessorsPreserveDiskBackedOrigins(t *testing.T) {
	if os.Getenv("LANTERN_TEST_LIFECYCLE_SCALE") != "1" {
		t.Skip("set LANTERN_TEST_LIFECYCLE_SCALE=1 to qualify multi-epoch Origin recovery")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	directory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	spool := filepath.Join(directory, "spool")
	if err := os.Mkdir(spool, 0700); err != nil {
		t.Fatal(err)
	}
	domain := peerauth.Domain{Deployment: [16]byte{41}, NamespaceFormat: keyspace.Version, AuthMode: "off", TrustDigest: [32]byte{42}}
	operator := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{43}, ed25519.SeedSize))
	operatorPublic := operator.Public().(ed25519.PublicKey)
	now := time.Now().UTC()
	members := make([]originSuccessorMember, originSuccessorCount)
	for n := range members {
		members[n] = newOriginSuccessorMember(t, directory, domain, n+1)
	}
	donor := members[0]
	// Exactly one author continues so that the previous rosters remain legal
	// while the selected generation grows past the in-memory Origin threshold.
	first := newOriginSuccessorEpoch(t, domain, operator, now, members[:historycoverage.MaxAuthors], nil)
	secondMembers := append([]originSuccessorMember{donor}, members[historycoverage.MaxAuthors:2*historycoverage.MaxAuthors-1]...)
	thirdMembers := append([]originSuccessorMember{donor}, members[2*historycoverage.MaxAuthors-1:]...)
	first.cert.Cut, err = historycoverage.EmptyGenesisCut(pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, donor.identity.Origin, historycoverage.ReceiptEpochPolicy{})
	if err != nil {
		t.Fatal(err)
	}
	first.raw = signOriginGenesis(t, first.cert, donor.key, operator)
	points := make(map[hlc.NodeID]historycoverage.OriginPoint, originSuccessorCount)
	epoch := first
	// The last successor transfers the complete 257-Origin cut and admits
	// no additional author, so it also crosses the Snapshot install threshold.
	for _, entering := range [][]originSuccessorMember{secondMembers, thirdMembers, {donor}, nil} {
		t.Logf("D4 epoch %d, active roster %d", epoch.cert.Epoch, len(epoch.members))
		db, owner := selectOriginSuccessor(t, ctx, donor, epoch, spool, operatorPublic, true)
		var next *originSuccessorEpoch
		if len(entering) != 0 {
			next = newOriginSuccessorEpoch(t, domain, operator, epoch.at.Add(time.Minute), entering, epoch)
		}
		rt := startOriginSuccessor(t, ctx, donor, epoch, db, owner, domain, operatorPublic)
		peer, err := peerauth.CreateStore(peerauth.StoreOptions{
			Path: filepath.Join(directory, fmt.Sprintf("membership-%d", epoch.cert.Epoch)), Key: operatorPublic,
			Domain: domain, Self: donor.member, Now: func() time.Time { return epoch.at }, TimeBounds: epoch.observe,
		}, epoch.roster)
		if err != nil {
			t.Fatal(err)
		}
		latest := epoch.at
		for _, member := range epoch.members[1:] {
			db, owner := selectOriginSuccessor(t, ctx, member, epoch, spool, operatorPublic, false)
			author := startOriginSuccessor(t, ctx, member, epoch, db, owner, domain, operatorPublic)
			original, point := writeOriginSuccessorOriginal(t, ctx, author, owner, member, epoch.at, "peer-value")
			if point.LastSeq != 1 {
				t.Fatalf("fresh member %x first Original sequence = %d", member.member.ID, point.LastSeq)
			}
			points[member.identity.Origin] = point
			if accepted := time.Unix(0, point.LastHLC.WallNs); accepted.After(latest) {
				latest = accepted
			}
			admission := admitOriginSuccessorMember(t, peer, member, epoch.at)
			if err := rt.Executor().ApplyMutation(peerauth.WithResponseAdmission(ctx, admission), original); err != nil {
				t.Fatalf("apply signed Original from epoch %d member %x: %v", epoch.cert.Epoch, member.member.ID, err)
			}
			if err := author.Close(); err != nil {
				t.Fatal(err)
			}
			if next != nil {
				db, owner := openOriginSuccessor(t, ctx, member, false, epoch.at)
				next.cert.Fences = append(next.cert.Fences, freezeOriginSuccessor(t, ctx, db, owner, epoch, next, member))
				if err := errors.Join(owner.Close(), db.Close()); err != nil {
					t.Fatal(err)
				}
			}
		}
		// Keep the donor's exact latest Original physically retained for
		// independent fence verification after the other authors' writes.
		_, point := writeOriginSuccessorOriginal(t, ctx, rt, owner, donor, latest.Add(time.Nanosecond), originSuccessorDonorValue(epoch))
		if point.LastSeq != epoch.cert.Epoch {
			t.Fatalf("continuing donor's Original sequence = %d at epoch %d", point.LastSeq, epoch.cert.Epoch)
		}
		points[donor.identity.Origin] = point
		if err := errors.Join(peer.Close(), rt.Close()); err != nil {
			t.Fatal(err)
		}
		if next == nil {
			break
		}
		db, owner = openOriginSuccessor(t, ctx, donor, false, epoch.at)
		fence := freezeOriginSuccessor(t, ctx, db, owner, epoch, next, donor)
		next.cert.Fences = append([]historycoverage.Fence{fence}, next.cert.Fences...)
		next.cert.Authors[0].FirstSeq = fence.LastSeq + 1
		prepareOriginSuccessor(t, ctx, db, owner, domain, operator, next, points)
		if err := errors.Join(owner.Close(), db.Close()); err != nil {
			t.Fatal(err)
		}
		epoch = next
	}
	verifyOriginSuccessorStartupBudget(t, ctx, donor, epoch, operatorPublic, points)
}

func newOriginSuccessorMember(t *testing.T, directory string, domain peerauth.Domain, number int) originSuccessorMember {
	t.Helper()
	var id [16]byte
	binary.BigEndian.PutUint32(id[12:], uint32(number))
	var seed [ed25519.SeedSize]byte
	copy(seed[:], id[:])
	key := ed25519.NewKeyFromSeed(seed[:])
	public := key.Public().(ed25519.PublicKey)
	spki, err := x509.MarshalPKIXPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("author-%04d", number)
	member := peerauth.Member{ID: id, SPKI: sha256.Sum256(spki),
		Identity: "spiffe://origin-rotation.test/" + name, Origin: fmt.Sprintf("https://127.0.0.1:%d", 18000+number)}
	return originSuccessorMember{member: member, key: key, spki: spki,
		identity: authorcustody.Identity{Domain: domain.Digest(), Member: id, Origin: hlc.NodeID(id), Key: [32]byte(public)},
		graph:    filepath.Join(directory, name), custody: filepath.Join(directory, name+"-custody")}
}

func newOriginSuccessorEpoch(t *testing.T, domain peerauth.Domain, operator ed25519.PrivateKey, at time.Time,
	members []originSuccessorMember, prior *originSuccessorEpoch,
) *originSuccessorEpoch {
	t.Helper()
	number := uint64(1)
	if prior != nil {
		number = prior.cert.Epoch + 1
	}
	manifest := peerauth.Manifest{Version: number, CohortRevision: number, Domain: domain,
		IssuedAt: at.Add(-time.Minute), ExpiresAt: at.Add(3 * time.Minute)}
	for _, member := range members {
		manifest.Members = append(manifest.Members, member.member)
	}
	roster, err := peerauth.SignManifest(manifest, operator)
	if err != nil {
		t.Fatal(err)
	}
	cert := historycoverage.Certificate{Domain: domain.Digest(), Epoch: number, ActiveRoster: historycoverage.RosterDigest(roster),
		Donor: members[0].member.ID, Starts: at.Add(-time.Second).UnixNano(), Ends: at.Add(time.Minute).UnixNano()}
	if prior != nil {
		cert.PreviousEpoch, cert.PreviousCertificate = prior.selected.Epoch(), prior.selected.Digest()
		cert.PredecessorRoster = prior.selected.ActiveRosterDigest()
	}
	for _, member := range members {
		binding, err := historycoverage.BindAuthor(manifest.Cohort(), member.member, member.identity.Origin, member.identity.Key[:])
		if err != nil {
			t.Fatal(err)
		}
		cert.Authors = append(cert.Authors, historycoverage.Author{Binding: binding, FirstSeq: 1})
	}
	return &originSuccessorEpoch{members: members, manifest: manifest, at: at, roster: roster, cert: cert, prior: prior}
}

func signOriginGenesis(t *testing.T, cert historycoverage.Certificate, donor, operator ed25519.PrivateKey) []byte {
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

func openOriginSuccessor(t *testing.T, ctx context.Context, member originSuccessorMember, fresh bool, at time.Time) (*graphstore.DB, *authorcustody.Owner) {
	t.Helper()
	return openOriginSuccessorWithVolume(t, ctx, member, fresh, at, scratch.NewVolumeBudget(32<<20))
}

func openOriginSuccessorWithVolume(t *testing.T, ctx context.Context, member originSuccessorMember, fresh bool, at time.Time,
	budget *scratch.VolumeBudget,
) (*graphstore.DB, *authorcustody.Owner) {
	t.Helper()
	open := graphstore.OpenExistingWithBudgets
	if fresh {
		open = graphstore.OpenWithBudgets
	}
	db, err := open(ctx, member.graph, member.identity.Origin, lifecycleScaleBudgets)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.SetVolumeBudget(budget); err != nil {
		t.Fatal(err)
	}
	var owner *authorcustody.Owner
	if fresh {
		if err := EnrollAuthorCustody(ctx, db, member.identity); err != nil {
			t.Fatal(err)
		}
		if err := InitializeAuthorCustodyCut(ctx, db, keyspace.Version, nil, at); err != nil {
			t.Fatal(err)
		}
		owner, err = authorcustody.CreateUnenrolled(member.custody, member.identity)
	} else {
		owner, err = authorcustody.OpenBound(member.custody, member.identity.Digest())
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = owner.Close() })
	return db, owner
}

func originSuccessorGraph() *graphcache.GraphCache[string, *pb.Vertex] {
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0)
	graph.RetainDanglingEdgeHistory()
	return graph
}

func selectOriginSuccessor(t *testing.T, ctx context.Context, member originSuccessorMember, epoch *originSuccessorEpoch,
	spool string, operator ed25519.PublicKey, continuing bool,
) (*graphstore.DB, *authorcustody.Owner) {
	t.Helper()
	db, owner := openOriginSuccessor(t, ctx, member, epoch.prior == nil || !continuing, epoch.at)
	if epoch.prior == nil {
		selected, err := SelectAuthorGenesis(ctx, db, owner, keyspace.Version,
			AuthorCoverageSelection{Certificate: epoch.raw, Roster: epoch.roster}, epoch.manifest.Domain, operator, epoch.observe)
		if err != nil {
			t.Fatalf("select genesis for member %x: %v", member.member.ID, err)
		}
		if epoch.selected == nil {
			epoch.selected = selected
		}
		return db, owner
	}
	if continuing {
		// Drain the previous Snapshot's retired generation through the
		// production bounded reclaimer before claiming the sole managed slot.
		if err := db.Reclaim(ctx); err != nil {
			t.Fatalf("reclaim inactive generation before epoch %d: %v", epoch.cert.Epoch, err)
		}
	}
	stream, err := NewAuthorSnapshotArtifactReader(ctx, bytes.NewReader(epoch.artifact), artifactTestLimits)
	if err != nil {
		t.Fatal(err)
	}
	if err := InstallStoppedAuthorSuccessor(ctx, db, originSuccessorGraph(), keyspace.Version, nil, false,
		AuthorSuccessorSnapshot{Owner: owner, Prior: epoch.prior.selected, Successor: epoch.selected, Roster: epoch.roster, Stream: stream, Observe: epoch.observe},
		func(rt *ServingRuntime) (replication.SnapshotInstaller, error) {
			return replication.NewCertifiedGraphOnlySnapshotInstaller(rt.Executor(),
				replication.GraphSnapshotSpoolConfig{Directory: spool, MaxDiskBytes: 2 << 20, MaxFrameBytes: 1 << 20}, rt.GraphStore().VolumeBudget()), nil
		}); err != nil {
		t.Fatalf("select stopped epoch %d member %x: %v", epoch.cert.Epoch, member.member.ID, err)
	}
	return openOriginSuccessor(t, ctx, member, false, epoch.at)
}

func startOriginSuccessor(t *testing.T, ctx context.Context, member originSuccessorMember, epoch *originSuccessorEpoch,
	db *graphstore.DB, owner *authorcustody.Owner, domain peerauth.Domain, operator ed25519.PublicKey,
) *ServingRuntime {
	t.Helper()
	rt, err := buildOriginSuccessorRuntime(t, ctx, member, epoch, db, owner, domain, operator)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	if err := rt.CertifyStartupInstallation(rt.Executor(), rt.Replication(), 1<<20); err != nil {
		t.Fatal(err)
	}
	return rt
}

func buildOriginSuccessorRuntime(t *testing.T, ctx context.Context, member originSuccessorMember, epoch *originSuccessorEpoch,
	db *graphstore.DB, owner *authorcustody.Owner, domain peerauth.Domain, operator ed25519.PublicKey,
) (*ServingRuntime, error) {
	t.Helper()
	state, err := owner.State()
	if err != nil {
		t.Fatal(err)
	}
	selection, err := ReadAuthorCoverageSelection(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	verified, err := historycoverage.RestoreSelected(selection.Certificate, domain, operator, selection.Roster,
		historycoverage.Selection{Epoch: state.Epoch.Number, Certificate: state.Epoch.Certificate, ActiveRoster: state.Epoch.Roster})
	if err != nil {
		t.Fatal(err)
	}
	if state.Phase != authorcustody.Active || verified.Digest() != epoch.selected.Digest() {
		t.Fatalf("member %x selected epoch %d phase %v, expected epoch %d", member.member.ID, verified.Epoch(), state.Phase, epoch.cert.Epoch)
	}
	graph := originSuccessorGraph()
	stage, err := RestoreNamespacedGraphOnlyStorage(ctx, graph, db)
	if err != nil {
		t.Fatal(err)
	}
	return NewTarpGraphServingRuntimeWithAuthor(ctx, graph, db, mutationlog.Options{Capacity: 8}, stage, keyspace.Version,
		&AuthorCustodyRuntime{Owner: owner, Coverage: verified,
			Authorize: func(_ context.Context, active authorcustody.Epoch) error {
				return CheckAuthorCoverageEpoch(verified, member.identity, active)
			},
			SignOriginal: func(_ context.Context, active authorcustody.Epoch, original historycoverage.Original) ([]byte, error) {
				return verified.SignOriginal(member.key, original, active.Cohort, epoch.at, epoch.at)
			}})
}

func originSuccessorDonorValue(epoch *originSuccessorEpoch) string {
	return fmt.Sprintf("donor-value-%d", epoch.cert.Epoch)
}

func writeOriginSuccessorOriginal(t *testing.T, ctx context.Context, rt *ServingRuntime, owner *authorcustody.Owner,
	member originSuccessorMember, floor time.Time, value string,
) (*pb.Mutation, historycoverage.OriginPoint) {
	t.Helper()
	before, err := owner.State()
	if err != nil {
		t.Fatal(err)
	}
	tipBefore, _ := rt.log.LastSeq()
	if err := rt.Executor().clock.RestoreFloor(hlc.Timestamp{WallNs: floor.UnixNano(), NodeID: member.identity.Origin}); err != nil {
		t.Fatal(err)
	}
	vertex := &pb.Vertex{Key: "data:history", Value: &pb.Vertex_String_{String_: value}}
	response, err := rt.Executor().PutVertex(ctx, &pb.PutVertexRequest{Vertex: vertex})
	if err != nil || response.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		t.Fatalf("epoch %d member %x Put outcome = %v: %v", before.Epoch.Number, member.member.ID, response.GetOutcome(), err)
	}
	state, err := owner.State()
	tip, hasTip := rt.log.LastSeq()
	if err != nil || !hasTip || tip <= tipBefore || tip != state.Acknowledged.LocalSeq ||
		state.Acknowledged.Origin.LastSeq != before.Acknowledged.Origin.LastSeq+1 || state.Acknowledged.Original == ([32]byte{}) {
		t.Fatalf("epoch %d member %x did not acknowledge next Original (Origin %d -> %d, Relay %d -> %d, acknowledged %d): %v",
			before.Epoch.Number, member.member.ID, before.Acknowledged.Origin.LastSeq, state.Acknowledged.Origin.LastSeq,
			tipBefore, tip, state.Acknowledged.LocalSeq, err)
	}
	ref, found := rt.log.LookupRetainedReference(tip)
	if !found {
		t.Fatalf("epoch %d member %x native Relay did not retain its committed Original at %d", before.Epoch.Number, member.member.ID, tip)
	}
	pin, err := rt.tarp.Pin()
	if err != nil {
		t.Fatal(err)
	}
	entry, err := pin.Read(ref)
	if err := errors.Join(err, pin.Close()); err != nil {
		t.Fatal(err)
	}
	wire, err := subscribeMutationFrame(entry.Op)
	if err != nil {
		t.Fatal(err)
	}
	return wire.GetMutation(), state.Acknowledged.Origin
}

func admitOriginSuccessorMember(t *testing.T, peer *peerauth.Store, member originSuccessorMember, at time.Time) *peerauth.Admission {
	t.Helper()
	uri, err := url.Parse(member.member.Identity)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{URIs: []*url.URL{uri}, RawSubjectPublicKeyInfo: member.spki, NotBefore: at.Add(-time.Minute), NotAfter: at.Add(time.Hour)}
	admission, err := peer.Admit(&tls.ConnectionState{Version: tls.VersionTLS13, PeerCertificates: []*x509.Certificate{leaf},
		VerifiedChains: [][]*x509.Certificate{{leaf}}}, member.member.Origin)
	if err != nil {
		t.Fatal(err)
	}
	return admission
}

func freezeOriginSuccessor(t *testing.T, ctx context.Context, db *graphstore.DB, owner *authorcustody.Owner,
	epoch, next *originSuccessorEpoch, member originSuccessorMember,
) historycoverage.Fence {
	t.Helper()
	cut, err := VerifyStoppedAuthorCut(ctx, db, keyspace.Version, epoch.selected, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	state, err := owner.State()
	if err != nil {
		t.Fatal(err)
	}
	frozen, err := owner.Freeze(state.Epoch, cut, next.cert.Transition(), member.key)
	if err != nil || frozen.Fence.LastSeq != cut.Origin.LastSeq || frozen.Fence.LastSeq == 0 {
		t.Fatalf("freeze epoch %d member %x: %v", epoch.cert.Epoch, member.member.ID, err)
	}
	return frozen.Fence
}

func prepareOriginSuccessor(t *testing.T, ctx context.Context, db *graphstore.DB, owner *authorcustody.Owner,
	domain peerauth.Domain, operator ed25519.PrivateKey, next *originSuccessorEpoch, expected map[hlc.NodeID]historycoverage.OriginPoint,
) {
	t.Helper()
	var artifact bytes.Buffer
	cut, err := WriteAuthorSnapshotArtifact(ctx, db, owner, keyspace.Version, nil, next.at, artifactTestLimits, &artifact)
	if err != nil || cut.OriginCount != uint64(len(expected)) {
		t.Fatalf("epoch %d donor artifact Origins = %d, want %d: %v", next.cert.Epoch, cut.OriginCount, len(expected), err)
	}
	next.cert.Cut = cut
	next.artifact = artifact.Bytes()
	reader, err := NewAuthorSnapshotArtifactReader(ctx, bytes.NewReader(next.artifact), artifactTestLimits)
	if err != nil {
		t.Fatal(err)
	}
	tracked := make([]hlc.NodeID, 0, len(next.prior.members)+len(next.members))
	for _, epoch := range []*originSuccessorEpoch{next.prior, next} {
		for _, member := range epoch.members {
			tracked = append(tracked, member.identity.Origin)
		}
	}
	if err := reader.TrackOrigins(tracked); err != nil {
		t.Fatal(err)
	}
	for reader.Receive() {
	}
	observed, err := reader.Cut()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range tracked {
		point, err := reader.OriginPoint(id)
		if err != nil || point != expected[id] {
			t.Fatalf("epoch %d donor Origin %x = %+v, want %+v: %v", next.cert.Epoch, id, point, expected[id], err)
		}
	}
	message, err := next.cert.DonorSigningMessage()
	if err != nil {
		t.Fatal(err)
	}
	proposal := next.cert
	copy(proposal.DonorSignature[:], ed25519.Sign(next.members[0].key, message))
	raw, err := proposal.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	trust := historycoverage.Trust{Domain: domain, OperatorKey: operator.Public().(ed25519.PublicKey),
		Prior: next.prior.selected.Anchor(), PredecessorRoster: next.prior.roster, ActiveRoster: next.roster}
	next.raw, err = historycoverage.SignSuccessorProposal(raw, next.cert, trust, observed, reader.OriginPoint, operator)
	if err != nil {
		t.Fatal(err)
	}
	next.selected, err = historycoverage.Verify(next.raw, trust, next.at, next.at)
	if err != nil {
		t.Fatal(err)
	}
}

func verifyOriginSuccessorStartupBudget(t *testing.T, ctx context.Context, donor originSuccessorMember, epoch *originSuccessorEpoch,
	operator ed25519.PublicKey, points map[hlc.NodeID]historycoverage.OriginPoint,
) {
	t.Helper()
	dir, err := os.Open(donor.graph)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	parent, err := os.Open(filepath.Dir(donor.graph))
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	// File-backed recovery uses either an unnamed inode on the Graph
	// filesystem or an unlinked same-filesystem sibling. Measure the
	// platform's single-file charge without relying on host block sizes.
	probe := scratch.NewVolumeBudget(32 << 20)
	lease, err := probe.Reserve(ctx, dir, originSuccessorCount*originRecoveryRecordBytes, 1)
	if err != nil {
		t.Fatal(err)
	}
	charge := probe.Observe().AccountedBytes
	err = lease.CheckFile(parent)
	lease.Release()
	if err != nil || charge == 0 {
		t.Fatalf("cannot establish same-filesystem Origin scratch charge %d: %v", charge, err)
	}
	snapshot := func(db *graphstore.DB, owner *authorcustody.Owner) (authorcustody.Cut, authorcustody.State) {
		t.Helper()
		view, err := db.Read()
		if err != nil {
			t.Fatal(err)
		}
		cut, err := ReadAuthorCustodyCut(ctx, view, keyspace.Version, true)
		if err := errors.Join(err, view.Close()); err != nil {
			t.Fatal(err)
		}
		state, err := owner.State()
		if err != nil {
			t.Fatal(err)
		}
		return cut, state
	}

	domain := epoch.manifest.Domain
	stopped := scratch.NewVolumeBudget(0)
	db, owner := openOriginSuccessorWithVolume(t, ctx, donor, false, epoch.at, stopped)
	savedCut, savedState := snapshot(db, owner)
	if cut, err := VerifyStoppedAuthorCut(ctx, db, keyspace.Version, epoch.selected, nil, true); err != nil || cut != savedCut {
		t.Fatalf("stopped author could not prove its exact selected cut without a serving Origin image: %v", err)
	}
	if cut, state := snapshot(db, owner); cut != savedCut || !reflect.DeepEqual(state, savedState) ||
		stopped.Observe() != (scratch.VolumeObservation{}) {
		t.Fatalf("stopped proof changed the Graph, custody or fresh shared capacity: %+v", stopped.Observe())
	}
	if err := errors.Join(owner.Close(), db.Close()); err != nil {
		t.Fatal(err)
	}
	t.Logf("D4 stopped proof certified all %d exact Origins with zero fresh shared volume budget", len(points))

	low := scratch.NewVolumeBudget(charge - 1)
	db, owner = openOriginSuccessorWithVolume(t, ctx, donor, false, epoch.at, low)
	rt, err := buildOriginSuccessorRuntime(t, ctx, donor, epoch, db, owner, domain, operator)
	if rt != nil {
		_ = rt.Close()
	}
	if rt != nil || !errors.Is(err, scratch.ErrVolumeBudget) || low.Observe() != (scratch.VolumeObservation{Refusals: 1}) {
		t.Fatalf("Origin startup with one byte less than %d = %v, budget %+v", charge, err, low.Observe())
	}
	if cut, state := snapshot(db, owner); cut != savedCut || !reflect.DeepEqual(state, savedState) {
		t.Fatal("capacity refusal changed the selected Graph/Relay cut or independent custody")
	}
	if err := errors.Join(owner.Close(), db.Close()); err != nil {
		t.Fatal(err)
	}

	exact := scratch.NewVolumeBudget(charge)
	db, owner = openOriginSuccessorWithVolume(t, ctx, donor, false, epoch.at, exact)
	if cut, state := snapshot(db, owner); cut != savedCut || !reflect.DeepEqual(state, savedState) {
		t.Fatal("retry opened a different selected Graph/Relay cut or independent custody")
	}
	rt = startOriginSuccessor(t, ctx, donor, epoch, db, owner, domain, operator)
	if cut, state := snapshot(db, owner); cut != savedCut || !reflect.DeepEqual(state, savedState) {
		t.Fatal("successful startup changed the selected Graph/Relay cut or independent custody")
	}
	verifyOriginSuccessorRecovery(t, ctx, rt, points, originSuccessorDonorValue(epoch))
	if got := exact.Observe(); got != (scratch.VolumeObservation{AccountedBytes: charge}) {
		t.Fatalf("live recovered Origin image charge = %+v, want %d", got, charge)
	}
	lease, err = exact.Reserve(ctx, parent, 1, 1)
	if lease != nil {
		lease.Release()
	}
	if !errors.Is(err, scratch.ErrVolumeBudget) {
		t.Fatalf("another scratch producer used the live Origin image's allocation: %v", err)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	if got := exact.Observe(); got != (scratch.VolumeObservation{Refusals: 1}) || rt.OriginRecoveryScratchBytes() != 0 {
		t.Fatalf("cold recovery close retained scratch: shared %+v, logical %d", got, rt.OriginRecoveryScratchBytes())
	}
	lease, err = exact.Reserve(ctx, parent, originSuccessorCount*originRecoveryRecordBytes, 1)
	if err != nil {
		t.Fatalf("cannot reuse the released Origin recovery allowance: %v", err)
	}
	lease.Release()
	t.Logf("D4 cold startup refused a shared cap of %d bytes, used %d bytes on exact retry, and released all charges on close", charge-1, charge)
}

func verifyOriginSuccessorRecovery(t *testing.T, ctx context.Context, rt *ServingRuntime, points map[hlc.NodeID]historycoverage.OriginPoint, wantValue string) {
	t.Helper()
	recovered := &rt.tarp.recoveryOrigins
	wantScratch := uint64(originSuccessorCount) * originRecoveryRecordBytes
	if got := rt.OriginRecoveryScratchBytes(); len(points) != originSuccessorCount || got != wantScratch ||
		recovered.base == nil || recovered.base.file == nil || len(recovered.delta) != 0 {
		t.Fatalf("cold Origin recovery = %d points, %d scratch bytes, want %d and %d file-backed bytes", len(points), got, originSuccessorCount, wantScratch)
	}
	view, err := rt.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer view.Close()
	relay, err := rt.tarp.readCut(view.Snapshot, view.Generation)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyTarpOriginCut(ctx, view.Snapshot, view.Generation, relay, nil); err != nil ||
		relay.origins != originSuccessorCount || relay.last-relay.first+1 != 1 {
		t.Fatalf("cold selected cut: %d Origins and Relay [%d,%d]: %v", relay.origins, relay.first, relay.last, err)
	}
	seen := 0
	owned, err := recovered.visit(ctx, rt.tarp.acknowledgedOrigins.Load(), func(row OriginState) error {
		point, ok := points[row.Origin]
		if !ok || row.LastSeq != point.LastSeq || row.LastHLC != point.LastHLC {
			return fmt.Errorf("cold Origin %x = %d at %v, want %+v (recorded %t)", row.Origin, row.LastSeq, row.LastHLC, point, ok)
		}
		seen++
		return nil
	})
	if !owned || err != nil || seen != originSuccessorCount {
		t.Fatalf("cold recovery file owns %t, visited %d Origins: %v", owned, seen, err)
	}
	vertex, err := rt.Executor().GetVertex(ctx, &pb.GetVertexRequest{Key: "data:history"})
	if err != nil || vertex.GetVertex().GetString_() != wantValue {
		t.Fatalf("cold selected Vertex = %v: %v", vertex, err)
	}
	t.Logf("D4 cold reopen certified %d exact Origins with %d recovery scratch bytes and 1 current-epoch Relay record", seen, wantScratch)
}
