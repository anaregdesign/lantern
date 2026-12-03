package provider

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/service"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestLoadTLSConfigEnvironmentPEM(t *testing.T) {
	seed := httptest.NewTLSServer(http.NotFoundHandler())
	defer seed.Close()
	certificate := seed.TLS.Certificates[0]
	privateKey, err := x509.MarshalPKCS8PrivateKey(certificate.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Certificate[0]}))
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateKey}))
	for _, mutual := range []bool{false, true} {
		input := TLSConfig{CertPEM: certPEM, KeyPEM: keyPEM}
		if mutual {
			input.ClientCAPEM = certPEM
		}
		config, err := loadTLSConfig(input)
		if err != nil || config == nil || len(config.Certificates) != 1 || config.MinVersion != tls.VersionTLS12 {
			t.Fatal("valid inline TLS material rejected", err)
		}
		if mutual && (config.ClientAuth != tls.RequireAndVerifyClientCert || config.ClientCAs == nil) {
			t.Fatal("inline client CA did not enable verified mTLS")
		}
	}
	for _, input := range []TLSConfig{
		{CertPEM: certPEM}, {KeyPEM: keyPEM}, {ClientCAPEM: certPEM},
		{CertPEM: certPEM, KeyPEM: keyPEM, CertFile: "/unused/operator.pem"},
		{CertPEM: certPEM, KeyPEM: "FAKE_PRIVATE_KEY_DO_NOT_LOG"},
		{CertPEM: certPEM, KeyPEM: keyPEM, ClientCAPEM: "FAKE_CA_DO_NOT_LOG"},
	} {
		if config, err := loadTLSConfig(input); err == nil || config != nil {
			t.Fatal("invalid or ambiguous TLS input accepted")
		} else if strings.Contains(err.Error(), "FAKE_") {
			t.Fatal("TLS parser exposed input material")
		}
	}
}

func TestLanternListenerTransportConfiguration(t *testing.T) {
	seed := httptest.NewTLSServer(http.NotFoundHandler())
	defer seed.Close()
	certificate := seed.TLS.Certificates[0]
	privateKey, err := x509.MarshalPKCS8PrivateKey(certificate.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Certificate[0]}))
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateKey}))
	for _, test := range []struct {
		name   string
		tls    TLSConfig
		mutual bool
	}{
		{name: "h2c"},
		{name: "TLS", tls: TLSConfig{CertPEM: certPEM, KeyPEM: keyPEM}},
		{name: "mTLS", tls: TLSConfig{CertPEM: certPEM, KeyPEM: keyPEM, ClientCAPEM: certPEM}, mutual: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			socket := httptest.NewUnstartedServer(nil)
			defer socket.Close()
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			listener, err := newLanternListenerTransport(socket.Listener, NetConfig{}, test.tls, logger)
			if err != nil {
				t.Fatal(err)
			}
			server := listener.Server()
			if listener.Listener() != socket.Listener || listener.Addr() != socket.Listener.Addr().String() || server.Addr != listener.Addr() {
				t.Fatal("transport replaced its owned listener")
			}
			if server.Handler != nil || server.ReadHeaderTimeout != 30*time.Second {
				t.Fatal("transport selected a handler or changed the header timeout")
			}
			if server.Protocols == nil || !server.Protocols.HTTP1() || !server.Protocols.HTTP2() || !server.Protocols.UnencryptedHTTP2() {
				t.Fatal("transport lost HTTP/1, HTTP/2 or h2c support")
			}
			wantTLS := test.tls.CertPEM != ""
			if listener.TLSEnabled() != wantTLS || (server.TLSConfig != nil) != wantTLS {
				t.Fatal("transport TLS selection differs from supplied material")
			}
			if wantTLS && (server.TLSConfig.MinVersion != tls.VersionTLS12 || len(server.TLSConfig.Certificates) != 1) {
				t.Fatal("transport changed TLS certificate or minimum version")
			}
			if test.mutual && (server.TLSConfig.ClientAuth != tls.RequireAndVerifyClientCert || server.TLSConfig.ClientCAs == nil) {
				t.Fatal("transport lost mutual client verification")
			}
		})
	}
}

func TestAuthenticatedHandlerOptionsResidentOwners(t *testing.T) {
	var logs bytes.Buffer
	logger := newJSONLogger(&logs, slog.LevelWarn)
	slow := NewSlowRPCInterceptor(0, logger)
	tick := int64(0)
	slow.now = func() time.Time {
		tick += int64(10 * time.Millisecond)
		return time.Unix(0, tick)
	}
	limiter := NewRateLimitInterceptor(0, 0)
	handler := connect.NewUnaryHandler("/test.Service/Call", func(context.Context, *connect.Request[pb.GetVertexRequest]) (*connect.Response[pb.GetVertexResponse], error) {
		return connect.NewResponse(&pb.GetVertexResponse{}), nil
	}, authenticatedHandlerOptions(NetConfig{}, nil, limiter, nil, nil, nil, slow, logger)...)
	call := func() int {
		t.Helper()
		response := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodPost, "/test.Service/Call", strings.NewReader(`{"key":"k"}`))
		request.Header.Set("Content-Type", "application/json")
		handler.ServeHTTP(response, request)
		return response.Code
	}
	if call() != http.StatusOK || logs.Len() != 0 {
		t.Fatal("initial disabled policies affected request")
	}
	if err := slow.SetThresholdMilliseconds(5); err != nil {
		t.Fatal(err)
	}
	if err := limiter.Configure(0.0001, 1); err != nil {
		t.Fatal(err)
	}
	if call() != http.StatusOK || len(decodeRecords(t, &logs)) != 1 {
		t.Fatal("listener omitted the initially disabled slow owner")
	}
	if call() != http.StatusTooManyRequests {
		t.Fatal("listener omitted the initially disabled rate owner")
	}
}

func newMessageLimitedListener(
	t *testing.T,
	netCfg NetConfig,
	primary *dataruntime.Executor,
	replication *dataruntime.Replication,
) (string, *http.Client) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	server, err := newLanternListenerTransport(listener, netCfg, TLSConfig{}, logger)
	if err != nil {
		_ = listener.Close()
		t.Fatal(err)
	}
	// These tests qualify the shared transport and codec limits. The test mux
	// mounts only the supplied service adapters, outside public certification.
	options := authenticatedHandlerOptions(netCfg, nil, nil, nil, nil, nil, NewSlowRPCInterceptor(0, logger), logger)
	mux := http.NewServeMux()
	mux.Handle(graphv1connect.NewLanternServiceHandler(service.NewLanternServiceConnectHandler(primary), options...))
	if replication != nil {
		mux.Handle(graphv1connect.NewLanternReplicationServiceHandler(service.NewLanternReplicationServiceConnectHandler(replication), options...))
	}
	server.Server().Handler = mux
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- server.Server().Serve(server.Listener())
	}()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := server.Server().Shutdown(ctx); err != nil {
			t.Errorf("shutdown message-limited listener: %v", err)
		}
		if err := <-serveDone; err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("serve message-limited listener: %v", err)
		}
	})

	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	httpClient := &http.Client{Transport: &http.Transport{Protocols: protocols, DisableCompression: true}}
	t.Cleanup(httpClient.CloseIdleConnections)
	return "http://" + server.Addr(), httpClient
}

func newMessageLimitedClients(
	t *testing.T,
	netCfg NetConfig,
	primary *dataruntime.Executor,
	replication *dataruntime.Replication,
) (graphv1connect.LanternServiceClient, graphv1connect.LanternReplicationServiceClient) {
	t.Helper()
	baseURL, httpClient := newMessageLimitedListener(t, netCfg, primary, replication)
	return graphv1connect.NewLanternServiceClient(httpClient, baseURL),
		graphv1connect.NewLanternReplicationServiceClient(httpClient, baseURL)
}

func newMessageLimitServices(
	t *testing.T,
) (*graphcache.GraphCache[string, *pb.Vertex], *dataruntime.Executor, *dataruntime.Replication) {
	t.Helper()
	cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
	log := mutationlog.New(mutationlog.Options{Capacity: 8})
	t.Cleanup(func() { _ = log.Close() })
	clock := hlc.New(hlc.NodeID{0x42}, hlc.Options{})
	primary := dataruntime.NewExecutor(cache).WithReplication(log, clock, nil)
	replication := dataruntime.NewReplication(log, cache, clock).WithOriginStates(primary)
	return cache, primary, replication
}

func TestLanternListenerEnforcesConnectMessageLimits(t *testing.T) {
	t.Run("Lantern request read limit", func(t *testing.T) {
		_, primary, replication := newMessageLimitServices(t)
		client, _ := newMessageLimitedClients(t, NetConfig{
			MaxRecvMsgBytes: 128,
			MaxSendMsgBytes: 4 << 10,
		}, primary, replication)
		_, err := client.PutVertex(context.Background(), connect.NewRequest(&pb.PutVertexRequest{
			Vertex: &pb.Vertex{
				Key:        "oversized-request",
				Value:      &pb.Vertex_Bytes{Bytes: bytes.Repeat([]byte{1}, 1024)},
				Expiration: timestamppb.New(time.Now().Add(time.Hour)),
			},
		}))
		if connect.CodeOf(err) != connect.CodeResourceExhausted {
			t.Fatalf("oversized Lantern request = %v, want ResourceExhausted", err)
		}
	})

	t.Run("Lantern response send limit", func(t *testing.T) {
		cache, primary, replication := newMessageLimitServices(t)
		value := make([]byte, 1024)
		if _, err := rand.Read(value); err != nil {
			t.Fatal(err)
		}
		if err := cache.PutVertex("large-response", &pb.Vertex{
			Key:        "large-response",
			Value:      &pb.Vertex_Bytes{Bytes: value},
			Expiration: timestamppb.New(time.Now().Add(time.Hour)),
		}); err != nil {
			t.Fatal(err)
		}
		client, _ := newMessageLimitedClients(t, NetConfig{
			MaxRecvMsgBytes: 4 << 10,
			MaxSendMsgBytes: 128,
		}, primary, replication)
		_, err := client.GetVertex(context.Background(), connect.NewRequest(&pb.GetVertexRequest{
			Key: "large-response",
		}))
		if connect.CodeOf(err) != connect.CodeResourceExhausted {
			t.Fatalf("oversized Lantern response = %v, want ResourceExhausted", err)
		}
	})

	t.Run("replication request read limit", func(t *testing.T) {
		_, primary, replication := newMessageLimitServices(t)
		_, client := newMessageLimitedClients(t, NetConfig{
			MaxRecvMsgBytes: 128,
			MaxSendMsgBytes: 4 << 10,
		}, primary, replication)
		request := &pb.PeerStatusRequest{}
		unknown := protowire.AppendTag(nil, 1000, protowire.BytesType)
		unknown = protowire.AppendBytes(unknown, bytes.Repeat([]byte{3}, 1024))
		request.ProtoReflect().SetUnknown(unknown)
		_, err := client.PeerStatus(context.Background(), connect.NewRequest(request))
		if connect.CodeOf(err) != connect.CodeResourceExhausted {
			t.Fatalf("oversized replication request = %v, want ResourceExhausted", err)
		}
	})

	t.Run("replication response send limit", func(t *testing.T) {
		_, primary, replication := newMessageLimitServices(t)
		_, client := newMessageLimitedClients(t, NetConfig{
			MaxRecvMsgBytes: 4 << 10,
			MaxSendMsgBytes: 8,
		}, primary, replication)
		_, err := client.PeerStatus(context.Background(), connect.NewRequest(&pb.PeerStatusRequest{}))
		if connect.CodeOf(err) != connect.CodeResourceExhausted {
			t.Fatalf("oversized replication response = %v, want ResourceExhausted", err)
		}
	})
}

func TestLanternListenerCompressedGetVerticesRepresentsRepeatedLargeValues(t *testing.T) {
	const sendCap = 4 << 10
	cache, primary, replication := newMessageLimitServices(t)
	primary.WithDataNamespace()
	value := bytes.Repeat([]byte{'a'}, 64<<10)
	if err := cache.PutVertex("data:hot", &pb.Vertex{Key: "data:hot", Value: &pb.Vertex_Bytes{Bytes: value}}); err != nil {
		t.Fatal(err)
	}
	baseURL, httpClient := newMessageLimitedListener(t, NetConfig{
		MaxRecvMsgBytes: sendCap,
		MaxSendMsgBytes: sendCap,
	}, primary, replication)
	query := &pb.GetVerticesRequest{Keys: []string{"hot", "missing", "hot", "hot", "missing"}}
	client := graphv1connect.NewLanternServiceClient(httpClient, baseURL)
	got, err := client.GetVertices(t.Context(), connect.NewRequest(query))
	if err != nil || len(got.Msg.GetVertices()) != 3 || !slices.Equal(got.Msg.GetMissing(), []string{"missing", "missing"}) || proto.Size(got.Msg) <= sendCap {
		t.Fatalf("compressed read did not preserve above-cap repeated values and misses: %v", err)
	}
	for _, vertex := range got.Msg.GetVertices() {
		if vertex.GetKey() != "hot" || !bytes.Equal(vertex.GetBytes(), value) {
			t.Fatal("compressed read changed a repeated logical Vertex")
		}
	}
	identity := graphv1connect.NewLanternServiceClient(httpClient, baseURL, connect.WithAcceptCompression("gzip", nil, nil))
	if _, err := identity.GetVertices(t.Context(), connect.NewRequest(query)); connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("identity response above send cap returned %v", err)
	}
}

func sizedGetVertex(t *testing.T, key string, size int, random bool) *pb.Vertex {
	t.Helper()
	payload := bytes.Repeat([]byte{'a'}, size)
	if random {
		if _, err := rand.Read(payload); err != nil {
			t.Fatal(err)
		}
	}
	vertex := &pb.Vertex{
		Key:        key,
		Expiration: timestamppb.New(time.Now().Add(time.Hour)),
	}
	for n := size; n >= 0; n-- {
		vertex.Value = &pb.Vertex_Bytes{Bytes: payload[:n]}
		if proto.Size(&pb.GetVertexResponse{Vertex: vertex}) == size {
			return vertex
		}
	}
	t.Fatalf("cannot construct %d-byte GetVertex response", size)
	return nil
}

func readGzip(t *testing.T, data []byte) []byte {
	t.Helper()
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := reader.Close(); err != nil {
			t.Errorf("close gzip reader: %v", err)
		}
	}()
	decoded, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	return decoded
}

func rawGetVertex(
	t *testing.T,
	httpClient *http.Client,
	baseURL, key string,
	acceptGzip bool,
) (*pb.GetVertexResponse, string, int) {
	t.Helper()
	data, err := proto.Marshal(&pb.GetVertexRequest{Key: key})
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		baseURL+graphv1connect.LanternServiceGetVertexProcedure, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/proto")
	request.Header.Set("Connect-Protocol-Version", "1")
	if acceptGzip {
		request.Header.Set("Accept-Encoding", "gzip")
	}
	response, err := httpClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := response.Body.Close(); err != nil {
			t.Errorf("close GetVertex response: %v", err)
		}
	}()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK {
		t.Fatalf("GetVertex(%q) HTTP %d: %s", key, response.StatusCode, body)
	}
	encoding := response.Header.Get("Content-Encoding")
	size := len(body)
	if encoding == "gzip" {
		body = readGzip(t, body)
	}
	message := new(pb.GetVertexResponse)
	if err := proto.Unmarshal(body, message); err != nil {
		t.Fatal(err)
	}
	return message, encoding, size
}

func TestLanternListenerCompressionThresholdAndSendCaps(t *testing.T) {
	for _, tc := range []struct {
		cap   int
		sizes []int
	}{
		{cap: 0, sizes: []int{1023, 1024, 1025}},
		{cap: 128, sizes: []int{127, 128, 129}},
		{cap: 1024, sizes: []int{1023, 1024, 1025}},
		{cap: 2048, sizes: []int{1023, 1024, 1025, 2000, 2048, 2049}},
	} {
		t.Run(fmt.Sprintf("send cap %d", tc.cap), func(t *testing.T) {
			cache, primary, replication := newMessageLimitServices(t)
			baseURL, httpClient := newMessageLimitedListener(t, NetConfig{
				MaxRecvMsgBytes: 4 << 10,
				MaxSendMsgBytes: tc.cap,
			}, primary, replication)
			client := graphv1connect.NewLanternServiceClient(httpClient, baseURL)
			for _, size := range tc.sizes {
				for _, random := range []bool{false, true} {
					name := fmt.Sprintf("%d bytes/random=%t", size, random)
					t.Run(name, func(t *testing.T) {
						key := fmt.Sprintf("compression/%d/%d/%t", tc.cap, size, random)
						vertex := sizedGetVertex(t, key, size, random)
						if err := cache.PutVertex(key, vertex); err != nil {
							t.Fatal(err)
						}
						response, err := client.GetVertex(t.Context(), connect.NewRequest(&pb.GetVertexRequest{Key: key}))
						// Connect checks the compressed size against the send cap when
						// gzip is used: incompressible messages at the cap fail, but
						// compressible messages above it may still fit.
						if tc.cap > 0 && size >= tc.cap && random {
							if connect.CodeOf(err) != connect.CodeResourceExhausted {
								t.Fatalf("GetVertex(%d bytes) = %v, want ResourceExhausted", size, err)
							}
							return
						}
						if err != nil {
							t.Fatal(err)
						}
						wantEncoding := ""
						if size >= 1024 || (tc.cap > 0 && size >= tc.cap) {
							wantEncoding = "gzip"
						}
						raw, encoding, wireSize := rawGetVertex(t, httpClient, baseURL, key, true)
						if encoding != wantEncoding || !proto.Equal(raw, response.Msg) ||
							proto.Size(raw) != size || !bytes.Equal(raw.GetVertex().GetBytes(), vertex.GetBytes()) {
							t.Fatalf("GetVertex(%d bytes): encoding=%q, wire=%d, proto=%d, response=%v",
								size, encoding, wireSize, proto.Size(raw), raw)
						}
						if tc.cap > 0 && wireSize > tc.cap {
							t.Fatalf("GetVertex(%d bytes): wire size %d exceeds send cap %d", size, wireSize, tc.cap)
						}
					})
				}
			}
			if tc.cap == 0 || tc.cap == 2048 {
				key := fmt.Sprintf("compression/%d/1025/false", tc.cap)
				raw, encoding, _ := rawGetVertex(t, httpClient, baseURL, key, false)
				if encoding != "" || proto.Size(raw) != 1025 {
					t.Fatalf("unnegotiated GetVertex = %q, %d bytes, want raw 1025 bytes", encoding, proto.Size(raw))
				}
			}
			if tc.cap > 0 {
				noGzip := graphv1connect.NewLanternServiceClient(httpClient, baseURL,
					connect.WithAcceptCompression("gzip", nil, nil))
				key := fmt.Sprintf("compression/%d/%d/false", tc.cap, tc.cap+1)
				_, err := noGzip.GetVertex(t.Context(), connect.NewRequest(&pb.GetVertexRequest{Key: key}))
				if connect.CodeOf(err) != connect.CodeResourceExhausted {
					t.Fatalf("unnegotiated GetVertex above send cap = %v, want ResourceExhausted", err)
				}
			}
		})
	}
}

func TestLanternListenerSubscribeCompressionPerFrame(t *testing.T) {
	_, primary, replication := newMessageLimitServices(t)
	baseURL, httpClient := newMessageLimitedListener(t, NetConfig{
		MaxRecvMsgBytes: 4 << 10,
		MaxSendMsgBytes: 4 << 10,
	}, primary, replication)
	client := graphv1connect.NewLanternServiceClient(httpClient, baseURL)
	for _, vertex := range []*pb.Vertex{
		{Key: "small", Value: &pb.Vertex_String_{String_: "s"}},
		{Key: "large", Value: &pb.Vertex_Bytes{Bytes: bytes.Repeat([]byte{'a'}, 1500)}},
	} {
		if _, err := client.PutVertex(t.Context(), connect.NewRequest(&pb.PutVertexRequest{Vertex: vertex})); err != nil {
			t.Fatal(err)
		}
	}
	for _, protocol := range []struct {
		name         string
		contentType  string
		acceptHeader string
		options      []connect.ClientOption
	}{
		{name: "Connect", contentType: "application/connect+proto", acceptHeader: "Connect-Accept-Encoding"},
		{name: "gRPC", contentType: "application/grpc", acceptHeader: "Grpc-Accept-Encoding", options: []connect.ClientOption{connect.WithGRPC()}},
		{name: "gRPC-Web", contentType: "application/grpc-web+proto", acceptHeader: "Grpc-Accept-Encoding", options: []connect.ClientOption{connect.WithGRPCWeb()}},
	} {
		t.Run(protocol.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			data, err := proto.Marshal(&pb.SubscribeRequest{FromLocalSeq: 1})
			if err != nil {
				t.Fatal(err)
			}
			envelope := make([]byte, 5+len(data))
			binary.BigEndian.PutUint32(envelope[1:5], uint32(len(data)))
			copy(envelope[5:], data)
			request, err := http.NewRequestWithContext(ctx, http.MethodPost,
				baseURL+graphv1connect.LanternReplicationServiceSubscribeProcedure, bytes.NewReader(envelope))
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set("Content-Type", protocol.contentType)
			request.Header.Set(protocol.acceptHeader, "gzip")
			request.Header.Set("Accept-Encoding", "identity")
			switch protocol.name {
			case "Connect":
				request.Header.Set("Connect-Protocol-Version", "1")
			case "gRPC":
				request.Header.Set("Te", "trailers")
			}
			response, err := httpClient.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := response.Body.Close(); err != nil {
					t.Errorf("close Subscribe response: %v", err)
				}
			}()
			if response.StatusCode != http.StatusOK {
				t.Fatalf("Subscribe HTTP %d", response.StatusCode)
			}
			for i, wantKey := range []string{"small", "large"} {
				var prefix [5]byte
				if _, err := io.ReadFull(response.Body, prefix[:]); err != nil {
					t.Fatalf("Subscribe frame %d prefix: %v", i, err)
				}
				length := binary.BigEndian.Uint32(prefix[1:5])
				if length > 8<<10 {
					t.Fatalf("Subscribe frame %d length = %d", i, length)
				}
				body := make([]byte, length)
				if _, err := io.ReadFull(response.Body, body); err != nil {
					t.Fatalf("Subscribe frame %d body: %v", i, err)
				}
				if wantFlag := byte(i); prefix[0] != wantFlag {
					t.Fatalf("Subscribe frame %d flag = %#x, want %#x", i, prefix[0], wantFlag)
				}
				if prefix[0] == 1 {
					body = readGzip(t, body)
				}
				var frame pb.SubscribeResponse
				if err := proto.Unmarshal(body, &frame); err != nil {
					t.Fatal(err)
				}
				entries := frame.GetMutation().GetOp().GetReplicatedPutVertices().GetEntries()
				if len(entries) != 1 || entries[0].GetLive().GetKey() != wantKey {
					t.Fatalf("Subscribe frame %d = %v, want %q", i, &frame, wantKey)
				}
				if (proto.Size(&frame) < 1024) != (i == 0) {
					t.Fatalf("Subscribe frame %d = %d bytes, want %s 1024", i, proto.Size(&frame),
						[]string{"below", "at or above"}[i])
				}
			}
			typed := graphv1connect.NewLanternReplicationServiceClient(httpClient, baseURL, protocol.options...)
			stream, err := typed.Subscribe(ctx, connect.NewRequest(&pb.SubscribeRequest{FromLocalSeq: 1}))
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := stream.Close(); err != nil {
					t.Errorf("close typed Subscribe stream: %v", err)
				}
			}()
			for _, wantKey := range []string{"small", "large"} {
				if !stream.Receive() {
					t.Fatalf("typed Subscribe(%q): %v", wantKey, stream.Err())
				}
				entries := stream.Msg().GetMutation().GetOp().GetReplicatedPutVertices().GetEntries()
				if len(entries) != 1 || entries[0].GetLive().GetKey() != wantKey {
					t.Fatalf("typed Subscribe = %v, want %q", stream.Msg(), wantKey)
				}
			}
		})
	}
}

func TestLanternListenerAcceptsCompressedRequests(t *testing.T) {
	cache, primary, replication := newMessageLimitServices(t)
	vertex := &pb.Vertex{Key: "inbound", Value: &pb.Vertex_String_{String_: "ok"},
		Expiration: timestamppb.New(time.Now().Add(time.Hour))}
	if err := cache.PutVertex(vertex.GetKey(), vertex); err != nil {
		t.Fatal(err)
	}
	baseURL, httpClient := newMessageLimitedListener(t, NetConfig{
		MaxRecvMsgBytes: 128,
		MaxSendMsgBytes: 0,
	}, primary, replication)
	oversized := &pb.PutVertexRequest{Vertex: &pb.Vertex{
		Key: "oversized", Value: &pb.Vertex_Bytes{Bytes: bytes.Repeat([]byte{'a'}, 1024)},
	}}
	raw, err := proto.Marshal(oversized)
	if err != nil {
		t.Fatal(err)
	}
	var compressedRequest bytes.Buffer
	writer := gzip.NewWriter(&compressedRequest)
	if _, err := writer.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if len(raw) <= 128 || compressedRequest.Len() >= 128 {
		t.Fatalf("oversized request: raw %d, gzip %d bytes, want only decoded size over 128",
			len(raw), compressedRequest.Len())
	}
	for _, protocol := range []struct {
		name    string
		options []connect.ClientOption
	}{
		{name: "Connect"},
		{name: "gRPC", options: []connect.ClientOption{connect.WithGRPC()}},
		{name: "gRPC-Web", options: []connect.ClientOption{connect.WithGRPCWeb()}},
	} {
		t.Run(protocol.name, func(t *testing.T) {
			for _, compressed := range []bool{false, true} {
				options := append([]connect.ClientOption(nil), protocol.options...)
				if compressed {
					options = append(options, connect.WithSendGzip())
				}
				client := graphv1connect.NewLanternServiceClient(httpClient, baseURL, options...)
				response, err := client.GetVertex(t.Context(), connect.NewRequest(&pb.GetVertexRequest{Key: vertex.GetKey()}))
				if err != nil || !proto.Equal(response.Msg.GetVertex(), vertex) {
					t.Fatalf("GetVertex compressed=%t = (%v, %v), want %v", compressed, response, err, vertex)
				}
				_, err = client.PutVertex(t.Context(), connect.NewRequest(oversized))
				if connect.CodeOf(err) != connect.CodeResourceExhausted {
					t.Fatalf("oversized PutVertex compressed=%t = %v, want ResourceExhausted", compressed, err)
				}
			}
		})
	}
	if _, ok := cache.GetVertex(oversized.GetVertex().GetKey()); ok {
		t.Fatal("oversized compressed request changed the graph")
	}
}

func TestLanternListenerRejectsNegativeConnectMessageLimits(t *testing.T) {
	for _, netCfg := range []NetConfig{
		{MaxRecvMsgBytes: -1, MaxSendMsgBytes: 1},
		{MaxRecvMsgBytes: 1, MaxSendMsgBytes: -1},
	} {
		t.Run(fmt.Sprintf("recv=%d/send=%d", netCfg.MaxRecvMsgBytes, netCfg.MaxSendMsgBytes), func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := listener.Close(); err != nil {
					t.Errorf("close rejected listener: %v", err)
				}
			}()
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			if server, err := newLanternListenerTransport(listener, netCfg, TLSConfig{}, logger); server != nil || err == nil {
				t.Fatalf("negative Connect message limit = %p, %v", server, err)
			}
		})
	}
}
