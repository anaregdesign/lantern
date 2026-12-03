package receiptsnapshot

import (
	"fmt"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func BenchmarkReceiptSnapshotCanonicalGraphBody(b *testing.B) {
	const n = 4096
	frames := make([]*pb.SnapshotResponse, 0, n*2)
	for i := range n {
		key := fmt.Sprintf("data:%05d", i)
		frames = append(frames, &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Vertex{Vertex: &pb.SnapshotVertex{Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_Nil{Nil: true}}}}})
	}
	for i := range n {
		key := frames[i].GetVertex().GetVertex().GetKey()
		frame := receiptSnapshotPutEdgeFrame(key, key)
		frame.GetEdge().NoEndpointCreation = true
		frames = append(frames, frame)
	}
	footer := &pb.SnapshotFooter{VertexCount: n, EdgeCount: n}
	b.ReportAllocs()
	for b.Loop() {
		if err := ValidateGraph(b.Context(), frames, nil, footer, CausalBounds{}, keyspace.Version, true); err != nil {
			b.Fatal(err)
		}
	}
}

func TestReceiptSnapshotOrderedVertexAndEdgeFloorOverlap(t *testing.T) {
	node := hlc.NodeID{1}
	older := &pb.HLCTimestamp{WallNs: 1, NodeId: node[:]}
	newer := &pb.HLCTimestamp{WallNs: 2, NodeId: node[:]}
	cutoff := hlc.Timestamp{WallNs: 2, NodeID: node}
	bounds := CausalBounds{cutoff: cutoff, originLast: map[hlc.NodeID]hlc.Timestamp{node: cutoff}}
	expired := timestamppb.New(time.Unix(1, 0))
	vertex := &pb.SnapshotVertex{Vertex: &pb.Vertex{Key: "data:a", Value: &pb.Vertex_Nil{Nil: true}}, Hlc: older}
	implicit := &pb.SnapshotVertex{Vertex: &pb.Vertex{Key: "data:b", Value: &pb.Vertex_Nil{Nil: true}}}
	vertexTombstone := &pb.SnapshotVertexTombstone{Key: "data:b", Hlc: older, Expiration: expired}
	edgeTombstone := &pb.SnapshotEdgeTombstone{Tail: "data:b", Head: "data:a", Hlc: older, Expiration: expired}
	put := receiptSnapshotPutEdgeFrame("data:a", "data:z")
	put.GetEdge().NoEndpointCreation = true
	put.GetEdge().Hlc = older
	put.GetEdge().Contributions[0].Hlc = older
	add := receiptSnapshotAddFrame("data:b", "data:a", newer, 1)
	frames := []*pb.SnapshotResponse{
		{Entry: &pb.SnapshotResponse_VertexCausalBarrier{VertexCausalBarrier: &pb.SnapshotVertexCausalBarrier{Key: "data:a", Hlc: older}}},
		{Entry: &pb.SnapshotResponse_EdgeCausalBarrier{EdgeCausalBarrier: &pb.SnapshotEdgeCausalBarrier{Tail: "data:a", Head: "data:z", Hlc: older}}},
		{Entry: &pb.SnapshotResponse_VertexTombstone{VertexTombstone: vertexTombstone}},
		{Entry: &pb.SnapshotResponse_EdgeTombstone{EdgeTombstone: edgeTombstone}},
		{Entry: &pb.SnapshotResponse_Vertex{Vertex: vertex}},
		{Entry: &pb.SnapshotResponse_Vertex{Vertex: implicit}},
		put,
		add,
	}
	footer := &pb.SnapshotFooter{
		VertexCausalBarrierCount: 1, EdgeCausalBarrierCount: 1, VertexTombstoneCount: 1, EdgeTombstoneCount: 1,
		VertexCount: 2, EdgeCount: 2,
	}
	for _, tc := range []struct {
		name string
		edit func([]*pb.SnapshotResponse)
		want string
	}{
		{"independent tombstone and live readers", nil, ""},
		{"vertex barrier and tombstone", func(f []*pb.SnapshotResponse) { f[2].GetVertexTombstone().Key = "data:a" }, "vertex causal barrier and tombstone overlap"},
		{"edge barrier and tombstone", func(f []*pb.SnapshotResponse) {
			f[3].GetEdgeTombstone().Tail, f[3].GetEdgeTombstone().Head = "data:a", "data:z"
		}, "edge causal barrier and tombstone overlap"},
		{"implicit vertex and its barrier", func(f []*pb.SnapshotResponse) { f[4].GetVertex().Hlc = newer }, "implicit vertex HLC differs from its barrier"},
		{"explicit vertex and elapsed tombstone", func(f []*pb.SnapshotResponse) { f[5].GetVertex().Hlc = newer }, "live vertex and tombstone overlap"},
		{"put and its edge barrier", func(f []*pb.SnapshotResponse) {
			f[6].GetEdge().Hlc, f[6].GetEdge().Contributions[0].Hlc = newer, newer
		}, "live edge Put floor differs from its causal barrier"},
		{"add and elapsed edge tombstone", func(f []*pb.SnapshotResponse) { f[7].GetEdge().Contributions[0].Hlc = older }, "live edge Add does not follow tombstone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := cloneReceiptSnapshotFrames(frames)
			if tc.edit != nil {
				tc.edit(body)
			}
			for _, canonical := range []bool{false, true} {
				err := ValidateGraph(t.Context(), body, nil, footer, bounds, keyspace.Version, canonical)
				if tc.want == "" && err != nil || tc.want != "" && (err == nil || err.Error() != tc.want) {
					t.Fatalf("canonical=%t: got %v, want %q", canonical, err, tc.want)
				}
			}
		})
	}
}

func BenchmarkReceiptSnapshotD4Overlap(b *testing.B) {
	for _, n := range []int{0, 32, 4096, 32768} {
		b.Run(fmt.Sprintf("tombstones-%d", n), func(b *testing.B) {
			node := hlc.NodeID{1}
			stamp := hlc.Timestamp{WallNs: 1, NodeID: node}
			bounds := CausalBounds{cutoff: stamp, originLast: map[hlc.NodeID]hlc.Timestamp{node: stamp}}
			wire := &pb.HLCTimestamp{WallNs: 1, NodeId: node[:]}
			body := make([]*pb.SnapshotResponse, 0, n+max(1, n))
			for i := range n {
				key := fmt.Sprintf("data:%06d", i)
				body = append(body, receiptSnapshotD4Frame(key, key, 1, wire))
			}
			for i := range max(1, n) {
				key := fmt.Sprintf("data:%06d", i)
				body = append(body, receiptSnapshotAddFrame(key, key, wire, 2))
			}
			footer := &pb.SnapshotFooter{EdgeContributionTombstoneCount: uint64(n), EdgeCount: uint64(max(1, n))}
			b.ReportAllocs()
			for b.Loop() {
				if err := ValidateGraph(b.Context(), body, nil, footer, bounds, keyspace.Version, true); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkReceiptSnapshotOrderedVertexEdgeFloors(b *testing.B) {
	const n = 32768
	node := hlc.NodeID{1}
	stamp := hlc.Timestamp{WallNs: 1, NodeID: node}
	wire := &pb.HLCTimestamp{WallNs: stamp.WallNs, NodeId: node[:]}
	bounds := CausalBounds{cutoff: stamp, originLast: map[hlc.NodeID]hlc.Timestamp{node: stamp}}
	until := timestamppb.New(time.Unix(2, 0))
	body := make([]*pb.SnapshotResponse, 0, 4*n)
	for i := range n {
		key := fmt.Sprintf("data:a%05d", i)
		body = append(body, &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_VertexCausalBarrier{
			VertexCausalBarrier: &pb.SnapshotVertexCausalBarrier{Key: key, Hlc: wire},
		}})
	}
	for i := range n {
		key := fmt.Sprintf("data:a%05d", i)
		body = append(body, &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_EdgeCausalBarrier{
			EdgeCausalBarrier: &pb.SnapshotEdgeCausalBarrier{Tail: key, Head: key, Hlc: wire},
		}})
	}
	for i := range n {
		key := fmt.Sprintf("data:b%05d", i)
		body = append(body, &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_VertexTombstone{
			VertexTombstone: &pb.SnapshotVertexTombstone{Key: key, Hlc: wire, Expiration: until},
		}})
	}
	for i := range n {
		key := fmt.Sprintf("data:b%05d", i)
		body = append(body, &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_EdgeTombstone{
			EdgeTombstone: &pb.SnapshotEdgeTombstone{Tail: key, Head: key, Hlc: wire, Expiration: until},
		}})
	}
	footer := &pb.SnapshotFooter{
		VertexCausalBarrierCount: n, EdgeCausalBarrierCount: n, VertexTombstoneCount: n, EdgeTombstoneCount: n,
	}
	b.ReportAllocs()
	for b.Loop() {
		if err := ValidateGraph(b.Context(), body, nil, footer, bounds, keyspace.Version, true); err != nil {
			b.Fatal(err)
		}
	}
}

func receiptSnapshotD4Frame(tail, head string, id byte, stamp *pb.HLCTimestamp) *pb.SnapshotResponse {
	contrib := graphcache.ContribID{len(graphcache.ContribID{}) - 1: id}
	return &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_EdgeContributionTombstone{
		EdgeContributionTombstone: &pb.SnapshotEdgeContributionTombstone{
			Tail: tail, Head: head, ContribId: contrib[:], Hlc: stamp,
			Expiration: timestamppb.New(time.Unix(1, 0)),
		},
	}}
}

func receiptSnapshotAddFrame(tail, head string, stamp *pb.HLCTimestamp, ids ...byte) *pb.SnapshotResponse {
	edge := &pb.SnapshotEdge{Tail: tail, Head: head, NoEndpointCreation: true}
	for _, id := range ids {
		contrib := graphcache.ContribID{len(graphcache.ContribID{}) - 1: id}
		edge.Contributions = append(edge.Contributions, &pb.SnapshotEdgeContribution{
			Weight: 1, ContribId: contrib[:], Hlc: stamp,
		})
	}
	return &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Edge{Edge: edge}}
}

func receiptSnapshotPutEdgeFrame(tail, head string) *pb.SnapshotResponse {
	return &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Edge{Edge: &pb.SnapshotEdge{
		Tail: tail,
		Head: head,
		Contributions: []*pb.SnapshotEdgeContribution{{
			Weight: 1,
		}},
	}}}
}

func cloneReceiptSnapshotFrames(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
	out := make([]*pb.SnapshotResponse, len(frames))
	for i, frame := range frames {
		if frame != nil {
			out[i] = proto.Clone(frame).(*pb.SnapshotResponse)
		}
	}
	return out
}
