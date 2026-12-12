package replication

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/internal/protoschema"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
	"github.com/anaregdesign/lantern/server/internal/snapshotorigin"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

func TestPeerMutationReceivePreservesCancellationAcrossResponseClosure(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	truncated := connect.NewError(connect.CodeInternal, io.ErrUnexpectedEOF)
	if got := peerMutationReceiveError(ctx, truncated); got != truncated {
		t.Fatalf("live truncated stream = %v", got)
	}
	cancel()
	for _, closed := range []error{io.EOF, truncated} {
		if got := peerMutationReceiveError(ctx, closed); connect.CodeOf(got) != connect.CodeCanceled ||
			!errors.Is(got, context.Canceled) {
			t.Fatalf("canceled response closure = %v", got)
		}
	}
	peerStatus := connect.NewError(connect.CodeFailedPrecondition, errors.New("gapped"))
	if got := peerMutationReceiveError(ctx, peerStatus); got != peerStatus {
		t.Fatalf("typed peer status = %v", got)
	}
	expired, stop := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer stop()
	if got := peerMutationReceiveError(expired, truncated); connect.CodeOf(got) != connect.CodeDeadlineExceeded {
		t.Fatalf("expired response closure = %v", got)
	}
}

func TestPeerMutationReceiveBudget(t *testing.T) {
	requirePeerMutationReceiveSample(t, nil, 0, 0, 0, 0)
	requirePeerMutationReceiveSample(t, &PeerTransport{}, 0, 0, 0, 0)
	budget := &peerMutationReceiveBudget{limit: peerauth.MaxMembers * 2}
	transport := &PeerTransport{activeMutationFrames: budget}
	for range peerauth.MaxMembers - 1 {
		if !budget.reserve(1) {
			t.Fatal("capacity denied a slot below the membership bound")
		}
	}
	if budget.reserve(1) {
		t.Fatal("regular frame took the dense slot")
	}
	large := budget.limit + 1
	if !budget.reserve(large) || budget.reserve(large) {
		t.Fatal("dense frames did not get one slot while all regular slots were active")
	}
	requirePeerMutationReceiveSample(t, transport, peerauth.MaxMembers-1, peerauth.MaxMembers-1, large, 2)
	budget.release(1)
	if !budget.reserve(1) {
		t.Fatal("dense frame consumed regular capacity")
	}
	budget.release(large)
	for range peerauth.MaxMembers - 1 {
		budget.release(1)
	}
	requirePeerMutationReceiveSample(t, transport, 0, 0, 0, 2)

	if !budget.reserve(budget.limit) || budget.reserve(1) || !budget.reserve(large) {
		t.Fatal("regular charge limit blocked dense admission or was bypassed")
	}
	budget.release(budget.limit)
	budget.release(large)
	requirePeerMutationReceiveSample(t, transport, 0, 0, 0, 3)
}

func requirePeerMutationReceiveSample(t *testing.T, transport *PeerTransport, wantRegularBytes int64, wantRegularFrames int, wantDenseBytes int64, wantRefused uint64) {
	t.Helper()
	regularBytes, regularFrames, denseBytes, refused := transport.MutationReceiveSample()
	if regularBytes != wantRegularBytes || regularFrames != wantRegularFrames || denseBytes != wantDenseBytes || refused != wantRefused {
		t.Fatalf("sample (regular bytes, regular frames, dense bytes, refused) = (%d, %d, %d, %d), want (%d, %d, %d, %d)",
			regularBytes, regularFrames, denseBytes, refused, wantRegularBytes, wantRegularFrames, wantDenseBytes, wantRefused)
	}
}

func TestPeerMutationReceiveCodecReleasesRejectedDecode(t *testing.T) {
	// The binary layout is valid. Protobuf rejects the invalid UTF-8 after
	// the codec preflight has already acquired its lease.
	mutation := protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), 3)
	mutation = protowire.AppendBytes(protowire.AppendTag(mutation, 6, protowire.BytesType), []byte{0xff})
	raw := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), mutation)
	codec := &peerMutationCodec{budget: newPeerMutationReceiveBudget(128)}
	var response pb.SubscribeWithResumeResponse
	if err := codec.Unmarshal(raw, &response); err == nil || errors.Is(err, errPeerMutationReceiveCapacity) || response.GetMutation() != nil {
		t.Fatalf("invalid decoded mutation retained data or had the wrong error: %v", err)
	}
	requirePeerMutationReceiveSample(t, &PeerTransport{activeMutationFrames: codec.budget}, 0, 0, 0, 0)
}

type activePeerMutationFixture struct {
	origin    hlc.NodeID
	directory string
	committed atomic.Uint64
	started   chan struct{}
	finish    chan struct{}
	refusal   error
}

func (f *activePeerMutationFixture) CaptureSubscribeResumeFrontier(ctx context.Context, maxBytes uint64) (*snapshotorigin.Spool, error) {
	return snapshotorigin.CaptureGraphOrigins(ctx, f.directory, "active-resume-", maxBytes, func(add func(hlc.NodeID, uint64) error, _ func() error) error {
		return add(f.origin, f.committed.Load())
	})
}

func (f *activePeerMutationFixture) ApplyMutation(_ context.Context, _ *pb.Mutation) error {
	close(f.started)
	<-f.finish
	return f.refusal
}

func TestPeerMutationReceiveSharesOrdinaryAndCountedCapacity(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	origin := hlc.NodeID{1}
	directory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	state := &activePeerMutationFixture{
		origin: origin, directory: directory, started: make(chan struct{}), finish: make(chan struct{}),
		refusal: errors.New("injected Apply failure"),
	}
	state.committed.Store(2)
	finish := sync.OnceFunc(func() { close(state.finish) })
	defer finish()
	m := &pb.Mutation{Origin: origin[:], Seq: 3, Op: &pb.MutationOp{Op: &pb.MutationOp_GraphMutation{
		GraphMutation: &pb.ReplicatedGraphMutation{Items: []*pb.ReplicatedGraphMutationItem{{
			Original: &pb.GraphMutationItem{Operation: &pb.GraphMutationItem_PutVertex{
				PutVertex: &pb.Vertex{Key: "original", Value: &pb.Vertex_String_{String_: strings.Repeat("v", 4096)}},
			}},
		}}},
	}}}
	ordinaryResponse := &pb.SubscribeResponse{Event: &pb.SubscribeResponse_Mutation{Mutation: m}}
	countedResponse := &pb.SubscribeWithResumeResponse{Mutation: m}
	wire, err := proto.Marshal(countedResponse)
	if err != nil {
		t.Fatal(err)
	}
	charge, err := protoschema.CheckedBinaryWireDecodeCharge(wire, countedResponse)
	if err != nil {
		t.Fatal(err)
	}
	cursors := make(chan uint64, 2)
	mux := http.NewServeMux()
	mux.Handle(graphv1connect.LanternReplicationServiceSubscribeProcedure, connect.NewServerStreamHandler(
		graphv1connect.LanternReplicationServiceSubscribeProcedure,
		func(_ context.Context, _ *connect.Request[pb.SubscribeRequest], stream *connect.ServerStream[pb.SubscribeResponse]) error {
			stream.ResponseHeader().Set(rpcwire.ReplicationStreamAdmissionHeader, rpcwire.ReplicationStreamAccepted)
			return stream.Send(ordinaryResponse)
		},
	))
	mux.Handle(graphv1connect.LanternNativeResumeServiceSubscribeWithResumeProcedure, connect.NewBidiStreamHandler(
		graphv1connect.LanternNativeResumeServiceSubscribeWithResumeProcedure,
		func(ctx context.Context, stream *connect.BidiStream[pb.SubscribeWithResumeRequest, pb.SubscribeWithResumeResponse]) error {
			var cursor uint64
			for {
				request, err := stream.Receive()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					return err
				}
				if rows := request.GetChunk().GetRows(); len(rows) == snapshotorigin.GraphRowBytes {
					cursor = binary.BigEndian.Uint64(rows[16:])
				}
			}
			select {
			case cursors <- cursor:
			case <-ctx.Done():
				return ctx.Err()
			}
			stream.ResponseHeader().Set(rpcwire.ReplicationStreamAdmissionHeader, rpcwire.ReplicationStreamAccepted)
			return stream.Send(countedResponse)
		},
	))
	server := httptest.NewUnstartedServer(mux)
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)
	transport, err := NewVerifiedPeerTransportWithResume(server.Client(), server.Client(), func(origin string) bool {
		return origin == server.URL
	}, 4096, proto.Size(countedResponse))
	if err != nil {
		t.Fatal(err)
	}
	requirePeerMutationReceiveSample(t, transport, 0, 0, 0, 0)
	pump := NewPump(Config{PeerTransport: transport}, state, nil)
	ordinaryCtx, cancelOrdinary := context.WithCancel(ctx)
	defer cancelOrdinary()
	ordinaryResult := make(chan error, 1)
	go func() {
		ordinaryResult <- pump.subscribe(ordinaryCtx, server.URL, pump.beginPeerAttempt(server.URL), nil, 0, false)
	}()
	select {
	case <-state.started:
	case err := <-ordinaryResult:
		t.Fatalf("ordinary stream ended before Apply: %v", err)
	case <-ctx.Done():
		t.Fatal("ordinary frame did not reach Apply")
	}
	requirePeerMutationReceiveSample(t, transport, 0, 0, charge, 0)
	openCounted := func() mutationReceiveStream {
		t.Helper()
		resume, err := transport.resume.capture(ctx, state, nativeResumeCapability{present: true, maxFrameBytes: 128, maxOrigins: 1})
		if err != nil {
			t.Fatal(err)
		}
		stream, err := transport.resume.open(ctx, server.URL, "", true, hlc.NodeID{}, resume)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = stream.close() })
		return stream
	}
	counted := openCounted()
	if original, err := readTestMutation(t, counted); original != nil || connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("counted receive bypassed the ordinary lease: %v/%v", original, err)
	}
	if err := counted.close(); err != nil {
		t.Fatal(err)
	}
	cancelOrdinary()
	requirePeerMutationReceiveSample(t, transport, 0, 0, charge, 1)
	finish()
	if err := <-ordinaryResult; !errors.Is(err, state.refusal) {
		t.Fatalf("ordinary Apply result = %v", err)
	}
	requirePeerMutationReceiveSample(t, transport, 0, 0, 0, 1)
	counted = openCounted()
	recvErr, applyErr := counted.receiveMutation(ctx, func(_ context.Context, original *pb.Mutation) error {
		requirePeerMutationReceiveSample(t, transport, 0, 0, charge, 1)
		if !proto.Equal(original, m) {
			t.Fatal("retry changed the original mutation")
		}
		state.committed.Store(original.GetSeq())
		return nil
	})
	if recvErr != nil || applyErr != nil {
		t.Fatalf("counted retry failed: %v/%v", recvErr, applyErr)
	}
	if _, err := readTestMutation(t, counted); !errors.Is(err, io.EOF) {
		t.Fatalf("counted completion = %v", err)
	}
	requirePeerMutationReceiveSample(t, transport, 0, 0, 0, 1)
	if first, retry := <-cursors, <-cursors; first != 2 || retry != first || state.committed.Load() != 3 {
		t.Fatalf("retry changed its committed cursor: first=%d retry=%d committed=%d", first, retry, state.committed.Load())
	}
}
