package dataruntime

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/prototime"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestGraphOnlyPeerVertexWriterPreimageRefusalRollsBackStage(t *testing.T) {
	ctx := t.Context()
	rt := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 1)
	s := rt.Executor()
	peer := hlc.NodeID{2}
	stamp := rt.clock.Now()
	stamp.NodeID = peer
	key := keyspace.DataPrefix + "new"
	original := &pb.Mutation{
		Origin: peer[:], Seq: 1, Hlc: prototime.EncodeHLC(stamp), NamespaceFormat: keyspace.Version,
		Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: key}}}},
	}
	write := rt.tarp.stage
	rt.tarp.stage = func(context.Context, uint64, *tarp.Snapshot, graphstore.Writer, graphcache.StorageKeys[string], graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		return &mutationlog.DefiniteWALAbort{Cause: graphcache.ErrStoredVertexWriterPreimage}
	}
	err := s.ApplyMutation(ctx, original)
	rt.tarp.stage = write
	if connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, graphcache.ErrStoredVertexWriterPreimage) {
		t.Fatalf("rejected preimage = %v", err)
	}
	pending := s.pendingMutations[peer][1]
	if pending == nil || pending.applied || pending.walOp != nil || pending.faulted || s.publicationFaultCount != 0 || requireCommittedOriginSequence(t, s, peer) != 0 {
		t.Fatalf("rejected stage was retained as an applied Original: %+v", pending)
	}
	if _, found := rt.graph.GetVertex(key); found {
		t.Fatal("rejected stage changed the applied graph")
	}
	if err := s.ApplyMutation(ctx, original); err != nil {
		t.Fatal(err)
	}
	if _, found := rt.graph.GetVertex(key); !found || requireCommittedOriginSequence(t, s, peer) != 1 || s.pendingMutations[peer] != nil {
		t.Fatalf("retry did not publish and drain the original, found=%t frontier=%d", found, requireCommittedOriginSequence(t, s, peer))
	}
}

func TestGraphOnlyPeerVertexPutRepairsOriginalAcrossTTL(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, dir := t.Context(), t.TempDir()
		rt := openDurableD3SnapshotTestRuntime(t, dir, 1)
		s := rt.Executor()
		peer := hlc.NodeID{2}
		stamp := rt.clock.Now()
		stamp.NodeID = peer
		key := keyspace.DataPrefix + "repeated"
		deadline := time.Now().Add(time.Second)
		original := &pb.Mutation{
			Origin: peer[:], Seq: 1, Hlc: prototime.EncodeHLC(stamp), NamespaceFormat: keyspace.Version,
			Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertices{PutVertices: &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
				{Key: key, Expiration: timestamppb.New(time.Now().Add(-time.Second))},
				{Key: key, Value: &pb.Vertex_Bytes{Bytes: []byte("original")}, Expiration: timestamppb.New(deadline)},
			}}}},
		}
		write := rt.tarp.stage
		refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse certified attempt")}
		rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
			keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
		) error {
			if _, ok := writer.(*graphcache.VertexPutTransaction[string, *pb.Vertex]); !ok {
				t.Fatalf("fresh peer Put used %T", writer)
			}
			if err := write(ctx, gen, snap, batch, keys, writer); err != nil {
				return err
			}
			return refusal
		}
		err := s.ApplyMutation(ctx, original)
		rt.tarp.stage = write
		if !errors.Is(err, refusal) || connect.CodeOf(err) != connect.CodeUnavailable {
			t.Fatalf("definite refusal = %v", err)
		}
		pending := s.pendingMutations[peer][1]
		if pending == nil || !pending.applied || !pending.faulted || requireCommittedOriginSequence(t, s, peer) != 0 || rt.log.Len() != 0 {
			t.Fatalf("expected one exact applied Original with no committed cut: %+v", pending)
		}
		effect := pending.walOp.(*graphPutEffectEnvelope)
		wantAccepted := []graphPutAcceptedEffect{{Index: 0, Kind: graphPutEffectBarrier}, {Index: 1, Kind: graphPutEffectLive}}
		if effect.Mutation != pending.mutation || !slices.Equal(effect.Accepted, wantAccepted) ||
			effect.ownedVertices == nil || len(effect.ownedVertices.items) != 1 ||
			!effect.ownedVertices.items[0].expiration.Equal(deadline) {
			t.Fatalf("repair changed original slots or final effect: %+v", effect)
		}
		want, err := encodeGraphPutEffectWAL(effect)
		if err != nil {
			t.Fatal(err)
		}
		// A retry after this deadline must append the original live decision
		// even though assigning a new verdict now would produce a barrier.
		time.Sleep(time.Until(deadline))
		if err := s.ApplyMutation(ctx, original); err != nil {
			t.Fatal(err)
		}
		checkRelay := func(rt *ServingRuntime) {
			t.Helper()
			if rt.log.Len() != 1 || requireCommittedOriginSequence(t, rt.Executor(), peer) != 1 {
				t.Fatalf("repaired Origin was not selected exactly once: relay=%d origin=%d", rt.log.Len(), requireCommittedOriginSequence(t, rt.Executor(), peer))
			}
			if err := rt.log.VisitRetained(func(entry mutationlog.Entry) error {
				got, err := encodeGraphPutEffectWAL(entry.Op)
				if err != nil || !bytes.Equal(got, want) {
					t.Fatalf("repair changed the Original relay bytes: %v", err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		checkRelay(rt)
		if err := rt.Close(); err != nil {
			t.Fatal(err)
		}
		checkRelay(openDurableD3SnapshotTestRuntime(t, dir, 1))
	})
}

func TestGraphOnlyPeerVertexPutSupersededRollbackKeepsCommittedCut(t *testing.T) {
	ctx := t.Context()
	rt := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 1)
	s := rt.Executor()
	peer := hlc.NodeID{2}
	stamp := rt.clock.Now()
	stamp.NodeID = peer
	if _, err := s.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "existing"}}); err != nil {
		t.Fatal(err)
	}
	original := &pb.Mutation{
		Origin: peer[:], Seq: 1, Hlc: prototime.EncodeHLC(stamp), NamespaceFormat: keyspace.Version,
		Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{
			Key: keyspace.DataPrefix + "existing", Value: &pb.Vertex_String_{String_: "stale"},
		}}}},
	}
	write := rt.tarp.stage
	rt.tarp.stage = func(_ context.Context, _ uint64, _ *tarp.Snapshot, _ graphstore.Writer,
		_ graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		stage, ok := writer.(*graphcache.VertexPutTransaction[string, *pb.Vertex])
		if !ok || !slices.Equal(stage.Result().Outcomes, []graphcache.PutOutcome{graphcache.PutOutcomeSuperseded}) {
			t.Fatalf("expected an all-superseded stage, got %T", writer)
		}
		return &mutationlog.DefiniteWALAbort{Cause: graphcache.ErrStoredVertexWriterPreimage}
	}
	err := s.ApplyMutation(ctx, original)
	rt.tarp.stage = write
	if connect.CodeOf(err) != connect.CodeUnavailable || rt.graph.VertexCount() != 1 || rt.log.Len() != 1 ||
		requireCommittedOriginSequence(t, s, peer) != 0 {
		t.Fatalf("rejected zero-effect stage changed the committed cut or its count: %v", err)
	}
	if err := s.ApplyMutation(ctx, original); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: "existing"}); err != nil || got.GetVertex().GetString_() != "" {
		t.Fatalf("superseded mutation changed the selected vertex: %v/%v", got, err)
	}
	if rt.graph.VertexCount() != 1 || rt.log.Len() != 2 || requireCommittedOriginSequence(t, s, peer) != 1 {
		t.Fatal("zero-effect publication must advance only its Relay and Origin")
	}
}
