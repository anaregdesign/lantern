package provider

import (
	"context"
	"net/http"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
	"github.com/anaregdesign/lantern/server/service"
)

const (
	watchChangesReadBytes = 16 << 10
	watchChangesSendBytes = 1 << 20
)

// PublicChangeHTTPHandler mounts only the scoped public change protocol. It
// never mounts a peer handler or treats a user Role as workload authority.
func (r *SecurityRuntime) PublicChangeHTTPHandler(svc *dataruntime.Executor, config dataruntime.ChangeServiceOptions, options ...connect.HandlerOption) (string, http.Handler, error) {
	return r.changeHTTPHandler(svc, config, nil, false, options...)
}

func (r *SecurityRuntime) BrowserChangeHTTPHandler(svc *dataruntime.Executor, config dataruntime.ChangeServiceOptions, options ...connect.HandlerOption) (string, http.Handler, error) {
	return r.changeHTTPHandler(svc, config, nil, true, options...)
}

func (r *SecurityRuntime) changeHTTPHandler(svc *dataruntime.Executor, config dataruntime.ChangeServiceOptions, ingress *publicDataAdmission, browser bool, options ...connect.HandlerOption) (string, http.Handler, error) {
	if err := r.protectDataService(svc); err != nil {
		return "", nil, err
	}
	config.Now = r.now
	changes, err := service.NewChangeConnectHandler(svc, config)
	if err != nil {
		return "", nil, err
	}
	const servicePath = "/" + graphv1connect.LanternChangeServiceName + "/"
	options = append(options, rpcwire.StrictJSONHandlerOption(), connect.WithReadMaxBytes(watchChangesReadBytes), connect.WithSendMaxBytes(watchChangesSendBytes))
	path, handler := r.publicRPCHandler(servicePath, func(procedure string, options ...connect.HandlerOption) (string, http.Handler) {
		if r.mode == "off" {
			if ingress == nil {
				ingress = newPublicDataAdmission(watchChangesReadBytes)
			}
			return servicePath, ingress.watchChangesHandler(changes, options...)
		}
		if r.output != nil && procedure == graphv1connect.LanternChangeServiceWatchChangesProcedure {
			options = append(options, rpcwire.ResponseMaterializationOption(r.output.ResponseMaterialization))
		}
		return graphv1connect.NewLanternChangeServiceHandler(changes, options...)
	}, options...)
	if browser {
		bounded := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) { r.serveBoundedChanges(w, req, handler) })
		return "/browser" + path, r.BrowserRPCHandler(path, bounded), nil
	}
	return path, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ctx, err := r.AuthenticateBearer(req.Context(), req.Header)
		if err != nil {
			publicRPCError(w, req, connect.CodeOf(err))
			return
		}
		r.serveBoundedChanges(w, req.WithContext(ctx), handler)
	}), nil
}

func (a *publicDataAdmission) watchChangesHandler(svc graphv1connect.LanternChangeServiceHandler, options ...connect.HandlerOption) http.Handler {
	_, unmatched := graphv1connect.NewLanternChangeServiceHandler(svc, options...)
	// The request contains only scalar fields, with string, bytes and unknown
	// field storage bounded by the input. Connect can decode a second envelope
	// to check cardinality, so reserve both decoder workspaces before reading.
	input := 2 * publicDataDecodeCharge(watchChangesReadBytes)
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost || req.URL.Path != graphv1connect.LanternChangeServiceWatchChangesProcedure {
			unmatched.ServeHTTP(w, req)
			return
		}
		request := a.reserve(req, input, publicDataEncodingScratch)
		if request == nil {
			if req.ProtoMajor == 1 {
				w.Header().Set("Connection", "close")
			}
			_ = http.NewResponseController(w).SetReadDeadline(time.Now())
			publicRPCError(w, req, connect.CodeResourceExhausted)
			return
		}
		defer request.release()
		req = req.WithContext(rpcwire.WithResponseMaterialization(req.Context(), request.reserveMaterialization))
		// The request owns the fresh Connect buffer pools. Its Send interceptor
		// reserves actual uncompressed encoding before the existing codecs run.
		owned := make([]connect.HandlerOption, 0, len(options)+1)
		owned = append(owned, connect.WithInterceptors(publicDataResponseInterceptor{request: request}))
		owned = append(owned, options...)
		_, handler := graphv1connect.NewLanternChangeServiceHandler(svc, owned...)
		handler.ServeHTTP(w, req)
	})
}

func (r *SecurityRuntime) serveBoundedChanges(w http.ResponseWriter, req *http.Request, handler http.Handler) {
	if r.mode == "oidc" {
		if r.current == nil {
			publicRPCError(w, req, connect.CodeUnavailable)
			return
		}
		// Each immutable unit has its own final authority check. An already
		// authorized unit may complete late under the existing output contract.
		handler.ServeHTTP(w, req)
		return
	}
	wallStarted := time.Now()
	lifetime := 28 * time.Second
	if lifetime <= 0 {
		publicRPCError(w, req, connect.CodeUnavailable)
		return
	}
	controller := http.NewResponseController(w)
	hardDeadline := wallStarted.Add(lifetime)
	if err := controller.SetWriteDeadline(hardDeadline); err != nil {
		publicRPCError(w, req, connect.CodeUnavailable)
		return
	}
	// net/http flushes terminal trailers after ServeHTTP returns and clears
	// the deadline when it completes the HTTP/1 response or HTTP/2 stream.
	// Leave terminal-status delivery inside the existing authority window.
	// If the context and transport expire together, HTTP/2 may reset a healthy
	// stream before Connect sends its DeadlineExceeded trailer. Blocked writes
	// still stop at the original hard deadline; this never extends admission.
	terminalBudget := min(100*time.Millisecond, lifetime/4)
	ctx, cancel := context.WithDeadline(req.Context(), hardDeadline.Add(-terminalBudget))
	defer cancel()
	// Connect's cardinality check can still be reading a partial request
	// or waiting for EOF. The handler context alone cannot interrupt it.
	readDeadline, _ := ctx.Deadline()
	if err := controller.SetReadDeadline(readDeadline); err != nil {
		if req.ProtoMajor == 1 {
			w.Header().Set("Connection", "close")
		}
		publicRPCError(w, req, connect.CodeUnavailable)
		return
	}
	handler.ServeHTTP(w, req.WithContext(ctx))
}
