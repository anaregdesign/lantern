package provider

import (
	"context"
	"crypto/sha256"
	"errors"
	"math"
	"mime"
	"net/http"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/storage/scratch"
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
	// Two decoders can receive uploads concurrently across all members.
	peerResumeUploadSlots = 2
	// A member can run a Pump and an AntiEntropy subscription concurrently.
	peerResumeStreamsPerMember = 2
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
	capacity    peerStreamCapacity
	consume     peerResumeConsumer
}

type peerResumeRequestKey struct{}

// The request decoder and the sealed scratch image have separate owners.
// A live stream does not hold a decoder slot after the upload half-close.
type peerResumeRequest struct {
	transport      *http.ResponseController
	capacity       *peerStreamCapacity
	releaseDecoder func()
	scratchFiles   int
}

func (s *peerResumeRequest) reserveScratch(bytes uint64) func() {
	// At most the sealed upload and its sparse handoff may coexist.
	if s.scratchFiles == 2 {
		return nil
	}
	release := s.capacity.reserveScratch(bytes)
	if release == nil {
		return nil
	}
	s.scratchFiles++
	return func() {
		s.scratchFiles--
		release()
	}
}

func (s *peerResumeRequest) finishDecode() {
	if s.releaseDecoder != nil {
		s.releaseDecoder()
		s.releaseDecoder = nil
	}
}

// Stream credit covers the HTTP handler and its follower through return.
// Scratch credit can be returned as soon as the exact frontier is no longer needed.
type peerStreamCapacity struct {
	mu               sync.Mutex
	streamsPerMember map[[16]byte]int
	streams          int
	maxStreams       int
	maxPerMember     int
	scratchRemaining uint64
}

func (c *peerStreamCapacity) reserveStream(member [16]byte) func() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.streams == c.maxStreams || c.streamsPerMember[member] == c.maxPerMember {
		return nil
	}
	c.streams++
	c.streamsPerMember[member]++
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.streams--
		if c.streamsPerMember[member]--; c.streamsPerMember[member] == 0 {
			delete(c.streamsPerMember, member)
		}
	}
}

func (c *peerStreamCapacity) reserveScratch(size uint64) func() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if size > c.scratchRemaining {
		return nil
	}
	c.scratchRemaining -= size
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.scratchRemaining += size
	}
}

// The caller must mount this route behind the same signed private workload
// handler as ordinary Subscribe.
func newPeerResumeUploadHandler(config NetConfig, namespace, dir string, receipts bool, fixedMembers int, volume *scratch.VolumeBudget, consume peerResumeConsumer) *peerResumeUploadHandler {
	h := &peerResumeUploadHandler{errorWriter: connect.NewErrorWriter()}
	frameBytes, scratchBytes, ok := peerResumeUploadBounds(config.MaxRecvMsgBytes, namespace, receipts)
	if !ok || dir == "" || consume == nil {
		return h
	}
	h.uploads = make(chan struct{}, peerResumeUploadSlots)
	// Dynamically approved members share the same signed membership ceiling.
	if fixedMembers <= 0 {
		fixedMembers = peerauth.MaxMembers
	}
	maxStreams := peerResumeStreamsPerMember * fixedMembers
	maxScratch := uint64(math.MaxUint64)
	if scratchBytes <= maxScratch/uint64(maxStreams) {
		maxScratch = scratchBytes * uint64(maxStreams)
	}
	h.capacity = peerStreamCapacity{
		streamsPerMember: make(map[[16]byte]int), maxStreams: maxStreams, maxPerMember: peerResumeStreamsPerMember,
		scratchRemaining: maxScratch,
	}
	h.limits = dataruntime.ResumeUploadLimits{
		NamespaceFormat: namespace, ScratchDirectory: dir,
		RequireReceiptEnvelopes: receipts, MaxChunkBytes: frameBytes, MaxScratchBytes: scratchBytes,
		VolumeBudget: volume,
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
	default:
		reject(connect.NewError(connect.CodeResourceExhausted, errors.New("native Resume upload capacity exhausted")))
		return
	}
	credit := &peerResumeRequest{
		transport: transport, capacity: &h.capacity,
		releaseDecoder: func() { <-h.uploads },
	}
	releaseStream := h.capacity.reserveStream(admission.Member().ID)
	if releaseStream == nil {
		credit.finishDecode()
		reject(connect.NewError(connect.CodeResourceExhausted, errors.New("native Resume stream capacity exhausted")))
		return
	}
	defer releaseStream()
	defer credit.finishDecode()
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
	credit.finishDecode()
	defer func() {
		if err := upload.Close(); err != nil {
			resultErr = errors.Join(resultErr, connect.NewError(connect.CodeUnavailable, errors.New("native Resume scratch cleanup failed")))
		}
	}()
	return h.consume(ctx, upload, func(mutation *pb.Mutation) error {
		if mutation == nil {
			stream.ResponseHeader().Set(rpcwire.ReplicationStreamAdmissionHeader, rpcwire.ReplicationStreamAccepted)
			return stream.Send(nil)
		}
		return stream.Send(&pb.SubscribeWithResumeResponse{Mutation: mutation})
	})
}

func (h *peerResumeUploadHandler) advertise() connect.Interceptor {
	unit, _ := snapshotorigin.GraphStorageBytes(1)
	return connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, request connect.AnyRequest) (connect.AnyResponse, error) {
			reply, err := next(ctx, request)
			if err != nil || request.Spec().Procedure != graphv1connect.LanternReplicationServicePeerStatusProcedure {
				return reply, err
			}
			admission, ok := peerauth.AdmissionFromContext(ctx)
			if h.native != nil && ok && admission.Check(ctx) == nil {
				if status, ok := reply.Any().(*pb.PeerStatusResponse); ok {
					status.NativeResume = &pb.NativeResumeLimits{
						MaxFrameBytes: uint32(h.limits.MaxChunkBytes),
						MaxOrigins:    h.limits.MaxScratchBytes / unit,
					}
				}
			}
			return reply, nil
		}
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
