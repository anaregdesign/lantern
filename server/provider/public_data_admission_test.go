package provider

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/backup"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/protoschema"
	"github.com/anaregdesign/lantern/server/internal/query"
	"github.com/anaregdesign/lantern/server/internal/requestbudget"
	"github.com/anaregdesign/lantern/server/service"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type admittedPublicDataFixture struct {
	graphv1connect.UnimplementedLanternServiceHandler
}

func (admittedPublicDataFixture) GetVertices(context.Context, *connect.Request[pb.GetVerticesRequest]) (*connect.Response[pb.GetVerticesResponse], error) {
	return connect.NewResponse(&pb.GetVerticesResponse{}), nil
}

const testStatusWorkspaceBytes = 2 << 20

func (admittedPublicDataFixture) GetServerStatus(ctx context.Context, _ *connect.Request[pb.GetServerStatusRequest]) (*connect.Response[pb.GetServerStatusResponse], error) {
	workspace := requestbudget.ResponseWorkspaceFrom(ctx)
	if workspace.Reserve == nil || workspace.Finish == nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("status did not receive a workspace"))
	}
	if err := workspace.Reserve(testStatusWorkspaceBytes); err != nil {
		return nil, err
	}
	if err := workspace.Finish(0); err != nil {
		return nil, err
	}
	return connect.NewResponse(&pb.GetServerStatusResponse{}), nil
}

func TestPublicDataStatusWorkspaceIsReturnedBeforeEncoding(t *testing.T) {
	admission := newPublicDataAdmission(16 << 10)
	// Either the probe or the response encoding fits, but not both at once.
	admission.maxBytes = admission.decodeCharge + testStatusWorkspaceBytes + 64<<10
	req := httptest.NewRequest(http.MethodPost, graphv1connect.LanternServiceGetServerStatusProcedure, strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connect-Protocol-Version", "1")
	rec := httptest.NewRecorder()
	admission.handler(admittedPublicDataFixture{}).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || admission.active != 0 || admission.bytes != 0 {
		t.Fatalf("status did not borrow and return shared credit: response=%d/%s active=%d bytes=%d",
			rec.Code, rec.Body.String(), admission.active, admission.bytes)
	}
}

func TestPublicDataAdmissionBeforeBodyAndAcrossRoutes(t *testing.T) {
	if got := newPublicDataAdmission(0).readBytes; got != publicDataMessageBytes {
		t.Fatalf("unlimited setting must still bound the decode input: %d", got)
	}
	for _, http2 := range []bool{false, true} {
		name := "HTTP1"
		if http2 {
			name = "HTTP2"
		}
		t.Run(name, func(t *testing.T) {
			admission := newPublicDataAdmission(16 << 10)
			admission.maxBytes = admission.decodeCharge + publicDataEncodingScratch - 1
			initializers := make(chan struct{}, 8)
			handler := admission.handler(admittedPublicDataFixture{}, connect.WithRequestInitializer(func(connect.Spec, any) error {
				initializers <- struct{}{}
				return nil
			}))
			mux := http.NewServeMux()
			const procedure = graphv1connect.LanternServiceGetVerticesProcedure
			mux.Handle(procedure, handler)
			mux.Handle("/browser"+procedure, http.StripPrefix("/browser", handler))
			finished := make(chan string, 8)
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				defer func() { finished <- req.Header.Get("Test-Request") }()
				mux.ServeHTTP(w, req)
			}))
			server.EnableHTTP2 = http2
			server.StartTLS()
			defer server.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			wait := func(want string) {
				t.Helper()
				select {
				case got := <-finished:
					if got != want {
						t.Fatalf("request %q finished, want %q", got, want)
					}
				case <-ctx.Done():
					t.Fatalf("request %q did not return credit: %v", want, ctx.Err())
				}
			}
			hold, cancelHold := context.WithCancel(ctx)
			defer cancelHold()
			body, writer := io.Pipe()
			defer func() { _ = writer.Close() }()
			req, err := http.NewRequestWithContext(hold, http.MethodPost, server.URL+procedure, body)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/grpc")
			req.Header.Set("Grpc-Encoding", "gzip")
			req.Header.Set("Test-Request", "hold")
			go func() {
				response, err := server.Client().Do(req)
				if err == nil {
					_ = response.Body.Close()
				}
			}()
			select {
			case <-initializers:
			case <-ctx.Done():
				t.Fatal("request with an unread body did not take credit", ctx.Err())
			}
			get := func(option connect.ClientOption) error {
				browser := graphv1connect.NewLanternServiceClient(server.Client(), server.URL+"/browser", option)
				_, err := browser.GetVertices(ctx, connect.NewRequest(&pb.GetVerticesRequest{}))
				return err
			}
			protocols := []connect.ClientOption{connect.WithProtoJSON(), connect.WithGRPCWeb()}
			if http2 {
				protocols = append(protocols, connect.WithGRPC())
			}
			for index, protocol := range protocols {
				if err := get(protocol); connect.CodeOf(err) != connect.CodeResourceExhausted || len(initializers) != 0 {
					t.Fatalf("competing route %d reached request initialization: %v", index, err)
				}
				wait("")
			}
			cancelHold()
			_ = writer.Close()
			wait("hold")
			if err := get(connect.WithProtoJSON()); err != nil {
				t.Fatal("new JSON request could not use released credit", err)
			}
			wait("")
			// More nodes than the 16 KiB decoder allows, in fewer bytes than
			// its size limit. The decoded request cannot reach the service.
			raw := bytes.Repeat([]byte{0x0a, 0}, 512)
			dense, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+procedure, bytes.NewReader(raw))
			if err != nil {
				t.Fatal(err)
			}
			dense.Header.Set("Content-Type", "application/proto")
			dense.Header.Set("Connect-Protocol-Version", "1")
			response, err := server.Client().Do(dense)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = response.Body.Close() }()
			failure, err := io.ReadAll(response.Body)
			if err != nil || response.StatusCode != http.StatusBadRequest || !strings.Contains(string(failure), "decoded request structure exceeds") {
				t.Fatalf("dense request = %d, %q, %v", response.StatusCode, failure, err)
			}
			wait("")
			if err := get(connect.WithProtoJSON()); err != nil {
				t.Fatal("decoder refusal leaked transport credit", err)
			}
		})
	}
}

func TestPublicDataAdmissionAllowsConcurrentSmallChunkedRequests(t *testing.T) {
	const parallel = 32
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	admission := newPublicDataAdmission(16 << 20)
	entered := make(chan struct{}, parallel)
	release := make(chan struct{})
	fixture := publicDataResponseFixture{onGet: func() {
		entered <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
	}}
	data := admission.handler(fixture)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.ContentLength != -1 || !slices.Contains(req.TransferEncoding, "chunked") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		data.ServeHTTP(w, req)
	}))
	defer server.Close()
	defer cancel()
	results := make(chan error, parallel)
	for range parallel {
		go func() {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost,
				server.URL+graphv1connect.LanternServiceGetVerticesProcedure, bytes.NewReader([]byte{0x0a, 0x01, 'x'}))
			if err != nil {
				results <- err
				return
			}
			req.Header.Set("Content-Type", "application/proto")
			req.Header.Set("Connect-Protocol-Version", "1")
			req.ContentLength = -1
			req.TransferEncoding = []string{"chunked"}
			resp, err := server.Client().Do(req)
			if err != nil {
				results <- err
				return
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != http.StatusOK {
				results <- fmt.Errorf("small chunked request returned %s", resp.Status)
				return
			}
			_, err = io.Copy(io.Discard, resp.Body)
			results <- err
		}()
	}
	for range parallel {
		select {
		case <-entered:
		case err := <-results:
			t.Fatalf("request finished before all small requests were admitted: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	close(release)
	for range parallel {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	admission.mu.Lock()
	defer admission.mu.Unlock()
	if admission.active != 0 || admission.bytes != 0 {
		t.Fatalf("returned requests retained active=%d bytes=%d", admission.active, admission.bytes)
	}
}

func TestPublicDataAdmissionBoundsStalledChunkedRequestByConnectTimeout(t *testing.T) {
	admission := newPublicDataAdmission(16 << 20)
	entered := make(chan struct{}, 1)
	handler := admission.handler(admittedPublicDataFixture{}, connect.WithRequestInitializer(func(connect.Spec, any) error {
		entered <- struct{}{}
		return nil
	}))
	returned := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		defer close(returned)
		handler.ServeHTTP(w, req)
	}))
	t.Cleanup(server.Close)
	conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: %s\r\nContent-Type: application/proto\r\nConnect-Protocol-Version: 1\r\nConnect-Timeout-Ms: 75\r\nTransfer-Encoding: chunked\r\n\r\n3\r\n\x0a\x01x\r\n",
		graphv1connect.LanternServiceGetVerticesProcedure, server.Listener.Addr()); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusGatewayTimeout || !bytes.Contains(body, []byte("deadline_exceeded")) {
		t.Fatalf("stalled request returned %s %s, %v", resp.Status, body, err)
	}
	<-returned
	if len(entered) != 0 {
		t.Fatal("expired chunked request reached Connect decoding")
	}
	admission.mu.Lock()
	defer admission.mu.Unlock()
	if admission.active != 0 || admission.bytes != 0 {
		t.Fatalf("expired request retained active=%d bytes=%d", admission.active, admission.bytes)
	}
}

func TestPublicDataAdmissionAllowsConcurrentUncompressedNativeGRPC(t *testing.T) {
	const parallel = 16
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	admission := newPublicDataAdmission(publicDataMessageBytes)
	entered := make(chan struct{}, parallel)
	release := make(chan struct{})
	data := admission.handler(publicDataResponseFixture{onGet: func() {
		entered <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
	}})
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.ProtoMajor != 2 || req.ContentLength >= 0 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		data.ServeHTTP(w, req)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	defer cancel()
	results := make(chan error, parallel)
	for range parallel {
		go func() {
			body := []byte{0, 0, 0, 0, 3, 0x0a, 0x01, 'x'}
			req, err := http.NewRequestWithContext(ctx, http.MethodPost,
				server.URL+graphv1connect.LanternServiceGetVerticesProcedure, io.NopCloser(bytes.NewReader(body)))
			if err != nil {
				results <- err
				return
			}
			req.Header.Set("Content-Type", "application/grpc")
			req.Header.Set("Grpc-Timeout", "5S")
			req.Header.Set("TE", "trailers")
			resp, err := server.Client().Do(req)
			if err != nil {
				results <- err
				return
			}
			defer func() { _ = resp.Body.Close() }()
			if _, err := io.Copy(io.Discard, resp.Body); err != nil {
				results <- err
				return
			}
			if status := resp.Header.Get("Grpc-Status"); status != "" || resp.StatusCode != http.StatusOK ||
				resp.Trailer.Get("Grpc-Status") != "0" {
				results <- fmt.Errorf("gRPC response returned %s with status %q and trailer %q", resp.Status, status, resp.Trailer.Get("Grpc-Status"))
				return
			}
			results <- nil
		}()
	}
	for range parallel {
		select {
		case <-entered:
		case err := <-results:
			t.Fatalf("gRPC request returned before all unary inputs were admitted: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	close(release)
	for range parallel {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	admission.mu.Lock()
	defer admission.mu.Unlock()
	if admission.active != 0 || admission.bytes != 0 {
		t.Fatalf("returned requests retained active=%d bytes=%d", admission.active, admission.bytes)
	}
}

func TestPublicDataAdmissionBoundsStalledNativeGRPCByWireTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	admission := newPublicDataAdmission(8)
	entered := make(chan struct{}, 1)
	finished := make(chan struct{}, 1)
	handler := admission.handler(admittedPublicDataFixture{}, connect.WithRequestInitializer(func(connect.Spec, any) error {
		entered <- struct{}{}
		return nil
	}))
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		defer func() { finished <- struct{}{} }()
		handler.ServeHTTP(w, req)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	input, write := io.Pipe()
	defer func() { _ = write.Close() }()
	go func() {
		// Preserve the open request stream after one complete gRPC envelope.
		_, _ = write.Write([]byte{0, 0, 0, 0, 3, 0x0a, 0x01, 'x'})
	}()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		server.URL+graphv1connect.LanternServiceGetVerticesProcedure, input)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/grpc+proto")
	req.Header.Set("Grpc-Timeout", "75m")
	req.Header.Set("TE", "trailers")
	response, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		t.Fatal(err)
	}
	if code := response.Trailer.Get("Grpc-Status"); code != "4" {
		t.Fatalf("expired gRPC input returned HTTP %d, headers=%v trailers=%v, want DeadlineExceeded",
			response.StatusCode, response.Header, response.Trailer)
	}
	select {
	case <-finished:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if len(entered) != 0 {
		t.Fatal("expired gRPC input reached Connect decoding")
	}
	admission.mu.Lock()
	defer admission.mu.Unlock()
	if admission.active != 0 || admission.bytes != 0 {
		t.Fatalf("expired request retained active=%d bytes=%d", admission.active, admission.bytes)
	}
}

type publicDataResponseFixture struct {
	graphv1connect.UnimplementedLanternServiceHandler
	small, large, wire []byte
	onGet              func()
}

func (f publicDataResponseFixture) vertex(mode string) *pb.Vertex {
	payload := f.small
	switch mode {
	case "large":
		payload = f.large
	case "expanded":
		payload = f.large[:100<<10]
	case "wire":
		payload = f.wire
	}
	return &pb.Vertex{Key: "vertex", Value: &pb.Vertex_Bytes{Bytes: payload}}
}

func (f publicDataResponseFixture) GetVertices(_ context.Context, req *connect.Request[pb.GetVerticesRequest]) (*connect.Response[pb.GetVerticesResponse], error) {
	if f.onGet != nil {
		f.onGet()
	}
	if req.Msg.GetKeys()[0] == "semantic-error" {
		failure := connect.NewError(connect.CodeFailedPrecondition, errors.New("test refusal with detail"))
		detail, err := connect.NewErrorDetail(&pb.GetVerticesResponse{Missing: []string{"vertex"}})
		if err != nil {
			return nil, err
		}
		failure.AddDetail(detail)
		return nil, failure
	}
	return connect.NewResponse(&pb.GetVerticesResponse{Vertices: []*pb.Vertex{f.vertex(req.Msg.GetKeys()[0])}}), nil
}

func (f publicDataResponseFixture) BackupSnapshot(ctx context.Context, req *connect.Request[pb.BackupSnapshotRequest], stream *connect.ServerStream[pb.BackupSnapshotResponse]) error {
	mode := req.Msg.GetVertexPrefix()
	message := &pb.BackupSnapshotResponse{Record: &pb.BackupSnapshotResponse_Vertex{Vertex: f.vertex(mode)}}
	if err := stream.Send(message); err != nil {
		return err
	}
	if mode == "hold" {
		// Repeated frames reuse the same encoding high-water.
		if err := stream.Send(message); err != nil {
			return err
		}
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}

func TestPublicDataResponseAdmissionNativeProtocols(t *testing.T) {
	fixture := publicDataResponseFixture{
		small: bytes.Repeat([]byte("a"), 64<<10), large: bytes.Repeat([]byte("b"), 256<<10), wire: make([]byte, 64<<10),
	}
	_, _ = rand.NewChaCha8([32]byte{1}).Read(fixture.wire)
	admission := newPublicDataAdmission(16 << 10)
	admission.maxBytes = admission.decodeCharge + publicDataEncodingScratch + publicDataEncodingMultiplier*(128<<10)
	handler := admission.handler(fixture, connect.WithSendMaxBytes(1024), connect.WithCompressMinBytes(1))
	finished := make(chan struct{}, 1)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		defer func() { finished <- struct{}{} }()
		handler.ServeHTTP(w, req)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	waitReleased := func(t *testing.T) {
		t.Helper()
		select {
		case <-finished:
		case <-ctx.Done():
			t.Fatal("request did not return its encoder reservation", ctx.Err())
		}
		admission.mu.Lock()
		defer admission.mu.Unlock()
		if admission.active != 0 || admission.bytes != 0 {
			t.Fatalf("returned request retained active=%d bytes=%d", admission.active, admission.bytes)
		}
	}
	for _, protocol := range []struct {
		name    string
		options []connect.ClientOption
		json    bool
	}{
		{name: "connect"},
		{name: "connect-json", options: []connect.ClientOption{connect.WithProtoJSON()}, json: true},
		{name: "grpc", options: []connect.ClientOption{connect.WithGRPC()}},
		{name: "grpc-json", options: []connect.ClientOption{connect.WithGRPC(), connect.WithProtoJSON()}, json: true},
		{name: "grpc-web", options: []connect.ClientOption{connect.WithGRPCWeb()}},
		{name: "grpc-web-json", options: []connect.ClientOption{connect.WithGRPCWeb(), connect.WithProtoJSON()}, json: true},
	} {
		t.Run(protocol.name, func(t *testing.T) {
			client := graphv1connect.NewLanternServiceClient(server.Client(), server.URL, append([]connect.ClientOption{connect.WithSendGzip()}, protocol.options...)...)
			unary := func(mode string) (*connect.Response[pb.GetVerticesResponse], error) {
				return client.GetVertices(ctx, connect.NewRequest(&pb.GetVerticesRequest{Keys: []string{mode}}))
			}
			if result, err := unary("large"); result != nil || connect.CodeOf(err) != connect.CodeResourceExhausted ||
				!strings.Contains(err.Error(), "encoding capacity") {
				t.Fatalf("unary encoder refusal: %v, %v", result, err)
			}
			waitReleased(t)
			expanded, err := unary("expanded")
			if protocol.json {
				if expanded != nil || connect.CodeOf(err) != connect.CodeResourceExhausted || !strings.Contains(err.Error(), "encoding capacity") {
					t.Fatalf("base64 expansion did not take JSON credit: %v", err)
				}
			} else if err != nil || !bytes.Equal(expanded.Msg.GetVertices()[0].GetBytes(), fixture.large[:100<<10]) {
				t.Fatalf("protobuf response was charged for JSON expansion: %v", err)
			}
			waitReleased(t)
			if result, err := unary("wire"); result != nil || connect.CodeOf(err) != connect.CodeResourceExhausted ||
				!strings.Contains(err.Error(), "exceeds sendMaxBytes") {
				t.Fatalf("negotiated wire limit was not enforced after encoding: %v, %v", result, err)
			}
			waitReleased(t)
			// The raw encoding is well above the 1 KiB send limit. The
			// existing gzip wire limit still admits this compressed response.
			result, err := unary("small")
			if err != nil || len(result.Msg.GetVertices()) != 1 || !bytes.Equal(result.Msg.GetVertices()[0].GetBytes(), fixture.small) {
				t.Fatalf("compressed unary response after refusal: %v", err)
			}
			waitReleased(t)
			large, err := client.BackupSnapshot(ctx, connect.NewRequest(&pb.BackupSnapshotRequest{VertexPrefix: "large"}))
			if err == nil {
				if large.Receive() {
					t.Fatal("refused stream emitted a response")
				}
				err = large.Err()
			}
			if connect.CodeOf(err) != connect.CodeResourceExhausted || !strings.Contains(err.Error(), "encoding capacity") {
				t.Fatalf("stream encoder refusal: %v", err)
			}
			waitReleased(t)
			small, err := client.BackupSnapshot(ctx, connect.NewRequest(&pb.BackupSnapshotRequest{VertexPrefix: "small"}))
			if err != nil {
				t.Fatal(err)
			}
			if !small.Receive() || !bytes.Equal(small.Msg().GetVertex().GetBytes(), fixture.small) || small.Receive() || small.Err() != nil {
				t.Fatalf("compressed stream response after refusal: %v", small.Err())
			}
			waitReleased(t)
		})
	}
}

func TestPublicDataDecodeAndResponseShareOnePoolUntilHTTPReturn(t *testing.T) {
	entered := make(chan struct{}, 4)
	fixture := publicDataResponseFixture{small: bytes.Repeat([]byte("a"), 64<<10), onGet: func() { entered <- struct{}{} }}
	admission := newPublicDataAdmission(16 << 10)
	admission.maxBytes = 2*admission.decodeCharge + publicDataEncodingScratch + publicDataEncodingMultiplier*(128<<10)
	handler := admission.handler(fixture)
	mux := http.NewServeMux()
	const root = "/" + graphv1connect.LanternServiceName + "/"
	mux.Handle(root, handler)
	mux.Handle("/browser"+root, http.StripPrefix("/browser", handler))
	finished := make(chan string, 4)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		defer func() { finished <- req.Header.Get("Test-Request") }()
		mux.ServeHTTP(w, req)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	wait := func(want string) {
		t.Helper()
		select {
		case got := <-finished:
			if got != want {
				t.Fatalf("request %q returned before %q", got, want)
			}
		case <-ctx.Done():
			t.Fatalf("request %q did not return its reservation: %v", want, ctx.Err())
		}
	}
	api := graphv1connect.NewLanternServiceClient(server.Client(), server.URL, connect.WithGRPCWeb(), connect.WithSendGzip())
	browser := graphv1connect.NewLanternServiceClient(server.Client(), server.URL+"/browser", connect.WithProtoJSON(), connect.WithSendGzip())
	hold, stop := context.WithCancel(ctx)
	defer stop()
	req := connect.NewRequest(&pb.BackupSnapshotRequest{VertexPrefix: "hold"})
	req.Header().Set("Test-Request", "held")
	stream, err := api.BackupSnapshot(hold, req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	for range 2 {
		if !stream.Receive() || !bytes.Equal(stream.Msg().GetVertex().GetBytes(), fixture.small) {
			t.Fatalf("held stream did not reuse its high-water: %v", stream.Err())
		}
	}
	get := func() error {
		_, err := browser.GetVertices(ctx, connect.NewRequest(&pb.GetVerticesRequest{Keys: []string{"small"}}))
		return err
	}
	if err := get(); connect.CodeOf(err) != connect.CodeResourceExhausted || !strings.Contains(err.Error(), "encoding capacity") {
		t.Fatalf("held encoder did not consume shared response headroom: %v", err)
	}
	wait("")
	if len(entered) != 1 {
		t.Fatal("competing request was denied before decode")
	}
	grpc := graphv1connect.NewLanternServiceClient(server.Client(), server.URL, connect.WithGRPC())
	_, err = grpc.GetVertices(ctx, connect.NewRequest(&pb.GetVerticesRequest{Keys: []string{"semantic-error"}}))
	var detailFailure *connect.Error
	if !errors.As(err, &detailFailure) || detailFailure.Code() != connect.CodeFailedPrecondition || len(detailFailure.Details()) != 1 {
		t.Fatalf("response pool changed existing gRPC error details: %v", err)
	}
	detail, err := detailFailure.Details()[0].Value()
	decoded, ok := detail.(*pb.GetVerticesResponse)
	if err != nil || !ok || len(decoded.GetMissing()) != 1 || decoded.GetMissing()[0] != "vertex" {
		t.Fatalf("response pool changed the gRPC error detail payload: %v, %v", detail, err)
	}
	wait("")
	stop()
	wait("held")
	if err := get(); err != nil {
		t.Fatal("canceled stream did not refund its HTTP request reservation", err)
	}
	wait("")
	admission.mu.Lock()
	defer admission.mu.Unlock()
	if admission.active != 0 || admission.bytes != 0 {
		t.Fatalf("pool after cancel and reuse: active=%d bytes=%d", admission.active, admission.bytes)
	}
}

func TestPublicDataWorkspaceRefundPreservesOtherRequests(t *testing.T) {
	admission := &publicDataAdmission{maxBytes: 100}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/rpc", nil)
	first, second := admission.reserve(req, 4, 0), admission.reserve(req, 4, 0)
	if first == nil || second == nil {
		t.Fatal("tiny requests were not admitted")
	}
	if err := first.reserveWorkspace(90); err != nil {
		t.Fatal(err)
	}
	if err := second.reserveWorkspace(3); connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("disjoint request spent a still-active loan: %v", err)
	}
	if err := first.finishWorkspace(14); err != nil {
		t.Fatal(err)
	}
	if active, bytes, refusals := admission.sample(); active != 2 || bytes != 22 || refusals != 1 {
		t.Fatalf("settled workspace: %d owners, %d bytes, %d refusals", active, bytes, refusals)
	}
	if err := second.reserveWorkspace(79); connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("refund returned the first request's retained bytes: %v", err)
	}
	if err := second.reserveWorkspace(78); err != nil {
		t.Fatalf("refunded working bytes were unavailable: %v", err)
	}
	first.release()
	second.release() // outer completion owns any unfinished loan
	if err := second.finishWorkspace(0); err != nil {
		t.Fatal(err)
	}
	if active, bytes, refusals := admission.sample(); active != 0 || bytes != 0 || refusals != 2 {
		t.Fatalf("completed workspace: %d owners, %d bytes, %d refusals", active, bytes, refusals)
	}
}

func TestPublicDataWorkCountsOnlySharedCapacity(t *testing.T) {
	t.Run("InputAndQueue", func(t *testing.T) {
		a := newPublicDataAdmission(32)
		base := a.inputCharge(1)
		a.maxBytes = base
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/rpc", nil)
		r := a.reserve(req, base, 0)
		if r == nil {
			t.Fatal("initial input reservation refused")
		}
		capture := publicDataInput{request: r}
		if n, err := capture.Write([]byte("ab")); n != 0 || connect.CodeOf(err) != connect.CodeResourceExhausted || !strings.Contains(err.Error(), "capacity") {
			t.Fatalf("capture did not refuse shared growth: %d, %v", n, err)
		}
		if n, err := capture.Write(make([]byte, a.readBytes+1)); n != 0 || connect.CodeOf(err) != connect.CodeResourceExhausted || !strings.Contains(err.Error(), "message limit") {
			t.Fatalf("capture did not enforce its independent limit: %d, %v", n, err)
		}
		if release, err := r.reserveChangeQueue(1); release != nil || connect.CodeOf(err) != connect.CodeResourceExhausted {
			t.Fatalf("queue spent an exhausted pool: %v", err)
		}
		if request := a.reserve(req, 1, 0); request != nil {
			t.Fatal("additional HTTP owner spent an exhausted pool")
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if request := a.reserve(req.WithContext(ctx), 1, 0); request != nil {
			t.Fatal("exhausted pool admitted canceled HTTP owner")
		}
		if active, reserved, refusals := a.sample(); active != 1 || reserved != base || refusals != 3 {
			t.Fatalf("exhausted pool: %d owners, %d bytes, %d refusals", active, reserved, refusals)
		}
		r.release()
		r = a.reserve(req, 1, 0)
		if r == nil {
			t.Fatal("input credit was not returned")
		}
		releaseQueue, err := r.reserveChangeQueue(base - 1)
		if err != nil {
			t.Fatal(err)
		}
		r.release()
		if release, err := r.reserveChangeQueue(1); release != nil || connect.CodeOf(err) != connect.CodeResourceExhausted {
			t.Fatalf("closed HTTP owner borrowed another queue: %v", err)
		}
		if active, reserved, refusals := a.sample(); active != 0 || reserved != base-1 || refusals != 3 {
			t.Fatalf("queue only: %d owners, %d bytes, %d refusals", active, reserved, refusals)
		}
		releaseQueue()
		if active, reserved, refusals := a.sample(); active != 0 || reserved != 0 || refusals != 3 {
			t.Fatalf("drained pool: %d owners, %d bytes, %d refusals", active, reserved, refusals)
		}
	})
	t.Run("Encoding", func(t *testing.T) {
		a := &publicDataAdmission{maxBytes: 1 + publicDataEncodingScratch + 64*publicDataEncodingMultiplier}
		r := a.reserve(httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/rpc", nil), 1, 0)
		wide := &pb.Vertex{Value: &pb.Vertex_Bytes{Bytes: make([]byte, 128)}}
		for _, binary := range []bool{true, false} {
			if err := r.reserveEncoding(t.Context(), wide, binary, true); connect.CodeOf(err) != connect.CodeResourceExhausted {
				t.Fatalf("oversized encoding, binary=%t: %v", binary, err)
			}
		}
		if err := r.reserveEncoding(t.Context(), &structpb.Struct{}, false, true); connect.CodeOf(err) != connect.CodeResourceExhausted {
			t.Fatalf("unsupported JSON shape changed its rejection: %v", err)
		}
		out := &pb.Vertex{Key: "fit"}
		r.response = out.ProtoReflect().Descriptor()
		if err := r.reserveEncoding(t.Context(), out, true, true); err != nil {
			t.Fatal(err)
		}
		if err := r.beforeMarshal(out, true); err != nil {
			t.Fatal(err)
		}
		if active, reserved, refusals := a.sample(); active != 1 || reserved != 1+publicDataEncodingScratch+publicDataEncodingMultiplier*uint64(proto.Size(out)) || refusals != 2 {
			t.Fatalf("codec handoff: %d owners, %d bytes, %d refusals", active, reserved, refusals)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := r.reserveEncoding(ctx, wide, true, false); connect.CodeOf(err) != connect.CodeCanceled {
			t.Fatalf("canceled encoding changed its rejection: %v", err)
		}
		r.release()
		if err := r.reserveEncoding(t.Context(), wide, true, false); connect.CodeOf(err) != connect.CodeResourceExhausted {
			t.Fatalf("closed encoding owner changed its rejection: %v", err)
		}
		if active, reserved, refusals := a.sample(); active != 0 || reserved != 0 || refusals != 2 {
			t.Fatalf("drained encoding: %d owners, %d bytes, %d refusals", active, reserved, refusals)
		}
	})
}

func TestPublicDataStoredVertexMaterializationUsesHTTPReservation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0)
	stage, err := dataruntime.RestoreNamespacedGraphOnlyStorage(ctx, graph, db)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := dataruntime.NewTarpGraphServingRuntime(ctx, graph, db, mutationlog.Options{Capacity: 8}, stage, keyspace.Version)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	small := bytes.Repeat([]byte{3}, 32<<10)
	longKey := "charged:a" + strings.Repeat("x", 52<<10)
	if _, err := runtime.Executor().Public().PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
		{Key: "small", Value: &pb.Vertex_Bytes{Bytes: small}},
		{Key: "tiny", Value: &pb.Vertex_String_{String_: "tiny"}},
		{Key: "large", Value: &pb.Vertex_Bytes{Bytes: bytes.Repeat([]byte{2}, 400<<10)}},
		{Key: "window:a", Value: &pb.Vertex_Bytes{Bytes: small}},
		{Key: "window:b", Value: &pb.Vertex_Bytes{Bytes: bytes.Repeat([]byte{2}, 400<<10)}},
		{Key: "scan:a", Value: &pb.Vertex_String_{String_: "a"}},
		{Key: "scan:b", Value: &pb.Vertex_String_{String_: "b"}},
		{Key: "scan:c", Value: &pb.Vertex_String_{String_: "c"}},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.Executor().Public().PutEdges(ctx, &pb.PutEdgesRequest{Edges: []*pb.Edge{
		{Tail: "charged-tail", Head: longKey, Weight: 1},
		{Tail: "charged-tail", Head: "charged:b", Weight: 1},
	}}); err != nil {
		t.Fatal(err)
	}
	admission := newPublicDataAdmission(16 << 10)
	admission.maxBytes = admission.decodeCharge + 3<<20
	handler := admission.handler(service.NewLanternServiceConnectHandler(runtime.Executor()))
	done := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		defer func() { done <- struct{}{} }()
		handler.ServeHTTP(w, req)
	}))
	defer server.Close()
	waitReleased := func() {
		t.Helper()
		select {
		case <-done:
		case <-ctx.Done():
			t.Fatal("public request did not refund materialization credit", ctx.Err())
		}
		admission.mu.Lock()
		defer admission.mu.Unlock()
		if admission.bytes != 0 || admission.active != 0 {
			t.Fatalf("returned request retained %d bytes in %d reservations", admission.bytes, admission.active)
		}
	}
	client := graphv1connect.NewLanternServiceClient(server.Client(), server.URL, connect.WithProtoJSON(), connect.WithSendGzip())
	large, err := client.GetVertex(ctx, connect.NewRequest(&pb.GetVertexRequest{Key: "large"}))
	if large != nil || connect.CodeOf(err) != connect.CodeResourceExhausted || !strings.Contains(err.Error(), "response materialization") {
		t.Fatalf("oversized singular attachment started encoding: %v", err)
	}
	waitReleased()
	many := make([]string, 64)
	for i := range many {
		many[i] = "small"
	}
	duplicated, err := client.GetVertices(ctx, connect.NewRequest(&pb.GetVerticesRequest{Keys: many}))
	if duplicated != nil || connect.CodeOf(err) != connect.CodeResourceExhausted || !strings.Contains(err.Error(), "response materialization") {
		t.Fatalf("duplicate copies escaped materialization admission: %v", err)
	}
	waitReleased()
	ordered, err := client.GetVertices(ctx, connect.NewRequest(&pb.GetVerticesRequest{Keys: []string{"small", "absent", "tiny", "small", "absent"}}))
	if err != nil {
		t.Fatal(err)
	}
	vertices := ordered.Msg.GetVertices()
	if len(vertices) != 3 || vertices[0].GetKey() != "small" || vertices[1].GetKey() != "tiny" || vertices[2].GetKey() != "small" ||
		!slices.Equal(ordered.Msg.GetMissing(), []string{"absent", "absent"}) ||
		!bytes.Equal(vertices[0].GetBytes(), small) || !bytes.Equal(vertices[2].GetBytes(), small) {
		t.Fatal("admitted materialization changed logical keys, order or payload")
	}
	waitReleased()
	single, err := client.GetVertex(ctx, connect.NewRequest(&pb.GetVertexRequest{Key: "small"}))
	if err != nil || single.Msg.GetVertex().GetKey() != "small" || !bytes.Equal(single.Msg.GetVertex().GetBytes(), small) {
		t.Fatalf("singular read did not reuse returned credit: %v", err)
	}
	waitReleased()
	refusedPage, err := client.ScanVertices(ctx, connect.NewRequest(&pb.ScanVerticesRequest{Prefix: "window:", Limit: 1}))
	if refusedPage != nil || connect.CodeOf(err) != connect.CodeResourceExhausted || !strings.Contains(err.Error(), "response materialization") {
		t.Fatalf("oversized look-ahead produced a partial or uncharged page: %t/%v", refusedPage != nil, err)
	}
	waitReleased()
	keys, err := client.ScanVertexKeys(ctx, connect.NewRequest(&pb.ScanVertexKeysRequest{Prefix: "window:", Limit: 1}))
	if err != nil || !slices.Equal(keys.Msg.GetKeys(), []string{"window:a"}) || len(keys.Msg.GetNextCursor()) == 0 {
		t.Fatalf("keys-only scan did not get its original continuation: %v, %v", keys, err)
	}
	waitReleased()
	keyPage, err := client.ScanVertexKeys(ctx, connect.NewRequest(&pb.ScanVertexKeysRequest{Prefix: "charged:", Limit: 1}))
	if keyPage != nil || connect.CodeOf(err) != connect.CodeResourceExhausted || !strings.Contains(err.Error(), "response materialization") {
		t.Fatalf("keys-only cursor reached encoding without credit: %t/%v", keyPage != nil, err)
	}
	waitReleased()
	edgePage, err := client.ScanEdges(ctx, connect.NewRequest(&pb.ScanEdgesRequest{TailPrefix: "charged-tail", Limit: 1}))
	if edgePage != nil || connect.CodeOf(err) != connect.CodeResourceExhausted || !strings.Contains(err.Error(), "response materialization") {
		t.Fatalf("Edge cursor reached encoding without credit: %t/%v", edgePage != nil, err)
	}
	waitReleased()
	edgePage, err = client.ScanEdges(ctx, connect.NewRequest(&pb.ScanEdgesRequest{TailPrefix: "charged-tail", HeadPrefix: "charged:a", Limit: 1}))
	if err != nil || len(edgePage.Msg.GetEdges()) != 1 || edgePage.Msg.GetEdges()[0].GetHead() != longKey || len(edgePage.Msg.GetNextCursor()) != 0 {
		t.Fatalf("admitted long Edge key did not reuse returned credit: %v", err)
	}
	waitReleased()
	for _, order := range []pb.ScanOrder{pb.ScanOrder_SCAN_ORDER_ASC, pb.ScanOrder_SCAN_ORDER_DESC} {
		first, last := "scan:a", "scan:c"
		if order == pb.ScanOrder_SCAN_ORDER_DESC {
			first, last = last, first
		}
		request := &pb.ScanVerticesRequest{Prefix: "scan:", Limit: 2, Order: order}
		page, err := client.ScanVertices(ctx, connect.NewRequest(request))
		if err != nil || len(page.Msg.GetVertices()) != 2 || page.Msg.GetVertices()[0].GetKey() != first ||
			page.Msg.GetVertices()[1].GetKey() != "scan:b" || len(page.Msg.GetNextCursor()) == 0 {
			t.Fatalf("admitted first page (%v) failed: %v, %v", order, page, err)
		}
		waitReleased()
		request.Cursor = page.Msg.GetNextCursor()
		page, err = client.ScanVertices(ctx, connect.NewRequest(request))
		if err != nil || len(page.Msg.GetVertices()) != 1 || page.Msg.GetVertices()[0].GetKey() != last || len(page.Msg.GetNextCursor()) != 0 {
			t.Fatalf("admitted final page (%v) failed: %v, %v", order, page, err)
		}
		waitReleased()
	}
}

func TestPublicDataStoredEdgePointReadsReturnFoldWorkspaceBeforeEncoding(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	config, err := NewConfig([]string{
		"LANTERN_STRICT_CONFIG=true", "LANTERN_DATA_DIR=" + t.TempDir(),
		"LANTERN_MAX_KEY_LEN=65536", "LANTERN_SEARCH_ENABLED=false",
	})
	if err != nil {
		t.Fatal(err)
	}
	rt, closeRuntime, err := NewServingRuntime(config.Receipts, config.Cache, config.Search,
		config.MutationLog, config.Replication, config.Backup, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeRuntime)
	primary := rt.Executor()
	if _, err := NewRuntimeCertified(rt, primary, rt.Replication(), config.Net); err != nil {
		t.Fatal(err)
	}
	const tail = "point:tail"
	deadline := time.Now().UTC().Truncate(time.Second).Add(time.Hour)
	wide := &pb.Edge{Tail: tail, Head: "point:wide:" + strings.Repeat("w", 40<<10), Weight: 5, Expiration: timestamppb.New(deadline)}
	narrow := &pb.Edge{Tail: tail, Head: "point:small", Weight: 3, Expiration: wide.GetExpiration()}
	public := primary.Public()
	if _, err := public.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
		{Key: tail}, {Key: wide.GetHead()}, {Key: narrow.GetHead()},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := public.PutEdges(ctx, &pb.PutEdgesRequest{Edges: []*pb.Edge{wide, narrow}}); err != nil {
		t.Fatal(err)
	}
	finalDeadline := timestamppb.New(deadline.Add(time.Hour))
	if _, err := public.AddEdge(ctx, &pb.AddEdgeRequest{Edge: &pb.Edge{
		Tail: tail, Head: wide.GetHead(), Weight: 2, Expiration: finalDeadline,
	}}); err != nil {
		t.Fatal(err)
	}
	wantWide := &pb.Edge{Tail: tail, Head: wide.GetHead(), Weight: 7, Expiration: finalDeadline}
	db, origin := rt.GraphStore(), rt.NodeID()
	revision, seq := db.CommittedRevision(), primary.LocalSeq(origin)

	security, closeSecurity, err := NewSecurityRuntime(ctx, config.Security, rt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeSecurity)
	admission := newPublicDataAdmission(128 << 10)
	_, handler, err := security.dataHTTPHandler(primary, admission, false,
		connect.WithInterceptors(NewValidationInterceptor(config.Validation).ConnectInterceptor()))
	if err != nil {
		t.Fatal(err)
	}
	completed := make(chan bool, 1)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		defer func() { completed <- req.ProtoMajor == 2 && req.Header.Get("Content-Encoding") == "gzip" }()
		handler.ServeHTTP(w, req)
	}))
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	server.Config.Protocols = protocols
	server.Start()
	defer server.Close()
	httpClient := &http.Client{Transport: &http.Transport{Protocols: protocols}}
	defer httpClient.CloseIdleConnections()
	// Gzip binds both procedures to the configured decode credit independent
	// of their actual input widths; the default response is binary Protobuf.
	client := graphv1connect.NewLanternServiceClient(httpClient, server.URL, connect.WithSendGzip(), connect.WithCompressMinBytes(1))
	run := func(t *testing.T, headroom uint64, read func() (proto.Message, error)) (proto.Message, error) {
		t.Helper()
		admission.mu.Lock()
		admission.maxBytes = admission.decodeCharge + headroom
		admission.mu.Unlock()
		msg, err := read()
		select {
		case ok := <-completed:
			if !ok {
				t.Fatal("point read did not use the configured compressed HTTP/2 input")
			}
		case <-ctx.Done():
			t.Fatal("point read did not return", ctx.Err())
		}
		admission.mu.Lock()
		active, reserved := admission.active, admission.bytes
		admission.mu.Unlock()
		if pins, gotRev, gotSeq := db.StorageObservation().GraphReadViews, db.CommittedRevision(), primary.LocalSeq(origin); active != 0 || reserved != 0 || pins != 0 || gotRev != revision || gotSeq != seq {
			t.Fatalf("point read left %d requests/%d bytes/%d pins or changed revision/Origin: %d/%d, want %d/%d",
				active, reserved, pins, gotRev, gotSeq, revision, seq)
		}
		return msg, err
	}
	one := func(head string) func() (proto.Message, error) {
		return func() (proto.Message, error) {
			response, err := client.GetEdge(ctx, connect.NewRequest(&pb.GetEdgeRequest{Tail: tail, Head: head}))
			if err != nil {
				return nil, err
			}
			return response.Msg, nil
		}
	}
	found := &pb.EdgeKey{Tail: tail, Head: wide.GetHead()}
	small := &pb.EdgeKey{Tail: tail, Head: narrow.GetHead()}
	missZ, missA := &pb.EdgeKey{Tail: tail, Head: "point:z"}, &pb.EdgeKey{Tail: tail, Head: "point:a"}
	batch := func() (proto.Message, error) {
		response, err := client.GetEdges(ctx, connect.NewRequest(&pb.GetEdgesRequest{Edges: []*pb.EdgeKey{found, missZ, small, missA, found, missZ}}))
		if err != nil {
			return nil, err
		}
		return response.Msg, nil
	}
	const headroom = 1875 << 10
	if msg, err := run(t, headroom, one(narrow.GetHead())); err != nil || !proto.Equal(msg, &pb.GetEdgeResponse{Edge: narrow}) {
		t.Fatalf("narrow control = %v", err)
	}
	for _, tc := range []struct {
		name string
		read func() (proto.Message, error)
		want proto.Message
	}{
		{"GetEdge", one(wide.GetHead()), &pb.GetEdgeResponse{Edge: wantWide}},
		{"GetEdges", batch, &pb.GetEdgesResponse{Edges: []*pb.Edge{wantWide, narrow, wantWide}, Missing: []*pb.EdgeKey{missZ, missA, missZ}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if msg, err := run(t, 448<<10, tc.read); msg != nil || connect.CodeOf(err) != connect.CodeResourceExhausted ||
				!strings.Contains(err.Error(), "response materialization") {
				t.Fatalf("tight budget did not refuse the point read itself: %v", err)
			}
			if msg, err := run(t, 3<<20, tc.read); err != nil || !proto.Equal(msg, tc.want) {
				t.Fatalf("generous control (bytes=%d) changed the exact point result: %v", proto.Size(msg), err)
			}
			if msg, err := run(t, headroom, tc.read); err != nil || !proto.Equal(msg, tc.want) {
				encode := publicDataEncodingScratch + publicDataEncodingMultiplier*uint64(proto.Size(tc.want))
				t.Fatalf("point read with %d bytes after input (encoding %d): response=%d bytes, err=%v", headroom, encode, proto.Size(msg), err)
			}
		})
	}
}

func TestPublicDataStoredPrefixCountsUseHTTPWorkspace(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	config, err := NewConfig([]string{
		"LANTERN_STRICT_CONFIG=true", "LANTERN_DATA_DIR=" + t.TempDir(),
		"LANTERN_MAX_KEY_LEN=1048576", "LANTERN_SEARCH_ENABLED=false",
	})
	if err != nil {
		t.Fatal(err)
	}
	rt, closeRuntime, err := NewServingRuntime(config.Receipts, config.Cache, config.Search,
		config.MutationLog, config.Replication, config.Backup, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeRuntime)
	primary := rt.Executor()
	if _, err := NewRuntimeCertified(rt, primary, rt.Replication(), config.Net); err != nil {
		t.Fatal(err)
	}
	if _, err := primary.Public().PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
		{Key: "v:a:1" + strings.Repeat("x", 256<<10), Value: &pb.Vertex_Bytes{Bytes: make([]byte, 192<<10)}},
		{Key: "v:a:2" + strings.Repeat("x", 256<<10)},
		{Key: "v:b:" + strings.Repeat("x", 320<<10)},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := primary.Public().PutEdges(ctx, &pb.PutEdgesRequest{Edges: []*pb.Edge{
		{Tail: "tail", Head: "e:a:live", Weight: 1},
		{Tail: "tail", Head: "e:a:elapsed", Weight: 1},
		{Tail: "tail", Head: "e:b:" + strings.Repeat("x", 96<<10), Weight: 1},
	}}); err != nil {
		t.Fatal(err)
	}
	// Seed already elapsed rows on disk without a sleep or a born-expired Put.
	db := rt.GraphStore()
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	expires := time.Now().Add(-time.Minute)
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for _, key := range []string{"data:v:a:0" + strings.Repeat("x", 256<<10), "data:e:a:elapsed"} {
			value := &pb.Vertex{Key: key, Expiration: timestamppb.New(expires)}
			if err := rows.PutVertex(w, gen, key, graphstore.Vertex[*pb.Vertex]{Value: value, Expiration: expires}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	revision := db.CommittedRevision()

	admission := newPublicDataAdmission(16 << 10)
	// Compressed input takes an independent decode quote; exactly 1152 KiB
	// remain for read work, or for encoding the small scalar after settlement.
	admission.maxBytes = admission.decodeCharge + 1152<<10
	security, closeSecurity, err := NewSecurityRuntime(ctx, config.Security, rt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeSecurity)
	_, handler, err := security.dataHTTPHandler(primary, admission, false,
		connect.WithInterceptors(NewValidationInterceptor(config.Validation).ConnectInterceptor()))
	if err != nil {
		t.Fatal(err)
	}
	finished := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		defer func() { finished <- struct{}{} }()
		handler.ServeHTTP(w, req)
	}))
	defer server.Close()
	client := graphv1connect.NewLanternServiceClient(server.Client(), server.URL,
		connect.WithProtoJSON(), connect.WithSendGzip(), connect.WithCompressMinBytes(1))
	checkReturned := func(t *testing.T) {
		t.Helper()
		select {
		case <-finished:
		case <-ctx.Done():
			t.Fatal("public count did not return its reservation", ctx.Err())
		}
		admission.mu.Lock()
		defer admission.mu.Unlock()
		if admission.bytes != 0 || admission.active != 0 {
			t.Fatalf("count retained %d bytes in %d requests", admission.bytes, admission.active)
		}
		if pins := db.StorageObservation().GraphReadViews; pins != 0 || db.CommittedRevision() != revision {
			t.Fatalf("count changed the committed cut or retained a pin: revision=%d pins=%d", db.CommittedRevision(), pins)
		}
	}
	for _, tc := range []struct {
		name, small, wide string
		wantSmall         uint64
		call              func(string) (count uint64, responded bool, err error)
	}{
		{"vertex count", "v:a:", "v:", 2, func(prefix string) (uint64, bool, error) {
			resp, err := client.CountVerticesByPrefix(ctx, connect.NewRequest(&pb.CountVerticesByPrefixRequest{Prefix: prefix}))
			if resp == nil {
				return 0, false, err
			}
			return resp.Msg.GetCount(), true, err
		}},
		{"vertex dry run", "v:a:", "v:", 2, func(prefix string) (uint64, bool, error) {
			resp, err := client.DeleteVerticesByPrefix(ctx, connect.NewRequest(&pb.DeleteVerticesByPrefixRequest{Prefix: prefix, DryRun: true, Limit: 10}))
			if resp == nil {
				return 0, false, err
			}
			return resp.Msg.GetDeleted(), true, err
		}},
		{"edge dry run", "e:a:", "e:", 1, func(prefix string) (uint64, bool, error) {
			resp, err := client.DeleteEdgesByPrefix(ctx, connect.NewRequest(&pb.DeleteEdgesByPrefixRequest{TailPrefix: "tail", HeadPrefix: prefix, DryRun: true, Limit: 10}))
			if resp == nil {
				return 0, false, err
			}
			return resp.Msg.GetDeleted(), true, err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, prefix := range []string{tc.small, tc.wide, tc.small} {
				count, responded, err := tc.call(prefix)
				checkReturned(t)
				if prefix == tc.small {
					if err != nil || !responded || count != tc.wantSmall {
						t.Errorf("admitted count for %q = %d/%t/%v, want %d", prefix, count, responded, err, tc.wantSmall)
					}
				} else if responded || connect.CodeOf(err) != connect.CodeResourceExhausted || !strings.Contains(err.Error(), "response materialization") {
					t.Errorf("oversized read for %q = %d/%t/%v, want no count and workspace refusal", prefix, count, responded, err)
				}
			}
		})
	}
}

func TestPublicDataStoredSearchMaterializationSharesHTTPReservation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	t.Setenv("LANTERN_DATA_DIR", t.TempDir())
	t.Setenv("LANTERN_MAX_KEY_LEN", "1048576")
	config, err := NewConfig(os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	open := func(searchEnabled bool) (*dataruntime.Executor, func()) {
		t.Helper()
		search := config.Search
		search.Enabled = searchEnabled
		runtime, closeRuntime, err := NewServingRuntime(config.Receipts, config.Cache, search, config.MutationLog, config.Replication, backup.Config{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(closeRuntime)
		limits := query.DefaultLimits()
		limits.Enabled = searchEnabled
		return runtime.Executor().WithSearchLimits(limits), closeRuntime
	}
	seed, closeSeed := open(false)
	owned := bytes.Repeat([]byte{0xfe}, 64<<10) // payload is binary, so keys own rank evidence
	wideCandidate := "discard:" + strings.Repeat("-", 900<<10)
	widePageKey := "paged:z" + strings.Repeat("-", 96<<10)
	if _, err := seed.Public().PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
		{Key: "huge:alpha", Value: &pb.Vertex_Bytes{Bytes: bytes.Repeat([]byte{0xff}, 400<<10)}},
		{Key: "held:alpha", Value: &pb.Vertex_Bytes{Bytes: owned}},
		{Key: "held:bravo", Value: &pb.Vertex_Bytes{Bytes: owned}},
		{Key: "held:charlie", Value: &pb.Vertex_Bytes{Bytes: owned}},
		{Key: wideCandidate, Value: &pb.Vertex_String_{String_: "witness"}},
		{Key: "retained:a", Value: &pb.Vertex_String_{String_: "witness"}},
		{Key: "paged:a", Value: &pb.Vertex_String_{String_: "pageneedle"}},
		{Key: widePageKey, Value: &pb.Vertex_String_{String_: "pageneedle"}},
	}}); err != nil {
		t.Fatal(err)
	}
	// Build the derived base from this closed graph so the targeted rank needs
	// no incidental mutation-delta Vertex hydration during the test.
	closeSeed()
	executor, _ := open(true)
	// Rebuilding a nonempty base is deliberately deferred until after reopen.
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		ready, err := executor.Public().SearchVertices(ctx, &pb.SearchVerticesRequest{Query: "huge", Prefix: "huge:", Limit: 1})
		if err == nil {
			if len(ready.GetHits()) != 1 || ready.GetHits()[0].GetKey() != "huge:alpha" {
				t.Fatal("stored Search base did not discover the seeded key", ready)
			}
			break
		}
		if connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
			t.Fatal("stored Search base did not become readable", err)
		case <-tick.C:
		}
	}
	admission := newPublicDataAdmission(16 << 10)
	headroom := func(bytes uint64) {
		admission.mu.Lock()
		defer admission.mu.Unlock()
		admission.maxBytes = admission.decodeCharge + bytes
	}
	headroom(3 << 20)
	handler := admission.handler(service.NewLanternServiceConnectHandler(executor))
	finished := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		defer func() { finished <- struct{}{} }()
		handler.ServeHTTP(w, req)
	}))
	defer server.Close()
	client := graphv1connect.NewLanternServiceClient(server.Client(), server.URL, connect.WithProtoJSON(), connect.WithSendGzip())
	call := func(request *pb.SearchVerticesRequest) (*connect.Response[pb.SearchVerticesResponse], error) {
		t.Helper()
		response, err := client.SearchVertices(ctx, connect.NewRequest(request))
		select {
		case <-finished:
		case <-ctx.Done():
			t.Fatal("Search did not return its request reservation", ctx.Err())
		}
		admission.mu.Lock()
		defer admission.mu.Unlock()
		if admission.active != 0 || admission.bytes != 0 {
			t.Fatalf("Search returned with %d active requests and %d bytes", admission.active, admission.bytes)
		}
		return response, err
	}
	full := pb.SearchProjection_SEARCH_PROJECTION_FULL_VERTEX
	request := &pb.SearchVerticesRequest{Query: "huge", Prefix: "huge:", Limit: 1, Projection: full}
	if response, err := call(request); response != nil || connect.CodeOf(err) != connect.CodeResourceExhausted || !strings.Contains(err.Error(), "response materialization") {
		t.Fatalf("oversized stored result bypassed hydration admission: %t/%v", response != nil, err)
	}
	request.Projection = pb.SearchProjection_SEARCH_PROJECTION_KEY_SCORE
	if response, err := call(request); err != nil || len(response.Msg.GetHits()) != 1 || response.Msg.GetHits()[0].GetKey() != "huge:alpha" || response.Msg.GetHits()[0].GetVertex() != nil {
		t.Fatalf("key-only ranked projection changed: %t/%v", response != nil, err)
	}
	request = &pb.SearchVerticesRequest{Query: "held", Prefix: "held:", Limit: 1, Projection: full}
	first, err := call(request)
	if err != nil || len(first.Msg.GetHits()) != 1 || first.Msg.GetHits()[0].GetKey() != "held:alpha" || len(first.Msg.GetNextCursor()) == 0 {
		t.Fatalf("initial ranked window not retained: %t/%v", first != nil, err)
	}
	request.Cursor = first.Msg.GetNextCursor()
	if _, err := executor.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "held:bravo", Value: &pb.Vertex_String_{String_: "new"}}}); err != nil {
		t.Fatal(err)
	}
	headroom(32 << 10)
	if response, err := call(request); response != nil || connect.CodeOf(err) != connect.CodeResourceExhausted || !strings.Contains(err.Error(), "response materialization") {
		t.Fatalf("held cursor bypassed clone admission: %t/%v", response != nil, err)
	}
	headroom(3 << 20)
	continued, err := call(request)
	if err != nil || len(continued.Msg.GetHits()) != 1 || continued.Msg.GetHits()[0].GetKey() != "held:bravo" ||
		!bytes.Equal(continued.Msg.GetHits()[0].GetVertex().GetBytes(), owned) || len(continued.Msg.GetNextCursor()) == 0 {
		t.Fatalf("old cursor lost its exact held hit after refusal and replacement: %t/%v", continued != nil, err)
	}
	request.Cursor = continued.Msg.GetNextCursor()
	final, err := call(request)
	if err != nil || len(final.Msg.GetHits()) != 1 || final.Msg.GetHits()[0].GetKey() != "held:charlie" || len(final.Msg.GetNextCursor()) != 0 {
		t.Fatalf("terminal cursor changed: %t/%v", final != nil, err)
	}

	request = &pb.SearchVerticesRequest{Query: "witness", Prefix: "retained:", Limit: 1, Projection: pb.SearchProjection_SEARCH_PROJECTION_KEY_SCORE}
	// Enough to encode the small result, but not to materialize the wide
	// stored candidate that must be checked before applying the key prefix.
	headroom(1280 << 10)
	if response, err := call(request); response != nil || connect.CodeOf(err) != connect.CodeResourceExhausted || !strings.Contains(err.Error(), "response materialization") {
		t.Fatalf("wide stored candidate bypassed Search workspace admission: %t/%v", response != nil, err)
	}
	headroom(3 << 20)
	retried, err := call(request)
	if err != nil || len(retried.Msg.GetHits()) != 1 || retried.Msg.GetHits()[0].GetKey() != "retained:a" || len(retried.Msg.GetNextCursor()) != 0 {
		t.Fatalf("retry changed the prefix-scoped rank: %t/%v", retried != nil, err)
	}

	request = &pb.SearchVerticesRequest{Query: "pageneedle", Prefix: "paged:", Limit: 2}
	ranked, err := call(request)
	if err != nil || len(ranked.Msg.GetHits()) != 2 || ranked.Msg.GetHits()[0].GetKey() != "paged:a" || ranked.Msg.GetHits()[1].GetKey() != widePageKey {
		t.Fatalf("wide key was not the second ranked hit: %t/%v", ranked != nil, err)
	}
	want := ranked.Msg.GetHits()[1]
	terminal := &pb.SearchVerticesResponse{Hits: []*pb.SearchHit{want}, EffectiveLimit: 1}
	encoded, err := protoschema.ProtoJSONSizeBound(terminal.ProtoReflect(), 1<<20)
	if err != nil {
		t.Fatal("terminal Search response exceeds the fixture's JSON bound", err)
	}
	for _, projection := range []pb.SearchProjection{
		pb.SearchProjection_SEARCH_PROJECTION_UNSPECIFIED, pb.SearchProjection_SEARCH_PROJECTION_KEY_SCORE,
	} {
		headroom(3 << 20)
		request = &pb.SearchVerticesRequest{Query: "pageneedle", Prefix: "paged:", Limit: 1, Projection: projection}
		first, err := call(request)
		if err != nil || len(first.Msg.GetHits()) != 1 || first.Msg.GetHits()[0].GetKey() != "paged:a" || len(first.Msg.GetNextCursor()) == 0 {
			t.Fatalf("%v did not retain the wide key in its continuation: %t/%v", projection, first != nil, err)
		}
		request.Cursor = first.Msg.GetNextCursor()
		headroom(32 << 10)
		if response, err := call(request); response != nil || connect.CodeOf(err) != connect.CodeResourceExhausted || !strings.Contains(err.Error(), "response materialization") {
			t.Errorf("%v reached encoding without clone credit: %t/%v", projection, response != nil, err)
		}
		// Encoding fits alone, but not while the outgoing key is still owned.
		headroom(publicDataEncodingScratch + publicDataEncodingMultiplier*uint64(encoded))
		if response, err := call(request); response != nil || connect.CodeOf(err) != connect.CodeResourceExhausted || !strings.Contains(err.Error(), "response encoding") {
			t.Errorf("%v did not retain clone credit through encoding: %t/%v", projection, response != nil, err)
		}
		headroom(3 << 20)
		page, err := call(request)
		if err != nil || len(page.Msg.GetHits()) != 1 || page.Msg.GetHits()[0].GetKey() != want.GetKey() ||
			page.Msg.GetHits()[0].GetScore() != want.GetScore() || page.Msg.GetHits()[0].GetVertex() != nil || len(page.Msg.GetNextCursor()) != 0 {
			t.Fatalf("%v did not return the same ranked hit after refusal: %t/%v", projection, page != nil, err)
		}
	}
}

func TestPublicDataStoredIlluminateMaterializationSharesHTTPReservation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0)
	stage, err := dataruntime.RestoreNamespacedGraphOnlyStorage(ctx, graph, db)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := dataruntime.NewTarpGraphServingRuntime(ctx, graph, db, mutationlog.Options{Capacity: 8}, stage, keyspace.Version)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	api := runtime.Executor().Public()
	if _, err := api.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
		{Key: "large", Value: &pb.Vertex_Bytes{Bytes: bytes.Repeat([]byte{7}, 400<<10)}},
		{Key: "root", Value: &pb.Vertex_String_{String_: "root"}},
		{Key: "route:a", Value: &pb.Vertex_String_{String_: "first"}},
		{Key: "route:b", Value: &pb.Vertex_String_{String_: "second"}},
	}}); err != nil {
		t.Fatal(err)
	}
	expires := timestamppb.New(time.Now().Add(time.Hour).UTC())
	if _, err := api.PutEdges(ctx, &pb.PutEdgesRequest{Edges: []*pb.Edge{
		{Tail: "root", Head: "route:a", Weight: 1, Expiration: expires},
		{Tail: "root", Head: "route:b", Weight: 4, Expiration: expires},
		{Tail: "route:a", Head: "route:b", Weight: 1, Expiration: expires},
	}}); err != nil {
		t.Fatal(err)
	}
	admission := newPublicDataAdmission(16 << 10)
	headroom := func(bytes uint64) {
		admission.mu.Lock()
		defer admission.mu.Unlock()
		admission.maxBytes = admission.decodeCharge + bytes
	}
	headroom(3 << 20)
	handler := admission.handler(service.NewLanternServiceConnectHandler(runtime.Executor()))
	finished := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		defer func() { finished <- struct{}{} }()
		handler.ServeHTTP(w, req)
	}))
	defer server.Close()
	client := graphv1connect.NewLanternServiceClient(server.Client(), server.URL, connect.WithProtoJSON(), connect.WithSendGzip())
	call := func(request *pb.IlluminateRequest) (*connect.Response[pb.IlluminateResponse], error) {
		t.Helper()
		response, err := client.Illuminate(ctx, connect.NewRequest(request))
		select {
		case <-finished:
		case <-ctx.Done():
			t.Fatal("Illuminate did not return its reservation", ctx.Err())
		}
		admission.mu.Lock()
		defer admission.mu.Unlock()
		if admission.active != 0 || admission.bytes != 0 {
			t.Fatalf("Illuminate returned with %d active requests and %d bytes", admission.active, admission.bytes)
		}
		return response, err
	}
	for _, request := range []*pb.IlluminateRequest{
		{Seed: "large", Params: &pb.IlluminateRequest_Bfs{Bfs: &pb.BfsParams{Step: 1, FanOut: 1}}},
		{Seed: "large", Params: &pb.IlluminateRequest_Ppr{Ppr: &pb.PprParams{TopN: 1}}},
		{Seed: "large", Params: &pb.IlluminateRequest_Community{Community: &pb.LocalCommunityParams{MaxSize: 2}}},
	} {
		if response, err := call(request); response != nil || connect.CodeOf(err) != connect.CodeResourceExhausted || !strings.Contains(err.Error(), "response materialization") {
			t.Fatalf("%T bypassed stored seed admission: %t/%v", request.GetParams(), response != nil, err)
		}
	}
	reduced := &pb.IlluminateRequest{Seed: "root", VertexPrefix: "route:", Params: &pb.IlluminateRequest_Bfs{
		Bfs: &pb.BfsParams{Step: 2, FanOut: 2, Objective: pb.Objective_OBJECTIVE_MINIMIZE, Reduction: pb.Reduction_REDUCTION_SHORTEST_PATH_TREE},
	}}
	headroom(8 << 10)
	if response, err := call(reduced); response != nil || connect.CodeOf(err) != connect.CodeResourceExhausted || !strings.Contains(err.Error(), "response materialization") {
		t.Fatalf("detached Graph assembly bypassed the request reservation: %t/%v", response != nil, err)
	}
	headroom(3 << 20)
	response, err := call(reduced)
	if err != nil {
		t.Fatal(err)
	}
	vertices, edges := response.Msg.GetGraph().GetVertices(), response.Msg.GetGraph().GetEdges()
	values := make(map[string]string, len(vertices))
	for _, vertex := range vertices {
		values[vertex.GetKey()] = vertex.GetString_()
	}
	if len(values) != 3 || values["root"] != "root" || values["route:a"] != "first" || values["route:b"] != "second" || len(edges) != 2 {
		t.Fatalf("reduced Graph changed after reservation: %v", response.Msg)
	}
	heads := map[string]string{"root": "route:a", "route:a": "route:b"}
	for _, edge := range edges {
		if heads[edge.GetTail()] != edge.GetHead() || edge.GetWeight() != 1 || !edge.GetExpiration().AsTime().Equal(expires.AsTime()) {
			t.Fatalf("weighted shortest-path Edge or TTL changed: %v", edge)
		}
		delete(heads, edge.GetTail())
	}
}

func TestPublicDataStoredDegreeMaterializationSharesHTTPReservation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0)
	stage, err := dataruntime.RestoreNamespacedGraphOnlyStorage(ctx, graph, db)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := dataruntime.NewTarpGraphServingRuntime(ctx, graph, db, mutationlog.Options{Capacity: 8}, stage, keyspace.Version)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	api := runtime.Executor().Public()
	if _, err := api.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: "n:b"}, {Key: "n:a"}, {Key: "n:c"}}}); err != nil {
		t.Fatal(err)
	}
	admission := newPublicDataAdmission(16 << 10)
	headroom := func(bytes uint64) {
		admission.mu.Lock()
		defer admission.mu.Unlock()
		admission.maxBytes = admission.decodeCharge + bytes
	}
	handler := admission.handler(service.NewLanternServiceConnectHandler(runtime.Executor()))
	finished := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		defer func() { finished <- struct{}{} }()
		handler.ServeHTTP(w, req)
	}))
	defer server.Close()
	client := graphv1connect.NewLanternServiceClient(server.Client(), server.URL, connect.WithProtoJSON(), connect.WithSendGzip())
	call := func() (*connect.Response[pb.TopVerticesByDegreeResponse], error) {
		response, err := client.TopVerticesByDegree(ctx, connect.NewRequest(&pb.TopVerticesByDegreeRequest{Prefix: "n:", K: 2}))
		select {
		case <-finished:
		case <-ctx.Done():
			t.Fatal("Degree request did not return its reservation", ctx.Err())
		}
		admission.mu.Lock()
		defer admission.mu.Unlock()
		if admission.active != 0 || admission.bytes != 0 {
			t.Fatalf("Degree ended with %d active requests and %d reserved bytes", admission.active, admission.bytes)
		}
		return response, err
	}
	headroom(256)
	if response, err := call(); response != nil || connect.CodeOf(err) != connect.CodeResourceExhausted || !strings.Contains(err.Error(), "materialization") {
		t.Fatalf("Degree HTTP ownership refusal = %v/%v", response, err)
	}
	headroom(3 << 20)
	response, err := call()
	if err != nil {
		t.Fatal(err)
	}
	entries := response.Msg.GetEntries()
	if len(entries) != 2 || entries[0].GetKey() != "n:a" || entries[1].GetKey() != "n:b" {
		t.Fatalf("Degree wire ties changed: %v", entries)
	}
}

func TestPublicDataStoredAdjacencyUsesHTTPWorkspace(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	config, err := NewConfig([]string{
		"LANTERN_STRICT_CONFIG=true", "LANTERN_DATA_DIR=" + t.TempDir(),
		"LANTERN_MAX_KEY_LEN=524288", "LANTERN_SEARCH_ENABLED=false",
	})
	if err != nil {
		t.Fatal(err)
	}
	rt, closeRuntime, err := NewServingRuntime(config.Receipts, config.Cache, config.Search,
		config.MutationLog, config.Replication, config.Backup, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeRuntime)
	primary := rt.Executor()
	if _, err := NewRuntimeCertified(rt, primary, rt.Replication(), config.Net); err != nil {
		t.Fatal(err)
	}
	const narrow, wide, winner = "rank:narrow", "rank:wide", "route:a"
	const pivot = "pivot:a"
	neighbor := "route:z:" + strings.Repeat("x", 288<<10)
	losingPivot := "pivot:z:" + strings.Repeat("x", 416<<10)
	deadline := timestamppb.New(time.Now().Add(time.Hour).Truncate(time.Second))
	if _, err := primary.Public().PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
		{Key: narrow}, {Key: wide}, {Key: winner}, {Key: neighbor}, {Key: pivot}, {Key: losingPivot},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := primary.Public().PutEdges(ctx, &pb.PutEdgesRequest{Edges: []*pb.Edge{
		{Tail: narrow, Head: winner, Weight: 5, Expiration: deadline}, {Tail: winner, Head: narrow, Weight: 3, Expiration: deadline},
		{Tail: wide, Head: winner, Weight: 5, Expiration: deadline}, {Tail: wide, Head: neighbor, Weight: 2, Expiration: deadline},
		{Tail: neighbor, Head: wide, Weight: 4, Expiration: deadline},
	}}); err != nil {
		t.Fatal(err)
	}
	db := rt.GraphStore()
	revision, seq := db.CommittedRevision(), primary.LocalSeq(rt.NodeID())
	security, closeSecurity, err := NewSecurityRuntime(ctx, config.Security, rt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeSecurity)
	admission := newPublicDataAdmission(16 << 10)
	_, handler, err := security.dataHTTPHandler(primary, admission, false,
		connect.WithInterceptors(NewValidationInterceptor(config.Validation).ConnectInterceptor()))
	if err != nil {
		t.Fatal(err)
	}
	finished := make(chan bool, 1)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		defer func() { finished <- req.ProtoMajor == 2 && req.Header.Get("Content-Encoding") == "gzip" }()
		handler.ServeHTTP(w, req)
	}))
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	server.Config.Protocols = protocols
	server.Start()
	defer server.Close()
	httpClient := &http.Client{Transport: &http.Transport{Protocols: protocols}}
	defer httpClient.CloseIdleConnections()
	client := graphv1connect.NewLanternServiceClient(httpClient, server.URL,
		connect.WithProtoJSON(), connect.WithSendGzip(), connect.WithCompressMinBytes(1))
	call := func(t *testing.T, budget uint64, run func() (proto.Message, error)) (proto.Message, error) {
		t.Helper()
		admission.mu.Lock()
		admission.maxBytes = admission.decodeCharge + budget
		admission.mu.Unlock()
		msg, err := run()
		select {
		case ok := <-finished:
			if !ok {
				t.Fatal("adjacency request did not use the configured compressed HTTP/2 input")
			}
		case <-ctx.Done():
			t.Fatal("adjacency request did not return", ctx.Err())
		}
		admission.mu.Lock()
		defer admission.mu.Unlock()
		if views := db.StorageObservation().GraphReadViews; admission.active != 0 || admission.bytes != 0 || views != 0 ||
			db.CommittedRevision() != revision || primary.LocalSeq(rt.NodeID()) != seq {
			t.Fatalf("adjacency request retained %d owners/%d bytes/%d views or changed the cut", admission.active, admission.bytes, views)
		}
		return msg, err
	}
	check := func(t *testing.T, handoffBudget uint64, run func(bool) (proto.Message, error)) {
		t.Helper()
		const headroom = 1152 << 10
		if _, err := call(t, headroom, func() (proto.Message, error) { return run(false) }); err != nil {
			t.Fatalf("narrow adjacency control did not fit: %v", err)
		}
		broad := func() (proto.Message, error) { return run(true) }
		if msg, err := call(t, headroom, broad); msg != nil || connect.CodeOf(err) != connect.CodeResourceExhausted ||
			!strings.Contains(err.Error(), "response materialization") {
			t.Errorf("wide adjacency under %d bytes: compact response bytes=%d, err=%v; want read workspace refusal", headroom, proto.Size(msg), err)
		}
		msg, err := call(t, 16<<20, broad)
		if err != nil || msg == nil || proto.Size(msg) > 256 {
			t.Fatalf("same query failed after capacity returned or did not remain compact: bytes=%d, %v", proto.Size(msg), err)
		}
		// The read peak and the compact result with its encoder each fit.
		// Encoding must not also pay for the already closed read.
		if msg, err := call(t, handoffBudget, broad); err != nil || msg == nil {
			t.Fatalf("adjacency response with %d bytes after input = %d bytes/%v", handoffBudget, proto.Size(msg), err)
		}
	}
	const foldHandoffBudget = 11 << 19
	t.Run("BFS", func(t *testing.T) {
		check(t, foldHandoffBudget, func(broad bool) (proto.Message, error) {
			prefix := winner
			if broad {
				prefix = "route:" // Includes the lower-weight neighbor, not returned by fan-out 1.
			}
			res, err := client.Illuminate(ctx, connect.NewRequest(&pb.IlluminateRequest{
				Seed: wide, VertexPrefix: prefix, Params: &pb.IlluminateRequest_Bfs{Bfs: &pb.BfsParams{Step: 1, FanOut: 1}},
			}))
			if res == nil {
				return nil, err
			}
			g := res.Msg.GetGraph()
			v, e := g.GetVertices(), g.GetEdges()
			if len(v) != 2 || (v[0].GetKey() != wide || v[1].GetKey() != winner) && (v[1].GetKey() != wide || v[0].GetKey() != winner) ||
				len(e) != 1 || e[0].GetTail() != wide || e[0].GetHead() != winner ||
				e[0].GetWeight() != 5 || !proto.Equal(e[0].GetExpiration(), deadline) {
				t.Fatal("BFS changed the winning Edge, TTL or result size")
			}
			return res.Msg, err
		})
	})
	for _, tc := range []struct {
		name      string
		direction pb.TopVerticesByDegreeRequest_Direction
		small     uint64
		large     uint64
		weights   [2]float64
	}{
		{"OUT", pb.TopVerticesByDegreeRequest_DIRECTION_OUT, 1, 2, [2]float64{5, 7}},
		{"IN", pb.TopVerticesByDegreeRequest_DIRECTION_IN, 1, 1, [2]float64{3, 4}},
		{"BOTH", pb.TopVerticesByDegreeRequest_DIRECTION_BOTH, 2, 3, [2]float64{8, 11}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check(t, foldHandoffBudget, func(broad bool) (proto.Message, error) {
				key, degree, weighted := narrow, tc.small, tc.weights[0]
				if broad {
					key, degree, weighted = wide, tc.large, tc.weights[1]
				}
				res, err := client.TopVerticesByDegree(ctx, connect.NewRequest(&pb.TopVerticesByDegreeRequest{
					Prefix: key, K: 1, Direction: tc.direction, Weighted: true,
				}))
				if res == nil {
					return nil, err
				}
				entries := res.Msg.GetEntries()
				if len(entries) != 1 || entries[0].GetKey() != key || entries[0].GetDegree() != degree || entries[0].GetWeightedDegree() != weighted {
					t.Fatalf("degree result did not count an off-prefix neighbor exactly: %v", entries)
				}
				return res.Msg, err
			})
		})
	}
	t.Run("LosingDegreeCandidate", func(t *testing.T) {
		check(t, 8<<20, func(broad bool) (proto.Message, error) {
			prefix := pivot
			if broad {
				prefix = "pivot:"
			}
			res, err := client.TopVerticesByDegree(ctx, connect.NewRequest(&pb.TopVerticesByDegreeRequest{Prefix: prefix, K: 1}))
			if res == nil {
				return nil, err
			}
			if entries := res.Msg.GetEntries(); len(entries) != 1 || entries[0].GetKey() != pivot || entries[0].GetDegree() != 0 {
				t.Fatal("Degree changed the lexical tie between zero-degree candidates")
			}
			return res.Msg, err
		})
	})
}

func TestPublicDataStoredReceiptStatusSharesHTTPReservation(t *testing.T) {
	node := openCountedPumpTestNode(t, t.TempDir(), hlc.NodeID{1}, true, true, NetConfig{})
	capability, err := node.primary.GetReceiptCapability(t.Context(), &pb.GetReceiptCapabilityRequest{})
	if err != nil || !capability.GetEnabled() {
		t.Fatal("native Receipt capability", err)
	}
	var epoch mutationreceipt.Epoch
	copy(epoch[:], capability.GetPolicy().GetDeploymentEpoch())
	id, err := mutationreceipt.NewID(epoch, time.UnixMilli(int64(capability.GetServerNowUnixMs())), [24]byte{1})
	if err != nil {
		t.Fatal(err)
	}
	admission := newPublicDataAdmission(16 << 10)
	admission.maxBytes = admission.decodeCharge + 1<<20
	handler := admission.handler(service.NewLanternServiceConnectHandler(node.primary))
	done := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		defer func() { done <- struct{}{} }()
		handler.ServeHTTP(w, req)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client := graphv1connect.NewLanternServiceClient(server.Client(), server.URL)
	singular := connect.NewRequest(&pb.GetReceiptStatusRequest{OperationId: id.Bytes()})
	plural := connect.NewRequest(&pb.GetReceiptStatusesRequest{OperationIds: [][]byte{id.Bytes(), id.Bytes()}})
	waitReleased := func() {
		t.Helper()
		select {
		case <-done:
		case <-ctx.Done():
			t.Fatal("receipt status did not release its request", ctx.Err())
		}
		admission.mu.Lock()
		defer admission.mu.Unlock()
		if admission.bytes != 0 || admission.active != 0 {
			t.Fatalf("finished receipt status retained %d bytes in %d owners", admission.bytes, admission.active)
		}
	}
	out, err := client.GetReceiptStatus(ctx, singular)
	if out != nil || connect.CodeOf(err) != connect.CodeResourceExhausted || !strings.Contains(err.Error(), "response materialization") {
		t.Fatalf("singular absence read escaped fixed work admission: %v", err)
	}
	waitReleased()
	many, err := client.GetReceiptStatuses(ctx, plural)
	if many != nil || connect.CodeOf(err) != connect.CodeResourceExhausted || !strings.Contains(err.Error(), "response materialization") {
		t.Fatalf("plural absence read escaped fixed work admission: %v", err)
	}
	waitReleased()
	admission.mu.Lock()
	admission.maxBytes = publicDataPoolBytes
	admission.mu.Unlock()
	many, err = client.GetReceiptStatuses(ctx, plural)
	if err != nil || len(many.Msg.GetStatuses()) != 2 {
		t.Fatal("admitted retry lost request-order status", err)
	}
	for _, status := range many.Msg.GetStatuses() {
		if status.GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_NOT_YET_OBSERVED ||
			!bytes.Equal(status.GetOperationId(), id.Bytes()) {
			t.Fatalf("admitted absence response = %v", status)
		}
	}
	waitReleased()
}
