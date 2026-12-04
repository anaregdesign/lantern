package security

import (
	"context"
	"errors"
	"net/http"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/server/internal/protoschema"
	"github.com/anaregdesign/lantern/server/internal/requestbudget"
	"google.golang.org/protobuf/types/known/anypb"
)

// ResponseMaterialization borrows the admitted request's byte reservation.
// Lending this reservation does not grant authority to publish a response.
func (p *CurrentOutput) ResponseMaterialization(ctx context.Context) (func(uint64) error, error) {
	request, err := p.materializationRequest(ctx)
	if err != nil {
		return nil, err
	}
	return func(bytes uint64) error {
		return request.reserveMaterialization(ctx, bytes)
	}, nil
}

// ResponseMaterializationWithWorkspace lends the same admitted request its
// ordinary response reservation and an optional read-scoped workspace.
func (p *CurrentOutput) ResponseMaterializationWithWorkspace(ctx context.Context) (func(uint64) error, requestbudget.ResponseWorkspace, error) {
	request, err := p.materializationRequest(ctx)
	if err != nil {
		return nil, requestbudget.ResponseWorkspace{}, err
	}
	return func(bytes uint64) error {
		return request.reserveMaterialization(ctx, bytes)
	}, requestbudget.ResponseWorkspace{
		Reserve: func(bytes uint64) error { return request.reserveResponseBytes(ctx, bytes, true) },
		Finish:  request.finishWorkspace,
	}, nil
}

func (p *CurrentOutput) materializationRequest(ctx context.Context) (*currentOutputRequest, error) {
	request, err := currentRequest(ctx, p.owner)
	if err != nil || request.owner != p {
		if canceled := ctx.Err(); canceled != nil {
			return nil, canceled
		}
		return nil, connect.NewError(connect.CodeUnavailable, errCurrentOutput)
	}
	return request, nil
}

type currentOutputInterceptor struct{ output *CurrentOutput }

func (i currentOutputInterceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		request, protocol := currentOutputProtocolHeaders(ctx, i.output.owner)
		response, err := next(ctx, req)
		if err == nil && response != nil {
			if _, err = freezeCurrentHeaders(response.Header()); err == nil {
				_, err = freezeCurrentHeaders(response.Trailer())
			}
		}
		if err != nil {
			result := i.output.responseError(ctx, err)
			if isCurrentPublicFailure(ctx) {
				restoreCurrentOutputProtocolHeaders(request, protocol)
			}
			return nil, result
		}
		return response, nil
	}
}
func (i currentOutputInterceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}
func (i currentOutputInterceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		request, protocol := currentOutputProtocolHeaders(ctx, i.output.owner)
		err := next(ctx, currentOutputStream{StreamingHandlerConn: conn})
		if _, metadataErr := freezeCurrentHeaders(conn.ResponseTrailer()); metadataErr != nil {
			err = metadataErr
		}
		if err != nil {
			// An error before the first unit may become a fixed public refusal.
			// After a unit, the old grant remains and the final native check
			// refuses any stale protected terminal status.
			result := i.output.responseError(ctx, err)
			if isCurrentPublicFailure(ctx) {
				clear(conn.ResponseHeader())
				clear(conn.ResponseTrailer())
				restoreCurrentOutputProtocolHeaders(request, protocol)
			}
			return result
		}
		return nil
	}
}

// Connect negotiates these before entering the interceptor. Freeze only its
// transport metadata before application code can stage any output.
func currentOutputProtocolHeaders(ctx context.Context, owner *CurrentAuthority) (*currentOutputRequest, http.Header) {
	protocol := make(http.Header)
	request, _ := currentRequest(ctx, owner)
	if request != nil {
		request.writer.mu.Lock()
		for _, key := range []string{"Content-Type", "Connect-Content-Encoding", "Connect-Accept-Encoding", "Grpc-Encoding", "Grpc-Accept-Encoding"} {
			if values, ok := request.writer.headers[key]; ok {
				protocol[key] = append([]string(nil), values...)
			}
		}
		request.writer.mu.Unlock()
	}
	return request, protocol
}

// Call only after a fixed public failure has cleared protected metadata.
func restoreCurrentOutputProtocolHeaders(request *currentOutputRequest, protocol http.Header) {
	if request != nil {
		request.writer.mu.Lock()
		for key, values := range protocol {
			request.writer.headers[key] = values
		}
		request.writer.mu.Unlock()
	}
}

type currentOutputStream struct{ connect.StreamingHandlerConn }

func (c currentOutputStream) Send(value any) error {
	if _, err := freezeCurrentHeaders(c.ResponseHeader()); err != nil {
		return err
	}
	if _, err := freezeCurrentHeaders(c.ResponseTrailer()); err != nil {
		return err
	}
	return c.StreamingHandlerConn.Send(value)
}

func (p *CurrentOutput) responseError(ctx context.Context, err error) error {
	r, requestErr := currentRequest(ctx, p.owner)
	if requestErr != nil {
		return connect.NewError(connect.CodeUnavailable, errCurrentOutput)
	}
	r.mu.Lock()
	grant, started := r.grant, r.started
	r.mu.Unlock()
	_, authErr := r.authorize(ctx, grant)
	var failure *connect.Error
	if !errors.As(err, &failure) {
		failure = connect.NewError(connect.CodeOf(err), errors.New("public RPC request rejected"))
	}
	if authErr != nil {
		if !started {
			bindCurrentFailure(r.writer)
		}
		return connect.NewError(failure.Code(), errors.New("public RPC request rejected"))
	}
	if len(failure.Message()) > 4096 || len(failure.Details()) > 8 {
		return currentEncodingLimit()
	}
	metadata, metadataErr := freezeCurrentHeaders(failure.Meta())
	if metadataErr != nil {
		return currentEncodingLimit()
	}
	result := connect.NewError(failure.Code(), errors.New(failure.Message()))
	for key, values := range metadata {
		result.Meta()[key] = values
	}
	for _, detail := range failure.Details() {
		// The only public service detail producers use boundedErrorDetail,
		// which checks proto.Size before Connect's initial Any allocation.
		// Freeze a new Any to detach Connect's optional mutable pbInner.
		if detail == nil || len(detail.Type()) > 256 {
			return currentEncodingLimit()
		}
		raw := detail.Bytes()
		if len(raw) > 4096 {
			return currentEncodingLimit()
		}
		frozen, e := connect.NewErrorDetail(&anypb.Any{TypeUrl: "type.googleapis.com/" + detail.Type(), Value: raw})
		if e != nil {
			return currentEncodingLimit()
		}
		result.AddDetail(frozen)
	}
	return result
}

func isCurrentPublicFailure(ctx context.Context) bool {
	r, _ := ctx.Value(currentOutputRequestKey{}).(*currentOutputRequest)
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.grant.kind == "public-failure"
}

// BindCurrentFailure is for the fixed, content-free HTTP/RPC boundary error
// schemas only. It clears staged protected metadata (notably cookie issuance).
// OFF writers have no current output wrapper. Once a unit started, no replacement
// permit is possible; the stream must finish under its original grant or abort.
func BindCurrentFailure(w http.ResponseWriter) {
	for depth := 0; depth < 16; depth++ {
		if owned, ok := w.(*currentOutputWriter); ok {
			bindCurrentFailure(owned)
			return
		}
		unwrapper, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return
		}
		w = unwrapper.Unwrap()
	}
}
func bindCurrentFailure(w *currentOutputWriter) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	r := w.request
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.started {
		return
	}
	clear(w.headers)
	r.grant = currentOutputGrant{kind: "public-failure", resource: s2cHash("public-fixed-failure", CurrentGenericFailure)}
}

func currentEncodingLimit() error {
	return connect.NewError(connect.CodeResourceExhausted, protoschema.ErrResponseEncodingLimit)
}
