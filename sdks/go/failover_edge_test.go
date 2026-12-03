package client

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/anaregdesign/lantern/sdks/go/internal/contribid"
)

func TestFailoverContributionDeleteAndExplicitAddDoNotRotate(t *testing.T) {
	id := testContribID(0x71)
	ref := EdgeContributionRef{Tail: "tail", Head: "head", ContribID: id}
	firstDeletes, secondDeletes := 0, 0
	firstAdds, secondAdds := 0, 0
	first := &fakeNode{
		deleteEdgeContributionsFn: func(_ context.Context, got []EdgeContributionRef) ([]bool, int, error) {
			firstDeletes++
			if len(got) != 1 || got[0] != ref {
				t.Fatalf("refs = %+v", got)
			}
			return nil, 0, wrapConnectErr(connect.NewError(connect.CodeUnavailable, errors.New("response lost")))
		},
		addEdgesWithIDsFn: func(_ context.Context, got []EdgeInput, ids [][]byte) ([]float32, error) {
			firstAdds++
			if len(got) != 1 || len(ids) != 1 || !bytes.Equal(ids[0], id.Bytes()) {
				t.Fatalf("explicit Add inputs=%+v IDs=%x", got, ids)
			}
			return nil, wrapConnectErr(connect.NewError(connect.CodeUnavailable, errors.New("response lost")))
		},
	}
	second := &fakeNode{
		deleteEdgeContributionsFn: func(context.Context, []EdgeContributionRef) ([]bool, int, error) {
			secondDeletes++
			return []bool{true}, 1, nil
		},
		addEdgesWithIDsFn: func(context.Context, []EdgeInput, [][]byte) ([]float32, error) {
			secondAdds++
			return []float32{1}, nil
		},
	}
	f := &Failover{nodes: []failoverNode{first, second}, retry: testRetryPolicy(3)}
	if _, err := f.DeleteEdgeContribution(context.Background(), ref.Tail, ref.Head, id); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("DeleteEdgeContribution = %v", err)
	}
	if _, err := f.AddEdgeWithID(context.Background(), ref.Tail, ref.Head, 1, 0, id); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("AddEdgeWithID = %v", err)
	}
	if firstDeletes != 1 || secondDeletes != 0 || firstAdds != 1 || secondAdds != 0 {
		t.Fatalf("unsafe rotations: delete=%d/%d add=%d/%d", firstDeletes, secondDeletes, firstAdds, secondAdds)
	}
}

func TestFailover_ResponseLossAfterAddAndInterveningDelete(t *testing.T) {
	var firstCalls, secondCalls int
	var live bool
	node0 := &fakeNode{addEdgeAtWithIDsFn: func(_ context.Context, _, _ string, _ float32, _ time.Time, ids [][]byte) (float32, error) {
		firstCalls++
		if len(ids) != 1 || len(ids[0]) != ContribIDSize {
			t.Fatalf("ContribIDs = %x, want one %d-byte ID", ids, ContribIDSize)
		}
		live = true  // Add committed before its response was lost.
		live = false // An intervening Delete removed the contribution and its ID.
		return 0, unavailableErr()
	}}
	node1 := &fakeNode{addEdgeAtWithIDsFn: func(context.Context, string, string, float32, time.Time, [][]byte) (float32, error) {
		secondCalls++
		live = true // A ContribID-only replay would recreate the deleted edge.
		return 1, nil
	}}
	f := &Failover{nodes: []failoverNode{node0, node1}, retry: testRetryPolicy(3), contribIDs: new(contribid.Generator)}

	if weight, err := f.AddEdge(context.Background(), "a", "b", 1, time.Minute); !errors.Is(err, ErrUnavailable) || weight != 0 {
		t.Fatalf("AddEdge = (%v, %v), want ambiguous ErrUnavailable", weight, err)
	}
	if firstCalls != 1 || secondCalls != 0 || live || f.cur.Current(len(f.nodes)) != 0 {
		t.Fatalf("response loss replayed Add: calls=%d/%d live=%t current=%d", firstCalls, secondCalls, live, f.cur.Current(len(f.nodes)))
	}
}

// TestFailover_AddDecayingEdge covers the staircase's effective weight and
// ensures one failed attempt does not replay the expanded contributions.
func TestFailover_AddDecayingEdge(t *testing.T) {
	opts := DecayOpts{InitialWeight: 16, Ratio: 0.5, Steps: 5, Interval: time.Second}

	t.Run("returns post-add live weight on success", func(t *testing.T) {
		node := &fakeNode{addEdgesWithIDsFn: func(_ context.Context, inputs []EdgeInput, _ [][]byte) ([]float32, error) {
			eff := make([]float32, len(inputs))
			var running float32
			for i, in := range inputs {
				running += in.Weight
				eff[i] = running
			}
			return eff, nil
		}}
		f := &Failover{nodes: []failoverNode{node}}

		got, err := f.AddDecayingEdge(context.Background(), "a", "b", opts)
		if err != nil {
			t.Fatalf("AddDecayingEdge err = %v", err)
		}
		if d := got - 16; d < -1e-4 || d > 1e-4 {
			t.Fatalf("post-add live weight = %v, want 16", got)
		}
	})

	t.Run("response loss stops without replaying contributions", func(t *testing.T) {
		var firstCalls, secondCalls int
		var inputs []EdgeInput
		var ids [][]byte
		first := &fakeNode{addEdgesWithIDsFn: func(_ context.Context, gotInputs []EdgeInput, gotIDs [][]byte) ([]float32, error) {
			firstCalls++
			inputs = append([]EdgeInput(nil), gotInputs...)
			ids = gotIDs
			return nil, unavailableErr()
		}}
		second := &fakeNode{addEdgesWithIDsFn: func(context.Context, []EdgeInput, [][]byte) ([]float32, error) {
			secondCalls++
			return []float32{16}, nil
		}}
		f := &Failover{
			nodes:      []failoverNode{first, second},
			retry:      testRetryPolicy(3),
			contribIDs: new(contribid.Generator),
		}
		if _, err := f.AddDecayingEdge(context.Background(), "a", "b", opts); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("err = %v, want ErrUnavailable", err)
		}
		if firstCalls != 1 || secondCalls != 0 {
			t.Fatalf("attempts first=%d second=%d, want 1/0", firstCalls, secondCalls)
		}
		if len(inputs) != 5 || len(ids) != 5 {
			t.Fatalf("single attempt = %d inputs / %d ids, want 5 and 5", len(inputs), len(ids))
		}
		for i := range ids {
			if len(ids[i]) != ContribIDSize {
				t.Fatalf("id[%d] has %d bytes, want %d", i, len(ids[i]), ContribIDSize)
			}
			for j := 0; j < i; j++ {
				if bytes.Equal(ids[i], ids[j]) {
					t.Fatalf("id[%d] duplicated id[%d]", i, j)
				}
			}
		}
	})
}
