package dataruntime_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/backup"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/replication"
	"github.com/anaregdesign/lantern/server/service"
	"google.golang.org/protobuf/proto"
)

const enrolledGraphSendLimit = 1 << 20

type enrolledGraphPeer struct {
	listener *httptest.Server
	member   peerauth.Member
	identity authorcustody.Identity
	key      ed25519.PrivateKey
	workload tls.Certificate
	store    *peerauth.Store
	db       *graphstore.DB
	custody  *authorcustody.Owner
	runtime  *dataruntime.ServingRuntime
	client   *http.Client
}

func TestEnrolledGraphOriginalSurvivesSignedLiveApplyAndReconnect(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	author, receiver, coverage := startEnrolledGraphCohort(t, ctx, nil)
	const key, value = "signed-vertex", "exact original"
	result := make(chan enrolledGraphApplyResult, 1)
	receiverExecutor := receiver.runtime.Executor()
	probe := &enrolledGraphApply{Executor: receiverExecutor, apply: func(ctx context.Context, mutation *pb.Mutation) error {
		err := func() error {
			hop := peerauth.OriginalResponseAdmission(ctx)
			if hop == nil || hop.Member() != author.member {
				return errors.New("Apply lacked the exact TLS responder admission")
			}
			actualProof := mutation.GetD4OriginalProof()
			if len(actualProof) != historycoverage.OriginalProofBytes {
				return fmt.Errorf("received proof has %d bytes", len(actualProof))
			}
			selected := receiver.db.CommittedRevision()
			missing := proto.CloneOf(mutation)
			missing.D4OriginalProof = nil
			corrupt := proto.CloneOf(mutation)
			corrupt.D4OriginalProof[len(actualProof)-1] ^= 1
			for _, tampered := range []*pb.Mutation{missing, corrupt} {
				if err := receiverExecutor.ApplyMutation(ctx, tampered); connect.CodeOf(err) != connect.CodeFailedPrecondition {
					return fmt.Errorf("unproven Original was not refused: %w", err)
				}
			}
			seq, err := receiverExecutor.CommittedOriginSequence(ctx, author.identity.Origin)
			if err != nil || seq != 0 || receiver.db.CommittedRevision() != selected {
				return fmt.Errorf("unproven Original altered certified cut: seq=%d, err=%w", seq, err)
			}
			if _, err := receiverExecutor.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: key}); connect.CodeOf(err) != connect.CodeNotFound {
				return fmt.Errorf("unproven Original affected public data: %w", err)
			}
			return receiverExecutor.ApplyMutation(ctx, mutation)
		}()
		select {
		case result <- enrolledGraphApplyResult{original: proto.CloneOf(mutation), err: err}:
		default:
		}
		return err
	}}
	stopPump := startEnrolledGraphPump(t, ctx, author, receiver, probe, pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1)

	if _, err := author.runtime.Executor().Public().PutVertex(ctx, &pb.PutVertexRequest{
		Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}},
	}); err != nil {
		t.Fatal(err)
	}
	var live *pb.Mutation
	select {
	case observed := <-result:
		if observed.err != nil {
			t.Fatal(observed.err)
		}
		live = observed.original
	case <-ctx.Done():
		t.Fatal("receiver did not apply the live signed Original")
	}
	parentProof, err := historycoverage.ParseOriginalProof(live.GetD4OriginalProof())
	if err != nil || parentProof.Epoch != coverage.Epoch() || parentProof.Certificate != coverage.Digest() ||
		parentProof.Original.Origin != author.identity.Origin || parentProof.Original.Sequence != 1 {
		t.Fatalf("released evidence did not identify the exact author and selected epoch: %+v, %v", parentProof, err)
	}
	state, err := author.custody.State()
	if err != nil || state.Pending != nil || state.Acknowledged.Original != parentProof.Original.Digest {
		t.Fatalf("independent author custody did not settle the released Original: %+v, %v", state, err)
	}
	got, err := receiverExecutor.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: key})
	if err != nil || got.GetVertex().GetKey() != key || got.GetVertex().GetString_() != value {
		t.Fatalf("receiver public read = %v, %v", got, err)
	}
	stopPump()

	for _, hop := range []struct{ client, responder *enrolledGraphPeer }{{receiver, author}, {author, receiver}} {
		replayed := readEnrolledGraphOriginal(t, ctx, hop.client, hop.responder, 1, false)
		if !bytes.Equal(replayed.GetD4OriginalProof(), live.GetD4OriginalProof()) ||
			replayed.GetSeq() != live.GetSeq() || !bytes.Equal(replayed.GetOrigin(), live.GetOrigin()) {
			t.Fatalf("reconnected %s changed the exact signed evidence", hop.responder.member.Identity)
		}
	}
}

type enrolledGraphApplyResult struct {
	original *pb.Mutation
	err      error
}

type enrolledGraphApply struct {
	*dataruntime.Executor
	apply func(context.Context, *pb.Mutation) error
}

func (p *enrolledGraphApply) ApplyMutation(ctx context.Context, m *pb.Mutation) error {
	return p.apply(ctx, m)
}

type enrolledGraphBootstrap struct {
	once  sync.Once
	ready chan struct{}
}

func (b *enrolledGraphBootstrap) MarkBootstrapped()           { b.once.Do(func() { close(b.ready) }) }
func (*enrolledGraphBootstrap) SetLag(string, string, uint64) {}
func (*enrolledGraphBootstrap) SetSearchConfig(string, bool)  {}

type enrolledGraphNoSnapshot struct{ format pb.SnapshotFormat }

func (i enrolledGraphNoSnapshot) RequiredFormat() pb.SnapshotFormat { return i.format }
func (i enrolledGraphNoSnapshot) CompatibleFormat(format pb.SnapshotFormat) bool {
	return format == i.RequiredFormat()
}
func (enrolledGraphNoSnapshot) Install(context.Context, replication.SnapshotStream) (replication.SnapshotInstallResult, error) {
	return replication.SnapshotInstallResult{}, errors.New("newly certified empty cohort should not pull a Snapshot")
}

func startEnrolledGraphCohort(t *testing.T, ctx context.Context, receipt *mutationreceipt.Config) (author, receiver *enrolledGraphPeer, coverage *historycoverage.Verified) {
	t.Helper()
	now := time.Now().UTC()
	caPublic, caPrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTemplate := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: now.Add(-time.Minute),
		NotAfter: now.Add(10 * time.Minute), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, caPublic, caPrivate)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	operator, operatorKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	domain := peerauth.Domain{Deployment: [16]byte{1}, NamespaceFormat: keyspace.Version, AuthMode: "off", TrustDigest: sha256.Sum256(caDER)}
	manifest := peerauth.Manifest{Version: 1, CohortRevision: 1, Domain: domain,
		IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(5 * time.Minute)}
	dir := t.TempDir()
	var peers [2]*enrolledGraphPeer
	for i := range peers {
		peer := &enrolledGraphPeer{listener: httptest.NewUnstartedServer(nil)}
		t.Cleanup(func() {
			peer.listener.Close()
			if peer.store != nil {
				_ = peer.store.Close()
			}
			if peer.runtime != nil {
				_ = peer.runtime.Close()
			} else {
				if peer.custody != nil {
					_ = peer.custody.Close()
				}
				if peer.db != nil {
					_ = peer.db.Close()
				}
			}
		})
		peer.db, err = graphstore.Open(ctx, filepath.Join(dir, fmt.Sprintf("graph-%d", i)), hlc.NodeID{})
		if err != nil {
			t.Fatal(err)
		}
		identity := fmt.Sprintf("spiffe://d4.test/node-%d", i)
		peer.workload, peer.key = enrolledGraphCertificate(t, ca, caPrivate, int64(i+2), identity)
		peer.member = peerauth.Member{ID: [16]byte{byte(i + 1)}, Identity: identity,
			Origin: "https://" + peer.listener.Listener.Addr().String(), SPKI: sha256.Sum256(peer.workload.Leaf.RawSubjectPublicKeyInfo)}
		peer.identity = authorcustody.Identity{Domain: domain.Digest(), Member: peer.member.ID,
			Origin: peer.db.NodeID(), Key: [32]byte(peer.key.Public().(ed25519.PublicKey))}
		if err := dataruntime.EnrollAuthorCustody(ctx, peer.db, peer.identity); err != nil {
			t.Fatal(err)
		}
		if err := dataruntime.InitializeAuthorCustodyCut(ctx, peer.db, keyspace.Version, receipt, now); err != nil {
			t.Fatal(err)
		}
		peer.custody, err = authorcustody.CreateUnenrolled(filepath.Join(dir, fmt.Sprintf("author-%d", i)), peer.identity)
		if err != nil {
			t.Fatal(err)
		}
		manifest.Members = append(manifest.Members, peer.member)
		peers[i] = peer
	}
	roster, err := peerauth.SignManifest(manifest, operatorKey)
	if err != nil {
		t.Fatal(err)
	}
	format := pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1
	var policy [32]byte
	if receipt != nil {
		format = pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT
		configured, err := mutationreceipt.New(*receipt)
		if err != nil {
			t.Fatal(err)
		}
		policy = configured.PolicyFingerprint()
	}
	cut, err := historycoverage.EmptyGenesisCut(format, peers[0].identity.Origin, policy)
	if err != nil {
		t.Fatal(err)
	}
	cert := historycoverage.Certificate{Domain: domain.Digest(), Epoch: 1,
		ActiveRoster: historycoverage.RosterDigest(roster), Starts: now.Add(-time.Second).UnixNano(),
		Ends: now.Add(2 * time.Minute).UnixNano(), Donor: peers[0].member.ID, Cut: cut}
	for _, peer := range peers {
		binding, err := historycoverage.BindAuthor(manifest.Cohort(), peer.member, peer.identity.Origin, peer.key.Public().(ed25519.PublicKey))
		if err != nil {
			t.Fatal(err)
		}
		cert.Authors = append(cert.Authors, historycoverage.Author{Binding: binding, FirstSeq: 1})
	}
	message, err := cert.DonorSigningMessage()
	if err != nil {
		t.Fatal(err)
	}
	copy(cert.DonorSignature[:], ed25519.Sign(peers[0].key, message))
	message, err = cert.OperatorSigningMessage()
	if err != nil {
		t.Fatal(err)
	}
	copy(cert.OperatorSignature[:], ed25519.Sign(operatorKey, message))
	certificate, err := cert.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	for i, peer := range peers {
		peer.store, err = peerauth.CreateStore(peerauth.StoreOptions{
			Path: filepath.Join(dir, fmt.Sprintf("lease-%d", i)), Key: operator, Domain: domain,
			Self: peer.member, Now: time.Now, SelfCertificates: []peerauth.CertificateWindow{{Start: ca.NotBefore, End: ca.NotAfter}},
		}, roster)
		if err != nil {
			t.Fatal(err)
		}
		observe := func() (time.Time, time.Time, error) {
			_, _, low, high, err := peer.store.CheckLocalTimeBounds(ctx)
			return low, high, err
		}
		verified, err := dataruntime.SelectAuthorGenesis(ctx, peer.db, peer.custody, keyspace.Version,
			dataruntime.AuthorCoverageSelection{Certificate: certificate, Roster: roster}, domain, operator, observe)
		if err != nil {
			t.Fatal(err)
		}
		if coverage == nil {
			coverage = verified
		} else if coverage.Digest() != verified.Digest() {
			t.Fatal("peers selected different genesis authorities")
		}
		peer.start(t, ctx, verified, roots, receipt)
	}
	return peers[0], peers[1], coverage
}

func enrolledGraphCertificate(t *testing.T, ca *x509.Certificate, signer ed25519.PrivateKey, serial int64, identity string) (tls.Certificate, ed25519.PrivateKey) {
	t.Helper()
	public, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	uri, err := url.Parse(identity)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(serial), NotBefore: ca.NotBefore, NotAfter: ca.NotAfter,
		URIs: []*url.URL{uri}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth}}
	raw, err := x509.CreateCertificate(rand.Reader, template, ca, public, signer)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(raw)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{raw}, Leaf: leaf, PrivateKey: key}, key
}

func (p *enrolledGraphPeer) start(t *testing.T, ctx context.Context, verified *historycoverage.Verified, roots *x509.CertPool, receipt *mutationreceipt.Config) {
	t.Helper()
	check := func(ctx context.Context, epoch authorcustody.Epoch) (peerauth.Cohort, time.Time, time.Time, error) {
		self, cohort, low, high, err := p.store.CheckLocalTimeBounds(ctx)
		if err != nil {
			return peerauth.Cohort{}, time.Time{}, time.Time{}, err
		}
		if self != p.member || cohort != epoch.Cohort || epoch.Certificate != verified.Digest() || !verified.ValidAt(low, high) {
			return peerauth.Cohort{}, time.Time{}, time.Time{}, peerauth.ErrMembership
		}
		return cohort, low, high, nil
	}
	author := &dataruntime.AuthorCustodyRuntime{
		Owner: p.custody, Coverage: verified,
		Authorize: func(ctx context.Context, epoch authorcustody.Epoch) error {
			_, _, _, err := check(ctx, epoch)
			return err
		},
		SignOriginal: func(ctx context.Context, epoch authorcustody.Epoch, original historycoverage.Original) ([]byte, error) {
			cohort, low, high, err := check(ctx, epoch)
			if err != nil {
				return nil, err
			}
			return verified.SignOriginal(p.key, original, cohort, low, high)
		},
	}
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](time.Hour)
	configureGraph := func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
		graph.RetainDanglingEdgeHistory()
		graphcache.EnableStorageKeyPrefixIndex(graph)
		return nil
	}
	if err := configureGraph(graph); err != nil {
		t.Fatal(err)
	}
	restore := dataruntime.RestoreNamespacedGraphOnlyStorage
	if receipt != nil {
		restore = dataruntime.RestoreNamespacedReceiptStorage
	}
	stage, err := restore(ctx, graph, p.db)
	if err != nil {
		t.Fatal(err)
	}
	opts := mutationlog.Options{Capacity: 8}
	if receipt == nil {
		p.runtime, err = dataruntime.NewTarpGraphServingRuntimeWithAuthor(ctx, graph, p.db, opts, stage, keyspace.Version, author)
	} else {
		p.runtime, err = dataruntime.NewTarpReceiptServingRuntime(ctx, graph, p.db, stage, dataruntime.ReceiptDatabaseConfig{
			NamespaceFormat: keyspace.Version, Receipt: *receipt, Log: opts, DefaultTTL: time.Hour, ConfigureGraph: configureGraph,
			NodeID: p.identity.Origin, Now: time.Now(), BaselineCodec: backup.ReceiptBaselineCodec{}, AuthorCustody: author,
		}, false)
	}
	if err != nil {
		t.Fatal(err)
	}
	p.runtime.RequireManagedGraphProjection()
	executor, replicationSurface := p.runtime.Executor().WithTombstoneTTL(time.Hour), p.runtime.Replication()
	if err := p.runtime.CertifyStartupInstallation(executor, replicationSurface, enrolledGraphSendLimit); err != nil {
		t.Fatal(err)
	}
	if receipt != nil {
		if err := p.runtime.CertifyReceiptBackup(executor, replicationSurface); err != nil {
			t.Fatal(err)
		}
		if err := p.runtime.ActivatePublicReceipts(executor, replicationSurface); err != nil {
			t.Fatal(err)
		}
	}

	mux := http.NewServeMux()
	mux.Handle(graphv1connect.NewLanternReplicationServiceHandler(service.NewLanternReplicationServiceConnectHandler(p.runtime.Replication())))
	p.listener.Config.Handler = p.store.ProtectHandler(mux)
	p.listener.TLS = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{p.workload},
		ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: roots, SessionTicketsDisabled: true}
	p.listener.EnableHTTP2 = true
	p.listener.StartTLS()
	p.client = peerauth.NewHTTPClient(p.store, p.workload, roots)
}

func startEnrolledGraphPump(t *testing.T, ctx context.Context, author, receiver *enrolledGraphPeer, applier replication.MutationApplier, format pb.SnapshotFormat) context.CancelFunc {
	t.Helper()
	transport, err := replication.NewVerifiedPeerTransportWithMutationLimit(receiver.client, func(origin string) bool {
		return origin == author.member.Origin
	}, enrolledGraphSendLimit)
	if err != nil {
		t.Fatal(err)
	}
	boot := &enrolledGraphBootstrap{ready: make(chan struct{})}
	pump := replication.NewPump(replication.Config{
		NodeID: receiver.identity.Origin, NamespaceFormat: keyspace.Version,
		Peers: []string{author.member.Origin}, PeerTransport: transport, Lifecycle: boot,
	}, applier, enrolledGraphNoSnapshot{format: format})
	pumpCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- pump.Run(pumpCtx) }()
	t.Cleanup(func() {
		stop()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("replication pump: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Error("replication pump did not stop")
		}
	})
	select {
	case <-boot.ready:
	case <-ctx.Done():
		t.Fatal("live signed Subscribe did not register before the author write")
	}
	return stop
}

func readEnrolledGraphOriginal(t *testing.T, ctx context.Context, client, responder *enrolledGraphPeer, from uint64, receipts bool) *pb.Mutation {
	t.Helper()
	ctx, stop := context.WithTimeout(ctx, 3*time.Second)
	defer stop()
	stream, err := graphv1connect.NewLanternReplicationServiceClient(client.client, responder.member.Origin).
		Subscribe(ctx, connect.NewRequest(&pb.SubscribeRequest{
			NamespaceFormat: keyspace.Version, FromLocalSeq: from, AcceptReceiptEnvelopes: receipts,
		}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	if !stream.Receive() {
		t.Fatalf("reconnected %s did not replay the Original: %v", responder.member.Identity, stream.Err())
	}
	return stream.Msg().GetMutation()
}

func TestEnrolledReceiptOriginalSurvivesReceiverReprojection(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	policy := mutationreceipt.Config{Epoch: mutationreceipt.Epoch{9}, Retention: time.Hour, MaxEntries: 32, MaxBytes: 1 << 20}
	author, receiver, _ := startEnrolledGraphCohort(t, ctx, &policy)
	authorPublic, receiverExecutor := author.runtime.Executor().Public(), receiver.runtime.Executor()
	capability, err := authorPublic.GetReceiptCapability(ctx, &pb.GetReceiptCapabilityRequest{})
	if err != nil || !capability.GetEnabled() || !bytes.Equal(capability.GetPolicy().GetDeploymentEpoch(), policy.Epoch[:]) {
		t.Fatalf("enrolled author Receipt capability = %v, %v", capability, err)
	}
	operation, err := mutationreceipt.NewID(policy.Epoch, time.Now().Add(-time.Second), [24]byte{3})
	if err != nil {
		t.Fatal(err)
	}
	const key, accepted, superseding = "signed-receipt-vertex", "accepted by the author", "receiver's later value"
	result := make(chan enrolledGraphApplyResult, 1)
	probe := &enrolledGraphApply{Executor: receiverExecutor, apply: func(ctx context.Context, mutation *pb.Mutation) error {
		err := func() error {
			// Commit a later local Vertex after the sender's full frame arrives.
			// Its HLC wins locally while the sender's Receipt must still be kept.
			if _, err := receiverExecutor.Public().PutVertex(ctx, &pb.PutVertexRequest{
				Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: superseding}},
			}); err != nil {
				return err
			}
			return receiverExecutor.ApplyMutation(ctx, mutation)
		}()
		select {
		case result <- enrolledGraphApplyResult{original: proto.CloneOf(mutation), err: err}:
		default:
		}
		return err
	}}
	stop := startEnrolledGraphPump(t, ctx, author, receiver, probe, pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT)
	receiptGroup := [16]byte{1}
	put, err := authorPublic.PutVertices(ctx, &pb.PutVerticesRequest{
		Vertices: []*pb.Vertex{{Key: key, Value: &pb.Vertex_String_{String_: accepted}}},
		ReceiptContext: &pb.MutationReceiptContext{
			OperationIds: [][]byte{operation.Bytes()}, LogicalCallId: receiptGroup[:], Endpoint: capability.GetEndpoint(),
		},
	})
	if err != nil || len(put.GetOutcomes()) != 1 || put.GetOutcomes()[0] != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		t.Fatalf("author Receipt Put = %v, %v", put, err)
	}
	var live *pb.Mutation
	select {
	case observed := <-result:
		if observed.err != nil {
			t.Fatal(observed.err)
		}
		live = observed.original
	case <-ctx.Done():
		t.Fatal("receiver did not apply the Receipt Original")
	}
	stop()
	// The receiver's first relay position belongs to its own Put. This second
	// position must retain the incoming Receipt with its local effect reduced.
	relay := readEnrolledGraphOriginal(t, ctx, author, receiver, 2, true)
	sent, retained := live.GetOp().GetReplicatedReceiptVertexPut().GetItems(), relay.GetOp().GetReplicatedReceiptVertexPut().GetItems()
	if len(sent) != 1 || len(retained) != 1 || sent[0].GetAccepted() == nil || retained[0].GetAccepted() != nil {
		t.Fatalf("fixture did not produce different receiver projection: sent=%v, retained=%v", sent, retained)
	}
	if len(live.GetD4OriginalProof()) != historycoverage.OriginalProofBytes ||
		!bytes.Equal(live.GetD4OriginalProof(), relay.GetD4OriginalProof()) ||
		!proto.Equal(sent[0].GetOriginal(), retained[0].GetOriginal()) ||
		!proto.Equal(sent[0].GetReceipt(), retained[0].GetReceipt()) {
		t.Fatal("receiver reprojection rewrote the signed Original or Receipt result")
	}
	got, err := receiverExecutor.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: key})
	if err != nil || got.GetVertex().GetString_() != superseding {
		t.Fatalf("receiver graph did not retain its later value: %v, %v", got, err)
	}
	status, err := receiverExecutor.Public().GetReceiptStatus(ctx, &pb.GetReceiptStatusRequest{OperationId: operation.Bytes()})
	if err != nil || status.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
		!proto.Equal(status.GetStatus().GetReceipt(), sent[0].GetReceipt()) {
		t.Fatalf("receiver status lost the authoritative Original: %v, %v", status, err)
	}
}
