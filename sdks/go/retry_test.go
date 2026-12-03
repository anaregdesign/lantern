package client

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"connectrpc.com/connect"

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
)

func TestRetryableMethod(t *testing.T) {
	cases := []struct {
		method string
		want   bool
	}{
		{"GetVertex", true},
		{"GetCurrentUserID", false},
		{"PutVertices", true},
		{"PutEdge", true},
		{"PutVerticesWithReceipt", true},             // pinned endpoint
		{"PutVerticesIfAbsentWithReceipt", true},     // pinned endpoint
		{"DeleteVerticesWithReceipt", true},          // pinned endpoint
		{"DeleteEdgesWithReceipt", true},             // pinned endpoint
		{"DeleteEdgeContributionsWithReceipt", true}, // pinned endpoint
		{"AddEdgesWithReceipt", true},                // pinned endpoint
		{"GetReceiptStatuses", true},
		{"PutVertexIfAbsent", false},
		{"PutVerticesIfAbsent", false},
		{"DeleteVertex", false},
		{"DeleteVertices", false},
		{"DeleteEdge", false},
		{"DeleteEdges", false},
		{"DeleteEdgeContribution", false},
		{"DeleteEdgeContributions", false},
		{"AddEdgesWithIDs", false},
		{"DeleteVerticesByPrefix", false},
		{"DeleteEdgesByPrefix", false},
		{"AddEdge", false},
		{"AddEdgeAt", false},
		{"AddEdges", false},
		{"AddDecayingEdge", false},
		{"Subscribe", false},
		{"BootstrapIdentity", false},
		{"SubscribeIdentity", false},
		{"Backup", false},
		{"GetCurrentPrincipal", false},
		{"MutateGraph", false},
		{"NotAMethod", false},
	}
	for _, c := range cases {
		if got := retryableMethod(c.method); got != c.want {
			t.Errorf("retryableMethod(%q) = %v, want %v", c.method, got, c.want)
		}
	}
}

// TestRetryEligibilityMatrix_CoversEveryRPC is the forced-decision guard: it
// walks every exported context-first method on *Lantern and fails when one is
// missing from methodRetryClasses, and conversely fails on any phantom map key
// that is not a real method. A new RPC (or a rename) cannot land without a
// deliberate retry classification.
func TestRetryEligibilityMatrix_CoversEveryRPC(t *testing.T) {
	ctxType := reflect.TypeOf((*context.Context)(nil)).Elem()
	rt := reflect.TypeOf((*Lantern)(nil))

	rpcMethods := map[string]bool{}
	for i := 0; i < rt.NumMethod(); i++ {
		m := rt.Method(i)
		// RPC-shaped: first parameter after the receiver is context.Context.
		// Close() (no ctx) and any non-ctx method are excluded.
		if m.Type.NumIn() < 2 || m.Type.In(1) != ctxType {
			continue
		}
		rpcMethods[m.Name] = true
		if _, ok := methodRetryClasses[m.Name]; !ok {
			t.Errorf("*Lantern.%s has no methodRetryClasses entry (forced-decision rule)", m.Name)
		}
	}

	for name := range methodRetryClasses {
		if !rpcMethods[name] {
			t.Errorf("methodRetryClasses has phantom key %q with no matching *Lantern RPC method", name)
		}
	}
}

// scriptedClient is a fake LanternServiceClient that scripts per-method
// success/failure sequences and records the requests it receives, so the
// single-endpoint unary retry path can be exercised without a live server.
// It embeds the interface (left nil) to satisfy the unused surface.
type scriptedClient struct {
	graphv1connect.LanternServiceClient

	getVertexErrs []error
	getVertexN    int

	addEdgesErrs []error
	addEdgesN    int
	addEdgesReqs []*pb.AddEdgesRequest

	putVerticesErrs []error
	putVerticesN    int
	putVerticesReqs []*pb.PutVerticesRequest
}

func (c *scriptedClient) GetVertex(_ context.Context, req *connect.Request[pb.GetVertexRequest]) (*connect.Response[pb.GetVertexResponse], error) {
	i := c.getVertexN
	c.getVertexN++
	if i < len(c.getVertexErrs) && c.getVertexErrs[i] != nil {
		return nil, c.getVertexErrs[i]
	}
	return connect.NewResponse(&pb.GetVertexResponse{Vertex: &pb.Vertex{Key: req.Msg.GetKey()}}), nil
}

func (c *scriptedClient) AddEdges(_ context.Context, req *connect.Request[pb.AddEdgesRequest]) (*connect.Response[pb.AddEdgesResponse], error) {
	c.addEdgesReqs = append(c.addEdgesReqs, req.Msg)
	i := c.addEdgesN
	c.addEdgesN++
	if i < len(c.addEdgesErrs) && c.addEdgesErrs[i] != nil {
		return nil, c.addEdgesErrs[i]
	}
	return connect.NewResponse(&pb.AddEdgesResponse{}), nil
}

func (c *scriptedClient) PutVertices(_ context.Context, req *connect.Request[pb.PutVerticesRequest]) (*connect.Response[pb.PutVerticesResponse], error) {
	c.putVerticesReqs = append(c.putVerticesReqs, req.Msg)
	i := c.putVerticesN
	c.putVerticesN++
	if i < len(c.putVerticesErrs) && c.putVerticesErrs[i] != nil {
		return nil, c.putVerticesErrs[i]
	}
	outcomes := make([]pb.PutOutcome, len(req.Msg.GetVertices()))
	for i := range outcomes {
		outcomes[i] = pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE
	}
	return connect.NewResponse(&pb.PutVerticesResponse{Outcomes: outcomes}), nil
}

func TestUnaryRetry_SingleEndpoint(t *testing.T) {
	unavailable := connect.NewError(connect.CodeUnavailable, errors.New("down"))

	t.Run("retries a read until it succeeds", func(t *testing.T) {
		l := mustLantern(t, WithRetry(RetryPolicy{MaxAttempts: 3, sleepFn: noSleep}))
		capt := &scriptedClient{getVertexErrs: []error{unavailable, unavailable, nil}}
		l.client = capt
		v, err := l.GetVertex(context.Background(), "k")
		if err != nil {
			t.Fatalf("GetVertex: %v", err)
		}
		if v.GetKey() != "k" {
			t.Fatalf("vertex key = %q, want k", v.GetKey())
		}
		if capt.getVertexN != 3 {
			t.Fatalf("attempts = %d, want 3", capt.getVertexN)
		}
	})

	t.Run("exhausts attempts then surfaces Unavailable", func(t *testing.T) {
		l := mustLantern(t, WithRetry(RetryPolicy{MaxAttempts: 2, sleepFn: noSleep}))
		capt := &scriptedClient{getVertexErrs: []error{unavailable, unavailable}}
		l.client = capt
		_, err := l.GetVertex(context.Background(), "k")
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("err = %v, want ErrUnavailable", err)
		}
		if capt.getVertexN != 2 {
			t.Fatalf("attempts = %d, want 2", capt.getVertexN)
		}
	})

	t.Run("does not retry a deterministic error", func(t *testing.T) {
		l := mustLantern(t, WithRetry(RetryPolicy{MaxAttempts: 5, sleepFn: noSleep}))
		capt := &scriptedClient{getVertexErrs: []error{connect.NewError(connect.CodeNotFound, errors.New("gone"))}}
		l.client = capt
		_, err := l.GetVertex(context.Background(), "k")
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("err = %v, want ErrNotFound", err)
		}
		if capt.getVertexN != 1 {
			t.Fatalf("attempts = %d, want 1 (NotFound is deterministic)", capt.getVertexN)
		}
	})

	t.Run("zero-config client never retries", func(t *testing.T) {
		l := mustLantern(t) // no WithRetry
		capt := &scriptedClient{getVertexErrs: []error{unavailable}}
		l.client = capt
		_, err := l.GetVertex(context.Background(), "k")
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("err = %v, want ErrUnavailable", err)
		}
		if capt.getVertexN != 1 {
			t.Fatalf("attempts = %d, want 1 (retry not armed)", capt.getVertexN)
		}
	})

	t.Run("ContribIDs do not authorize replay of plain AddEdges", func(t *testing.T) {
		l := mustLantern(t, WithIdempotentAdds(), WithRetry(RetryPolicy{MaxAttempts: 3, sleepFn: noSleep}))
		capt := &scriptedClient{addEdgesErrs: []error{unavailable, nil}}
		l.client = capt
		if _, err := l.AddEdges(context.Background(), []EdgeInput{{Tail: "a", Head: "b", Weight: 1}}); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("AddEdges error = %v, want ambiguous ErrUnavailable", err)
		}
		if capt.addEdgesN != 1 || len(capt.addEdgesReqs) != 1 {
			t.Fatalf("attempts/requests = %d/%d, want 1/1", capt.addEdgesN, len(capt.addEdgesReqs))
		}
		if ids := capt.addEdgesReqs[0].GetContribIds(); len(ids) != 1 || len(ids[0]) != ContribIDSize {
			t.Fatalf("ContribIDs = %x, want one %d-byte ID on the single attempt", ids, ContribIDSize)
		}
	})

	t.Run("relative Put TTL is resolved once before retry", func(t *testing.T) {
		p := RetryPolicy{
			MaxAttempts: 2,
			sleepFn: func(ctx context.Context, _ time.Duration) error {
				time.Sleep(time.Millisecond)
				return ctx.Err()
			},
		}
		l := mustLantern(t, WithRetry(p))
		capt := &scriptedClient{putVerticesErrs: []error{unavailable, nil}}
		l.client = capt
		outcome, err := l.PutVertex(context.Background(), "ttl", "v", time.Minute)
		if err != nil || outcome != PutOutcomeAppliedAndLive {
			t.Fatalf("PutVertex = (%s, %v), want APPLIED_AND_LIVE, nil", outcome, err)
		}
		if capt.putVerticesN != 2 || len(capt.putVerticesReqs) != 2 {
			t.Fatalf("attempts/requests = %d/%d, want 2/2", capt.putVerticesN, len(capt.putVerticesReqs))
		}
		first := capt.putVerticesReqs[0].GetVertices()[0].GetExpiration().AsTime()
		second := capt.putVerticesReqs[1].GetVertices()[0].GetExpiration().AsTime()
		if !first.Equal(second) {
			t.Fatalf("retried Put carried changing expirations: %v vs %v", first, second)
		}
	})

	t.Run("non-idempotent AddEdges is never retried", func(t *testing.T) {
		l := mustLantern(t, WithRetry(RetryPolicy{MaxAttempts: 5, sleepFn: noSleep})) // no WithIdempotentAdds
		capt := &scriptedClient{addEdgesErrs: []error{unavailable, nil}}
		l.client = capt
		_, err := l.AddEdges(context.Background(), []EdgeInput{{Tail: "a", Head: "b", Weight: 1}})
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("err = %v, want ErrUnavailable (additive write not retried)", err)
		}
		if capt.addEdgesN != 1 {
			t.Fatalf("attempts = %d, want 1 (double-count hazard blocks retry)", capt.addEdgesN)
		}
	})
}

func TestUnaryRetry_ResultBearingWritesStopAfterAmbiguousUnavailable(t *testing.T) {
	expiration := time.Now().Add(time.Hour)
	cases := []struct {
		name string
		call func(*Lantern) error
	}{
		{"CreateEdge", func(l *Lantern) error {
			_, err := l.CreateEdge(context.Background(), EdgeInput{Tail: "a", Head: "b", Weight: 1})
			return err
		}},
		{"CreateEdges", func(l *Lantern) error {
			_, err := l.CreateEdges(context.Background(), []EdgeInput{{Tail: "a", Head: "b", Weight: 1}})
			return err
		}},
		{"DeleteVertex", func(l *Lantern) error { _, err := l.DeleteVertex(context.Background(), "k"); return err }},
		{"DeleteVertices", func(l *Lantern) error { _, err := l.DeleteVertices(context.Background(), []string{"k"}); return err }},
		{"DeleteEdge", func(l *Lantern) error { _, err := l.DeleteEdge(context.Background(), "a", "b"); return err }},
		{"DeleteEdges", func(l *Lantern) error {
			_, err := l.DeleteEdges(context.Background(), []EdgeRef{{Tail: "a", Head: "b"}})
			return err
		}},
		{"DeleteVerticesByPrefix capped", func(l *Lantern) error {
			_, err := l.DeleteVerticesByPrefix(context.Background(), "k/", WithDeleteByPrefixLimit(1))
			return err
		}},
		{"DeleteVerticesByPrefix dry run", func(l *Lantern) error {
			_, err := l.DeleteVerticesByPrefix(context.Background(), "k/", WithDryRun())
			return err
		}},
		{"DeleteEdgesByPrefix capped", func(l *Lantern) error {
			_, err := l.DeleteEdgesByPrefix(context.Background(), WithEdgeDeleteTailPrefix("a/"), WithEdgeDeleteLimit(1))
			return err
		}},
		{"DeleteEdgesByPrefix dry run", func(l *Lantern) error {
			_, err := l.DeleteEdgesByPrefix(context.Background(), WithEdgeDeleteTailPrefix("a/"), WithEdgeDeleteDryRun())
			return err
		}},
		{"AddEdge with ContribID", func(l *Lantern) error {
			_, err := l.AddEdge(context.Background(), "a", "b", 1, time.Hour)
			return err
		}},
		{"AddEdgeAt with ContribID", func(l *Lantern) error {
			_, err := l.AddEdgeAt(context.Background(), "a", "b", 1, expiration)
			return err
		}},
		{"AddEdges with ContribIDs", func(l *Lantern) error {
			_, err := l.AddEdges(context.Background(), []EdgeInput{{Tail: "a", Head: "b", Weight: 1, Expiration: expiration}})
			return err
		}},
		{"AddDecayingEdge with ContribIDs", func(l *Lantern) error {
			_, err := l.AddDecayingEdge(context.Background(), "a", "b", DecayOpts{
				InitialWeight: 1, Ratio: 0.5, Steps: 2, Interval: time.Minute,
			})
			return err
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			interceptor := connect.UnaryInterceptorFunc(func(connect.UnaryFunc) connect.UnaryFunc {
				return func(context.Context, connect.AnyRequest) (connect.AnyResponse, error) {
					calls++
					return nil, connect.NewError(connect.CodeUnavailable, errors.New("committed response lost"))
				}
			})
			l := mustLantern(t,
				WithRetry(RetryPolicy{MaxAttempts: 3, sleepFn: noSleep}),
				WithIdempotentAdds(),
				WithConnectClientOption(connect.WithInterceptors(interceptor)),
			)
			if err := tc.call(l); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("error = %v, want ErrUnavailable", err)
			}
			if calls != 1 {
				t.Fatalf("wire attempts = %d, want 1 despite WithRetry", calls)
			}
		})
	}
}
