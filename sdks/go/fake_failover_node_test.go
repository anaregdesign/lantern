package client

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/sdks/go/internal/replay"
)

// fakeNode intercepts the typed unary requests sent by a real Lantern and
// serves its Health and security HTTP requests without dialing a listener.
type fakeNode struct {
	graphv1connect.LanternServiceClient
	graphv1connect.UnimplementedLanternSecurityServiceHandler

	getCurrentUserIDFn        func(context.Context) (*string, error)
	getVertexFn               func(context.Context, string) (*Vertex, error)
	putVerticesFn             func(context.Context, *pb.PutVerticesRequest) (*pb.PutVerticesResponse, error)
	deleteVertexFn            func(context.Context, *pb.DeleteVertexRequest) (*pb.DeleteVertexResponse, error)
	deleteVerticesFn          func(context.Context, *pb.DeleteVerticesRequest) (*pb.DeleteVerticesResponse, error)
	deleteEdgeFn              func(context.Context, *pb.DeleteEdgeRequest) (*pb.DeleteEdgeResponse, error)
	deleteEdgesFn             func(context.Context, *pb.DeleteEdgesRequest) (*pb.DeleteEdgesResponse, error)
	deleteEdgeContributionsFn func(context.Context, *pb.DeleteEdgeContributionsRequest) (*pb.DeleteEdgeContributionsResponse, error)
	deleteVerticesByPrefixFn  func(context.Context, *pb.DeleteVerticesByPrefixRequest) (*pb.DeleteVerticesByPrefixResponse, error)
	deleteEdgesByPrefixFn     func(context.Context, *pb.DeleteEdgesByPrefixRequest) (*pb.DeleteEdgesByPrefixResponse, error)
	putEdgesFn                func(context.Context, *pb.PutEdgesRequest) (*pb.PutEdgesResponse, error)
	addEdgesFn                func(context.Context, *pb.AddEdgesRequest) (*pb.AddEdgesResponse, error)
	searchPageFn              func(context.Context, *pb.SearchVerticesRequest) (*pb.SearchVerticesResponse, error)
	getReceiptCapabilityFn    func(context.Context) (ReceiptCapability, error)
	pingErr                   error
	closed                    int
}

func fakeLanterns(t *testing.T, nodes ...*fakeNode) []*Lantern {
	t.Helper()
	endpoints := make([]*Lantern, 0, len(nodes))
	for _, node := range nodes {
		l := mustLantern(t, WithHTTPClient(&http.Client{Transport: node}))
		l.client = node
		endpoints = append(endpoints, l)
	}
	return endpoints
}

func (f *fakeNode) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Path == grpcHealthCheckProcedure && f.pingErr != nil {
		return nil, f.pingErr
	}
	res := httptest.NewRecorder()
	switch req.URL.Path {
	case grpcHealthCheckProcedure:
		res.Header().Set("Content-Type", "application/json")
		_, _ = res.WriteString(`{"status":"SERVING"}`)
	case graphv1connect.LanternSecurityServiceGetCurrentPrincipalProcedure:
		_, handler := graphv1connect.NewLanternSecurityServiceHandler(f)
		handler.ServeHTTP(res, req)
	default:
		return nil, errors.New("unexpected failover test HTTP request: " + req.URL.Path)
	}
	return res.Result(), nil
}

func (f *fakeNode) CloseIdleConnections() { f.closed++ }

func (f *fakeNode) GetCurrentPrincipal(ctx context.Context, _ *connect.Request[pb.GetCurrentPrincipalRequest]) (*connect.Response[pb.GetCurrentPrincipalResponse], error) {
	id, err := f.getCurrentUserIDFn(ctx)
	if errors.Is(err, ErrUnavailable) {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	return fakeResponse(&pb.GetCurrentPrincipalResponse{Version: currentVersionFixture(), UserId: id, Identity: &pb.SecurityIdentity{
		Kind: pb.SecurityPrincipalKind_SECURITY_PRINCIPAL_KIND_OIDC,
	}}, err)
}

func fakeResponse[T any](msg *T, err error) (*connect.Response[T], error) {
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(msg), nil
}

func (f *fakeNode) GetVertex(ctx context.Context, req *connect.Request[pb.GetVertexRequest]) (*connect.Response[pb.GetVertexResponse], error) {
	vertex, err := f.getVertexFn(ctx, req.Msg.GetKey())
	return fakeResponse(&pb.GetVertexResponse{Vertex: vertex}, err)
}

func (f *fakeNode) PutVertices(ctx context.Context, req *connect.Request[pb.PutVerticesRequest]) (*connect.Response[pb.PutVerticesResponse], error) {
	return fakeResponse(f.putVerticesFn(ctx, req.Msg))
}

func (f *fakeNode) DeleteVertex(ctx context.Context, req *connect.Request[pb.DeleteVertexRequest]) (*connect.Response[pb.DeleteVertexResponse], error) {
	return fakeResponse(f.deleteVertexFn(ctx, req.Msg))
}

func (f *fakeNode) DeleteVertices(ctx context.Context, req *connect.Request[pb.DeleteVerticesRequest]) (*connect.Response[pb.DeleteVerticesResponse], error) {
	return fakeResponse(f.deleteVerticesFn(ctx, req.Msg))
}

func (f *fakeNode) SearchVertices(ctx context.Context, req *connect.Request[pb.SearchVerticesRequest]) (*connect.Response[pb.SearchVerticesResponse], error) {
	return fakeResponse(f.searchPageFn(ctx, req.Msg))
}

func (f *fakeNode) DeleteVerticesByPrefix(ctx context.Context, req *connect.Request[pb.DeleteVerticesByPrefixRequest]) (*connect.Response[pb.DeleteVerticesByPrefixResponse], error) {
	return fakeResponse(f.deleteVerticesByPrefixFn(ctx, req.Msg))
}

func (f *fakeNode) DeleteEdgesByPrefix(ctx context.Context, req *connect.Request[pb.DeleteEdgesByPrefixRequest]) (*connect.Response[pb.DeleteEdgesByPrefixResponse], error) {
	return fakeResponse(f.deleteEdgesByPrefixFn(ctx, req.Msg))
}

func (f *fakeNode) AddEdges(ctx context.Context, req *connect.Request[pb.AddEdgesRequest]) (*connect.Response[pb.AddEdgesResponse], error) {
	return fakeResponse(f.addEdgesFn(ctx, req.Msg))
}

func (f *fakeNode) PutEdges(ctx context.Context, req *connect.Request[pb.PutEdgesRequest]) (*connect.Response[pb.PutEdgesResponse], error) {
	return fakeResponse(f.putEdgesFn(ctx, req.Msg))
}

func (f *fakeNode) DeleteEdge(ctx context.Context, req *connect.Request[pb.DeleteEdgeRequest]) (*connect.Response[pb.DeleteEdgeResponse], error) {
	return fakeResponse(f.deleteEdgeFn(ctx, req.Msg))
}

func (f *fakeNode) DeleteEdges(ctx context.Context, req *connect.Request[pb.DeleteEdgesRequest]) (*connect.Response[pb.DeleteEdgesResponse], error) {
	return fakeResponse(f.deleteEdgesFn(ctx, req.Msg))
}

func (f *fakeNode) DeleteEdgeContributions(ctx context.Context, req *connect.Request[pb.DeleteEdgeContributionsRequest]) (*connect.Response[pb.DeleteEdgeContributionsResponse], error) {
	return fakeResponse(f.deleteEdgeContributionsFn(ctx, req.Msg))
}

func (f *fakeNode) GetReceiptCapability(ctx context.Context, _ *connect.Request[pb.GetReceiptCapabilityRequest]) (*connect.Response[pb.GetReceiptCapabilityResponse], error) {
	capability, err := f.getReceiptCapabilityFn(ctx)
	return fakeResponse(testReceiptCapabilityProto(capability), err)
}

func unavailableErr() error {
	return wrapConnectErr(connect.NewError(connect.CodeUnavailable, errors.New("node down")))
}

// testRetryPolicy is a normalised policy whose backoff sleeps are instant so
// the failover retry tests never wait in backoff.
func testRetryPolicy(maxAttempts int) *replay.Policy {
	p := RetryPolicy{MaxAttempts: maxAttempts, sleepFn: noSleep}.runtimePolicy()
	return &p
}
