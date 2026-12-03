package client

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"google.golang.org/protobuf/proto"
)

func TestFailoverContributionDeleteReceiptPinsMatchingEndpoint(t *testing.T) {
	capability := testReceiptCapability(0x74)
	other := testReceiptCapability(0x75)
	contextValue := testReceiptContextForMutation(t, capability, ReceiptMutationDeleteEdgeContribution, 1, 0x76)
	id := testContribID(0x77)
	firstCalls, secondCalls := 0, 0
	first := &fakeNode{
		getReceiptCapabilityFn: func(context.Context) (ReceiptCapability, error) { return other, nil },
		deleteEdgeContributionsFn: func(context.Context, *pb.DeleteEdgeContributionsRequest) (*pb.DeleteEdgeContributionsResponse, error) {
			firstCalls++
			return nil, errors.New("wrong endpoint received mutation")
		},
	}
	second := &fakeNode{
		getReceiptCapabilityFn: func(context.Context) (ReceiptCapability, error) { return capability, nil },
		deleteEdgeContributionsFn: func(_ context.Context, req *pb.DeleteEdgeContributionsRequest) (*pb.DeleteEdgeContributionsResponse, error) {
			secondCalls++
			if !proto.Equal(req.GetReceiptContext(), receiptContextToProto(contextValue)) {
				t.Fatalf("wire receipt context = %v", req.GetReceiptContext())
			}
			if secondCalls == 1 {
				return nil, wrapConnectErr(connect.NewError(connect.CodeUnavailable, errors.New("response lost")))
			}
			return &pb.DeleteEdgeContributionsResponse{Deleted: 1, Existed: []bool{true}}, nil
		},
	}
	f := &Failover{nodes: fakeLanterns(t, first, second), retry: testRetryPolicy(2)}
	result, err := f.DeleteEdgeContributionWithReceipt(context.Background(), "tail", "head", id, contextValue)
	if err != nil || !result.Existed || result.OperationID != contextValue.OperationIDs[0] ||
		firstCalls != 0 || secondCalls != 2 {
		t.Fatalf("pinned receipt = (%+v, %v), calls=%d/%d", result, err, firstCalls, secondCalls)
	}
}

func TestFailoverReceiptDeleteNeverRotates(t *testing.T) {
	capability := testReceiptCapability(0x70)
	receiptContext := testReceiptContext(t, capability, 1, 0x71)
	firstCalls, secondCalls := 0, 0
	first := &fakeNode{
		getReceiptCapabilityFn: func(context.Context) (ReceiptCapability, error) {
			return capability, nil
		},
		deleteEdgesFn: func(context.Context, *pb.DeleteEdgesRequest) (*pb.DeleteEdgesResponse, error) {
			firstCalls++
			return nil, wrapConnectErr(connect.NewError(connect.CodeUnavailable, errors.New("response lost")))
		},
	}
	second := &fakeNode{deleteEdgesFn: func(context.Context, *pb.DeleteEdgesRequest) (*pb.DeleteEdgesResponse, error) {
		secondCalls++
		return &pb.DeleteEdgesResponse{Deleted: 1, Existed: []bool{true}}, nil
	}}
	f := &Failover{
		nodes: fakeLanterns(t, first, second),
		retry: testRetryPolicy(3),
	}
	if _, err := f.DeleteEdgeWithReceipt(context.Background(), "tail", "head", receiptContext); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("error = %v, want ErrUnavailable", err)
	}
	if firstCalls != 3 || secondCalls != 0 {
		t.Fatalf("receipt attempts rotated: first=%d second=%d", firstCalls, secondCalls)
	}
}

func TestFailoverReceiptDeleteFindsAndPinsPersistedEndpoint(t *testing.T) {
	capability := testReceiptCapability(0x72)
	other := testReceiptCapability(0x73)
	receiptContext := testReceiptContext(t, capability, 1, 0x74)
	firstCapabilityCalls, secondCapabilityCalls := 0, 0
	firstDeleteCalls, secondDeleteCalls := 0, 0
	first := &fakeNode{
		getReceiptCapabilityFn: func(context.Context) (ReceiptCapability, error) {
			firstCapabilityCalls++
			return other, nil
		},
		deleteEdgesFn: func(context.Context, *pb.DeleteEdgesRequest) (*pb.DeleteEdgesResponse, error) {
			firstDeleteCalls++
			return nil, errors.New("wrong endpoint received mutation")
		},
	}
	second := &fakeNode{
		getReceiptCapabilityFn: func(context.Context) (ReceiptCapability, error) {
			secondCapabilityCalls++
			return capability, nil
		},
		deleteEdgesFn: func(_ context.Context, req *pb.DeleteEdgesRequest) (*pb.DeleteEdgesResponse, error) {
			secondDeleteCalls++
			if !proto.Equal(req.GetReceiptContext(), receiptContextToProto(receiptContext)) {
				t.Fatalf("wire receipt context = %v", req.GetReceiptContext())
			}
			if secondDeleteCalls == 1 {
				return nil, wrapConnectErr(connect.NewError(connect.CodeUnavailable, errors.New("response lost")))
			}
			return &pb.DeleteEdgesResponse{Deleted: 1, Existed: []bool{true}}, nil
		},
	}
	f := &Failover{
		nodes: fakeLanterns(t, first, second),
		retry: testRetryPolicy(2),
	}

	result, err := f.DeleteEdgeWithReceipt(context.Background(), "tail", "head", receiptContext)
	if err != nil || !result.Existed {
		t.Fatalf("result = (%+v, %v)", result, err)
	}
	if firstCapabilityCalls != 1 || secondCapabilityCalls != 3 {
		t.Fatalf("capability calls first=%d second=%d, want discovery and selected attempt proofs (1/3)", firstCapabilityCalls, secondCapabilityCalls)
	}
	if firstDeleteCalls != 0 || secondDeleteCalls != 2 {
		t.Fatalf("delete calls first=%d second=%d, want 0/2", firstDeleteCalls, secondDeleteCalls)
	}
}

func TestFailoverReceiptDeleteRejectsMalformedContextBeforeDiscovery(t *testing.T) {
	capabilityCalls := 0
	node := &fakeNode{getReceiptCapabilityFn: func(context.Context) (ReceiptCapability, error) {
		capabilityCalls++
		return ReceiptCapability{}, nil
	}}
	f := &Failover{nodes: fakeLanterns(t, node)}

	if _, err := f.DeleteEdgeWithReceipt(
		context.Background(),
		"tail",
		"head",
		ReceiptContext{},
	); !errors.Is(err, ErrInvalidReceipt) {
		t.Fatalf("error = %v", err)
	}
	if capabilityCalls != 0 {
		t.Fatalf("capability calls = %d, want 0", capabilityCalls)
	}
	if f.cur.Current(len(f.nodes)) != 0 {
		t.Fatalf("cursor moved to %d", f.cur.Current(len(f.nodes)))
	}
}

func TestFailoverReceiptVertexPutFindsAndPinsPersistedEndpoint(t *testing.T) {
	capability := testReceiptCapability(0x75)
	other := testReceiptCapability(0x76)
	receiptContext := testReceiptContextForMutation(
		t,
		capability,
		ReceiptMutationPutVertex,
		1,
		0x77,
	)
	firstCalls, secondCalls := 0, 0
	expiration, err := receiptContext.expirationFromTTL(ReceiptMutationPutVertex, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	var firstAttempt *pb.PutVerticesRequest
	first := &fakeNode{
		getReceiptCapabilityFn: func(context.Context) (ReceiptCapability, error) {
			return other, nil
		},
		putVerticesFn: func(context.Context, *pb.PutVerticesRequest) (*pb.PutVerticesResponse, error) {
			firstCalls++
			return nil, errors.New("wrong endpoint received mutation")
		},
	}
	second := &fakeNode{
		getReceiptCapabilityFn: func(context.Context) (ReceiptCapability, error) {
			return capability, nil
		},
		putVerticesFn: func(_ context.Context, req *pb.PutVerticesRequest) (*pb.PutVerticesResponse, error) {
			secondCalls++
			if !proto.Equal(req.GetReceiptContext(), receiptContextToProto(receiptContext)) ||
				len(req.GetVertices()) != 1 || !VertexExpiration(req.GetVertices()[0]).Equal(expiration) {
				t.Fatalf("unexpected receipt Put request: %v", req)
			}
			if secondCalls == 1 {
				firstAttempt = proto.Clone(req).(*pb.PutVerticesRequest)
				return nil, wrapConnectErr(connect.NewError(
					connect.CodeUnavailable,
					errors.New("response lost"),
				))
			}
			if !proto.Equal(firstAttempt, req) {
				t.Fatal("receipt Put retry changed the original request")
			}
			return &pb.PutVerticesResponse{Outcomes: []pb.PutOutcome{pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE}}, nil
		},
	}
	f := &Failover{
		nodes: fakeLanterns(t, first, second),
		retry: testRetryPolicy(2),
	}

	result, err := f.PutVertexWithReceipt(
		context.Background(),
		"vertex",
		"value",
		time.Minute,
		receiptContext,
	)
	if err != nil || result.Outcome != PutOutcomeAppliedAndLive {
		t.Fatalf("result = (%+v, %v)", result, err)
	}
	if firstCalls != 0 || secondCalls != 2 {
		t.Fatalf("put calls first=%d second=%d, want 0/2", firstCalls, secondCalls)
	}
}

func TestFailoverReceiptVertexDeleteRejectsUnsupportedEndpoint(t *testing.T) {
	capability := testReceiptCapability(0x78)
	receiptContext := testReceiptContextForMutation(
		t,
		capability,
		ReceiptMutationDeleteVertex,
		1,
		0x79,
	)
	capability.SupportedMutations = []ReceiptMutationKind{
		ReceiptMutationPutVertex,
		ReceiptMutationDeleteEdge,
	}
	mutationCalls := 0
	node := &fakeNode{
		getReceiptCapabilityFn: func(context.Context) (ReceiptCapability, error) {
			return capability, nil
		},
		deleteVerticesFn: func(context.Context, *pb.DeleteVerticesRequest) (*pb.DeleteVerticesResponse, error) {
			mutationCalls++
			return nil, nil
		},
	}
	f := &Failover{nodes: fakeLanterns(t, node)}

	_, err := f.DeleteVertexWithReceipt(
		context.Background(),
		"vertex",
		receiptContext,
	)
	if !errors.Is(err, ErrReceiptMutationUnsupported) ||
		!errors.Is(err, ErrReceiptReconciliationRequired) {
		t.Fatalf("error = %v", err)
	}
	if mutationCalls != 0 {
		t.Fatalf("mutation calls = %d, want 0", mutationCalls)
	}
}

func TestFailoverReceiptAddFindsAndPinsPersistedEndpoint(t *testing.T) {
	capability := testReceiptCapability(0x7a)
	other := testReceiptCapability(0x7b)
	receiptContext := testReceiptContextForMutation(
		t,
		capability,
		ReceiptMutationAddEdge,
		1,
		0x7c,
	)
	input := EdgeAddReceiptInput{
		Edge: EdgeInput{
			Tail: "tail", Head: "head", Weight: 2,
			Expiration: capability.ServerTime.Add(time.Hour),
		},
		ContribID: testContribID(0x81),
	}
	firstCalls, secondCalls := 0, 0
	var firstAttempt *pb.AddEdgesRequest
	first := &fakeNode{
		getReceiptCapabilityFn: func(context.Context) (ReceiptCapability, error) {
			return other, nil
		},
		addEdgesFn: func(context.Context, *pb.AddEdgesRequest) (*pb.AddEdgesResponse, error) {
			firstCalls++
			return nil, errors.New("wrong endpoint received mutation")
		},
	}
	second := &fakeNode{
		getReceiptCapabilityFn: func(context.Context) (ReceiptCapability, error) {
			return capability, nil
		},
		addEdgesFn: func(_ context.Context, req *pb.AddEdgesRequest) (*pb.AddEdgesResponse, error) {
			secondCalls++
			if !proto.Equal(req.GetReceiptContext(), receiptContextToProto(receiptContext)) ||
				len(req.GetEdges()) != 1 || !EdgeExpiration(req.GetEdges()[0]).Equal(input.Edge.Expiration) ||
				len(req.GetContribIds()) != 1 || !bytes.Equal(req.GetContribIds()[0], input.ContribID.Bytes()) {
				t.Fatalf("unexpected receipt Add request: %v", req)
			}
			if secondCalls == 1 {
				firstAttempt = proto.Clone(req).(*pb.AddEdgesRequest)
				return nil, wrapConnectErr(connect.NewError(
					connect.CodeUnavailable,
					errors.New("committed response lost"),
				))
			}
			if !proto.Equal(firstAttempt, req) {
				t.Fatal("receipt Add retry changed the original request")
			}
			return &pb.AddEdgesResponse{Written: 1, EffectiveWeights: []float32{2}}, nil
		},
	}
	f := &Failover{
		nodes: fakeLanterns(t, first, second),
		retry: testRetryPolicy(2),
	}

	result, err := f.AddEdgeAtWithReceipt(
		context.Background(),
		input.Edge.Tail,
		input.Edge.Head,
		input.Edge.Weight,
		input.Edge.Expiration,
		input.ContribID,
		receiptContext,
	)
	if err != nil || result.EffectiveWeight != 2 {
		t.Fatalf("result = (%+v, %v)", result, err)
	}
	if firstCalls != 0 || secondCalls != 2 {
		t.Fatalf("Add calls first=%d second=%d, want 0/2", firstCalls, secondCalls)
	}
}

func TestFailoverReceiptAddNeverRotatesAfterAmbiguousResponse(t *testing.T) {
	capability := testReceiptCapability(0x7d)
	receiptContext := testReceiptContextForMutation(
		t,
		capability,
		ReceiptMutationAddEdge,
		1,
		0x7e,
	)
	firstCalls, secondCalls := 0, 0
	first := &fakeNode{
		getReceiptCapabilityFn: func(context.Context) (ReceiptCapability, error) {
			return capability, nil
		},
		addEdgesFn: func(context.Context, *pb.AddEdgesRequest) (*pb.AddEdgesResponse, error) {
			firstCalls++
			return nil, wrapConnectErr(connect.NewError(
				connect.CodeUnavailable,
				errors.New("committed response lost"),
			))
		},
	}
	second := &fakeNode{
		addEdgesFn: func(context.Context, *pb.AddEdgesRequest) (*pb.AddEdgesResponse, error) {
			secondCalls++
			return &pb.AddEdgesResponse{Written: 1, EffectiveWeights: []float32{2}}, nil
		},
	}
	f := &Failover{
		nodes: fakeLanterns(t, first, second),
		retry: testRetryPolicy(3),
	}

	_, err := f.AddEdgeWithReceipt(
		context.Background(),
		"tail",
		"head",
		2,
		time.Hour,
		testContribID(0x91),
		receiptContext,
	)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("error = %v, want ErrUnavailable", err)
	}
	if firstCalls != 3 || secondCalls != 0 {
		t.Fatalf("receipt attempts rotated: first=%d second=%d", firstCalls, secondCalls)
	}
}
