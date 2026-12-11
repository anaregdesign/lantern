package integration_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/replication"
	"github.com/anaregdesign/lantern/server/service"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func receiptEdgeDeleteTailFixture(t *testing.T, origin hlc.NodeID, seq uint64, accepted []bool) (*pb.Mutation, hlc.Timestamp) {
	t.Helper()
	epoch := mutationreceipt.Epoch{0x73}
	group := mutationreceipt.GroupID{byte(seq)}
	issued := time.Now().Add(-time.Second)
	items := make([]*pb.ReplicatedReceiptEdgeDeleteItem, len(accepted))
	for i, isAccepted := range accepted {
		head := "edge/" + strconv.Itoa(i)
		id, err := mutationreceipt.NewID(epoch, issued, [24]byte{byte(seq), byte(i + 1)})
		if err != nil {
			t.Fatal(err)
		}
		canonical := []byte{byte(mutationreceipt.DeleteEdge)}
		var length [8]byte
		binary.BigEndian.PutUint64(length[:], uint64(len("edge/tail")))
		canonical = append(canonical, length[:]...)
		canonical = append(canonical, "edge/tail"...)
		binary.BigEndian.PutUint64(length[:], uint64(len(head)))
		canonical = append(canonical, length[:]...)
		canonical = append(canonical, head...)
		digest := mutationreceipt.IntentDigest(canonical)
		items[i] = &pb.ReplicatedReceiptEdgeDeleteItem{
			Key: &pb.EdgeKey{Tail: "edge/tail", Head: head},
			Receipt: &pb.MutationReceipt{
				OperationId: id.Bytes(), LogicalCallId: group[:], ItemIndex: uint32(i),
				ItemCount: uint32(len(accepted)), IntentSha256: digest[:],
				DeadlineUnixMs: uint64(issued.Add(time.Hour).UnixMilli()),
				OriginalResult: &pb.ReceiptResult{Result: &pb.ReceiptResult_DeleteEdgeExisted{DeleteEdgeExisted: isAccepted}},
			},
			CausallyAccepted: isAccepted,
		}
	}
	stamp := hlc.Timestamp{WallNs: time.Now().UnixNano(), NodeID: origin}
	return &pb.Mutation{
		Seq: seq, Origin: origin[:], Hlc: &pb.HLCTimestamp{WallNs: stamp.WallNs, NodeId: origin[:]},
		Op: &pb.MutationOp{Op: &pb.MutationOp_ReplicatedReceiptEdgeDelete{
			ReplicatedReceiptEdgeDelete: &pb.ReplicatedReceiptEdgeDelete{
				DeploymentEpoch: epoch[:], PolicyFingerprint: append([]byte{0x51}, make([]byte, 31)...),
				TombstoneExpiration: timestamppb.New(time.Now().Add(time.Hour)), Items: items,
			},
		}},
	}, stamp
}

func receiptVertexPutTailDigest(vertex *pb.Vertex, ifAbsent bool) []byte {
	canonical := []byte{byte(mutationreceipt.PutVertex)}
	canonical = binary.BigEndian.AppendUint64(canonical, uint64(len(vertex.GetKey())))
	canonical = append(canonical, vertex.GetKey()...)
	canonical = append(canonical, 17)
	canonical = binary.BigEndian.AppendUint64(canonical, uint64(len(vertex.GetString_())))
	canonical = append(canonical, vertex.GetString_()...)
	if vertex.GetExpiration() == nil {
		canonical = append(canonical, 0)
	} else {
		canonical = append(canonical, 1)
		canonical = binary.BigEndian.AppendUint64(
			canonical, uint64(vertex.GetExpiration().GetSeconds()),
		)
		canonical = binary.BigEndian.AppendUint32(
			canonical, uint32(vertex.GetExpiration().GetNanos()),
		)
	}
	if ifAbsent {
		canonical = append(canonical, 1)
	} else {
		canonical = append(canonical, 0)
	}
	digest := mutationreceipt.IntentDigest(canonical)
	return digest[:]
}

func receiptVertexDeleteTailDigest(key string) []byte {
	canonical := []byte{byte(mutationreceipt.DeleteVertex)}
	canonical = binary.BigEndian.AppendUint64(canonical, uint64(len(key)))
	canonical = append(canonical, key...)
	digest := mutationreceipt.IntentDigest(canonical)
	return digest[:]
}

func receiptVertexTailFixtures(
	t *testing.T,
	origin hlc.NodeID,
) (*pb.Mutation, hlc.Timestamp, *pb.Mutation, hlc.Timestamp) {
	t.Helper()
	epoch := mutationreceipt.Epoch{0x73}
	issued := time.Now().Add(-time.Second)
	deadline := uint64(issued.Add(time.Hour).UnixMilli())
	policy := append([]byte{0x51}, make([]byte, 31)...)
	putGroup := mutationreceipt.GroupID{0x31}
	expiredAt := timestamppb.New(time.Now().Add(-time.Minute))
	originals := []*pb.Vertex{
		{Key: "vertex/permanent", Value: &pb.Vertex_String_{String_: "permanent"}},
		{Key: "vertex/no-op", Value: &pb.Vertex_String_{String_: "blocked"}},
		{
			Key: "vertex/expired", Value: &pb.Vertex_String_{String_: "expired"},
			Expiration: expiredAt,
		},
	}
	putResults := []pb.PutOutcome{
		pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE,
		pb.PutOutcome_PUT_OUTCOME_CONDITION_NOT_MET,
		pb.PutOutcome_PUT_OUTCOME_EXPIRED,
	}
	putItems := make([]*pb.ReplicatedReceiptVertexPutItem, len(originals))
	for i, original := range originals {
		id, err := mutationreceipt.NewID(epoch, issued, [24]byte{0x31, byte(i + 1)})
		if err != nil {
			t.Fatal(err)
		}
		item := &pb.ReplicatedReceiptVertexPutItem{
			Original: proto.Clone(original).(*pb.Vertex),
			Receipt: &pb.MutationReceipt{
				OperationId: id.Bytes(), LogicalCallId: putGroup[:],
				ItemIndex: uint32(i), ItemCount: uint32(len(originals)),
				IntentSha256:   receiptVertexPutTailDigest(original, true),
				DeadlineUnixMs: deadline,
				OriginalResult: &pb.ReceiptResult{
					Result: &pb.ReceiptResult_PutVertexOutcome{PutVertexOutcome: putResults[i]},
				},
			},
		}
		switch i {
		case 0:
			item.Accepted = &pb.ReplicatedPutVertex{
				Outcome: &pb.ReplicatedPutVertex_Live{
					Live: proto.Clone(original).(*pb.Vertex),
				},
			}
		case 2:
			item.Accepted = &pb.ReplicatedPutVertex{
				Outcome: &pb.ReplicatedPutVertex_CausalBarrier{
					CausalBarrier: &pb.VertexCausalBarrier{Key: original.GetKey()},
				},
			}
		}
		putItems[i] = item
	}
	putStamp := hlc.Timestamp{WallNs: time.Now().UnixNano(), NodeID: origin}
	put := &pb.Mutation{
		Seq: 1, Origin: origin[:],
		Hlc: &pb.HLCTimestamp{WallNs: putStamp.WallNs, NodeId: origin[:]},
		Op: &pb.MutationOp{Op: &pb.MutationOp_ReplicatedReceiptVertexPut{
			ReplicatedReceiptVertexPut: &pb.ReplicatedReceiptVertexPut{
				DeploymentEpoch: epoch[:], PolicyFingerprint: policy,
				IfAbsent: true, Items: putItems,
			},
		}},
	}

	deleteGroup := mutationreceipt.GroupID{0x32}
	deleteKeys := []string{"vertex/permanent", "vertex/absent"}
	deleteItems := make([]*pb.ReplicatedReceiptVertexDeleteItem, len(deleteKeys))
	for i, key := range deleteKeys {
		id, err := mutationreceipt.NewID(epoch, issued, [24]byte{0x32, byte(i + 1)})
		if err != nil {
			t.Fatal(err)
		}
		deleteItems[i] = &pb.ReplicatedReceiptVertexDeleteItem{
			Key: key,
			Receipt: &pb.MutationReceipt{
				OperationId: id.Bytes(), LogicalCallId: deleteGroup[:],
				ItemIndex: uint32(i), ItemCount: uint32(len(deleteKeys)),
				IntentSha256: receiptVertexDeleteTailDigest(key), DeadlineUnixMs: deadline,
				OriginalResult: &pb.ReceiptResult{
					Result: &pb.ReceiptResult_DeleteVertexExisted{
						DeleteVertexExisted: i == 0,
					},
				},
			},
		}
	}
	deleteStamp := putStamp
	deleteStamp.Logical++
	deleteMutation := &pb.Mutation{
		Seq: 2, Origin: origin[:],
		Hlc: &pb.HLCTimestamp{
			WallNs: deleteStamp.WallNs, Logical: deleteStamp.Logical, NodeId: origin[:],
		},
		Op: &pb.MutationOp{Op: &pb.MutationOp_ReplicatedReceiptVertexDelete{
			ReplicatedReceiptVertexDelete: &pb.ReplicatedReceiptVertexDelete{
				DeploymentEpoch: epoch[:], PolicyFingerprint: append([]byte(nil), policy...),
				TombstoneExpiration: timestamppb.New(time.Now().Add(time.Hour)),
				Items:               deleteItems,
			},
		}},
	}
	return put, putStamp, deleteMutation, deleteStamp
}

func fullMutationTail(t *testing.T, ctx context.Context, url string, next uint64) *connect.ServerStreamForClient[pb.SubscribeResponse] {
	t.Helper()
	feed, err := newReplicationRawClient(t, url).Subscribe(ctx, connect.NewRequest(&pb.SubscribeRequest{
		FromLocalSeq: next, AcceptGraphMutations: true, AcceptReceiptEnvelopes: true,
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = feed.Close() })
	return feed
}

func tailMutation(t *testing.T, feed *connect.ServerStreamForClient[pb.SubscribeResponse], origin hlc.NodeID, seq uint64) *pb.Mutation {
	t.Helper()
	if !feed.Receive() {
		t.Fatalf("native tail missed %x/%d: %v", origin, seq, feed.Err())
	}
	mutation := feed.Msg().GetMutation()
	if mutation.GetSeq() != seq || !bytes.Equal(mutation.GetOrigin(), origin[:]) {
		t.Fatalf("native tail frame = %+v, want %x/%d", feed.Msg(), origin, seq)
	}
	return mutation
}

func TestMutationWire_SupersededEdgePutDoesNotReviveUnloggedEndpoint(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	origin := newPumpNode(t, hlc.NodeID{0xD1, 0x21})
	follower := newPumpNode(t, hlc.NodeID{0xD1, 0x22})
	remote := hlc.NodeID{0xD1, 0x23}
	expiration := timestamppb.New(time.Now().Add(time.Hour))
	// A remote future-HLC winner leaves a newer bucket floor on the origin.
	// The local clock has not observed that HLC, so its next wire Put loses.
	winner := &pb.Mutation{
		Seq: 1, Origin: remote[:],
		Hlc: &pb.HLCTimestamp{NodeId: remote[:], WallNs: time.Now().Add(time.Minute).UnixNano()},
		Op: &pb.MutationOp{Op: &pb.MutationOp_PutEdges{PutEdges: &pb.PutEdgesRequest{
			Edges: []*pb.Edge{{Tail: "lww/tail", Head: "lww/head", Weight: 2, Expiration: expiration}},
		}}},
	}
	if err := origin.svc.ApplyMutation(ctx, winner); err != nil {
		t.Fatalf("seed remote winner: %v", err)
	}
	follower.startPump(ctx, t, []string{origin.url})
	for follower.svc.LocalSeq(remote) != 1 {
		if err := ctx.Err(); err != nil {
			t.Fatalf("follower missed winning Edge: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := origin.raw.DeleteVertex(ctx, connect.NewRequest(&pb.DeleteVertexRequest{Key: "lww/tail"})); err != nil {
		t.Fatalf("remove endpoint over h2c: %v", err)
	}
	for follower.svc.LocalSeq(origin.nodeID) != 1 {
		if err := ctx.Err(); err != nil {
			t.Fatalf("follower missed endpoint Delete: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, node := range []*pumpNode{origin, follower} {
		if _, ok := node.cache.GetVertex("lww/tail"); ok {
			t.Fatalf("%x kept removed endpoint", node.nodeID)
		}
	}
	before, ok := origin.log.LastSeq()
	if !ok {
		t.Fatal("seed mutations did not enter the log")
	}
	feed := fullMutationTail(t, ctx, origin.url, before+1)
	stale, err := origin.raw.PutEdges(ctx, connect.NewRequest(&pb.PutEdgesRequest{Edges: []*pb.Edge{{
		Tail: "lww/tail", Head: "lww/head", Weight: 9, Expiration: expiration,
	}}}))
	if err != nil || len(stale.Msg.GetOutcomes()) != 1 || stale.Msg.GetOutcomes()[0] != pb.PutOutcome_PUT_OUTCOME_SUPERSEDED {
		t.Fatalf("stale Edge Put over h2c = %v, %v", stale, err)
	}
	if got, _ := origin.log.LastSeq(); got != before || origin.svc.LocalSeq(origin.nodeID) != 1 {
		t.Fatalf("superseded Put emitted a mutation: local/origin seq = %d/%d, want %d/1", got, origin.svc.LocalSeq(origin.nodeID), before)
	}
	for _, node := range []*pumpNode{origin, follower} {
		if _, ok := node.cache.GetVertex("lww/tail"); ok {
			t.Fatalf("%x revived endpoint without a CDC mutation", node.nodeID)
		}
	}

	accepted, err := origin.raw.PutEdges(ctx, connect.NewRequest(&pb.PutEdgesRequest{Edges: []*pb.Edge{{
		Tail: "lww/control", Head: "lww/new", Weight: 3, Expiration: expiration,
	}}}))
	if err != nil || len(accepted.Msg.GetOutcomes()) != 1 || accepted.Msg.GetOutcomes()[0] != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		t.Fatalf("accepted Edge Put over h2c = %v, %v", accepted, err)
	}
	entries := tailMutation(t, feed, origin.nodeID, 2).GetOp().GetReplicatedPutEdges().GetEntries()
	if len(entries) != 1 || !proto.Equal(entries[0].GetLive(), &pb.Edge{Tail: "lww/control", Head: "lww/new", Weight: 3, Expiration: expiration}) {
		t.Fatalf("native tail emitted a stale or wrong Edge Put: %+v", feed.Msg())
	}
	for follower.svc.LocalSeq(origin.nodeID) != 2 {
		if err := ctx.Err(); err != nil {
			t.Fatalf("follower missed accepted control Put: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, ok := follower.cache.GetVertex("lww/tail"); ok {
		t.Fatal("follower revived stale endpoint")
	}
	if weight, ok := follower.cache.GetWeight("lww/control", "lww/new"); !ok || weight != 3 {
		t.Fatalf("follower accepted control Edge = %v/%v, want 3/true", weight, ok)
	}
	// A mixed batch relays the live winner and exact causal barrier in request
	// order. The superseded Edge has no accepted effect.
	mixed, err := origin.raw.PutEdges(ctx, connect.NewRequest(&pb.PutEdgesRequest{Edges: []*pb.Edge{
		{Tail: "lww/tail", Head: "lww/head", Weight: 8, Expiration: expiration},
		{Tail: "mixed/live", Head: "mixed/head", Weight: 4, Expiration: expiration},
		{Tail: "mixed/expired", Head: "mixed/head", Weight: 5, Expiration: timestamppb.New(time.Now().Add(-time.Minute))},
	}}))
	if err != nil || len(mixed.Msg.GetOutcomes()) != 3 ||
		mixed.Msg.GetOutcomes()[0] != pb.PutOutcome_PUT_OUTCOME_SUPERSEDED ||
		mixed.Msg.GetOutcomes()[1] != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE ||
		mixed.Msg.GetOutcomes()[2] != pb.PutOutcome_PUT_OUTCOME_EXPIRED {
		t.Fatalf("mixed Edge Put outcomes over h2c = %v, %v", mixed, err)
	}
	entries = tailMutation(t, feed, origin.nodeID, 3).GetOp().GetReplicatedPutEdges().GetEntries()
	if len(entries) != 2 || !proto.Equal(entries[0].GetLive(), &pb.Edge{Tail: "mixed/live", Head: "mixed/head", Weight: 4, Expiration: expiration}) ||
		!proto.Equal(entries[1].GetCausalBarrier(), &pb.EdgeCausalBarrier{Tail: "mixed/expired", Head: "mixed/head"}) {
		t.Fatalf("native tail changed mixed Put effects: %+v", feed.Msg())
	}
	for follower.svc.LocalSeq(origin.nodeID) != 3 {
		if err := ctx.Err(); err != nil {
			t.Fatalf("follower missed mixed Put: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, ok := follower.cache.GetVertex("lww/tail"); ok {
		t.Fatal("mixed rejected Put revived stale follower endpoint")
	}
	if weight, ok := follower.cache.GetWeight("mixed/live", "mixed/head"); !ok || weight != 4 {
		t.Fatalf("follower mixed live Edge = %v/%v, want 4/true", weight, ok)
	}
	if _, ok := follower.cache.GetVertex("mixed/expired"); ok {
		t.Fatal("accepted-expired Put created follower endpoint")
	}
}

func TestMutationWire_DedupedAddDoesNotReviveEndpoint(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	origin := newPumpNode(t, hlc.NodeID{0xD1, 0x31})
	follower := newPumpNode(t, hlc.NodeID{0xD1, 0x32})
	follower.startPump(ctx, t, []string{origin.url})
	waitForOrigin := func(seq uint64) {
		t.Helper()
		for follower.svc.LocalSeq(origin.nodeID) < seq {
			if err := ctx.Err(); err != nil {
				t.Fatalf("follower missed origin seq %d: %v", seq, err)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	expiration := timestamppb.New(time.Now().Add(time.Hour))
	firstID := make([]byte, 24)
	firstID[0] = 1
	add := func(id []byte) float32 {
		t.Helper()
		resp, err := origin.raw.AddEdge(ctx, connect.NewRequest(&pb.AddEdgeRequest{
			Edge:      &pb.Edge{Tail: "dedup/tail", Head: "dedup/head", Weight: 1, Expiration: expiration},
			ContribId: id,
		}))
		if err != nil {
			t.Fatalf("AddEdge over h2c: %v", err)
		}
		return resp.Msg.GetEffectiveWeight()
	}
	if got := add(firstID); got != 1 {
		t.Fatalf("first Add effective weight = %v, want 1", got)
	}
	waitForOrigin(1)
	if _, err := origin.raw.PutVertex(ctx, connect.NewRequest(&pb.PutVertexRequest{Vertex: &pb.Vertex{
		Key: "dedup/tail", Expiration: timestamppb.New(time.Now().Add(-time.Second)),
	}})); err != nil {
		t.Fatalf("expire endpoint over h2c: %v", err)
	}
	waitForOrigin(2)
	for _, node := range []*pumpNode{origin, follower} {
		if _, ok := node.cache.GetVertex("dedup/tail"); ok {
			t.Fatalf("%x retained expired endpoint", node.nodeID)
		}
		if _, ok := node.cache.GetWeight("dedup/tail", "dedup/head"); ok {
			t.Fatalf("%x exposed Edge without endpoint", node.nodeID)
		}
	}
	feed := fullMutationTail(t, ctx, origin.url, 3)
	if got := add(firstID); got != 1 {
		t.Fatalf("dedup Add effective weight = %v, want 1", got)
	}
	waitForOrigin(3)
	for _, node := range []*pumpNode{origin, follower} {
		if _, ok := node.cache.GetVertex("dedup/tail"); ok {
			t.Fatalf("%x revived endpoint on dedup Add", node.nodeID)
		}
		if _, ok := node.cache.GetWeight("dedup/tail", "dedup/head"); ok {
			t.Fatalf("%x revealed old Edge on dedup Add", node.nodeID)
		}
	}
	firstAdd := tailMutation(t, feed, origin.nodeID, 3).GetOp().GetAddEdges()
	wantEdge := &pb.Edge{Tail: "dedup/tail", Head: "dedup/head", Weight: 1, Expiration: expiration}
	if !proto.Equal(firstAdd, &pb.AddEdgesRequest{Edges: []*pb.Edge{wantEdge}, ContribIds: [][]byte{firstID}}) {
		t.Fatalf("dedup Add native effect = %+v", feed.Msg())
	}
	secondID := make([]byte, 24)
	secondID[0] = 2
	if got := add(secondID); got != 2 {
		t.Fatalf("new Add effective weight = %v, want 2", got)
	}
	waitForOrigin(4)
	for _, node := range []*pumpNode{origin, follower} {
		if _, ok := node.cache.GetVertex("dedup/tail"); !ok {
			t.Fatalf("%x did not create endpoint for new Add", node.nodeID)
		}
		if weight, ok := node.cache.GetWeight("dedup/tail", "dedup/head"); !ok || weight != 2 {
			t.Fatalf("%x new Add Edge = %v/%t, want 2/true", node.nodeID, weight, ok)
		}
	}
	if got := tailMutation(t, feed, origin.nodeID, 4).GetOp().GetAddEdges(); !proto.Equal(got, &pb.AddEdgesRequest{Edges: []*pb.Edge{wantEdge}, ContribIds: [][]byte{secondID}}) {
		t.Fatalf("native tail missed exact new Add before mixed batch: %+v", got)
	}
	// The Original contains all inputs. The receiver suppresses duplicates
	// using the retained contribution identities, preserving the exact weights.
	thirdID := make([]byte, 24)
	thirdID[0] = 3
	mixedRequest := &pb.AddEdgesRequest{
		Edges: []*pb.Edge{
			{Tail: "dedup/tail", Head: "dedup/head", Weight: 1, Expiration: expiration},
			{Tail: "dedup/tail", Head: "dedup/head", Weight: 3, Expiration: expiration},
			{Tail: "fresh/tail", Head: "fresh/head", Weight: 1, Expiration: expiration},
		},
		ContribIds: [][]byte{firstID, thirdID, nil},
	}
	mixed, err := origin.raw.AddEdges(ctx, connect.NewRequest(mixedRequest))
	if err != nil {
		t.Fatalf("mixed AddEdges over h2c: %v", err)
	}
	if mixed.Msg.GetWritten() != 3 || len(mixed.Msg.GetEffectiveWeights()) != 3 ||
		mixed.Msg.GetEffectiveWeights()[0] != 2 || mixed.Msg.GetEffectiveWeights()[1] != 5 || mixed.Msg.GetEffectiveWeights()[2] != 1 {
		t.Fatalf("mixed AddEdges over h2c = %v, %v", mixed, err)
	}
	if got := tailMutation(t, feed, origin.nodeID, 5).GetOp().GetAddEdges(); !proto.Equal(got, mixedRequest) {
		t.Fatalf("native tail changed mixed Add Original: %+v", got)
	}
	waitForOrigin(5)
	for _, node := range []*pumpNode{origin, follower} {
		if weight, ok := node.cache.GetWeight("dedup/tail", "dedup/head"); !ok || weight != 5 {
			t.Fatalf("%x mixed Add duplicate changed weight = %v/%t, want 5/true", node.nodeID, weight, ok)
		}
		if weight, ok := node.cache.GetWeight("fresh/tail", "fresh/head"); !ok || weight != 1 {
			t.Fatalf("%x mixed Add fresh Edge = %v/%t, want 1/true", node.nodeID, weight, ok)
		}
	}
}

func TestMutationWire_ReceiptAddReceiverAheadRetainsOriginalAndExactEffects(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping three-replica Receipt Add tail")
	}
	a := newReceiptProtocolWireServer(t, hlc.NodeID{0xD1, 0x41}, 16)
	b := newReceiptProtocolWireServer(t, hlc.NodeID{0xD1, 0x42}, 16)
	c := newReceiptProtocolWireServer(t, hlc.NodeID{0xD1, 0x43}, 16)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	capability := receiptProtocolCapability(t, a)
	edges := []*pb.Edge{
		{Tail: "receiver-ahead/add", Head: "duplicate", Weight: 2, Expiration: timestamppb.New(time.Now().Add(time.Hour))},
		{Tail: "receiver-ahead/add", Head: "fresh", Weight: 3, Expiration: timestamppb.New(time.Now().Add(time.Hour))},
	}
	contribIDs := [][]byte{
		bytes.Repeat([]byte{0x41}, len(graphcache.ContribID{})),
		bytes.Repeat([]byte{0x42}, len(graphcache.ContribID{})),
	}
	seed := func(name string, wire receiptProtocolWireServer, count int) uint64 {
		t.Helper()
		added, err := wire.raw.AddEdges(ctx, connect.NewRequest(&pb.AddEdgesRequest{
			Edges:      edges[:count],
			ContribIds: contribIDs[:count],
		}))
		if err != nil || added.Msg.GetWritten() != int32(count) ||
			!reflect.DeepEqual(added.Msg.GetEffectiveWeights(), []float32{2, 3}[:count]) {
			t.Fatalf("%s receiptless seed = %+v, %v", name, added, err)
		}
		origin := hex.EncodeToString(wire.config.NodeID[:])
		cut := receiptOriginCut(waitForReceiptProtocolCut(t, ctx, name+" committed seed", wire, map[string]uint64{origin: 1}, 5*time.Second))
		if len(cut) != 1 || cut[origin] == 0 {
			t.Fatalf("%s seed frontier = %v, want nonzero local origin only", name, cut)
		}
		for _, edge := range edges[:count] {
			got, err := wire.raw.GetEdge(ctx, connect.NewRequest(&pb.GetEdgeRequest{
				Tail: edge.GetTail(), Head: edge.GetHead(),
			}))
			if err != nil || got.Msg.GetEdge().GetWeight() != edge.GetWeight() {
				t.Fatalf("%s seed graph (%q, %q) = %+v, %v", name, edge.GetTail(), edge.GetHead(), got, err)
			}
		}
		return cut[origin]
	}
	bSeedSeq := seed("B", b, 1)
	cSeedSeq := seed("C", c, 2)
	if _, err := b.raw.GetEdge(ctx, connect.NewRequest(&pb.GetEdgeRequest{
		Tail: edges[1].GetTail(), Head: edges[1].GetHead(),
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("B already has A's second Add edge before repair: %v", err)
	}

	request := &pb.AddEdgesRequest{
		Edges:      edges,
		ContribIds: contribIDs,
		ReceiptContext: receiptProtocolContext(
			t, capability, 0x43, 2,
			time.UnixMilli(int64(capability.GetServerNowUnixMs())).Add(-time.Second),
		),
	}
	added, err := a.raw.AddEdges(ctx, connect.NewRequest(request))
	if err != nil || added.Msg.GetWritten() != 2 ||
		!reflect.DeepEqual(added.Msg.GetEffectiveWeights(), []float32{2, 3}) {
		t.Fatalf("A original Add = %+v, %v, want [2 3]", added, err)
	}
	aOrigin := hex.EncodeToString(a.config.NodeID[:])
	aCut := receiptOriginCut(waitForReceiptProtocolCut(t, ctx, "A Add committed", a, map[string]uint64{aOrigin: 1}, 5*time.Second))
	if len(aCut) != 1 || aCut[aOrigin] == 0 {
		t.Fatalf("A Add frontier = %v, want nonzero A origin only", aCut)
	}
	aSeq := aCut[aOrigin]
	for _, replica := range []struct {
		name string
		wire receiptProtocolWireServer
	}{{"B", b}, {"C", c}} {
		for i, status := range receiptProtocolStatuses(t, ctx, replica.wire, request.GetReceiptContext().GetOperationIds()) {
			if status.GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_NOT_YET_OBSERVED ||
				status.GetReceipt() != nil {
				t.Fatalf("%s isolated status[%d] = %+v, want NOT_YET_OBSERVED", replica.name, i, status)
			}
		}
	}

	for _, replica := range []struct {
		name     string
		wire     receiptProtocolWireServer
		seedSeq  uint64
		accepted []bool
	}{
		{"B", b, bSeedSeq, []bool{false, true}},
		{"C", c, cSeedSeq, []bool{false, false}},
	} {
		t.Run(replica.name, func(t *testing.T) {
			stop := startReceiptProtocolPump(t, ctx, "A->"+replica.name+" receiver-ahead", replica.wire, a)
			defer stop()
			localOrigin := hex.EncodeToString(replica.wire.config.NodeID[:])
			wantCut := map[string]uint64{localOrigin: replica.seedSeq, aOrigin: aSeq}
			requireExactReceiptCut(t, replica.name+" repaired", waitForReceiptProtocolCut(t, ctx, replica.name+" repaired", replica.wire, wantCut, 5*time.Second), wantCut)
			requireReceiptAddResults(t, replica.name+" original Add", receiptProtocolStatuses(t, ctx, replica.wire, request.GetReceiptContext().GetOperationIds()), request.GetReceiptContext().GetOperationIds(), []float32{2, 3})
			for _, edge := range edges {
				got, err := replica.wire.raw.GetEdge(ctx, connect.NewRequest(&pb.GetEdgeRequest{
					Tail: edge.GetTail(), Head: edge.GetHead(),
				}))
				if err != nil || got.Msg.GetEdge().GetWeight() != edge.GetWeight() {
					t.Fatalf("%s repaired graph (%q, %q) = %+v, %v",
						replica.name, edge.GetTail(), edge.GetHead(), got, err)
				}
			}

			cursor := map[string]uint64{localOrigin: replica.seedSeq + 1, aOrigin: aSeq}
			full, err := newReplicationRawClient(t, replica.wire.server.url).Subscribe(
				ctx, connect.NewRequest(&pb.SubscribeRequest{
					FromSeqPerOrigin: cursor, AcceptReceiptEnvelopes: true,
				}),
			)
			if err != nil {
				t.Fatalf("%s full Subscribe: %v", replica.name, err)
			}
			if !full.Receive() {
				t.Fatalf("%s full Add envelope: %v", replica.name, full.Err())
			}
			frame := full.Msg().GetMutation()
			if frame == nil || frame.GetSeq() != aSeq ||
				!bytes.Equal(frame.GetOrigin(), a.config.NodeID[:]) {
				t.Fatalf("%s full Add origin/seq = %+v", replica.name, full.Msg())
			}
			items := frame.GetOp().GetReplicatedReceiptEdgeAdd().GetItems()
			if len(items) != 2 {
				t.Fatalf("%s full Add items = %+v", replica.name, frame)
			}
			for i, item := range items {
				if item.GetCausallyAccepted() != replica.accepted[i] ||
					!proto.Equal(item.GetOriginal(), edges[i]) ||
					!bytes.Equal(item.GetReceipt().GetOperationId(), request.GetReceiptContext().GetOperationIds()[i]) ||
					item.GetReceipt().GetOriginalResult().GetAddEdgeEffectiveWeight() != []float32{2, 3}[i] {
					t.Fatalf("%s receiver-local Add item[%d] = %+v, want accepted %t with original result",
						replica.name, i, item, replica.accepted[i])
				}
			}
			if err := full.Close(); err != nil {
				t.Fatalf("%s close full stream: %v", replica.name, err)
			}
		})
	}
}

// Synthetic log entries exercise malformed/fail-closed projection over
// Connect/h2c; these fixtures are not public receipt admission proofs.
func TestMutationWire_ReceiptEdgeDeleteTailPreservesEffectsAndFailsClosed(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	origin := hlc.NodeID{0xD1, 0x15}
	node := newPumpNode(t, origin)
	rep := newReplicationRawClient(t, node.url)
	wantAccepted := [][]bool{{true, false}, {false}}
	for seq, accepted := range wantAccepted {
		mutation, stamp := receiptEdgeDeleteTailFixture(t, origin, uint64(seq+1), accepted)
		if _, err := node.log.Append(mutation, stamp); err != nil {
			t.Fatal(err)
		}
	}

	unopted, err := rep.Subscribe(ctx, connect.NewRequest(&pb.SubscribeRequest{FromLocalSeq: 1}))
	if err == nil {
		if unopted.Receive() {
			t.Fatalf("receipt-less full Subscribe received downgrade frame: %+v", unopted.Msg())
		}
		err = unopted.Err()
		_ = unopted.Close()
	}
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("receipt-less full Subscribe error = %v, want InvalidArgument", err)
	}
	full, err := rep.Subscribe(ctx, connect.NewRequest(&pb.SubscribeRequest{FromLocalSeq: 1, AcceptReceiptEnvelopes: true}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = full.Close() }()
	for seq, accepted := range wantAccepted {
		mutation := tailMutation(t, full, origin, uint64(seq+1))
		items := mutation.GetOp().GetReplicatedReceiptEdgeDelete().GetItems()
		if len(items) != len(accepted) || mutation.GetOp().GetDeleteEdges() != nil {
			t.Fatalf("receipt full frame %d lost envelope: %+v", seq+1, full.Msg())
		}
		for index, item := range items {
			if item.GetCausallyAccepted() != accepted[index] || item.GetReceipt().GetOriginalResult().GetDeleteEdgeExisted() != accepted[index] ||
				item.GetKey().GetTail() != "edge/tail" || item.GetKey().GetHead() != "edge/"+strconv.Itoa(index) {
				t.Fatalf("receipt frame %d changed exact item %d: %+v", seq+1, index, item)
			}
		}
	}
	bad, stamp := receiptEdgeDeleteTailFixture(t, origin, 3, []bool{false})
	bad.GetOp().GetReplicatedReceiptEdgeDelete().Items[0].Receipt.IntentSha256[0] ^= 1
	if _, err := node.log.Append(bad, stamp); err != nil {
		t.Fatal(err)
	}
	malformed, err := rep.Subscribe(ctx, connect.NewRequest(&pb.SubscribeRequest{FromLocalSeq: 3, AcceptReceiptEnvelopes: true}))
	if err == nil {
		if malformed.Receive() {
			t.Fatalf("malformed receipt full frame escaped: %+v", malformed.Msg())
		}
		err = malformed.Err()
		_ = malformed.Close()
	}
	if connect.CodeOf(err) != connect.CodeInternal {
		t.Fatalf("malformed receipt full error = %v, want Internal", err)
	}
}

func TestMutationWire_VertexReceiptTailsPreserveEffectsAndFailClosed(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	origin := hlc.NodeID{0xD1, 0x16}
	node := newPumpNode(t, origin)
	rep := newReplicationRawClient(t, node.url)
	put, putStamp, deleteMutation, deleteStamp := receiptVertexTailFixtures(t, origin)
	if _, err := node.log.Append(put, putStamp); err != nil {
		t.Fatal(err)
	}
	if _, err := node.log.Append(deleteMutation, deleteStamp); err != nil {
		t.Fatal(err)
	}

	legacy, err := rep.Subscribe(ctx, connect.NewRequest(&pb.SubscribeRequest{FromLocalSeq: 1}))
	if err == nil {
		if legacy.Receive() {
			t.Fatalf("legacy full Subscribe received Vertex receipt frame: %+v", legacy.Msg())
		}
		err = legacy.Err()
		_ = legacy.Close()
	}
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("legacy Vertex receipt Subscribe = %v, want InvalidArgument", err)
	}

	full, err := rep.Subscribe(ctx, connect.NewRequest(&pb.SubscribeRequest{
		FromLocalSeq: 1, AcceptReceiptEnvelopes: true,
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = full.Close() }()
	if !full.Receive() {
		t.Fatalf("Vertex Put full frame: %v", full.Err())
	}
	putFrame := full.Msg().GetMutation()
	putCall := putFrame.GetOp().GetReplicatedReceiptVertexPut()
	if putFrame.GetSeq() != 1 || putCall == nil || len(putCall.GetItems()) != 3 ||
		putCall.GetItems()[0].GetOriginal().GetExpiration() != nil ||
		putCall.GetItems()[0].GetAccepted().GetLive().GetExpiration() != nil ||
		putCall.GetItems()[1].GetAccepted() != nil ||
		putCall.GetItems()[2].GetAccepted().GetCausalBarrier().GetKey() != "vertex/expired" {
		t.Fatalf("Vertex Put receipt envelope changed over h2c: %+v", full.Msg())
	}
	if !full.Receive() {
		t.Fatalf("Vertex Delete full frame: %v", full.Err())
	}
	deleteFrame := full.Msg().GetMutation()
	deleteCall := deleteFrame.GetOp().GetReplicatedReceiptVertexDelete()
	if deleteFrame.GetSeq() != 2 || deleteCall == nil || len(deleteCall.GetItems()) != 2 ||
		deleteCall.GetItems()[0].GetReceipt().GetOriginalResult().GetDeleteVertexExisted() != true ||
		deleteCall.GetItems()[1].GetReceipt().GetOriginalResult().GetDeleteVertexExisted() ||
		deleteCall.GetItems()[0].GetCausallyAccepted() ||
		deleteCall.GetItems()[1].GetCausallyAccepted() {
		t.Fatalf("Vertex Delete receipt envelope changed over h2c: %+v", full.Msg())
	}

	bad := proto.Clone(deleteMutation).(*pb.Mutation)
	bad.Seq = 3
	bad.Hlc.Logical++
	bad.GetOp().GetReplicatedReceiptVertexDelete().Items[1].Receipt.LogicalCallId[0] ^= 1
	if _, err := node.log.Append(bad, hlc.Timestamp{
		WallNs: bad.GetHlc().GetWallNs(), Logical: bad.GetHlc().GetLogical(), NodeID: origin,
	}); err != nil {
		t.Fatal(err)
	}
	malformed, err := rep.Subscribe(ctx, connect.NewRequest(&pb.SubscribeRequest{
		FromLocalSeq: 3, AcceptReceiptEnvelopes: true,
	}))
	if err == nil {
		if malformed.Receive() {
			t.Fatalf("mixed-group Vertex receipt frame escaped: %+v", malformed.Msg())
		}
		err = malformed.Err()
		_ = malformed.Close()
	}
	if connect.CodeOf(err) != connect.CodeInternal {
		t.Fatalf("mixed-group Vertex receipt Subscribe = %v, want Internal", err)
	}
}

func newScopedCDCWire(t *testing.T, data *service.LanternService) graphv1connect.LanternChangeServiceClient {
	t.Helper()
	adapter, err := service.NewChangeConnectHandler(data, service.ChangeServiceOptions{
		CursorKeys: []service.ChangeCursorKey{{Version: 1, Key: [32]byte{7}}}, CurrentKeyVersion: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, handler := graphv1connect.NewLanternChangeServiceHandler(adapter)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return graphv1connect.NewLanternChangeServiceClient(server.Client(), server.URL)
}

func openScopedCDCStream(t *testing.T, ctx context.Context, client graphv1connect.LanternChangeServiceClient, prefix string) *connect.ServerStreamForClient[pb.WatchChangesResponse] {
	t.Helper()
	feed, err := client.WatchChanges(ctx, connect.NewRequest(&pb.WatchChangesRequest{
		Prefix: prefix, Bootstrap: true, Projection: pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY,
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = feed.Close() })
	if !feed.Receive() || !feed.Msg().GetBootstrap() || len(feed.Msg().GetCursor()) == 0 || len(feed.Msg().GetInvalidations()) != 0 {
		t.Fatalf("invalid scoped CDC bootstrap: (%v,%v)", feed.Msg(), feed.Err())
	}
	return feed
}

func nextScopedInvalidations(t *testing.T, feed *connect.ServerStreamForClient[pb.WatchChangesResponse]) []*pb.ChangeInvalidation {
	t.Helper()
	for feed.Receive() {
		if entries := feed.Msg().GetInvalidations(); len(entries) != 0 {
			return entries
		}
	}
	t.Fatalf("missing scoped CDC invalidation: %v", feed.Err())
	return nil
}

func TestScopedCDC_ExactVictimsAndIdentityPayload(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	node := newPumpNode(t, hlc.NodeID{0xD1, 0x01})
	changes := newScopedCDCWire(t, node.svc.WithDataNamespace())
	if _, err := node.raw.PutVertices(ctx, connect.NewRequest(&pb.PutVerticesRequest{Vertices: []*pb.Vertex{
		{Key: "cap/one", Value: &pb.Vertex_String_{String_: "PRIVATE-VALUE"}},
		{Key: "cap/two", Value: &pb.Vertex_String_{String_: "PRIVATE-VALUE"}},
	}})); err != nil {
		t.Fatal(err)
	}
	feed := openScopedCDCStream(t, ctx, changes, "")
	if _, err := node.raw.DeleteVerticesByPrefix(ctx, connect.NewRequest(&pb.DeleteVerticesByPrefixRequest{Prefix: "cap/", Limit: 1})); err != nil {
		t.Fatal(err)
	}
	if _, err := node.raw.AddEdge(ctx, connect.NewRequest(&pb.AddEdgeRequest{Edge: &pb.Edge{Tail: "edge/a", Head: "edge/b", Weight: 72.5}, ContribId: []byte("PRIVATE-CONTRIBUTION-ID!")})); err != nil {
		t.Fatal(err)
	}
	if _, err := node.raw.PutEdge(ctx, connect.NewRequest(&pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "edge/a", Head: "edge/c", Weight: 91.25}})); err != nil {
		t.Fatal(err)
	}
	if _, err := node.raw.DeleteEdge(ctx, connect.NewRequest(&pb.DeleteEdgeRequest{Tail: "edge/a", Head: "edge/b"})); err != nil {
		t.Fatal(err)
	}
	for _, expected := range []*pb.EdgeKey{nil, {Tail: "edge/a", Head: "edge/b"}, {Tail: "edge/a", Head: "edge/c"}, {Tail: "edge/a", Head: "edge/b"}} {
		entries := nextScopedInvalidations(t, feed)
		if len(entries) != 1 || entries[0].GetCurrentImage() != nil {
			t.Fatalf("unexpected identity projection: %+v", feed.Msg())
		}
		if expected == nil {
			victim := entries[0].GetVertexKey()
			if victim != "cap/one" && victim != "cap/two" {
				t.Fatalf("prefix did not project exact victim: %+v", feed.Msg())
			}
			survivor := "cap/one"
			if victim == survivor {
				survivor = "cap/two"
			}
			if _, err := node.raw.GetVertex(ctx, connect.NewRequest(&pb.GetVertexRequest{Key: survivor})); err != nil {
				t.Fatalf("capped prefix removed survivor: %v", err)
			}
		} else if !proto.Equal(entries[0].GetEdgeKey(), expected) {
			t.Fatalf("edge operation projected wrong pair: %+v", entries[0])
		}
		encoded, err := protojson.Marshal(feed.Msg())
		if err != nil {
			t.Fatal(err)
		}
		for _, hidden := range []string{"PRIVATE-VALUE", "PRIVATE-CONTRIBUTION-ID!", "72.5", "91.25"} {
			if strings.Contains(string(encoded), hidden) {
				t.Fatalf("scoped identity frame leaked payload: %s", encoded)
			}
		}
	}
}

func TestScopedCDC_CappedEdgePrefixProjectsOnlyCommittedVictim(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	node := newPumpNode(t, hlc.NodeID{0xD1, 0x06})
	changes := newScopedCDCWire(t, node.svc.WithDataNamespace())
	for _, head := range []string{"cap/one", "cap/two"} {
		if _, err := node.raw.PutEdge(ctx, connect.NewRequest(&pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "cap/tail", Head: head, Weight: 9}})); err != nil {
			t.Fatal(err)
		}
	}
	feed := openScopedCDCStream(t, ctx, changes, "cap/")
	deleted, err := node.raw.DeleteEdgesByPrefix(ctx, connect.NewRequest(&pb.DeleteEdgesByPrefixRequest{TailPrefix: "cap/", HeadPrefix: "cap/", Limit: 1}))
	if err != nil || deleted.Msg.GetDeleted() != 1 {
		t.Fatalf("capped edge delete = (%v,%v)", deleted, err)
	}
	entries := nextScopedInvalidations(t, feed)
	if len(entries) != 1 || entries[0].GetCurrentImage() != nil {
		t.Fatalf("prefix projected wrong victim set: %+v", feed.Msg())
	}
	victim := entries[0].GetEdgeKey()
	if victim.GetTail() != "cap/tail" || (victim.GetHead() != "cap/one" && victim.GetHead() != "cap/two") {
		t.Fatalf("wrong edge victim: %+v", victim)
	}
	survivor := "cap/one"
	if victim.GetHead() == survivor {
		survivor = "cap/two"
	}
	if _, err := node.raw.GetEdge(ctx, connect.NewRequest(&pb.GetEdgeRequest{Tail: "cap/tail", Head: survivor})); err != nil {
		t.Fatalf("capped edge prefix deleted survivor: %v", err)
	}
}

func TestMutationWire_SnapshotInstallGapsExistingStream(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	source := newPumpNodeWithSearch(t, hlc.NodeID{0xD1, 0x07}, 2, true)
	follower := newPumpNode(t, hlc.NodeID{0xD1, 0x08})
	for i := 0; i < 6; i++ {
		if _, err := source.raw.PutVertex(ctx, connect.NewRequest(&pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "snapshot/" + strconv.Itoa(i)}})); err != nil {
			t.Fatal(err)
		}
	}
	feed := fullMutationTail(t, ctx, follower.url, 1)
	if got := feed.ResponseHeader().Get("Lantern-Replication-Stream-Admission"); got != "accepted-v1" {
		t.Fatalf("full stream did not admit the pre-Snapshot cut: %q", got)
	}
	metrics := &tombstoneSnapshotMetrics{failed: make(chan struct{}, 1), snapshots: make(chan struct{}, 1)}
	follower.startPumpWithMetrics(ctx, t, []string{source.url}, metrics)
	select {
	case <-metrics.snapshots:
	case <-metrics.failed:
		t.Fatal("peer Snapshot recovery failed")
	case <-ctx.Done():
		t.Fatal("peer Snapshot recovery did not complete")
	}
	if _, ok := follower.cache.GetVertex("snapshot/5"); !ok {
		t.Fatal("peer Snapshot did not change the graph")
	}
	if feed.Receive() || connect.CodeOf(feed.Err()) != connect.CodeFailedPrecondition {
		t.Fatalf("full stream survived an unlogged Snapshot graph change: (%v,%v)", feed.Msg(), feed.Err())
	}
	status, err := newReplicationRawClient(t, follower.url).PeerStatus(ctx,
		connect.NewRequest(&pb.PeerStatusRequest{OriginScope: &pb.PeerStatusRequest_Origin{Origin: source.nodeID[:]}}))
	if err != nil || len(status.Msg.GetOrigins()) != 1 || status.Msg.GetOrigins()[0].GetLastSeq() != 6 ||
		!bytes.Equal(status.Msg.GetOrigins()[0].GetOrigin(), source.nodeID[:]) {
		t.Fatalf("peer status missed verified Snapshot cutoff: (%v,%v)", status, err)
	}
}

func TestMutationWire_AntiEntropySnapshotGapsExistingStream(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	source := newPumpNodeWithSearch(t, hlc.NodeID{0xD1, 0x09}, 2, true)
	follower := newPumpNode(t, hlc.NodeID{0xD1, 0x0A})
	for i := 0; i < 6; i++ {
		if _, err := source.raw.PutVertex(ctx, connect.NewRequest(&pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "anti-snapshot/" + strconv.Itoa(i)}})); err != nil {
			t.Fatal(err)
		}
	}
	feed := fullMutationTail(t, ctx, follower.url, 1)
	if got := feed.ResponseHeader().Get("Lantern-Replication-Stream-Admission"); got != "accepted-v1" {
		t.Fatalf("full stream did not admit the pre-Snapshot cut: %q", got)
	}
	anti := replication.NewAntiEntropy(replication.AntiEntropyConfig{
		NodeID: follower.nodeID, Peers: []string{source.url}, Interval: 20 * time.Millisecond,
		SubscribeTimeout: time.Second, HTTPClient: h2cClient(),
	}, follower.svc, follower.svc, replication.NewGraphOnlySnapshotInstaller(follower.svc, follower.cache, graphSnapshotSpoolConfig(t)))
	antiCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- anti.Run(antiCtx) }()
	t.Cleanup(func() {
		stop()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Log("anti-entropy did not stop within 2s")
		}
	})
	for follower.svc.LocalSeq(source.nodeID) < 6 {
		select {
		case <-ctx.Done():
			t.Fatal("anti-entropy Snapshot did not advance the source cutoff")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if _, ok := follower.cache.GetVertex("anti-snapshot/5"); !ok {
		t.Fatal("anti-entropy Snapshot did not change the graph")
	}
	if feed.Receive() || connect.CodeOf(feed.Err()) != connect.CodeFailedPrecondition {
		t.Fatalf("full stream survived anti-entropy Snapshot: (%v,%v)", feed.Msg(), feed.Err())
	}
}

type checkpointHoldWAL struct {
	calls   atomic.Int32
	entered chan struct{}
	release chan struct{}
}

func (w *checkpointHoldWAL) Write(mutationlog.Entry) error {
	if w.calls.Add(1) == 1 {
		close(w.entered)
		<-w.release
	}
	return nil
}

func TestScopedCDC_BootstrapAndTailSharePublicationCut(t *testing.T) {
	for _, mode := range []string{"local", "relay"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			wal := &checkpointHoldWAL{entered: make(chan struct{}), release: make(chan struct{})}
			node := newPumpNodeWithWAL(t, hlc.NodeID{0xD1, 0x03}, 16, true, wal)
			changes := newScopedCDCWire(t, node.svc.WithDataNamespace())
			var release sync.Once
			finishWrite := func() { release.Do(func() { close(wal.release) }) }
			defer finishWrite()
			writeDone := make(chan error, 1)
			origin := node.nodeID
			if mode == "local" {
				go func() {
					_, err := node.raw.PutVertex(ctx, connect.NewRequest(&pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "cut/first"}}))
					writeDone <- err
				}()
			} else {
				origin = hlc.NodeID{0xD1, 0x04}
				go func() {
					writeDone <- node.svc.ApplyMutation(ctx, &pb.Mutation{
						Seq: 1, Origin: origin[:], NamespaceFormat: "namespaced-v1",
						Hlc: &pb.HLCTimestamp{NodeId: origin[:], WallNs: time.Now().UnixNano()},
						Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertices{PutVertices: &pb.PutVerticesRequest{
							Vertices: []*pb.Vertex{{Key: "data:cut/first"}},
						}}},
					})
				}()
			}
			select {
			case <-wal.entered:
			case err := <-writeDone:
				t.Fatalf("write exited before entering WAL: %v", err)
			case <-ctx.Done():
				t.Fatal("write never entered WAL")
			}
			type opened struct {
				feed *connect.ServerStreamForClient[pb.WatchChangesResponse]
				err  error
			}
			first := make(chan opened, 1)
			go func() {
				feed, err := changes.WatchChanges(ctx, connect.NewRequest(&pb.WatchChangesRequest{
					Prefix: "cut/", Projection: pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY, Bootstrap: true,
				}))
				if err == nil {
					if !feed.Receive() {
						err = feed.Err()
					}
				}
				first <- opened{feed: feed, err: err}
			}()
			select {
			case got := <-first:
				t.Fatalf("bootstrap crossed graph-before-WAL cut: %+v", got)
			case <-time.After(150 * time.Millisecond):
			}
			finishWrite()
			if err := <-writeDone; err != nil {
				t.Fatalf("committing first write: %v", err)
			}
			got := <-first
			if got.err != nil {
				t.Fatal(got.err)
			}
			defer func() { _ = got.feed.Close() }()
			if !got.feed.Msg().GetBootstrap() || len(got.feed.Msg().GetCursor()) == 0 || len(got.feed.Msg().GetInvalidations()) != 0 {
				t.Fatalf("invalid scoped bootstrap: %+v", got.feed.Msg())
			}
			if _, err := node.raw.GetVertex(ctx, connect.NewRequest(&pb.GetVertexRequest{Key: "cut/first"})); err != nil {
				t.Fatalf("read at the committed bootstrap cut: %v", err)
			}
			if _, err := node.raw.PutVertex(ctx, connect.NewRequest(&pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "cut/second"}})); err != nil {
				t.Fatal(err)
			}
			entries := nextScopedInvalidations(t, got.feed)
			if len(entries) != 1 || entries[0].GetVertexKey() != "cut/second" {
				t.Fatalf("scoped tail missed post-bootstrap write: %+v", got.feed.Msg())
			}
		})
	}
}
