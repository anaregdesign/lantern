package client

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/sdks/go/internal/contribid"
	"github.com/anaregdesign/lantern/sdks/go/internal/replay"
)

func TestFailoverSearchPageCursorIsEndpointSticky(t *testing.T) {
	firstCalls, secondCalls := 0, 0
	first := &fakeNode{searchPageFn: func(context.Context, *pb.SearchVerticesRequest) (*pb.SearchVerticesResponse, error) {
		firstCalls++
		return nil, ErrUnavailable
	}}
	second := &fakeNode{searchPageFn: func(_ context.Context, req *pb.SearchVerticesRequest) (*pb.SearchVerticesResponse, error) {
		secondCalls++
		if len(req.GetCursor()) == 0 {
			return &pb.SearchVerticesResponse{Hits: []*pb.SearchHit{{Key: "a"}}, NextCursor: []byte("sticky")}, nil
		}
		return nil, ErrUnavailable
	}}
	f := &Failover{nodes: fakeLanterns(t, first, second)}
	page, err := f.SearchVerticesPage(context.Background(), "alpha")
	if err != nil || string(page.NextCursor) != "sticky" {
		t.Fatalf("first page = %+v, err=%v", page, err)
	}
	if firstCalls != 1 || secondCalls != 1 || f.cur.Current(len(f.nodes)) != 1 {
		t.Fatalf("first page calls = %d/%d current=%d", firstCalls, secondCalls, f.cur.Current(len(f.nodes)))
	}
	_, err = f.SearchVerticesPage(context.Background(), "alpha", WithSearchCursor(page.NextCursor))
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("continuation err = %v, want ErrUnavailable", err)
	}
	if firstCalls != 1 || secondCalls != 2 {
		t.Fatalf("cursor rotated endpoints: calls=%d/%d", firstCalls, secondCalls)
	}
}

func TestFailoverSearchIteratorHonorsInitialCursor(t *testing.T) {
	wantCursor := []byte("resume")
	node := &fakeNode{searchPageFn: func(_ context.Context, req *pb.SearchVerticesRequest) (*pb.SearchVerticesResponse, error) {
		if !bytes.Equal(req.GetCursor(), wantCursor) {
			t.Fatalf("cursor = %q, want %q", req.GetCursor(), wantCursor)
		}
		return &pb.SearchVerticesResponse{Hits: []*pb.SearchHit{{Key: "resumed"}}}, nil
	}}
	f := &Failover{nodes: fakeLanterns(t, node)}

	var keys []string
	for hit, err := range f.SearchVerticesIter(context.Background(), "alpha", WithSearchCursor(wantCursor)) {
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, hit.Key)
	}
	if len(keys) != 1 || keys[0] != "resumed" {
		t.Fatalf("keys = %v", keys)
	}
}

// unavailableErr returns the error a real *Lantern endpoint surfaces when a
// node is unreachable (connection refused) or replies CodeUnavailable: the
// ErrUnavailable sentinel joined with the underlying connect error. The
// failover ring keys on errors.Is(err, ErrUnavailable).

func TestNewLanternFailover_RejectsEmpty(t *testing.T) {
	if _, err := NewLanternFailover(nil); err == nil {
		t.Fatal("NewLanternFailover(nil) returned nil error")
	}
}

func TestNewLanternFailover_DialsAllAddrs(t *testing.T) {
	// NewLantern is lazy (no connection established until first RPC), so
	// this constructs two endpoints without a live server.
	f, err := NewLanternFailover([]string{"http://127.0.0.1:6380", "http://127.0.0.1:6381"})
	if err != nil {
		t.Fatalf("NewLanternFailover err = %v", err)
	}
	defer func() { _ = f.Close() }()
	if len(f.nodes) != 2 {
		t.Fatalf("nodes = %d, want 2", len(f.nodes))
	}
}

func TestNewLanternFailover_RejectsBadAddr(t *testing.T) {
	if _, err := NewLanternFailover([]string{"http://ok:6380", "no-scheme"}); err == nil {
		t.Fatal("expected error for schemeless address")
	}
}

func TestFailover_RotatesOnUnavailableReadAndSticks(t *testing.T) {
	var n0, n1 int
	node0 := &fakeNode{getVertexFn: func(context.Context, string) (*Vertex, error) {
		n0++
		return nil, unavailableErr()
	}}
	node1 := &fakeNode{getVertexFn: func(_ context.Context, key string) (*Vertex, error) {
		n1++
		return &Vertex{Key: key}, nil
	}}
	f := &Failover{nodes: fakeLanterns(t, node0, node1)}

	v, err := f.GetVertex(context.Background(), "k")
	if err != nil {
		t.Fatalf("GetVertex err = %v", err)
	}
	if v == nil || v.Key != "k" {
		t.Fatalf("GetVertex returned %+v, want vertex with key k", v)
	}
	if n0 != 1 || n1 != 1 {
		t.Fatalf("call counts n0=%d n1=%d, want 1 and 1", n0, n1)
	}

	// After rotating to node1 the wrapper is sticky: a second call starts
	// at node1 and never touches the known-dead node0.
	if _, err := f.GetVertex(context.Background(), "k2"); err != nil {
		t.Fatalf("second GetVertex err = %v", err)
	}
	if n0 != 1 {
		t.Fatalf("node0 retried after rotation: n0=%d, want 1", n0)
	}
	if n1 != 2 {
		t.Fatalf("node1 not sticky: n1=%d, want 2", n1)
	}
}

func TestFailover_DoesNotRotateOnAppError(t *testing.T) {
	var n0, n1 int
	node0 := &fakeNode{getVertexFn: func(context.Context, string) (*Vertex, error) {
		n0++
		return nil, ErrNotFound
	}}
	node1 := &fakeNode{getVertexFn: func(context.Context, string) (*Vertex, error) {
		n1++
		return nil, nil
	}}
	f := &Failover{nodes: fakeLanterns(t, node0, node1)}

	_, err := f.GetVertex(context.Background(), "k")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	if n0 != 1 || n1 != 0 {
		t.Fatalf("call counts n0=%d n1=%d, want 1 and 0 (no rotation on app error)", n0, n1)
	}
}

func TestFailover_AllNodesUnavailableReturnsError(t *testing.T) {
	mk := func(c *int) *fakeNode {
		return &fakeNode{getVertexFn: func(context.Context, string) (*Vertex, error) {
			*c++
			return nil, unavailableErr()
		}}
	}
	var a, b, c int
	f := &Failover{nodes: fakeLanterns(t, mk(&a), mk(&b), mk(&c))}

	_, err := f.GetVertex(context.Background(), "k")
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
	if a != 1 || b != 1 || c != 1 {
		t.Fatalf("each node should be tried exactly once: a=%d b=%d c=%d", a, b, c)
	}
}

func TestFailover_PingTriesAllNodesUntilHealthy(t *testing.T) {
	node0 := &fakeNode{pingErr: errors.New("connection refused")}
	node1 := &fakeNode{pingErr: nil}
	f := &Failover{nodes: fakeLanterns(t, node0, node1)}

	if err := f.Ping(context.Background()); err != nil {
		t.Fatalf("Ping err = %v, want nil (node1 healthy)", err)
	}

	// Ping should leave the wrapper sticky to the healthy node1, so a
	// subsequent data call starts there.
	var n0, n1 int
	node0.getVertexFn = func(context.Context, string) (*Vertex, error) { n0++; return nil, nil }
	node1.getVertexFn = func(context.Context, string) (*Vertex, error) { n1++; return nil, nil }
	if _, err := f.GetVertex(context.Background(), "k"); err != nil {
		t.Fatalf("GetVertex err = %v", err)
	}
	if n0 != 0 || n1 != 1 {
		t.Fatalf("after Ping stickiness n0=%d n1=%d, want 0 and 1", n0, n1)
	}
}

func TestFailover_PingAllNodesFailReturnsError(t *testing.T) {
	f := &Failover{nodes: fakeLanterns(t,
		&fakeNode{pingErr: errors.New("down0")},
		&fakeNode{pingErr: errors.New("down1")},
	)}
	if err := f.Ping(context.Background()); err == nil {
		t.Fatal("Ping returned nil, want error when all nodes are down")
	}
}

func TestFailoverIfAbsentDoesNotReplayAmbiguousOutcome(t *testing.T) {
	firstCalls, secondCalls := 0, 0
	first := &fakeNode{putVerticesFn: func(_ context.Context, req *pb.PutVerticesRequest) (*pb.PutVerticesResponse, error) {
		firstCalls++
		if !req.GetIfAbsent() {
			t.Fatal("conditional Put lost its wire predicate")
		}
		return nil, unavailableErr()
	}}
	second := &fakeNode{putVerticesFn: func(context.Context, *pb.PutVerticesRequest) (*pb.PutVerticesResponse, error) {
		secondCalls++
		return &pb.PutVerticesResponse{Outcomes: []pb.PutOutcome{pb.PutOutcome_PUT_OUTCOME_CONDITION_NOT_MET}}, nil
	}}
	f := &Failover{nodes: fakeLanterns(t, first, second), retry: testRetryPolicy(3)}

	if outcome, err := f.PutVertexIfAbsent(context.Background(), "k", "v", time.Minute); !errors.Is(err, ErrUnavailable) || outcome != 0 {
		t.Fatalf("PutVertexIfAbsent = (%v, %v), want ambiguous ErrUnavailable", outcome, err)
	}
	if firstCalls != 1 || secondCalls != 0 {
		t.Fatalf("call counts first=%d second=%d, want 1/0 (no replay or rotation)", firstCalls, secondCalls)
	}
}

func TestFailoverRelativePutTTLResolvedOnceBeforeRingWalk(t *testing.T) {
	const ttl = time.Minute

	t.Run("vertex", func(t *testing.T) {
		var expirations []time.Time
		record := func(outcome pb.PutOutcome, err error) *fakeNode {
			return &fakeNode{putVerticesFn: func(_ context.Context, req *pb.PutVerticesRequest) (*pb.PutVerticesResponse, error) {
				expirations = append(expirations, VertexExpiration(req.GetVertices()[0]))
				time.Sleep(time.Millisecond)
				return &pb.PutVerticesResponse{Outcomes: []pb.PutOutcome{outcome}}, err
			}}
		}
		before := time.Now().Add(ttl)
		f := &Failover{nodes: fakeLanterns(t,
			record(0, unavailableErr()),
			record(pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE, nil),
		)}
		outcome, err := f.PutVertex(context.Background(), "k", "v", ttl)
		after := time.Now().Add(ttl)
		if err != nil || outcome != PutOutcomeAppliedAndLive {
			t.Fatalf("PutVertex = (%s, %v), want APPLIED_AND_LIVE, nil", outcome, err)
		}
		if len(expirations) != 2 || !expirations[0].Equal(expirations[1]) {
			t.Fatalf("ring attempts saw expirations %v, want one identical absolute expiration", expirations)
		}
		if expirations[0].Before(before) || expirations[0].After(after) {
			t.Fatalf("resolved expiration %v outside [%v, %v]", expirations[0], before, after)
		}
	})

	t.Run("conditional vertex", func(t *testing.T) {
		var expiration time.Time
		f := &Failover{nodes: fakeLanterns(t, &fakeNode{
			putVerticesFn: func(_ context.Context, req *pb.PutVerticesRequest) (*pb.PutVerticesResponse, error) {
				if !req.GetIfAbsent() {
					t.Fatal("conditional Put lost its wire predicate")
				}
				expiration = VertexExpiration(req.GetVertices()[0])
				return &pb.PutVerticesResponse{Outcomes: []pb.PutOutcome{pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE}}, nil
			},
		})}
		before := time.Now().Add(ttl)
		outcome, err := f.PutVertexIfAbsent(context.Background(), "k", "v", ttl)
		after := time.Now().Add(ttl)
		if err != nil || outcome != PutOutcomeAppliedAndLive {
			t.Fatalf("PutVertexIfAbsent = (%s, %v), want APPLIED_AND_LIVE, nil", outcome, err)
		}
		if expiration.Before(before) || expiration.After(after) {
			t.Fatalf("resolved expiration %v outside [%v, %v]", expiration, before, after)
		}
	})

	t.Run("edge", func(t *testing.T) {
		var expirations []time.Time
		record := func(outcome pb.PutOutcome, err error) *fakeNode {
			return &fakeNode{putEdgesFn: func(_ context.Context, req *pb.PutEdgesRequest) (*pb.PutEdgesResponse, error) {
				expirations = append(expirations, EdgeExpiration(req.GetEdges()[0]))
				time.Sleep(time.Millisecond)
				return &pb.PutEdgesResponse{Outcomes: []pb.PutOutcome{outcome}}, err
			}}
		}
		before := time.Now().Add(ttl)
		f := &Failover{nodes: fakeLanterns(t,
			record(0, unavailableErr()),
			record(pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE, nil),
		)}
		outcome, err := f.PutEdge(context.Background(), "a", "b", 1, ttl)
		after := time.Now().Add(ttl)
		if err != nil || outcome != PutOutcomeAppliedAndLive {
			t.Fatalf("PutEdge = (%s, %v), want APPLIED_AND_LIVE, nil", outcome, err)
		}
		if len(expirations) != 2 || !expirations[0].Equal(expirations[1]) {
			t.Fatalf("ring attempts saw expirations %v, want one identical absolute expiration", expirations)
		}
		if expirations[0].Before(before) || expirations[0].After(after) {
			t.Fatalf("resolved expiration %v outside [%v, %v]", expirations[0], before, after)
		}
	})
}

func TestFailoverPutOutcomeClockRollbackPreservesInitialLiveness(t *testing.T) {
	base := time.Date(2026, 8, 13, 0, 0, 0, 0, time.UTC)
	expiration := base.Add(time.Second)
	clockCalls := 0
	f := &Failover{
		nodes: fakeLanterns(t, &fakeNode{putVerticesFn: func(context.Context, *pb.PutVerticesRequest) (*pb.PutVerticesResponse, error) {
			return &pb.PutVerticesResponse{Outcomes: []pb.PutOutcome{pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE}}, nil
		}}),
		clock: func() time.Time {
			clockCalls++
			if clockCalls == 1 {
				return expiration.Add(time.Second)
			}
			return base
		},
	}
	// The endpoint observes a live TTL. The outer failover clock must still
	// preserve that the original call had already expired before rollback.
	f.nodes[0].clock = func() time.Time { return base }
	outcome, err := f.PutVertexAt(context.Background(), "k", "v", expiration)
	if err != nil {
		t.Fatal(err)
	}
	if outcome != PutOutcomeExpired {
		t.Fatalf("PutVertexAt outcome = %s, want EXPIRED after clock rollback", outcome)
	}
	if clockCalls != 2 {
		t.Fatalf("clock calls = %d, want request and final samples", clockCalls)
	}
}

func TestFailover_CloseClosesAllNodes(t *testing.T) {
	node0 := &fakeNode{}
	node1 := &fakeNode{}
	f := &Failover{nodes: fakeLanterns(t, node0, node1)}
	if err := f.Close(); err != nil {
		t.Fatalf("Close err = %v", err)
	}
	if node0.closed != 1 || node1.closed != 1 {
		t.Fatalf("close counts n0=%d n1=%d, want 1 and 1", node0.closed, node1.closed)
	}
}

func TestFailover_RetryRecoversAcrossRingWalks(t *testing.T) {
	var n0, n1 int
	node0 := &fakeNode{getVertexFn: func(context.Context, string) (*Vertex, error) {
		n0++
		return nil, unavailableErr()
	}}
	node1 := &fakeNode{getVertexFn: func(_ context.Context, key string) (*Vertex, error) {
		n1++
		if n1 < 2 { // dead on the first ring walk, healthy on the second
			return nil, unavailableErr()
		}
		return &Vertex{Key: key}, nil
	}}
	f := &Failover{nodes: fakeLanterns(t, node0, node1), retry: testRetryPolicy(3)}

	v, err := f.GetVertex(context.Background(), "k")
	if err != nil {
		t.Fatalf("GetVertex err = %v, want nil (retry recovers)", err)
	}
	if v == nil || v.Key != "k" {
		t.Fatalf("GetVertex = %+v, want vertex key k", v)
	}
	// Ring walk 1: node0 + node1 both Unavailable → backoff. Ring walk 2:
	// node0 Unavailable, node1 succeeds. Each node is hit once per walk.
	if n0 != 2 || n1 != 2 {
		t.Fatalf("counts n0=%d n1=%d, want 2 and 2", n0, n1)
	}
}

func TestFailover_NoRetryFailsOnFirstRingWalk(t *testing.T) {
	var n0, n1 int
	node0 := &fakeNode{getVertexFn: func(context.Context, string) (*Vertex, error) {
		n0++
		return nil, unavailableErr()
	}}
	node1 := &fakeNode{getVertexFn: func(context.Context, string) (*Vertex, error) {
		n1++
		return nil, unavailableErr()
	}}
	// No retry policy: zero-config failover behaves exactly as before — one
	// ring walk, then surface the error.
	f := &Failover{nodes: fakeLanterns(t, node0, node1)}

	if _, err := f.GetVertex(context.Background(), "k"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
	if n0 != 1 || n1 != 1 {
		t.Fatalf("counts n0=%d n1=%d, want 1 and 1 (no retry)", n0, n1)
	}
}

func TestFailover_RetryEligibleReadWithoutAddKeys(t *testing.T) {
	mk := func(c *int) *fakeNode {
		return &fakeNode{getVertexFn: func(context.Context, string) (*Vertex, error) {
			*c++
			return nil, unavailableErr()
		}}
	}
	var a, b int
	f := &Failover{nodes: fakeLanterns(t, mk(&a), mk(&b)), retry: testRetryPolicy(3)}

	if _, err := f.GetVertex(context.Background(), "k"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
	// 3 ring walks × 1 hit per node each.
	if a != 3 || b != 3 {
		t.Fatalf("counts a=%d b=%d, want 3 and 3 (MaxAttempts ring walks)", a, b)
	}
}

func TestFailover_ResultBearingWritesNeverReplay(t *testing.T) {
	node := func(calls *int, result error) *fakeNode {
		record := func() { *calls++ }
		return &fakeNode{
			deleteVertexFn: func(context.Context, *pb.DeleteVertexRequest) (*pb.DeleteVertexResponse, error) {
				record()
				return &pb.DeleteVertexResponse{}, result
			},
			deleteVerticesFn: func(context.Context, *pb.DeleteVerticesRequest) (*pb.DeleteVerticesResponse, error) {
				record()
				return &pb.DeleteVerticesResponse{}, result
			},
			deleteEdgeFn: func(context.Context, *pb.DeleteEdgeRequest) (*pb.DeleteEdgeResponse, error) {
				record()
				return &pb.DeleteEdgeResponse{}, result
			},
			deleteEdgesFn: func(context.Context, *pb.DeleteEdgesRequest) (*pb.DeleteEdgesResponse, error) {
				record()
				return &pb.DeleteEdgesResponse{}, result
			},
			deleteVerticesByPrefixFn: func(context.Context, *pb.DeleteVerticesByPrefixRequest) (*pb.DeleteVerticesByPrefixResponse, error) {
				record()
				return &pb.DeleteVerticesByPrefixResponse{}, result
			},
			deleteEdgesByPrefixFn: func(context.Context, *pb.DeleteEdgesByPrefixRequest) (*pb.DeleteEdgesByPrefixResponse, error) {
				record()
				return &pb.DeleteEdgesByPrefixResponse{}, result
			},
			addEdgesFn: func(context.Context, *pb.AddEdgesRequest) (*pb.AddEdgesResponse, error) {
				record()
				return &pb.AddEdgesResponse{}, result
			},
		}
	}
	expiration := time.Now().Add(time.Hour)
	cases := []struct {
		name string
		call func(*Failover) error
	}{
		{"DeleteVertex", func(f *Failover) error { _, err := f.DeleteVertex(context.Background(), "k"); return err }},
		{"DeleteVertices", func(f *Failover) error { _, err := f.DeleteVertices(context.Background(), []string{"k"}); return err }},
		{"DeleteEdge", func(f *Failover) error { _, err := f.DeleteEdge(context.Background(), "a", "b"); return err }},
		{"DeleteEdges", func(f *Failover) error {
			_, err := f.DeleteEdges(context.Background(), []EdgeRef{{Tail: "a", Head: "b"}})
			return err
		}},
		{"DeleteVerticesByPrefix capped", func(f *Failover) error {
			_, err := f.DeleteVerticesByPrefix(context.Background(), "k/", WithDeleteByPrefixLimit(1))
			return err
		}},
		{"DeleteVerticesByPrefix dry run", func(f *Failover) error {
			_, err := f.DeleteVerticesByPrefix(context.Background(), "k/", WithDryRun())
			return err
		}},
		{"DeleteEdgesByPrefix capped", func(f *Failover) error {
			_, err := f.DeleteEdgesByPrefix(context.Background(), WithEdgeDeleteTailPrefix("a/"), WithEdgeDeleteLimit(1))
			return err
		}},
		{"DeleteEdgesByPrefix dry run", func(f *Failover) error {
			_, err := f.DeleteEdgesByPrefix(context.Background(), WithEdgeDeleteTailPrefix("a/"), WithEdgeDeleteDryRun())
			return err
		}},
		{"AddEdge with ContribID", func(f *Failover) error {
			_, err := f.AddEdge(context.Background(), "a", "b", 1, time.Hour)
			return err
		}},
		{"AddEdgeAt with ContribID", func(f *Failover) error {
			_, err := f.AddEdgeAt(context.Background(), "a", "b", 1, expiration)
			return err
		}},
		{"AddEdges with ContribIDs", func(f *Failover) error {
			_, err := f.AddEdges(context.Background(), []EdgeInput{{Tail: "a", Head: "b", Weight: 1, Expiration: expiration}})
			return err
		}},
		{"AddDecayingEdge with ContribIDs", func(f *Failover) error {
			_, err := f.AddDecayingEdge(context.Background(), "a", "b", DecayOpts{
				InitialWeight: 1, Ratio: 0.5, Steps: 2, Interval: time.Minute,
			})
			return err
		}},
	}
	for _, tc := range cases {
		for _, policy := range []struct {
			name  string
			retry *replay.Policy
		}{
			{"zero config", nil},
			{"WithRetry", testRetryPolicy(3)},
		} {
			t.Run(tc.name+"/"+policy.name, func(t *testing.T) {
				var first, second int
				f := &Failover{
					nodes:      fakeLanterns(t, node(&first, unavailableErr()), node(&second, nil)),
					retry:      policy.retry,
					contribIDs: new(contribid.Generator),
				}
				if err := tc.call(f); !errors.Is(err, ErrUnavailable) {
					t.Fatalf("error = %v, want ambiguous ErrUnavailable", err)
				}
				if first != 1 || second != 0 || f.cur.Current(len(f.nodes)) != 0 {
					t.Fatalf("attempts=%d/%d current=%d, want one pinned attempt", first, second, f.cur.Current(len(f.nodes)))
				}
			})
		}
	}
}

func TestFailover_RetryStopsOnNonUnavailable(t *testing.T) {
	var n0, n1 int
	node0 := &fakeNode{getVertexFn: func(context.Context, string) (*Vertex, error) {
		n0++
		return nil, ErrNotFound // deterministic: neither rotate nor retry
	}}
	node1 := &fakeNode{getVertexFn: func(context.Context, string) (*Vertex, error) {
		n1++
		return nil, nil
	}}
	f := &Failover{nodes: fakeLanterns(t, node0, node1), retry: testRetryPolicy(5)}

	if _, err := f.GetVertex(context.Background(), "k"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	if n0 != 1 || n1 != 0 {
		t.Fatalf("counts n0=%d n1=%d, want 1 and 0 (deterministic error, no retry/rotation)", n0, n1)
	}
}

func TestNewLanternFailover_RetryExtractedAndNodesNeutralised(t *testing.T) {
	f, err := NewLanternFailover(
		[]string{"http://127.0.0.1:6380", "http://127.0.0.1:6381"},
		WithRetry(RetryPolicy{MaxAttempts: 4}),
		WithIdempotentAdds(),
	)
	if err != nil {
		t.Fatalf("NewLanternFailover err = %v", err)
	}
	defer func() { _ = f.Close() }()

	if f.retry == nil || f.retry.MaxAttempts != 4 {
		t.Fatalf("failover retry policy = %+v, want MaxAttempts 4", f.retry)
	}
	// The failover-level ContribID generator must be armed when idempotent
	// adds are on, so each Add receives stable per-call contribution IDs.
	// This does not enable automatic retry/failover after response loss.
	if f.contribIDs == nil {
		t.Fatal("failover contribIDs generator not seeded under WithIdempotentAdds")
	}
	for i, l := range f.nodes {
		// clearNodeRetry must neutralise per-node retry so the failover loop
		// is the sole retry driver (no nested MaxAttempts² backoff)...
		if l.opts.retry != nil {
			t.Fatalf("node %d retry not stripped: %+v", i, l.opts.retry)
		}
		// ...while idempotent-adds still flows to the nodes so each Add
		// stamps ContribIDs on its single attempt.
		if !l.opts.idempotentAdds {
			t.Fatalf("node %d idempotentAdds not propagated", i)
		}
	}
}
