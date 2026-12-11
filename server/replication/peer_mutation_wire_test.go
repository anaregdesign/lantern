package replication

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"testing"

	"connectrpc.com/connect"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
)

func TestPeerMutationWireBodyRefusesBeforePayload(t *testing.T) {
	const frameBytes = 4096
	budget := newPeerMutationWireBudget(frameBytes)
	first, second := &peerMutationWireReceive{budget: budget, frameBytes: frameBytes}, &peerMutationWireReceive{budget: budget, frameBytes: frameBytes}
	firstSource := bytes.NewReader(peerWireTestFrame(1, make([]byte, frameBytes)))
	secondSource := bytes.NewReader(peerWireTestFrame(0, []byte("data")))
	firstBody := &peerMutationWireBody{ReadCloser: io.NopCloser(firstSource), receive: first}
	secondBody := &peerMutationWireBody{ReadCloser: io.NopCloser(secondSource), receive: second}
	if budget.used != 0 || secondSource.Len() != 9 {
		t.Fatal("idle streams acquired a wire lease")
	}
	var prefix [5]byte
	if _, err := io.ReadFull(firstBody, prefix[:]); err != nil || budget.used != budget.limit || firstSource.Len() != frameBytes {
		t.Fatalf("compressed prefix failed to reserve both buffers: bytes=%d, consumed=%d, err=%v", budget.used, frameBytes-firstSource.Len(), err)
	}
	if n, err := secondBody.Read(prefix[:]); n != 0 || connect.CodeOf(err) != connect.CodeResourceExhausted ||
		!errors.Is(err, errPeerMutationReceiveCapacity) || secondSource.Len() != 4 {
		t.Fatalf("capacity refusal read or exposed the payload: %d/%v, bytes left=%d", n, err, secondSource.Len())
	}
	first.release()
	if budget.used != 0 {
		t.Fatalf("wire lease leaked: %d", budget.used)
	}
}

func TestPeerMutationWireReceiveUnchargedIdleAndTerminalStatus(t *testing.T) {
	const frameBytes = 1024
	budget := newPeerMutationWireBudget(frameBytes)
	occupied := &peerMutationWireReceive{budget: budget, frameBytes: frameBytes}
	if err := occupied.reserve(frameBytes, true, false); err != nil {
		t.Fatal(err)
	}
	defer occupied.release()
	status := peerWireTestFrame(2, []byte(`{"error":{"code":"failed_precondition","message":"original frontier required"}}`))
	httpClient := peerMutationWireTestClient(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != graphv1connect.LanternReplicationServiceSubscribeProcedure {
			t.Fatalf("unexpected procedure %q", req.URL.Path)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/connect+proto"}},
			Body:       io.NopCloser(bytes.NewReader(status)),
		}, nil
	})
	wire := &peerMutationWireReceive{client: httpClient, budget: budget, frameBytes: frameBytes}
	client := graphv1connect.NewLanternReplicationServiceClient(wire, "https://peer.example", connect.WithReadMaxBytes(frameBytes))
	raw, err := client.Subscribe(t.Context(), connect.NewRequest(&pb.SubscribeRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if wire.charge != 0 {
		t.Fatalf("idle stream acquired %d bytes", wire.charge)
	}
	s := ordinaryMutationStream{stream: raw, ctx: t.Context(), codec: &peerMutationCodec{}, wire: wire}
	t.Cleanup(func() { _ = s.close() })
	err, _ = s.receiveMutation(t.Context(), func(context.Context, *pb.Mutation) error {
		t.Fatal("terminal status reached Apply")
		return nil
	})
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || budget.used != budget.limit || budget.terminalUsed != 0 {
		t.Fatalf("terminal status lost its typed error or lease: %v, data=%d, terminal=%d", err, budget.used, budget.terminalUsed)
	}
}

func peerWireTestFrame(flags byte, body []byte) []byte {
	prefix := [5]byte{flags}
	binary.BigEndian.PutUint32(prefix[1:], uint32(len(body)))
	return append(prefix[:], body...)
}

type peerMutationWireTestClient func(*http.Request) (*http.Response, error)

func (f peerMutationWireTestClient) Do(req *http.Request) (*http.Response, error) { return f(req) }
