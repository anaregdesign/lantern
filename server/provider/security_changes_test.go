package provider

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/service"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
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
	logOptions := mutationlog.Options{Capacity: 16}
	queueBytes, err := mutationlog.LiveQueueBytes(logOptions.EffectiveSubscriberBuffer())
	if err != nil {
		t.Fatal(err)
	}
	data, err := service.OpenGraphDatabase(t.Context(), filepath.Join(t.TempDir(), "data"), hlc.NodeID{9}, cache, logOptions, "namespaced-v1")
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
	watchBase := 2*publicDataDecodeCharge(watchChangesReadBytes) + publicDataEncodingScratch
	combined := watchBase + queueBytes + admission.decodeCharge + publicDataEncodingScratch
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
		t.Fatal("Watch consumed the remaining Data request credit", err)
	}
	waitReturn("data")
	browser := graphv1connect.NewLanternChangeServiceClient(server.Client(), server.URL+"/browser", connect.WithGRPCWeb())
	watch := func(name string, want connect.Code) error {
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
		return stream.Err()
	}
	watch("saturated", connect.CodeResourceExhausted)
	waitReturn("saturated")
	if len(initialized) != 0 {
		t.Fatal("refused Watch reached request decode")
	}
	waitReturn("partial")
	admission.mu.Lock()
	if admission.bytes != 0 || admission.active != 0 {
		t.Errorf("partial request left %d bytes and %d requests", admission.bytes, admission.active)
	}
	admission.maxBytes = watchBase
	admission.mu.Unlock()
	if err := watch("queue", connect.CodeResourceExhausted); !strings.Contains(err.Error(), "change stream capacity exhausted") {
		t.Fatalf("the OFF request did not use the shared queue reservation before encoding: %v", err)
	}
	waitReturn("queue")
	for len(initialized) > 0 {
		<-initialized
	}
	admission.mu.Lock()
	admission.maxBytes = watchBase + queueBytes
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

	valueWatch := func(name string, cursor []byte) *connect.ServerStreamForClient[pb.WatchChangesResponse] {
		t.Helper()
		start := connect.NewRequest(&pb.WatchChangesRequest{
			Prefix: "value:", Bootstrap: cursor == nil, Cursor: cursor, Projection: pb.ChangeProjection_CHANGE_PROJECTION_VALUE,
		})
		start.Header().Set("Test-Request", name)
		stream, err := browser.WatchChanges(ctx, start)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = stream.Close() })
		return stream
	}
	limited := valueWatch("value refused", nil)
	if !limited.Receive() || !limited.Msg().GetBootstrap() || len(limited.Msg().GetCursor()) == 0 {
		t.Fatal("VALUE bootstrap did not reach the normal stream", limited.Err())
	}
	checkpoint := bytes.Clone(limited.Msg().GetCursor())
	payload := bytes.Repeat([]byte{7}, 512<<10)
	if _, err := data.Executor().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "data:value:one", Value: &pb.Vertex_Bytes{Bytes: payload}}}); err != nil {
		t.Fatal(err)
	}
	for limited.Receive() {
		if len(limited.Msg().GetInvalidations()) != 0 {
			t.Fatal("refused attachment reached the stream")
		}
	}
	if err := limited.Err(); connect.CodeOf(err) != connect.CodeResourceExhausted || !strings.Contains(err.Error(), "response materialization") {
		t.Fatalf("attachment was not refused before encoding: %v", err)
	}
	waitReturn("value refused")
	admission.mu.Lock()
	admission.maxBytes = publicDataPoolBytes
	admission.mu.Unlock()
	resumed := valueWatch("value resumed", checkpoint)
	for resumed.Receive() && len(resumed.Msg().GetInvalidations()) == 0 {
	}
	frame := resumed.Msg()
	if items := frame.GetInvalidations(); resumed.Err() != nil || len(items) != 1 || items[0].GetVertexKey() != "value:one" ||
		!bytes.Equal(items[0].GetVertex().GetBytes(), payload) || len(frame.GetCursor()) == 0 {
		t.Fatal("resumed stream lost exact value or progress", resumed.Err())
	}
	_ = resumed.Close()
	waitReturn("value resumed")

	// Both OFF aliases can borrow the same transport pool for more than eight
	// concurrent idle Watch calls, including their entire queue accounting.
	api := graphv1connect.NewLanternChangeServiceClient(server.Client(), server.URL)
	idle := make([]*connect.ServerStreamForClient[pb.WatchChangesResponse], 9)
	for i := range idle {
		for len(initialized) > 0 {
			<-initialized
		}
		watchClient := api
		if i%2 != 0 {
			watchClient = browser
		}
		start := connect.NewRequest(&pb.WatchChangesRequest{Bootstrap: true, Projection: pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY})
		start.Header().Set("Test-Request", fmt.Sprintf("idle-%d", i))
		stream, err := watchClient.WatchChanges(ctx, start)
		if err != nil || !stream.Receive() || !stream.Msg().GetBootstrap() {
			if err == nil {
				err = stream.Err()
			}
			t.Fatalf("OFF Watch stream %d refused below the shared physical byte cap: %v", i, err)
		}
		idle[i] = stream
		t.Cleanup(func() { _ = stream.Close() })
	}
	admission.mu.Lock()
	if admission.active != uint64(len(idle)) || admission.bytes < uint64(len(idle))*(watchBase+queueBytes) {
		t.Errorf("idle Watch reservations left %d active and %d bytes", admission.active, admission.bytes)
	}
	admission.mu.Unlock()
	for i, stream := range idle {
		_ = stream.Close()
		waitReturn(fmt.Sprintf("idle-%d", i))
	}

	admission.mu.Lock()
	defer admission.mu.Unlock()
	if admission.active != 0 || admission.bytes != 0 {
		t.Fatalf("Watch left %d bytes and %d requests", admission.bytes, admission.active)
	}
}

type holdChangeBootstrap struct{ release <-chan struct{} }

func (holdChangeBootstrap) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc { return next }
func (holdChangeBootstrap) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}
func (h holdChangeBootstrap) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		return next(ctx, heldChangeBootstrapConn{StreamingHandlerConn: conn, ctx: ctx, release: h.release})
	}
}

type heldChangeBootstrapConn struct {
	connect.StreamingHandlerConn
	ctx     context.Context
	release <-chan struct{}
}

func (c heldChangeBootstrapConn) Send(message any) error {
	if err := c.StreamingHandlerConn.Send(message); err != nil {
		return err
	}
	if frame, ok := message.(*pb.WatchChangesResponse); ok && frame.GetBootstrap() {
		select {
		case <-c.ctx.Done():
			return c.ctx.Err()
		case <-c.release:
		}
	}
	return nil
}

func TestSecurityChangesNativeLiveLossPreservesOpaqueResumeOverHTTP2(t *testing.T) {
	for _, tc := range []struct {
		name             string
		capacity, buffer int
		wantGap          bool
	}{
		{name: "queue full while history is retained", capacity: 16, buffer: 1},
		{name: "oldest ticket evicted with queue space", capacity: 2, buffer: 16, wantGap: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cache := NewGraphCache(CacheConfig{CacheSettings: CacheSettings{TTL: time.Hour}}, SearchConfig{})
			data, err := service.OpenGraphDatabase(ctx, filepath.Join(t.TempDir(), "data"), hlc.NodeID{9}, cache, mutationlog.Options{
				Capacity: tc.capacity, SubscriberBuffer: tc.buffer,
			}, "namespaced-v1")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = data.Close() })
			runtime, closeRuntime, err := NewSecurityRuntime(ctx, SecurityConfig{Mode: "off"}, data)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(closeRuntime)
			release := make(chan struct{})
			defer func() {
				select {
				case <-release:
				default:
					close(release)
				}
			}()
			_, handler, err := runtime.PublicChangeHTTPHandler(data.Executor(), service.ChangeServiceOptions{
				CursorKeys: []service.ChangeCursorKey{{Version: 1, Key: [32]byte{7}}}, CurrentKeyVersion: 1,
			}, connect.WithInterceptors(holdChangeBootstrap{release: release}))
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewUnstartedServer(handler)
			server.EnableHTTP2 = true
			server.StartTLS()
			t.Cleanup(server.Close)
			client := graphv1connect.NewLanternChangeServiceClient(server.Client(), server.URL)
			watch := func(prefix string, cursor []byte) *connect.ServerStreamForClient[pb.WatchChangesResponse] {
				t.Helper()
				stream, err := client.WatchChanges(ctx, connect.NewRequest(&pb.WatchChangesRequest{
					Prefix: prefix, Bootstrap: cursor == nil, Cursor: cursor, Projection: pb.ChangeProjection_CHANGE_PROJECTION_VALUE,
				}))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = stream.Close() })
				return stream
			}
			active := watch("watched:", nil)
			if !active.Receive() || !active.Msg().GetBootstrap() || len(active.Msg().GetCursor()) == 0 {
				t.Fatal("bootstrap never sent its opaque cursor", active.Err())
			}
			cursor := bytes.Clone(active.Msg().GetCursor())
			// The server has sent its checkpoint but cannot take another frame.
			// The relay dispatch's one-slot handoff makes overflow deterministic
			// before these commits finish even with the forwarder's extra slot.
			for i := range 8 {
				key := fmt.Sprintf("watched:%d", i)
				if i == 1 {
					key = "watched:0" // replay's first invalidation samples the newer current image
				}
				if i == 2 {
					key = "hidden:2"
				}
				if _, err := data.Executor().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
					Key: "data:" + key, Value: &pb.Vertex_Int64{Int64: int64(i)},
				}}); err != nil {
					t.Fatal(err)
				}
			}
			close(release)
			if active.Receive() || connect.CodeOf(active.Err()) != connect.CodeUnavailable {
				t.Fatalf("live loss should close with an explicit retryable status without advancing the cursor: %v", active.Err())
			}
			wrongScope := watch("wrong:", cursor)
			if wrongScope.Receive() || connect.CodeOf(wrongScope.Err()) != connect.CodeFailedPrecondition {
				t.Fatalf("changed request scope accepted this cursor: %v", wrongScope.Err())
			}
			resumed := watch("watched:", cursor)
			if tc.wantGap {
				if resumed.Receive() || connect.CodeOf(resumed.Err()) != connect.CodeFailedPrecondition {
					t.Fatalf("authenticated resume did not prove the missing retained history: %v", resumed.Err())
				}
				return
			}
			for _, want := range []int{0, 0, 3, 4, 5, 6, 7} {
				if !resumed.Receive() {
					t.Fatalf("opaque resume lost a retained invalidation: %v", resumed.Err())
				}
				frame := resumed.Msg()
				items := frame.GetInvalidations()
				value := int64(want)
				if want == 0 {
					value = 1
				}
				if frame.GetBootstrap() || len(frame.GetCursor()) == 0 || len(items) != 1 || items[0].GetVertexKey() != fmt.Sprintf("watched:%d", want) ||
					items[0].GetVertex() == nil || items[0].GetVertex().GetInt64() != value {
					t.Fatalf("resumed wrong identity/current-image pair for %d: %v", want, frame)
				}
			}
		})
	}
}

func TestSecurityChangesStoredEdgeImagesUseHTTPWorkspace(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	config, err := NewConfig([]string{
		"LANTERN_STRICT_CONFIG=true", "LANTERN_DATA_DIR=" + t.TempDir(),
		"LANTERN_MAX_KEY_LEN=65536", "LANTERN_SEARCH_ENABLED=false",
	})
	if err != nil {
		t.Fatal(err)
	}
	data, closeData, err := NewServingRuntime(config.Receipts, config.Cache, config.Search,
		config.MutationLog, config.Replication, config.Backup, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeData)
	primary := data.Executor()
	if _, err := NewRuntimeCertified(data, primary, data.Replication(), config.Net); err != nil {
		t.Fatal(err)
	}
	public := primary.Public()
	db := data.GraphStore()
	origin := data.NodeID()

	baseDeadline := time.Now().Add(time.Hour).Truncate(time.Second)
	deadline := timestamppb.New(baseDeadline.Add(time.Hour))
	narrow := &pb.Edge{Tail: "watch:a", Head: "watch:b", Weight: 3, Expiration: timestamppb.New(baseDeadline)}
	wide := &pb.Edge{
		Tail:   "watch:left:" + strings.Repeat("segment\x00", 6<<10),
		Head:   "watch:right:" + strings.Repeat("segment\x00", 6<<10),
		Weight: 5, Expiration: timestamppb.New(baseDeadline),
	}
	// Seed through ordinary namespaced writes, outside the Watch transport allowance.
	if _, err := public.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
		{Key: narrow.GetTail()}, {Key: narrow.GetHead()}, {Key: wide.GetTail()}, {Key: wide.GetHead()},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := public.PutEdge(ctx, &pb.PutEdgeRequest{Edge: wide}); err != nil {
		t.Fatal(err)
	}

	security, closeSecurity, err := NewSecurityRuntime(ctx, config.Security, data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeSecurity)
	logOptions := mutationlog.Options{SubscriberBuffer: config.MutationLog.SubscriberBuffer}
	queue, err := mutationlog.LiveQueueBytes(logOptions.EffectiveSubscriberBuffer())
	if err != nil {
		t.Fatal(err)
	}
	admission := newPublicDataAdmission(watchChangesReadBytes)
	const headroom = 2 << 20
	admission.maxBytes = 2*publicDataDecodeCharge(watchChangesReadBytes) + publicDataEncodingScratch + queue + headroom
	path, handler, err := security.changeHTTPHandler(primary, service.ChangeServiceOptions{
		CursorKeys: []service.ChangeCursorKey{{Version: 1, Key: [32]byte{7}}}, CurrentKeyVersion: 1,
	}, admission, false)
	if err != nil {
		t.Fatal(err)
	}
	finished := make(chan struct{}, 1)
	mux := http.NewServeMux()
	mux.Handle(path, handler)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		defer func() { finished <- struct{}{} }()
		mux.ServeHTTP(w, req)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)
	client := graphv1connect.NewLanternChangeServiceClient(server.Client(), server.URL)
	watch := func(cursor []byte) *connect.ServerStreamForClient[pb.WatchChangesResponse] {
		t.Helper()
		stream, err := client.WatchChanges(ctx, connect.NewRequest(&pb.WatchChangesRequest{
			Prefix: "watch:", Bootstrap: cursor == nil, Cursor: cursor, Projection: pb.ChangeProjection_CHANGE_PROJECTION_VALUE,
		}))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = stream.Close() })
		return stream
	}
	nextVisible := func(stream *connect.ServerStreamForClient[pb.WatchChangesResponse]) *pb.WatchChangesResponse {
		for stream.Receive() {
			if len(stream.Msg().GetInvalidations()) != 0 {
				return stream.Msg()
			}
		}
		return nil
	}
	checkClosed := func(revision, seq uint64) {
		t.Helper()
		select {
		case <-finished:
		case <-ctx.Done():
			t.Fatal("Watch did not return its workspace and live queue", ctx.Err())
		}
		admission.mu.Lock()
		defer admission.mu.Unlock()
		if admission.bytes != 0 || admission.active != 0 {
			t.Fatalf("Watch left %d bytes and %d requests", admission.bytes, admission.active)
		}
		if gotRev, gotSeq, views := db.CommittedRevision(), primary.LocalSeq(origin), db.StorageObservation().GraphReadViews; gotRev != revision || gotSeq != seq || views != 0 {
			t.Fatalf("Watch changed revision/Origin or left a read pin: %d/%d/%d, want %d/%d/0", gotRev, gotSeq, views, revision, seq)
		}
	}
	limited := watch(nil)
	if !limited.Receive() || !limited.Msg().GetBootstrap() || len(limited.Msg().GetCursor()) == 0 {
		t.Fatal("bootstrap did not fit the Watch allowance", limited.Err())
	}
	if _, err := public.PutEdge(ctx, &pb.PutEdgeRequest{Edge: narrow}); err != nil {
		t.Fatal(err)
	}
	control := nextVisible(limited)
	if items := control.GetInvalidations(); len(items) != 1 || !proto.Equal(items[0].GetEdge(), narrow) || len(control.GetCursor()) == 0 {
		t.Fatal("narrow Edge did not fit the Watch allowance", limited.Err())
	}
	cursor := bytes.Clone(control.GetCursor())
	// The first item is held in the pending frame while the second is read.
	if _, err := public.AddEdges(ctx, &pb.AddEdgesRequest{Edges: []*pb.Edge{
		{Tail: narrow.GetTail(), Head: narrow.GetHead(), Weight: 2, Expiration: deadline},
		{Tail: wide.GetTail(), Head: wide.GetHead(), Weight: 7, Expiration: deadline},
	}}); err != nil {
		t.Fatal(err)
	}
	revision, seq := db.CommittedRevision(), primary.LocalSeq(origin)
	wantNarrow := &pb.Edge{Tail: narrow.GetTail(), Head: narrow.GetHead(), Weight: 5, Expiration: deadline}
	wantWide := &pb.Edge{Tail: wide.GetTail(), Head: wide.GetHead(), Weight: 12, Expiration: deadline}
	exact := func(frame *pb.WatchChangesResponse) bool {
		items := frame.GetInvalidations()
		if frame.GetBootstrap() || len(frame.GetCursor()) == 0 || len(items) != 2 {
			return false
		}
		for i, want := range []*pb.Edge{wantNarrow, wantWide} {
			if !proto.Equal(items[i].GetEdge(), want) || items[i].GetEdgeKey().GetTail() != want.GetTail() || items[i].GetEdgeKey().GetHead() != want.GetHead() {
				return false
			}
		}
		return true
	}
	if frame := nextVisible(limited); frame != nil {
		t.Fatalf("wide VALUE Edge bypassed read admission: exact=%t keys=%d binary encoding growth=%d allowance=%d",
			exact(frame), len(wide.GetTail())+len(wide.GetHead()), publicDataEncodingMultiplier*proto.Size(frame), headroom)
	}
	if err := limited.Err(); connect.CodeOf(err) != connect.CodeResourceExhausted || !strings.Contains(err.Error(), "response materialization") {
		t.Fatalf("wide Edge was not refused before encoding: %v", err)
	}
	checkClosed(revision, seq)

	admission.mu.Lock()
	admission.maxBytes = publicDataPoolBytes
	admission.mu.Unlock()
	resumed := watch(cursor)
	frame := nextVisible(resumed)
	if !exact(frame) || bytes.Equal(frame.GetCursor(), cursor) {
		t.Fatal("same opaque cursor lost Edge identities, folded values, TTL or progress", resumed.Err())
	}
	if growth := publicDataEncodingMultiplier * proto.Size(frame); growth > headroom {
		t.Fatalf("wide frame encoding alone would not fit the original allowance: %d > %d", growth, headroom)
	}
	_ = resumed.Close()
	checkClosed(revision, seq)
}

type valueWatchUsage struct{ requests, bytes, views uint64 }

type valueWatchWrite struct {
	valueWatchUsage
	raw uint64
}

type valueWatchWriteGate struct {
	sample  func() valueWatchUsage
	held    chan valueWatchWrite
	release chan struct{}
	raw     uint64 // Owned by the Watch handler's synchronous Send and Write.
}

func (g *valueWatchWriteGate) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc { return next }
func (g *valueWatchWriteGate) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}
func (g *valueWatchWriteGate) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		return next(ctx, valueWatchConn{StreamingHandlerConn: conn, gate: g})
	}
}

type valueWatchConn struct {
	connect.StreamingHandlerConn
	gate *valueWatchWriteGate
}

func (c valueWatchConn) Send(message any) error {
	if frame := message.(*pb.WatchChangesResponse); len(frame.GetInvalidations()) != 0 {
		c.gate.raw = uint64(proto.Size(frame))
		defer func() { c.gate.raw = 0 }()
	}
	return c.StreamingHandlerConn.Send(message)
}

type valueWatchWriter struct {
	http.ResponseWriter
	ctx  context.Context
	gate *valueWatchWriteGate
}

func (w valueWatchWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w valueWatchWriter) Flush()                      { _ = http.NewResponseController(w.ResponseWriter).Flush() }

func (w valueWatchWriter) Write(body []byte) (int, error) {
	if raw := w.gate.raw; raw != 0 {
		// The real response adapter has admitted encoding, but the VALUE
		// frame cannot finish sending until the test releases this write.
		w.gate.raw = 0
		select {
		case w.gate.held <- valueWatchWrite{valueWatchUsage: w.gate.sample(), raw: raw}:
		case <-w.ctx.Done():
			return 0, w.ctx.Err()
		}
		select {
		case <-w.gate.release:
		case <-w.ctx.Done():
			return 0, w.ctx.Err()
		}
	}
	return w.ResponseWriter.Write(body)
}

func TestSecurityChangesValueWorkspaceReturnsWhileWatchIsOpen(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	config, err := NewConfig([]string{
		"LANTERN_STRICT_CONFIG=true", "LANTERN_DATA_DIR=" + t.TempDir(),
		"LANTERN_MAX_KEY_LEN=65536", "LANTERN_SEARCH_ENABLED=false",
	})
	if err != nil {
		t.Fatal(err)
	}
	config.MutationLog.SubscriberBuffer = 4
	data, closeData, err := NewServingRuntime(config.Receipts, config.Cache, config.Search,
		config.MutationLog, config.Replication, config.Backup, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeData)
	primary := data.Executor()
	if _, err := NewRuntimeCertified(data, primary, data.Replication(), config.Net); err != nil {
		t.Fatal(err)
	}
	security, closeSecurity, err := NewSecurityRuntime(ctx, config.Security, data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeSecurity)

	deadline := time.Now().UTC().Truncate(time.Second).Add(time.Hour)
	edge := &pb.Edge{Tail: "overlap:tail", Head: "overlap:wide:" + strings.Repeat("w", 40<<10), Weight: 5, Expiration: timestamppb.New(deadline)}
	public := primary.Public()
	if _, err := public.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: edge.GetTail()}, {Key: edge.GetHead()}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := public.PutEdge(ctx, &pb.PutEdgeRequest{Edge: edge}); err != nil {
		t.Fatal(err)
	}

	db, origin := data.GraphStore(), data.NodeID()
	queue, err := mutationlog.LiveQueueBytes(config.MutationLog.SubscriberBuffer)
	if err != nil {
		t.Fatal(err)
	}
	admission := newPublicDataAdmission(64 << 10)
	const capacity = 9_789_720
	admission.maxBytes = capacity
	sample := func() valueWatchUsage {
		admission.mu.Lock()
		active, used := admission.active, admission.bytes
		admission.mu.Unlock()
		return valueWatchUsage{active, used, db.StorageObservation().GraphReadViews}
	}
	gate := &valueWatchWriteGate{sample: sample, held: make(chan valueWatchWrite), release: make(chan struct{}, 1)}
	watchPath, watchHandler, err := security.changeHTTPHandler(primary, service.ChangeServiceOptions{
		CursorKeys: []service.ChangeCursorKey{{Version: 1, Key: [32]byte{7}}}, CurrentKeyVersion: 1, Heartbeat: 100 * time.Millisecond,
	}, admission, false, connect.WithInterceptors(gate))
	if err != nil {
		t.Fatal(err)
	}
	watchReturned := make(chan valueWatchUsage, 1)
	unaryReady, unaryReturned := make(chan valueWatchUsage, 1), make(chan valueWatchUsage, 1)
	dataPath, dataHandler, err := security.dataHTTPHandler(primary, admission, false,
		connect.WithInterceptors(NewValidationInterceptor(config.Validation).ConnectInterceptor(), connect.UnaryInterceptorFunc(
			func(next connect.UnaryFunc) connect.UnaryFunc {
				return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
					response, err := next(ctx, req)
					if err == nil {
						unaryReady <- sample()
					}
					return response, err
				}
			},
		)))
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle(dataPath, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		dataHandler.ServeHTTP(w, req)
		unaryReturned <- sample()
	}))
	mux.Handle(watchPath, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		watchHandler.ServeHTTP(valueWatchWriter{ResponseWriter: w, ctx: req.Context(), gate: gate}, req)
		watchReturned <- sample()
	}))
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.ProtoMajor != 2 {
			t.Errorf("expected real HTTP/2, got %s", req.Proto)
		}
		mux.ServeHTTP(w, req)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)
	watchClient := graphv1connect.NewLanternChangeServiceClient(server.Client(), server.URL)
	edgeClient := graphv1connect.NewLanternServiceClient(server.Client(), server.URL, connect.WithSendGzip(), connect.WithCompressMinBytes(1))
	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	stream, err := watchClient.WatchChanges(watchCtx, connect.NewRequest(&pb.WatchChangesRequest{
		Prefix: "overlap:", Bootstrap: true, Projection: pb.ChangeProjection_CHANGE_PROJECTION_VALUE,
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stream.Close() })
	if !stream.Receive() || !stream.Msg().GetBootstrap() || len(stream.Msg().GetCursor()) == 0 {
		t.Fatalf("bootstrap did not return its checkpoint: %v", stream.Err())
	}
	cursor := bytes.Clone(stream.Msg().GetCursor())

	expect := func(stage string, got valueWatchUsage, owners, used uint64) {
		t.Helper()
		if got != (valueWatchUsage{owners, used, 0}) || used > capacity {
			t.Fatalf("%s: %+v, want %d owners, %d bytes, no pins (cap %d)", stage, got, owners, used, capacity)
		}
	}
	waitUsage := func(ch <-chan valueWatchUsage) valueWatchUsage {
		t.Helper()
		select {
		case state := <-ch:
			return state
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return valueWatchUsage{}
		}
	}
	encoding := func(raw uint64) uint64 { return publicDataEncodingScratch + publicDataEncodingMultiplier*raw }
	get := func() (*connect.Response[pb.GetEdgeResponse], error) {
		return edgeClient.GetEdge(ctx, connect.NewRequest(&pb.GetEdgeRequest{Tail: edge.GetTail(), Head: edge.GetHead()}))
	}
	var revision, seq, projectionBytes uint64
	weight := edge.GetWeight()
	checkCut := func() {
		t.Helper()
		if gotRevision, gotSeq := db.CommittedRevision(), primary.LocalSeq(origin); gotRevision != revision || gotSeq != seq {
			t.Fatalf("Watch or GetEdge changed Graph/Origin: %d/%d, want %d/%d", gotRevision, gotSeq, revision, seq)
		}
	}
	for i, delta := range []float32{2, 3} {
		expiration := timestamppb.New(deadline.Add(time.Duration(i+1) * time.Hour))
		before := primary.LocalSeq(origin)
		if _, err := public.AddEdge(ctx, &pb.AddEdgeRequest{Edge: &pb.Edge{
			Tail: edge.GetTail(), Head: edge.GetHead(), Weight: delta, Expiration: expiration,
		}}); err != nil {
			t.Fatal(err)
		}
		weight += delta
		want := &pb.Edge{Tail: edge.GetTail(), Head: edge.GetHead(), Weight: weight, Expiration: expiration}
		revision, seq = db.CommittedRevision(), primary.LocalSeq(origin)
		if seq != before+1 {
			t.Fatalf("expected exactly one fixture commit, got Origin %d -> %d", before, seq)
		}
		var held valueWatchWrite
		select {
		case held = <-gate.held:
		case <-ctx.Done():
			t.Fatal("VALUE Send never reached its body write", ctx.Err())
		}
		idleBytes := 2*publicDataDecodeCharge(watchChangesReadBytes) + queue + encoding(held.raw)
		rawEdge := uint64(proto.Size(&pb.GetEdgeResponse{Edge: want}))
		const retainedEdge = 2 << 10
		unaryEncode := admission.decodeCharge + retainedEdge + encoding(rawEdge)
		if idleBytes+unaryEncode > capacity || held.bytes+unaryEncode <= capacity || held.views != 0 || held.requests != 1 {
			t.Fatalf("held VALUE and idle encoding allowances do not separate: held=%+v idle=%d unary=%d", held, idleBytes, unaryEncode)
		}
		if i == 0 {
			projectionBytes = held.bytes - idleBytes
		} else if got := held.bytes - idleBytes; got != projectionBytes {
			t.Fatalf("next VALUE did not reacquire its projection credit: %d, want %d", got, projectionBytes)
		}
		response, err := get()
		if response != nil || connect.CodeOf(err) != connect.CodeResourceExhausted || !strings.Contains(err.Error(), "response encoding capacity") {
			t.Fatalf("wide GetEdge did not reach its encoding limit during VALUE Send: %v", err)
		}
		expect("held unary read finished", waitUsage(unaryReady), 2, held.bytes+admission.decodeCharge+retainedEdge)
		expect("held unary returned", waitUsage(unaryReturned), 1, held.bytes)
		gate.release <- struct{}{}
		for {
			if !stream.Receive() {
				t.Fatalf("VALUE Send did not complete: %v", stream.Err())
			}
			if len(stream.Msg().GetInvalidations()) != 0 {
				break
			}
		}
		frame := stream.Msg()
		items := frame.GetInvalidations()
		if len(items) != 1 || !proto.Equal(items[0].GetEdge(), want) || items[0].GetEdgeKey().GetTail() != want.GetTail() ||
			items[0].GetEdgeKey().GetHead() != want.GetHead() || len(frame.GetCursor()) == 0 || bytes.Equal(frame.GetCursor(), cursor) {
			t.Fatalf("VALUE frame lost its identity, image, TTL or cursor: items=%d err=%v", len(items), stream.Err())
		}
		cursor = bytes.Clone(frame.GetCursor())
		// A later heartbeat comes from the idle loop, not the previous
		// Send callback. Projection and ticket delivery have both unwound.
		if !stream.Receive() || len(stream.Msg().GetInvalidations()) != 0 || stream.Msg().GetBootstrap() || len(stream.Msg().GetCursor()) == 0 {
			t.Fatalf("open Watch did not reach its idle heartbeat: %v", stream.Err())
		}
		idle := sample()
		response, err = get()
		t.Logf("event=%d cap=%d held=%d idle=%d projection=%d idle-want=%d held-encode=%d idle-encode=%d idle-get=%v",
			i+1, capacity, held.bytes, idle.bytes, held.bytes-idleBytes, idleBytes, held.bytes+unaryEncode, idle.bytes+unaryEncode, err)
		expect("idle unary read finished", waitUsage(unaryReady), 2, idle.bytes+admission.decodeCharge+retainedEdge)
		expect("idle unary returned", waitUsage(unaryReturned), 1, idle.bytes)
		if err != nil || response == nil || !proto.Equal(response.Msg.GetEdge(), want) {
			t.Fatalf("same wide GetEdge did not return its exact value while Watch was idle: %v", err)
		}
		expect("idle Watch", idle, 1, idleBytes)
		checkCut()
	}
	stopWatch()
	expect("canceled Watch returned", waitUsage(watchReturned), 0, 0)
	for stream.Receive() {
		if len(stream.Msg().GetInvalidations()) != 0 {
			t.Fatal("canceled Watch returned an unexpected VALUE frame")
		}
	}
	if connect.CodeOf(stream.Err()) != connect.CodeCanceled {
		t.Fatalf("Watch did not cancel normally: %v", stream.Err())
	}
	checkCut()
}
