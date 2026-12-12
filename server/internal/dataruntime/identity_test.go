package dataruntime

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/tarp"
)

func testIdentityMutation(seq uint64, op *pb.MutationOp) *pb.Mutation {
	return &pb.Mutation{Seq: seq, Origin: []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}, Hlc: &pb.HLCTimestamp{NodeId: []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}}, Op: op}
}

func TestProjectMutationIdentities(t *testing.T) {
	t.Run("values and contribution IDs never enter identity frames", func(t *testing.T) {
		vertex := &pb.Vertex{Key: "safe-key", Value: &pb.Vertex_String_{String_: "PRIVATE-VALUE"}}
		mutation := testIdentityMutation(1, &pb.MutationOp{Op: &pb.MutationOp_ReplicatedPutVertices{ReplicatedPutVertices: &pb.ReplicatedPutVertices{Entries: []*pb.ReplicatedPutVertex{{Outcome: &pb.ReplicatedPutVertex_Live{Live: vertex}}, {Outcome: &pb.ReplicatedPutVertex_CausalBarrier{CausalBarrier: &pb.VertexCausalBarrier{Key: "barrier"}}}}}}})
		var frames []*pb.SubscribeResponse
		if err := projectMutationIdentities(mutation, func(frame *pb.SubscribeResponse) error { frames = append(frames, frame); return nil }); err != nil {
			t.Fatal(err)
		}
		if len(frames) != 1 || frames[0].GetMutation() != nil || frames[0].GetCheckpoint() != nil {
			t.Fatalf("unexpected frame shape: %+v", frames)
		}
		chunk := frames[0].GetIdentityChunk()
		if chunk.GetOperation() != pb.IdentityOperation_IDENTITY_OPERATION_PUT_VERTEX || !chunk.GetIsLast() || len(chunk.GetVertexKeys()) != 2 || chunk.GetVertexKeys()[0] != "safe-key" || chunk.GetVertexKeys()[1] != "barrier" {
			t.Fatalf("wrong projected identities: %+v", chunk)
		}
		encoded, err := protojson.Marshal(frames[0])
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(encoded), "PRIVATE-VALUE") {
			t.Fatalf("identity frame leaked graph value: %s", encoded)
		}
	})
	t.Run("Add hides weight and ContribID", func(t *testing.T) {
		mutation := testIdentityMutation(2, &pb.MutationOp{Op: &pb.MutationOp_AddEdges{AddEdges: &pb.AddEdgesRequest{Edges: []*pb.Edge{{Tail: "tail", Head: "head", Weight: 72.5}}, ContribIds: [][]byte{[]byte("PRIVATE-CONTRIBUTION-ID")}}}})
		var frame *pb.SubscribeResponse
		if err := projectMutationIdentities(mutation, func(v *pb.SubscribeResponse) error { frame = v; return nil }); err != nil {
			t.Fatal(err)
		}
		chunk := frame.GetIdentityChunk()
		if chunk.GetOperation() != pb.IdentityOperation_IDENTITY_OPERATION_ADD_EDGE || len(chunk.GetEdgeKeys()) != 1 || chunk.GetEdgeKeys()[0].GetTail() != "tail" || chunk.GetEdgeKeys()[0].GetHead() != "head" {
			t.Fatalf("wrong edge identity: %+v", chunk)
		}
		encoded, err := protojson.Marshal(frame)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(encoded), "PRIVATE-CONTRIBUTION-ID") || strings.Contains(string(encoded), "72.5") {
			t.Fatalf("identity frame leaked edge payload: %s", encoded)
		}
	})
	t.Run("contribution Delete invalidates edge without exposing ContribID or deadline", func(t *testing.T) {
		contributionID := []byte("PRIVATE-CONTRIBUTION-ID!")
		mutation := testIdentityMutation(8, &pb.MutationOp{Op: &pb.MutationOp_DeleteEdgeContributions{
			DeleteEdgeContributions: &pb.DeleteEdgeContributionsRequest{Contributions: []*pb.EdgeContributionKey{
				{Tail: "tail", Head: "head", ContribId: contributionID},
			}},
		}})
		var frame *pb.SubscribeResponse
		if err := projectMutationIdentities(mutation, func(v *pb.SubscribeResponse) error {
			frame = v
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		chunk := frame.GetIdentityChunk()
		if chunk.GetOperation() != pb.IdentityOperation_IDENTITY_OPERATION_DELETE_EDGE_CONTRIBUTION ||
			len(chunk.GetEdgeKeys()) != 1 || chunk.GetEdgeKeys()[0].GetTail() != "tail" ||
			chunk.GetEdgeKeys()[0].GetHead() != "head" {
			t.Fatalf("wrong contribution Delete identity: %+v", chunk)
		}
		encoded, err := protojson.Marshal(frame)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(encoded), string(contributionID)) || strings.Contains(string(encoded), "contribId") {
			t.Fatalf("identity frame leaked contribution ID: %s", encoded)
		}
	})
	t.Run("nil repeated items still invalidate their zero-value identity", func(t *testing.T) {
		for _, op := range []*pb.MutationOp{
			{Op: &pb.MutationOp_PutVertices{PutVertices: &pb.PutVerticesRequest{Vertices: []*pb.Vertex{nil}}}},
			{Op: &pb.MutationOp_AddEdges{AddEdges: &pb.AddEdgesRequest{Edges: []*pb.Edge{nil}}}},
			{Op: &pb.MutationOp_PutEdges{PutEdges: &pb.PutEdgesRequest{Edges: []*pb.Edge{nil}}}},
		} {
			var frame *pb.SubscribeResponse
			if err := projectMutationIdentities(testIdentityMutation(2, op), func(v *pb.SubscribeResponse) error { frame = v; return nil }); err != nil {
				t.Fatal(err)
			}
			chunk := frame.GetIdentityChunk()
			if chunk == nil || len(chunk.GetVertexKeys())+len(chunk.GetEdgeKeys()) != 1 {
				t.Fatalf("malformed repeated item silently omitted: %+v", chunk)
			}
		}
	})
	t.Run("1025 victims span two bounded chunks", func(t *testing.T) {
		keys := make([]string, 1025)
		for i := range keys {
			keys[i] = "victim"
		}
		mutation := testIdentityMutation(3, &pb.MutationOp{Op: &pb.MutationOp_DeleteVertices{DeleteVertices: &pb.DeleteVerticesRequest{Keys: keys}}})
		var frames []*pb.SubscribeResponse
		if err := projectMutationIdentities(mutation, func(v *pb.SubscribeResponse) error { frames = append(frames, v); return nil }); err != nil {
			t.Fatal(err)
		}
		if len(frames) != 2 || frames[0].GetIdentityChunk().GetIsLast() || !frames[1].GetIdentityChunk().GetIsLast() || len(frames[0].GetIdentityChunk().GetVertexKeys()) != 1024 || frames[1].GetIdentityChunk().GetFirstItemIndex() != 1024 || frames[1].GetIdentityChunk().GetChunkIndex() != 1 {
			t.Fatalf("wrong chunk boundary: %+v", frames)
		}
		for _, frame := range frames {
			if proto.Size(frame) > maxIdentityFrameBytes {
				t.Fatalf("oversize identity frame: %d", proto.Size(frame))
			}
		}
	})
	t.Run("byte cap and final empty marker", func(t *testing.T) {
		keys := []string{strings.Repeat("x", 700_000), strings.Repeat("y", 700_000)}
		mutation := testIdentityMutation(4, &pb.MutationOp{Op: &pb.MutationOp_DeleteVertices{DeleteVertices: &pb.DeleteVerticesRequest{Keys: keys}}})
		var frames []*pb.SubscribeResponse
		if err := projectMutationIdentities(mutation, func(v *pb.SubscribeResponse) error { frames = append(frames, v); return nil }); err != nil {
			t.Fatal(err)
		}
		if len(frames) != 2 || proto.Size(frames[0]) > maxIdentityFrameBytes || proto.Size(frames[1]) > maxIdentityFrameBytes {
			t.Fatalf("byte-capped frames = %d", len(frames))
		}
		tooLarge := testIdentityMutation(5, &pb.MutationOp{Op: &pb.MutationOp_DeleteVertices{DeleteVertices: &pb.DeleteVerticesRequest{Keys: []string{strings.Repeat("z", maxIdentityFrameBytes)}}}})
		if err := projectMutationIdentities(tooLarge, func(*pb.SubscribeResponse) error { t.Fatal("sent oversized frame"); return nil }); connect.CodeOf(err) != connect.CodeResourceExhausted {
			t.Fatalf("oversized item error = %v", err)
		}
		var empty *pb.IdentityChunk
		if err := projectMutationIdentities(testIdentityMutation(6, &pb.MutationOp{Op: &pb.MutationOp_DeleteVertices{DeleteVertices: &pb.DeleteVerticesRequest{}}}), func(v *pb.SubscribeResponse) error { empty = v.GetIdentityChunk(); return nil }); err != nil {
			t.Fatal(err)
		}
		if empty == nil || !empty.GetIsLast() || len(empty.GetVertexKeys()) != 0 {
			t.Fatalf("missing final empty marker: %+v", empty)
		}
	})
	t.Run("legacy predicate fails closed", func(t *testing.T) {
		mutation := testIdentityMutation(7, &pb.MutationOp{Op: &pb.MutationOp_DeleteVerticesByPrefix{DeleteVerticesByPrefix: &pb.DeleteVerticesByPrefixRequest{Prefix: "limited/", Limit: 1}}})
		if err := projectMutationIdentities(mutation, func(*pb.SubscribeResponse) error { t.Fatal("sent legacy predicate"); return nil }); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("legacy predicate error = %v", err)
		}
	})
}

func visitTestOriginFrontier(frontier map[hlc.NodeID]uint64) func(func(OriginState) error) error {
	return func(visit func(OriginState) error) error {
		for origin, last := range frontier {
			if err := visit(OriginState{Origin: origin, LastSeq: last}); err != nil {
				return err
			}
		}
		return nil
	}
}

func TestRetainedResumeStart(t *testing.T) {
	origin := "0102030405060708090a0b0c0d0e0f10"
	originID := hlc.NodeID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	entry := func(seq uint64) mutationlog.Entry {
		return mutationlog.Entry{Seq: seq, Op: testIdentityMutation(seq, &pb.MutationOp{Op: &pb.MutationOp_DeleteVertices{DeleteVertices: &pb.DeleteVerticesRequest{Keys: []string{"x"}}}})}
	}
	frontier := map[hlc.NodeID]uint64{originID: 3}
	// The replica-local ring interleaves origins and uses different sequence
	// numbers than either writer. The second origin is new to the consumer.
	other := "02000000000000000000000000000000"
	otherID := hlc.NodeID{2}
	mixed := []mutationlog.Entry{entry(1), entry(2), {Op: relayOrigin{Origin: otherID, Seq: 1}}, entry(3)}
	for i := range mixed {
		mixed[i].Seq = uint64(40 + i)
	}
	for _, tc := range []struct {
		cursor map[string]uint64
		start  uint64
	}{
		{map[string]uint64{origin: 2}, 41},
		{map[string]uint64{origin: 4}, 42},
		{map[string]uint64{origin: 4, other: 2}, 44},
	} {
		got, err := retainedResumeStart(t.Context(), tc.cursor, slices.Values(mixed), 44, visitTestOriginFrontier(map[hlc.NodeID]uint64{originID: 3, otherID: 1}))
		if err != nil || got != tc.start {
			t.Fatalf("resume %v at %d, %v; want local seq %d", tc.cursor, got, err, tc.start)
		}
	}
	for _, retained := range [][]mutationlog.Entry{{entry(1), entry(3)}, {entry(2)}} {
		if _, err := retainedResumeStart(t.Context(), map[string]uint64{origin: 2}, slices.Values(retained), 4, visitTestOriginFrontier(frontier)); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("hole did not gap: %v", err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := retainedResumeStart(ctx, nil, slices.Values(mixed), 44, func(func(OriginState) error) error {
		t.Fatal("canceled replay admission visited the frontier")
		return nil
	}); connect.CodeOf(err) != connect.CodeCanceled {
		t.Fatalf("canceled replay admission = %v", err)
	}
	if _, err := parseOriginCursor(map[string]uint64{"ABC": 1}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("malformed origin accepted: %v", err)
	}
	if _, err := parseOriginCursor(map[string]uint64{origin: 0}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("zero cursor accepted: %v", err)
	}
}

func TestNativeRetainedResumeProof(t *testing.T) {
	ref := func(local uint64, id hlc.NodeID, seq uint64) mutationlog.Entry {
		return mutationlog.Entry{Seq: local, Op: relayOrigin{Origin: id, Seq: seq, bytes: 1}}
	}
	t.Run("FixedBacking", func(t *testing.T) {
		const capacity = 386
		id := func(i int) hlc.NodeID { return hlc.NodeID{1, byte(i >> 8), byte(i)} }
		cursor := map[string]uint64{strings.Repeat("f", 32): 2} // Ahead of an absent Origin.
		// A fixed binary representation also rules out map, slice or pointer backing.
		size := binary.Size(nativeRetainedResumeProof{})
		if size < 0 || size > 32 {
			t.Fatalf("proof retained more than two counters and one Origin: fixed bytes=%d", size)
		}
		for _, count := range []int{16, 129, 384} {
			refs := func(yield func(mutationlog.Entry) bool) {
				for i := range count {
					if !yield(ref(uint64(capacity-count+i+1), id(count-i), 1)) {
						return
					}
				}
			}
			frontier := func(visit func(OriginState) error) error {
				for i := 1; i <= count; i++ {
					if err := visit(OriginState{Origin: id(i), LastSeq: 1}); err != nil {
						return err
					}
				}
				return nil
			}
			var proof nativeRetainedResumeProof
			start, err := proof.resume(t.Context(), cursor, refs, capacity+1, frontier)
			if err != nil || start != uint64(capacity-count+1) || proof.needed != uint64(count) || proof.available != uint64(count) {
				t.Fatalf("%d Origins: wrong retained start or coverage: %d / %+v / %v", count, start, proof, err)
			}
			t.Logf("PROOF relay_capacity=%d qualifying_origins=%d fixed_bytes=%d earliest_local=%d", capacity, count, size, start)
		}
	})
	t.Run("ExhaustionOrder", func(t *testing.T) {
		a, b, c := hlc.NodeID{1}, hlc.NodeID{2}, hlc.NodeID{3}
		refs := slices.Values([]mutationlog.Entry{ref(41, a, 2), ref(42, b, math.MaxUint64), ref(43, c, 3), ref(44, a, 3)})
		visit := func(accept func(OriginState) error) error {
			for _, row := range []OriginState{{Origin: a, LastSeq: 3}, {Origin: b, LastSeq: math.MaxUint64}, {Origin: c, LastSeq: 3}} {
				if err := accept(row); err != nil {
					return err
				}
			}
			return nil
		}
		for _, tc := range []struct {
			next uint64
			code connect.Code
		}{{1, connect.CodeFailedPrecondition}, {2, connect.CodeResourceExhausted}} {
			cursor := map[string]uint64{hex.EncodeToString(a[:]): tc.next}
			var proof nativeRetainedResumeProof
			start, err := proof.resume(t.Context(), cursor, refs, 45, visit)
			if start != 0 || connect.CodeOf(err) != tc.code {
				t.Fatalf("cursor next %d: start=%d / %v, want %v", tc.next, start, err, tc.code)
			}
		}
	})
	t.Run("DemandDoesNotWrap", func(t *testing.T) {
		// Together the two floors need 2^64 + 1 positions; a wrapping sum
		// would equate that demand with the one available reference.
		a, b := hlc.NodeID{1}, hlc.NodeID{2}
		var proof nativeRetainedResumeProof
		start, err := proof.resume(t.Context(), nil, slices.Values([]mutationlog.Entry{ref(44, b, 3)}), 45, func(visit func(OriginState) error) error {
			if err := visit(OriginState{Origin: a, LastSeq: math.MaxUint64 - 1}); err != nil {
				return err
			}
			return visit(OriginState{Origin: b, LastSeq: 3})
		})
		if start != 0 || connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("overflowing history demand: start=%d err=%v", start, err)
		}
	})
	t.Run("CertifiedDataBeforeDeficit", func(t *testing.T) {
		rt, executor := openNamespacedStoredPrefixRuntime(t, t.TempDir())
		replica := rt.Replication()
		if err := rt.CertifyInstallation(executor, replica); err != nil {
			t.Fatal(err)
		}
		gapped, later := hlc.NodeID{2}, hlc.NodeID{3}
		commitResumeTarget(t, executor, gapped, 1)
		for i := 1; i <= rt.log.Cap(); i++ {
			commitResumeTarget(t, executor, later, uint64(i))
		}
		auth := newSnapshotTailAdmissionFixture(t, 1)
		refuse := func(want connect.Code) {
			t.Helper()
			ctx, cancel := auth.context(t, 0, 5*time.Second)
			defer cancel()
			sender := &countingResumeSender{}
			err := replica.Subscribe(ctx, &pb.SubscribeRequest{
				NamespaceFormat:  keyspace.Version,
				FromSeqPerOrigin: map[string]uint64{hex.EncodeToString(later[:]): uint64(rt.log.Cap()) + 1},
			}, sender)
			if pins := rt.GraphStore().StorageObservation().GraphReadViews; connect.CodeOf(err) != want || sender.sent != 0 || pins != 0 {
				t.Fatalf("refusal=%v frames=%d pins=%d, want %s without frames or pins", err, sender.sent, pins, want)
			}
			t.Logf("PROOF refusal=%v frames=0 graph_pins=0", err)
		}
		refuse(connect.CodeFailedPrecondition)
		if err := rt.GraphStore().Update(func(gen uint64, _ *tarp.Snapshot, batch *tarp.WriteBatch) error {
			batch.Delete(tarpOriginKey(gen, later))
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		refuse(connect.CodeDataLoss)
	})
	t.Run("CanceledAtSettlement", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var proof nativeRetainedResumeProof
		_, err := proof.resume(ctx, nil, slices.Values([]mutationlog.Entry(nil)), 45, func(visit func(OriginState) error) error {
			if err := visit(OriginState{Origin: hlc.NodeID{1}, LastSeq: 1}); err != nil {
				return err
			}
			cancel()
			return nil
		})
		if connect.CodeOf(err) != connect.CodeCanceled {
			t.Fatalf("pending deficit masked cancellation: %v", err)
		}
	})
}

type countingResumeSender struct{ sent int }

func (s *countingResumeSender) Send(*pb.SubscribeResponse) error {
	s.sent++
	return nil
}

func BenchmarkProjectMutationIdentities(b *testing.B) {
	for _, count := range []int{1, 1024} {
		b.Run(strconv.Itoa(count)+"_vertices", func(b *testing.B) {
			vertices := make([]*pb.Vertex, count)
			for i := range vertices {
				vertices[i] = &pb.Vertex{Key: "bench/" + strconv.Itoa(i), Value: &pb.Vertex_String_{String_: "value-must-not-copy"}}
			}
			mutation := testIdentityMutation(1, &pb.MutationOp{Op: &pb.MutationOp_PutVertices{PutVertices: &pb.PutVerticesRequest{Vertices: vertices}}})
			b.ReportAllocs()
			b.SetBytes(int64(proto.Size(mutation)))
			for i := 0; i < b.N; i++ {
				if err := projectMutationIdentities(mutation, func(*pb.SubscribeResponse) error { return nil }); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestCreateIdentityProjectionIncludesAcceptedEdgesOnly(t *testing.T) {
	f := newReceiptEdgeDeleteFixture(t, nil)
	runtime := bindPublicReceiptFixtureForConcurrencyTest(t, f)
	for _, key := range []string{"a", "b"} {
		if err := f.cache.PutVertex(key, &pb.Vertex{Key: key}); err != nil {
			t.Fatal(err)
		}
	}
	request := &pb.CreateEdgesRequest{Edges: []*pb.Edge{{Tail: "a", Head: "b", Weight: 1}, {Tail: "a", Head: "b", Weight: 9}, {Tail: "a", Head: "private-missing", Weight: 1}}, ReceiptContext: publicReceiptContext(t, runtime, 0x41, 3)}
	if _, err := f.service.CreateEdges(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	entries := f.log.RetainedEntries()
	if len(entries) != 1 {
		t.Fatal(entries)
	}
	effect := entries[0].Op.(*edgeCreateEnvelope)
	var frames []*pb.SubscribeResponse
	if err := projectMutationIdentities(effect.GraphMutation(), func(frame *pb.SubscribeResponse) error { frames = append(frames, frame); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(frames) != 1 {
		t.Fatal(frames)
	}
	chunk := frames[0].GetIdentityChunk()
	if chunk.GetOperation() != pb.IdentityOperation_IDENTITY_OPERATION_PUT_EDGE || len(chunk.GetEdgeKeys()) != 1 || len(chunk.GetVertexKeys()) != 0 || chunk.GetEdgeKeys()[0].GetTail() != "a" || chunk.GetEdgeKeys()[0].GetHead() != "b" {
		t.Fatal(chunk)
	}
	wire, err := protojson.Marshal(frames[0])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(wire), "private-missing") || strings.Contains(string(wire), "operationId") || strings.Contains(string(wire), "weight") {
		t.Fatal("Create identity projection leaked rejected intent or receipt/value")
	}
	// A collision-only call advances only the private receipt sequence, never
	// fabricates an Edge invalidation or endpoint invalidation.
	request = &pb.CreateEdgesRequest{Edges: []*pb.Edge{{Tail: "a", Head: "b", Weight: 1}}, ReceiptContext: publicReceiptContext(t, runtime, 0x51, 1)}
	if _, err := f.service.CreateEdges(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	entries = f.log.RetainedEntries()
	effect = entries[len(entries)-1].Op.(*edgeCreateEnvelope)
	frames = nil
	if err := projectMutationIdentities(effect.GraphMutation(), func(frame *pb.SubscribeResponse) error { frames = append(frames, frame); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(frames) != 1 || frames[0].GetIdentityChunk().GetOperation() != pb.IdentityOperation_IDENTITY_OPERATION_RECEIPT_ONLY || len(frames[0].GetIdentityChunk().GetEdgeKeys()) != 0 {
		t.Fatal(frames)
	}
}
