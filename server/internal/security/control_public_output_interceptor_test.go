package security

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/requestbudget"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
)

func testCurrentOutputOptions(limits CurrentOutputLimits, guard connect.HandlerOption, options ...connect.HandlerOption) []connect.HandlerOption {
	result := []connect.HandlerOption{guard}
	result = append(result, options...)
	return append(result, rpcwire.BoundedMessageOptions(limits.ReadBytes, limits.SendBytes, nil)...)
}

// Actual TLS/HTTP/Connect codecs and compression, with qualified time and
// credential facts from the existing test owner. This is output-seam evidence,
// not the separate production-constructor/native-time public acceptance.
func TestCurrentPublicOutputTLSProtocolMatrix(t *testing.T) {
	o, p, server, _ := currentPublicOutputFixture(t)
	const unaryPath = "/graph.v1.LanternSecurityService/GetCurrentPrincipal"
	const streamPath = "/graph.v1.LanternChangeService/WatchChanges"
	var events atomic.Uint64
	o.origin.outputHooks.Store(&authorityOutputHooks{record: func(authorityCurrentTime, uint64) { events.Add(1) }})
	bind := func(ctx context.Context) (context.Context, error) {
		ctx, a, err := o.WithRequestCredential(ctx, authorityFakeCredentialProducer{})
		if err != nil {
			return ctx, err
		}
		return ctx, a.BindCurrentSelfOutput(ctx)
	}
	mux := http.NewServeMux()
	mux.Handle(unaryPath, p.Handler(func(_ string, limits CurrentOutputLimits, guard connect.HandlerOption) http.Handler {
		return connect.NewUnaryHandler(unaryPath, func(ctx context.Context, _ *connect.Request[pb.GetCurrentPrincipalRequest]) (*connect.Response[pb.GetCurrentPrincipalResponse], error) {
			if _, err := bind(ctx); err != nil {
				return nil, connect.NewError(connect.CodeUnavailable, err)
			}
			response := connect.NewResponse(&pb.GetCurrentPrincipalResponse{Identity: &pb.SecurityIdentity{Issuer: "https://idp.example", Subject: strings.Repeat("compressible", 4096)}})
			response.Header().Set("X-Current-Header", "initial")
			response.Trailer().Set("X-Current-Trailer", "terminal")
			return response, nil
		}, testCurrentOutputOptions(limits, guard, connect.WithCompressMinBytes(1))...)
	}))
	mux.Handle(streamPath, p.Handler(func(_ string, limits CurrentOutputLimits, guard connect.HandlerOption) http.Handler {
		return connect.NewServerStreamHandler(streamPath, func(ctx context.Context, _ *connect.Request[pb.WatchChangesRequest], stream *connect.ServerStream[pb.WatchChangesResponse]) error {
			if _, err := bind(ctx); err != nil {
				return connect.NewError(connect.CodeUnavailable, err)
			}
			stream.ResponseHeader().Set("X-Current-Header", "initial")
			if err := stream.Send(&pb.WatchChangesResponse{}); err != nil {
				return err
			}
			stream.ResponseTrailer().Set("X-Current-Trailer", "terminal")
			return nil
		}, testCurrentOutputOptions(limits, guard, connect.WithCompressMinBytes(1))...)
	}))
	mux.HandleFunc("/auth/return", func(w http.ResponseWriter, r *http.Request) {
		if _, err := bind(r.Context()); err != nil {
			t.Error(err)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "__Host-current-output", Value: "bounded-cookie", Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})
	server.Config.Handler = p.Wrap(mux)
	server.StartTLS()
	for _, h2 := range []bool{false, true} {
		transport := server.Client().Transport.(*http.Transport).Clone()
		if !h2 {
			transport.ForceAttemptHTTP2 = false
			transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
			transport.TLSClientConfig.NextProtos = []string{"http/1.1"}
		}
		t.Cleanup(transport.CloseIdleConnections)
		client := &http.Client{Transport: transport, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		redirect, err := client.Get(server.URL + "/auth/return")
		if err != nil {
			t.Fatal("TLS browser GET", err)
		}
		_ = redirect.Body.Close()
		if redirect.StatusCode != http.StatusSeeOther || redirect.Header.Get("Location") != "/" || len(redirect.Cookies()) != 1 || !redirect.Cookies()[0].Secure || redirect.Cookies()[0].Value != "bounded-cookie" {
			t.Fatal("immutable browser redirect/cookie metadata")
		}
		for _, protocol := range []string{"connect-proto", "connect-json", "grpc", "grpc-web"} {
			if !h2 && protocol == "grpc" {
				continue
			}
			name := "http1/" + protocol
			if h2 {
				name = "http2/" + protocol
			}
			t.Run(name, func(t *testing.T) {
				options := []connect.ClientOption{connect.WithSendCompression("gzip"), connect.WithCompressMinBytes(1)}
				switch protocol {
				case "connect-json":
					options = append(options, connect.WithProtoJSON())
				case "grpc":
					options = append(options, connect.WithGRPC())
				case "grpc-web":
					options = append(options, connect.WithGRPCWeb())
				}
				unary := connect.NewClient[pb.GetCurrentPrincipalRequest, pb.GetCurrentPrincipalResponse](client, server.URL+unaryPath, options...)
				response, err := unary.CallUnary(context.Background(), connect.NewRequest(&pb.GetCurrentPrincipalRequest{}))
				if err != nil {
					t.Fatal(err)
				}
				if len(response.Msg.GetIdentity().GetSubject()) != 4096*len("compressible") || response.Header().Get("X-Current-Header") != "initial" || response.Trailer().Get("X-Current-Trailer") != "terminal" {
					t.Fatal("unary bytes/header/trailer changed")
				}
				streamClient := connect.NewClient[pb.WatchChangesRequest, pb.WatchChangesResponse](client, server.URL+streamPath, options...)
				stream, err := streamClient.CallServerStream(context.Background(), connect.NewRequest(&pb.WatchChangesRequest{}))
				if err != nil {
					t.Fatal(err)
				}
				defer func(closeOwned func() error) {
					if err := closeOwned(); err != nil {
						t.Errorf("close owned stream.Close: %v", err)
					}
				}(stream.Close)
				if !stream.Receive() || stream.Receive() || stream.Err() != nil || stream.ResponseTrailer().Get("X-Current-Trailer") != "terminal" {
					t.Fatal("stream/trailer failure", stream.Err())
				}
			})
		}
	}
	if events.Load() < 14 {
		t.Fatal("public writes bypassed native final events")
	}
}

func TestCurrentPublicOutputUnaryRefusalKeepsProtocolOnly(t *testing.T) {
	o, p, server, _ := currentPublicOutputFixture(t)
	const path = "/graph.v1.LanternSecurityService/GetCurrentPrincipal"
	var entered atomic.Uint64
	server.Config.Handler = p.Wrap(p.Handler(func(_ string, limits CurrentOutputLimits, guard connect.HandlerOption) http.Handler {
		return connect.NewUnaryHandler(path, func(ctx context.Context, _ *connect.Request[pb.GetCurrentPrincipalRequest]) (*connect.Response[pb.GetCurrentPrincipalResponse], error) {
			request, err := currentRequest(ctx, o)
			if err != nil {
				return nil, err
			}
			entered.Add(1)
			// Stage application metadata after negotiation. A fixed refusal must
			// restore the earlier transport type, never this protected replacement.
			request.writer.Header().Set("Content-Type", "protected-type")
			request.writer.Header().Set("Set-Cookie", "protected-cookie")
			request.writer.Header().Set("X-Protected-Header", "protected-header")
			request.writer.Header().Set(http.TrailerPrefix+"X-Protected-Trailer", "protected-trailer")
			failure := connect.NewError(connect.CodePermissionDenied, errors.New("protected-message"))
			failure.Meta().Set("X-Protected-Error", "protected-error")
			failure.Meta().Set("Set-Cookie", "protected-error-cookie")
			detail, err := connect.NewErrorDetail(&pb.SecurityIdentity{Subject: "protected-detail"})
			if err != nil {
				return nil, err
			}
			failure.AddDetail(detail)
			return nil, failure
		}, testCurrentOutputOptions(limits, guard, connect.WithCompressMinBytes(1))...)
	}))
	server.StartTLS()
	for _, h2 := range []bool{false, true} {
		transport := server.Client().Transport.(*http.Transport).Clone()
		if !h2 {
			transport.ForceAttemptHTTP2 = false
			transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
			transport.TLSClientConfig.NextProtos = []string{"http/1.1"}
		}
		t.Cleanup(transport.CloseIdleConnections)
		for _, protocol := range []string{"connect-proto", "connect-json", "grpc", "grpc-json", "grpc-web", "grpc-web-json"} {
			if !h2 && (protocol == "grpc" || protocol == "grpc-json") {
				continue
			}
			name := "http1/" + protocol
			if h2 {
				name = "http2/" + protocol
			}
			t.Run(name, func(t *testing.T) {
				options := []connect.ClientOption{connect.WithSendCompression("gzip"), connect.WithCompressMinBytes(1)}
				contentType := "application/json" // Unary Connect errors use JSON for either request codec.
				switch protocol {
				case "connect-json":
					options = append(options, connect.WithProtoJSON())
				case "grpc":
					options = append(options, connect.WithGRPC())
					contentType = "application/grpc"
				case "grpc-json":
					options = append(options, connect.WithGRPC(), connect.WithProtoJSON())
					contentType = "application/grpc+json"
				case "grpc-web":
					options = append(options, connect.WithGRPCWeb())
					contentType = "application/grpc-web+proto"
				case "grpc-web-json":
					options = append(options, connect.WithGRPCWeb(), connect.WithProtoJSON())
					contentType = "application/grpc-web+json"
				}
				var received *http.Response
				httpClient := &http.Client{Timeout: 10 * time.Second, Transport: currentTestRoundTripper{
					roundTrip: func(request *http.Request) (*http.Response, error) {
						response, err := transport.RoundTrip(request)
						received = response
						return response, err
					},
					closeIdle: transport.CloseIdleConnections,
				}}
				client := connect.NewClient[pb.GetCurrentPrincipalRequest, pb.GetCurrentPrincipalResponse](httpClient, server.URL+path, options...)
				_, err := client.CallUnary(t.Context(), connect.NewRequest(&pb.GetCurrentPrincipalRequest{}))
				var failure *connect.Error
				if !errors.As(err, &failure) || failure.Code() != connect.CodePermissionDenied || failure.Message() != "public RPC request rejected" || len(failure.Details()) != 0 {
					t.Fatal("fixed unary refusal lost its protocol or disclosed protected error")
				}
				major := 1
				if h2 {
					major = 2
				}
				if received == nil || received.ProtoMajor != major || received.Header.Get("Content-Type") != contentType {
					t.Fatal("fixed unary refusal lost negotiated TLS/HTTP content type")
				}
				for _, headers := range []http.Header{received.Header, received.Trailer, failure.Meta()} {
					for key, values := range headers {
						if strings.Contains(strings.ToLower(key), "protected") || key == "Set-Cookie" || strings.Contains(strings.Join(values, ""), "protected") {
							t.Fatal("fixed unary refusal disclosed protected metadata")
						}
					}
				}
			})
		}
	}
	if entered.Load() != 10 {
		t.Fatal("unary refusal matrix did not enter every application handler")
	}
}

func TestCurrentPublicOutputStreamingRefusalKeepsProtocolOnly(t *testing.T) {
	_, p, server, _ := currentPublicOutputFixture(t)
	const path = "/graph.v1.LanternChangeService/WatchChanges"
	server.Config.Handler = p.Wrap(p.Handler(func(_ string, limits CurrentOutputLimits, guard connect.HandlerOption) http.Handler {
		return connect.NewServerStreamHandler(path, func(_ context.Context, _ *connect.Request[pb.WatchChangesRequest], stream *connect.ServerStream[pb.WatchChangesResponse]) error {
			stream.ResponseHeader().Set("Content-Type", "protected-type")
			stream.ResponseHeader().Set("Set-Cookie", "protected-cookie")
			stream.ResponseHeader().Set("X-Protected-Header", "protected-header")
			stream.ResponseTrailer().Set("X-Protected-Trailer", "protected-trailer")
			failure := connect.NewError(connect.CodePermissionDenied, errors.New("protected-message"))
			failure.Meta().Set("X-Protected-Error", "protected-error")
			detail, err := connect.NewErrorDetail(&pb.SecurityIdentity{Subject: "protected-detail"})
			if err != nil {
				return err
			}
			failure.AddDetail(detail)
			return failure
		}, testCurrentOutputOptions(limits, guard, connect.WithCompressMinBytes(1))...)
	}))
	server.StartTLS()
	for _, protocol := range []string{"connect-proto", "connect-json", "grpc", "grpc-web"} {
		t.Run(protocol, func(t *testing.T) {
			options := []connect.ClientOption{connect.WithSendCompression("gzip"), connect.WithCompressMinBytes(1)}
			switch protocol {
			case "connect-json":
				options = append(options, connect.WithProtoJSON())
			case "grpc":
				options = append(options, connect.WithGRPC())
			case "grpc-web":
				options = append(options, connect.WithGRPCWeb())
			}
			client := connect.NewClient[pb.WatchChangesRequest, pb.WatchChangesResponse](server.Client(), server.URL+path, options...)
			stream, err := client.CallServerStream(t.Context(), connect.NewRequest(&pb.WatchChangesRequest{}))
			if err != nil {
				t.Fatal(err)
			}
			defer func(closeOwned func() error) {
				if err := closeOwned(); err != nil {
					t.Errorf("close owned stream.Close: %v", err)
				}
			}(stream.Close)
			if stream.Receive() || connect.CodeOf(stream.Err()) != connect.CodePermissionDenied {
				t.Fatal("fixed refusal lost RPC protocol", stream.Err())
			}
			var failure *connect.Error
			if !errors.As(stream.Err(), &failure) || failure.Message() != "public RPC request rejected" || len(failure.Details()) != 0 {
				t.Fatal("fixed refusal disclosed protected error")
			}
			for _, headers := range []http.Header{stream.ResponseHeader(), stream.ResponseTrailer(), failure.Meta()} {
				for key, values := range headers {
					if strings.Contains(strings.ToLower(key), "protected") || key == "Set-Cookie" || strings.Contains(strings.Join(values, ""), "protected") {
						t.Fatal("fixed refusal disclosed protected metadata")
					}
				}
			}
		})
	}
}

func TestCurrentPublicOutputHTTP2RequestsCannotShareFinalEvent(t *testing.T) {
	o, p, server, ticks := currentPublicOutputFixture(t)
	const path = "/graph.v1.LanternSecurityService/GetCurrentPrincipal"
	entered, resume := make(chan struct{}), make(chan struct{})
	var paused atomic.Bool
	var resumeOnce sync.Once
	t.Cleanup(func() { resumeOnce.Do(func() { close(resume) }) })
	o.origin.outputHooks.Store(&authorityOutputHooks{afterAuthorize: func() {
		if paused.CompareAndSwap(false, true) {
			close(entered)
			<-resume
		}
	}})
	var mu sync.Mutex
	var recipients []*currentOutputRequest
	server.Config.Handler = p.Wrap(p.Handler(func(_ string, limits CurrentOutputLimits, guard connect.HandlerOption) http.Handler {
		return connect.NewUnaryHandler(path, func(ctx context.Context, req *connect.Request[pb.GetCurrentPrincipalRequest]) (*connect.Response[pb.GetCurrentPrincipalResponse], error) {
			r, _ := currentRequest(ctx, o)
			mu.Lock()
			recipients = append(recipients, r)
			mu.Unlock()
			ctx, a, err := o.WithRequestCredential(ctx, authorityFakeCredentialProducer{expiry: 5 * time.Second})
			if err != nil || a.BindCurrentSelfOutput(ctx) != nil {
				return nil, connect.NewError(connect.CodeUnavailable, errors.New("current admission unavailable"))
			}
			reserve := requestbudget.ResponseMaterializationFrom(ctx)
			if reserve == nil {
				return nil, connect.NewError(connect.CodeInternal, errors.New("missing request reservation"))
			}
			if err := reserve(2048); err != nil {
				return nil, err
			}
			return connect.NewResponse(&pb.GetCurrentPrincipalResponse{Identity: &pb.SecurityIdentity{Subject: req.Header().Get("X-Test-Request")}}), nil
		}, testCurrentOutputOptions(limits, guard, rpcwire.ResponseMaterializationOption(p.ResponseMaterialization))...)
	}))
	server.StartTLS()
	client := connect.NewClient[pb.GetCurrentPrincipalRequest, pb.GetCurrentPrincipalResponse](server.Client(), server.URL+path)
	result := make(chan error, 1)
	go func() {
		req := connect.NewRequest(&pb.GetCurrentPrincipalRequest{})
		req.Header().Set("X-Test-Request", "first")
		response, err := client.CallUnary(context.Background(), req)
		if err == nil && response.Msg.GetIdentity().GetSubject() != "first" {
			err = errors.New("wrong recipient payload")
		}
		result <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first final event not reached")
	}
	ticks.Add(uint64(20 * time.Second))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := client.CallUnary(ctx, connect.NewRequest(&pb.GetCurrentPrincipalRequest{})); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatal("second stream borrowed first stream's old authority", err)
	}
	resumeOnce.Do(func() { close(resume) })
	if err := <-result; err != nil {
		t.Fatal("exact unit authorized before expiry could not complete late", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(recipients) != 2 || recipients[0].connection != recipients[1].connection || recipients[0].sequence == recipients[1].sequence {
		t.Fatal("test did not cover two independent streams on one actual connection")
	}
}

func TestCurrentPublicOutputDecodeRefusalTLSProtocols(t *testing.T) {
	o, p, server, _ := currentPublicOutputFixture(t)
	const path = "/graph.v1.LanternService/PutVertices"
	var entered atomic.Int64
	server.Config.Handler = p.Wrap(p.Handler(func(_ string, limits CurrentOutputLimits, guard connect.HandlerOption) http.Handler {
		return connect.NewUnaryHandler(path, func(ctx context.Context, req *connect.Request[pb.PutVerticesRequest]) (*connect.Response[pb.PutVerticesResponse], error) {
			entered.Add(1)
			_, a, err := o.WithRequestCredential(ctx, authorityFakeCredentialProducer{})
			if err != nil {
				return nil, err
			}
			if err = a.BindCurrentSelfOutput(ctx); err != nil {
				return nil, err
			}
			return connect.NewResponse(&pb.PutVerticesResponse{}), nil
		}, testCurrentOutputOptions(limits, guard, connect.WithReadMaxBytes(p.limits.ReadBytes), connect.WithSendMaxBytes(p.limits.SendBytes))...)
	}))
	server.StartTLS()
	bad := &pb.PutVerticesRequest{Vertices: make([]*pb.Vertex, 65536)}
	for i := range bad.Vertices {
		bad.Vertices[i] = &pb.Vertex{}
	}
	before, err := o.ExportFloors()
	if err != nil {
		t.Fatal(err)
	}
	waitReleased := func() {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			p.mu.Lock()
			active, held := p.active, p.bytes
			expected := uint64(len(p.connections)) * p.connectionCharge
			p.mu.Unlock()
			if active == 0 {
				if held != expected {
					t.Fatal("decode failure leaked credit", held, expected)
				}
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("decode failure retained request credit")
			}
			time.Sleep(time.Millisecond)
		}
	}
	for _, h2 := range []bool{false, true} {
		transport := server.Client().Transport.(*http.Transport).Clone()
		if !h2 {
			transport.ForceAttemptHTTP2 = false
			transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
			transport.TLSClientConfig.NextProtos = []string{"http/1.1"}
		}
		t.Cleanup(transport.CloseIdleConnections)
		client := &http.Client{Transport: transport, Timeout: 10 * time.Second}
		for _, protocol := range []string{"connect-proto", "connect-json", "grpc", "grpc-web", "grpc-web-json"} {
			if !h2 && protocol == "grpc" {
				continue
			}
			label := "http1/" + protocol
			if h2 {
				label = "http2/" + protocol
			}
			t.Run(label, func(t *testing.T) {
				options := []connect.ClientOption{connect.WithSendCompression("gzip"), connect.WithCompressMinBytes(1)}
				switch protocol {
				case "connect-json":
					options = append(options, connect.WithProtoJSON())
				case "grpc":
					options = append(options, connect.WithGRPC())
				case "grpc-web":
					options = append(options, connect.WithGRPCWeb())
				case "grpc-web-json":
					options = append(options, connect.WithGRPCWeb(), connect.WithProtoJSON())
				}
				rpc := connect.NewClient[pb.PutVerticesRequest, pb.PutVerticesResponse](client, server.URL+path, options...)
				prior := entered.Load()
				if _, err := rpc.CallUnary(context.Background(), connect.NewRequest(bad)); err == nil {
					t.Fatal("dense request reached business handler")
				}
				waitReleased()
				if entered.Load() != prior {
					t.Fatal("predecode refusal called business handler")
				}
				// The actual current output boundary aborts an unauthenticated decode
				// error rather than publishing it with a fabricated authorization grant.
				// A fresh valid request still succeeds after all credit is released.
				if _, err := rpc.CallUnary(context.Background(), connect.NewRequest(&pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: "orders:valid"}}})); err != nil {
					t.Fatal("valid request after refusal", err)
				}
				waitReleased()
				if entered.Load() != prior+1 {
					t.Fatal("unexpected invocation count")
				}
			})
		}
	}
	after, err := o.ExportFloors()
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("decoder rejection mutated authority", err)
	}
}

func TestCurrentPublicOutputMaterializationSharesHTTP2RequestCredit(t *testing.T) {
	o, p, server, _ := currentPublicOutputFixture(t)
	const path = "/graph.v1.LanternService/GetVertices"
	const streamPath = "/graph.v1.LanternChangeService/WatchChanges"
	const operation = "X-Materialization-Operation"
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	holdCtx, stopHold := context.WithCancel(ctx)
	defer stopHold()
	entered := make(chan struct{})
	finishWorkspace, workspaceFinished := make(chan struct{}), make(chan struct{})
	finished := make(chan string, 8)
	// Leave room for both existing request reservations and only 1 KiB of
	// further materialization on their shared HTTP/2 connection.
	heldBytes := currentOutputPoolBytes - p.connectionCharge - 2*p.requestCharge - 1024
	bind := func(ctx context.Context) (context.Context, error) {
		ctx, admission, err := o.WithRequestCredential(ctx, authorityFakeCredentialProducer{})
		if err != nil {
			return nil, err
		}
		return ctx, admission.BindCurrentSelfOutput(ctx)
	}
	authenticate := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			ctx, err := bind(ctx)
			if err != nil {
				return nil, err
			}
			return next(ctx, req)
		}
	})
	mux := http.NewServeMux()
	mux.Handle(path, p.Handler(func(_ string, limits CurrentOutputLimits, guard connect.HandlerOption) http.Handler {
		return connect.NewUnaryHandler(path, func(ctx context.Context, req *connect.Request[pb.GetVerticesRequest]) (*connect.Response[pb.GetVerticesResponse], error) {
			reserve := requestbudget.ResponseMaterializationFrom(ctx)
			if reserve == nil {
				return nil, connect.NewError(connect.CodeInternal, errors.New("missing request reservation"))
			}
			if req.Header().Get(operation) == "hold" {
				workspace := requestbudget.ResponseWorkspaceFrom(ctx)
				if workspace.Reserve == nil || workspace.Finish == nil {
					return nil, connect.NewError(connect.CodeInternal, errors.New("missing workspace reservation"))
				}
				defer func() { _ = workspace.Finish(0) }()
				if err := workspace.Reserve(heldBytes); err != nil {
					return nil, err
				}
				if err := workspace.Reserve(1); err != nil {
					return nil, err
				}
				close(entered)
				select {
				case <-finishWorkspace:
					if err := workspace.Finish(512); err != nil {
						return nil, err
					}
					close(workspaceFinished)
				case <-ctx.Done():
					return nil, rpcwire.ContextError(ctx.Err())
				}
				<-ctx.Done()
				return nil, rpcwire.ContextError(ctx.Err())
			}
			if err := reserve(2048); err != nil {
				return nil, err
			}
			if req.Header().Get(operation) == "detail" {
				detail, err := connect.NewErrorDetail(&pb.GetVerticesResponse{Missing: []string{"authenticated"}})
				if err != nil {
					return nil, err
				}
				status := connect.NewError(connect.CodeFailedPrecondition, errors.New("exact detail"))
				status.AddDetail(detail)
				return nil, status
			}
			return connect.NewResponse(&pb.GetVerticesResponse{Vertices: []*pb.Vertex{{Key: "authenticated"}}}), nil
		}, testCurrentOutputOptions(limits, guard, connect.WithInterceptors(authenticate), rpcwire.ResponseWorkspaceOption(p.ResponseMaterializationWithWorkspace))...)
	}))
	mux.Handle(streamPath, p.Handler(func(_ string, limits CurrentOutputLimits, guard connect.HandlerOption) http.Handler {
		return connect.NewServerStreamHandler(streamPath, func(ctx context.Context, _ *connect.Request[pb.WatchChangesRequest], stream *connect.ServerStream[pb.WatchChangesResponse]) error {
			ctx, err := bind(ctx)
			if err != nil {
				return err
			}
			reserve := requestbudget.ResponseMaterializationFrom(ctx)
			if reserve == nil {
				return connect.NewError(connect.CodeInternal, errors.New("missing streaming request reservation"))
			}
			if err := reserve(512); err != nil {
				return err
			}
			if err := stream.Send(&pb.WatchChangesResponse{Bootstrap: true, Cursor: []byte("before")}); err != nil {
				return err
			}
			if err := reserve(2048); err != nil {
				return err
			}
			return stream.Send(&pb.WatchChangesResponse{Cursor: []byte("after")})
		}, testCurrentOutputOptions(limits, guard, rpcwire.ResponseMaterializationOption(p.ResponseMaterialization))...)
	}))
	handler := p.Wrap(mux)
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { finished <- r.Header.Get(operation) }()
		handler.ServeHTTP(w, r)
	})
	server.StartTLS()
	client := connect.NewClient[pb.GetVerticesRequest, pb.GetVerticesResponse](server.Client(), server.URL+path, connect.WithGRPC())
	call := func(ctx context.Context, mode string) (*connect.Response[pb.GetVerticesResponse], error) {
		req := connect.NewRequest(&pb.GetVerticesRequest{Keys: []string{"authenticated"}})
		req.Header().Set(operation, mode)
		return client.CallUnary(ctx, req)
	}
	watch := func(mode string, want connect.Code) {
		t.Helper()
		client := connect.NewClient[pb.WatchChangesRequest, pb.WatchChangesResponse](server.Client(), server.URL+streamPath, connect.WithGRPC())
		req := connect.NewRequest(&pb.WatchChangesRequest{Bootstrap: true})
		req.Header().Set(operation, mode)
		stream, err := client.CallServerStream(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = stream.Close() }()
		if !stream.Receive() || !stream.Msg().GetBootstrap() || string(stream.Msg().GetCursor()) != "before" {
			t.Fatal("missing authorized bootstrap output", stream.Err())
		}
		if want != 0 {
			if stream.Receive() || connect.CodeOf(stream.Err()) != want || !strings.Contains(stream.Err().Error(), "response materialization") {
				t.Fatal("refused stream materialization did not preserve terminal status", stream.Err())
			}
			return
		}
		if !stream.Receive() || string(stream.Msg().GetCursor()) != "after" || stream.Receive() || stream.Err() != nil {
			t.Fatal("admitted stream did not complete both authorized frames", stream.Err())
		}
	}
	waitReleased := func(mode string, wantActive int, wantBytes uint64) {
		t.Helper()
		select {
		case completed := <-finished:
			if completed != mode {
				t.Fatalf("completed %q, want %q", completed, mode)
			}
		case <-ctx.Done():
			t.Fatal("the request did not release its credit", ctx.Err())
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		if len(p.connections) != 1 || p.active != wantActive || p.bytes != p.connectionCharge+wantBytes {
			t.Fatalf("after %s: %d connections, %d active requests, %d bytes", mode, len(p.connections), p.active, p.bytes)
		}
	}
	checkSuccess := func() {
		t.Helper()
		response, err := call(ctx, "ok")
		if err != nil || len(response.Msg.GetVertices()) != 1 || response.Msg.GetVertices()[0].GetKey() != "authenticated" {
			t.Fatalf("current response did not use its reservation: %v/%v", response, err)
		}
		waitReleased("ok", 0, 0)
	}
	checkSuccess()
	holdErr := make(chan error, 1)
	go func() {
		_, err := call(holdCtx, "hold")
		holdErr <- err
	}()
	select {
	case <-entered:
	case err := <-holdErr:
		t.Fatal("holding request did not acquire its credit", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if response, err := call(ctx, "refused"); response != nil || connect.CodeOf(err) != connect.CodeResourceExhausted || !strings.Contains(err.Error(), "response materialization") {
		t.Fatalf("second request bypassed the existing pool: %t/%v", response != nil, err)
	}
	waitReleased("refused", 1, p.requestCharge+heldBytes)
	watch("stream refused", connect.CodeResourceExhausted)
	waitReleased("stream refused", 1, p.requestCharge+heldBytes)
	close(finishWorkspace)
	select {
	case <-workspaceFinished:
	case <-ctx.Done():
		t.Fatal("holder did not return its working bytes", ctx.Err())
	}
	if response, err := call(ctx, "reuse"); err != nil || len(response.Msg.GetVertices()) != 1 {
		t.Fatalf("disjoint request did not borrow returned workspace: %v/%v", response, err)
	}
	waitReleased("reuse", 1, p.requestCharge+512)
	stopHold()
	waitReleased("hold", 0, 0)
	select {
	case err := <-holdErr:
		if connect.CodeOf(err) != connect.CodeCanceled {
			t.Fatal("holder cancellation returned", err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	checkSuccess()
	watch("stream admitted", 0)
	waitReleased("stream admitted", 0, 0)
	_, err := call(ctx, "detail")
	var status *connect.Error
	if !errors.As(err, &status) || status.Code() != connect.CodeFailedPrecondition || status.Message() != "exact detail" || len(status.Details()) != 1 {
		t.Fatal("current authenticated error details changed", err)
	}
	detail, err := status.Details()[0].Value()
	response, known := detail.(*pb.GetVerticesResponse)
	if err != nil || !known || len(response.GetMissing()) != 1 || response.GetMissing()[0] != "authenticated" {
		t.Fatal("current authenticated error detail payload changed", detail, err)
	}
	waitReleased("detail", 0, 0)
}
