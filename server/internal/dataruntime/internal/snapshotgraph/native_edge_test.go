package snapshotgraph

import (
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

func TestNativeEdgePartsKeepsDetachedExactFrameBudget(t *testing.T) {
	contribution := &pb.SnapshotEdgeContribution{Weight: 1, ContribId: []byte("contribution")}
	expected := &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Edge{Edge: &pb.SnapshotEdge{
		Tail: "a", Head: "b", Contributions: []*pb.SnapshotEdgeContribution{contribution, contribution},
	}}}
	exactBytes := proto.Size(expected)
	for _, limit := range []int{exactBytes - 1, exactBytes} {
		sink := &snapshotFrameSink{}
		parts := nativeEdgeParts{tail: "a", head: "b", singleFrame: true, limit: limit, emit: sink.Send}
		parts.open()
		if err := parts.add(contribution); err != nil {
			t.Fatal(err)
		}
		err := parts.add(contribution)
		if limit == exactBytes-1 {
			if connect.CodeOf(err) != connect.CodeResourceExhausted || len(sink.frames) != 0 {
				t.Fatalf("oversized detached frame emitted %d partial frames, error %v", len(sink.frames), err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := parts.send(false); err != nil {
			t.Fatal(err)
		}
		if len(sink.frames) != 1 || !proto.Equal(sink.frames[0], expected) {
			t.Fatalf("exact limit emitted %v, want one unpartitioned frame %v", sink.frames, expected)
		}
	}
}
