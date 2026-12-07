package dataruntime

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/requestbudget"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestStoredIlluminateMaterializationUsesWinningAttempt(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, executor := newStagedGraphFirstVertexRuntime(t, t.TempDir())
	const key = "seed"
	old := bytes.Repeat([]byte{1}, 32<<10)
	newer := bytes.Repeat([]byte{2}, 64<<10)
	put := func(value []byte) error {
		_, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_Bytes{Bytes: value}}})
		return err
	}
	if err := put(old); err != nil {
		t.Fatal(err)
	}
	var reservations []uint64
	budgeted := requestbudget.WithResponseMaterialization(ctx, func(bytes uint64) error {
		reservations = append(reservations, bytes)
		if len(reservations) == 1 {
			// The first attempt knows its attachment length from its pinned
			// header. Commit a newer value before it reads the body.
			return put(newer)
		}
		return nil
	})
	request := &pb.IlluminateRequest{
		Seed: key, Params: &pb.IlluminateRequest_Bfs{Bfs: &pb.BfsParams{Step: 1, FanOut: 1}},
	}
	response, err := executor.Illuminate(budgeted, request)
	if err != nil || len(response.GetGraph().GetVertices()) != 1 || !bytes.Equal(response.GetGraph().GetVertices()[0].GetBytes(), newer) {
		t.Fatalf("stored Illuminate did not return the winning value: %t/%v", response != nil, err)
	}
	var fresh []uint64
	if _, err := executor.Illuminate(requestbudget.WithResponseMaterialization(ctx, func(bytes uint64) error {
		fresh = append(fresh, bytes)
		return nil
	}), request); err != nil {
		t.Fatal(err)
	}
	if len(fresh) < 4 || len(reservations) <= len(fresh) || fresh[0] <= reservations[0] ||
		!slices.Equal(reservations[len(reservations)-len(fresh):], fresh) {
		t.Fatalf("discarded attempt leaked working bytes: retry %v fresh %v", reservations, fresh)
	}
	// The second amount holds the retained seed and result map; the
	// frontier is charged separately and is gone before protobuf assembly.
	want := fresh[1] + vertexPositionBytes + illuminateWireItemShellBytes
	if fresh[len(fresh)-1] != want {
		t.Fatalf("response assembly did not inherit the detached graph: got %d, want %d", fresh[len(fresh)-1], want)
	}
}

func TestStoredIlluminateForwardPushBorrowsRequestWorkspace(t *testing.T) {
	ctx := t.Context()
	_, executor := newStagedGraphFirstVertexRuntime(t, t.TempDir())
	const seed, head = "seed", "head"
	old, newer := bytes.Repeat([]byte{1}, 32<<10), bytes.Repeat([]byte{2}, 64<<10)
	put := func(value []byte) error {
		_, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: seed, Value: &pb.Vertex_Bytes{Bytes: value}}})
		return err
	}
	if err := put(old); err != nil {
		t.Fatal(err)
	}
	if _, err := executor.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: seed, Head: head, Weight: 4}}); err != nil {
		t.Fatal(err)
	}
	request := &pb.IlluminateRequest{Seed: seed, Params: &pb.IlluminateRequest_Ppr{Ppr: &pb.PprParams{TopN: 1}}}
	var retry []uint64
	response, err := executor.Illuminate(requestbudget.WithResponseMaterialization(ctx, func(n uint64) error {
		retry = append(retry, n)
		if len(retry) == 2 {
			// The admitted seed was read, and this attempt is about to
			// allocate the solver state. Replace its pinned predecessor.
			return put(newer)
		}
		return nil
	}), request)
	if err != nil || len(response.GetGraph().GetVertices()) != 2 || len(response.GetGraph().GetEdges()) != 1 {
		t.Fatalf("retry of stored PPR: %v/%v", response, err)
	}
	for _, vertex := range response.GetGraph().GetVertices() {
		if vertex.GetKey() == seed && !bytes.Equal(vertex.GetBytes(), newer) {
			t.Fatal("retry returned the predecessor Vertex")
		}
	}
	var fresh []uint64
	if _, err := executor.Illuminate(requestbudget.WithResponseMaterialization(ctx, func(n uint64) error {
		fresh = append(fresh, n)
		return nil
	}), request); err != nil {
		t.Fatal(err)
	}
	if len(fresh) < 6 || len(retry) <= len(fresh) || !slices.Equal(retry[len(retry)-len(fresh):], fresh) {
		t.Fatalf("discarded solver state leaked into the replacement: retry %v fresh %v", retry, fresh)
	}
	refusal := connect.NewError(connect.CodeResourceExhausted, errors.New("forward-push workspace unavailable"))
	for _, request := range []*pb.IlluminateRequest{
		request,
		{Seed: seed, Params: &pb.IlluminateRequest_Community{Community: &pb.LocalCommunityParams{MaxSize: 2}}},
	} {
		calls := 0
		response, err := executor.Illuminate(requestbudget.WithResponseMaterialization(ctx, func(uint64) error {
			calls++
			if calls == 2 {
				return refusal
			}
			return nil
		}), request)
		if response != nil || !errors.Is(err, refusal) || calls != 2 {
			t.Fatalf("%T rejected solver returned partial result or continued work: %v/%v, calls %d", request.GetParams(), response, err, calls)
		}
	}
}

func TestStoredIlluminateReductionBorrowsDetachedCut(t *testing.T) {
	for _, reduction := range []pb.Reduction{
		pb.Reduction_REDUCTION_MINIMUM_SPANNING_TREE,
		pb.Reduction_REDUCTION_SHORTEST_PATH_TREE,
	} {
		t.Run(reduction.String(), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			rt, executor := newStagedGraphFirstVertexRuntime(t, t.TempDir())
			deadline := time.Date(2060, time.January, 1, 0, 0, 0, 0, time.UTC)
			put := func(tail, head string, weight float32) error {
				_, err := executor.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{
					Tail: tail, Head: head, Weight: weight, Expiration: timestamppb.New(deadline),
				}})
				return err
			}
			for _, edge := range []struct {
				tail, head string
				weight     float32
			}{{"r", "a", 8}, {"r", "b", 11}, {"a", "b", 1}, {"b", "a", 2}} {
				if err := put(edge.tail, edge.head, edge.weight); err != nil {
					t.Fatal(err)
				}
			}
			params := &pb.BfsParams{Step: 2, FanOut: 2, Objective: pb.Objective_OBJECTIVE_MINIMIZE}
			request := &pb.IlluminateRequest{Seed: "r", Params: &pb.IlluminateRequest_Bfs{Bfs: params}}
			read := func(reserve func(uint64) error) (*pb.IlluminateResponse, error) {
				return executor.Illuminate(requestbudget.WithResponseMaterialization(ctx, reserve), request)
			}
			traversal := 0
			raw, err := read(func(uint64) error { traversal++; return nil })
			if err != nil || len(raw.GetGraph().GetEdges()) != 4 || traversal < 2 {
				t.Fatalf("raw traversal = %v/%v with %d reservations", raw, err, traversal)
			}
			// The raw call's final reservation assembles protobuf. In the
			// reduced call the solver first borrows that detached input.
			params.Reduction = reduction
			var expected []uint64
			if _, err := read(func(n uint64) error {
				expected = append(expected, n)
				return nil
			}); err != nil || len(expected) <= traversal+1 {
				t.Fatalf("reference reduction quotes: %v/%v", expected, err)
			}

			var quoted, finished []uint64
			var finishAt int
			var finishErr error
			readWithWorkspace := func(visit func() error) (*pb.IlluminateResponse, error) {
				quoted, finished, finishAt = nil, nil, 0
				budgeted := requestbudget.WithResponseWorkspace(ctx, func(uint64) error {
					t.Fatal("Illuminate used permanent materialization despite the workspace")
					return nil
				}, requestbudget.ResponseWorkspace{
					Reserve: func(n uint64) error {
						quoted = append(quoted, n)
						if visit != nil {
							return visit()
						}
						return nil
					},
					Finish: func(retained uint64) error {
						if views := rt.GraphStore().StorageObservation().GraphReadViews; views != 0 {
							t.Fatalf("Illuminate settled with %d pinned read views", views)
						}
						finishAt = len(quoted)
						finished = append(finished, retained)
						return finishErr
					},
				})
				return executor.Illuminate(budgeted, request)
			}
			refusal := connect.NewError(connect.CodeResourceExhausted, errors.New("reduction workspace exhausted"))
			denied, err := readWithWorkspace(func() error {
				if len(quoted) == traversal {
					return refusal
				}
				return nil
			})
			if denied != nil || !errors.Is(err, refusal) || len(quoted) != traversal ||
				finishAt != traversal || !slices.Equal(finished, []uint64{0}) {
				t.Fatalf("denied reduction returned %v/%v with %d quotes and handoff %v at %d", denied, err, len(quoted), finished, finishAt)
			}

			reduced, err := readWithWorkspace(func() error {
				if len(quoted) == traversal {
					// Publish a cheaper direct path after selection. Reduction
					// and its TTLs still come from the winning detached input.
					return put("r", "b", 3)
				}
				return nil
			})
			if err != nil || len(reduced.GetGraph().GetVertices()) != 3 || len(reduced.GetGraph().GetEdges()) != 2 {
				t.Fatalf("reduction returned %v/%v", reduced, err)
			}
			// Solver map iteration may reorder scratch quotes. The traversal
			// and final response quotes must match the materialization-only call.
			if len(quoted) <= traversal+1 || !slices.Equal(quoted[:traversal], expected[:traversal]) ||
				quoted[len(quoted)-1] != expected[len(expected)-1] || finishAt != len(quoted) ||
				!slices.Equal(finished, quoted[len(quoted)-1:]) {
				t.Fatalf("reduction quotes %v (want %v) and final handoff %v at %d", quoted, expected, finished, finishAt)
			}
			weights := map[[2]string]float32{{"r", "a"}: 8, {"a", "b"}: 1}
			for _, edge := range reduced.GetGraph().GetEdges() {
				weight, found := weights[[2]string{edge.GetTail(), edge.GetHead()}]
				if !found || edge.GetWeight() != weight || !edge.GetExpiration().AsTime().Equal(deadline) {
					t.Fatalf("reduction escaped its detached cut: %v", edge)
				}
			}
			finishErr = connect.NewError(connect.CodeInternal, errors.New("Illuminate handoff refused"))
			denied, err = readWithWorkspace(nil)
			if denied != nil || !errors.Is(err, finishErr) || len(quoted) <= traversal+1 ||
				finishAt != len(quoted) || !slices.Equal(finished, quoted[len(quoted)-1:]) {
				t.Fatalf("failed Illuminate handoff returned %v/%v with quotes %v and handoff %v at %d", denied, err, quoted, finished, finishAt)
			}
		})
	}
}
