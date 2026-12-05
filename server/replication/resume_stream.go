package replication

import (
	"context"
	"errors"
	"io"
	"net/http"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/internal/snapshotorigin"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

const maxResumeFrameBytes = 64 << 10

type resumeFrontierCapture interface {
	CaptureSubscribeResumeFrontier(context.Context, uint64) (*snapshotorigin.Spool, error)
}

type nativeResumeTransport struct {
	client               *http.Client
	maxBytes             uint64
	responseBytes        int
	activeMutationFrames *peerMutationReceiveBudget
	mutationWire         *peerMutationWireBudget
	captures             chan struct{}
}

type capturedResume struct {
	frontier   *snapshotorigin.Spool
	frameBytes int
	release    func()
}

func (t *nativeResumeTransport) capture(ctx context.Context, owner any, caps *pb.NativeResumeLimits) (*capturedResume, error) {
	if caps == nil || t == nil {
		return nil, nil
	}
	frameBytes := int(min(uint32(maxResumeFrameBytes), caps.GetMaxFrameBytes()))
	capBytes, ok := snapshotorigin.GraphStorageBytes(caps.GetMaxOrigins())
	if !ok || caps.GetMaxOrigins() == 0 || frameBytes < resumeChunkSize(0, snapshotorigin.GraphRowBytes) {
		return nil, connect.NewError(connect.CodeDataLoss, errors.New("invalid peer native Resume limits"))
	}
	source, ok := owner.(resumeFrontierCapture)
	if !ok {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("local native Resume frontier unavailable"))
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case t.captures <- struct{}{}:
	default:
		return nil, connect.NewError(connect.CodeResourceExhausted, errors.New("local native Resume capture capacity exhausted"))
	}
	release := func() { <-t.captures }
	frontier, err := source.CaptureSubscribeResumeFrontier(ctx, min(capBytes, t.maxBytes))
	if err != nil {
		release()
		return nil, err
	}
	return &capturedResume{frontier: frontier, frameBytes: frameBytes, release: release}, nil
}

func (r *capturedResume) close() error {
	if r == nil || r.frontier == nil {
		return nil
	}
	err := r.frontier.Close()
	r.frontier = nil
	r.release()
	return err
}

func (r *capturedResume) next(ctx context.Context, origin hlc.NodeID) (uint64, error) {
	if origin == (hlc.NodeID{}) {
		return 1, nil
	}
	row, found, err := r.frontier.Point(ctx, origin)
	if err != nil {
		return 0, err
	}
	if !found {
		return 1, nil
	}
	return row.LastSeq + 1, nil // Capture proves that the next sequence is representable.
}

type mutationReceiveStream interface {
	// The frame stays owned by the stream through consume. Keep transport
	// and consumer errors distinct for publication and Snapshot recovery.
	receiveMutation(consume func(*pb.Mutation) error) (receiveErr, consumeErr error)
	close() error
}

type ordinaryMutationStream struct {
	*connect.ServerStreamForClient[pb.SubscribeResponse]
	ctx   context.Context
	codec *peerMutationCodec
	wire  *peerMutationWireReceive
}

func (s ordinaryMutationStream) receiveMutation(consume func(*pb.Mutation) error) (error, error) {
	if s.codec != nil {
		conn, err := s.Conn()
		if err != nil {
			return peerMutationReceiveError(s.ctx, err), nil
		}
		// Both full-mutation protocols carry Mutation in field 1. Decode
		// the mutation-only envelope so an unrelated identity map cannot
		// allocate, and keep the message out of ServerStream.Msg.
		var response pb.SubscribeWithResumeResponse
		err = conn.Receive(&response)
		s.wire.release()
		if err != nil {
			return peerMutationReceiveError(s.ctx, err), nil
		}
		return consumePeerMutation(&response, s.codec, consume)
	}
	if s.Receive() {
		return nil, consume(s.Msg().GetMutation())
	}
	if err := s.Err(); err != nil {
		return peerMutationReceiveError(s.ctx, err), nil
	}
	return peerMutationReceiveError(s.ctx, io.EOF), nil
}

func (s ordinaryMutationStream) close() error { return s.Close() }

type nativeMutationStream struct {
	*connect.BidiStreamForClient[pb.SubscribeWithResumeRequest, pb.SubscribeWithResumeResponse]
	ctx   context.Context
	codec *peerMutationCodec
	wire  *peerMutationWireReceive
}

func (s nativeMutationStream) receiveMutation(consume func(*pb.Mutation) error) (error, error) {
	response, err := s.Receive()
	s.wire.release()
	if err != nil {
		return peerMutationReceiveError(s.ctx, err), nil
	}
	return consumePeerMutation(response, s.codec, consume)
}

func consumePeerMutation(response *pb.SubscribeWithResumeResponse, codec *peerMutationCodec, consume func(*pb.Mutation) error) (error, error) {
	defer codec.release()
	defer response.Reset()
	if response.GetMutation() == nil || len(response.ProtoReflect().GetUnknown()) != 0 {
		return connect.NewError(connect.CodeDataLoss, errors.New("invalid private full-mutation response")), nil
	}
	return nil, consume(response.GetMutation())
}

func (s nativeMutationStream) close() error {
	return errors.Join(s.CloseRequest(), s.CloseResponse())
}

func (t *nativeResumeTransport) open(ctx context.Context, baseURL, namespace string, acceptReceipts bool, exclude hlc.NodeID, resume *capturedResume) (mutationReceiveStream, error) {
	opts := []connect.ClientOption{connect.WithReadMaxBytes(t.responseBytes), connect.WithSendMaxBytes(resume.frameBytes)}
	var codec *peerMutationCodec
	if t.activeMutationFrames != nil {
		codec = &peerMutationCodec{budget: t.activeMutationFrames}
		opts = append(opts, connect.WithCodec(codec))
	}
	var httpClient connect.HTTPClient = t.client
	var wire *peerMutationWireReceive
	if t.mutationWire != nil {
		wire = &peerMutationWireReceive{client: t.client, budget: t.mutationWire, frameBytes: uint64(t.responseBytes)}
		httpClient = wire
	}
	client := graphv1connect.NewLanternNativeResumeServiceClient(httpClient, baseURL, opts...)
	stream := nativeMutationStream{BidiStreamForClient: client.SubscribeWithResume(ctx), ctx: ctx, codec: codec, wire: wire}
	err := sendNativeResume(ctx, stream.Send, resume, namespace, acceptReceipts, exclude)
	if err == nil {
		err = stream.CloseRequest()
	}
	if errors.Is(err, io.EOF) {
		// The peer may refuse before accepting a frame. Read its typed status
		// and details before closing the response side.
		err, _ = stream.receiveMutation(func(*pb.Mutation) error { return nil })
		if err == nil || errors.Is(err, io.EOF) {
			err = connect.NewError(connect.CodeUnavailable, errors.New("peer closed before consuming native Resume"))
		}
	}
	if err := errors.Join(err, resume.close()); err != nil {
		_ = stream.close()
		return nil, err
	}
	return stream, nil
}

func sendNativeResume(ctx context.Context, send func(*pb.SubscribeWithResumeRequest) error, resume *capturedResume, namespace string, acceptReceipts bool, exclude hlc.NodeID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	count, digest := resume.frontier.Witness()
	header := &pb.ResumeUploadHeader{NamespaceFormat: namespace, AcceptGraphMutations: true, AcceptReceiptEnvelopes: acceptReceipts,
		OriginCount: count, OriginSha256: digest[:]}
	if exclude != (hlc.NodeID{}) {
		header.ExcludedGraphOrigin = exclude[:]
	}
	first := &pb.SubscribeWithResumeRequest{Frame: &pb.SubscribeWithResumeRequest_Header{Header: header}}
	if proto.Size(first) > resume.frameBytes {
		return connect.NewError(connect.CodeDataLoss, errors.New("peer native Resume frame cannot carry the header"))
	}
	if err := send(first); err != nil {
		return err
	}
	if count > 0 {
		// The nested field overhead, even with a ten-byte start offset, is
		// shorter than one row. Size the reusable window against the largest
		// offset in this upload to avoid varying last-chunk framing.
		capacity := resume.frameBytes / snapshotorigin.GraphRowBytes * snapshotorigin.GraphRowBytes
		if resumeChunkSize(count-1, capacity) > resume.frameBytes {
			capacity -= snapshotorigin.GraphRowBytes
		}
		chunk := &pb.ResumeUploadChunk{Rows: make([]byte, 0, capacity)}
		frame := &pb.SubscribeWithResumeRequest{Frame: &pb.SubscribeWithResumeRequest_Chunk{Chunk: chunk}}
		flush := func() error {
			if err := send(frame); err != nil {
				return err
			}
			chunk.Start += uint64(len(chunk.Rows) / snapshotorigin.GraphRowBytes)
			chunk.Rows = chunk.Rows[:0]
			return nil
		}
		for row, err := range resume.frontier.Rows(ctx) {
			if err != nil {
				return err
			}
			chunk.Rows = snapshotorigin.AppendGraphRow(chunk.Rows, row.Origin, row.LastSeq)
			if len(chunk.Rows) == capacity {
				if err := flush(); err != nil {
					return err
				}
			}
		}
		if len(chunk.Rows) != 0 {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return send(&pb.SubscribeWithResumeRequest{Frame: &pb.SubscribeWithResumeRequest_Seal{Seal: &pb.ResumeUploadSeal{}}})
}

func resumeChunkSize(start uint64, byteCount int) int {
	chunkSize := 1 + protowire.SizeBytes(byteCount)
	if start != 0 {
		chunkSize += 1 + protowire.SizeVarint(start)
	}
	return 1 + protowire.SizeBytes(chunkSize)
}
