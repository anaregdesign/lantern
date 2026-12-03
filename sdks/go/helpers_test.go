package client

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
)

func testReceiptCapability(seed byte) ReceiptCapability {
	var (
		epoch       ReceiptEpoch
		nodeID      ReceiptNodeID
		generation  ReceiptGeneration
		fingerprint ReceiptPolicyFingerprint
	)
	epoch[0] = seed
	nodeID[0] = seed + 1
	generation[0] = seed + 2
	fingerprint[0] = seed + 3
	return ReceiptCapability{
		Enabled: true,
		Continuity: ReceiptContinuity{
			Epoch: epoch, NodeID: nodeID, Generation: generation,
		},
		PolicyFingerprint: fingerprint,
		Retention:         time.Hour,
		MaxEntries:        100,
		MaxBytes:          1 << 20,
		ServerTime:        time.UnixMilli(1_700_000_000_000).UTC(),
		SupportedMutations: []ReceiptMutationKind{
			ReceiptMutationPutVertex,
			ReceiptMutationDeleteVertex,
			ReceiptMutationDeleteEdge,
			ReceiptMutationAddEdge,
			ReceiptMutationDeleteEdgeContribution,
		},
	}
}

func testReceiptCapabilityProto(capability ReceiptCapability) *pb.GetReceiptCapabilityResponse {
	if !capability.Enabled {
		return &pb.GetReceiptCapabilityResponse{}
	}
	supported := make([]pb.ReceiptMutationKind, len(capability.SupportedMutations))
	for i, mutation := range capability.SupportedMutations {
		switch mutation {
		case ReceiptMutationPutVertex:
			supported[i] = pb.ReceiptMutationKind_RECEIPT_MUTATION_KIND_PUT_VERTEX
		case ReceiptMutationDeleteVertex:
			supported[i] = pb.ReceiptMutationKind_RECEIPT_MUTATION_KIND_DELETE_VERTEX
		case ReceiptMutationDeleteEdge:
			supported[i] = pb.ReceiptMutationKind_RECEIPT_MUTATION_KIND_DELETE_EDGE
		case ReceiptMutationAddEdge:
			supported[i] = pb.ReceiptMutationKind_RECEIPT_MUTATION_KIND_ADD_EDGE
		case ReceiptMutationDeleteEdgeContribution:
			supported[i] = pb.ReceiptMutationKind_RECEIPT_MUTATION_KIND_DELETE_EDGE_CONTRIBUTION
		case ReceiptMutationCreateEdge:
			supported[i] = pb.ReceiptMutationKind_RECEIPT_MUTATION_KIND_CREATE_EDGE
		}
	}
	return &pb.GetReceiptCapabilityResponse{
		Enabled: true,
		Policy: &pb.ReceiptPolicy{
			DeploymentEpoch: capability.Continuity.Epoch.Bytes(),
			Fingerprint:     capability.PolicyFingerprint.Bytes(),
			RetentionMs:     uint64(capability.Retention / time.Millisecond),
			MaxEntries:      capability.MaxEntries,
			MaxBytes:        capability.MaxBytes,
		},
		Endpoint: &pb.ReceiptEndpoint{
			NodeId:     capability.Continuity.NodeID.Bytes(),
			Generation: capability.Continuity.Generation.Bytes(),
		},
		ServerNowUnixMs:    uint64(capability.ServerTime.UnixMilli()),
		SupportedMutations: supported,
	}
}

func testReceiptContext(
	t *testing.T,
	capability ReceiptCapability,
	count int,
	seed byte,
) ReceiptContext {
	return testReceiptContextForMutation(
		t,
		capability,
		ReceiptMutationDeleteEdge,
		count,
		seed,
	)
}

func testReceiptContextForMutation(
	t *testing.T,
	capability ReceiptCapability,
	mutation ReceiptMutationKind,
	count int,
	seed byte,
) ReceiptContext {
	t.Helper()
	entropy := make([]byte, ReceiptGroupIDSize+count*ReceiptOperationRandomSize)
	for i := range entropy {
		entropy[i] = seed + byte(i)
		if entropy[i] == 0 {
			entropy[i] = 1
		}
	}
	context, err := mintReceiptContext(capability, mutation, count, receiptIdentitySource{
		random: bytes.NewReader(entropy),
		now:    func() time.Time { return capability.ServerTime.Add(time.Second) },
	})
	if err != nil {
		t.Fatal(err)
	}
	return context
}

func testContribID(seed byte) ContribID {
	var id ContribID
	for i := range id {
		id[i] = seed + byte(i)
		if id[i] == 0 {
			id[i] = 1
		}
	}
	return id
}

func testConfirmedEdgeDeleteStatus(
	id ReceiptOperationID,
	group ReceiptGroupID,
	index, count uint32,
	existed bool,
) *pb.ReceiptStatus {
	intent := make([]byte, ReceiptIntentSHA256Size)
	intent[0] = byte(index + 1)
	return &pb.ReceiptStatus{
		OperationId: id.Bytes(),
		State:       pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED,
		Receipt: &pb.MutationReceipt{
			OperationId:    id.Bytes(),
			LogicalCallId:  group.Bytes(),
			ItemIndex:      index,
			ItemCount:      count,
			IntentSha256:   intent,
			DeadlineUnixMs: uint64(time.UnixMilli(1_700_003_600_000).UnixMilli()),
			OriginalResult: &pb.ReceiptResult{
				Result: &pb.ReceiptResult_DeleteEdgeExisted{DeleteEdgeExisted: existed},
			},
		},
	}
}

// mustLantern builds a *Lantern against a never-dialed local URL. The
// constructor performs no I/O, so this is safe for white-box tests that only
// exercise request-construction logic.
func mustLantern(t *testing.T, opts ...Option) *Lantern {
	t.Helper()
	l, err := NewLantern("http://localhost:6380", opts...)
	if err != nil {
		t.Fatalf("NewLantern: %v", err)
	}
	return l
}

type blindMutationClient struct {
	graphv1connect.LanternServiceClient
	calls       int
	failLast    bool
	addRequests []*pb.AddEdgesRequest
}

func (c *blindMutationClient) AddEdges(_ context.Context, req *connect.Request[pb.AddEdgesRequest]) (*connect.Response[pb.AddEdgesResponse], error) {
	c.calls++
	c.addRequests = append(c.addRequests, req.Msg)
	if c.calls == 3 && c.failLast {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("response lost"))
	}
	if c.calls == 2 {
		return connect.NewResponse(&pb.AddEdgesResponse{Acceptance: &pb.MutationAcceptance{Kind: pb.MutationAcceptanceKind_MUTATION_ACCEPTANCE_KIND_HANDLED_EFFECT_UNDISCLOSED}}), nil
	}
	return connect.NewResponse(&pb.AddEdgesResponse{Written: int32(len(req.Msg.Edges)), EffectiveWeights: []float32{7}}), nil
}

func (c *blindMutationClient) PutEdges(_ context.Context, req *connect.Request[pb.PutEdgesRequest]) (*connect.Response[pb.PutEdgesResponse], error) {
	c.calls++
	if c.calls == 3 && c.failLast {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("response lost"))
	}
	if c.calls == 2 {
		return connect.NewResponse(&pb.PutEdgesResponse{Acceptance: &pb.MutationAcceptance{Kind: pb.MutationAcceptanceKind_MUTATION_ACCEPTANCE_KIND_HANDLED_EFFECT_UNDISCLOSED}}), nil
	}
	return connect.NewResponse(&pb.PutEdgesResponse{Outcomes: []pb.PutOutcome{pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE}}), nil
}

func (c *blindMutationClient) DeleteEdge(context.Context, *connect.Request[pb.DeleteEdgeRequest]) (*connect.Response[pb.DeleteEdgeResponse], error) {
	c.calls++
	return connect.NewResponse(&pb.DeleteEdgeResponse{Acceptance: &pb.MutationAcceptance{Kind: pb.MutationAcceptanceKind_MUTATION_ACCEPTANCE_KIND_HANDLED_EFFECT_UNDISCLOSED}}), nil
}

func (c *blindMutationClient) DeleteEdges(_ context.Context, req *connect.Request[pb.DeleteEdgesRequest]) (*connect.Response[pb.DeleteEdgesResponse], error) {
	c.calls++
	if c.calls == 3 && c.failLast {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("response lost"))
	}
	if c.calls == 2 {
		return connect.NewResponse(&pb.DeleteEdgesResponse{Acceptance: &pb.MutationAcceptance{Kind: pb.MutationAcceptanceKind_MUTATION_ACCEPTANCE_KIND_HANDLED_EFFECT_UNDISCLOSED}}), nil
	}
	return connect.NewResponse(&pb.DeleteEdgesResponse{Deleted: 1, Existed: []bool{true}}), nil
}

func (c *blindMutationClient) PutVertices(_ context.Context, req *connect.Request[pb.PutVerticesRequest]) (*connect.Response[pb.PutVerticesResponse], error) {
	c.calls++
	if c.calls == 3 && c.failLast {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("response lost"))
	}
	if c.calls == 2 {
		return connect.NewResponse(&pb.PutVerticesResponse{Acceptance: &pb.MutationAcceptance{Kind: pb.MutationAcceptanceKind_MUTATION_ACCEPTANCE_KIND_HANDLED_EFFECT_UNDISCLOSED}}), nil
	}
	return connect.NewResponse(&pb.PutVerticesResponse{Outcomes: []pb.PutOutcome{pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE}}), nil
}

func (c *blindMutationClient) DeleteVertices(_ context.Context, req *connect.Request[pb.DeleteVerticesRequest]) (*connect.Response[pb.DeleteVerticesResponse], error) {
	c.calls++
	if c.calls == 3 && c.failLast {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("response lost"))
	}
	if c.calls == 2 {
		return connect.NewResponse(&pb.DeleteVerticesResponse{Acceptance: &pb.MutationAcceptance{Kind: pb.MutationAcceptanceKind_MUTATION_ACCEPTANCE_KIND_HANDLED_EFFECT_UNDISCLOSED}}), nil
	}
	return connect.NewResponse(&pb.DeleteVerticesResponse{Deleted: 1, Existed: []bool{true}}), nil
}

func (c *blindMutationClient) DeleteVertex(context.Context, *connect.Request[pb.DeleteVertexRequest]) (*connect.Response[pb.DeleteVertexResponse], error) {
	return connect.NewResponse(&pb.DeleteVertexResponse{Acceptance: &pb.MutationAcceptance{Kind: pb.MutationAcceptanceKind_MUTATION_ACCEPTANCE_KIND_HANDLED_EFFECT_UNDISCLOSED}}), nil
}

func (c *blindMutationClient) DeleteVerticesByPrefix(context.Context, *connect.Request[pb.DeleteVerticesByPrefixRequest]) (*connect.Response[pb.DeleteVerticesByPrefixResponse], error) {
	return connect.NewResponse(&pb.DeleteVerticesByPrefixResponse{Acceptance: &pb.MutationAcceptance{Kind: pb.MutationAcceptanceKind_MUTATION_ACCEPTANCE_KIND_HANDLED_EFFECT_UNDISCLOSED}}), nil
}

// noSleep is a RetryPolicy.sleepFn seam that returns instantly so tests never
// wait real backoff. It still honours a cancelled ctx so ctx-abort tests stay
// meaningful.
func noSleep(ctx context.Context, _ time.Duration) error { return ctx.Err() }

// fixedRand returns a RetryPolicy.randFn seam that always yields v — used to
// pin the full-jitter draw to a known point in [0,1).
func fixedRand(v float64) func() float64 { return func() float64 { return v } }
