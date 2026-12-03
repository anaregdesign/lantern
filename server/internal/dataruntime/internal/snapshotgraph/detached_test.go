package snapshotgraph

import (
	"bytes"
	"context"
	"encoding/hex"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"google.golang.org/protobuf/proto"
)

type snapshotFrameSink struct{ frames []*pb.SnapshotResponse }

func (s *snapshotFrameSink) Send(frame *pb.SnapshotResponse) error {
	s.frames = append(s.frames, frame)
	return nil
}

func TestSendSnapshotFramesPreservesGraphOnlyProjection(t *testing.T) {
	origin := hlc.NodeID{0x51}
	stamp := hlc.Timestamp{WallNs: time.Now().UnixNano(), NodeID: origin}
	expiration := time.Now().Add(time.Hour)
	dataExpiration := expiration.Add(-time.Minute)
	deletedID := graphcache.ContribID{3}
	cut := DetachedCut{
		CutoffPerOrigin: map[string]uint64{hex.EncodeToString(origin[:]): 4},
		CutoffHLC:       stamp,
		CutoffLocalSeq:  9,
		Barriers: graphcache.CausalBarrierSnapshot[string]{
			Vertices: []graphcache.SnapshotVertexCausalBarrier[string]{{Key: "past", HLC: stamp}},
			Edges:    []graphcache.SnapshotEdgeCausalBarrier[string]{{Tail: "old-tail", Head: "old-head", HLC: stamp}},
		},
		Tombstones: graphcache.TombstoneSnapshot[string]{
			Vertices: []graphcache.SnapshotVertexTombstone[string]{{Key: "gone", HLC: stamp, Expiration: expiration}},
			Edges:    []graphcache.SnapshotEdgeTombstone[string]{{Tail: "gone-tail", Head: "gone-head", HLC: stamp, Expiration: expiration}},
			EdgeContributions: []graphcache.SnapshotEdgeContributionTombstone[string]{{
				EdgeContributionKey: graphcache.EdgeContributionKey[string]{
					Tail: "tail", Head: "head", ContribID: deletedID,
				},
				HLC: stamp, Expiration: expiration,
			}},
		},
		Graph: graphcache.GraphSnapshot[string, *pb.Vertex]{
			Vertices: []graphcache.SnapshotVertex[string, *pb.Vertex]{
				{Key: "tail", Value: &pb.Vertex{Key: "tail"}, HLC: stamp},
				{Key: "head"},
			},
			Edges: []graphcache.SnapshotEdge[string]{{Tail: "tail", Head: "head", Contributions: []graphcache.SnapshotContribution{
				{Weight: 2, Expiration: dataExpiration, ContribID: graphcache.ContribID{1}, HLC: stamp},
				{Weight: 3, ContribID: graphcache.ContribID{2}, HLC: stamp},
			}}},
		},
	}
	graphOnly := &snapshotFrameSink{}
	if err := SendDetached(context.Background(), cut, pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, graphOnly.Send); err != nil {
		t.Fatal(err)
	}
	if len(graphOnly.frames) != 10 {
		t.Fatalf("graph-only frame count = %d, want 10", len(graphOnly.frames))
	}
	header := graphOnly.frames[0].GetHeader()
	footer := graphOnly.frames[len(graphOnly.frames)-1].GetFooter()
	if header.GetFormat() != pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1 || header.GetCutoffLocalSeq() != 9 ||
		header.GetCutoffSeqPerOrigin()[hex.EncodeToString(origin[:])] != 4 || footer.GetVertexCount() != 2 ||
		footer.GetEdgeCount() != 1 || footer.GetVertexCausalBarrierCount() != 1 || footer.GetEdgeCausalBarrierCount() != 1 ||
		footer.GetVertexTombstoneCount() != 1 || footer.GetEdgeTombstoneCount() != 1 ||
		footer.GetEdgeContributionTombstoneCount() != 1 ||
		header.GetReceiptMetadata() != nil || footer.GetActiveReceiptCount() != 0 ||
		footer.GetRetiredEpochCount() != 0 || footer.GetRetiredReceiptCount() != 0 ||
		footer.GetOriginCount() != 0 {
		t.Fatalf("graph-only header/footer drift: %+v, %+v", header, footer)
	}
	if graphOnly.frames[1].GetVertexCausalBarrier() == nil || graphOnly.frames[2].GetEdgeCausalBarrier() == nil ||
		graphOnly.frames[3].GetVertexTombstone() == nil || graphOnly.frames[4].GetEdgeTombstone() == nil ||
		graphOnly.frames[5].GetEdgeContributionTombstone() == nil ||
		graphOnly.frames[6].GetVertex() == nil || graphOnly.frames[7].GetVertex().GetVertex().GetNil() != true ||
		graphOnly.frames[8].GetEdge() == nil || graphOnly.frames[9].GetFooter() == nil {
		t.Fatalf("graph-only frame order or nil endpoint changed: %+v", graphOnly.frames)
	}
	marker := graphOnly.frames[5].GetEdgeContributionTombstone()
	if !bytes.Equal(marker.GetContribId(), deletedID[:]) ||
		!marker.GetExpiration().AsTime().Equal(expiration) {
		t.Fatalf("tombstone lost full identity or absolute D4 deadline: %+v", marker)
	}
	contributions := graphOnly.frames[8].GetEdge().GetContributions()
	if len(contributions) != 2 || !contributions[0].GetExpiration().AsTime().Equal(dataExpiration) ||
		contributions[0].GetExpiration().AsTime().Equal(marker.GetExpiration().AsTime()) ||
		contributions[1].GetExpiration() != nil {
		t.Fatalf("graph-only contribution expirations = %+v", contributions)
	}

	privateReceipt := &snapshotFrameSink{}
	if err := SendDetached(context.Background(), cut, pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT, privateReceipt.Send); err != nil {
		t.Fatal(err)
	}
	if len(privateReceipt.frames) != len(graphOnly.frames) || privateReceipt.frames[0].GetHeader().GetFormat() != pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT {
		t.Fatalf("private format changed graph frame shape: %+v", privateReceipt.frames)
	}
	for i := 1; i < len(graphOnly.frames); i++ {
		if !proto.Equal(graphOnly.frames[i], privateReceipt.frames[i]) {
			t.Fatalf("private format changed graph frame %d", i)
		}
	}
}

func TestSendSnapshotFramesDerivedAggregate(t *testing.T) {
	baseExpiration := time.Now().Add(time.Hour)
	addExpiration := baseExpiration.Add(-time.Minute)
	addHLC := hlc.Timestamp{WallNs: time.Now().UnixNano(), NodeID: hlc.NodeID{0x52}}
	addID := graphcache.ContribID{0x52}
	cut := func(weight float32) DetachedCut {
		return DetachedCut{Graph: graphcache.GraphSnapshot[string, *pb.Vertex]{
			Edges: []graphcache.SnapshotEdge[string]{{
				Tail: "tail", Head: "head",
				Contributions: []graphcache.SnapshotContribution{
					{Weight: weight, Expiration: baseExpiration, DerivedAggregate: true},
					{Weight: 7, Expiration: addExpiration, ContribID: addID, HLC: addHLC},
				},
			}},
		}}
	}
	for _, tc := range []struct {
		name   string
		weight float32
	}{
		{"positive infinity", float32(math.Inf(1))},
		{"negative infinity", float32(math.Inf(-1))},
		{"historical NaN", float32(math.NaN())},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sink := &snapshotFrameSink{}
			if err := SendDetached(context.Background(), cut(tc.weight), pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, sink.Send); err != nil {
				t.Fatal(err)
			}
			if len(sink.frames) != 3 || sink.frames[2].GetFooter().GetEdgeCount() != 1 {
				t.Fatalf("derived edge frames = %+v", sink.frames)
			}
			edge := sink.frames[1].GetEdge()
			aggregate := edge.GetDerivedAggregate()
			if aggregate == nil || len(edge.GetContributions()) != 0 ||
				math.Float32bits(aggregate.GetWeight()) != math.Float32bits(tc.weight) ||
				!aggregate.GetExpiration().AsTime().Equal(baseExpiration) ||
				len(aggregate.GetAdds()) != 1 {
				t.Fatalf("derived aggregate encoding = %+v", edge)
			}
			add := aggregate.GetAdds()[0]
			if add.GetWeight() != 7 || !add.GetExpiration().AsTime().Equal(addExpiration) ||
				!bytes.Equal(add.GetContribId(), addID[:]) ||
				add.GetHlc().GetWallNs() != addHLC.WallNs {
				t.Fatalf("independent finite Add lost identity, HLC, or TTL: %+v", add)
			}

			receipt := &snapshotFrameSink{}
			err := SendDetached(context.Background(), cut(tc.weight), pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT, receipt.Send)
			if err == nil || !strings.Contains(err.Error(), "invalid derived aggregate") || len(receipt.frames) != 1 {
				t.Fatalf("receipt Snapshot of derived aggregate = (%v, %d frames)", err, len(receipt.frames))
			}
		})
	}

	for _, tc := range []struct {
		name   string
		change func(*DetachedCut)
	}{
		{"empty live edge", func(c *DetachedCut) { c.Graph.Edges[0].Contributions = nil }},
		{"finite forged marker", func(c *DetachedCut) { c.Graph.Edges[0].Contributions[0].Weight = 7 }},
		{"marked Add identity", func(c *DetachedCut) { c.Graph.Edges[0].Contributions[0].ContribID = graphcache.ContribID{1} }},
		{"marked Add HLC", func(c *DetachedCut) { c.Graph.Edges[0].Contributions[0].HLC = addHLC }},
		{"marked edge Put floor", func(c *DetachedCut) { c.Graph.Edges[0].HLC = addHLC }},
		{"duplicate marker", func(c *DetachedCut) {
			c.Graph.Edges[0].Contributions = append(c.Graph.Edges[0].Contributions, c.Graph.Edges[0].Contributions[0])
		}},
		{"unidentified later Add", func(c *DetachedCut) { c.Graph.Edges[0].Contributions[1].ContribID = graphcache.ContribID{} }},
		{"later Add without HLC", func(c *DetachedCut) { c.Graph.Edges[0].Contributions[1].HLC = hlc.Timestamp{} }},
		{"nonfinite later source", func(c *DetachedCut) { c.Graph.Edges[0].Contributions[1].Weight = float32(math.Inf(1)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := cut(float32(math.Inf(1)))
			tc.change(&bad)
			sink := &snapshotFrameSink{}
			if err := SendDetached(context.Background(), bad, pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, sink.Send); err == nil || len(sink.frames) != 1 {
				t.Fatalf("malformed captured aggregate emitted %d frames, err=%v", len(sink.frames), err)
			}
		})
	}
}

func TestSendSnapshotFramesRejectsZeroContributionTombstoneID(t *testing.T) {
	sink := &snapshotFrameSink{}
	err := SendDetached(context.Background(), DetachedCut{
		Tombstones: graphcache.TombstoneSnapshot[string]{
			EdgeContributions: []graphcache.SnapshotEdgeContributionTombstone[string]{{
				EdgeContributionKey: graphcache.EdgeContributionKey[string]{
					Tail: "tail", Head: "head",
				},
				Expiration: time.Now().Add(time.Hour),
			}},
		},
	}, pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, sink.Send)
	if err == nil || !strings.Contains(err.Error(), "zero ContribID") ||
		len(sink.frames) != 1 || sink.frames[0].GetHeader() == nil {
		t.Fatalf("zero tombstone ID streamed as a complete Snapshot: frames=%v, err=%v", sink.frames, err)
	}
}
