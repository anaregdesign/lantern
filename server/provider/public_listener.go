package provider

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"

	"connectrpc.com/connect"
	"connectrpc.com/grpchealth"
	"connectrpc.com/grpcreflect"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/operationalpolicy"
	"github.com/anaregdesign/lantern/server/internal/security"
	"github.com/anaregdesign/lantern/server/internal/streamcancel"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

// NewPublicLanternListener is the production public composition. Complete peer
// replication and private policy renewal are never registered on this mux.
func NewPublicLanternListener(lis net.Listener, netCfg NetConfig, tlsCfg TLSConfig, obs ObservabilityConfig, cors CORSConfig, svc *dataruntime.Executor, runtime *SecurityRuntime, changes ChangeConfig, val *ValidationInterceptor, rl *RateLimitInterceptor, logInt *LoggingInterceptor, met *PrometheusInterceptor, slow *SlowRPCInterceptor, hc *HealthChecker, logger *slog.Logger, certified publicSecurityCertified, recovery *rateRecoveryRuntime) (*LanternListener, error) {
	if runtime == nil || certified.runtime != runtime || certified.primary != svc {
		return nil, errors.New("public listener requires security certification")
	}
	if slow == nil || certified.slowRPC != slow {
		return nil, errors.New("public listener requires the exact certified slow RPC owner")
	}
	if certified.rate != rl || certified.recovery != recovery || !recovery.bound(runtime, rl) {
		return nil, errRateRecoveryBinding
	}
	if val == nil || certified.validator != val || certified.request == nil || certified.request.executor != svc || certified.request.validator != val || certified.request.AvailableOperationalPolicy(operationalpolicy.GroupRequest, operationalpolicy.Version) != nil {
		return nil, errors.New("public listener requires the exact certified request owner and validator")
	}
	if !certified.capacity.OwnsInstallation(runtime.data, svc) {
		return nil, errors.New("public listener requires the exact certified graph policy owner")
	}
	if !certified.search.validFor(runtime.managedOperational, svc) {
		return nil, errors.New("public listener requires the exact certified Search engine")
	}
	listener, err := newLanternListenerTransport(lis, netCfg, tlsCfg, logger)
	if err != nil {
		return nil, err
	}
	var ingress *publicDataAdmission
	if runtime.current != nil {
		runtime.output, err = runtime.current.ConfigurePublicOutput(listener.server, security.CurrentOutputLimits{ReadBytes: netCfg.MaxRecvMsgBytes, SendBytes: netCfg.MaxSendMsgBytes, ConcurrentStreams: netCfg.MaxConcurrentStreams})
		if err != nil {
			return nil, err
		}
	} else {
		ingress = newPublicDataAdmission(netCfg.MaxRecvMsgBytes)
	}
	var authentication connect.Interceptor
	if runtime.mode == "oidc" {
		authentication = runtime.PublicAuthenticationInterceptor()
	}
	publicOptions := authenticatedHandlerOptions(netCfg, val, nil, authentication, logInt, met, slow, logger)
	browserOptions := authenticatedHandlerOptions(netCfg, val, nil, nil, logInt, met, slow, logger)
	mux := http.NewServeMux()
	path, handler, err := runtime.dataHTTPHandler(svc, ingress, false, publicOptions...)
	if err != nil {
		return nil, err
	}
	mux.Handle(path, handler)
	path, handler, err = runtime.dataHTTPHandler(svc, ingress, true, browserOptions...)
	if err != nil {
		return nil, err
	}
	mux.Handle(path, handler)
	mux.Handle(runtime.PublicControlHTTPHandler(publicOptions...))
	mux.Handle(runtime.NativeAuthHTTPHandler(publicOptions...))
	mux.Handle(runtime.BrowserControlHTTPHandler(browserOptions...))
	mux.Handle("/auth/", runtime.AuthHTTPHandler())
	if changes.Enabled {
		path, handler, err = runtime.changeHTTPHandler(svc, changes.Options, ingress, false, browserOptions...)
		if err != nil {
			return nil, err
		}
		mux.Handle(path, handler)
		path, handler, err = runtime.changeHTTPHandler(svc, changes.Options, ingress, true, browserOptions...)
		if err != nil {
			return nil, err
		}
		mux.Handle(path, handler)
	}
	mux.Handle(runtime.publicRPCHandler("/grpc.health.v1.Health/", func(_ string, options ...connect.HandlerOption) (string, http.Handler) {
		return grpchealth.NewHandler(publicHealthChecker{hc.Inner(), runtime}, options...)
	}, browserOptions...))
	if obs.EnableReflection {
		names := []string{graphv1connect.LanternServiceName, graphv1connect.LanternSecurityServiceName, graphv1connect.LanternNativeAuthServiceName, grpchealth.HealthV1ServiceName}
		if changes.Enabled {
			names = append(names, graphv1connect.LanternChangeServiceName)
		}
		reflector := grpcreflect.NewStaticReflector(names...)
		path, handler := runtime.publicRPCHandler("/grpc.reflection.v1.ServerReflection/", func(_ string, options ...connect.HandlerOption) (string, http.Handler) {
			return grpcreflect.NewHandlerV1(reflector, options...)
		}, browserOptions...)
		mux.Handle(path, runtime.requireGlobalHTTP(security.SchemaRead, handler))
		path, handler = runtime.publicRPCHandler("/grpc.reflection.v1alpha.ServerReflection/", func(_ string, options ...connect.HandlerOption) (string, http.Handler) {
			return grpcreflect.NewHandlerV1Alpha(reflector, options...)
		}, browserOptions...)
		mux.Handle(path, runtime.requireGlobalHTTP(security.SchemaRead, handler))
	}
	listener.server.Handler = otelhttp.NewHandler(runtime.publicOutputMetadata(runtime.publicIngressHandler(CORSMiddleware(cors)(publicRateLimitWithRecovery(mux, rl, recovery)))), "lantern", otelhttp.WithSpanNameFormatter(func(_ string, req *http.Request) string { return req.URL.Path }))
	if runtime.output != nil {
		listener.server.Handler = runtime.output.Wrap(listener.server.Handler)
	}
	if runtime.data.GraphStore() != nil {
		// Keep the deadline installed through the current-output owner's
		// final write, which can happen after the RPC handler returns.
		listener.server.Handler = ownPublicBackupRequest(listener.server.Handler, runtime.data, netCfg.BackupSnapshotMaxLifetime)
	}
	listener.publicRuntime, listener.publicData = runtime, ingress
	return listener, nil
}

func ownPublicBackupRequest(next http.Handler, runtime *dataruntime.ServingRuntime, lifetime time.Duration) http.Handler {
	const procedure = graphv1connect.LanternServiceBackupSnapshotProcedure
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		path := req.URL.Path
		if req.Method != http.MethodPost || (path != procedure && path != "/browser"+procedure) {
			next.ServeHTTP(w, req)
			return
		}
		ctx, finish := runtime.OwnStoredBackupRequest(req.Context())
		defer finish()
		if lifetime <= 0 {
			next.ServeHTTP(w, req.WithContext(ctx))
			return
		}
		wallDeadline := time.Now().Add(lifetime)
		// Stop the read cut early enough for terminal output to use the
		// remaining transport time. An earlier request deadline still wins.
		readDeadline := wallDeadline.Add(-min(100*time.Millisecond, lifetime/4))
		if earlier, ok := req.Context().Deadline(); ok && earlier.Before(wallDeadline) {
			wallDeadline = earlier
		}
		controller := http.NewResponseController(w)
		if err := controller.SetWriteDeadline(wallDeadline); err != nil {
			panic(http.ErrAbortHandler)
		}
		// net/http still flushes terminal trailers after ServeHTTP returns.
		// It clears the HTTP/1 connection deadline after completing the
		// response and stops the HTTP/2 timer when this stream closes.
		ctx, cancel := context.WithDeadline(ctx, wallDeadline)
		defer cancel()
		// Connect and gRPC parse their request deadlines inside the handler.
		// Pass the real writer capability down without parsing their headers here.
		ctx = streamcancel.WithWriteDeadline(ctx, readDeadline, wallDeadline, controller.SetWriteDeadline)
		next.ServeHTTP(w, req.WithContext(ctx))
	})
}
