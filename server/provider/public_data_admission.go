package provider

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"

	"connectrpc.com/connect"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/internal/protoschema"
	"github.com/anaregdesign/lantern/server/internal/requestbudget"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

const (
	publicDataMessageBytes = 64 << 20
	publicDataPoolBytes    = uint64(2 << 30)
	// Reserve the same per-message encoder and compression allowance as
	// current output, using this request's raw encoding bound.
	publicDataEncodingMultiplier = 10
	publicDataEncodingScratch    = 1 << 20
)

// publicDataAdmission owns OFF Data and WatchChanges byte reservations.
// Browser and API requests share one pool with the independently owned Watch queue.
type publicDataAdmission struct {
	mu               sync.Mutex
	active           uint64
	bytes            uint64
	capacityRefusals uint64
	maxBytes         uint64
	decodeCharge     uint64
	readBytes        int
}

func (a *publicDataAdmission) sample() (active, bytes, refusals uint64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.active, a.bytes, a.capacityRefusals
}

func (a *publicDataAdmission) noteCapacityRefusalLocked(ctx context.Context) {
	if ctx.Err() == nil {
		a.capacityRefusals++
	}
}

func newPublicDataAdmission(configuredRead int) *publicDataAdmission {
	read := publicDataMessageBytes
	if configuredRead > 0 {
		read = min(read, configuredRead)
	}
	charge := publicDataDecodeCharge(read)
	protoschema.PrepareRequestDecoder()
	return &publicDataAdmission{
		maxBytes:     publicDataPoolBytes,
		decodeCharge: charge,
		readBytes:    read,
	}
}

func publicDataDecodeCharge(read int) uint64 {
	// Connect separately holds compressed and uncompressed buffers, including
	// the read buffer's old backing array during growth.
	return 4*uint64(read) + protoschema.RequestDecodeCharge(read)
}

func (a *publicDataAdmission) handler(svc graphv1connect.LanternServiceHandler, options ...connect.HandlerOption) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		request, read := a.reserveRequest(req)
		if request == nil {
			refusePublicDataBody(w, req)
			publicRPCError(w, req, connect.CodeResourceExhausted)
			return
		}
		defer request.release()
		if read == 0 {
			bound, cancel, err := publicDataCaptureContext(req, request.inputFraming)
			if cancel != nil {
				defer cancel()
			}
			if err == nil {
				req = req.WithContext(bound)
				request.request = req
				read, err = request.captureInput(w)
			}
			if err != nil {
				refusePublicDataBody(w, req)
				publicRPCError(w, req, connect.CodeOf(err))
				return
			}
		}
		owned := make([]connect.HandlerOption, 0, len(options)+5)
		owned = append(owned, connect.WithInterceptors(publicDataResponseInterceptor{request: request, marshalGuard: true}))
		owned = append(owned, options...)
		owned = append(owned, rpcwire.BoundedRequestOptionsForInput(a.readBytes, read, request.beforeMarshal)...)
		// Connect's codecs and buffer pools belong to this HTTP request's
		// handler, as does the reservation they borrow.
		if usesStoredReadMaterialization(req.URL.Path) {
			req = req.WithContext(requestbudget.WithResponseWorkspace(req.Context(), request.reserveMaterialization, requestbudget.ResponseWorkspace{
				Reserve: request.reserveWorkspace,
				Finish:  request.finishWorkspace,
			}))
		}
		newDataRPCHandler(req.URL.Path, svc, owned...).ServeHTTP(w, req)
	})
}

type publicDataRequest struct {
	admission *publicDataAdmission
	request   *http.Request
	response  protoreflect.MessageDescriptor
	input     uint64

	inputFraming int

	// The admission mutex protects both the aggregate and this owner's
	// encoding high-water and one pending handoff to the codec.
	encodingCharge  uint64
	materialization requestbudget.MaterializationBudget
	approved        proto.Message
	approvedBinary  bool
	released        bool
}

func (r *publicDataRequest) noteCapacityRefusalLocked(ctx context.Context) {
	if !r.released {
		r.admission.noteCapacityRefusalLocked(ctx)
	}
}

func (a *publicDataAdmission) reserveRequest(req *http.Request) (*publicDataRequest, int) {
	name, _ := strings.CutPrefix(req.URL.Path, "/"+graphv1connect.LanternServiceName+"/")
	method := pb.File_graph_v1_graph_proto.Services().ByName("LanternService").Methods().ByName(protoreflect.Name(name))
	read := a.readBytes
	initial := read
	var framing int
	if uncompressedPublicDataInput(req) {
		if req.ContentLength >= 0 {
			read = max(1, int(min(int64(a.readBytes), req.ContentLength)))
			initial = read
		} else if method != nil && !method.IsStreamingClient() && !method.IsStreamingServer() && req.Body != nil {
			if overhead, ok := publicUnaryInputFraming(req); ok {
				read, initial, framing = 0, 1, overhead
			}
		}
	}
	request := a.reserve(req, a.inputCharge(initial), 0)
	if request == nil {
		return nil, 0
	}
	request.inputFraming = framing
	if method != nil {
		request.response = method.Output()
	}
	return request, read
}

func (a *publicDataAdmission) reserve(req *http.Request, input, encoding uint64) *publicDataRequest {
	a.mu.Lock()
	defer a.mu.Unlock()
	if input+encoding > a.maxBytes-a.bytes {
		a.noteCapacityRefusalLocked(req.Context())
		return nil
	}
	a.active++
	a.bytes += input + encoding
	return &publicDataRequest{admission: a, request: req, input: input, encodingCharge: encoding}
}

func (r *publicDataRequest) release() {
	a := r.admission
	a.mu.Lock()
	defer a.mu.Unlock()
	a.active--
	a.bytes -= r.input + r.encodingCharge + r.materialization.Bytes()
	r.approved = nil
	r.released = true
}

func (r *publicDataRequest) reserveMaterialization(bytes uint64) error {
	return r.reserveResponseBytes(bytes, false)
}

func (r *publicDataRequest) reserveWorkspace(bytes uint64) error {
	return r.reserveResponseBytes(bytes, true)
}

func (r *publicDataRequest) reserveResponseBytes(bytes uint64, workspace bool) error {
	if err := r.request.Context().Err(); err != nil {
		return rpcwire.ContextError(err)
	}
	a := r.admission
	a.mu.Lock()
	defer a.mu.Unlock()
	if !r.released {
		if growth, ok := r.materialization.Reserve(bytes, a.maxBytes-a.bytes, workspace); ok {
			a.bytes += growth
			return nil
		}
		a.noteCapacityRefusalLocked(r.request.Context())
	}
	return connect.NewError(connect.CodeResourceExhausted, errors.New("public Data response materialization capacity is saturated"))
}

func (r *publicDataRequest) finishWorkspace(retained uint64) error {
	a := r.admission
	a.mu.Lock()
	defer a.mu.Unlock()
	if r.released {
		return nil
	}
	refund, ok := r.materialization.Finish(retained)
	if !ok {
		return connect.NewError(connect.CodeInternal, errors.New("retained response bytes were not reserved"))
	}
	a.bytes -= refund
	return nil
}

func (r *publicDataRequest) reserveEncoding(ctx context.Context, m proto.Message, binary, handoff bool) error {
	if err := ctx.Err(); err != nil {
		return rpcwire.ContextError(err)
	}
	a := r.admission
	a.mu.Lock()
	available := a.maxBytes - a.bytes + r.encodingCharge
	if r.released || available < publicDataEncodingScratch {
		r.noteCapacityRefusalLocked(ctx)
		a.mu.Unlock()
		return publicDataEncodingRefusal()
	}
	a.mu.Unlock()
	maxRaw := int((available - publicDataEncodingScratch) / publicDataEncodingMultiplier)
	var raw int
	if binary {
		raw = proto.Size(m)
		if raw > maxRaw {
			return r.refuseEncodingQuote(ctx)
		}
	} else {
		var err error
		raw, err = protoschema.ProtoJSONSizeBound(m.ProtoReflect(), maxRaw)
		if err == protoschema.ErrResponseEncodingLimit {
			return r.refuseEncodingQuote(ctx)
		}
		if err != nil {
			return publicDataEncodingRefusal()
		}
	}
	if err := ctx.Err(); err != nil {
		return rpcwire.ContextError(err)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	charge := publicDataEncodingScratch + publicDataEncodingMultiplier*uint64(raw)
	growth := max(charge, r.encodingCharge) - r.encodingCharge
	if r.released || growth > a.maxBytes-a.bytes {
		r.noteCapacityRefusalLocked(ctx)
		return publicDataEncodingRefusal()
	}
	a.bytes += growth
	r.encodingCharge += growth
	if handoff {
		r.approved, r.approvedBinary = m, binary
	}
	return nil
}

func (r *publicDataRequest) refuseEncodingQuote(ctx context.Context) error {
	a := r.admission
	a.mu.Lock()
	defer a.mu.Unlock()
	r.noteCapacityRefusalLocked(ctx)
	return publicDataEncodingRefusal()
}

func (r *publicDataRequest) beforeMarshal(m proto.Message, binary bool) error {
	// Connect also calls the registered binary codec for gRPC error
	// details. Only the selected Data procedure's output carries a
	// response encoding reservation.
	if m.ProtoReflect().Descriptor() != r.response {
		return nil
	}
	a := r.admission
	a.mu.Lock()
	// Generated Data response messages are pointers. Connect passes that
	// same message synchronously from the interceptor to the chosen codec.
	approved := r.approved == m && r.approvedBinary == binary && !r.released
	r.approved = nil
	a.mu.Unlock()
	if approved {
		return rpcwire.ContextError(r.request.Context().Err())
	}
	return r.reserveEncoding(r.request.Context(), m, binary, false)
}

func publicDataEncodingRefusal() error {
	return connect.NewError(connect.CodeResourceExhausted, errors.New("public Data response encoding capacity is saturated"))
}

// Connect has validated and canonicalized the request Content-Type by the
// time an interceptor runs. GET uses the already validated encoding query.
func (r *publicDataRequest) binaryResponse(header http.Header) bool {
	if r.request.Method == http.MethodGet {
		name := r.request.URL.Query().Get("encoding")
		return name != "json" && name != "json; charset=utf-8"
	}
	base, _, _ := strings.Cut(header.Get("Content-Type"), ";")
	switch base {
	case "application/json", "application/connect+json", "application/grpc+json", "application/grpc-web+json":
		return false
	default:
		return true
	}
}

type publicDataResponseInterceptor struct {
	request      *publicDataRequest
	marshalGuard bool
}

func (i publicDataResponseInterceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		response, err := next(ctx, req)
		if err != nil || response == nil {
			return response, err
		}
		if message, ok := response.Any().(proto.Message); ok {
			if err := i.request.reserveEncoding(ctx, message, i.request.binaryResponse(req.Header()), i.marshalGuard); err != nil {
				return nil, err
			}
		}
		return response, nil
	}
}

func (i publicDataResponseInterceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

func (i publicDataResponseInterceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		return next(ctx, publicDataResponseStream{
			StreamingHandlerConn: conn, request: i.request, ctx: ctx, binary: i.request.binaryResponse(conn.RequestHeader()), marshalGuard: i.marshalGuard,
		})
	}
}

type publicDataResponseStream struct {
	connect.StreamingHandlerConn
	request      *publicDataRequest
	ctx          context.Context
	binary       bool
	marshalGuard bool
}

func (s publicDataResponseStream) Send(value any) error {
	if message, ok := value.(proto.Message); ok {
		if err := s.request.reserveEncoding(s.ctx, message, s.binary, s.marshalGuard); err != nil {
			return err
		}
	}
	return s.StreamingHandlerConn.Send(value)
}
