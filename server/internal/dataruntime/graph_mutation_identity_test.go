package dataruntime

import (
	"testing"

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

func TestGraphMutationIdentitySingleFinalBoundary(t *testing.T) {
	e := graphMutationEnvelopeFixture(t)
	m := e.GraphMutation()
	var frames []*pb.SubscribeResponse
	if err := projectMutationIdentities(m, func(f *pb.SubscribeResponse) error {
		frames = append(frames, f)
		if len(frames) == 1 {
			m.GetOp().GetGraphMutation().GetItems()[2].GetOriginal().GetAddEdge().GetEdge().Tail = "changed by caller"
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(frames) != 2 {
		t.Fatal(frames)
	}
	first, last := frames[0].GetIdentityChunk(), frames[1].GetIdentityChunk()
	if first.IsLast || !last.IsLast || first.Operation != pb.IdentityOperation_IDENTITY_OPERATION_PUT_VERTEX || last.Operation != pb.IdentityOperation_IDENTITY_OPERATION_ADD_EDGE || last.ChunkIndex != 1 || last.FirstItemIndex != 2 || first.Seq != last.Seq {
		t.Fatal(first, last)
	}
	if keys := last.GetEdgeKeys(); len(keys) != 1 || keys[0].GetTail() != "a" || keys[0].GetHead() != "b" {
		t.Fatalf("sender saw caller changes after identity extraction: %v", keys)
	}
	m = e.GraphMutation()
	m.GetOp().GetGraphMutation().Projection = nil
	frames = nil
	if err := projectMutationIdentities(m, func(f *pb.SubscribeResponse) error { frames = append(frames, f); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(frames) != 1 || !frames[0].GetIdentityChunk().IsLast || frames[0].GetIdentityChunk().Operation != pb.IdentityOperation_IDENTITY_OPERATION_RECEIPT_ONLY {
		t.Fatal(frames)
	}
}

func TestGraphMutationReadersRejectUnknownProjectionBeforeSending(t *testing.T) {
	m := graphMutationEnvelopeFixture(t).GraphMutation()
	live := m.GetOp().GetGraphMutation().GetProjection()[0].GetPutVertex().GetLive()
	valid := proto.Clone(m).(*pb.Mutation)
	if receipt, err := validateSubscribeReceiptEnvelope(m); !receipt || err != nil || !proto.Equal(m, valid) {
		t.Fatalf("receipt validation changed its borrowed input: receipt=%t, err=%v", receipt, err)
	}
	live.ProtoReflect().SetUnknown(protowire.AppendVarint(protowire.AppendTag(nil, 99, protowire.VarintType), 1))
	if _, err := validateSubscribeReceiptEnvelope(m); err == nil {
		t.Fatal("receipt validation accepted unknown projection fields")
	}
	if err := projectMutationIdentities(m, func(*pb.SubscribeResponse) error {
		t.Fatal("sent an identity from an invalid projection")
		return nil
	}); err == nil {
		t.Fatal("identity projection accepted unknown projection fields")
	}
}

func TestGraphMutationScopedChangesCurrentImageAndHiddenProgress(t *testing.T) {
	runtime, svc, _ := newActivatedReceiptService(t, 16)
	request := graphMutationTestRequest(t, runtime, 0x67)
	request.Items[0].GetPutVertex().Key = "data:orders:a"
	request.Items[1].GetPutVertex().Key = "data:private:b"
	request.Items[2].GetAddEdge().Edge.Tail = "data:orders:a"
	request.Items[2].GetAddEdge().Edge.Head = "data:private:b"
	if _, err := svc.MutateGraph(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	m := mustRetainedPayloads(t, runtime.log)[0].Op.(*graphMutationEnvelope).GraphMutation()
	current, err := svc.PutVertex(t.Context(), &pb.PutVertexRequest{Vertex: &pb.Vertex{
		Key: "data:orders:a", Value: &pb.Vertex_String_{String_: "current"},
	}})
	if err != nil || current.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		t.Fatalf("commit current logical image: %v, %v", current, err)
	}
	for _, prefix := range []string{"orders:", "invisible:"} {
		p := newChangeProjection(svc, &pb.WatchChangesRequest{Prefix: prefix, Projection: pb.ChangeProjection_CHANGE_PROJECTION_VALUE}, nil)
		var frames []*pb.WatchChangesResponse
		advanced := 0
		err := p.project(t.Context(), m, func(visible bool) ([]byte, error) {
			advanced++
			if visible != (prefix == "orders:") {
				t.Fatal("hidden progress leaked visibility")
			}
			return []byte("opaque"), nil
		}, func(f *pb.WatchChangesResponse) error { frames = append(frames, f); return nil })
		if err != nil || advanced != 1 {
			t.Fatal(advanced, err)
		}
		if prefix == "invisible:" {
			if len(frames) != 0 {
				t.Fatal("hidden-only extra frame")
			}
			continue
		}
		if len(frames) != 1 || len(frames[0].Invalidations) != 1 || string(frames[0].Cursor) != "opaque" {
			t.Fatal("private counts or positions leaked", frames)
		}
		item := frames[0].Invalidations[0]
		if item.GetVertexKey() != "orders:a" || item.GetVertex().GetString_() != "current" {
			t.Fatal("not the current logical image", item)
		}
	}
}
