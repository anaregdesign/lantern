package client

import (
	"context"
	"errors"
	"testing"

	"connectrpc.com/connect"

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
)

// captureIlluminate is a fake LanternServiceClient that records every
// IlluminateRequest it receives. It embeds the interface (left nil) so it
// satisfies the full surface while only overriding Illuminate.
type captureIlluminate struct {
	graphv1connect.LanternServiceClient
	reqs []*pb.IlluminateRequest
}

func (c *captureIlluminate) Illuminate(_ context.Context, req *connect.Request[pb.IlluminateRequest]) (*connect.Response[pb.IlluminateResponse], error) {
	c.reqs = append(c.reqs, req.Msg)
	return connect.NewResponse(&pb.IlluminateResponse{Graph: &pb.Graph{}}), nil
}

// TestWithVertexPrefixWiring verifies WithVertexPrefix round-trips onto the
// emitted IlluminateRequest and that omitting it leaves the field empty (the
// server's no-filter default).
func TestWithVertexPrefixWiring(t *testing.T) {
	newClient := func(t *testing.T) (*Lantern, *captureIlluminate) {
		t.Helper()
		l := mustLantern(t)
		capt := &captureIlluminate{}
		l.client = capt
		return l, capt
	}

	t.Run("default leaves vertex_prefix empty", func(t *testing.T) {
		l, capt := newClient(t)
		if _, err := l.Illuminate(context.Background(), "seed", WithBFS(BFSOpts{Step: 1, FanOut: 1})); err != nil {
			t.Fatalf("Illuminate: %v", err)
		}
		if len(capt.reqs) != 1 {
			t.Fatalf("want 1 request, got %d", len(capt.reqs))
		}
		if got := capt.reqs[0].GetVertexPrefix(); got != "" {
			t.Fatalf("default must send empty vertex_prefix, got %q", got)
		}
	})

	t.Run("WithVertexPrefix sets the field", func(t *testing.T) {
		l, capt := newClient(t)
		if _, err := l.Illuminate(context.Background(), "users/1", WithBFS(BFSOpts{Step: 1, FanOut: 1}), WithVertexPrefix("users/")); err != nil {
			t.Fatalf("Illuminate: %v", err)
		}
		if got := capt.reqs[0].GetVertexPrefix(); got != "users/" {
			t.Fatalf("vertex_prefix want %q got %q", "users/", got)
		}
	})
}

// TestWithWeightingWiring verifies WithWeighting round-trips the edge-weight
// transform axis onto the emitted IlluminateRequest — including the BM25
// variant added in #800 — and that omitting it leaves the field at the
// proto zero value (UNSPECIFIED → server-side RAW).
func TestWithWeightingWiring(t *testing.T) {
	newClient := func(t *testing.T) (*Lantern, *captureIlluminate) {
		t.Helper()
		l := mustLantern(t)
		capt := &captureIlluminate{}
		l.client = capt
		return l, capt
	}

	t.Run("default leaves weighting unspecified", func(t *testing.T) {
		l, capt := newClient(t)
		if _, err := l.Illuminate(context.Background(), "seed", WithBFS(BFSOpts{Step: 1, FanOut: 1})); err != nil {
			t.Fatalf("Illuminate: %v", err)
		}
		if got := capt.reqs[0].GetWeighting(); got != WeightingUnspecified {
			t.Fatalf("default weighting want UNSPECIFIED, got %v", got)
		}
	})

	for _, w := range []Weighting{WeightingRaw, WeightingTFIDF, WeightingBM25} {
		t.Run(w.String(), func(t *testing.T) {
			l, capt := newClient(t)
			if _, err := l.Illuminate(context.Background(), "seed", WithBFS(BFSOpts{Step: 1, FanOut: 1}), WithWeighting(w)); err != nil {
				t.Fatalf("Illuminate: %v", err)
			}
			if got := capt.reqs[0].GetWeighting(); got != w {
				t.Fatalf("weighting want %v got %v", w, got)
			}
		})
	}
}

// TestIlluminateParamsWiring verifies the #846 typed per-family options
// marshal to the intended oneof arm: exactly one family is required;
// WithBFS ⇒ the bfs arm with its four knobs; WithPPR ⇒ the ppr arm with its
// three knobs; WithLocalCommunity ⇒ the community arm plus every shared axis;
// conflicting selections and zero BFS dimensions fail locally without sending
// an ambiguous wire request.
func TestIlluminateParamsWiring(t *testing.T) {
	newClient := func(t *testing.T) (*Lantern, *captureIlluminate) {
		t.Helper()
		l := mustLantern(t)
		capt := &captureIlluminate{}
		l.client = capt
		return l, capt
	}

	t.Run("no family option fails without sending a request", func(t *testing.T) {
		l, capt := newClient(t)
		if _, err := l.Illuminate(context.Background(), "seed"); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("Illuminate error = %v, want ErrInvalidArgument", err)
		}
		if len(capt.reqs) != 0 {
			t.Fatalf("missing family sent %d requests, want 0", len(capt.reqs))
		}
	})

	t.Run("WithBFS marshals the bfs arm", func(t *testing.T) {
		l, capt := newClient(t)
		if _, err := l.Illuminate(context.Background(), "seed", WithBFS(BFSOpts{
			Step:      3,
			FanOut:    7,
			Objective: ObjectiveMinimize,
			Reduction: ReductionShortestPathTree,
		})); err != nil {
			t.Fatalf("Illuminate: %v", err)
		}
		bfs := capt.reqs[0].GetBfs()
		if bfs == nil {
			t.Fatalf("bfs arm not set; params = %T", capt.reqs[0].GetParams())
		}
		if bfs.GetStep() != 3 || bfs.GetFanOut() != 7 {
			t.Fatalf("bfs knobs = (%d,%d), want (3,7)", bfs.GetStep(), bfs.GetFanOut())
		}
		if bfs.GetObjective() != ObjectiveMinimize || bfs.GetReduction() != ReductionShortestPathTree {
			t.Fatalf("bfs objective/reduction = (%v,%v)", bfs.GetObjective(), bfs.GetReduction())
		}
	})

	t.Run("WithPPR marshals the ppr arm", func(t *testing.T) {
		l, capt := newClient(t)
		if _, err := l.Illuminate(context.Background(), "seed", WithPPR(PPROpts{
			TopN:        10,
			RestartProb: 0.25,
			Epsilon:     1e-3,
		})); err != nil {
			t.Fatalf("Illuminate: %v", err)
		}
		ppr := capt.reqs[0].GetPpr()
		if ppr == nil {
			t.Fatalf("ppr arm not set; params = %T", capt.reqs[0].GetParams())
		}
		if ppr.GetTopN() != 10 || ppr.GetRestartProb() != 0.25 || ppr.GetEpsilon() != 1e-3 {
			t.Fatalf("ppr knobs = (%d,%v,%v), want (10,0.25,1e-3)", ppr.GetTopN(), ppr.GetRestartProb(), ppr.GetEpsilon())
		}
	})

	t.Run("WithLocalCommunity marshals its arm and shared axes", func(t *testing.T) {
		l, capt := newClient(t)
		if _, err := l.Illuminate(context.Background(), "seed",
			WithLocalCommunity(LocalCommunityOpts{
				MaxSize:     17,
				RestartProb: 0.25,
				Epsilon:     1e-3,
				Reduction:   ReductionMinimumSpanningTree,
				Objective:   ObjectiveMinimize,
			}),
			WithWeighting(WeightingBM25),
			WithVertexPrefix("team:"),
		); err != nil {
			t.Fatalf("Illuminate: %v", err)
		}
		community := capt.reqs[0].GetCommunity()
		if community == nil {
			t.Fatalf("community arm not set; params = %T", capt.reqs[0].GetParams())
		}
		if community.GetMaxSize() != 17 || community.GetRestartProb() != 0.25 || community.GetEpsilon() != 1e-3 {
			t.Fatalf("community knobs = (%d,%v,%v), want (17,0.25,1e-3)", community.GetMaxSize(), community.GetRestartProb(), community.GetEpsilon())
		}
		if community.GetReduction() != ReductionMinimumSpanningTree || community.GetObjective() != ObjectiveMinimize {
			t.Fatalf("community reduction/objective = (%v,%v)", community.GetReduction(), community.GetObjective())
		}
		if capt.reqs[0].GetWeighting() != WeightingBM25 || capt.reqs[0].GetVertexPrefix() != "team:" {
			t.Fatalf("shared axes = weighting=%v prefix=%q", capt.reqs[0].GetWeighting(), capt.reqs[0].GetVertexPrefix())
		}
	})

	families := []struct {
		name string
		opt  IlluminateOption
	}{
		{"bfs", WithBFS(BFSOpts{Step: 1, FanOut: 1})},
		{"pagerank", WithPPR(PPROpts{TopN: 5})},
		{"community", WithLocalCommunity(LocalCommunityOpts{MaxSize: 5})},
	}
	for _, first := range families {
		for _, second := range families {
			t.Run(first.name+" then "+second.name, func(t *testing.T) {
				l, capt := newClient(t)
				_, err := l.Illuminate(context.Background(), "seed", first.opt, second.opt)
				if !errors.Is(err, ErrInvalidArgument) || !errors.Is(err, ErrConflictingIlluminateFamilies) {
					t.Fatalf("Illuminate error = %v, want ErrInvalidArgument + ErrConflictingIlluminateFamilies", err)
				}
				if len(capt.reqs) != 0 {
					t.Fatalf("conflicting options sent %d requests, want 0", len(capt.reqs))
				}
			})
		}
	}
	for _, first := range families {
		for _, second := range families {
			for _, third := range families {
				if first.name == second.name || first.name == third.name || second.name == third.name {
					continue
				}
				t.Run(first.name+" then "+second.name+" then "+third.name, func(t *testing.T) {
					l, capt := newClient(t)
					_, err := l.Illuminate(context.Background(), "seed", first.opt, second.opt, third.opt)
					if !errors.Is(err, ErrConflictingIlluminateFamilies) || len(capt.reqs) != 0 {
						t.Fatalf("all-family conflict err=%v requests=%d, want local conflict and no requests", err, len(capt.reqs))
					}
				})
			}
		}
	}

	t.Run("zero BFS dimension fails without sending a request", func(t *testing.T) {
		l, capt := newClient(t)
		if _, err := l.Illuminate(context.Background(), "seed", WithBFS(BFSOpts{Step: 0, FanOut: 1})); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("Illuminate error = %v, want ErrInvalidArgument", err)
		}
		if len(capt.reqs) != 0 {
			t.Fatalf("zero BFS dimension sent %d requests, want 0", len(capt.reqs))
		}
	})
}
