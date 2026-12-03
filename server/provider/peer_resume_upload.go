package provider

import (
	"context"
	"crypto/sha256"
	"errors"
	"mime"
	"net/http"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/internal/protoschema"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
	"github.com/anaregdesign/lantern/server/internal/snapshotorigin"
	"google.golang.org/protobuf/proto"
)

const (
	// Retain two complete portable windows, for Pump and AntiEntropy.
	peerResumeUploadSlots = 2
	// Match the bounded write window in snapshotorigin.
	peerResumeMaxFrame = 64 << 10
	// A valid legacy Subscribe map entry takes at least 38 Protobuf bytes:
	// outer tag/length, 32-byte hex key with tag/length, nonzero value with tag.
	legacyResumeMinEntryBytes = 38
)

type peerResumeConsumer func(context.Context, *dataruntime.StagedResumeUpload, func(*pb.Mutation) error) error

type peerResumeUploadHandler struct {
	native      http.Handler
	errorWriter *connect.ErrorWriter
	uploads     chan struct{}
	limits      dataruntime.ResumeUploadLimits
	consume     peerResumeConsumer
}

type peerResumeRequestKey struct{}

// Every reserved HTTP slot can own one scratch image up to the verified
// per-request maximum. Both decoder and file remain covered until HTTP return.
type peerResumeRequest struct {
	transport    *http.ResponseController
	scratchLimit uint64
	hasScratch   bool
}

func (s *peerResumeRequest) reserveScratch(bytes uint64) func() {
	if s.hasScratch || bytes > s.scratchLimit {
		return nil
	}
	s.hasScratch = true
	return func() { s.hasScratch = false }
}

// The caller must mount this route behind the same signed private workload
// handler as ordinary Subscribe. The counted filter will provide the consumer
// before the route can be mounted by the serving provider.
func newPeerResumeUploadHandler(config NetConfig, namespace, dir string, receipts bool, consume peerResumeConsumer) *peerResumeUploadHandler {
	h := &peerResumeUploadHandler{errorWriter: connect.NewErrorWriter()}
	frameBytes, scratchBytes, ok := peerResumeUploadBounds(config.MaxRecvMsgBytes, namespace, receipts)
	if !ok || dir == "" || consume == nil {
		return h
	}
	h.uploads = make(chan struct{}, peerResumeUploadSlots)
	h.limits = dataruntime.ResumeUploadLimits{
		NamespaceFormat: namespace, ScratchDirectory: dir,
		RequireReceiptEnvelopes: receipts, MaxChunkBytes: frameBytes, MaxScratchBytes: scratchBytes,
	}
	h.consume = consume
	_, h.native = graphv1connect.NewLanternNativeResumeServiceHandler(h,
		connect.WithReadMaxBytes(frameBytes), connect.WithSendMaxBytes(config.MaxSendMsgBytes))
	return h
}

func peerResumeUploadBounds(receiveBytes int, namespace string, receipts bool) (frameBytes int, scratchBytes uint64, ok bool) {
	// Zero remains unlimited on the ordinary private Subscribe decoder.
	// The counted route needs a finite portable upload admission.
	if receiveBytes <= 0 || namespace == "" {
		return 0, 0, false
	}
	rows := uint64(receiveBytes / legacyResumeMinEntryBytes)
	if rows == 0 {
		return 0, 0, false
	}
	scratch, ok := snapshotorigin.GraphStorageBytes(rows)
	if !ok {
		return 0, 0, false
	}
	frame := min(receiveBytes, peerResumeMaxFrame)
	header := &pb.ResumeUploadHeader{
		NamespaceFormat: namespace, AcceptGraphMutations: true, AcceptReceiptEnvelopes: true,
		OriginCount: rows, OriginSha256: make([]byte, sha256.Size),
	}
	if !receipts {
		header.ExcludedGraphOrigin = make([]byte, len(hlc.NodeID{}))
	}
	start := &pb.SubscribeWithResumeRequest{Frame: &pb.SubscribeWithResumeRequest_Header{Header: header}}
	oneRow := &pb.SubscribeWithResumeRequest{Frame: &pb.SubscribeWithResumeRequest_Chunk{Chunk: &pb.ResumeUploadChunk{
		Start: rows - 1, Rows: make([]byte, snapshotorigin.GraphRowBytes),
	}}}
	if frame < max(proto.Size(start), proto.Size(oneRow)) {
		return 0, 0, false
	}
	return frame, scratch, true
}

func (h *peerResumeUploadHandler) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.URL.Path != graphv1connect.LanternNativeResumeServiceSubscribeWithResumeProcedure {
		http.NotFound(w, req)
		return
	}
	if req.ProtoMajor != 2 {
		if req.ProtoMajor == 1 {
			w.Header().Set("Connection", "close")
		}
		w.WriteHeader(http.StatusHTTPVersionNotSupported)
		return
	}
	if req.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	transport := http.NewResponseController(w)
	reject := func(err error) {
		// The caller may intentionally be holding a streaming request open.
		// A refusal must not wait for the unadmitted body.
		_ = transport.SetReadDeadline(time.Now())
		_ = h.errorWriter.Write(w, req, err)
	}
	ctx := req.Context()
	if err := ctx.Err(); err != nil {
		reject(rpcwire.ContextError(err))
		return
	}
	admission, authenticated := peerauth.AdmissionFromContext(ctx)
	if _, bounded := ctx.Deadline(); !authenticated || !bounded || admission.Check(ctx) != nil {
		reject(connect.NewError(connect.CodeUnavailable, peerauth.ErrMembership))
		return
	}
	if mediaType, _, err := mime.ParseMediaType(req.Header.Get("Content-Type")); err != nil || mediaType != "application/connect+proto" {
		reject(connect.NewError(connect.CodeInvalidArgument, errors.New("native Resume requires binary Connect Protobuf")))
		return
	}
	if h.native == nil {
		reject(connect.NewError(connect.CodeUnimplemented, errors.New("counted native Resume is unavailable")))
		return
	}
	select {
	case h.uploads <- struct{}{}:
		defer func() { <-h.uploads }()
	default:
		reject(connect.NewError(connect.CodeResourceExhausted, errors.New("native Resume upload capacity exhausted")))
		return
	}
	credit := &peerResumeRequest{transport: transport, scratchLimit: h.limits.MaxScratchBytes}
	ctx = context.WithValue(ctx, peerResumeRequestKey{}, credit)
	h.native.ServeHTTP(w, req.WithContext(ctx))
}

func (h *peerResumeUploadHandler) SubscribeWithResume(ctx context.Context, stream *connect.BidiStream[pb.SubscribeWithResumeRequest, pb.SubscribeWithResumeResponse]) (resultErr error) {
	credit, _ := ctx.Value(peerResumeRequestKey{}).(*peerResumeRequest)
	if credit == nil {
		return connect.NewError(connect.CodeUnavailable, errors.New("native Resume request was not admitted"))
	}
	// Connect may shorten the signed deadline via Connect-Timeout-Ms.
	// Transport interruption must honor that deadline while Recv is blocked.
	deadline, ok := ctx.Deadline()
	if !ok || credit.transport.SetReadDeadline(deadline) != nil {
		return connect.NewError(connect.CodeUnavailable, errors.New("native Resume read deadline is unavailable"))
	}
	limits := h.limits
	limits.TryReserveScratch = credit.reserveScratch
	upload, err := dataruntime.ReceiveResumeUpload(ctx, limits, func() (dataruntime.ResumeUploadFrame, error) {
		request, err := stream.Receive()
		if err != nil {
			return nil, err
		}
		return decodeResumeUploadFrame(request)
	})
	if err != nil {
		_ = credit.transport.SetReadDeadline(time.Now())
		return err
	}
	defer func() {
		if err := upload.Close(); err != nil {
			resultErr = errors.Join(resultErr, connect.NewError(connect.CodeUnavailable, errors.New("native Resume scratch cleanup failed")))
		}
	}()
	return h.consume(ctx, upload, func(mutation *pb.Mutation) error {
		return stream.Send(&pb.SubscribeWithResumeResponse{Mutation: mutation})
	})
}

func decodeResumeUploadFrame(request *pb.SubscribeWithResumeRequest) (dataruntime.ResumeUploadFrame, error) {
	if request != nil && protoschema.RejectUnknownFields(request.ProtoReflect()) == nil {
		switch frame := request.GetFrame().(type) {
		case *pb.SubscribeWithResumeRequest_Header:
			header := frame.Header
			if header == nil {
				break
			}
			options := dataruntime.ResumeUploadOptions{
				NamespaceFormat: header.GetNamespaceFormat(), AcceptGraphMutations: header.GetAcceptGraphMutations(),
				AcceptReceiptEnvelopes: header.GetAcceptReceiptEnvelopes(),
			}
			if encoded := header.GetExcludedGraphOrigin(); len(encoded) != 0 {
				if len(encoded) != len(hlc.NodeID{}) || hlc.NodeID(encoded) == (hlc.NodeID{}) {
					break
				}
				options.ExcludedGraphOrigin = hlc.NodeID(encoded)
			}
			return &dataruntime.ResumeUploadHeader{
				Options: options, OriginCount: header.GetOriginCount(), OriginSHA256: header.GetOriginSha256(),
			}, nil
		case *pb.SubscribeWithResumeRequest_Chunk:
			if frame.Chunk != nil {
				return &dataruntime.ResumeUploadChunk{Start: frame.Chunk.GetStart(), Rows: frame.Chunk.GetRows()}, nil
			}
		case *pb.SubscribeWithResumeRequest_Seal:
			if frame.Seal != nil {
				return &dataruntime.ResumeUploadSeal{}, nil
			}
		}
	}
	return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid native Resume frame"))
}
