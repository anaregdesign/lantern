package provider

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
)

type admittedPublicDataFixture struct {
	graphv1connect.UnimplementedLanternServiceHandler
}

func (admittedPublicDataFixture) GetVertices(context.Context, *connect.Request[pb.GetVerticesRequest]) (*connect.Response[pb.GetVerticesResponse], error) {
	return connect.NewResponse(&pb.GetVerticesResponse{}), nil
}

func TestPublicDataAdmissionBeforeBodyAndAcrossRoutes(t *testing.T) {
	if got := newPublicDataAdmission(0).maxActive; got != 2 {
		t.Fatalf("unlimited setting reserved %d maximum-sized requests, want 2", got)
	}
	for _, http2 := range []bool{false, true} {
		name := "HTTP1"
		if http2 {
			name = "HTTP2"
		}
		t.Run(name, func(t *testing.T) {
			admission := newPublicDataAdmission(16 << 10)
			admission.maxActive = 1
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
			req.Header.Set("Content-Type", "application/proto")
			req.Header.Set("Connect-Protocol-Version", "1")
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
