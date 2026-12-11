package dataruntime_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/backup"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/internal/replicationstatus"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
	"github.com/anaregdesign/lantern/server/internal/snapshotorigin"
	"github.com/anaregdesign/lantern/server/replication"
	"github.com/anaregdesign/lantern/server/service"
	"google.golang.org/protobuf/proto"
)

const enrolledGraphSendLimit = 1 << 20

type enrolledGraphPeer struct {
	listener                       *httptest.Server
	member                         peerauth.Member
	identity                       authorcustody.Identity
	key                            ed25519.PrivateKey
	workload                       tls.Certificate
	store                          *peerauth.Store
	db                             *graphstore.DB
	custody                        *authorcustody.Owner
	runtime                        *dataruntime.ServingRuntime
	client                         *http.Client
	graphPath, custodyPath         string
	storeOptions                   peerauth.StoreOptions
	beforeAuthorSnapshotSettlement func(context.Context, authorcustody.State) error
	fixtureRosterKeys              []enrolledFixtureAuthor
	fixtureCA                      []byte
	fixtureSeed                    http.Handler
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

func TestEnrolledGraphSnapshotSignsItsExactPrivateCutAndTail(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	author, receiver, coverage := startEnrolledGraphCohort(t, ctx, nil)
	const key, value = "snapshot-vertex", "signed native Snapshot value"
	if _, err := author.runtime.Executor().Public().PutVertex(ctx, &pb.PutVertexRequest{
		Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}},
	}); err != nil {
		t.Fatal(err)
	}
	view, err := author.db.Read()
	if err != nil {
		t.Fatal(err)
	}
	generation, revision := view.Generation, view.Revision
	if err := view.Close(); err != nil {
		t.Fatal(err)
	}
	state, err := author.custody.State()
	if err != nil {
		t.Fatal(err)
	}
	originRow := snapshotorigin.AppendRow(nil, snapshotorigin.Row{
		Origin: author.identity.Origin, LastSeq: 1, LastHLC: state.Acknowledged.Origin.LastHLC,
	})

	client := &enrolledSnapshotClient{Client: receiver.client}
	request := connect.NewRequest(&pb.SnapshotRequest{
		RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, NamespaceFormat: keyspace.Version,
		GraphOriginSection: true, MaxFrameBytes: enrolledGraphSendLimit,
	})
	request.Header().Set(service.SnapshotTailHeader, rpcwire.SnapshotTailReserveFinite)
	stream, err := graphv1connect.NewLanternReplicationServiceClient(client, author.member.Origin, connect.WithGRPC()).Snapshot(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	canonical := historycoverage.NewLiveSnapshotAccumulator(enrolledGraphSendLimit)
	altered := historycoverage.NewLiveSnapshotAccumulator(enrolledGraphSendLimit)
	var header *pb.SnapshotHeader
	var footer *pb.SnapshotFooter
	var sawVertex, sawOrigin bool
	for stream.Receive() {
		frame := stream.Msg()
		if err := canonical.Add(frame); err != nil {
			t.Fatal(err)
		}
		if frame.GetHeader() != nil {
			header = proto.CloneOf(frame.GetHeader())
		}
		if frame.GetFooter() != nil {
			footer = proto.CloneOf(frame.GetFooter())
		}
		if bytes.Equal(frame.GetOriginChunk().GetRows(), originRow) {
			sawOrigin = true
		}
		if vertex := frame.GetVertex().GetVertex(); vertex != nil {
			logical, err := keyspace.PhysicalKey(vertex.GetKey()).Decode()
			if err != nil || string(logical) != key || vertex.GetString_() != value {
				t.Fatalf("native Snapshot changed the accepted Vertex: %v, %v", vertex, err)
			}
			sawVertex = true
			frame = proto.CloneOf(frame)
			frame.GetVertex().Vertex.Value = &pb.Vertex_String_{String_: "altered Snapshot value"}
		}
		if err := altered.Add(frame); err != nil {
			t.Fatal(err)
		}
	}
	if err := stream.Err(); err != nil {
		t.Fatal(err)
	}
	if !sawVertex || !sawOrigin || header.GetGraphOriginSection().GetCount() != 1 ||
		header.GetRetiredD4Section() == nil || footer.GetOriginCount() != 1 || footer.GetVertexCount() != 1 {
		t.Fatalf("native Snapshot lost its counted records: header=%v footer=%v vertex=%t origin=%t", header, footer, sawVertex, sawOrigin)
	}
	admission := client.admission.Load()
	if admission == nil || admission.Member() != author.member {
		t.Fatal("Snapshot response lacked its original TLS workload admission")
	}
	proofs := stream.ResponseTrailer().Values(rpcwire.SnapshotAuthorProofTrailer)
	tokens := stream.ResponseHeader().Values(service.SnapshotTailHeader)
	var tail [32]byte
	if len(proofs) != 1 || len(tokens) != 1 || len(tokens[0]) != hex.EncodedLen(len(tail)) {
		t.Fatalf("want one terminal author proof and a fixed-width reserved tail: observed %d and %d entries", len(proofs), len(tokens))
	}
	if _, err := hex.Decode(tail[:], []byte(tokens[0])); err != nil {
		t.Fatal(err)
	}
	wireClock := header.GetCutoffHlc()
	if !bytes.Equal(wireClock.GetNodeId(), author.identity.Origin[:]) {
		t.Fatal("Snapshot cutoff clock does not identify its native donor")
	}
	clock := hlc.Timestamp{WallNs: wireClock.GetWallNs(), Logical: wireClock.GetLogical(), NodeID: author.identity.Origin}
	cut, err := coverage.VerifyLiveSnapshot(ctx, admission, canonical.Digest(), tail, clock, proofs[0])
	if err != nil || cut.Generation != generation || cut.Revision != revision || cut.SampledAt.IsZero() {
		t.Fatalf("proof cut = %+v, want generation %d and revision %d: %v", cut, generation, revision, err)
	}
	if _, err := coverage.VerifyLiveSnapshot(ctx, admission, altered.Digest(), tail, clock, proofs[0]); err == nil {
		t.Fatal("altered Snapshot payload was admitted")
	}
	tail[0] ^= 1
	if _, err := coverage.VerifyLiveSnapshot(ctx, admission, canonical.Digest(), tail, clock, proofs[0]); err == nil {
		t.Fatal("a different reserved tail was admitted")
	}
}

type enrolledSnapshotClient struct {
	*http.Client
	admission atomic.Pointer[peerauth.Admission]
}

func (c *enrolledSnapshotClient) Do(request *http.Request) (*http.Response, error) {
	response, err := c.Client.Do(request)
	if err == nil {
		admission, _ := peerauth.ResponseAdmission(response)
		c.admission.Store(admission)
	}
	return response, err
}

func TestEnrolledGraphPumpRepairsRetainedGapAndContinuesSignedTail(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	author, receiver, coverage := startEnrolledGraphCohort(t, ctx, nil)
	const ownKey, ownValue = "receiver-only", "local acknowledged value"
	const donorValue, histories = "from donor", 12
	put := func(peer *enrolledGraphPeer, key, value string) {
		t.Helper()
		if _, err := peer.runtime.Executor().Public().PutVertex(ctx, &pb.PutVertexRequest{
			Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	put(receiver, ownKey, ownValue)
	before, err := receiver.custody.State()
	if err != nil {
		t.Fatal(err)
	}
	for i := range histories {
		put(author, fmt.Sprintf("donor-%d", i), donorValue)
	}
	gap, err := graphv1connect.NewLanternReplicationServiceClient(receiver.client, author.member.Origin).
		Subscribe(ctx, connect.NewRequest(&pb.SubscribeRequest{NamespaceFormat: keyspace.Version, FromLocalSeq: 1}))
	if err != nil {
		t.Fatal(err)
	}
	if gap.Receive() {
		_ = gap.Close()
		t.Fatal("fixture unexpectedly retained the first donor Relay position")
	}
	missing, gapErr := replicationstatus.IsRetainedHistoryMissing(gap.Err())
	if closeErr := gap.Close(); closeErr != nil || !missing || gapErr != nil {
		t.Fatalf("expected a typed retained history gap: missing=%t, match=%v, stream=%v, close=%v", missing, gapErr, gap.Err(), closeErr)
	}

	spool, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(spool, 0o700); err != nil {
		t.Fatal(err)
	}
	spoolConfig := replication.GraphSnapshotSpoolConfig{
		Directory: spool, MaxDiskBytes: 8 << 20, MaxFrameBytes: enrolledGraphSendLimit,
	}
	if err := spoolConfig.Validate(); err != nil {
		t.Fatal(err)
	}
	graphInstaller := replication.NewCertifiedGraphOnlySnapshotInstaller(receiver.runtime.Executor(), spoolConfig, receiver.db.VolumeBudget())
	snapshots := replication.NewPeerSnapshotReceiverWithLiveCoverage(graphInstaller, receiver.runtime.LiveSnapshotCoverage())
	tailRequests := make(chan string, 1)
	client := *receiver.client
	client.Transport = enrolledTailObserver{next: receiver.client.Transport, tails: tailRequests}
	transport, err := replication.NewVerifiedPeerTransportWithMutationLimit(&client, func(origin string) bool {
		return origin == author.member.Origin
	}, enrolledGraphSendLimit)
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan enrolledGraphApplyResult, 1)
	executor := receiver.runtime.Executor()
	probe := &enrolledGraphApply{Executor: executor, apply: func(applyCtx context.Context, mutation *pb.Mutation) error {
		admission := peerauth.OriginalResponseAdmission(applyCtx)
		if admission == nil || admission.Member() != author.member {
			return errors.New("tail Apply lacked the reserved responder's TLS admission")
		}
		err := executor.ApplyMutation(applyCtx, mutation)
		select {
		case result <- enrolledGraphApplyResult{original: proto.CloneOf(mutation), err: err}:
		default:
		}
		return err
	}}
	boot := &enrolledGraphBootstrap{ready: make(chan struct{})}
	pump := replication.NewPump(replication.Config{
		NodeID: receiver.identity.Origin, NamespaceFormat: keyspace.Version,
		Peers: []string{author.member.Origin}, PeerTransport: transport, Lifecycle: boot,
	}, probe, snapshots)
	pumpCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- pump.Run(pumpCtx) }()
	defer func() {
		stop()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(3 * time.Second):
			t.Error("replication pump did not stop")
		}
	}()
	select {
	case <-tailRequests:
	case <-ctx.Done():
		t.Fatal("the ordinary Pump did not repair the gap and claim the same-responder tail")
	}
	select {
	case <-boot.ready:
	case <-ctx.Done():
		t.Fatal("the reserved tail did not confirm subscription")
	}
	after, err := receiver.custody.State()
	if err != nil || after.Phase != authorcustody.Active || after.Recovery != nil || after.Epoch != before.Epoch ||
		after.Acknowledged.Generation <= before.Acknowledged.Generation || after.Acknowledged.Origin != before.Acknowledged.Origin ||
		after.Acknowledged.Original != before.Acknowledged.Original {
		t.Fatalf("the live selector did not settle local authority on the repaired cut: before=%+v after=%+v err=%v", before, after, err)
	}
	get := func(key, want string) {
		t.Helper()
		got, err := executor.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: key})
		if err != nil || got.GetVertex().GetString_() != want {
			t.Fatalf("repaired Vertex %q = %v, %v", key, got, err)
		}
	}
	get("donor-0", donorValue)
	get(ownKey, ownValue)
	const tailKey, tailValue = "after-snapshot", "signed tail value"
	put(author, tailKey, tailValue)
	select {
	case applied := <-result:
		proof, err := historycoverage.ParseOriginalProof(applied.original.GetD4OriginalProof())
		if applied.err != nil || err != nil || proof.Certificate != coverage.Digest() || proof.Original.Origin != author.identity.Origin ||
			proof.Original.Sequence != histories+1 || applied.original.GetSeq() != histories+1 {
			t.Fatalf("reserved tail did not preserve the next exact Original: sequence=%d, proof=%+v, apply=%v, decode=%v",
				applied.original.GetSeq(), proof, applied.err, err)
		}
	case <-ctx.Done():
		t.Fatal("the reserved tail did not deliver the later signed Original")
	}
	get(tailKey, tailValue)
}

func TestEnrolledGraphSnapshotPhysicalSpoolENOSPC(t *testing.T) {
	workspace, exhaust := dataruntime.PhysicalENOSPCWorkspace(t)
	spool := filepath.Join(workspace, "spool")
	if err := os.Mkdir(spool, 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	author, receiver, coverage := startEnrolledGraphCohort(t, ctx, nil)
	const ancestryKey, ancestryValue, histories = "receiver-local", "acknowledged predecessor", 12
	const spoolBytes = 8 << 20
	budget := scratch.NewVolumeBudget(spoolBytes)
	if err := receiver.db.SetVolumeBudget(budget); err != nil {
		t.Fatal(err)
	}
	put := func(peer *enrolledGraphPeer, key, value string) {
		t.Helper()
		if _, err := peer.runtime.Executor().Public().PutVertex(ctx, &pb.PutVertexRequest{
			Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	put(receiver, ancestryKey, ancestryValue)
	var donorKeys [histories]string
	for i := range donorKeys {
		donorKeys[i] = fmt.Sprintf("donor-%02d", i)
		put(author, donorKeys[i], strings.Repeat(donorKeys[i], 1024))
	}
	donor, err := author.custody.State()
	if err != nil || donor.Acknowledged.LocalSeq != histories {
		t.Fatalf("donor selected cut: %+v, %v", donor.Acknowledged, err)
	}
	before, err := receiver.custody.State()
	if err != nil || before.Acknowledged.Origin.LastSeq != 1 || before.Acknowledged.Original == ([32]byte{}) {
		t.Fatalf("receiver selected predecessor: %+v, %v", before.Acknowledged, err)
	}
	old, err := receiver.db.ReadForQuery()
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	digest := func(view *graphstore.ReadView) [32]byte {
		t.Helper()
		value, err := graphstore.StateDigest(ctx, view.Generation, view.Snapshot)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	predecessorDigest := digest(old)
	transport, err := replication.NewVerifiedPeerTransportWithMutationLimit(receiver.client, func(origin string) bool {
		return origin == author.member.Origin
	}, enrolledGraphSendLimit)
	if err != nil {
		t.Fatal(err)
	}
	installer := replication.NewCertifiedGraphOnlySnapshotInstaller(receiver.runtime.Executor(), replication.GraphSnapshotSpoolConfig{
		Directory: spool, MaxDiskBytes: spoolBytes, MaxFrameBytes: enrolledGraphSendLimit,
	}, receiver.db.VolumeBudget())
	bounded, ok := installer.(boundedEnrolledSnapshotInstaller)
	if !ok {
		t.Fatal("native installer has no bounded Snapshot wire profile")
	}
	observed := &physicalSpoolInstaller{boundedEnrolledSnapshotInstaller: bounded, attempts: make(chan physicalSpoolAttempt, 2)}
	receiverOwner := replication.NewPeerSnapshotReceiverWithLiveCoverage(observed, receiver.runtime.LiveSnapshotCoverage())
	executor := receiver.runtime.Executor()
	startPump := func(attemptCtx context.Context) (ready <-chan struct{}, stop func()) {
		t.Helper()
		life := &enrolledGraphBootstrap{ready: make(chan struct{})}
		pump := replication.NewPump(replication.Config{
			NodeID: receiver.identity.Origin, NamespaceFormat: keyspace.Version,
			Peers: []string{author.member.Origin}, PeerTransport: transport, Lifecycle: life,
			BackoffMin: time.Minute, BackoffMax: time.Minute,
		}, executor, receiverOwner)
		pumpCtx, cancel := context.WithCancel(attemptCtx)
		done := make(chan error, 1)
		go func() { done <- pump.Run(pumpCtx) }()
		stop = sync.OnceFunc(func() {
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(3 * time.Second):
				t.Error("Snapshot Pump did not stop")
			}
		})
		t.Cleanup(stop)
		return life.ready, stop
	}
	awaitInstall := func(attemptCtx context.Context) physicalSpoolAttempt {
		t.Helper()
		select {
		case attempt := <-observed.attempts:
			return attempt
		case <-attemptCtx.Done():
			t.Fatalf("native Snapshot did not reach the detached installer: %v", attemptCtx.Err())
			return physicalSpoolAttempt{}
		}
	}
	assertCleanSpool := func() {
		t.Helper()
		if got := budget.Observe(); got != (scratch.VolumeObservation{}) {
			t.Fatalf("Snapshot stranded logical capacity or hit its logical limit: %+v", got)
		}
		names, err := os.ReadDir(spool)
		if err != nil || len(names) != 1 || names[0].Name() != ".lantern-snapshot-owner" {
			t.Fatalf("Snapshot stranded staging files: %v, %v", names, err)
		}
	}

	release := exhaust()
	// A response that fully left the donor can retain an unclaimed tail up to
	// its original deadline. Allow that deadline to pass before retrying.
	refusalCtx, cancelRefusal := context.WithTimeout(ctx, 8*time.Second)
	defer cancelRefusal()
	_, stopRefusal := startPump(refusalCtx)
	failed := awaitInstall(refusalCtx)
	stopRefusal()
	var write *os.PathError
	if failed.result.Header != nil || !errors.Is(failed.err, syscall.ENOSPC) || !errors.As(failed.err, &write) ||
		write.Op != "write" || write.Path != "Snapshot scratch slot" {
		t.Fatalf("expected kernel ENOSPC writing the detached native Snapshot spool: %v", failed.err)
	}
	assertCleanSpool()
	if got := receiver.db.StorageObservation(); got.GraphReadViews != 1 || got.GraphSnapshotGenerationReservations != 0 ||
		got.GraphRetiredPinnedGenerations != 0 || got.GraphRowRunOpenFiles != 0 {
		t.Fatalf("capacity refusal disturbed the predecessor pin or acquired a hidden generation: %+v", got)
	}
	if current, err := receiver.custody.State(); err != nil || current.Revision != before.Revision || current.Acknowledged != before.Acknowledged ||
		current.Phase != authorcustody.Active || current.Pending != nil || current.Selection != nil || current.Recovery != nil {
		t.Fatalf("capacity refusal changed the independent selected cut: %+v, %v", current, err)
	}
	if err := receiver.db.WithReadView(func(view *graphstore.ReadView) error {
		if view.Generation != old.Generation || view.Revision != old.Revision || digest(view) != predecessorDigest || digest(old) != predecessorDigest {
			return errors.New("capacity refusal changed the selected or pinned predecessor")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := executor.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: ancestryKey}); err != nil || got.GetVertex().GetString_() != ancestryValue {
		t.Fatalf("predecessor was not public during capacity refusal: %v, %v", got, err)
	}
	if got, err := executor.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: donorKeys[0]}); got != nil || connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("refused donor image was visible: %v, %v", got, err)
	}
	t.Logf("kernel ENOSPC left predecessor generation=%d revision=%d readable and released detached Snapshot capacity", old.Generation, old.Revision)
	release()
	wait, stopWait := context.WithTimeout(ctx, 10*time.Second)
	defer stopWait()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		slots, entries, reserved, _ := author.runtime.Replication().SnapshotTailSample()
		if slots == 0 && entries == 0 && reserved == 0 && author.db.StorageObservation().GraphReadViews == 0 {
			break
		}
		select {
		case <-ticker.C:
		case <-wait.Done():
			t.Fatalf("donor retained the aborted Snapshot pin or tail: slots=%d entries=%d bytes=%d", slots, entries, reserved)
		}
	}

	ready, stopRetry := startPump(ctx)
	retried := awaitInstall(ctx)
	if retried.err != nil || retried.coverage != receiver.runtime.LiveSnapshotCoverage() || retried.coverage.Digest() != coverage.Digest() ||
		retried.cut.Generation != donor.Acknowledged.Generation || retried.cut.Revision != donor.Acknowledged.Revision ||
		retried.cut.Digest == ([32]byte{}) || retried.cut.Tail == ([32]byte{}) || retried.result.Header.GetCutoffLocalSeq() != histories {
		t.Fatalf("retry did not select the exact signed donor cut: %+v, %v", retried.cut, retried.err)
	}
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal("retry did not claim the signed donor's reserved tail")
	}
	stopRetry()
	assertCleanSpool()
	after, err := receiver.custody.State()
	if err != nil || after.Phase != authorcustody.Active || after.Recovery != nil || after.Epoch != before.Epoch ||
		after.Acknowledged.Generation <= before.Acknowledged.Generation || after.Acknowledged.Origin != before.Acknowledged.Origin ||
		after.Acknowledged.Original != before.Acknowledged.Original || digest(old) != predecessorDigest {
		t.Fatalf("verified retry did not preserve the receiver's Original and pinned predecessor: %+v, %v", after, err)
	}
	if got, err := executor.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: ancestryKey}); err != nil || got.GetVertex().GetString_() != ancestryValue {
		t.Fatalf("retry changed the receiver-local Vertex: %v, %v", got, err)
	}
	for _, key := range donorKeys {
		want, donorErr := author.runtime.Executor().Public().GetVertex(ctx, &pb.GetVertexRequest{Key: key})
		got, err := executor.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: key})
		if err != nil || donorErr != nil || !proto.Equal(got, want) {
			t.Fatalf("retry changed donor Vertex %s: receiver=%v donor=%v", key, err, donorErr)
		}
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := receiver.db.PrepareSnapshotGeneration(ctx); err != nil {
		t.Fatal(err)
	}
	if got := receiver.db.StorageObservation(); got.GraphReadViews != 0 || got.GraphRetiredPinnedGenerations != 0 || got.GraphSnapshotGenerationReservations != 0 {
		t.Fatalf("release left a Snapshot pin or hidden reservation: %+v", got)
	}
	t.Logf("verified retry selected donor generation=%d revision=%d at Relay position=%d and released the retired pin", retried.cut.Generation, retried.cut.Revision, histories)
}

type boundedEnrolledSnapshotInstaller interface {
	replication.SnapshotInstaller
	SnapshotTransportLimits() replication.SnapshotTransportLimits
}

type physicalSpoolAttempt struct {
	result   replication.SnapshotInstallResult
	coverage *historycoverage.Verified
	cut      historycoverage.LiveSnapshotCut
	err      error
}

type physicalSpoolInstaller struct {
	boundedEnrolledSnapshotInstaller
	attempts chan physicalSpoolAttempt
}

func (i *physicalSpoolInstaller) Install(ctx context.Context, stream replication.SnapshotStream) (replication.SnapshotInstallResult, error) {
	result, err := i.boundedEnrolledSnapshotInstaller.Install(ctx, stream)
	coverage, cut, proofErr := replication.LiveSnapshotVerification(ctx)
	if err == nil {
		err = proofErr
	}
	i.attempts <- physicalSpoolAttempt{result: result, err: err, coverage: coverage, cut: cut}
	return result, err
}

type enrolledTailObserver struct {
	next  http.RoundTripper
	tails chan<- string
}

func (o enrolledTailObserver) RoundTrip(request *http.Request) (*http.Response, error) {
	if token := request.Header.Get(service.SnapshotTailHeader); request.URL.Path == graphv1connect.LanternReplicationServiceSubscribeProcedure && len(token) == 64 {
		select {
		case o.tails <- token:
		default:
		}
	}
	return o.next.RoundTrip(request)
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
	return startEnrolledGraphCohortWithReceiverPath(t, ctx, receipt, "")
}

func startEnrolledGraphCohortWithReceiverPath(t *testing.T, ctx context.Context, receipt *mutationreceipt.Config, receiverGraphPath string) (author, receiver *enrolledGraphPeer, coverage *historycoverage.Verified) {
	t.Helper()
	return startEnrolledGraphCohortConfigured(t, ctx, receipt, enrolledGraphFixtureOptions{ReceiverGraphPath: receiverGraphPath})
}

type enrolledGraphFixtureOptions struct {
	Directory                      string
	ReceiverGraphPath              string
	ReceiverCustodyPath            string
	BeforeAuthorSnapshotSettlement func(context.Context, authorcustody.State) error
	AdditionalAuthors              int
	GraphBudgets                   tarpstorage.Budgets
	VolumeBytes                    uint64
	Seed                           http.Handler
}

type enrolledFixtureAuthor struct {
	member peerauth.Member
	origin hlc.NodeID
	key    ed25519.PrivateKey
}

func startEnrolledGraphCohortConfigured(t *testing.T, ctx context.Context, receipt *mutationreceipt.Config, options enrolledGraphFixtureOptions) (author, receiver *enrolledGraphPeer, coverage *historycoverage.Verified) {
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
	dir := options.Directory
	if dir == "" {
		dir = t.TempDir()
	}
	var peers [2]*enrolledGraphPeer
	for i := range peers {
		peer := &enrolledGraphPeer{listener: httptest.NewUnstartedServer(nil)}
		t.Cleanup(func() {
			if peer.runtime != nil {
				peer.runtime.Replication().CloseSnapshotTails()
			}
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
		peer.graphPath = filepath.Join(dir, fmt.Sprintf("graph-%d", i))
		peer.custodyPath = filepath.Join(dir, fmt.Sprintf("author-%d", i))
		if i == 1 {
			if options.ReceiverGraphPath != "" {
				peer.graphPath = options.ReceiverGraphPath
			}
			if options.ReceiverCustodyPath != "" {
				peer.custodyPath = options.ReceiverCustodyPath
			}
			peer.beforeAuthorSnapshotSettlement = options.BeforeAuthorSnapshotSettlement
		}
		peer.db, err = graphstore.OpenWithBudgets(ctx, peer.graphPath, hlc.NodeID{}, options.GraphBudgets)
		if err != nil {
			t.Fatal(err)
		}
		if options.VolumeBytes != 0 {
			if err := peer.db.SetVolumeBudget(scratch.NewVolumeBudget(options.VolumeBytes)); err != nil {
				t.Fatal(err)
			}
		}
		peer.fixtureCA = caDER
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
		peer.custody, err = authorcustody.CreateUnenrolled(peer.custodyPath, peer.identity)
		if err != nil {
			t.Fatal(err)
		}
		manifest.Members = append(manifest.Members, peer.member)
		peers[i] = peer
	}
	if options.AdditionalAuthors < 0 || options.AdditionalAuthors > historycoverage.MaxAuthors-len(peers) {
		t.Fatal("invalid additional enrolled authors")
	}
	peers[0].fixtureSeed = options.Seed
	for i := range options.AdditionalAuthors {
		publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		spki, err := x509.MarshalPKIXPublicKey(publicKey)
		if err != nil {
			t.Fatal(err)
		}
		id := byte(i + len(peers) + 1)
		member := peerauth.Member{ID: [16]byte{id}, Identity: fmt.Sprintf("spiffe://d4.test/seed-%03d", id),
			Origin: fmt.Sprintf("https://localhost:%d", 30000+int(id)), SPKI: sha256.Sum256(spki)}
		manifest.Members = append(manifest.Members, member)
		peers[0].fixtureRosterKeys = append(peers[0].fixtureRosterKeys, enrolledFixtureAuthor{member, hlc.NodeID{0xfe, id}, privateKey})
	}
	roster, err := peerauth.SignManifest(manifest, operatorKey)
	if err != nil {
		t.Fatal(err)
	}
	format := pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1
	var policy historycoverage.ReceiptEpochPolicy
	if receipt != nil {
		format = pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT
		configured, err := mutationreceipt.New(*receipt)
		if err != nil {
			t.Fatal(err)
		}
		policy = historycoverage.ReceiptEpochPolicy{Epoch: receipt.Epoch, Fingerprint: configured.PolicyFingerprint()}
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
	for _, extra := range peers[0].fixtureRosterKeys {
		binding, err := historycoverage.BindAuthor(manifest.Cohort(), extra.member, extra.origin, extra.key.Public().(ed25519.PublicKey))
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
		peer.storeOptions = peerauth.StoreOptions{
			Path: filepath.Join(dir, fmt.Sprintf("lease-%d", i)), Key: operator, Domain: domain,
			Self: peer.member, Now: time.Now, SelfCertificates: []peerauth.CertificateWindow{{Start: ca.NotBefore, End: ca.NotAfter}},
		}
		peer.store, err = peerauth.CreateStore(peer.storeOptions, roster)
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
	p.startAt(t, ctx, verified, roots, receipt, time.Now())
}

func (p *enrolledGraphPeer) startAt(t *testing.T, ctx context.Context, verified *historycoverage.Verified, roots *x509.CertPool, receipt *mutationreceipt.Config, receiptStartupTime time.Time) {
	t.Helper()
	p.openRuntimeAt(t, ctx, verified, receipt, receiptStartupTime)
	mux := http.NewServeMux()
	mux.Handle(graphv1connect.NewLanternReplicationServiceHandler(service.NewLanternReplicationServiceConnectHandler(p.runtime.Replication())))
	if p.fixtureSeed != nil {
		mux.Handle("/test-seed-native-original/", p.fixtureSeed)
	}
	p.listener.Config.Handler = p.store.ProtectHandler(mux)
	p.listener.TLS = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{p.workload},
		ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: roots, SessionTicketsDisabled: true}
	p.listener.EnableHTTP2 = true
	p.listener.StartTLS()
	p.client = peerauth.NewHTTPClient(p.store, p.workload, roots)
}

func (p *enrolledGraphPeer) openRuntime(t *testing.T, ctx context.Context, verified *historycoverage.Verified, receipt *mutationreceipt.Config) {
	t.Helper()
	p.openRuntimeAt(t, ctx, verified, receipt, time.Now())
}

func (p *enrolledGraphPeer) openRuntimeAt(t *testing.T, ctx context.Context, verified *historycoverage.Verified, receipt *mutationreceipt.Config, receiptStartupTime time.Time) {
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
			if p.beforeAuthorSnapshotSettlement != nil {
				state, err := p.custody.State()
				if err != nil {
					return err
				}
				if state.Phase == authorcustody.Recovering {
					if err := p.beforeAuthorSnapshotSettlement(ctx, state); err != nil {
						return err
					}
				}
			}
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
		SampleSnapshotTime: func(ctx context.Context, epoch authorcustody.Epoch) (time.Time, error) {
			_, low, _, err := check(ctx, epoch)
			return low, err
		},
		SignLiveSnapshot: func(ctx context.Context, epoch authorcustody.Epoch, cut historycoverage.LiveSnapshotCut) (string, error) {
			cohort, low, high, err := check(ctx, epoch)
			if err != nil {
				return "", err
			}
			return verified.SignLiveSnapshot(p.key, cut, cohort, low, high)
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
			NodeID: p.identity.Origin, Now: receiptStartupTime, BaselineCodec: backup.ReceiptBaselineCodec{}, AuthorCustody: author,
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
