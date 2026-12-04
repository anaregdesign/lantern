package securitytransport

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/security"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func TestSecurityJSONRejectsUnknownFields(t *testing.T) {
	handler := connect.NewUnaryHandler("/test.Control/Apply", func(_ context.Context, request *connect.Request[pb.ApplySecurityChangesRequest]) (*connect.Response[pb.ApplySecurityChangesResponse], error) {
		if err := securityRequestError(request.Msg); err != nil {
			return nil, err
		}
		return connect.NewResponse(&pb.ApplySecurityChangesResponse{}), nil
	}, SecurityHandlerOptions()...)
	invoke := func(data string) int {
		request := httptest.NewRequest(http.MethodPost, "/test.Control/Apply", strings.NewReader(data))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Connect-Protocol-Version", "1")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response.Code
	}
	for _, data := range []string{
		`{"expectedRevision":"1","changeId":"AQEBAQEBAQEBAQEBAQEBAQ==","changes":[],"permissions":[]}`,
		`{"expectedRevision":"1","changes":[{"putUser":{"identity":{"kind":"SECURITY_PRINCIPAL_KIND_OIDC","issuer":"https://idp.example","subject":"alice"},"state":"SECURITY_PRINCIPAL_STATE_ACTIVE","permissions":["all"]}}]}`,
		`{"expectedRevision":"1","expectedRevision":"2"}`,
		`{"changes":[{"putRole":{"id":"r","rules":[{"id":"r","effect":99}]}}]}`,
	} {
		// Unknown numeric enums survive protojson intentionally; typed validation
		// must reject them before any control-plane effect.
		if status := invoke(data); status != http.StatusBadRequest {
			t.Fatalf("accepted %s", data)
		}
	}
	if status := invoke(`{"expectedRevision":"1","changeId":"AQEBAQEBAQEBAQEBAQEBAQ==","changes":[{"deleteRole":"reader"}]}`); status != http.StatusOK {
		t.Fatal("valid control JSON rejected", status)
	}
}

type permissiveConnectTestCodec struct{}

func (permissiveConnectTestCodec) Name() string { return "json" }
func (permissiveConnectTestCodec) Marshal(value any) ([]byte, error) {
	return protojson.Marshal(value.(proto.Message))
}
func (permissiveConnectTestCodec) Unmarshal([]byte, any) error { return nil }

func TestCurrentConnectOptionsPreserveGuardAndCodecOrder(t *testing.T) {
	const path = "/test.Security/BeginNativeLogin"
	var steps []string
	trace := func(step string) connect.HandlerOption {
		return connect.WithInterceptors(connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
			return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
				steps = append(steps, step)
				return next(ctx, req)
			}
		}))
	}
	options := currentConnectOptions(security.CurrentOutputLimits{ReadBytes: 128, SendBytes: 128}, trace("guard"),
		func(_ []byte, m proto.Message, binary bool) error {
			if binary || m.(*pb.BeginNativeLoginRequest).GetIssuer() != "" {
				t.Fatal("service validation ran after decoding")
			}
			steps = append(steps, "validate")
			return nil
		}, trace("service"), connect.WithCodec(permissiveConnectTestCodec{}))
	handler := connect.NewUnaryHandler(path, func(_ context.Context, req *connect.Request[pb.BeginNativeLoginRequest]) (*connect.Response[pb.BeginNativeLoginResponse], error) {
		if req.Msg.GetIssuer() != "provider" {
			t.Fatal("bounded decoder did not publish the validated input")
		}
		steps = append(steps, "handler")
		return connect.NewResponse(&pb.BeginNativeLoginResponse{}), nil
	}, options...)
	invoke := func(input string) (int, string) {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(input))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Connect-Protocol-Version", "1")
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, req)
		return resp.Code, resp.Body.String()
	}
	if status, body := invoke(`{"issuer":"` + strings.Repeat("x", 128) + `"}`); status != http.StatusBadRequest ||
		!strings.Contains(body, "encoded message exceeds current output limit") || len(steps) != 0 {
		t.Fatalf("request bypassed the final codec's preflight: status %d, body %q, steps %v", status, body, steps)
	}
	if status, _ := invoke(`{"issuer":"provider"}`); status != http.StatusOK || !slices.Equal(steps, []string{"validate", "guard", "service", "handler"}) {
		t.Fatalf("protected option order changed: status %d, steps %v", status, steps)
	}
}
