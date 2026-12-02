package dataruntime

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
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
	cut := replicationSnapshotCut{
		cutoffPerOrigin: map[string]uint64{hex.EncodeToString(origin[:]): 4},
		cutoffHLC:       stamp,
		cutoffLocalSeq:  9,
		barriers: graphcache.CausalBarrierSnapshot[string]{
			Vertices: []graphcache.SnapshotVertexCausalBarrier[string]{{Key: "past", HLC: stamp}},
			Edges:    []graphcache.SnapshotEdgeCausalBarrier[string]{{Tail: "old-tail", Head: "old-head", HLC: stamp}},
		},
		tombstones: graphcache.TombstoneSnapshot[string]{
			Vertices: []graphcache.SnapshotVertexTombstone[string]{{Key: "gone", HLC: stamp, Expiration: expiration}},
			Edges:    []graphcache.SnapshotEdgeTombstone[string]{{Tail: "gone-tail", Head: "gone-head", HLC: stamp, Expiration: expiration}},
			EdgeContributions: []graphcache.SnapshotEdgeContributionTombstone[string]{{
				EdgeContributionKey: graphcache.EdgeContributionKey[string]{
					Tail: "tail", Head: "head", ContribID: deletedID,
				},
				HLC: stamp, Expiration: expiration,
			}},
		},
		graph: graphcache.GraphSnapshot[string, *pb.Vertex]{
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
	if err := sendSnapshotFrames(context.Background(), cut, pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, graphOnly); err != nil {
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
	if err := sendSnapshotFrames(context.Background(), cut, pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT, privateReceipt); err != nil {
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
	cut := func(weight float32) replicationSnapshotCut {
		return replicationSnapshotCut{graph: graphcache.GraphSnapshot[string, *pb.Vertex]{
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
			if err := sendSnapshotFrames(context.Background(), cut(tc.weight), pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, sink); err != nil {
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
			err := sendSnapshotFrames(context.Background(), cut(tc.weight), pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT, receipt)
			if err == nil || !strings.Contains(err.Error(), "invalid derived aggregate") || len(receipt.frames) != 1 {
				t.Fatalf("receipt Snapshot of derived aggregate = (%v, %d frames)", err, len(receipt.frames))
			}
		})
	}

	for _, tc := range []struct {
		name   string
		change func(*replicationSnapshotCut)
	}{
		{"empty live edge", func(c *replicationSnapshotCut) { c.graph.Edges[0].Contributions = nil }},
		{"finite forged marker", func(c *replicationSnapshotCut) { c.graph.Edges[0].Contributions[0].Weight = 7 }},
		{"marked Add identity", func(c *replicationSnapshotCut) { c.graph.Edges[0].Contributions[0].ContribID = graphcache.ContribID{1} }},
		{"marked Add HLC", func(c *replicationSnapshotCut) { c.graph.Edges[0].Contributions[0].HLC = addHLC }},
		{"marked edge Put floor", func(c *replicationSnapshotCut) { c.graph.Edges[0].HLC = addHLC }},
		{"duplicate marker", func(c *replicationSnapshotCut) {
			c.graph.Edges[0].Contributions = append(c.graph.Edges[0].Contributions, c.graph.Edges[0].Contributions[0])
		}},
		{"unidentified later Add", func(c *replicationSnapshotCut) { c.graph.Edges[0].Contributions[1].ContribID = graphcache.ContribID{} }},
		{"later Add without HLC", func(c *replicationSnapshotCut) { c.graph.Edges[0].Contributions[1].HLC = hlc.Timestamp{} }},
		{"nonfinite later source", func(c *replicationSnapshotCut) { c.graph.Edges[0].Contributions[1].Weight = float32(math.Inf(1)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := cut(float32(math.Inf(1)))
			tc.change(&bad)
			sink := &snapshotFrameSink{}
			if err := sendSnapshotFrames(context.Background(), bad, pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, sink); err == nil || len(sink.frames) != 1 {
				t.Fatalf("malformed captured aggregate emitted %d frames, err=%v", len(sink.frames), err)
			}
		})
	}
}

func TestSendSnapshotFramesRejectsZeroContributionTombstoneID(t *testing.T) {
	sink := &snapshotFrameSink{}
	err := sendSnapshotFrames(context.Background(), replicationSnapshotCut{
		tombstones: graphcache.TombstoneSnapshot[string]{
			EdgeContributions: []graphcache.SnapshotEdgeContributionTombstone[string]{{
				EdgeContributionKey: graphcache.EdgeContributionKey[string]{
					Tail: "tail", Head: "head",
				},
				Expiration: time.Now().Add(time.Hour),
			}},
		},
	}, pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, sink)
	if err == nil || !strings.Contains(err.Error(), "zero ContribID") ||
		len(sink.frames) != 1 || sink.frames[0].GetHeader() == nil {
		t.Fatalf("zero tombstone ID streamed as a complete Snapshot: frames=%v, err=%v", sink.frames, err)
	}
}

func receiptSnapshotTestCapture(t *testing.T, withReceipt, withGraph bool) (ReceiptWholeStateCapture, mutationreceipt.Config) {
	t.Helper()
	issued := time.Date(2026, 9, 25, 1, 0, 0, 0, time.UTC)
	policy := mutationreceipt.Config{
		Epoch: mutationreceipt.Epoch{0x61}, Retention: time.Hour,
		MaxEntries: 8, MaxBytes: 1 << 20,
	}
	store, err := mutationreceipt.New(policy)
	if err != nil {
		t.Fatal(err)
	}
	if withReceipt {
		id, err := mutationreceipt.NewID(policy.Epoch, issued, [24]byte{0x62})
		if err != nil {
			t.Fatal(err)
		}
		intent := mutationreceipt.Intent{
			ID: id, Group: mutationreceipt.GroupID{0x63}, Count: 1,
			Kind: mutationreceipt.AddEdge, Digest: mutationreceipt.IntentDigest([]byte("snapshot-add")),
			HasContrib: true, ContribID: mutationreceipt.ContribID{0x64},
		}
		tx, err := store.Begin(issued)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Abort()
		if class, _, err := tx.Classify([]mutationreceipt.Intent{intent}); err != nil || class != mutationreceipt.Fresh {
			t.Fatalf("Classify = %v, %v", class, err)
		}
		if err := tx.Reserve([][]byte{{0xde, 0xad}}); err != nil {
			t.Fatal(err)
		}
		if err := tx.Stage(); err != nil {
			t.Fatal(err)
		}
		tx.Commit()
	}
	receipts, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	policy.ClockHighWater = receipts.ClockHighWater()
	retired, err := newEmptyRetiredCatalogSnapshot(policy, receipts.ClockHighWaterMillis)
	if err != nil {
		t.Fatal(err)
	}

	origin := hlc.NodeID{0x65}
	stamp := hlc.Timestamp{WallNs: issued.Add(time.Minute).UnixNano(), Logical: 2, NodeID: origin}
	cut := replicationSnapshotCut{
		cutoffPerOrigin: map[string]uint64{hex.EncodeToString(origin[:]): 7},
		cutoffHLC:       stamp,
		cutoffLocalSeq:  11,
	}
	if withGraph {
		cut.graph.Vertices = []graphcache.SnapshotVertex[string, *pb.Vertex]{{
			Key: "live", Value: &pb.Vertex{
				Key:   "live",
				Value: &pb.Vertex_Nil{Nil: true},
			}, HLC: stamp,
		}}
	}
	graph := &snapshotFrameSink{}
	if err := sendSnapshotFrames(context.Background(), cut, pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT, graph); err != nil {
		t.Fatal(err)
	}
	return ReceiptWholeStateCapture{
		Graph: graph.frames, Receipts: receipts, Retired: retired, Policy: policy,
		Origins: []OriginState{{Origin: origin, LastSeq: 7, LastHLC: stamp}},
	}, policy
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

func receiptSnapshotPutEdgeFrame(tail, head string) *pb.SnapshotResponse {
	return &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Edge{Edge: &pb.SnapshotEdge{
		Tail: tail,
		Head: head,
		Contributions: []*pb.SnapshotEdgeContribution{{
			Weight: 1,
		}},
	}}}
}

func receiptSnapshotTestRetiredMember(
	t *testing.T,
	epoch mutationreceipt.Epoch,
	highWater time.Time,
	nonce byte,
) mutationreceipt.RetiredEpochSnapshot {
	t.Helper()
	policy := mutationreceipt.Config{
		Epoch: epoch, Retention: 2 * time.Hour, MaxEntries: 8, MaxBytes: 1 << 20,
		ClockHighWater: highWater,
	}
	store, err := mutationreceipt.New(policy)
	if err != nil {
		t.Fatal(err)
	}
	id, err := mutationreceipt.NewID(epoch, highWater, [24]byte{nonce})
	if err != nil {
		t.Fatal(err)
	}
	intent := mutationreceipt.Intent{
		ID: id, Group: mutationreceipt.GroupID{nonce}, Count: 1,
		Kind:   mutationreceipt.PutVertex,
		Digest: mutationreceipt.IntentDigest([]byte{nonce}),
	}
	tx, err := store.Begin(highWater)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()
	if class, _, err := tx.Classify([]mutationreceipt.Intent{intent}); err != nil ||
		class != mutationreceipt.Fresh {
		t.Fatalf("Classify retired receipt = (%v, %v)", class, err)
	}
	if err := tx.Reserve([][]byte{{nonce}}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Stage(); err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	state, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	return mutationreceipt.RetiredEpochSnapshot{
		Policy: mutationreceipt.RetiredEpochPolicy{
			Epoch: epoch, Retention: policy.Retention,
			MaxEntries: policy.MaxEntries, MaxBytes: policy.MaxBytes,
		},
		State: state,
	}
}

func receiptSnapshotTestCaptureWithRetired(t *testing.T) (ReceiptWholeStateCapture, mutationreceipt.Config) {
	t.Helper()
	capture, policy := receiptSnapshotTestCapture(t, true, true)
	highWater := capture.Receipts.ClockHighWater()
	capture.Retired = mutationreceipt.RetiredCatalogSnapshot{
		Version:              1,
		ClockHighWaterMillis: capture.Receipts.ClockHighWaterMillis,
		Epochs: []mutationreceipt.RetiredEpochSnapshot{
			receiptSnapshotTestRetiredMember(t, mutationreceipt.Epoch{0x11}, highWater, 0x12),
			receiptSnapshotTestRetiredMember(t, mutationreceipt.Epoch{0x41}, highWater, 0x42),
		},
	}
	if _, err := mutationreceipt.NewRetiredCatalogFromSnapshot(
		receiptSnapshotTestCatalogConfig(capture),
		capture.Retired,
	); err != nil {
		t.Fatalf("retired fixture: %v", err)
	}
	return capture, policy
}

func receiptSnapshotTestCatalogConfig(capture ReceiptWholeStateCapture) mutationreceipt.RetiredCatalogConfig {
	return mutationreceipt.RetiredCatalogConfig{
		ActiveEpoch:    capture.Policy.Epoch,
		MaxEntries:     capture.Policy.MaxEntries,
		MaxBytes:       capture.Policy.MaxBytes,
		ClockHighWater: capture.Receipts.ClockHighWater(),
	}
}

func TestPrepareReceiptSnapshotFramesCarriesCompleteDeterministicCut(t *testing.T) {
	capture, policy := receiptSnapshotTestCapture(t, true, true)
	frames, err := PrepareReceiptSnapshotFrames(capture, policy)
	if err != nil {
		t.Fatal(err)
	}
	if len(frames) != 4 {
		t.Fatalf("frame count = %d, want header/receipt/vertex/footer", len(frames))
	}
	header := frames[0].GetHeader()
	metadata := header.GetReceiptMetadata()
	wirePolicy := metadata.GetActivePolicy()
	row := frames[1].GetReceipt()
	footer := frames[3].GetFooter()
	if header.GetFormat() != pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT ||
		!bytes.Equal(wirePolicy.GetDeploymentEpoch(), capture.Receipts.Epoch[:]) ||
		!bytes.Equal(wirePolicy.GetFingerprint(), capture.Receipts.PolicyFingerprint[:]) ||
		wirePolicy.GetRetentionMs() != uint64(policy.Retention/time.Millisecond) ||
		wirePolicy.GetMaxEntries() != uint64(policy.MaxEntries) ||
		wirePolicy.GetMaxBytes() != policy.MaxBytes ||
		metadata.GetClockHighWaterUnixMs() != uint64(capture.Receipts.ClockHighWaterMillis) ||
		len(metadata.GetOriginCutoffs()) != 1 ||
		metadata.GetOriginCutoffs()[0].GetLastSeq() != 7 ||
		header.GetCutoffLocalSeq() != 11 {
		t.Fatalf("receipt header lost policy or cutoff metadata: %+v", header)
	}
	if row == nil ||
		row.GetKind() != pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_ADD_EDGE ||
		!bytes.Equal(row.GetOriginalResult(), []byte{0xde, 0xad}) ||
		len(row.GetOperationId()) != 49 || len(row.GetLogicalCallId()) != 16 ||
		len(row.GetIntentSha256()) != 32 ||
		len(row.GetContribution().GetContributionId()) != 24 {
		t.Fatalf("receipt row lost Store state: %+v", row)
	}
	if frames[2].GetVertex().GetVertex().GetKey() != "live" ||
		footer.GetActiveReceiptCount() != 1 || footer.GetRetiredEpochCount() != 0 ||
		footer.GetRetiredReceiptCount() != 0 || footer.GetOriginCount() != 1 ||
		footer.GetVertexCount() != 1 {
		t.Fatalf("receipt body/footer drift: %+v", frames)
	}

	again, err := PrepareReceiptSnapshotFrames(capture, policy)
	if err != nil {
		t.Fatal(err)
	}
	marshal := proto.MarshalOptions{Deterministic: true}
	for i := range frames {
		first, err := marshal.Marshal(frames[i])
		if err != nil {
			t.Fatal(err)
		}
		second, err := marshal.Marshal(again[i])
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(first, second) {
			t.Fatalf("frame %d is not deterministic", i)
		}
	}
}

func TestReceiptSnapshotFrameCapacity(t *testing.T) {
	maxInt := int(^uint(0) >> 1)
	tests := []struct {
		name        string
		graphFrames int
		receiptRows int
		want        int
		wantErr     bool
	}{
		{name: "valid", graphFrames: 2, receiptRows: 3, want: 5},
		{name: "exact platform maximum", graphFrames: maxInt - 1, receiptRows: 1, want: maxInt},
		{name: "overflow", graphFrames: maxInt, receiptRows: 1, wantErr: true},
		{name: "negative graph count", graphFrames: -1, wantErr: true},
		{name: "negative receipt count", receiptRows: -1, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := receiptSnapshotFrameCapacity(tt.graphFrames, tt.receiptRows)
			if tt.wantErr {
				if err == nil {
					t.Fatal("receiptSnapshotFrameCapacity() error = nil, want non-nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("receiptSnapshotFrameCapacity() error = %v", err)
			}
			if got != tt.want {
				t.Fatalf("receiptSnapshotFrameCapacity() = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestReceiptSnapshotRetiredCatalogRoundTrip(t *testing.T) {
	capture, policy := receiptSnapshotTestCaptureWithRetired(t)
	frames, err := PrepareReceiptSnapshotFrames(capture, policy)
	if err != nil {
		t.Fatal(err)
	}
	metadata := frames[0].GetHeader().GetReceiptMetadata()
	footer := frames[len(frames)-1].GetFooter()
	if len(metadata.GetRetiredPolicies()) != 2 ||
		!bytes.Equal(metadata.GetRetiredPolicies()[0].GetDeploymentEpoch(), capture.Retired.Epochs[0].Policy.Epoch[:]) ||
		!bytes.Equal(metadata.GetRetiredPolicies()[1].GetDeploymentEpoch(), capture.Retired.Epochs[1].Policy.Epoch[:]) ||
		footer.GetActiveReceiptCount() != 1 ||
		footer.GetRetiredEpochCount() != 2 ||
		footer.GetRetiredReceiptCount() != 2 ||
		footer.GetOriginCount() != 1 {
		t.Fatalf("retired receipt metadata/footer = %+v / %+v", metadata, footer)
	}
	var ids [][]byte
	for _, frame := range frames[1:] {
		if row := frame.GetReceipt(); row != nil {
			ids = append(ids, row.GetOperationId())
		}
	}
	if len(ids) != 3 ||
		bytes.Compare(ids[0], ids[1]) >= 0 ||
		bytes.Compare(ids[1], ids[2]) >= 0 {
		t.Fatalf("receipt row order = %x", ids)
	}
	decoded, err := DecodeReceiptSnapshotFrames(
		frames,
		policy,
		receiptSnapshotTestCatalogConfig(capture),
	)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded.Retired, capture.Retired) {
		t.Fatalf("decoded retired catalog = %+v", decoded.Retired)
	}
}

func TestReceiptSnapshotCanonicalizesGraphOrderAndRejectsReordering(t *testing.T) {
	capture, policy := receiptSnapshotTestCapture(t, true, true)
	second := proto.Clone(capture.Graph[1]).(*pb.SnapshotResponse)
	second.GetVertex().Vertex.Key = "aaa"
	capture.Graph = insertReceiptSnapshotFrames(
		capture.Graph,
		len(capture.Graph)-1,
		second,
	)
	capture.Graph[len(capture.Graph)-1].GetFooter().VertexCount++
	frames, err := PrepareReceiptSnapshotFrames(capture, policy)
	if err != nil {
		t.Fatal(err)
	}
	if frames[2].GetVertex().GetVertex().GetKey() != "aaa" ||
		frames[3].GetVertex().GetVertex().GetKey() != "live" {
		t.Fatalf("canonical graph order = %+v", frames[2:4])
	}
	frames[2], frames[3] = frames[3], frames[2]
	if _, err := DecodeReceiptSnapshotFrames(
		frames,
		policy,
		receiptSnapshotTestCatalogConfig(capture),
	); err == nil {
		t.Fatal("noncanonical graph order was accepted")
	}
}

func receiptSnapshotContributionTombstoneCapture(t *testing.T) (ReceiptWholeStateCapture, mutationreceipt.Config) {
	t.Helper()
	capture, policy := receiptSnapshotTestCapture(t, true, true)
	stamp := capture.Graph[0].GetHeader().GetCutoffHlc()
	deadline := timestamppb.New(time.Now().Add(3 * time.Hour))
	ids := []graphcache.ContribID{{1}, {3}}
	for _, id := range ids {
		capture.Graph = insertReceiptSnapshotFrames(capture.Graph, 1,
			&pb.SnapshotResponse{Entry: &pb.SnapshotResponse_EdgeContributionTombstone{
				EdgeContributionTombstone: &pb.SnapshotEdgeContributionTombstone{
					Tail: "live", Head: "live",
					ContribId:  append([]byte(nil), id[:]...),
					Hlc:        proto.Clone(stamp).(*pb.HLCTimestamp),
					Expiration: proto.Clone(deadline).(*timestamppb.Timestamp),
				},
			}},
		)
		capture.Graph[len(capture.Graph)-1].GetFooter().EdgeContributionTombstoneCount++
	}
	liveID := graphcache.ContribID{2}
	capture.Graph = insertReceiptSnapshotFrames(capture.Graph, len(capture.Graph)-1,
		&pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Edge{Edge: &pb.SnapshotEdge{
			Tail: "live", Head: "live", Contributions: []*pb.SnapshotEdgeContribution{{
				Weight: 4, ContribId: liveID[:],
				Hlc:        proto.Clone(stamp).(*pb.HLCTimestamp),
				Expiration: timestamppb.New(deadline.AsTime().Add(-time.Hour)),
			}},
		}}},
	)
	capture.Graph[len(capture.Graph)-1].GetFooter().EdgeCount++
	return capture, policy
}

func TestReceiptSnapshotContributionTombstonesCanonicalAndLossless(t *testing.T) {
	capture, policy := receiptSnapshotContributionTombstoneCapture(t)
	frames, err := PrepareReceiptSnapshotFrames(capture, policy)
	if err != nil {
		t.Fatal(err)
	}
	if len(frames) != 7 || frames[1].GetReceipt() == nil ||
		frames[2].GetEdgeContributionTombstone() == nil ||
		frames[3].GetEdgeContributionTombstone() == nil ||
		frames[4].GetVertex() == nil || frames[5].GetEdge() == nil ||
		frames[6].GetFooter().GetEdgeContributionTombstoneCount() != 2 {
		t.Fatalf("receipt/tombstone/vertex/edge/footer framing = %+v", frames)
	}
	if frames[2].GetEdgeContributionTombstone().GetContribId()[0] != 1 ||
		frames[3].GetEdgeContributionTombstone().GetContribId()[0] != 3 {
		t.Fatalf("per-ID tombstones are not sorted by the full triple: %+v", frames[2:4])
	}
	decoded, err := DecodeReceiptSnapshotFrames(frames, policy, receiptSnapshotTestCatalogConfig(capture))
	if err != nil {
		t.Fatal(err)
	}
	if len(decoded.Graph) != 6 ||
		decoded.Graph[len(decoded.Graph)-1].GetFooter().GetEdgeContributionTombstoneCount() != 2 {
		t.Fatalf("decoded graph lost per-ID tombstone count: %+v", decoded.Graph)
	}
	deadline := decoded.Graph[1].GetEdgeContributionTombstone().GetExpiration().AsTime()
	dataExpiration := decoded.Graph[4].GetEdge().GetContributions()[0].GetExpiration().AsTime()
	if !deadline.After(dataExpiration) ||
		!proto.Equal(decoded.Graph[1], frames[2]) || !proto.Equal(decoded.Graph[2], frames[3]) {
		t.Fatalf("D4 deadline confused with edge data expiration or identity: %v, %v", deadline, dataExpiration)
	}

	reordered := cloneReceiptSnapshotFrames(frames)
	reordered[2], reordered[3] = reordered[3], reordered[2]
	if _, err := DecodeReceiptSnapshotFrames(reordered, policy, receiptSnapshotTestCatalogConfig(capture)); err == nil ||
		!strings.Contains(err.Error(), "strict canonical order") {
		t.Fatalf("unsorted per-ID tombstones accepted: %v", err)
	}
}

func TestReceiptSnapshotRejectsMalformedContributionTombstones(t *testing.T) {
	capture, policy := receiptSnapshotContributionTombstoneCapture(t)
	valid, err := PrepareReceiptSnapshotFrames(capture, policy)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		mutate func([]*pb.SnapshotResponse)
		want   string
	}{
		{"missing ID", func(frames []*pb.SnapshotResponse) {
			frames[2].GetEdgeContributionTombstone().ContribId = nil
		}, "invalid edge contribution tombstone"},
		{"short ID", func(frames []*pb.SnapshotResponse) {
			frames[2].GetEdgeContributionTombstone().ContribId = []byte{1}
		}, "invalid edge contribution tombstone"},
		{"zero ID", func(frames []*pb.SnapshotResponse) {
			frames[2].GetEdgeContributionTombstone().ContribId = make([]byte, 24)
		}, "zero edge contribution tombstone ContribID"},
		{"missing HLC", func(frames []*pb.SnapshotResponse) {
			frames[2].GetEdgeContributionTombstone().Hlc = nil
		}, "invalid edge contribution tombstone"},
		{"unknown origin", func(frames []*pb.SnapshotResponse) {
			frames[2].GetEdgeContributionTombstone().Hlc.NodeId[0]++
		}, "invalid edge contribution tombstone"},
		{"beyond cutoff", func(frames []*pb.SnapshotResponse) {
			frames[2].GetEdgeContributionTombstone().Hlc.WallNs++
		}, "invalid edge contribution tombstone"},
		{"beyond origin frontier", func(frames []*pb.SnapshotResponse) {
			frames[0].GetHeader().GetReceiptMetadata().OriginCutoffs[0].LastHlc.WallNs--
		}, "invalid edge contribution tombstone"},
		{"missing D4 deadline", func(frames []*pb.SnapshotResponse) {
			frames[2].GetEdgeContributionTombstone().Expiration = nil
		}, "invalid edge contribution tombstone"},
		{"invalid D4 deadline", func(frames []*pb.SnapshotResponse) {
			frames[2].GetEdgeContributionTombstone().Expiration = &timestamppb.Timestamp{Seconds: 253402300800}
		}, "invalid edge contribution tombstone"},
		{"zero D4 deadline", func(frames []*pb.SnapshotResponse) {
			frames[2].GetEdgeContributionTombstone().Expiration = timestamppb.New(time.Unix(0, 0))
		}, "invalid edge contribution tombstone"},
		{"footer count mismatch", func(frames []*pb.SnapshotResponse) {
			frames[len(frames)-1].GetFooter().EdgeContributionTombstoneCount++
		}, "footer count mismatch"},
		{"live Add overlaps older tombstone", func(frames []*pb.SnapshotResponse) {
			id := frames[5].GetEdge().GetContributions()[0].GetContribId()
			frames[2].GetEdgeContributionTombstone().ContribId = append([]byte(nil), id...)
			frames[2].GetEdgeContributionTombstone().Hlc.WallNs--
		}, "live edge Add and contribution tombstone overlap"},
		{"tombstone after vertex", func(frames []*pb.SnapshotResponse) {
			frames[3], frames[4] = frames[4], frames[3]
		}, "malformed or reordered"},
		{"nil tombstone oneof", func(frames []*pb.SnapshotResponse) {
			frames[2].Entry = &pb.SnapshotResponse_EdgeContributionTombstone{}
		}, "nil or unknown oneof"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frames := cloneReceiptSnapshotFrames(valid)
			tc.mutate(frames)
			if _, err := DecodeReceiptSnapshotFrames(
				frames, policy, receiptSnapshotTestCatalogConfig(capture),
			); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("invalid per-ID tombstone accepted or wrong error: %v, want %q", err, tc.want)
			}
		})
	}
	duplicate := cloneReceiptSnapshotFrames(capture.Graph)
	markers := []*pb.SnapshotEdgeContributionTombstone{}
	for _, frame := range duplicate {
		if marker := frame.GetEdgeContributionTombstone(); marker != nil {
			markers = append(markers, marker)
		}
	}
	markers[1].ContribId = append([]byte(nil), markers[0].GetContribId()...)
	if err := ValidateReceiptSnapshotGraphCapture(duplicate, capture.Origins); err == nil ||
		!strings.Contains(err.Error(), "duplicate edge contribution tombstone") {
		t.Fatalf("duplicate IDs under same edge accepted by unordered archive validator: %v", err)
	}
}

func TestReceiptSnapshotDeleteContributionReceiptPreservesFalse(t *testing.T) {
	capture, policy := receiptSnapshotTestCapture(t, true, false)
	row := &capture.Receipts.Receipts[0]
	row.Kind = mutationreceipt.DeleteEdgeContribution
	row.Result = []byte{0}
	row.HasContrib = false
	row.ContribID = mutationreceipt.ContribID{}
	frames, err := PrepareReceiptSnapshotFrames(capture, policy)
	if err != nil {
		t.Fatal(err)
	}
	if frames[1].GetReceipt().GetKind() != pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_DELETE_EDGE_CONTRIBUTION ||
		frames[1].GetReceipt().GetContribution() != nil ||
		!bytes.Equal(frames[1].GetReceipt().GetOriginalResult(), []byte{0}) {
		t.Fatalf("Delete contribution no-op receipt changed: %+v", frames[1].GetReceipt())
	}
	decoded, err := DecodeReceiptSnapshotFrames(frames, policy, receiptSnapshotTestCatalogConfig(capture))
	if err != nil {
		t.Fatal(err)
	}
	if got := decoded.Receipts.Receipts[0]; got.Kind != mutationreceipt.DeleteEdgeContribution ||
		got.HasContrib || !bytes.Equal(got.Result, []byte{0}) {
		t.Fatalf("Delete contribution no-op result disappeared: %+v", got)
	}
}

func TestReceiptSnapshotCreateEdgePreservesOriginalOutcome(t *testing.T) {
	capture, policy := receiptSnapshotTestCapture(t, true, false)
	row := &capture.Receipts.Receipts[0]
	row.Kind = mutationreceipt.CreateEdge
	row.HasContrib = false
	row.ContribID = mutationreceipt.ContribID{}
	row.Result = []byte{byte(pb.CreateEdgeOutcome_CREATE_EDGE_OUTCOME_CREATED_AND_LIVE)}
	frames, err := PrepareReceiptSnapshotFrames(capture, policy)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeReceiptSnapshotFrames(frames, policy, receiptSnapshotTestCatalogConfig(capture))
	if err != nil {
		t.Fatal(err)
	}
	got := decoded.Receipts.Receipts[0]
	if got.Kind != row.Kind || got.ID != row.ID || !bytes.Equal(got.Result, row.Result) {
		t.Fatalf("Create receipt round trip = %+v", got)
	}
}

func TestReceiptSnapshotRejectsMalformedRetiredEvidence(t *testing.T) {
	capture, policy := receiptSnapshotTestCaptureWithRetired(t)
	valid, err := PrepareReceiptSnapshotFrames(capture, policy)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		mutate func([]*pb.SnapshotResponse)
	}{
		{"retired policy order", func(frames []*pb.SnapshotResponse) {
			policies := frames[0].GetHeader().GetReceiptMetadata().RetiredPolicies
			policies[0], policies[1] = policies[1], policies[0]
		}},
		{"retired row order", func(frames []*pb.SnapshotResponse) {
			frames[1], frames[2] = frames[2], frames[1]
		}},
		{"retired policy fingerprint", func(frames []*pb.SnapshotResponse) {
			frames[0].GetHeader().GetReceiptMetadata().RetiredPolicies[0].Fingerprint[0] ^= 1
		}},
		{"active epoch contamination", func(frames []*pb.SnapshotResponse) {
			frames[0].GetHeader().GetReceiptMetadata().RetiredPolicies[0].DeploymentEpoch =
				append([]byte(nil), policy.Epoch[:]...)
		}},
		{"duplicate retired epoch", func(frames []*pb.SnapshotResponse) {
			frames[0].GetHeader().GetReceiptMetadata().RetiredPolicies[1] =
				proto.Clone(frames[0].GetHeader().GetReceiptMetadata().RetiredPolicies[0]).(*pb.ReceiptPolicy)
		}},
		{"retired epoch count", func(frames []*pb.SnapshotResponse) {
			frames[len(frames)-1].GetFooter().RetiredEpochCount++
		}},
		{"retired receipt count", func(frames []*pb.SnapshotResponse) {
			frames[len(frames)-1].GetFooter().RetiredReceiptCount++
		}},
		{"unknown retired policy field", func(frames []*pb.SnapshotResponse) {
			frames[0].GetHeader().GetReceiptMetadata().RetiredPolicies[0].ProtoReflect().
				SetUnknown([]byte{0xa0, 0x06, 0x01})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frames := cloneReceiptSnapshotFrames(valid)
			tc.mutate(frames)
			if _, err := DecodeReceiptSnapshotFrames(
				frames,
				policy,
				receiptSnapshotTestCatalogConfig(capture),
			); err == nil {
				t.Fatal("malformed retired receipt evidence was accepted")
			}
		})
	}
	t.Run("independent retired receive capacity", func(t *testing.T) {
		receiver := receiptSnapshotTestCatalogConfig(capture)
		receiver.MaxEntries = 1
		if _, err := DecodeReceiptSnapshotFrames(valid, policy, receiver); !errors.Is(err, mutationreceipt.ErrRetiredCatalogCapacity) {
			t.Fatalf("received two retired epochs within a one-entry budget: %v", err)
		}
	})
}

func TestDecodeReceiptSnapshotFramesReturnsDetachedArchiveCapture(t *testing.T) {
	want, policy := receiptSnapshotTestCapture(t, true, true)
	frames, err := PrepareReceiptSnapshotFrames(want, policy)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeReceiptSnapshotFrames(
		frames,
		policy,
		receiptSnapshotTestCatalogConfig(want),
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(decoded.Graph) != len(want.Graph) ||
		decoded.Graph[0].GetHeader().GetReceiptMetadata() != nil ||
		decoded.Graph[len(decoded.Graph)-1].GetFooter().GetActiveReceiptCount() != 0 ||
		decoded.Graph[len(decoded.Graph)-1].GetFooter().GetOriginCount() != 0 ||
		len(decoded.Receipts.Receipts) != 1 ||
		len(decoded.Origins) != 1 ||
		decoded.Policy.Epoch != policy.Epoch ||
		decoded.Policy.ClockHighWater.UnixMilli() != decoded.Receipts.ClockHighWaterMillis {
		t.Fatalf("decoded receipt Snapshot capture = %+v", decoded)
	}
	for i := range want.Graph {
		if !proto.Equal(decoded.Graph[i], want.Graph[i]) {
			t.Fatalf("decoded graph frame %d differs from archive capture", i)
		}
	}
	frames[0].GetHeader().CutoffLocalSeq++
	frames[1].GetReceipt().OriginalResult[0] ^= 1
	frames[2].GetVertex().GetVertex().Key = "mutated"
	if decoded.Graph[0].GetHeader().GetCutoffLocalSeq() != 11 ||
		decoded.Receipts.Receipts[0].Result[0] != 0xde ||
		decoded.Graph[1].GetVertex().GetVertex().GetKey() != "live" {
		t.Fatal("decoded receipt Snapshot capture aliases input frames")
	}
}

func TestReceiptSnapshotPreservesUnsetVertexValue(t *testing.T) {
	capture, policy := receiptSnapshotTestCapture(t, true, true)
	vertex := capture.Graph[1].GetVertex().GetVertex()
	vertex.Value = nil
	frames, err := PrepareReceiptSnapshotFrames(capture, policy)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeReceiptSnapshotFrames(frames, policy, receiptSnapshotTestCatalogConfig(capture))
	if err != nil {
		t.Fatal(err)
	}
	got := decoded.Graph[1].GetVertex().GetVertex()
	if got == nil || got.GetValue() != nil || !proto.Equal(got, vertex) {
		t.Fatalf("receipt Snapshot changed the unset Vertex value: %v, want %v", got, vertex)
	}
}

func TestDecodeOwnedReceiptSnapshotFramesReusesGraphBodies(t *testing.T) {
	want, policy := receiptSnapshotTestCapture(t, true, true)
	frames, err := PrepareReceiptSnapshotFrames(want, policy)
	if err != nil {
		t.Fatal(err)
	}
	retired := receiptSnapshotTestCatalogConfig(want)
	wireHeader, wireBody, wireFooter := frames[0], frames[2], frames[3]
	owned, err := DecodeOwnedReceiptSnapshotFrames(t.Context(), frames, policy, retired)
	if err != nil {
		t.Fatal(err)
	}
	if &owned.Graph[0] != &frames[1] || cap(owned.Graph) != len(owned.Graph) ||
		owned.Graph[1] != wireBody || frames[0] != nil {
		t.Fatal("receiver did not reuse the owned frame slice and release the receipt envelope")
	}
	if owned.Graph[0] == wireHeader || owned.Graph[2] == wireFooter ||
		wireHeader.GetHeader().GetReceiptMetadata() == nil ||
		wireFooter.GetFooter().GetActiveReceiptCount() != 1 {
		t.Fatal("receipt frame objects were changed when detaching the graph")
	}
	for i := range want.Graph {
		if !proto.Equal(owned.Graph[i], want.Graph[i]) {
			t.Fatalf("owned graph frame %d differs from archive capture", i)
		}
	}
	t.Run("failed validation preserves wire frame ownership", func(t *testing.T) {
		frames, err := PrepareReceiptSnapshotFrames(want, policy)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := DecodeOwnedReceiptSnapshotFrames(ctx, frames, policy, retired); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled receiver decode was not stopped: %v", err)
		}
		header, body, footer := frames[0], frames[2], frames[3]
		footer.GetFooter().VertexCount++
		if _, err := DecodeOwnedReceiptSnapshotFrames(t.Context(), frames, policy, retired); err == nil {
			t.Fatal("inconsistent footer was accepted")
		}
		if frames[0] != header || frames[2] != body || frames[3] != footer || frames[1].GetReceipt() == nil {
			t.Fatal("a failed decode consumed wire frame ownership")
		}
	})
}

func TestReceiptSnapshotVertexInheritsExactBarrier(t *testing.T) {
	capture, policy := receiptSnapshotTestCapture(t, false, true)
	vertex := capture.Graph[1].GetVertex()
	stamp := proto.CloneOf(vertex.GetHlc())
	barrier := &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_VertexCausalBarrier{
		VertexCausalBarrier: &pb.SnapshotVertexCausalBarrier{Key: vertex.GetVertex().GetKey(), Hlc: stamp},
	}}
	capture.Graph = insertReceiptSnapshotFrames(capture.Graph, 1, barrier)
	capture.Graph[len(capture.Graph)-1].GetFooter().VertexCausalBarrierCount++
	wire, err := PrepareReceiptSnapshotFrames(capture, policy)
	if err != nil {
		t.Fatal(err)
	}
	retired := receiptSnapshotTestCatalogConfig(capture)
	if _, err := DecodeOwnedReceiptSnapshotFrames(t.Context(), cloneReceiptSnapshotFrames(wire), policy, retired); err != nil {
		t.Fatalf("equal inherited HLC rejected: %v", err)
	}
	for _, f := range wire {
		if floor := f.GetVertexCausalBarrier(); floor != nil {
			floor.Hlc.WallNs--
		}
	}
	if got, err := DecodeOwnedReceiptSnapshotFrames(t.Context(), wire, policy, retired); err == nil || len(got.Graph) != 0 {
		t.Fatalf("newer Vertex HLC produced %d frames: %v", len(got.Graph), err)
	}
}

func TestPrepareReceiptSnapshotFramesReceiptOnlyAndZeroRows(t *testing.T) {
	for _, tc := range []struct {
		name         string
		withReceipt  bool
		wantFrames   int
		wantReceipts uint64
	}{
		{"receipt only", true, 3, 1},
		{"zero rows", false, 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capture, policy := receiptSnapshotTestCapture(t, tc.withReceipt, false)
			frames, err := PrepareReceiptSnapshotFrames(capture, policy)
			if err != nil {
				t.Fatal(err)
			}
			if len(frames) != tc.wantFrames || frames[0].GetHeader() == nil ||
				frames[len(frames)-1].GetFooter().GetActiveReceiptCount() != tc.wantReceipts ||
				frames[len(frames)-1].GetFooter().GetVertexCount() != 0 ||
				frames[len(frames)-1].GetFooter().GetEdgeCount() != 0 {
				t.Fatalf("receipt-only stream = %+v", frames)
			}
			if err := validateReceiptSnapshotFrames(
				frames,
				policy,
				receiptSnapshotTestCatalogConfig(capture),
			); err != nil {
				t.Fatalf("valid receipt-only stream: %v", err)
			}
		})
	}
}

func TestValidateReceiptSnapshotFramesRejectsMalformedStream(t *testing.T) {
	capture, policy := receiptSnapshotTestCapture(t, true, true)
	valid, err := PrepareReceiptSnapshotFrames(capture, policy)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		mutate func([]*pb.SnapshotResponse) []*pb.SnapshotResponse
	}{
		{"truncated", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			return frames[:len(frames)-1]
		}},
		{"missing metadata", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[0].GetHeader().ReceiptMetadata = nil
			return frames
		}},
		{"short epoch", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[0].GetHeader().GetReceiptMetadata().GetActivePolicy().DeploymentEpoch = []byte{1}
			return frames
		}},
		{"clock high-water beyond cutoff", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			cutoff := frames[0].GetHeader().GetCutoffHlc().GetWallNs() / int64(time.Millisecond)
			frames[0].GetHeader().GetReceiptMetadata().ClockHighWaterUnixMs = uint64(cutoff + 1)
			return frames
		}},
		{"unknown top-level field", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[2].ProtoReflect().SetUnknown([]byte{0xa0, 0x06, 0x01})
			return frames
		}},
		{"unknown nested header field", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[0].GetHeader().GetReceiptMetadata().GetActivePolicy().ProtoReflect().
				SetUnknown([]byte{0xa0, 0x06, 0x01})
			return frames
		}},
		{"unknown nested receipt field", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[1].GetReceipt().GetContribution().ProtoReflect().
				SetUnknown([]byte{0xa0, 0x06, 0x01})
			return frames
		}},
		{"unknown nested body field", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[2].GetVertex().GetVertex().ProtoReflect().SetUnknown([]byte{0xa0, 0x06, 0x01})
			return frames
		}},
		{"receipt after graph", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[1], frames[2] = frames[2], frames[1]
			return frames
		}},
		{"receipt count", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[len(frames)-1].GetFooter().ActiveReceiptCount++
			return frames
		}},
		{"origin count", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[len(frames)-1].GetFooter().OriginCount++
			return frames
		}},
		{"unknown receipt kind", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[1].GetReceipt().Kind = pb.SnapshotReceiptKind(99)
			return frames
		}},
		{"missing Add contribution", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[1].GetReceipt().Contribution = nil
			return frames
		}},
		{"nil live vertex", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[2].GetVertex().Vertex = nil
			return frames
		}},
		{"typed-nil frame entry", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[2].Entry = (*pb.SnapshotResponse_Vertex)(nil)
			return frames
		}},
		{"empty live vertex key", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[2].GetVertex().GetVertex().Key = ""
			return frames
		}},
		{"invalid live vertex timestamp", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[2].GetVertex().GetVertex().Expiration = &timestamppb.Timestamp{Seconds: 253402300800}
			return frames
		}},
		{"explicit zero-time live vertex expiration", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[2].GetVertex().GetVertex().Expiration = timestamppb.New(time.Time{})
			return frames
		}},
		{"invalid live vertex HLC", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[2].GetVertex().GetHlc().NodeId = make([]byte, 16)
			return frames
		}},
		{"live vertex HLC beyond cutoff", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[2].GetVertex().GetHlc().WallNs++
			return frames
		}},
		{"live vertex HLC from unknown origin", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[2].GetVertex().GetHlc().NodeId = append([]byte{0x66}, make([]byte, 15)...)
			return frames
		}},
		{"live vertex HLC beyond origin frontier", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[0].GetHeader().GetReceiptMetadata().GetOriginCutoffs()[0].GetLastHlc().WallNs--
			return frames
		}},
		{"false nil live vertex value", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[2].GetVertex().GetVertex().Value = &pb.Vertex_Nil{Nil: false}
			return frames
		}},
		{"typed-nil timestamp value", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[2].GetVertex().GetVertex().Value = (*pb.Vertex_Timestamp)(nil)
			return frames
		}},
		{"typed-nil duration value", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[2].GetVertex().GetVertex().Value = (*pb.Vertex_Duration)(nil)
			return frames
		}},
		{"typed-nil nil value", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[2].GetVertex().GetVertex().Value = (*pb.Vertex_Nil)(nil)
			return frames
		}},
		{"typed-nil float64 value", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[2].GetVertex().GetVertex().Value = (*pb.Vertex_Float64)(nil)
			return frames
		}},
		{"typed-nil float32 value", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[2].GetVertex().GetVertex().Value = (*pb.Vertex_Float32)(nil)
			return frames
		}},
		{"typed-nil int32 value", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[2].GetVertex().GetVertex().Value = (*pb.Vertex_Int32)(nil)
			return frames
		}},
		{"typed-nil int64 value", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[2].GetVertex().GetVertex().Value = (*pb.Vertex_Int64)(nil)
			return frames
		}},
		{"typed-nil uint32 value", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[2].GetVertex().GetVertex().Value = (*pb.Vertex_Uint32)(nil)
			return frames
		}},
		{"typed-nil uint64 value", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[2].GetVertex().GetVertex().Value = (*pb.Vertex_Uint64)(nil)
			return frames
		}},
		{"typed-nil bool value", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[2].GetVertex().GetVertex().Value = (*pb.Vertex_Bool)(nil)
			return frames
		}},
		{"typed-nil string value", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[2].GetVertex().GetVertex().Value = (*pb.Vertex_String_)(nil)
			return frames
		}},
		{"typed-nil bytes value", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[2].GetVertex().GetVertex().Value = (*pb.Vertex_Bytes)(nil)
			return frames
		}},
		{"duplicate live vertex", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			duplicate := proto.Clone(frames[2]).(*pb.SnapshotResponse)
			frames[len(frames)-1].GetFooter().VertexCount++
			return insertReceiptSnapshotFrames(frames, len(frames)-1, duplicate)
		}},
		{"nil live edge", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[len(frames)-1].GetFooter().EdgeCount++
			return insertReceiptSnapshotFrames(frames, len(frames)-1, &pb.SnapshotResponse{
				Entry: &pb.SnapshotResponse_Edge{},
			})
		}},
		{"duplicate live edge", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[len(frames)-1].GetFooter().EdgeCount += 2
			return insertReceiptSnapshotFrames(
				frames,
				len(frames)-1,
				receiptSnapshotPutEdgeFrame("live", "live"),
				receiptSnapshotPutEdgeFrame("live", "live"),
			)
		}},
		{"malformed Add contribution ID", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			edge := receiptSnapshotPutEdgeFrame("live", "live")
			edge.GetEdge().Contributions[0].ContribId = []byte{1}
			edge.GetEdge().Contributions[0].Hlc =
				proto.Clone(frames[0].GetHeader().GetCutoffHlc()).(*pb.HLCTimestamp)
			frames[len(frames)-1].GetFooter().EdgeCount++
			return insertReceiptSnapshotFrames(frames, len(frames)-1, edge)
		}},
		{"explicit zero-time live edge expiration", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			edge := receiptSnapshotPutEdgeFrame("live", "live")
			edge.GetEdge().Contributions[0].Expiration = timestamppb.New(time.Time{})
			frames[len(frames)-1].GetFooter().EdgeCount++
			return insertReceiptSnapshotFrames(frames, len(frames)-1, edge)
		}},
		{"Add contribution HLC beyond cutoff", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			stamp := proto.Clone(frames[0].GetHeader().GetCutoffHlc()).(*pb.HLCTimestamp)
			stamp.WallNs++
			edge := receiptSnapshotPutEdgeFrame("live", "live")
			edge.GetEdge().Contributions[0].ContribId = make([]byte, 24)
			edge.GetEdge().Contributions[0].ContribId[0] = 1
			edge.GetEdge().Contributions[0].Hlc = stamp
			frames[len(frames)-1].GetFooter().EdgeCount++
			return insertReceiptSnapshotFrames(frames, len(frames)-1, edge)
		}},
		{"missing edge endpoint", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[len(frames)-1].GetFooter().EdgeCount++
			return insertReceiptSnapshotFrames(
				frames,
				len(frames)-1,
				receiptSnapshotPutEdgeFrame("live", "missing"),
			)
		}},
		{"causal barrier and tombstone overlap", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			stamp := proto.Clone(frames[0].GetHeader().GetCutoffHlc()).(*pb.HLCTimestamp)
			frames[len(frames)-1].GetFooter().VertexCausalBarrierCount++
			frames[len(frames)-1].GetFooter().VertexTombstoneCount++
			return insertReceiptSnapshotFrames(
				frames,
				2,
				&pb.SnapshotResponse{Entry: &pb.SnapshotResponse_VertexCausalBarrier{
					VertexCausalBarrier: &pb.SnapshotVertexCausalBarrier{
						Key: "live",
						Hlc: stamp,
					},
				}},
				&pb.SnapshotResponse{Entry: &pb.SnapshotResponse_VertexTombstone{
					VertexTombstone: &pb.SnapshotVertexTombstone{
						Key:        "live",
						Hlc:        proto.Clone(stamp).(*pb.HLCTimestamp),
						Expiration: timestamppb.New(time.Date(2026, 9, 26, 0, 0, 0, 0, time.UTC)),
					},
				}},
			)
		}},
		{"live vertex and tombstone overlap", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			stamp := proto.Clone(frames[0].GetHeader().GetCutoffHlc()).(*pb.HLCTimestamp)
			frames[len(frames)-1].GetFooter().VertexTombstoneCount++
			return insertReceiptSnapshotFrames(frames, 2, &pb.SnapshotResponse{
				Entry: &pb.SnapshotResponse_VertexTombstone{
					VertexTombstone: &pb.SnapshotVertexTombstone{
						Key:        "live",
						Hlc:        stamp,
						Expiration: timestamppb.New(time.Date(2026, 9, 26, 0, 0, 0, 0, time.UTC)),
					},
				},
			})
		}},
		{"live vertex older than causal barrier", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			stamp := proto.Clone(frames[0].GetHeader().GetCutoffHlc()).(*pb.HLCTimestamp)
			frames[2].GetVertex().GetHlc().WallNs--
			frames[len(frames)-1].GetFooter().VertexCausalBarrierCount++
			return insertReceiptSnapshotFrames(frames, 2, &pb.SnapshotResponse{
				Entry: &pb.SnapshotResponse_VertexCausalBarrier{
					VertexCausalBarrier: &pb.SnapshotVertexCausalBarrier{Key: "live", Hlc: stamp},
				},
			})
		}},
		{"origin HLC beyond cutoff", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[0].GetHeader().GetReceiptMetadata().GetOriginCutoffs()[0].GetLastHlc().WallNs++
			return frames
		}},
		{"oversized receipt", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[1].GetReceipt().OriginalResult = make([]byte, receiptSnapshotMaxFrameBytes)
			return frames
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frames := tc.mutate(cloneReceiptSnapshotFrames(valid))
			if err := validateReceiptSnapshotFrames(
				frames,
				policy,
				receiptSnapshotTestCatalogConfig(capture),
			); err == nil {
				t.Fatal("malformed receipt Snapshot was accepted")
			}
		})
	}
	for _, weight := range []struct {
		name  string
		value float32
	}{
		{"NaN", float32(math.NaN())},
		{"positive infinity", float32(math.Inf(1))},
		{"negative infinity", float32(math.Inf(-1))},
	} {
		for _, contribution := range []string{"Put", "Add"} {
			t.Run(contribution+"/"+weight.name, func(t *testing.T) {
				frames := cloneReceiptSnapshotFrames(valid)
				edge := receiptSnapshotPutEdgeFrame("live", "live")
				row := edge.GetEdge().Contributions[0]
				row.Weight = weight.value
				if contribution == "Add" {
					row.ContribId = append([]byte{1}, make([]byte, 23)...)
					row.Hlc = proto.Clone(frames[0].GetHeader().GetCutoffHlc()).(*pb.HLCTimestamp)
				}
				frames = insertReceiptSnapshotFrames(frames, len(frames)-1, edge)
				frames[len(frames)-1].GetFooter().EdgeCount++
				decoded, err := DecodeReceiptSnapshotFrames(
					frames, policy, receiptSnapshotTestCatalogConfig(capture),
				)
				if err == nil || !strings.Contains(err.Error(), "non-finite live edge contribution weight") ||
					len(decoded.Graph) != 0 {
					t.Fatalf("invalid receipt Snapshot returned graph=%v, err=%v", decoded.Graph, err)
				}
			})
		}
	}
}

func TestReceiptSnapshotPreservesFiniteOverflowSourcesAndNaNResultBits(t *testing.T) {
	capture, policy := receiptSnapshotTestCapture(t, true, true)
	result := []byte{0x7f, 0xc0, 0, 1}
	capture.Receipts.Receipts[0].Result = append([]byte(nil), result...)
	stamp := capture.Graph[0].GetHeader().GetCutoffHlc()
	edge := receiptSnapshotPutEdgeFrame("live", "live")
	edge.GetEdge().Contributions = []*pb.SnapshotEdgeContribution{
		{Weight: math.MaxFloat32, ContribId: append([]byte{1}, make([]byte, 23)...), Hlc: stamp},
		{Weight: math.MaxFloat32, ContribId: append([]byte{2}, make([]byte, 23)...), Hlc: stamp},
	}
	capture.Graph = insertReceiptSnapshotFrames(capture.Graph, len(capture.Graph)-1, edge)
	capture.Graph[len(capture.Graph)-1].GetFooter().EdgeCount++
	frames, err := PrepareReceiptSnapshotFrames(capture, policy)
	if err != nil {
		t.Fatalf("prepare finite-source receipt Snapshot: %v", err)
	}
	decoded, err := DecodeReceiptSnapshotFrames(frames, policy, receiptSnapshotTestCatalogConfig(capture))
	if err != nil {
		t.Fatalf("decode finite-source receipt Snapshot: %v", err)
	}
	if len(decoded.Receipts.Receipts) != 1 || !bytes.Equal(decoded.Receipts.Receipts[0].Result, result) {
		t.Fatalf("authoritative original result bits changed: %+v", decoded.Receipts.Receipts)
	}
	if len(decoded.Graph) != 4 || len(decoded.Graph[2].GetEdge().GetContributions()) != 2 {
		t.Fatalf("source contributions changed: %+v", decoded.Graph)
	}
	contributions := decoded.Graph[2].GetEdge().GetContributions()
	if contributions[0].GetWeight() != math.MaxFloat32 ||
		contributions[1].GetWeight() != math.MaxFloat32 ||
		!math.IsInf(float64(contributions[0].GetWeight()+contributions[1].GetWeight()), 1) {
		t.Fatalf("finite contributions no longer permit derived +Inf: %+v", contributions)
	}
}

func TestReceiptSnapshotRejectsDerivedAggregate(t *testing.T) {
	capture, policy := receiptSnapshotTestCapture(t, true, true)
	valid, err := PrepareReceiptSnapshotFrames(capture, policy)
	if err != nil {
		t.Fatal(err)
	}
	edge := receiptSnapshotPutEdgeFrame("live", "live")
	edge.GetEdge().Contributions = nil
	edge.GetEdge().DerivedAggregate = &pb.SnapshotEdgeDerivedAggregate{Weight: float32(math.Inf(1))}
	capture.Graph = insertReceiptSnapshotFrames(capture.Graph, len(capture.Graph)-1, proto.Clone(edge).(*pb.SnapshotResponse))
	capture.Graph[len(capture.Graph)-1].GetFooter().EdgeCount++
	if frames, err := PrepareReceiptSnapshotFrames(capture, policy); err == nil ||
		!strings.Contains(err.Error(), "receipt Snapshot cannot contain a derived edge aggregate") || frames != nil {
		t.Fatalf("prepared receipt Snapshot with derived marker: frames=%v, err=%v", frames, err)
	}
	malformed := insertReceiptSnapshotFrames(valid, len(valid)-1, edge)
	malformed[len(malformed)-1].GetFooter().EdgeCount++
	if decoded, err := DecodeReceiptSnapshotFrames(
		malformed, policy, receiptSnapshotTestCatalogConfig(capture),
	); err == nil || !strings.Contains(err.Error(), "receipt Snapshot cannot contain a derived edge aggregate") ||
		len(decoded.Graph) != 0 {
		t.Fatalf("decoded receipt Snapshot with derived marker: graph=%v, err=%v", decoded.Graph, err)
	}
}

func TestPrepareReceiptSnapshotFramesRejectsMalformedCapture(t *testing.T) {
	capture, policy := receiptSnapshotTestCapture(t, true, true)
	lowerRetired, err := newEmptyRetiredCatalogSnapshot(
		capture.Policy,
		capture.Receipts.ClockHighWaterMillis-1,
	)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*ReceiptWholeStateCapture)
	}{
		{"zero retired catalog", func(c *ReceiptWholeStateCapture) {
			c.Retired = mutationreceipt.RetiredCatalogSnapshot{}
		}},
		{"empty but present active result", func(c *ReceiptWholeStateCapture) {
			c.Receipts.Receipts[0].Result = []byte{}
		}},
		{"lower retired high-water", func(c *ReceiptWholeStateCapture) {
			c.Retired = lowerRetired
		}},
		{"missing footer", func(c *ReceiptWholeStateCapture) { c.Graph = c.Graph[:len(c.Graph)-1] }},
		{"graph footer count", func(c *ReceiptWholeStateCapture) { c.Graph[len(c.Graph)-1].GetFooter().VertexCount++ }},
		{"graph receipt metadata", func(c *ReceiptWholeStateCapture) {
			c.Graph[0].GetHeader().ReceiptMetadata = &pb.SnapshotReceiptMetadata{}
		}},
		{"clock high-water beyond cutoff", func(c *ReceiptWholeStateCapture) {
			cutoff := c.Graph[0].GetHeader().GetCutoffHlc().GetWallNs() / int64(time.Millisecond)
			c.Receipts.ClockHighWaterMillis = cutoff + 1
			c.Policy.ClockHighWater = time.UnixMilli(cutoff + 1)
		}},
		{"unknown nested graph field", func(c *ReceiptWholeStateCapture) {
			c.Graph[1].GetVertex().GetVertex().ProtoReflect().SetUnknown([]byte{0xa0, 0x06, 0x01})
		}},
		{"nil live vertex", func(c *ReceiptWholeStateCapture) {
			c.Graph[1].GetVertex().Vertex = nil
		}},
		{"invalid live vertex HLC", func(c *ReceiptWholeStateCapture) {
			c.Graph[1].GetVertex().GetHlc().NodeId = make([]byte, 16)
		}},
		{"live vertex HLC beyond cutoff", func(c *ReceiptWholeStateCapture) {
			c.Graph[1].GetVertex().GetHlc().WallNs++
		}},
		{"live vertex HLC from unknown origin", func(c *ReceiptWholeStateCapture) {
			unknown := hlc.NodeID{0x66}
			c.Graph[1].GetVertex().GetHlc().NodeId = unknown[:]
		}},
		{"live vertex HLC beyond origin frontier", func(c *ReceiptWholeStateCapture) {
			c.Origins[0].LastHLC.WallNs--
		}},
		{"false nil live vertex value", func(c *ReceiptWholeStateCapture) {
			c.Graph[1].GetVertex().GetVertex().Value = &pb.Vertex_Nil{Nil: false}
		}},
		{"typed-nil timestamp value", func(c *ReceiptWholeStateCapture) {
			c.Graph[1].GetVertex().GetVertex().Value = (*pb.Vertex_Timestamp)(nil)
		}},
		{"typed-nil duration value", func(c *ReceiptWholeStateCapture) {
			c.Graph[1].GetVertex().GetVertex().Value = (*pb.Vertex_Duration)(nil)
		}},
		{"typed-nil nil value", func(c *ReceiptWholeStateCapture) {
			c.Graph[1].GetVertex().GetVertex().Value = (*pb.Vertex_Nil)(nil)
		}},
		{"duplicate live vertex", func(c *ReceiptWholeStateCapture) {
			duplicate := proto.Clone(c.Graph[1]).(*pb.SnapshotResponse)
			c.Graph[len(c.Graph)-1].GetFooter().VertexCount++
			c.Graph = insertReceiptSnapshotFrames(c.Graph, len(c.Graph)-1, duplicate)
		}},
		{"malformed live edge contribution", func(c *ReceiptWholeStateCapture) {
			edge := receiptSnapshotPutEdgeFrame("live", "live")
			edge.GetEdge().Contributions[0].ContribId = []byte{1}
			edge.GetEdge().Contributions[0].Hlc =
				proto.Clone(c.Graph[0].GetHeader().GetCutoffHlc()).(*pb.HLCTimestamp)
			c.Graph[len(c.Graph)-1].GetFooter().EdgeCount++
			c.Graph = insertReceiptSnapshotFrames(c.Graph, len(c.Graph)-1, edge)
		}},
		{"Add contribution HLC beyond cutoff", func(c *ReceiptWholeStateCapture) {
			stamp := proto.Clone(c.Graph[0].GetHeader().GetCutoffHlc()).(*pb.HLCTimestamp)
			stamp.WallNs++
			edge := receiptSnapshotPutEdgeFrame("live", "live")
			edge.GetEdge().Contributions[0].ContribId = make([]byte, 24)
			edge.GetEdge().Contributions[0].ContribId[0] = 1
			edge.GetEdge().Contributions[0].Hlc = stamp
			c.Graph[len(c.Graph)-1].GetFooter().EdgeCount++
			c.Graph = insertReceiptSnapshotFrames(c.Graph, len(c.Graph)-1, edge)
		}},
		{"missing edge endpoint", func(c *ReceiptWholeStateCapture) {
			c.Graph[len(c.Graph)-1].GetFooter().EdgeCount++
			c.Graph = insertReceiptSnapshotFrames(
				c.Graph,
				len(c.Graph)-1,
				receiptSnapshotPutEdgeFrame("live", "missing"),
			)
		}},
		{"live vertex and tombstone overlap", func(c *ReceiptWholeStateCapture) {
			stamp := proto.Clone(c.Graph[0].GetHeader().GetCutoffHlc()).(*pb.HLCTimestamp)
			c.Graph[len(c.Graph)-1].GetFooter().VertexTombstoneCount++
			c.Graph = insertReceiptSnapshotFrames(c.Graph, 1, &pb.SnapshotResponse{
				Entry: &pb.SnapshotResponse_VertexTombstone{
					VertexTombstone: &pb.SnapshotVertexTombstone{
						Key:        "live",
						Hlc:        stamp,
						Expiration: timestamppb.New(time.Date(2026, 9, 26, 0, 0, 0, 0, time.UTC)),
					},
				},
			})
		}},
		{"live vertex older than causal barrier", func(c *ReceiptWholeStateCapture) {
			stamp := proto.Clone(c.Graph[0].GetHeader().GetCutoffHlc()).(*pb.HLCTimestamp)
			c.Graph[1].GetVertex().GetHlc().WallNs--
			c.Graph[len(c.Graph)-1].GetFooter().VertexCausalBarrierCount++
			c.Graph = insertReceiptSnapshotFrames(c.Graph, 1, &pb.SnapshotResponse{
				Entry: &pb.SnapshotResponse_VertexCausalBarrier{
					VertexCausalBarrier: &pb.SnapshotVertexCausalBarrier{Key: "live", Hlc: stamp},
				},
			})
		}},
		{"policy capacity", func(c *ReceiptWholeStateCapture) { c.Policy.MaxBytes++ }},
		{"origin cutoff", func(c *ReceiptWholeStateCapture) { c.Origins[0].LastSeq++ }},
		{"origin HLC beyond cutoff", func(c *ReceiptWholeStateCapture) { c.Origins[0].LastHLC.WallNs++ }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := ReceiptWholeStateCapture{
				Graph: cloneReceiptSnapshotFrames(capture.Graph), Receipts: capture.Receipts,
				Retired: capture.Retired, Policy: capture.Policy,
				Origins: append([]OriginState(nil), capture.Origins...),
			}
			tc.mutate(&bad)
			if frames, err := PrepareReceiptSnapshotFrames(bad, policy); err == nil || frames != nil {
				t.Fatalf("malformed capture produced %d frames: %v", len(frames), err)
			}
		})
	}
}

func TestPrepareReceiptSnapshotFramesRejectsMalformedRetiredCapture(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*ReceiptWholeStateCapture)
	}{
		{"high-water mismatch", func(c *ReceiptWholeStateCapture) {
			c.Retired.ClockHighWaterMillis++
		}},
		{"policy fingerprint mismatch", func(c *ReceiptWholeStateCapture) {
			c.Retired.Epochs[0].Policy.MaxBytes++
		}},
		{"active epoch contamination", func(c *ReceiptWholeStateCapture) {
			c.Retired.Epochs[0].Policy.Epoch = c.Policy.Epoch
			c.Retired.Epochs[0].State.Epoch = c.Policy.Epoch
		}},
		{"epoch order", func(c *ReceiptWholeStateCapture) {
			c.Retired.Epochs[0], c.Retired.Epochs[1] =
				c.Retired.Epochs[1], c.Retired.Epochs[0]
		}},
		{"duplicate receipt", func(c *ReceiptWholeStateCapture) {
			row := c.Retired.Epochs[0].State.Receipts[0]
			c.Retired.Epochs[0].State.Receipts =
				append(c.Retired.Epochs[0].State.Receipts, row)
		}},
		{"row epoch mismatch", func(c *ReceiptWholeStateCapture) {
			c.Retired.Epochs[0].State.Receipts[0].ID =
				c.Retired.Epochs[1].State.Receipts[0].ID
		}},
		{"empty retired epoch", func(c *ReceiptWholeStateCapture) {
			c.Retired.Epochs[0].State.Receipts = nil
		}},
		{"empty but present retired result", func(c *ReceiptWholeStateCapture) {
			c.Retired.Epochs[0].State.Receipts[0].Result = []byte{}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capture, policy := receiptSnapshotTestCaptureWithRetired(t)
			tc.mutate(&capture)
			if frames, err := PrepareReceiptSnapshotFrames(capture, policy); err == nil || frames != nil {
				t.Fatalf("malformed retired capture produced %d frames: %v", len(frames), err)
			}
		})
	}
}

func TestReceiptSnapshotBodyUsesHeaderEndpointMode(t *testing.T) {
	capture, policy := receiptSnapshotTestCapture(t, false, true)
	graph := capture.Graph
	graph[0].GetHeader().NamespaceFormat = keyspace.Version
	graph[1].GetVertex().GetVertex().Key = "data:live"
	edge := receiptSnapshotPutEdgeFrame("data:live", "data:live")
	edge.GetEdge().NoEndpointCreation = true
	capture.Graph = insertReceiptSnapshotFrames(graph, len(graph)-1, edge)
	capture.Graph[len(capture.Graph)-1].GetFooter().EdgeCount = 1
	wire, err := PrepareReceiptSnapshotFrames(capture, policy)
	if err != nil {
		t.Fatal(err)
	}
	retired := receiptSnapshotTestCatalogConfig(capture)
	if _, err := DecodeOwnedReceiptSnapshotFrames(t.Context(), cloneReceiptSnapshotFrames(wire), policy, retired); err != nil {
		t.Fatal(err)
	}
	for _, frame := range wire {
		if item := frame.GetEdge(); item != nil {
			item.NoEndpointCreation = false
		}
	}
	if got, err := DecodeOwnedReceiptSnapshotFrames(t.Context(), wire, policy, retired); err == nil || len(got.Graph) != 0 {
		t.Fatalf("invalid endpoint mode produced %d frames, err=%v", len(got.Graph), err)
	}
	edge.GetEdge().NoEndpointCreation = false
	if err := ValidateReceiptSnapshotGraphCapture(capture.Graph, capture.Origins); err == nil {
		t.Fatal("archive accepted an endpoint-creating namespaced Edge")
	}
}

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
		if err := validateReceiptSnapshotGraphBody(b.Context(), frames, footer, receiptSnapshotCausalBounds{}, keyspace.Version, true); err != nil {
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

func TestReceiptSnapshotOrderedContributionOverlap(t *testing.T) {
	capture, policy := receiptSnapshotTestCapture(t, false, true)
	header := capture.Graph[0].GetHeader()
	header.NamespaceFormat = keyspace.Version
	stamp := header.GetCutoffHlc()
	a, b, c := "data:a", "data:b", "data:c"
	capture.Graph[1].GetVertex().Vertex.Key = c
	capture.Graph = insertReceiptSnapshotFrames(capture.Graph, 1,
		&pb.SnapshotResponse{Entry: &pb.SnapshotResponse_VertexCausalBarrier{VertexCausalBarrier: &pb.SnapshotVertexCausalBarrier{Key: "data:old", Hlc: stamp}}},
		receiptSnapshotD4Frame(a, a, 1, stamp), receiptSnapshotD4Frame(a, a, 3, stamp),
		receiptSnapshotD4Frame(a, b, 2, stamp), receiptSnapshotD4Frame(b, a, 2, stamp),
	)
	capture.Graph = insertReceiptSnapshotFrames(capture.Graph, len(capture.Graph)-1,
		receiptSnapshotAddFrame(a, a, stamp, 2, 4), receiptSnapshotAddFrame(a, b, stamp, 1, 3),
		receiptSnapshotAddFrame(b, a, stamp, 1, 3), receiptSnapshotAddFrame(c, a, stamp, 2),
	)
	footer := capture.Graph[len(capture.Graph)-1].GetFooter()
	footer.VertexCausalBarrierCount, footer.EdgeContributionTombstoneCount, footer.EdgeCount = 1, 4, 4
	wire, err := PrepareReceiptSnapshotFrames(capture, policy)
	if err != nil {
		t.Fatal(err)
	}
	const overlap = "live edge Add and contribution tombstone overlap"
	const last = len(graphcache.ContribID{}) - 1
	for _, tc := range []struct {
		name   string
		mutate func([]*pb.SnapshotResponse)
		want   string
	}{
		{"disjoint adjacent IDs and endpoints", nil, ""},
		{"first elapsed D4", func(f []*pb.SnapshotResponse) { f[7].GetEdge().Contributions[0].ContribId[last] = 1 }, overlap},
		{"next head", func(f []*pb.SnapshotResponse) { f[8].GetEdge().Contributions[1].ContribId[last] = 2 }, overlap},
		{"next tail", func(f []*pb.SnapshotResponse) { f[9].GetEdge().Contributions[1].ContribId[last] = 2 }, overlap},
		{"duplicate precedes invalid deadline", func(f []*pb.SnapshotResponse) {
			m := f[3].GetEdgeContributionTombstone()
			m.ContribId[last], m.Expiration = 1, nil
		}, "receipt Snapshot graph frames are not in strict canonical order"},
		{"overlap precedes invalid Add HLC and footer", func(f []*pb.SnapshotResponse) {
			add := f[7].GetEdge().Contributions[1]
			add.ContribId[last], add.Hlc = 3, nil
			f[len(f)-1].GetFooter().EdgeContributionTombstoneCount = 0
		}, overlap},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frames := cloneReceiptSnapshotFrames(wire)
			if tc.mutate != nil {
				tc.mutate(frames)
			}
			got, err := DecodeOwnedReceiptSnapshotFrames(t.Context(), frames, policy, receiptSnapshotTestCatalogConfig(capture))
			if tc.want == "" {
				if err != nil || len(got.Graph) != len(capture.Graph) {
					t.Fatalf("valid disjoint graph returned %d frames, err=%v", len(got.Graph), err)
				}
			} else if err == nil || err.Error() != tc.want || len(got.Graph) != 0 {
				t.Fatalf("got %d frames, err=%v, want error %q", len(got.Graph), err, tc.want)
			}
		})
	}
	t.Run("unordered detached capture", func(t *testing.T) {
		frames := cloneReceiptSnapshotFrames(capture.Graph)
		frames[2], frames[5] = frames[5], frames[2]
		adds := frames[7].GetEdge().Contributions
		adds[0], adds[1] = adds[1], adds[0]
		if err := ValidateReceiptSnapshotGraphCapture(frames, capture.Origins); err != nil {
			t.Fatal(err)
		}
		adds[0].ContribId[last] = 1
		if err := ValidateReceiptSnapshotGraphCapture(frames, capture.Origins); err == nil || err.Error() != overlap {
			t.Fatalf("got %v, want %q", err, overlap)
		}
	})
}

func TestReceiptSnapshotOrderedVertexAndEdgeFloorOverlap(t *testing.T) {
	node := hlc.NodeID{1}
	older := &pb.HLCTimestamp{WallNs: 1, NodeId: node[:]}
	newer := &pb.HLCTimestamp{WallNs: 2, NodeId: node[:]}
	cutoff := hlc.Timestamp{WallNs: 2, NodeID: node}
	bounds := receiptSnapshotCausalBounds{cutoff: cutoff, originLast: map[hlc.NodeID]hlc.Timestamp{node: cutoff}}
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
				err := validateReceiptSnapshotGraphBody(t.Context(), body, footer, bounds, keyspace.Version, canonical)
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
			bounds := receiptSnapshotCausalBounds{cutoff: stamp, originLast: map[hlc.NodeID]hlc.Timestamp{node: stamp}}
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
				if err := validateReceiptSnapshotGraphBody(b.Context(), body, footer, bounds, keyspace.Version, true); err != nil {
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
	bounds := receiptSnapshotCausalBounds{cutoff: stamp, originLast: map[hlc.NodeID]hlc.Timestamp{node: stamp}}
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
		if err := validateReceiptSnapshotGraphBody(b.Context(), body, footer, bounds, keyspace.Version, true); err != nil {
			b.Fatal(err)
		}
	}
}
