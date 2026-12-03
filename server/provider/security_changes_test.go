package provider

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/service"
)

type changeDeadlineWriter struct {
	*httptest.ResponseRecorder
	deadlines     []time.Time
	readDeadlines []time.Time
}

func (w *changeDeadlineWriter) SetWriteDeadline(deadline time.Time) error {
	w.deadlines = append(w.deadlines, deadline)
	return nil
}

func (w *changeDeadlineWriter) SetReadDeadline(deadline time.Time) error {
	w.readDeadlines = append(w.readDeadlines, deadline)
	return nil
}

func TestSecurityChangesRequireTransportWriteDeadline(t *testing.T) {
	runtime := &SecurityRuntime{mode: "off", now: time.Now}
	req := httptest.NewRequest(http.MethodPost, "/graph.v1.LanternChangeService/WatchChanges", nil)
	called := false
	handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		called = true
		if deadline, exists := req.Context().Deadline(); !exists || time.Until(deadline) > 28*time.Second {
			t.Fatal("handler lacks bounded stream lifetime")
		}
		w.WriteHeader(http.StatusOK)
	})
	w := &changeDeadlineWriter{ResponseRecorder: httptest.NewRecorder()}
	runtime.serveBoundedChanges(w, req, handler)
	if !called || len(w.deadlines) != 1 || w.deadlines[0].IsZero() {
		t.Fatal("transport deadline must remain active for the final flush", w.deadlines)
	}
	called = false
	unsupported := httptest.NewRecorder()
	runtime.serveBoundedChanges(unsupported, req, handler)
	if called || unsupported.Code != http.StatusServiceUnavailable {
		t.Fatal("unsupported transport silently enabled an unbounded stream")
	}
	runtime.mode = "oidc"
	w = &changeDeadlineWriter{ResponseRecorder: httptest.NewRecorder()}
	runtime.serveBoundedChanges(w, req, handler)
	if called || len(w.deadlines) != 0 || w.Code != http.StatusServiceUnavailable {
		t.Fatal("OIDC stream deadline fabricated admission")
	}
}

func TestSecurityChangesReserveTerminalTimeWithinOffWindow(t *testing.T) {
	runtime := &SecurityRuntime{mode: "off", now: time.Now}
	req := httptest.NewRequest(http.MethodPost, "/changes", nil)
	writer := &changeDeadlineWriter{ResponseRecorder: httptest.NewRecorder()}
	started := time.Now()
	runtime.serveBoundedChanges(writer, req, http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		deadline, exists := req.Context().Deadline()
		if !exists || len(writer.deadlines) != 1 || len(writer.readDeadlines) != 1 || !writer.readDeadlines[0].Equal(deadline) {
			t.Fatal("missing bounded OFF transport/context")
		}
		hard := writer.deadlines[0]
		if hard.Sub(started) > 28*time.Second+10*time.Millisecond || hard.Sub(deadline) != 100*time.Millisecond {
			t.Fatal("OFF window extended or terminal budget lost")
		}
	}))
	if len(writer.deadlines) != 1 {
		t.Fatal("transport deadline changed before the final flush", writer.deadlines)
	}
}

func TestSecurityChangesShareOFFDataBytesOverHTTP2(t *testing.T) {
	cache := NewGraphCache(CacheConfig{CacheSettings: CacheSettings{TTL: time.Hour}}, SearchConfig{})
	data, err := service.OpenGraphDatabase(t.Context(), filepath.Join(t.TempDir(), "data"), hlc.NodeID{9}, cache, mutationlog.Options{Capacity: 16}, "namespaced-v1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = data.Close() })
	runtime, closeRuntime, err := NewSecurityRuntime(t.Context(), SecurityConfig{Mode: "off"}, data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeRuntime)
	admission := newPublicDataAdmission(watchChangesReadBytes)
	admission.maxActive = 1
	watchBase := 2*publicDataDecodeCharge(watchChangesReadBytes) + publicDataEncodingScratch
	combined := watchBase + admission.decodeCharge + publicDataEncodingScratch
	admission.maxBytes = combined
	configs := service.ChangeServiceOptions{
		CursorKeys: []service.ChangeCursorKey{{Version: 1, Key: [32]byte{7}}}, CurrentKeyVersion: 1,
	}
	initialized := make(chan struct{}, 8)
	initializer := connect.WithRequestInitializer(func(connect.Spec, any) error {
		initialized <- struct{}{}
		return nil
	})
	mux := http.NewServeMux()
	for _, browser := range []bool{false, true} {
		path, handler, err := runtime.changeHTTPHandler(data.Executor(), configs, admission, browser, initializer)
		if err != nil {
			t.Fatal(err)
		}
		mux.Handle(path, handler)
	}
	mux.Handle(graphv1connect.LanternServiceGetVerticesProcedure, admission.handler(admittedPublicDataFixture{}))
	returned := make(chan string, 8)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := r.Header.Get("Test-Request")
		defer func() { returned <- name }()
		if name == "partial" {
			// Only the server context expires. No caller cancellation or EOF
			// can unblock Connect's read before this owned transport deadline.
			ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
			defer cancel()
			r = r.WithContext(ctx)
		}
		mux.ServeHTTP(w, r)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	waitReturn := func(want string) {
		t.Helper()
		select {
		case got := <-returned:
			if got != want {
				t.Fatalf("handler returned for %q, want %q", got, want)
			}
		case <-ctx.Done():
			t.Fatalf("handler for %q did not refund credit: %v", want, ctx.Err())
		}
	}
	body, writer := io.Pipe()
	defer func() { _ = writer.Close() }()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+graphv1connect.LanternChangeServiceWatchChangesProcedure, body)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/grpc")
	request.Header.Set("Test-Request", "partial")
	go func() {
		if response, err := server.Client().Do(request); err == nil {
			_ = response.Body.Close()
		}
	}()
	select {
	case <-initialized:
	case <-ctx.Done():
		t.Fatal("Watch with a blocked body never reached Connect", ctx.Err())
	}

	lantern := graphv1connect.NewLanternServiceClient(server.Client(), server.URL)
	get := connect.NewRequest(&pb.GetVerticesRequest{})
	get.Header().Set("Test-Request", "data")
	if _, err := lantern.GetVertices(ctx, get); err != nil {
		t.Fatal("Watch consumed the separate Data request slot", err)
	}
	waitReturn("data")
	browser := graphv1connect.NewLanternChangeServiceClient(server.Client(), server.URL+"/browser", connect.WithGRPCWeb())
	watch := func(name string, want connect.Code) {
		t.Helper()
		start := connect.NewRequest(&pb.WatchChangesRequest{Bootstrap: true, Projection: pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY})
		start.Header().Set("Test-Request", name)
		stream, err := browser.WatchChanges(ctx, start)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = stream.Close() }()
		if want != 0 {
			if stream.Receive() || connect.CodeOf(stream.Err()) != want {
				t.Fatalf("%s received a response or wrong refusal: %v", name, stream.Err())
			}
		} else if !stream.Receive() || !stream.Msg().GetBootstrap() || len(stream.Msg().GetCursor()) == 0 {
			t.Fatalf("%s did not reach the normal WatchChanges stream: %v", name, stream.Err())
		}
	}
	watch("saturated", connect.CodeResourceExhausted)
	waitReturn("saturated")
	if len(initialized) != 0 {
		t.Fatal("refused Watch reached request decode")
	}
	waitReturn("partial")
	admission.mu.Lock()
	if admission.bytes != 0 || admission.active != 0 {
		t.Errorf("partial request left %d bytes and %d Data slots", admission.bytes, admission.active)
	}
	admission.maxBytes = watchBase
	admission.mu.Unlock()
	watch("encode", connect.CodeResourceExhausted)
	waitReturn("encode")
	if len(initialized) != 2 {
		t.Fatal("encoding refusal occurred before the admitted request was decoded")
	}
	admission.mu.Lock()
	admission.maxBytes = combined
	admission.mu.Unlock()
	watch("accepted", 0)
	waitReturn("accepted")
	admission.mu.Lock()
	defer admission.mu.Unlock()
	if admission.active != 0 || admission.bytes != 0 {
		t.Fatalf("Watch left %d bytes and %d Data slots", admission.bytes, admission.active)
	}
}
