package provider

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	"google.golang.org/protobuf/proto"
)

func TestProtectedMetricsRequiresLocalOperatorBoundary(t *testing.T) {
	data := securityDataFixture(t)
	runtime := &SecurityRuntime{mode: "oidc", data: data}
	cert := runtimeCertified{valid: true, runtime: data}
	listener := &LanternListener{publicRuntime: runtime}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, config := range []ObservabilityConfig{
		{MetricsAddr: ":9090"}, {MetricsAddr: "0.0.0.0:9090"}, {MetricsAddr: "localhost:9090"}, {EnablePprof: true},
	} {
		if _, err := NewServingMetricsServer(config, prometheus.NewRegistry(), nil, logger, cert, listener); err == nil {
			t.Fatal("unprotected diagnostic listener accepted", config)
		}
	}
	if _, err := NewServingMetricsServer(ObservabilityConfig{MetricsAddr: "127.0.0.1:9090"}, prometheus.NewRegistry(), nil, logger, cert, listener); err != nil {
		t.Fatal(err)
	}
	if _, err := NewServingMetricsServer(ObservabilityConfig{}, prometheus.NewRegistry(), nil, logger, runtimeCertified{}, listener); err == nil {
		t.Fatal("uncertified metrics accepted")
	}
	if _, err := NewServingMetricsServer(ObservabilityConfig{}, prometheus.NewRegistry(), nil, logger, cert, &LanternListener{}); err == nil {
		t.Fatal("metrics accepted an uncertified transport")
	}
}

func TestProtectedMetricsExposition(t *testing.T) {
	data := securityDataFixture(t)
	runtime := &SecurityRuntime{mode: "oidc", data: data}
	registry := prometheus.NewRegistry()
	counter := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "lantern_test_calls_total", Help: "test requests"}, []string{"result"})
	registry.MustRegister(counter)
	const label = "成功\"\\\n"
	counter.WithLabelValues(label).Add(2)
	server, err := NewServingMetricsServer(ObservabilityConfig{MetricsAddr: "127.0.0.1:0"}, registry, nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)), runtimeCertified{valid: true, runtime: data}, &LanternListener{publicRuntime: runtime})
	if err != nil {
		t.Fatal(err)
	}
	endpoint := httptest.NewServer(server.(*httpMetricsServer).srv.Handler)
	defer endpoint.Close()
	resp, err := endpoint.Client().Get(endpoint.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer func(closeOwned func() error) {
		if err := closeOwned(); err != nil {
			t.Error("close metrics response", err)
		}
	}(resp.Body.Close)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("metrics status = %s", resp.Status)
	}
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	refused := families["lantern_public_output_request_capacity_refusals_total"]
	if refused == nil || len(refused.Metric) != 1 || refused.Metric[0].GetCounter() == nil || len(refused.Metric[0].Label) != 0 {
		t.Fatal("missing unlabelled public output capacity counter")
	}
	if families["lantern_off_public_work_active_http_owners"] != nil ||
		families["lantern_off_public_work_reserved_logical_bytes"] != nil ||
		families["lantern_off_public_work_capacity_refusals_total"] != nil {
		t.Fatal("protected metrics exposed an OFF public work pool")
	}
	family := families["lantern_test_calls_total"]
	if family == nil || len(family.Metric) != 1 || family.Metric[0].GetCounter().GetValue() != 2 || len(family.Metric[0].Label) != 1 || family.Metric[0].Label[0].GetValue() != label {
		t.Fatalf("metrics exposition did not round-trip: %v", family)
	}
}

type heldPublicMetricsWriter struct {
	http.ResponseWriter
	ctx     context.Context
	entered chan struct{}
	resume  <-chan struct{}
}

func (w *heldPublicMetricsWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *heldPublicMetricsWriter) Write(body []byte) (int, error) {
	if w.entered != nil {
		close(w.entered)
		w.entered = nil
		select {
		case <-w.resume:
		case <-w.ctx.Done():
			return 0, w.ctx.Err()
		}
	}
	return w.ResponseWriter.Write(body)
}

func TestServingMetricsExposeSharedOFFPublicWork(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	data := securityDataFixture(t)
	runtime, cleanup, err := NewSecurityRuntime(ctx, SecurityConfig{Mode: "off"}, data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	limits := NetConfig{MaxRecvMsgBytes: watchChangesReadBytes, MaxSendMsgBytes: 4 << 20}
	primary := data.Executor()
	cert, err := NewRuntimeCertified(data, primary, data.Replication(), limits)
	if err != nil {
		t.Fatal(err)
	}
	logOwner := newServingLogger(ObservabilityConfig{}, io.Discard)
	logging, err := NewManagedLogRuntime(ctx, runtime, logOwner)
	if err != nil {
		t.Fatal(err)
	}
	logger := logOwner.logger
	slow := NewSlowRPCInterceptor(0, logger)
	operational := operationalPublicTestCertification(t, runtime, primary, slow, cert)
	public, err := NewPublicSecurityCertified(runtime, TLSConfig{}, nil, data, primary, cert, logging, operational)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(nil)
	t.Cleanup(server.Close)
	changes := ChangeConfig{Enabled: true, Options: dataruntime.ChangeServiceOptions{
		CursorKeys: []dataruntime.ChangeCursorKey{{Version: 1, Key: [32]byte{7}}}, CurrentKeyVersion: 1,
	}}
	listener, err := NewPublicLanternListener(server.Listener, limits, TLSConfig{}, ObservabilityConfig{}, CORSConfig{},
		primary, runtime, changes, operational.validator, operational.rate, nil, nil, slow, NewHealthChecker(), logger, public, operational.recovery)
	if err != nil {
		t.Fatal(err)
	}
	pool := listener.publicData
	pool.maxBytes = 8 << 20
	metrics, err := NewServingMetricsServer(ObservabilityConfig{MetricsAddr: "127.0.0.1:0"}, prometheus.NewRegistry(), nil, logger, cert, listener)
	if err != nil {
		t.Fatal(err)
	}
	witness := &pb.Vertex{Key: "metrics:value", Value: &pb.Vertex_Bytes{Bytes: bytes.Repeat([]byte{7}, 32<<10)}}
	if _, err := primary.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: witness}); err != nil {
		t.Fatal(err)
	}
	type workSample struct{ active, reserved, refusals uint64 }
	scrape := func() workSample {
		t.Helper()
		rec := httptest.NewRecorder()
		metrics.(*httpMetricsServer).srv.Handler.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/metrics", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("metrics status = %d: %s", rec.Code, rec.Body)
		}
		parser := expfmt.NewTextParser(model.UTF8Validation)
		families, err := parser.TextToMetricFamilies(rec.Body)
		if err != nil {
			t.Fatal(err)
		}
		series := func(name string, counter bool) uint64 {
			t.Helper()
			family := families["lantern_off_public_work_"+name]
			if family == nil || len(family.Metric) != 1 || len(family.Metric[0].GetLabel()) != 0 {
				t.Fatalf("missing single unlabeled OFF work series %s: %v", name, family)
			}
			metric := family.Metric[0]
			if counter && metric.GetCounter() != nil {
				return uint64(metric.GetCounter().GetValue())
			}
			if !counter && metric.GetGauge() != nil {
				return uint64(metric.GetGauge().GetValue())
			}
			t.Fatalf("wrong metric type for %s: %v", name, family)
			return 0
		}
		return workSample{series("active_http_owners", false), series("reserved_logical_bytes", false), series("capacity_refusals_total", true)}
	}
	check := func(want workSample) {
		t.Helper()
		if got := scrape(); got != want {
			t.Fatalf("OFF public work = %+v, want %+v", got, want)
		}
	}
	check(workSample{})

	const requestID = "X-Lantern-Test-Public-Work"
	entered, resume, returned := make(chan struct{}), make(chan struct{}), make(chan string, 4)
	server.Config = listener.Server()
	handler := server.Config.Handler
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if id := req.Header.Get(requestID); id != "" {
			defer func() { returned <- id }()
			if id == "data" {
				w = &heldPublicMetricsWriter{ResponseWriter: w, ctx: req.Context(), entered: entered, resume: resume}
			}
		}
		handler.ServeHTTP(w, req)
	})
	server.Start()
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	client := &http.Client{Transport: &http.Transport{Protocols: protocols}}
	defer client.CloseIdleConnections()
	get := graphv1connect.NewLanternServiceClient(client, server.URL)
	getBrowser := graphv1connect.NewLanternServiceClient(client, server.URL+"/browser")
	watch := graphv1connect.NewLanternChangeServiceClient(client, server.URL)
	watchBrowser := graphv1connect.NewLanternChangeServiceClient(client, server.URL+"/browser")
	getReq := connect.NewRequest(&pb.GetVertexRequest{Key: witness.GetKey()})
	getReq.Header().Set(requestID, "data")
	minimumDataBytes := pool.inputCharge(proto.Size(getReq.Msg)) + publicDataEncodingScratch +
		publicDataEncodingMultiplier*uint64(proto.Size(&pb.GetVertexResponse{Vertex: witness})) + uint64(len(witness.GetBytes()))
	dataDone := make(chan struct{})
	var dataResponse *connect.Response[pb.GetVertexResponse]
	var dataErr error
	go func() {
		defer close(dataDone)
		dataResponse, dataErr = get.GetVertex(ctx, getReq)
	}()
	select {
	case <-entered:
	case <-dataDone:
		t.Fatalf("Data did not reach the transport barrier: %v", dataErr)
	case <-ctx.Done():
		t.Fatal("Data did not reach the transport barrier", ctx.Err())
	}
	dataOnly := scrape()
	if dataOnly.active != 1 || dataOnly.reserved < minimumDataBytes || dataOnly.refusals != 0 {
		t.Fatalf("writing Data lost its detached or encoding credit: %+v, minimum bytes %d", dataOnly, minimumDataBytes)
	}
	start := func() *connect.Request[pb.WatchChangesRequest] {
		return connect.NewRequest(&pb.WatchChangesRequest{Bootstrap: true, Projection: pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY})
	}
	watchReq := start()
	watchReq.Header().Set(requestID, "watch")
	stream, err := watchBrowser.WatchChanges(ctx, watchReq)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	if !stream.Receive() || !stream.Msg().GetBootstrap() || len(stream.Msg().GetCursor()) == 0 {
		t.Fatal("browser Watch did not acquire its live queue", stream.Err())
	}
	queueBytes, err := mutationlog.LiveQueueBytes((mutationlog.Options{}).EffectiveSubscriberBuffer())
	if err != nil {
		t.Fatal(err)
	}
	watchBytes := 2*publicDataDecodeCharge(watchChangesReadBytes) + queueBytes + publicDataEncodingScratch +
		publicDataEncodingMultiplier*uint64(proto.Size(stream.Msg()))
	mixed := workSample{active: 2, reserved: dataOnly.reserved + watchBytes}
	check(mixed)

	pool.mu.Lock()
	pool.maxBytes = mixed.reserved
	pool.mu.Unlock()
	if _, err := getBrowser.GetVertex(ctx, connect.NewRequest(&pb.GetVertexRequest{Key: witness.GetKey()})); connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("browser Data used a separate pool under joint load: %v", err)
	}
	denied, err := watch.WatchChanges(ctx, start())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = denied.Close() }()
	if denied.Receive() || connect.CodeOf(denied.Err()) != connect.CodeResourceExhausted {
		t.Fatalf("API Watch used a separate pool under joint load: %v", denied.Err())
	}
	mixed.refusals = 2
	check(mixed)

	waitReturn := func(want string) {
		t.Helper()
		select {
		case got := <-returned:
			if got != want {
				t.Fatalf("HTTP handler %q returned, want %q", got, want)
			}
		case <-ctx.Done():
			t.Fatalf("HTTP handler %q did not return: %v", want, ctx.Err())
		}
	}
	close(resume)
	waitReturn("data")
	select {
	case <-dataDone:
		if dataErr != nil || dataResponse.Msg.GetVertex().GetKey() != witness.GetKey() ||
			!bytes.Equal(dataResponse.Msg.GetVertex().GetBytes(), witness.GetBytes()) {
			t.Fatal("admitted Data did not finish with its detached value", dataErr)
		}
	case <-ctx.Done():
		t.Fatal("admitted Data did not finish", ctx.Err())
	}
	check(workSample{active: 1, reserved: watchBytes, refusals: 2})
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	waitReturn("watch")
	check(workSample{refusals: 2})
}
