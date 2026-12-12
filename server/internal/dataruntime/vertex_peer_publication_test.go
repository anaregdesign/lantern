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
	"google.golang.org/protobuf/proto"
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

func TestGraphOnlyPeerBarrierRefusalOverEarlierFinitePut(t *testing.T) {
	for _, earlierFirst := range []bool{false, true} {
		name := "barrier first"
		if earlierFirst {
			name = "earlier Put first"
		}
		t.Run(name, func(t *testing.T) {
			ctx, dir := t.Context(), t.TempDir()
			rt := openDurableD3SnapshotTestRuntime(t, dir, 1)
			s := rt.Executor()
			const key, physicalKey = "finite", keyspace.DataPrefix + "finite"
			now := time.Now()
			vertex := func(key, value string, expiration time.Time) *pb.Vertex {
				return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}, Expiration: timestamppb.New(expiration)}
			}
			if _, err := s.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: vertex(key, "selected", now.Add(time.Hour))}); err != nil {
				t.Fatal(err)
			}
			if !s.hasCertifiedGraphOnlyVertexOwner(rt.graph) || len(rt.graph.SnapshotVertices()) != 0 {
				t.Fatal("fixture did not establish a certified, cold finite predecessor")
			}
			old, err := rt.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			rows, err := diskRows()
			if err != nil {
				t.Fatal(err)
			}
			check := func(view *graphstore.ReadView, value string, d3 hlc.Timestamp) {
				t.Helper()
				row, found, err := rows.GetVertex(view.Snapshot, view.Generation, physicalKey)
				if err != nil || found != (value != "") || found && row.Value.GetString_() != value {
					t.Fatalf("selected Vertex = %+v/%t/%v, want %q", row, found, err, value)
				}
				floor, present, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{
					Kind: graphstore.VertexBarrier, Key: physicalKey,
				})
				if err != nil || present != (d3 != (hlc.Timestamp{})) || floor.HLC != d3 || !floor.Expiration.IsZero() {
					t.Fatalf("selected D3 = %+v/%t/%v, want %v", floor, present, err, d3)
				}
			}
			checkCurrent := func(rt *ServingRuntime, value string, d3 hlc.Timestamp) {
				t.Helper()
				if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
					check(view, value, d3)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			earlier, terminal := hlc.NodeID{7}, hlc.NodeID{8}
			stamp := rt.clock.Now()
			stamp.NodeID = earlier
			accepted := vertex(physicalKey, "earlier", now.Add(2*time.Hour))
			put := &pb.Mutation{Origin: earlier[:], Seq: 1, Hlc: prototime.EncodeHLC(stamp), NamespaceFormat: keyspace.Version,
				Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: accepted}}},
			}
			barrier, _ := peerTerminalVertexMutation(terminal, stamp.WallNs+1, physicalKey, graphstore.VertexBarrier)
			barrier.NamespaceFormat = keyspace.Version
			floor := hlcFromProto(barrier.GetHlc())
			write := rt.tarp.stage
			refused := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse finite Vertex WAL")}
			rt.tarp.stage = func(ctx context.Context, gen uint64, pin *tarp.Snapshot, batch graphstore.Writer,
				keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
			) error {
				if err := write(ctx, gen, pin, batch, keys, writer); err != nil {
					return err
				}
				return refused
			}
			if err := retainPeerGraphOriginalForTest(t, s, put); !errors.Is(err, refused) || s.publicationFaultCount != 1 {
				t.Fatalf("earlier Put did not retain its applied Original: %v", err)
			}
			held := s.pendingMutations[earlier][1]
			heldFrame, err := encodeRelayRecord(held.walOp, 0)
			if err != nil {
				t.Fatal(err)
			}
			before, _ := rt.log.LastSeq()
			for range 2 {
				err := s.ApplyMutation(ctx, barrier)
				pending := s.pendingMutations[terminal][1]
				if !errors.Is(err, refused) || pending == nil || pending.applied || pending.faulted ||
					pending.walOp != nil || pending.originProof != nil || !proto.Equal(pending.mutation, barrier) ||
					s.pendingMutations[earlier][1] != held || s.publicationFaultCount != 1 ||
					rt.GraphStore().CommittedRevision() != old.Revision || requireCommittedOriginSequence(t, s, terminal) != 0 {
					t.Fatalf("refused fresh D3 took a second applied owner: %+v/%v", pending, err)
				}
				if got, found, err := rt.graph.ReadVertex(physicalKey); err != nil || !found || !proto.Equal(got, accepted) {
					t.Fatalf("refusal removed the earlier applied Vertex: %v/%t/%v", got, found, err)
				}
				checkCurrent(rt, "selected", hlc.Timestamp{})
			}
			rt.tarp.stage = write
			publish := func(m *pb.Mutation) {
				t.Helper()
				if err := s.ApplyMutation(ctx, m); err != nil {
					t.Fatal(err)
				}
			}
			if earlierFirst {
				publish(put)
				checkCurrent(rt, "earlier", hlc.Timestamp{})
				publish(barrier)
			} else {
				publish(barrier)
				checkCurrent(rt, "", floor)
				if requireCommittedOriginSequence(t, s, earlier) != 0 || s.publicationFaultCount != 1 {
					t.Fatal("D3 also published the held Put")
				}
				publish(put)
			}
			publish(barrier)
			check(old, "selected", hlc.Timestamp{})
			if err := errors.Join(old.Close(), rt.Close()); err != nil {
				t.Fatal(err)
			}
			reopened := openDurableD3SnapshotTestRuntime(t, dir, 1)
			checkCurrent(reopened, "", floor)
			receiver := reopened.Executor()
			after, _ := reopened.log.LastSeq()
			if after != before+2 || requireCommittedOriginSequence(t, receiver, earlier) != 1 ||
				requireCommittedOriginSequence(t, receiver, terminal) != 1 || reopened.graph.VertexCount() != 0 {
				t.Fatal("retry/reopen lost the committed barrier or published an extra relay entry")
			}
			var seen, seenBarrier bool
			if err := reopened.log.VisitRetained(func(entry mutationlog.Entry) error {
				if m, ok := graphMutationFromLog(entry.Op); ok {
					switch hlc.NodeID(m.GetOrigin()) {
					case earlier:
						got, err := encodeRelayRecord(entry.Op, 0)
						if err != nil || !bytes.Equal(got, heldFrame) {
							t.Fatalf("earlier relay changed: %v", err)
						}
						seen = true
					case terminal:
						effect, ok := entry.Op.(*graphPutEffectEnvelope)
						if !ok || !proto.Equal(m, barrier) || !slices.Equal(effect.Accepted, []graphPutAcceptedEffect{{Index: 0, Kind: graphPutEffectBarrier}}) {
							t.Fatalf("D3 lost its exact Original and accepted slot: %v", m)
						}
						seenBarrier = true
					}
				}
				return nil
			}); err != nil || !seen || !seenBarrier {
				t.Fatalf("missing original relay records: earlier=%t barrier=%t: %v", seen, seenBarrier, err)
			}
		})
	}
}

func TestGraphOnlyCleanPeerVertexPutRetriesSenderOriginal(t *testing.T) {
	ctx := t.Context()
	receiver := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 1)
	donor := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 2)
	service := receiver.Executor()
	const key = "existing"
	if _, err := service.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
		Key: key, Value: &pb.Vertex_String_{String_: "old"},
	}}); err != nil {
		t.Fatal(err)
	}
	floor := receiver.clock.Now()
	floor.NodeID = donor.NodeID()
	if err := donor.clock.RestoreFloor(floor); err != nil {
		t.Fatal(err)
	}
	if _, err := donor.Executor().Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
		Key: key, Value: &pb.Vertex_String_{String_: "sender"}, Expiration: timestamppb.New(time.Now().Add(time.Minute)),
	}}); err != nil {
		t.Fatal(err)
	}
	var original *pb.Mutation
	if err := donor.log.VisitRetained(func(entry mutationlog.Entry) error {
		mutation, ok := graphMutationFromLog(entry.Op)
		if !ok || original != nil {
			t.Fatalf("unexpected sender Original: %+v", entry)
		}
		original = proto.Clone(mutation).(*pb.Mutation)
		return nil
	}); err != nil || original.GetSeq() != 1 {
		t.Fatalf("sender did not publish its Original: %v/%v", original, err)
	}
	old, err := receiver.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	readOld := func() {
		t.Helper()
		row, found, err := rows.GetVertex(old.Snapshot, old.Generation, keyspace.DataPrefix+key)
		if err != nil || !found || row.Value.GetString_() != "old" {
			t.Fatalf("prior pin lost its Vertex: %v/%t/%v", row.Value, found, err)
		}
	}
	readCurrent := func(want string) {
		t.Helper()
		result, err := service.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: key})
		if err != nil || result.GetVertex().GetString_() != want {
			t.Fatalf("current Vertex = %v/%v, want %q", result, err, want)
		}
	}
	refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("decline fresh peer Put")}
	write := receiver.tarp.stage
	receiver.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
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
	err = service.ApplyMutation(ctx, original)
	receiver.tarp.stage = write
	pending := service.pendingMutations[donor.NodeID()][1]
	if connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, refusal) || pending == nil ||
		pending.applied || pending.walOp != nil || pending.faulted || !proto.Equal(pending.mutation, original) ||
		service.publicationFaultCount != 0 || service.receiptCommitFaulted ||
		requireCommittedOriginSequence(t, service, donor.NodeID()) != 0 || receiver.log.Len() != 1 ||
		receiver.GraphStore().CommittedRevision() != old.Revision {
		t.Fatalf("refusal changed selected state or lost the sender Original: %+v/%v", pending, err)
	}
	readCurrent("old")
	readOld()
	for range 2 {
		if err := service.ApplyMutation(ctx, original); err != nil {
			t.Fatal(err)
		}
	}
	if requireCommittedOriginSequence(t, service, donor.NodeID()) != 1 ||
		requireCommittedOriginSequence(t, donor.Executor(), donor.NodeID()) != 1 ||
		receiver.log.Len() != 2 || receiver.GraphStore().CommittedRevision() != old.Revision+1 || service.pendingMutations[donor.NodeID()] != nil {
		t.Fatal("retry did not publish the sender Original exactly once")
	}
	readOld()
	readCurrent("sender")
	if err := receiver.log.VisitRetained(func(entry mutationlog.Entry) error {
		if entry.Seq == 2 {
			got, ok := graphMutationFromLog(entry.Op)
			if !ok || !proto.Equal(got, original) {
				t.Fatalf("selected relay changed the sender Original: %v", got)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestGraphOnlyAppliedPeerVertexPutRepairsOriginalAcrossTTL(t *testing.T) {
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
			if err := write(ctx, gen, snap, batch, keys, writer); err != nil {
				return err
			}
			return refusal
		}
		err := retainPeerGraphOriginalForTest(t, s, original)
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

func TestGraphOnlyPeerVertexRefusalOverDisjointOriginal(t *testing.T) {
	for _, tc := range []struct {
		name               string
		put, d4, holdLocal bool
	}{
		{name: "Put over peer Put", put: true},
		{name: "floor-free Delete over local Put", holdLocal: true},
		{name: "D4 Delete over peer Put", d4: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			rt := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 1)
			s := rt.Executor()
			if tc.d4 {
				s.WithTombstoneTTL(time.Hour)
			}
			const key, physicalKey = "prior", keyspace.DataPrefix + "prior"
			expiration := timestamppb.New(time.Now().Add(time.Hour))
			if _, err := s.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
				Key: key, Value: &pb.Vertex_String_{String_: "old"}, Expiration: expiration,
			}}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Public().PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: key, Head: "head", Weight: 3}}); err != nil {
				t.Fatal(err)
			}
			pin, err := rt.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = pin.Close() })
			rows, err := diskRows()
			if err != nil {
				t.Fatal(err)
			}
			edge := graphstore.EdgeKey[string]{Tail: physicalKey, Head: keyspace.DataPrefix + "head"}
			checkGraph := func(view *graphstore.ReadView, want string) {
				t.Helper()
				row, found, err := rows.GetVertex(view.Snapshot, view.Generation, physicalKey)
				if err != nil || found != (want != "") || found && row.Value.GetString_() != want {
					t.Fatalf("selected Vertex = %v/%t/%v, want %q", row.Value, found, err, want)
				}
				if _, found, err := rows.GetEdge(view.Snapshot, view.Generation, edge); err != nil || !found {
					t.Fatalf("independent Edge history lost: %t/%v", found, err)
				}
			}
			holdOrigin, peer := hlc.NodeID{3}, hlc.NodeID{2}
			holdStamp := rt.clock.Now()
			holdStamp.NodeID = holdOrigin
			held := &pb.Mutation{
				Origin: holdOrigin[:], Seq: 1, Hlc: prototime.EncodeHLC(holdStamp), NamespaceFormat: keyspace.Version,
				Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{
					Key: keyspace.DataPrefix + "held",
				}}}},
			}
			write := rt.tarp.stage
			refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse fresh Vertex publication")}
			rt.tarp.stage = func(context.Context, uint64, *tarp.Snapshot, graphstore.Writer, graphcache.StorageKeys[string], graphcache.StorageRowWriter[string, *pb.Vertex]) error {
				return refusal
			}
			var repair func() error
			if tc.holdLocal {
				holdOrigin = rt.NodeID()
				err = retainLocalVertexOriginalForTest(t, s, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "held"}})
				repair = func() error {
					gate := s.lockPublicationGate("test_vertex_repair", false)
					defer gate.Unlock()
					return s.prepareLocalMutationLocked()
				}
			} else {
				err = retainPeerGraphOriginalForTest(t, s, held)
				repair = func() error { return s.ApplyMutation(ctx, held) }
			}
			if !errors.Is(err, refusal) || s.publicationFaultCount != 1 {
				t.Fatalf("fixture did not retain one applied Original: %v", err)
			}
			holdSeq, logLen := requireCommittedOriginSequence(t, s, holdOrigin), rt.log.Len()
			relayTip, _ := rt.log.LastSeq()
			priorCount, priorBytes := s.pendingCount, s.pendingBytes
			priorPins := rt.GraphStore().StorageObservation().GraphReadViews
			stamp := rt.clock.Now()
			stamp.NodeID = peer
			m := &pb.Mutation{Origin: peer[:], Seq: 1, Hlc: prototime.EncodeHLC(stamp), NamespaceFormat: keyspace.Version}
			want := ""
			if tc.put {
				want = "new"
				m.Op = &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{
					Key: physicalKey, Value: &pb.Vertex_String_{String_: want}, Expiration: expiration,
				}}}}
			} else {
				m.Op = &pb.MutationOp{Op: &pb.MutationOp_DeleteVertices{DeleteVertices: &pb.DeleteVerticesRequest{
					Keys: []string{physicalKey, physicalKey, keyspace.DataPrefix + "absent"},
				}}}
			}
			if tc.d4 {
				m.TombstoneExpiration = timestamppb.New(time.Unix(0, stamp.WallNs).Add(time.Minute))
			}
			staged := 0
			refuse := true
			rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
				keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
			) error {
				_, put := writer.(*graphcache.VertexPutTransaction[string, *pb.Vertex])
				_, del := writer.(*graphcache.PeerVertexDeleteTransaction[string, *pb.Vertex])
				if tc.put && !put || !tc.put && !del {
					t.Fatalf("disjoint peer write used %T instead of a checked transaction", writer)
				}
				if err := write(ctx, gen, snap, batch, keys, writer); err != nil {
					return err
				}
				staged++
				if refuse {
					return refusal
				}
				return nil
			}
			for attempt := range 2 {
				err := s.ApplyMutation(ctx, m)
				queued := s.pendingMutations[peer][1]
				if connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, refusal) || queued == nil ||
					queued.applied || queued.faulted || queued.walOp != nil || queued.originProof != nil || !proto.Equal(queued.mutation, m) ||
					s.pendingCount != priorCount+1 || s.pendingBytes != priorBytes+queued.size || staged != attempt+1 ||
					s.publicationFaultCount != 1 || s.receiptCommitFaulted || rt.GraphStore().CommittedRevision() != pin.Revision ||
					rt.log.Len() != logLen || requireCommittedOriginSequence(t, s, peer) != 0 {
					t.Fatalf("refusal changed the cut or custody on attempt %d: %+v/%v", attempt, queued, err)
				}
				if v, found, err := rt.graph.ReadVertex(physicalKey); err != nil || !found || v.GetString_() != "old" {
					t.Fatalf("refusal changed the applied Vertex: %v/%t/%v", v, found, err)
				}
				if views := rt.GraphStore().StorageObservation().GraphReadViews; views != priorPins {
					t.Fatalf("refused attempt changed the owned pin count from %d to %d", priorPins, views)
				}
			}
			refuse = false
			for range 2 {
				if err := s.ApplyMutation(ctx, m); err != nil {
					t.Fatal(err)
				}
			}
			rt.tarp.stage = write
			if staged != 3 || s.publicationFaultCount != 1 || s.pendingCount != priorCount || s.pendingBytes != priorBytes ||
				rt.GraphStore().CommittedRevision() != pin.Revision+1 || rt.log.Len() != logLen+1 ||
				requireCommittedOriginSequence(t, s, peer) != 1 || requireCommittedOriginSequence(t, s, holdOrigin) != holdSeq {
				t.Fatal("retry did not select exactly one disjoint cut")
			}
			if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				checkGraph(view, want)
				if _, found, err := rows.GetVertex(view.Snapshot, view.Generation, keyspace.DataPrefix+"held"); err != nil || found {
					t.Fatalf("disjoint publication selected the still-held Original: %t/%v", found, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := repair(); err != nil {
				t.Fatal(err)
			}
			if s.publicationFaultCount != 0 || s.pendingCount != 0 || s.pendingBytes != 0 || s.pendingLocalMutation != nil ||
				requireCommittedOriginSequence(t, s, holdOrigin) != holdSeq+1 || rt.log.Len() != logLen+2 {
				t.Fatal("earlier applied Original did not settle independently")
			}
			if err := rt.log.VisitRetained(func(entry mutationlog.Entry) error {
				if entry.Seq == relayTip+1 {
					got, ok := graphMutationFromLog(entry.Op)
					if !ok || !proto.Equal(got, m) {
						t.Fatalf("publication changed the sender Original: %v", got)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			checkGraph(pin, "old")
			if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				checkGraph(view, want)
				floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: physicalKey})
				if err != nil || found != tc.d4 || found && (floor.HLC != stamp || !floor.Expiration.Equal(m.GetTombstoneExpiration().AsTime())) {
					t.Fatalf("selected D4 = %+v/%t/%v", floor, found, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestGraphOnlyPeerVertexOverRejectedProtectedAddSlot(t *testing.T) {
	for _, tc := range []struct {
		name          string
		put, addFirst bool
	}{
		{name: "Put selects first", put: true},
		{name: "Add selects before Put", put: true, addFirst: true},
		{name: "Delete selects first"},
		{name: "Add selects before Delete", addFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, dir := t.Context(), t.TempDir()
			rt := openDurableD3SnapshotTestRuntime(t, dir, 1)
			s := rt.Executor().WithTombstoneTTL(time.Hour)
			const key, physical = "isolated", keyspace.DataPrefix + "isolated"
			deadline := timestamppb.New(time.Now().Add(time.Hour))
			selected := &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: "old"}, Expiration: deadline}
			if _, err := s.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: selected}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Public().PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "a", Head: "b", Weight: 2}}); err != nil {
				t.Fatal(err)
			}
			const missing = keyspace.DataPrefix + "missing"
			pair := graphstore.EdgeKey[string]{Tail: keyspace.DataPrefix + "a", Head: keyspace.DataPrefix + "b"}
			blockedID, liveID := graphcache.ContribID{4}, graphcache.ContribID{5}
			addOrigin, vertexOrigin := hlc.NodeID{2}, hlc.NodeID{3}
			addStamp := rt.clock.Now().WallNs
			if _, err := s.Public().DeleteEdgeContribution(ctx, &pb.DeleteEdgeContributionRequest{
				Tail: key, Head: "missing", ContribId: blockedID[:],
			}); err != nil {
				t.Fatal(err)
			}
			add := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: addOrigin[:], Seq: 1, Hlc: newHLC(addStamp, addOrigin),
				Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdges{AddEdges: &pb.AddEdgesRequest{
					Edges:      []*pb.Edge{{Tail: physical, Head: missing, Weight: 99}, {Tail: pair.Tail, Head: pair.Head, Weight: 3}},
					ContribIds: [][]byte{blockedID[:], liveID[:]},
				}}},
			}
			rows, err := diskRows()
			if err != nil {
				t.Fatal(err)
			}
			old, err := rt.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := old.Close(); err != nil {
					t.Error(err)
				}
			}()
			if !s.hasCertifiedGraphOnlyVertexOwner(rt.graph) || len(rt.graph.SnapshotVertices()) != 0 {
				t.Fatal("fixture did not establish certified Vertex rows without resident descriptors")
			}
			refused := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse Vertex over protected Add")}
			restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{}, {Accepted: true, Effective: 5}}, refused)
			err = retainPeerGraphOriginalForTest(t, s, add)
			restore()
			held := s.provedPeerGraphOwner(addOrigin)
			if !errors.Is(err, refused) || held == nil || s.publicationFaultCount != 1 {
				t.Fatalf("fixture did not retain the applied Add Original: %+v/%v", held, err)
			}
			addEffect, ok := held.walOp.(*graphAddEffectEnvelope)
			if !ok || !addEffect.ownedRows.RequiresIsolatedStorage() || !addEffect.ownedRows.PreservesEndpoints() ||
				!slices.Equal(addEffect.AcceptedIndexes, []uint32{1}) {
				t.Fatalf("retained Add did not own only the disjoint slot: %+v", held.walOp)
			}
			vertexStamp := rt.clock.Now()
			vertexStamp.NodeID = vertexOrigin
			vertex := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: vertexOrigin[:], Seq: 1, Hlc: prototime.EncodeHLC(vertexStamp)}
			want := ""
			if tc.put {
				want = "new"
				vertex.Op = &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{
					Key: physical, Value: &pb.Vertex_String_{String_: want}, Expiration: deadline,
				}}}}
			} else {
				vertex.Op = &pb.MutationOp{Op: &pb.MutationOp_DeleteVertices{DeleteVertices: &pb.DeleteVerticesRequest{Keys: []string{physical, physical}}}}
				vertex.TombstoneExpiration = timestamppb.New(time.Unix(0, vertexStamp.WallNs).Add(time.Hour))
			}
			check := func(view *graphstore.ReadView, added, changed bool) {
				t.Helper()
				value := "old"
				if changed {
					value = want
				}
				row, found, err := rows.GetVertex(view.Snapshot, view.Generation, physical)
				if err != nil || found != (value != "") || found &&
					(row.Value.GetString_() != value || !row.Expiration.Equal(deadline.AsTime()) || changed && row.HLC != vertexStamp) {
					t.Fatalf("Vertex at selected cut = %+v/%t/%v, want %q", row, found, err, value)
				}
				floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: physical})
				if err != nil || found != (changed && !tc.put) || found &&
					(floor.HLC != vertexStamp || !floor.Expiration.Equal(vertex.GetTombstoneExpiration().AsTime())) {
					t.Fatalf("Vertex floor at selected cut = %+v/%t/%v", floor, found, err)
				}
				source, found, err := rows.GetSource(view.Snapshot, view.Generation, pair, graphstore.SourceID{ContribID: liveID})
				if err != nil || found != added || found && !source.Equal(graphstore.Source{Weight: 3, HLC: hlcFromProto(add.GetHlc())}) {
					t.Fatalf("protected Source at selected cut = %+v/%t/%v", source, found, err)
				}
				if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, graphstore.EdgeKey[string]{Tail: physical, Head: missing}); err != nil {
					t.Fatal(err)
				}
			}
			checkCurrent := func(added, changed bool) {
				t.Helper()
				if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error { check(view, added, changed); return nil }); err != nil {
					t.Fatal(err)
				}
			}
			tip, _ := rt.log.LastSeq()
			write := rt.tarp.stage
			rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
				keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
			) error {
				if err := write(ctx, gen, snap, batch, keys, writer); err != nil {
					return err
				}
				return refused
			}
			for range 2 {
				err := s.ApplyMutation(ctx, vertex)
				queued := s.pendingMutations[vertexOrigin][1]
				after, _ := rt.log.LastSeq()
				if !errors.Is(err, refused) || queued == nil || queued.applied || queued.faulted || queued.walOp != nil ||
					queued.originProof != nil || !proto.Equal(queued.mutation, vertex) || s.publicationFaultCount != 1 ||
					s.provedPeerGraphOwner(addOrigin) != held || rt.GraphStore().CommittedRevision() != old.Revision || after != tip ||
					requireCommittedOriginSequence(t, s, vertexOrigin) != 0 || requireCommittedOriginSequence(t, s, addOrigin) != 0 {
					t.Fatalf("definite Vertex refusal changed applied ownership or the cut: %+v/%v", queued, err)
				}
				if v, found, err := rt.graph.ReadVertex(physical); err != nil || !found || v.GetString_() != "old" {
					t.Fatalf("refused Vertex write changed its preimage: %v/%t/%v", v, found, err)
				}
				checkCurrent(false, false)
			}
			rt.tarp.stage = write
			first, second := vertex, add
			if tc.addFirst {
				first, second = add, vertex
			}
			if err := s.ApplyMutation(ctx, first); err != nil {
				t.Fatal(err)
			}
			checkCurrent(tc.addFirst, !tc.addFirst)
			if err := s.ApplyMutation(ctx, second); err != nil {
				t.Fatal(err)
			}
			checkCurrent(true, true)
			check(old, false, false)
			if err := old.Close(); err != nil {
				t.Fatal(err)
			}
			if err := rt.Close(); err != nil {
				t.Fatal(err)
			}
			rt = openDurableD3SnapshotTestRuntime(t, dir, 1)
			s = rt.Executor().WithTombstoneTTL(time.Hour)
			for _, original := range []*pb.Mutation{first, second} {
				if err := s.ApplyMutation(ctx, original); err != nil || requireCommittedOriginSequence(t, s, hlc.NodeID(original.GetOrigin())) != 1 {
					t.Fatalf("reopened Origin did not recognize its Original: %v", err)
				}
			}
			checkCurrent(true, true)
			entries := mustRetainedPayloads(t, rt.log)
			last := entries[len(entries)-2:]
			for i, expected := range []*pb.Mutation{first, second} {
				got, ok := graphMutationFromLog(last[i].Op)
				if !ok || !proto.Equal(got, expected) || last[i].Seq != tip+uint64(i)+1 {
					t.Fatalf("Relay lost the exact Original at position %d: %v", i, got)
				}
			}
		})
	}
}

func TestGraphOnlyVertexOverPendingProtectedSource(t *testing.T) {
	for _, tc := range []struct {
		name                             string
		peer, put, addFirst              bool
		permanent, tombstones, newHeader bool
	}{
		{name: "local finite Put", put: true},
		{name: "local floor-free Delete", permanent: true, addFirst: true},
		{name: "peer permanent Put", peer: true, put: true, permanent: true, addFirst: true},
		{name: "peer causal Delete", peer: true, tombstones: true},
		{name: "unpublished header blocks overlap", peer: true, put: true, permanent: true, newHeader: true, addFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, dir := t.Context(), t.TempDir()
			rt := openDurableD3SnapshotTestRuntime(t, dir, 1)
			s := rt.Executor()
			if tc.tombstones {
				s.WithTombstoneTTL(time.Hour)
			}
			const key, physical = "a", keyspace.DataPrefix + "a"
			edge := graphstore.EdgeKey[string]{Tail: physical, Head: keyspace.DataPrefix + "b"}
			value := ownedBarrierTestVertex(key, "old")
			if !tc.permanent {
				value.Expiration = timestamppb.New(time.Now().Add(time.Hour))
			}
			if _, err := s.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: value}); err != nil {
				t.Fatal(err)
			}
			effective := float32(3)
			if !tc.newHeader {
				if _, err := s.Public().PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: key, Head: "b", Weight: 2}}); err != nil {
					t.Fatal(err)
				}
				effective += 2
			}
			old, err := rt.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			rows, err := diskRows()
			if err != nil {
				t.Fatal(err)
			}
			addOrigin, pointOrigin := hlc.NodeID{2}, hlc.NodeID{3}
			id, addStamp := graphcache.ContribID{5}, rt.clock.Now().WallNs
			add := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: addOrigin[:], Seq: 1, Hlc: newHLC(addStamp, addOrigin),
				Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
					Edge: &pb.Edge{Tail: edge.Tail, Head: edge.Head, Weight: 3}, ContribId: id[:],
				}}},
			}
			refused := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse adjacent Vertex publication")}
			restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Accepted: true, Effective: effective}}, refused)
			err = retainPeerGraphOriginalForTest(t, s, add)
			restore()
			held := s.provedPeerGraphOwner(addOrigin)
			if !errors.Is(err, refused) || held == nil || s.publicationFaultCount != 1 {
				t.Fatalf("fixture did not retain the protected Add Original: %+v/%v", held, err)
			}
			effect, ok := held.walOp.(*graphAddEffectEnvelope)
			if !ok || !effect.ownedRows.PreservesEndpoints() || effect.ownedRows.PreservesEndpointIncidence() == tc.newHeader {
				t.Fatalf("fixture did not establish distinct Source-only vs header custody: %T", held.walOp)
			}
			replacement := ownedBarrierTestVertex(key, "new")
			replacement.Expiration = value.GetExpiration()
			pointStamp := rt.clock.Now().WallNs
			point := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: pointOrigin[:], Seq: 1, Hlc: newHLC(pointStamp, pointOrigin)}
			if tc.put {
				sent := proto.CloneOf(replacement)
				sent.Key = physical
				point.Op = &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: sent}}}
			} else {
				point.Op = &pb.MutationOp{Op: &pb.MutationOp_DeleteVertices{DeleteVertices: &pb.DeleteVerticesRequest{Keys: []string{physical, physical}}}}
				if tc.tombstones {
					point.TombstoneExpiration = timestamppb.New(time.Unix(0, pointStamp).Add(time.Hour))
				}
			}
			writePoint := func() error {
				t.Helper()
				switch {
				case tc.peer:
					return s.ApplyMutation(ctx, point)
				case tc.put:
					out, err := s.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: replacement})
					if err == nil && out.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
						t.Fatalf("Put lost its outcome: %v", out)
					}
					return err
				default:
					out, err := s.Public().DeleteVertices(ctx, &pb.DeleteVerticesRequest{Keys: []string{key, key}})
					if err == nil && (out.GetDeleted() != 1 || !slices.Equal(out.GetExisted(), []bool{true, false})) {
						t.Fatalf("Delete lost its indexed outcomes: %v", out)
					}
					return err
				}
			}
			check := func(view *graphstore.ReadView, added, changed bool) {
				t.Helper()
				want := "old"
				if changed {
					want = ""
					if tc.put {
						want = "new"
					}
				}
				v, found, err := rows.GetVertex(view.Snapshot, view.Generation, physical)
				if err != nil || found != (want != "") || found && (v.Value.GetString_() != want ||
					value.GetExpiration() != nil && !v.Expiration.Equal(value.GetExpiration().AsTime())) {
					t.Fatalf("selected Vertex = %+v/%t/%v, want %q", v, found, err, want)
				}
				floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: physical})
				wantFloor := changed && tc.tombstones && !tc.put
				if err != nil || found != wantFloor || found && (floor.HLC != hlcFromProto(point.GetHlc()) ||
					!floor.Expiration.Equal(point.GetTombstoneExpiration().AsTime())) {
					t.Fatalf("selected D4 = %+v/%t/%v, want floor %t", floor, found, err, wantFloor)
				}
				src, found, err := rows.GetSource(view.Snapshot, view.Generation, edge, graphstore.SourceID{ContribID: id})
				if err != nil || found != added || found && !src.Equal(graphstore.Source{Weight: 3, HLC: hlcFromProto(add.GetHlc())}) {
					t.Fatalf("Source = %+v/%t/%v, want selected %t", src, found, err, added)
				}
				degree, err := rows.GetTopologyDegree(view.Snapshot, view.Generation, physical)
				var wantDegree graphstore.TopologyDegree
				if added || !tc.newHeader {
					wantDegree.Out = 1
				}
				if err != nil || degree != wantDegree {
					t.Fatalf("protected Source incidence = %+v/%v, want %+v", degree, err, wantDegree)
				}
			}
			checkSelected := func(added, changed bool) {
				t.Helper()
				if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error { check(view, added, changed); return nil }); err != nil {
					t.Fatal(err)
				}
			}
			start, _ := rt.log.LastSeq()
			restore = rejectGraphStageAfterRowsForTest(rt, refused)
			for range 2 {
				err := writePoint()
				wantRefusal := errors.Is(err, refused)
				if tc.newHeader {
					wantRefusal = !wantRefusal && connect.CodeOf(err) == connect.CodeUnavailable
				}
				end, _ := rt.log.LastSeq()
				if !wantRefusal || s.publicationFaultCount != 1 || s.provedPeerGraphOwner(addOrigin) != held ||
					s.pendingLocalMutation != nil || rt.GraphStore().CommittedRevision() != old.Revision || end != start ||
					requireCommittedOriginSequence(t, s, addOrigin) != 0 {
					t.Fatalf("refused Vertex write changed the cut or ownership: %v, faults=%d", err, s.publicationFaultCount)
				}
				if tc.peer {
					queued := s.pendingMutations[pointOrigin][1]
					if queued == nil || queued.applied || queued.faulted || queued.walOp != nil || queued.originProof != nil ||
						!proto.Equal(queued.mutation, point) || requireCommittedOriginSequence(t, s, pointOrigin) != 0 {
						t.Fatalf("refused peer write changed the queued Original: %+v", queued)
					}
				}
				checkSelected(false, false)
			}
			restore()
			if tc.addFirst {
				if err := s.ApplyMutation(ctx, add); err != nil {
					t.Fatal(err)
				}
				checkSelected(true, false)
			}
			if err := writePoint(); err != nil {
				t.Fatal(err)
			}
			checkSelected(tc.addFirst, true)
			if !tc.addFirst {
				if err := s.ApplyMutation(ctx, add); err != nil {
					t.Fatal(err)
				}
			}
			check(old, false, false)
			if err := old.Close(); err != nil {
				t.Fatal(err)
			}
			if err := rt.Close(); err != nil {
				t.Fatal(err)
			}
			rt = openDurableD3SnapshotTestRuntime(t, dir, 1)
			s = rt.Executor()
			checkSelected(true, true)
			addIndex := 0
			if !tc.addFirst {
				addIndex = 1
			}
			if committed := requireCommittedOriginSequence(t, s, addOrigin); committed != 1 ||
				tc.peer && requireCommittedOriginSequence(t, s, pointOrigin) != 1 {
				t.Fatalf("reopen lost either Original; Add Origin=%d", committed)
			}
			entries := mustRetainedPayloads(t, rt.log)
			last := entries[len(entries)-2:]
			if last[0].Seq != start+1 || last[1].Seq != start+2 {
				t.Fatalf("reopen did not retain exactly one entry per request after %d", start)
			}
			if got, ok := graphMutationFromLog(last[addIndex].Op); !ok || !proto.Equal(got, add) {
				t.Fatalf("reopen lost the protected Add's exact Relay Original: %v", got)
			}
			if tc.peer {
				if got, ok := graphMutationFromLog(last[1-addIndex].Op); !ok || !proto.Equal(got, point) {
					t.Fatalf("reopen lost the peer Vertex's exact Relay Original: %v", got)
				}
			}
		})
	}
}

func TestGraphOnlyVertexOverPendingFloorOnlyContributionDelete(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		local, prior, putFirst bool
	}{
		{name: "missing/local C2 first", local: true},
		{name: "missing/local Put first", local: true, putFirst: true},
		{name: "missing/peer C2 first"},
		{name: "missing/peer Put first", putFirst: true},
		{name: "finite/local C2 first", local: true, prior: true},
		{name: "finite/local Put first", local: true, prior: true, putFirst: true},
		{name: "finite/peer C2 first", prior: true},
		{name: "finite/peer Put first", prior: true, putFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, dir := t.Context(), t.TempDir()
			rt := openDurableD3SnapshotTestRuntime(t, dir, 1)
			s := rt.Executor().WithTombstoneTTL(time.Hour)
			if _, err := s.Public().PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "a", Head: "b", Weight: 2}}); err != nil {
				t.Fatal(err)
			}
			pair := graphstore.EdgeKey[string]{Tail: keyspace.DataPrefix + "a", Head: keyspace.DataPrefix + "b"}
			const key, physical = "target", keyspace.DataPrefix + "target"
			expiration := timestamppb.New(time.Now().Add(time.Hour))
			if tc.prior {
				if _, err := s.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
					Key: key, Value: &pb.Vertex_String_{String_: "prior"}, Expiration: expiration,
				}}); err != nil {
					t.Fatal(err)
				}
			}
			refused := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse exact Graph WAL")}
			add, deletion := holdPeerFloorOnlyContributionDeleteForTest(t, rt, s, pair, graphstore.EdgeKey[string]{Tail: pair.Tail, Head: physical}, refused)
			deleteOrigin, putOrigin := hlc.NodeID(deletion.GetOrigin()), hlc.NodeID{4}
			addID := graphcache.ContribID(add.GetOp().GetAddEdge().GetContribId())
			deleteID := graphcache.ContribID(deletion.GetOp().GetDeleteEdgeContribution().GetContribId())
			held := s.provedPeerGraphOwner(deleteOrigin)
			c2Frame, err := encodeRelayRecord(held.walOp, 0)
			if err != nil {
				t.Fatal(err)
			}
			rows, err := diskRows()
			if err != nil {
				t.Fatal(err)
			}
			floor := graphstore.Floor{HLC: hlcFromProto(deletion.GetHlc()), Expiration: deletion.GetTombstoneExpiration().AsTime()}
			check := func(view *graphstore.ReadView, putSelected, floorSelected bool) {
				t.Helper()
				want := "prior"
				if putSelected {
					want = "next"
				}
				row, found, err := rows.GetVertex(view.Snapshot, view.Generation, physical)
				if err != nil || found != (putSelected || tc.prior) || found && row.Value.GetString_() != want {
					t.Fatalf("selected Vertex = %+v/%t/%v, want %q if present", row, found, err, want)
				}
				absent := graphstore.EdgeKey[string]{Tail: pair.Tail, Head: physical}
				got, found, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{
					Kind: graphstore.ContributionTombstone, Tail: absent.Tail, Head: absent.Head, ContribID: deleteID,
				})
				if err != nil || found != floorSelected || found && (got.HLC != floor.HLC || !got.Expiration.Equal(floor.Expiration)) {
					t.Fatalf("selected C2 floor = %+v/%t/%v, want %+v if present", got, found, err, floor)
				}
				if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, absent); err != nil {
					t.Fatal(err)
				}
				source, found, err := rows.GetSource(view.Snapshot, view.Generation, pair, graphstore.SourceID{ContribID: addID})
				if err != nil || !found || source.Weight != 3 || source.HLC != hlcFromProto(add.GetHlc()) {
					t.Fatalf("unrelated protected Add Source = %+v/%t/%v", source, found, err)
				}
			}
			current := func(putSelected, floorSelected bool) {
				t.Helper()
				if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
					check(view, putSelected, floorSelected)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			old, err := rt.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := old.Close(); err != nil {
					t.Error(err)
				}
			}()
			tip, _ := rt.log.LastSeq()
			next := &pb.Vertex{Key: physical, Value: &pb.Vertex_String_{String_: "next"}, Expiration: expiration}
			peerPut := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: putOrigin[:], Seq: 1, Hlc: newHLC(rt.clock.Now().WallNs, putOrigin),
				Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: next}}},
			}
			put := func() error {
				if !tc.local {
					return s.ApplyMutation(ctx, peerPut)
				}
				result, err := s.Public().PutVertex(ctx, &pb.PutVertexRequest{IfAbsent: !tc.prior, Vertex: &pb.Vertex{
					Key: key, Value: &pb.Vertex_String_{String_: "next"}, Expiration: expiration,
				}})
				if err == nil && result.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
					t.Fatalf("local Put = %v", result)
				}
				return err
			}
			origin := putOrigin
			if tc.local {
				origin = rt.NodeID()
			}
			previous := requireCommittedOriginSequence(t, s, origin)
			restore := rejectGraphStageAfterRowsForTest(rt, refused)
			for range 2 {
				err = put()
				after, _ := rt.log.LastSeq()
				queued := s.pendingMutations[putOrigin][1]
				if !errors.Is(err, refused) || s.pendingLocalMutation != nil ||
					queued != nil && (queued.applied || queued.faulted || queued.walOp != nil || queued.originProof != nil) ||
					s.provedPeerGraphOwner(deleteOrigin) != held || s.publicationFaultCount != 1 ||
					rt.GraphStore().CommittedRevision() != old.Revision || after != tip ||
					requireCommittedOriginSequence(t, s, origin) != previous || requireCommittedOriginSequence(t, s, deleteOrigin) != 0 {
					t.Fatalf("refused Vertex Put changed selection or custody: local=%+v peer=%+v err=%v", s.pendingLocalMutation, queued, err)
				}
				if got, found, err := rt.graph.ReadVertex(physical); err != nil || found != tc.prior || found && got.GetString_() != "prior" {
					t.Fatalf("refused Put changed the applied Vertex: %v/%t/%v", got, found, err)
				}
				current(false, false)
			}
			restore()
			if tc.putFirst {
				if err := put(); err != nil || requireCommittedOriginSequence(t, s, origin) != previous+1 || s.provedPeerGraphOwner(deleteOrigin) != held {
					t.Fatalf("fresh Put could not select independently: %v", err)
				}
				current(true, false)
			}
			if err := s.ApplyMutation(ctx, deletion); err != nil {
				t.Fatal(err)
			}
			if !tc.putFirst {
				current(false, true)
				if err := put(); err != nil {
					t.Fatal(err)
				}
			}
			if s.publicationFaultCount != 0 || s.pendingLocalMutation != nil || s.pendingMutations[putOrigin][1] != nil {
				t.Fatal("both selected Originals must release their custody")
			}
			current(true, true)
			check(old, false, false)
			if err := errors.Join(old.Close(), rt.Close()); err != nil {
				t.Fatal(err)
			}
			rt = openDurableD3SnapshotTestRuntime(t, dir, 1)
			s = rt.Executor()
			current(true, true)
			last, _ := rt.log.LastSeq()
			if last != tip+2 || requireCommittedOriginSequence(t, s, deleteOrigin) != 1 || requireCommittedOriginSequence(t, s, origin) != previous+1 {
				t.Fatal("reopen lost either selected Original or introduced another relay record")
			}
			entries := mustRetainedPayloads(t, rt.log)
			c2, vertex := entries[len(entries)-2], entries[len(entries)-1]
			if tc.putFirst {
				vertex, c2 = c2, vertex
			}
			frame, err := encodeRelayRecord(c2.Op, 0)
			published, ok := graphMutationFromLog(vertex.Op)
			if err != nil || !bytes.Equal(frame, c2Frame) || !ok ||
				hlc.NodeID(published.GetOrigin()) != origin || published.GetSeq() != previous+1 || !tc.local && !proto.Equal(published, peerPut) {
				t.Fatalf("reopened relay lost exact Original evidence: C2=%v, Vertex=%v", err, published)
			}
		})
	}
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

func TestGraphOnlyPeerEmptyVertexDeleteRetriesUnappliedOriginal(t *testing.T) {
	ctx := t.Context()
	donor := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 1)
	receiver := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 2)
	s := receiver.Executor().WithTombstoneTTL(time.Hour)
	result, err := donor.Executor().WithTombstoneTTL(time.Hour).Public().DeleteVertices(ctx, &pb.DeleteVerticesRequest{})
	if err != nil || result.GetDeleted() != 0 || len(result.GetExisted()) != 0 {
		t.Fatalf("public empty Vertex Delete = %v/%v", result, err)
	}
	originals := mustRetainedPayloads(t, donor.log)
	if len(originals) != 1 {
		t.Fatalf("donor retained %d entries, want one", len(originals))
	}
	original, ok := originals[0].Op.(*graphDeleteEffectEnvelope)
	if !ok || original.Mutation.GetOp().GetDeleteVertices() == nil ||
		len(original.Mutation.GetOp().GetDeleteVertices().GetKeys()) != 0 ||
		original.Mutation.GetTombstoneExpiration() == nil {
		t.Fatalf("donor did not publish a sequenced empty D4 Delete: %v", originals[0].Op)
	}
	peer, mutation := donor.NodeID(), proto.CloneOf(original.Mutation)
	before := receiver.GraphStore().CommittedRevision()
	refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse empty Vertex relay")}
	var usedGraphStage bool
	write := receiver.tarp.stage
	receiver.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
		keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		if len(keys.Vertices) != 0 || len(keys.Edges) != 0 || len(keys.Contributions) != 0 {
			t.Fatalf("empty relay planned Graph rows: %+v", keys)
		}
		usedGraphStage = writer != nil
		if err := write(ctx, gen, snap, batch, keys, writer); err != nil {
			return err
		}
		return refusal
	}
	err = s.ApplyMutation(ctx, mutation)
	receiver.tarp.stage = write
	if !errors.Is(err, refusal) || connect.CodeOf(err) != connect.CodeUnavailable ||
		receiver.GraphStore().CommittedRevision() != before || receiver.log.Len() != 0 ||
		requireCommittedOriginSequence(t, s, peer) != 0 {
		t.Fatalf("refusal changed the selected cut: revision %d (was %d), relay %d, err %v",
			receiver.GraphStore().CommittedRevision(), before, receiver.log.Len(), err)
	}
	pending := s.pendingMutations[peer][1]
	if !usedGraphStage || s.publicationFaultCount != 0 || pending == nil || pending.applied || pending.faulted ||
		pending.walOp != nil || !proto.Equal(pending.mutation, mutation) {
		t.Fatalf("refusal must leave only the immutable unapplied delivery: staged=%t faults=%d pending=%+v",
			usedGraphStage, s.publicationFaultCount, pending)
	}
	for range 2 {
		if err := s.ApplyMutation(ctx, mutation); err != nil {
			t.Fatal(err)
		}
	}
	entries := mustRetainedPayloads(t, receiver.log)
	if len(entries) != 1 || requireCommittedOriginSequence(t, s, peer) != 1 || s.pendingMutations[peer] != nil {
		t.Fatal("retry and duplicate did not select the Original exactly once")
	}
	want, err := encodeGraphDeleteEffectWAL(original)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := encodeGraphDeleteEffectWAL(entries[0].Op); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("receiver changed the original relay bytes: %v", err)
	}
}

func TestGraphOnlyPeerVertexDeleteRetriesUnappliedOriginal(t *testing.T) {
	for _, mode := range []string{"floor-free", "D4"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			rt := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 1)
			s := rt.Executor()
			if mode == "D4" {
				s.WithTombstoneTTL(time.Hour)
			}
			if _, err := s.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "prior"}}); err != nil {
				t.Fatal(err)
			}
			key := keyspace.DataPrefix + "prior"
			old, err := rt.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = old.Close() }()
			peer := hlc.NodeID{2}
			stamp := rt.clock.Now()
			stamp.NodeID = peer
			m := &pb.Mutation{
				Origin: peer[:], Seq: 1, Hlc: prototime.EncodeHLC(stamp), NamespaceFormat: keyspace.Version,
				Op: &pb.MutationOp{Op: &pb.MutationOp_DeleteVertices{DeleteVertices: &pb.DeleteVerticesRequest{
					Keys: []string{key, key, keyspace.DataPrefix + "absent"},
				}}},
			}
			if mode == "D4" {
				m.TombstoneExpiration = timestamppb.New(time.Unix(0, stamp.WallNs).Add(time.Minute))
			}
			write := rt.tarp.stage
			refused := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse peer Delete")}
			prepares := 0
			wrongGeneration, refuse := true, true
			rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
				keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
			) error {
				stage, ok := writer.(*graphcache.PeerVertexDeleteTransaction[string, *pb.Vertex])
				if !ok || !slices.Equal(stage.Result().AcceptedIndexes(), []int{0, 1, 2}) {
					t.Fatalf("expected a staged Delete for the exact slots, got %T", writer)
				}
				if wrongGeneration {
					return write(ctx, gen+1, snap, batch, keys, writer)
				}
				if err := write(ctx, gen, snap, batch, keys, writer); err != nil {
					return err
				}
				prepares++
				if refuse {
					return refused
				}
				return nil
			}
			err = s.ApplyMutation(ctx, m)
			wrongGeneration = false
			unapplied := s.pendingMutations[peer][1]
			if connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, graphcache.ErrStoredVertexWriterPreimage) ||
				!errors.Is(err, graphstore.ErrGenerationChanged) || unapplied == nil || unapplied.applied || unapplied.faulted ||
				unapplied.walOp != nil || s.publicationFaultCount != 0 || rt.graph.VertexCount() != 1 ||
				requireCommittedOriginSequence(t, s, peer) != 0 || rt.log.Len() != 1 {
				t.Fatalf("disproved borrowed cut must roll back without arming repair or fencing: %v, pending=%+v", err, unapplied)
			}
			if err := s.ApplyMutation(ctx, m); !errors.Is(err, refused) || connect.CodeOf(err) != connect.CodeUnavailable {
				t.Fatalf("prepared Delete did not surface the definite WAL refusal: %v", err)
			}
			pending := s.pendingMutations[peer][1]
			if prepares != 1 || pending == nil || pending.applied || pending.faulted || pending.walOp != nil ||
				!proto.Equal(pending.mutation, m) || s.publicationFaultCount != 0 || rt.graph.VertexCount() != 1 ||
				rt.GraphStore().CommittedRevision() != old.Revision || requireCommittedOriginSequence(t, s, peer) != 0 || rt.log.Len() != 1 {
				t.Fatalf("refusal changed the committed cut or lost the sender Original: %+v", pending)
			}
			if _, err := s.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: "prior"}); err != nil {
				t.Fatalf("refused Delete changed the public view: %v", err)
			}
			refuse = false
			for range 2 {
				if err := s.ApplyMutation(ctx, m); err != nil {
					t.Fatal(err)
				}
			}
			rt.tarp.stage = write
			if prepares != 2 || requireCommittedOriginSequence(t, s, peer) != 1 || rt.log.Len() != 2 ||
				rt.GraphStore().CommittedRevision() != old.Revision+1 || s.pendingMutations[peer] != nil || rt.graph.VertexCount() != 0 {
				t.Fatalf("retry must select the Original exactly once: prepares=%d log=%d", prepares, rt.log.Len())
			}
			rows, err := diskRows()
			if err != nil {
				t.Fatal(err)
			}
			if _, found, err := rows.GetVertex(old.Snapshot, old.Generation, key); err != nil || !found {
				t.Fatalf("prior pin lost its Vertex: %t/%v", found, err)
			}
			if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: key})
				if err != nil || found != (mode == "D4") || found && (floor.HLC != stamp || !floor.Expiration.Equal(m.GetTombstoneExpiration().AsTime())) {
					t.Fatalf("selected Delete D4 = %+v/%t/%v", floor, found, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestGraphOnlyPeerVertexDeletePublishesOnlyAcceptedSlots(t *testing.T) {
	ctx := t.Context()
	rt := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 1)
	s := rt.Executor()
	s.WithTombstoneTTL(time.Hour)
	peer := hlc.NodeID{2}
	stamp := rt.clock.Now()
	stamp.NodeID = peer
	if _, err := s.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
		Key: "newer", Value: &pb.Vertex_String_{String_: "keep"},
	}}); err != nil {
		t.Fatal(err)
	}
	rt.graph.SetCausalMetadataLimits(graphcache.CausalMetadataLimits{MaxVertexEntries: 1})
	mutation := func(seq uint64, keys ...string) *pb.Mutation {
		return &pb.Mutation{
			Origin: peer[:], Seq: seq, Hlc: prototime.EncodeHLC(stamp), NamespaceFormat: keyspace.Version,
			TombstoneExpiration: timestamppb.New(time.Unix(0, stamp.WallNs).Add(time.Minute)),
			Op:                  &pb.MutationOp{Op: &pb.MutationOp_DeleteVertices{DeleteVertices: &pb.DeleteVerticesRequest{Keys: keys}}},
		}
	}
	newer := keyspace.DataPrefix + "newer"
	accepted := mutation(1, newer, keyspace.DataPrefix+"first", keyspace.DataPrefix+"second", newer)
	superseded := mutation(2, newer, newer)

	write := rt.tarp.stage
	prepares := 0
	refuse := false
	rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
		keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		stage, ok := writer.(interface {
			ApplyPreparedPeerDelete()
			Result() graphcache.DeleteOutcomes
		})
		if !ok {
			t.Fatalf("expected a prepared peer Delete, got %T", writer)
		}
		prepares++
		if refuse {
			if len(stage.Result().AcceptedIndexes()) != 0 {
				t.Fatal("superseded Delete unexpectedly accepted a slot")
			}
			return &mutationlog.DefiniteWALAbort{Cause: graphcache.ErrStoredVertexWriterPreimage}
		}
		return write(ctx, gen, snap, batch, keys, writer)
	}
	if err := s.ApplyMutation(ctx, accepted); err != nil {
		t.Fatalf("replica union must accept both D4 effects beyond a local capacity of one: %v", err)
	}
	refuse = true
	if err := s.ApplyMutation(ctx, superseded); connect.CodeOf(err) != connect.CodeUnavailable ||
		rt.graph.VertexCount() != 1 || s.publicationFaultCount != 0 ||
		requireCommittedOriginSequence(t, s, peer) != 1 || rt.log.Len() != 2 {
		t.Fatalf("unapplied all-superseded stage changed the committed cut: %v", err)
	}
	refuse = false
	if err := s.ApplyMutation(ctx, superseded); err != nil {
		t.Fatal(err)
	}
	rt.tarp.stage = write
	if prepares != 3 || requireCommittedOriginSequence(t, s, peer) != 2 || rt.log.Len() != 3 {
		t.Fatalf("peer Origin did not select both decisions: prepare count %d relay %d", prepares, rt.log.Len())
	}
	if got, err := s.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: "newer"}); err != nil || got.GetVertex().GetString_() != "keep" {
		t.Fatalf("superseded slots modified the newer Vertex: %v/%v", got, err)
	}
	if err := rt.log.VisitRetained(func(entry mutationlog.Entry) error {
		effect, ok := entry.Op.(*graphDeleteEffectEnvelope)
		if !ok {
			return nil
		}
		if effect.Mutation.GetSeq() == 1 && !slices.Equal(effect.AcceptedIndexes, []uint32{1, 2}) ||
			effect.Mutation.GetSeq() == 2 && len(effect.AcceptedIndexes) != 0 {
			t.Fatalf("unexpected accepted decision at sequence %d: %v", effect.Mutation.GetSeq(), effect.AcceptedIndexes)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
