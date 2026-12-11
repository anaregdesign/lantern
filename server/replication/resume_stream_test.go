package replication

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
	"github.com/anaregdesign/lantern/server/internal/snapshotorigin"
	"google.golang.org/protobuf/proto"
)

type resumeCaptureFixture struct {
	directory string
	count     byte
}

func (s resumeCaptureFixture) CaptureSubscribeResumeFrontier(ctx context.Context, maxBytes uint64) (*snapshotorigin.Spool, error) {
	return snapshotorigin.CaptureGraphOrigins(ctx, s.directory, "resume-client-", maxBytes, func(add func(hlc.NodeID, uint64) error, _ func() error) error {
		for i := byte(1); i <= s.count; i++ {
			if err := add(hlc.NodeID{i}, uint64(i)+1); err != nil {
				return err
			}
		}
		return nil
	})
}

type resumeStreamFixture func(context.Context, *connect.BidiStream[pb.SubscribeWithResumeRequest, pb.SubscribeWithResumeResponse]) error

func (f resumeStreamFixture) SubscribeWithResume(ctx context.Context, stream *connect.BidiStream[pb.SubscribeWithResumeRequest, pb.SubscribeWithResumeResponse]) error {
	return f(ctx, stream)
}

func TestNativeResumeCaptureDistinguishesAbsentFromInvalidAdvertisement(t *testing.T) {
	transport := &nativeResumeTransport{}
	unadvertised := projectPeerStatus(&pb.PeerStatusResponse{}, peerStatusScope{}).resume
	if resume, err := transport.capture(t.Context(), nil, unadvertised); resume != nil || err != nil {
		t.Fatalf("missing advertisement did not fall back: %v", err)
	}
	invalid := projectPeerStatus(&pb.PeerStatusResponse{NativeResume: &pb.NativeResumeLimits{}}, peerStatusScope{}).resume
	if resume, err := transport.capture(t.Context(), nil, invalid); resume != nil || connect.CodeOf(err) != connect.CodeDataLoss {
		t.Fatalf("empty advertisement on a supported transport = %v, want DataLoss", err)
	}
	var unsupported *nativeResumeTransport
	if resume, err := unsupported.capture(t.Context(), nil, invalid); resume != nil || err != nil {
		t.Fatalf("unsupported transport did not fall back: %v", err)
	}
}

func TestNativeResumeReleasesCaptureBeforeReceivingLiveResponse(t *testing.T) {
	const frameBytes = 96
	const total = 12
	fixture := resumeStreamFixture(func(_ context.Context, stream *connect.BidiStream[pb.SubscribeWithResumeRequest, pb.SubscribeWithResumeResponse]) error {
		first, err := stream.Receive()
		if err != nil {
			return err
		}
		header := first.GetHeader()
		if header.GetOriginCount() != total || header.GetNamespaceFormat() != "test-v1" || !header.GetAcceptGraphMutations() ||
			header.GetAcceptReceiptEnvelopes() || len(header.GetExcludedGraphOrigin()) != 16 || header.GetExcludedGraphOrigin()[0] != 3 {
			return connect.NewError(connect.CodeInvalidArgument, errors.New("unexpected Resume header"))
		}
		proof := snapshotorigin.NewGraphProof()
		var rows uint64
		var frames int
		for {
			request, err := stream.Receive()
			if err != nil {
				return err
			}
			if request.GetSeal() != nil {
				break
			}
			chunk := request.GetChunk()
			if chunk == nil || proto.Size(request) > frameBytes || chunk.GetStart() != rows || len(chunk.GetRows())%snapshotorigin.GraphRowBytes != 0 {
				return connect.NewError(connect.CodeInvalidArgument, errors.New("invalid Resume chunk"))
			}
			frames++
			for raw := chunk.GetRows(); len(raw) != 0; raw = raw[snapshotorigin.GraphRowBytes:] {
				rows++
				if raw[0] != byte(rows) || binary.BigEndian.Uint64(raw[16:24]) != rows+1 {
					return connect.NewError(connect.CodeDataLoss, errors.New("Resume row changed"))
				}
				if err := proof.Add(raw[:snapshotorigin.GraphRowBytes]); err != nil {
					return err
				}
			}
		}
		count, digest := proof.Witness()
		if count != total || frames < 2 || !proto.Equal(header, &pb.ResumeUploadHeader{NamespaceFormat: "test-v1", AcceptGraphMutations: true,
			ExcludedGraphOrigin: header.GetExcludedGraphOrigin(), OriginCount: count, OriginSha256: digest[:]}) {
			return connect.NewError(connect.CodeDataLoss, errors.New("Resume proof changed"))
		}
		if _, err := stream.Receive(); !errors.Is(err, io.EOF) {
			return connect.NewError(connect.CodeInvalidArgument, errors.New("Resume request did not end after seal"))
		}
		return stream.Send(&pb.SubscribeWithResumeResponse{Mutation: &pb.Mutation{Seq: 42}})
	})
	server := startResumeStreamFixture(t, fixture, frameBytes)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	directory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	owner := resumeCaptureFixture{directory, total}
	maxBytes, _ := snapshotorigin.GraphStorageBytes(total)
	transport := &nativeResumeTransport{client: server.Client(), maxBytes: maxBytes, responseBytes: 128, captures: make(chan struct{}, 1)}
	caps := nativeResumeCapability{present: true, maxFrameBytes: frameBytes, maxOrigins: total + 1}
	resume, err := transport.capture(ctx, owner, caps)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resume.close() })
	if x, err := transport.capture(ctx, owner, caps); x != nil || connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatal("second capture bypassed the shared slot", err)
	}
	if next, err := resume.next(ctx, hlc.NodeID{3}); next != 5 || err != nil {
		t.Fatal("point not read from captured cut", next, err)
	}
	stream, err := transport.open(ctx, server.URL, "test-v1", false, hlc.NodeID{3}, resume)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.close() }()
	if len(transport.captures) != 0 || resume.frontier != nil {
		t.Fatal("upload did not release its scratch before receiving live")
	}
	if mutation, err := readTestMutation(t, stream); mutation.GetSeq() != 42 || err != nil {
		t.Fatal("missing the selected live mutation", mutation, err)
	}
	if _, err := readTestMutation(t, stream); !errors.Is(err, io.EOF) {
		t.Fatal("stream did not close", err)
	}
}

func TestNativeResumePreservesEarlyRefusal(t *testing.T) {
	server := startResumeStreamFixture(t, resumeStreamFixture(func(context.Context, *connect.BidiStream[pb.SubscribeWithResumeRequest, pb.SubscribeWithResumeResponse]) error {
		return connect.NewError(connect.CodeResourceExhausted, errors.New("receiver pressure"))
	}), 128)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	directory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	transport := &nativeResumeTransport{
		client: server.Client(), maxBytes: 4096, responseBytes: 128,
		activeMutationFrames: newPeerMutationReceiveBudget(128), captures: make(chan struct{}, 1),
	}
	resume, err := transport.capture(ctx, resumeCaptureFixture{directory, 0}, nativeResumeCapability{present: true, maxFrameBytes: 128, maxOrigins: 10})
	if err != nil {
		t.Fatal(err)
	}
	stream, err := transport.open(ctx, server.URL, "test-v1", true, hlc.NodeID{}, resume)
	if err == nil {
		defer func() { _ = stream.close() }()
		_, err = readTestMutation(t, stream)
	}
	if connect.CodeOf(err) != connect.CodeResourceExhausted || len(transport.captures) != 0 || resume.frontier != nil {
		t.Fatal("peer refusal was lost or capture was not released", err)
	}
	requireActivePeerMutations(t, transport.activeMutationFrames, 0)
}

func TestNativeResumeBoundsResponseFrame(t *testing.T) {
	server := startResumeStreamFixture(t, resumeStreamFixture(func(_ context.Context, stream *connect.BidiStream[pb.SubscribeWithResumeRequest, pb.SubscribeWithResumeResponse]) error {
		for {
			if _, err := stream.Receive(); err != nil {
				if !errors.Is(err, io.EOF) {
					return err
				}
				break
			}
		}
		return stream.Send(&pb.SubscribeWithResumeResponse{Mutation: &pb.Mutation{Origin: make([]byte, 512)}})
	}), 128)
	directory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	transport := &nativeResumeTransport{client: server.Client(), maxBytes: 4096, responseBytes: 128, captures: make(chan struct{}, 1)}
	resume, err := transport.capture(ctx, resumeCaptureFixture{directory, 0}, nativeResumeCapability{present: true, maxFrameBytes: 128, maxOrigins: 10})
	if err != nil {
		t.Fatal(err)
	}
	stream, err := transport.open(ctx, server.URL, "test-v1", false, hlc.NodeID{}, resume)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.close() }()
	if mutation, err := readTestMutation(t, stream); mutation != nil || connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatal("oversized live frame reached the mutation consumer", err)
	}
}

type nativeResumeStatusFixture struct {
	graphv1connect.UnimplementedLanternReplicationServiceHandler
	receiver hlc.NodeID
}

func (f nativeResumeStatusFixture) PeerStatus(_ context.Context, request *connect.Request[pb.PeerStatusRequest]) (*connect.Response[pb.PeerStatusResponse], error) {
	origin := hlc.NodeID{1}
	response := &pb.PeerStatusResponse{
		SelfOrigin:             origin[:],
		RequiredSnapshotFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
		NativeResume:           &pb.NativeResumeLimits{MaxFrameBytes: 128, MaxOrigins: 10},
	}
	switch {
	case request.Msg.GetResponderOriginOnly():
		response.Origins = []*pb.OriginState{{Origin: origin[:], LastSeq: 42}}
	case bytes.Equal(request.Msg.GetOrigin(), f.receiver[:]):
		// This donor has no committed point for the receiver's Origin.
	default:
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("unexpected PeerStatus Origin scope"))
	}
	return connect.NewResponse(response), nil
}

type nativeResumeWorkerState struct {
	resumeCaptureFixture
	seq         uint64
	legacyCalls int
}

func (s *nativeResumeWorkerState) LocalSeq(hlc.NodeID) uint64 { return s.seq }

func (s *nativeResumeWorkerState) SubscribeResumeCursorContext(context.Context) (map[string]uint64, error) {
	s.legacyCalls++
	return nil, errors.New("native worker attempted legacy map capture")
}

func (s *nativeResumeWorkerState) ApplyMutation(_ context.Context, m *pb.Mutation) error {
	s.seq = m.GetSeq()
	return nil
}

func TestNativeResumeWorkersUseAdvertisedCountedRoute(t *testing.T) {
	receiver := hlc.NodeID{99}
	var requests atomic.Int32
	fixture := resumeStreamFixture(func(_ context.Context, stream *connect.BidiStream[pb.SubscribeWithResumeRequest, pb.SubscribeWithResumeResponse]) error {
		requests.Add(1)
		for {
			if _, err := stream.Receive(); err != nil {
				if !errors.Is(err, io.EOF) {
					return err
				}
				break
			}
		}
		origin := hlc.NodeID{1}
		stream.ResponseHeader().Set(rpcwire.ReplicationStreamAdmissionHeader, rpcwire.ReplicationStreamAccepted)
		return stream.Send(&pb.SubscribeWithResumeResponse{Mutation: &pb.Mutation{Origin: origin[:], Seq: 42}})
	})
	mux := http.NewServeMux()
	mux.Handle(graphv1connect.NewLanternNativeResumeServiceHandler(fixture, connect.WithReadMaxBytes(128)))
	mux.Handle(graphv1connect.NewLanternReplicationServiceHandler(nativeResumeStatusFixture{receiver: receiver}))
	server := httptest.NewUnstartedServer(mux)
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)
	transport, err := NewVerifiedPeerTransportWithResume(server.Client(), server.Client(), func(origin string) bool { return origin == server.URL }, 4096, 128)
	if err != nil {
		t.Fatal(err)
	}
	directory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	state := &nativeResumeWorkerState{resumeCaptureFixture: resumeCaptureFixture{directory, 1}, seq: 2}
	installer := &scriptedSnapshotInstaller{required: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	pump := NewPump(Config{PeerTransport: transport, NodeID: receiver}, state, installer)
	if err := pump.session(ctx, server.URL); err != nil || state.seq != 42 || state.legacyCalls != 0 || requests.Load() != 1 {
		t.Fatal("Pump did not apply the counted stream", state.seq, state.legacyCalls, requests.Load(), err)
	}
	state.seq = 2
	antiEntropy := NewAntiEntropy(AntiEntropyConfig{PeerTransport: transport, NodeID: receiver, SubscribeTimeout: time.Second}, state, state, installer)
	antiEntropy.tickPeer(ctx, server.URL)
	if state.seq != 42 || state.legacyCalls != 0 || requests.Load() != 2 || len(transport.resume.captures) != 0 {
		t.Fatal("AntiEntropy did not apply and release the counted stream", state.seq, state.legacyCalls, requests.Load())
	}
}

func startResumeStreamFixture(t *testing.T, handler resumeStreamFixture, frameBytes int) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(graphv1connect.NewLanternNativeResumeServiceHandler(handler, connect.WithReadMaxBytes(frameBytes)))
	server := httptest.NewUnstartedServer(mux)
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)
	return server
}
