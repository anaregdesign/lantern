package provider

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"connectrpc.com/grpchealth"
	"connectrpc.com/grpcreflect"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
	reflectionv1 "google.golang.org/grpc/reflection/grpc_reflection_v1"
)

const backupCompletionHeader = "X-Lantern-Test-Backup-Completion"

func TestPublicListenerRequiresExactServiceAndExcludesPrivatePlanes(t *testing.T) {
	data := securityDataFixture(t)
	runtime, cleanup, err := NewSecurityRuntime(t.Context(), SecurityConfig{Mode: "off"}, data)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	primary := data.Executor()
	rep := data.Replication()
	const backupLifetime = 2 * time.Second
	limits := NetConfig{MaxSendMsgBytes: 4 << 20, BackupSnapshotMaxLifetime: backupLifetime}
	cert, err := NewRuntimeCertified(data, primary, rep, limits)
	if err != nil {
		t.Fatal(err)
	}
	logging, err := NewManagedLogRuntime(t.Context(), runtime, newServingLogger(ObservabilityConfig{}, io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	slowOwner := NewSlowRPCInterceptor(0, logger)
	operational := operationalPublicTestCertification(t, runtime, primary, slowOwner, cert)
	public, err := NewPublicSecurityCertified(runtime, TLSConfig{}, nil, data, primary, cert, logging, operational)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(nil)
	defer server.Close()
	rateOwner, recovery := operational.rate, operational.recovery
	validator := operational.validator
	listen := func(socket net.Listener, settings NetConfig) (*LanternListener, error) {
		return NewPublicLanternListener(socket, settings, TLSConfig{}, ObservabilityConfig{EnableReflection: true}, CORSConfig{},
			primary, runtime, ChangeConfig{}, validator, rateOwner, nil, nil, slowOwner, NewHealthChecker(), logger, public, recovery)
	}
	listener, err := listen(server.Listener, limits)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewPublicLanternListener(server.Listener, limits, TLSConfig{}, ObservabilityConfig{}, CORSConfig{}, primary, runtime, ChangeConfig{}, validator, NewRateLimitInterceptor(0, 0), nil, nil, slowOwner, NewHealthChecker(), logger, public, recovery); err == nil {
		t.Fatal("different rate owner accepted recovery certification")
	}
	foreignRecovery := *recovery
	if _, err := NewPublicLanternListener(server.Listener, limits, TLSConfig{}, ObservabilityConfig{}, CORSConfig{}, primary, runtime, ChangeConfig{}, validator, rateOwner, nil, nil, slowOwner, NewHealthChecker(), logger, public, &foreignRecovery); err == nil {
		t.Fatal("equal-valued foreign recovery accepted certification")
	}
	for name, mutate := range map[string]func(*publicSecurityCertified){
		"Rate":             func(c *publicSecurityCertified) { c.rate = NewRateLimitInterceptor(0, 0) },
		"recovery":         func(c *publicSecurityCertified) { c.recovery = &foreignRecovery },
		"missing Search":   func(c *publicSecurityCertified) { c.search = managedSearchCertified{} },
		"missing Capacity": func(c *publicSecurityCertified) { c.capacity = nil },
		"foreign Capacity": func(c *publicSecurityCertified) { c.capacity = &dataruntime.GraphPolicyOwner{} },
	} {
		t.Run(name, func(t *testing.T) {
			wrong := public
			mutate(&wrong)
			// The mounted pair is still genuinely bound. Certification must
			// attest that same pair rather than accepting binding alone.
			if _, err := NewPublicLanternListener(server.Listener, limits, TLSConfig{}, ObservabilityConfig{}, CORSConfig{}, primary, runtime, ChangeConfig{}, validator, rateOwner, nil, nil, slowOwner, NewHealthChecker(), logger, wrong, recovery); err == nil {
				t.Fatal("foreign certified identity accepted the actual mounted pair")
			}
		})
	}
	foreign := dataruntime.NewExecutor(data.GraphCache())
	if _, err := NewPublicLanternListener(server.Listener, limits, TLSConfig{}, ObservabilityConfig{}, CORSConfig{}, foreign, runtime, ChangeConfig{}, validator, rateOwner, nil, nil, slowOwner, NewHealthChecker(), logger, public, recovery); err == nil {
		t.Fatal("different service accepted certification")
	}
	if _, err := NewPublicLanternListener(server.Listener, limits, TLSConfig{}, ObservabilityConfig{}, CORSConfig{}, primary, runtime, ChangeConfig{}, validator, rateOwner, nil, nil, NewSlowRPCInterceptor(0, logger), NewHealthChecker(), logger, public, recovery); err == nil {
		t.Fatal("equal-valued foreign Slow RPC owner accepted certification")
	}
	for _, wrong := range []*ValidationInterceptor{nil, NewValidationInterceptor(validator.limits)} {
		if _, err := NewPublicLanternListener(server.Listener, limits, TLSConfig{}, ObservabilityConfig{}, CORSConfig{}, primary, runtime, ChangeConfig{}, wrong, rateOwner, nil, nil, slowOwner, NewHealthChecker(), logger, public, recovery); err == nil {
			t.Fatal("absent or equal-valued foreign validator accepted certification")
		}
	}
	server.Config = listener.Server()
	completed := make(chan string, 8)
	handler := server.Config.Handler
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if id := r.Header.Get(backupCompletionHeader); id != "" {
			// The mounted handler releases the export credit after it releases
			// the read pin and finishes any outer output cleanup.
			defer func() { completed <- id }()
		}
		handler.ServeHTTP(w, r)
	})
	server.Start()
	control := graphv1connect.NewLanternSecurityServiceClient(server.Client(), server.URL)
	capabilities, err := control.GetAuthCapabilities(context.Background(), connect.NewRequest(&pb.GetAuthCapabilitiesRequest{}))
	if err != nil || capabilities.Msg.GetMode() != pb.AuthMode_AUTH_MODE_OFF || !capabilities.Msg.GetReady() {
		t.Fatal("certified OFF capabilities", capabilities, err)
	}
	for _, path := range []string{graphv1connect.LanternReplicationServiceSubscribeProcedure, "/graph.v1.LanternSecurityPeerService/RenewPolicyLease"} {
		request, err := http.NewRequest(http.MethodPost, server.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := server.Client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusNotFound {
			t.Fatal("private API registered on public mux", path, response.StatusCode)
		}
	}
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	reflectionClient := &http.Client{Transport: &http.Transport{Protocols: protocols}}
	defer reflectionClient.CloseIdleConnections()
	t.Run("FlowControlledBackup", func(t *testing.T) {
		checkFlowControlledBackupRelease(t, server, reflectionClient, data, completed, true)
	})
	t.Run("FlowControlledBackupDeadline", func(t *testing.T) {
		checkFlowControlledBackupRelease(t, server, reflectionClient, data, completed, false)
	})
	t.Run("BackupPrefixBeyondKeySize", func(t *testing.T) {
		// Use the default Backup lifetime while testing the large input.
		// The other Backup cases use a short server deadline to prove drain.
		cfg := limits
		cfg.BackupSnapshotMaxLifetime = 0
		largeInput := httptest.NewUnstartedServer(nil)
		t.Cleanup(largeInput.Close)
		listener, err := listen(largeInput.Listener, cfg)
		if err != nil {
			t.Fatal(err)
		}
		largeInput.Config = listener.Server()
		largeInput.Start()
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		client := graphv1connect.NewLanternServiceClient(reflectionClient, largeInput.URL)
		stream, err := client.BackupSnapshot(ctx, connect.NewRequest(&pb.BackupSnapshotRequest{
			VertexPrefix: strings.Repeat("x", tarpstorage.GraphMaxRecordBytes+1),
		}))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = stream.Close() }()
		if stream.Receive() || stream.Err() != nil {
			t.Fatalf("long but valid prefix did not finish with an empty stream: %v", stream.Err())
		}
	})
	for _, serviceName := range []string{grpcreflect.ReflectV1ServiceName, grpcreflect.ReflectV1AlphaServiceName} {
		t.Run(serviceName, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			client := connect.NewClient[reflectionv1.ServerReflectionRequest, reflectionv1.ServerReflectionResponse](reflectionClient, server.URL+"/"+serviceName+"/ServerReflectionInfo", connect.WithGRPC())
			stream := client.CallBidiStream(ctx)
			defer func(closeOwned func() error) {
				if err := closeOwned(); err != nil {
					t.Error("close reflection response", err)
				}
			}(stream.CloseResponse)
			if err := stream.Send(&reflectionv1.ServerReflectionRequest{MessageRequest: &reflectionv1.ServerReflectionRequest_ListServices{ListServices: ""}}); err != nil {
				t.Fatal("send reflection request", err)
			}
			if err := stream.CloseRequest(); err != nil {
				t.Fatal("close reflection request", err)
			}
			response, err := stream.Receive()
			if err != nil || response.GetErrorResponse() != nil || response.GetListServicesResponse() == nil {
				t.Fatal("certified OFF reflection", response, err)
			}
			want := map[string]bool{
				graphv1connect.LanternServiceName:           true,
				graphv1connect.LanternSecurityServiceName:   true,
				graphv1connect.LanternNativeAuthServiceName: true,
				grpchealth.HealthV1ServiceName:              true,
			}
			services := response.GetListServicesResponse().GetService()
			if len(services) != len(want) {
				t.Fatalf("public reflection advertised unexpected services: %v", services)
			}
			for _, service := range services {
				if !want[service.GetName()] {
					t.Fatalf("private or duplicate service advertised by public reflection: %q", service.GetName())
				}
				delete(want, service.GetName())
			}
		})
	}
}

func TestPublicListenerMutateGraphUsesConfiguredKeyLimit(t *testing.T) {
	const receiptsDisabled = "mutation receipts are not enabled on this server"
	longKey := strings.Repeat("x", 2048)
	for _, cfg := range []struct {
		name  string
		limit int
		key   string
	}{
		{name: "small", limit: 4, key: "éé"},
		{name: "larger than default", limit: len(longKey), key: longKey},
		{name: "zero", key: longKey},
	} {
		t.Run(cfg.name, func(t *testing.T) {
			data := securityDataFixture(t)
			runtime, cleanup, err := NewSecurityRuntime(t.Context(), SecurityConfig{Mode: "off"}, data)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(cleanup)
			config, err := NewConfig([]string{
				"LANTERN_MAX_KEY_LEN=" + strconv.Itoa(cfg.limit),
				"LANTERN_MAX_BATCH_SIZE=1",
			})
			if err != nil {
				t.Fatal(err)
			}
			primary := data.Executor()
			cert, err := NewRuntimeCertified(data, primary, data.Replication(), config.Net)
			if err != nil {
				t.Fatal(err)
			}
			logOwner := newServingLogger(ObservabilityConfig{}, io.Discard)
			logging, err := NewManagedLogRuntime(t.Context(), runtime, logOwner)
			if err != nil {
				t.Fatal(err)
			}
			logger := logOwner.logger
			slow := NewSlowRPCInterceptor(0, logger)
			operational := operationalPublicTestCertificationWithConfig(t, runtime, primary, slow, cert, config)
			public, err := NewPublicSecurityCertified(runtime, TLSConfig{}, nil, data, primary, cert, logging, operational)
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewUnstartedServer(nil)
			t.Cleanup(server.Close)
			listener, err := NewPublicLanternListener(server.Listener, config.Net, TLSConfig{}, ObservabilityConfig{}, CORSConfig{},
				primary, runtime, ChangeConfig{}, operational.validator, operational.rate, nil, nil, slow, NewHealthChecker(), logger, public, operational.recovery)
			if err != nil {
				t.Fatal(err)
			}
			server.Config = listener.Server()
			server.Start()
			client := graphv1connect.NewLanternServiceClient(server.Client(), server.URL)

			if reply, err := client.PutVertices(t.Context(), connect.NewRequest(&pb.PutVerticesRequest{
				Vertices: []*pb.Vertex{{Key: cfg.key}},
			})); err != nil || len(reply.Msg.GetOutcomes()) != 1 || reply.Msg.GetOutcomes()[0] != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
				t.Fatalf("ordinary Vertex Put with %d-byte key = %v, %v", len(cfg.key), reply, err)
			}

			mutate := func(vertex, tail, head string) error {
				id := [24]byte{1}
				request := &pb.MutateGraphRequest{
					ReceiptContext: &pb.MutationReceiptContext{},
					Items: []*pb.GraphMutationItem{
						{Operation: &pb.GraphMutationItem_PutVertex{PutVertex: &pb.Vertex{Key: vertex}}},
						{Operation: &pb.GraphMutationItem_AddEdge{AddEdge: &pb.GraphMutationEdgeAdd{
							Edge: &pb.Edge{Tail: tail, Head: head, Weight: 1}, ContribId: id[:],
						}}},
					},
				}
				_, err := client.MutateGraph(t.Context(), connect.NewRequest(request))
				return err
			}
			// The real GraphOnly backend reaches the receipt capability gate
			// after both items pass the mixed RPC's own shape and key checks.
			for _, keys := range [][3]string{{cfg.key, "tail", "head"}, {"good", cfg.key, "head"}, {"good", "tail", cfg.key}} {
				if err := mutate(keys[0], keys[1], keys[2]); connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), receiptsDisabled) {
					t.Fatalf("valid mixed keys did not reach the receipt capability gate: %v", err)
				}
			}
			if cfg.limit != 4 {
				return
			}
			const fiveBytes = "ééx"
			if _, err := client.PutVertices(t.Context(), connect.NewRequest(&pb.PutVerticesRequest{
				Vertices: []*pb.Vertex{{Key: fiveBytes}},
			})); connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "vertices[0].key length 5 exceeds max 4") {
				t.Fatalf("ordinary Vertex Put exceeded its configured limit: %v", err)
			}
			for _, tc := range []struct {
				field, vertex, tail, head string
			}{
				{field: "items[0].put_vertex.key", vertex: fiveBytes, tail: "tail", head: "head"},
				{field: "items[1].add_edge.edge.tail", vertex: "good", tail: fiveBytes, head: "head"},
				{field: "items[1].add_edge.edge.head", vertex: "good", tail: "tail", head: fiveBytes},
			} {
				t.Run(tc.field, func(t *testing.T) {
					if err := mutate(tc.vertex, tc.tail, tc.head); connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), tc.field+" length 5 exceeds max 4") {
						t.Fatalf("wrong result for a mixed key exceeding its configured limit: %v", err)
					}
				})
			}
		})
	}
}

func checkFlowControlledBackupRelease(t *testing.T, server *httptest.Server, client *http.Client, data *dataruntime.ServingRuntime, completed <-chan string, clientCancels bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	raw := graphv1connect.NewLanternServiceClient(client, server.URL)
	if _, err := raw.PutVertex(ctx, connect.NewRequest(&pb.PutVertexRequest{Vertex: &pb.Vertex{
		Key: "held-by-wire-backup", Value: &pb.Vertex_String_{String_: "one complete receipt-free graph record"},
	}})); err != nil {
		t.Fatal(err)
	}
	addr := server.Listener.Addr().String()
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(conn, http2.ClientPreface); err != nil {
		t.Fatal(err)
	}
	framer := http2.NewFramer(conn, conn)
	// A single byte cannot carry a Connect record. Withhold WINDOW_UPDATE
	// so both real Sends stay blocked without a test ResponseWriter.
	if err := framer.WriteSettings(http2.Setting{ID: http2.SettingInitialWindowSize, Val: 1}); err != nil {
		t.Fatal(err)
	}
	var header bytes.Buffer
	encoder := hpack.NewEncoder(&header)
	completionID := func(stream uint32) string { return t.Name() + "/" + strconv.FormatUint(uint64(stream), 10) }
	pause := func(stream uint32, path, timeout string) {
		t.Helper()
		header.Reset()
		for _, field := range []hpack.HeaderField{
			{Name: ":method", Value: http.MethodPost}, {Name: ":scheme", Value: "http"},
			{Name: ":authority", Value: addr}, {Name: ":path", Value: path},
			{Name: "content-type", Value: "application/connect+proto"},
			{Name: "connect-protocol-version", Value: "1"},
			{Name: strings.ToLower(backupCompletionHeader), Value: completionID(stream)},
		} {
			if err := encoder.WriteField(field); err != nil {
				t.Fatal(err)
			}
		}
		if timeout != "" {
			if err := encoder.WriteField(hpack.HeaderField{Name: "connect-timeout-ms", Value: timeout}); err != nil {
				t.Fatal(err)
			}
		}
		if err := framer.WriteHeaders(http2.HeadersFrameParam{StreamID: stream, BlockFragment: header.Bytes(), EndHeaders: true}); err != nil {
			t.Fatal(err)
		}
		if err := framer.WriteData(stream, true, make([]byte, 5)); err != nil {
			t.Fatal(err)
		}
		for {
			frame, err := framer.ReadFrame()
			if err != nil {
				t.Fatal(err)
			}
			switch f := frame.(type) {
			case *http2.SettingsFrame:
				if !f.IsAck() {
					if err := framer.WriteSettingsAck(); err != nil {
						t.Fatal(err)
					}
				}
			case *http2.RSTStreamFrame:
				t.Fatalf("backup stream reset before flow control blocked its write: %v", f.ErrCode)
			case *http2.DataFrame:
				if f.StreamID != stream || len(f.Data()) != 1 || f.StreamEnded() {
					t.Fatalf("backup did not stop at the flow-control limit on stream %d: %v", stream, f)
				}
				return
			}
		}
	}
	waitForPins := func(want uint64) time.Duration {
		t.Helper()
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		for {
			sample := data.GraphStore().StorageObservation()
			if sample.GraphReadViews == want {
				if (want == 0) != (sample.GraphOldestPinnedGenerationAge == 0) {
					t.Fatalf("graph views %d report pin age %v", want, sample.GraphOldestPinnedGenerationAge)
				}
				return sample.GraphOldestPinnedGenerationAge
			}
			select {
			case <-ctx.Done():
				t.Fatalf("graph read views = %d, want %d: %v", sample.GraphReadViews, want, ctx.Err())
			case <-tick.C:
			}
		}
	}
	waitForResets := func(streams ...uint32) {
		t.Helper()
		pending := make(map[uint32]bool, len(streams))
		for _, id := range streams {
			pending[id] = true
		}
		for len(pending) != 0 {
			frame, err := framer.ReadFrame()
			if err != nil {
				t.Fatalf("waiting for server resets for %v: %v", pending, err)
			}
			switch f := frame.(type) {
			case *http2.RSTStreamFrame:
				if !pending[f.StreamID] {
					t.Fatalf("unexpected stream reset: %v", f)
				}
				delete(pending, f.StreamID)
			case *http2.DataFrame:
				t.Fatalf("server advanced a stalled stream without flow credit: %v", f)
			}
		}
	}
	waitForHandlers := func(streams ...uint32) {
		t.Helper()
		pending := make(map[string]bool, len(streams))
		for _, stream := range streams {
			pending[completionID(stream)] = true
		}
		for len(pending) != 0 {
			select {
			case id := <-completed:
				if !pending[id] {
					t.Fatalf("unexpected completed backup handler %q, waiting for %v", id, pending)
				}
				delete(pending, id)
			case <-ctx.Done():
				t.Fatalf("waiting for backup handler cleanup for %v: %v", pending, ctx.Err())
			}
		}
	}
	checkBackupCredit := func() {
		t.Helper()
		request := connect.NewRequest(&pb.BackupSnapshotRequest{})
		request.Header().Set(backupCompletionHeader, completionID(0))
		resumed, err := raw.BackupSnapshot(ctx, request)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resumed.Close() }()
		if !resumed.Receive() || resumed.Msg().GetVertex().GetKey() != "held-by-wire-backup" || resumed.Receive() || resumed.Err() != nil {
			t.Fatal("next backup did not reuse the released stream's credit", resumed.Err())
		}
		waitForHandlers(0)
	}
	const procedure = graphv1connect.LanternServiceBackupSnapshotProcedure
	pause(1, procedure, "")
	pause(3, "/browser"+procedure, "")
	oldest := waitForPins(2)
	stream, err := raw.BackupSnapshot(ctx, connect.NewRequest(&pb.BackupSnapshotRequest{}))
	if err == nil {
		defer func() { _ = stream.Close() }()
		if stream.Receive() {
			t.Fatal("saturated backup returned a graph record")
		}
		err = stream.Err()
	}
	if connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("saturated backup returned %v", err)
	}
	if !clientCancels {
		// Keep the TCP connection and both client streams open. Only the
		// server's deadlines can release these cuts and their two credits.
		waitForResets(1, 3)
		waitForPins(0)
		waitForHandlers(1, 3)
		checkBackupCredit()
		// The earlier negotiated deadline must also interrupt the same writer.
		// Observe it before the configured two-second limit could fire.
		pause(5, procedure, "350")
		waitForPins(1)
		if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		waitForResets(5)
		waitForPins(0)
		waitForHandlers(5)
		checkBackupCredit()
		return
	}
	if err := framer.WriteRSTStream(1, http2.ErrCodeCancel); err != nil {
		t.Fatal(err)
	}
	waitForHandlers(1)
	if age := waitForPins(1); age < oldest {
		t.Fatalf("closing one backup reset the shared generation's age: %v, previously %v", age, oldest)
	}
	checkBackupCredit()
	if err := framer.WriteRSTStream(3, http2.ErrCodeCancel); err != nil {
		t.Fatal(err)
	}
	waitForPins(0)
	waitForHandlers(3)
}
