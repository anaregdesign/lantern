package replay

import (
	"testing"

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

func TestRequestRetryable(t *testing.T) {
	contrib := []byte("000000000000000000000001") // 24-byte canonical id shape

	t.Run("reads and unconditional puts are retryable", func(t *testing.T) {
		reqs := []any{
			&pb.GetVertexRequest{}, &pb.GetVerticesRequest{}, &pb.GetEdgeRequest{}, &pb.GetEdgesRequest{},
			&pb.PutVertexRequest{}, &pb.PutVerticesRequest{}, &pb.PutEdgeRequest{}, &pb.PutEdgesRequest{},
			&pb.ScanVerticesRequest{}, &pb.ScanVertexKeysRequest{},
			&pb.ScanEdgesRequest{}, &pb.CountVerticesByPrefixRequest{}, &pb.SearchVerticesRequest{},
			&pb.IlluminateRequest{}, &pb.GetServerStatusRequest{}, &pb.GetReplicationStatusRequest{},
			&pb.GetReceiptCapabilityRequest{}, &pb.GetReceiptStatusRequest{}, &pb.GetReceiptStatusesRequest{},
		}
		for _, r := range reqs {
			if !AllowsRequest(r) {
				t.Errorf("AllowsRequest(%T) = false, want true", r)
			}
		}
	})

	t.Run("receipt-bearing mutations use their continuity-aware retry path", func(t *testing.T) {
		context := &pb.MutationReceiptContext{}
		if AllowsRequest(&pb.PutVertexRequest{ReceiptContext: context}) {
			t.Error("receipt-bearing PutVertex must bypass generic unary retry")
		}
		if AllowsRequest(&pb.PutVerticesRequest{ReceiptContext: context}) {
			t.Error("receipt-bearing PutVertices must bypass generic unary retry")
		}
		if AllowsRequest(&pb.DeleteVertexRequest{ReceiptContext: context}) {
			t.Error("receipt-bearing DeleteVertex must bypass generic unary retry")
		}
		if AllowsRequest(&pb.DeleteVerticesRequest{ReceiptContext: context}) {
			t.Error("receipt-bearing DeleteVertices must bypass generic unary retry")
		}
		if AllowsRequest(&pb.DeleteEdgeRequest{ReceiptContext: context}) {
			t.Error("receipt-bearing DeleteEdge must bypass generic unary retry")
		}
		if AllowsRequest(&pb.DeleteEdgesRequest{ReceiptContext: context}) {
			t.Error("receipt-bearing DeleteEdges must bypass generic unary retry")
		}
		if AllowsRequest(&pb.DeleteEdgeContributionRequest{ReceiptContext: context}) ||
			AllowsRequest(&pb.DeleteEdgeContributionsRequest{ReceiptContext: context}) {
			t.Error("receipt-bearing contribution Delete must bypass generic unary retry")
		}
		if AllowsRequest(&pb.AddEdgeRequest{
			ContribId:      contrib,
			ReceiptContext: context,
		}) {
			t.Error("receipt-bearing AddEdge must bypass generic unary retry")
		}
		if AllowsRequest(&pb.AddEdgesRequest{
			Edges:          []*pb.Edge{{Tail: "a", Head: "b"}},
			ContribIds:     [][]byte{contrib},
			ReceiptContext: context,
		}) {
			t.Error("receipt-bearing AddEdges must bypass generic unary retry")
		}
	})

	t.Run("unknown request type fails closed", func(t *testing.T) {
		if AllowsRequest(&pb.SubscribeRequest{}) {
			t.Error("streaming SubscribeRequest must not be retryable")
		}
		if AllowsRequest("not a proto") {
			t.Error("unclassified type must not be retryable")
		}
	})

	t.Run("if absent is not retried after an ambiguous response", func(t *testing.T) {
		if AllowsRequest(&pb.PutVertexRequest{IfAbsent: true}) {
			t.Error("conditional PutVertex must not be retryable")
		}
		if AllowsRequest(&pb.PutVerticesRequest{IfAbsent: true}) {
			t.Error("conditional PutVertices must not be retryable")
		}
	})

	t.Run("plain result-bearing mutations never retry", func(t *testing.T) {
		edges := []*pb.Edge{{Tail: "a", Head: "b"}}
		cases := []struct {
			name string
			req  any
		}{
			{"AddEdge without id", &pb.AddEdgeRequest{}},
			{"AddEdge with id", &pb.AddEdgeRequest{ContribId: contrib}},
			{"AddEdges without ids", &pb.AddEdgesRequest{Edges: edges}},
			{"AddEdges with ids", &pb.AddEdgesRequest{Edges: edges, ContribIds: [][]byte{contrib}}},
			{"DeleteVertex", &pb.DeleteVertexRequest{Key: "a"}},
			{"DeleteVertices", &pb.DeleteVerticesRequest{Keys: []string{"a"}}},
			{"DeleteEdge", &pb.DeleteEdgeRequest{Tail: "a", Head: "b"}},
			{"DeleteEdges", &pb.DeleteEdgesRequest{Edges: []*pb.EdgeKey{{Tail: "a", Head: "b"}}}},
			{"DeleteEdgeContribution", &pb.DeleteEdgeContributionRequest{Tail: "a", Head: "b", ContribId: contrib}},
			{"DeleteEdgeContributions", &pb.DeleteEdgeContributionsRequest{Contributions: []*pb.EdgeContributionKey{{Tail: "a", Head: "b", ContribId: contrib}}}},
			{"DeleteVerticesByPrefix capped", &pb.DeleteVerticesByPrefixRequest{Prefix: "a", Limit: 1}},
			{"DeleteVerticesByPrefix dry run", &pb.DeleteVerticesByPrefixRequest{Prefix: "a", DryRun: true}},
			{"DeleteEdgesByPrefix capped", &pb.DeleteEdgesByPrefixRequest{TailPrefix: "a", Limit: 1}},
			{"DeleteEdgesByPrefix dry run", &pb.DeleteEdgesByPrefixRequest{TailPrefix: "a", DryRun: true}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if AllowsRequest(tc.req) {
					t.Errorf("AllowsRequest(%T) = true, want false", tc.req)
				}
			})
		}
	})
}
