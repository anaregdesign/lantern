package dataruntime

import (
	"bytes"
	"context"
	"slices"
	"testing"
	"time"

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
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
	budgeted := rpcwire.WithResponseMaterialization(ctx, func(bytes uint64) error {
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
	if _, err := executor.Illuminate(rpcwire.WithResponseMaterialization(ctx, func(bytes uint64) error {
		fresh = append(fresh, bytes)
		return nil
	}), request); err != nil {
		t.Fatal(err)
	}
	if len(reservations) != 3 || reservations[1] <= reservations[0] || !slices.Equal(reservations[1:], fresh) {
		t.Fatalf("discarded attempt leaked working bytes: retry %v fresh %v", reservations, fresh)
	}
	encoded := (reservations[1] - illuminateDecodedVertexShellBytes) / (vertexRetainedFactor + vertexFetchFactor)
	want := illuminateDecodedVertexShellBytes + vertexRetainedFactor*encoded + vertexPositionBytes + illuminateWireItemShellBytes
	if reservations[2] != want {
		t.Fatalf("response assembly recharged the payload or missed its shell: got %d, want %d", reservations[2], want)
	}
}
