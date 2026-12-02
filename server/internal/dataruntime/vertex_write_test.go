package dataruntime

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/search"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestGraphFirstVertexWritesUseCommittedCut(t *testing.T) {
	ctx := t.Context()
	rt, s := openTarpTestRuntime(t, t.TempDir(), 16)
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	payload := func(key, value string) *pb.Vertex {
		return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}}
	}
	const onlyStored, current = "disk-only", "peer-floor"
	if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: payload(current, "original")}); err != nil {
		t.Fatal(err)
	}
	peer := hlc.NodeID{7}
	peerWall := rt.clock.Now().WallNs + int64(time.Second)
	// Deliberately separate these planning inputs from the GraphCache
	// mirror to prove the public local and peer paths consult Tarp.
	if err := rt.GraphStore().UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, onlyStored, graphstore.Vertex[*pb.Vertex]{Value: payload(onlyStored, "original")}),
			rows.PutVertex(w, gen, current, graphstore.Vertex[*pb.Vertex]{Value: payload(current, "original"), HLC: hlc.Timestamp{WallNs: peerWall + 2, NodeID: peer}}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	out, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: payload(onlyStored, "replacement"), IfAbsent: true})
	if err != nil || out.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_CONDITION_NOT_MET {
		t.Fatalf("conditional Put = %v, %v", out, err)
	}
	if err := s.ApplyMutation(ctx, &pb.Mutation{
		Origin: peer[:], Seq: 1, Hlc: newHLC(peerWall, peer),
		Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: payload(current, "stale")}}},
	}); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{onlyStored, current} {
		got, err := s.GetVertex(ctx, &pb.GetVertexRequest{Key: key})
		if err != nil || got.GetVertex().GetString_() != "original" {
			t.Fatalf("Vertex %q = %v, %v", key, got, err)
		}
	}
	if s.LocalSeq(peer) != 1 {
		t.Fatal("a superseded peer Put did not advance its origin")
	}
	s.WithTombstoneTTL(time.Hour)
	if err := s.ApplyMutation(ctx, &pb.Mutation{
		Origin: peer[:], Seq: 2, Hlc: newHLC(peerWall+1, peer),
		TombstoneExpiration: timestamppb.New(time.Unix(0, peerWall+1).Add(time.Minute)),
		Op:                  &pb.MutationOp{Op: &pb.MutationOp_DeleteVertex{DeleteVertex: &pb.DeleteVertexRequest{Key: current}}},
	}); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetVertex(ctx, &pb.GetVertexRequest{Key: current})
	if err != nil || got.GetVertex().GetString_() != "original" || s.LocalSeq(peer) != 2 {
		t.Fatalf("superseded peer Delete altered the Vertex or skipped origin publication: %v, %v", got, err)
	}
	deleted, err := s.DeleteVertices(ctx, &pb.DeleteVerticesRequest{Keys: []string{onlyStored, onlyStored}})
	if err != nil || deleted.GetDeleted() != 1 || !slices.Equal(deleted.GetExisted(), []bool{true, false}) {
		t.Fatalf("duplicate Delete from the committed cut = %v, %v", deleted, err)
	}
	if _, err := s.GetVertex(ctx, &pb.GetVertexRequest{Key: onlyStored}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("deleted Vertex remains present: %v", err)
	}
}

func TestGraphFirstVertexPutPreservesAppliedPendingEffect(t *testing.T) {
	ctx := t.Context()
	rt, s := openTarpTestRuntime(t, t.TempDir(), 16)
	stage := rt.tarp.stage
	rt.tarp.stage = func(context.Context, uint64, *tarp.Snapshot, graphstore.Writer, graphcache.StorageKeys[string], graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		return &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("injected write rejection")}
	}
	const key = "pending"
	peer := hlc.NodeID{7}
	remote := &pb.Mutation{
		Origin: peer[:], Seq: 1, Hlc: newHLC(time.Now().UnixNano(), peer),
		Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{
			Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: "peer"}},
		}}},
	}
	if err := s.ApplyMutation(ctx, remote); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("failed publication = %v", err)
	}
	rt.tarp.stage = stage
	if p := s.pendingMutations[peer][1]; p == nil || !p.applied || s.publicationFaultCount != 1 || s.LocalSeq(peer) != 0 {
		t.Fatalf("original peer effect was not retained for repair: %+v faults=%d seq=%d", p, s.publicationFaultCount, s.LocalSeq(peer))
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		if _, found, err := rows.GetVertexMetadata(snap, gen, key); found || err != nil {
			t.Fatalf("pending key in disk cut: found=%t err=%v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	out, err := s.PutVertex(ctx, &pb.PutVertexRequest{IfAbsent: true, Vertex: &pb.Vertex{
		Key: key, Value: &pb.Vertex_String_{String_: "local"},
	}})
	if err != nil || out.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_CONDITION_NOT_MET || s.LocalSeq(rt.clock.NodeID()) != 0 {
		t.Fatalf("conditional Put over the pending effect = %v, %v", out, err)
	}
	if err := s.ApplyMutation(ctx, remote); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetVertex(ctx, &pb.GetVertexRequest{Key: key})
	if err != nil || got.GetVertex().GetString_() != "peer" || s.LocalSeq(peer) != 1 || s.publicationFaultCount != 0 {
		t.Fatalf("exact peer repair = %v, %v", got, err)
	}
}

func newStagedGraphFirstVertexRuntime(t testing.TB, dir string) (*ServingRuntime, *Executor) {
	t.Helper()
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](time.Hour)
	rt, err := OpenGraphDatabase(t.Context(), dir, hlc.NodeID{1}, graph, mutationlog.Options{Capacity: 16}, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	return rt, rt.Executor()
}

func TestStagedGraphFirstVertexRepairWithNewerPendingPeer(t *testing.T) {
	t.Run("LocalRepairsFirst", func(t *testing.T) { checkExactVertexPutRepair(t, false, time.Time{}, false) })
	t.Run("PeerRepairsFirst", func(t *testing.T) { checkExactVertexPutRepair(t, true, time.Time{}, false) })
	for _, peerFirst := range []bool{false, true} {
		name := "ElapsedLocalRepairsFirst"
		if peerFirst {
			name = "ElapsedPeerRepairsFirst"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				checkExactVertexPutRepair(t, peerFirst, time.Now().Add(time.Second+789*time.Nanosecond), false)
			})
		})
	}
	for _, peerFirst := range []bool{false, true} {
		name := "FinitePeerLocalRepairsFirst"
		if peerFirst {
			name = "FinitePeerRepairsFirst"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				checkExactVertexPutRepair(t, peerFirst, time.Time{}, true)
			})
		})
	}
}

func checkExactVertexPutRepair(t *testing.T, peerFirst bool, deadline time.Time, finitePeer bool) {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	rt, s := newStagedGraphFirstVertexRuntime(t, dir)
	stage := rt.tarp.stage
	fail := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("injected write rejection")}
	var approved *localVertexWALApproval
	var repaired, peerCanCommit bool
	rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
		keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		if err := stage(ctx, gen, snap, batch, keys, writer); err != nil {
			return err
		}
		local, ok := writer.(*localVertexWALWriter)
		if !ok {
			if peerCanCommit {
				return nil
			}
			return fail
		}
		if local.repairing {
			if local.approval != approved || !local.matches(approved.effect) || !local.approval.diskApproved {
				t.Fatal("repair lacks the original Graph/Search approval")
			}
			copy := *approved.effect.(*graphPutEffectEnvelope)
			if local.matches(&copy) {
				t.Fatal("a separate write borrowed the original approval")
			}
			repaired = true
			return nil
		}
		// Model successful admission at the original stage, then a definite
		// failure before graph, relay or origin rows reach disk.
		if approved != nil {
			t.Fatal("a retry re-ran the original admission")
		}
		approved = local.approval
		approved.diskRequired, approved.diskApproved = true, true
		return fail
	}
	const key = "item"
	local := &pb.PutVertexRequest{IfAbsent: true, Vertex: &pb.Vertex{
		Key: key, Value: &pb.Vertex_String_{String_: "local"},
	}}
	if !deadline.IsZero() {
		local.Vertex.Expiration = timestamppb.New(deadline)
	}
	if _, err := s.PutVertex(ctx, local); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("failed local publication = %v", err)
	}
	pending := s.pendingLocalMutation
	if pending == nil || approved == nil || pending.walOp != approved.effect || pending.vertexApproval != approved {
		t.Fatal("definite failure did not retain the approved original operation")
	}
	local.Vertex.Value = &pb.Vertex_String_{String_: "caller changed"}
	if !deadline.IsZero() {
		local.Vertex.Expiration = timestamppb.New(deadline.Add(time.Hour))
	}
	if got, found := rt.graph.GetVertex(key); !found || got.GetString_() != "local" {
		t.Fatalf("caller changed the pending Vertex: %v/%t", got, found)
	}
	origin := rt.clock.NodeID()
	peer := hlc.NodeID{7}
	remote := &pb.Mutation{
		Origin: peer[:], Seq: 1, Hlc: newHLC(pending.mutation.GetHlc().GetWallNs(), peer),
		Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{
			Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: "peer"}},
		}}},
	}
	// The complete HLC, including the NodeID tie-breaker, decides which
	// publication can skip a newer selected row.
	remote.Hlc.Logical = pending.mutation.Hlc.GetLogical()
	var peerDeadline time.Time
	if finitePeer {
		peerDeadline = time.Now().Add(time.Second + 456*time.Nanosecond)
		remote.GetOp().GetPutVertex().Vertex.Expiration = timestamppb.New(peerDeadline)
	}
	if err := s.ApplyMutation(ctx, remote); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("failed peer publication = %v", err)
	}
	peerPending := s.pendingMutations[peer][1]
	if peerPending == nil {
		t.Fatal("the peer Put was not queued")
	}
	if peerPut, ok := peerPending.walOp.(*graphPutEffectEnvelope); !ok || peerPut.ownedVertices == nil || len(peerPut.ownedVertices.items) != 1 ||
		!peerPut.ownedVertices.items[0].expiration.Equal(peerDeadline) {
		t.Fatal("the newer pending peer Put did not keep its own accepted postimage")
	}
	deleter := hlc.NodeID{8}
	deleteStamp := newHLC(remote.Hlc.GetWallNs()+1, deleter)
	del := &pb.Mutation{Origin: deleter[:], Seq: 1, Hlc: deleteStamp, Op: &pb.MutationOp{
		Op: &pb.MutationOp_DeleteVertex{DeleteVertex: &pb.DeleteVertexRequest{Key: key}},
	}}
	if err := s.ApplyMutation(ctx, del); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("unsupported overlapping Delete = %v, want Unavailable", err)
	}
	if queued := s.pendingMutations[deleter][1]; queued == nil || queued.applied || s.LocalSeq(deleter) != 0 {
		t.Fatalf("unsupported Delete changed graph or origin = %+v", queued)
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	checkCut := func(wantValue string, wantLocal, wantPeer uint64) {
		t.Helper()
		if s.LocalSeq(origin) != wantLocal || s.LocalSeq(peer) != wantPeer {
			t.Fatalf("in-memory origins = %d/%d, want %d/%d", s.LocalSeq(origin), s.LocalSeq(peer), wantLocal, wantPeer)
		}
		if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
			stored, found, err := rows.GetVertex(snap, gen, key)
			var wantDeadline time.Time
			if wantValue == "local" {
				wantDeadline = deadline
			} else if wantValue == "peer" {
				wantDeadline = peerDeadline
			}
			if err != nil || found != (wantValue != "") ||
				found && (stored.Value.GetString_() != wantValue || !stored.Expiration.Equal(wantDeadline)) {
				t.Fatalf("committed Vertex = %q/%t/%v deadline %v, want %q deadline %v",
					stored.Value.GetString_(), found, err, stored.Expiration, wantValue, wantDeadline)
			}
			if found {
				wantStamp := hlcFromProto(pending.mutation.Hlc)
				if wantValue == "peer" {
					wantStamp = hlcFromProto(remote.Hlc)
				}
				if stored.HLC != wantStamp {
					t.Fatalf("committed timestamp = %+v, want %+v", stored.HLC, wantStamp)
				}
			}
			for _, origin := range []struct {
				id   hlc.NodeID
				want uint64
			}{{origin, wantLocal}, {peer, wantPeer}} {
				raw, err := snap.Get(tarpOriginKey(gen, origin.id))
				if origin.want == 0 && errors.Is(err, tarp.ErrNotFound) {
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				state, err := readTarpOrigin(raw, origin.id)
				if err != nil || state.LastSeq != origin.want {
					t.Fatalf("durable origin %x = %d/%v, want %d", origin.id, state.LastSeq, err, origin.want)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	checkCut("", 0, 0)
	if !deadline.IsZero() {
		time.Sleep(time.Until(deadline))
		if now := time.Now(); !now.Equal(deadline) {
			t.Fatalf("repair clock = %v, want exact deadline %v", now, deadline)
		}
	}

	if peerFirst {
		if finitePeer {
			time.Sleep(time.Until(peerDeadline))
		}
		peerCanCommit = true
		if err := s.ApplyMutation(ctx, remote); err != nil {
			t.Fatal(err)
		}
		checkCut("peer", 0, 1)
	}
	if finitePeer && peerFirst {
		// The peer is already expired. Repair the older WAL without
		// submitting a fresh conditional Put that could now succeed.
		err := func() error {
			gate := s.lockPublicationGate("test_vertex_repair", false)
			defer gate.Unlock()
			return s.prepareLocalMutationLocked()
		}()
		if err != nil || !repaired {
			t.Fatalf("older owner repair = %v, repaired=%t", err, repaired)
		}
	} else {
		out, err := s.PutVertex(ctx, local)
		if err != nil || out.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_CONDITION_NOT_MET || !repaired {
			t.Fatalf("retry = %v, %v, repaired=%t", out, err, repaired)
		}
	}
	if s.pendingLocalMutation != nil {
		t.Fatal("local repair remained pending")
	}
	if peerFirst {
		checkCut("peer", 1, 1)
	} else {
		checkCut("local", 1, 0)
		if s.publicationFaultCount != 1 {
			t.Fatal("local repair cleared the peer's pending fault")
		}
		if applied, found := rt.graph.GetVertex(key); !found || applied.GetString_() != "peer" {
			t.Fatalf("local repair released the newer pending payload: %v/%t", applied, found)
		}
		if finitePeer {
			time.Sleep(time.Until(peerDeadline))
		}
		peerCanCommit = true
		if err := s.ApplyMutation(ctx, remote); err != nil {
			t.Fatal(err)
		}
		checkCut("peer", 1, 1)
	}
	if s.publicationFaultCount != 0 {
		t.Fatalf("finished repairs left %d publication faults", s.publicationFaultCount)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	rt, reopened := newStagedGraphFirstVertexRuntime(t, dir)
	if reopened.LocalSeq(origin) != 1 || reopened.LocalSeq(peer) != 1 {
		t.Fatalf("reopened origins = %d/%d", reopened.LocalSeq(origin), reopened.LocalSeq(peer))
	}
	stored, err := reopened.GetVertex(ctx, &pb.GetVertexRequest{Key: key})
	if !finitePeer {
		if err != nil || stored.GetVertex().GetString_() != "peer" {
			t.Fatalf("reopened Vertex = %v/%v", stored, err)
		}
		return
	}
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("reopened elapsed peer Vertex = %v/%v", stored, err)
	}
	if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		floor, found, err := rows.GetFloor(snap, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: key})
		if err != nil || !found || floor.HLC != hlcFromProto(remote.Hlc) || !floor.Expiration.IsZero() {
			t.Fatalf("reclamation changed the peer's original HLC: %+v/%t/%v", floor, found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestElapsedAcceptedVertexPutRepairReopensWithOriginalFloor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		dir := t.TempDir()
		rt, executor := newStagedGraphFirstVertexRuntime(t, dir)
		const key = "expires"
		deadline := time.Now().Add(time.Second + 789*time.Nanosecond)
		if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
			Key: key, Value: &pb.Vertex_String_{String_: "older committed"},
			Expiration: timestamppb.New(deadline.Add(time.Hour)),
		}}); err != nil {
			t.Fatal(err)
		}
		stage := rt.tarp.stage
		rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject accepted live Put")}
		rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
			keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
		) error {
			if err := stage(ctx, gen, snap, batch, keys, writer); err != nil {
				return err
			}
			return rejected
		}
		put := &pb.PutVertexRequest{Vertex: &pb.Vertex{
			Key: key, Value: &pb.Vertex_String_{String_: "accepted live"}, Expiration: timestamppb.New(deadline),
		}}
		_, err := executor.PutVertex(ctx, put)
		rt.tarp.stage = stage
		if connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, rejected) {
			t.Fatalf("initial rejected Put = %v", err)
		}
		pending := executor.pendingLocalMutation
		if pending == nil {
			t.Fatal("the original accepted Put was not retained")
		}
		effect, ok := pending.walOp.(*graphPutEffectEnvelope)
		if !ok || effect.ownedVertices == nil || !effect.ownedVertices.items[0].expiration.Equal(deadline) {
			t.Fatalf("the pending Put lost its absolute deadline: %+v", pending.walOp)
		}
		stamp := hlcFromProto(effect.Mutation.GetHlc())
		origin := rt.clock.NodeID()
		time.Sleep(time.Until(deadline))
		if !time.Now().Equal(deadline) {
			t.Fatal("test did not reach the original deadline exactly")
		}
		peer := hlc.NodeID{8}
		finitePeer := &pb.Mutation{Origin: peer[:], Seq: 1, Hlc: newHLC(deadline.UnixNano(), peer), Op: &pb.MutationOp{
			Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{
				Key: key, Expiration: timestamppb.New(deadline),
			}}},
		}}
		if err := executor.ApplyMutation(ctx, finitePeer); connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, graphcache.ErrReplicatedVertexPutExpired) {
			t.Fatalf("elapsed finite peer intent = %v, want deferred before producing a barrier", err)
		}
		if queued := executor.pendingMutations[peer][1]; queued == nil || queued.applied || executor.LocalSeq(peer) != 0 {
			t.Fatalf("finite peer intent changed graph or frontier: %+v", queued)
		}
		if err := func() error {
			gate := executor.lockPublicationGate("test_vertex_repair", false)
			defer gate.Unlock()
			return executor.prepareLocalMutationLocked()
		}(); err != nil || executor.LocalSeq(origin) != 2 || executor.publicationFaultCount != 0 {
			t.Fatalf("elapsed owner repair = %v, seq=%d, faults=%d", err, executor.LocalSeq(origin), executor.publicationFaultCount)
		}
		rows, err := graphstorage.Rows()
		if err != nil {
			t.Fatal(err)
		}
		if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			stored, found, err := rows.GetVertex(view.Snapshot, view.Generation, key)
			if err != nil || !found || !stored.Expiration.Equal(deadline) || stored.HLC != stamp || stored.Value.GetString_() != "accepted live" {
				t.Fatalf("repair changed the accepted physical postimage: %+v/%t/%v", stored, found, err)
			}
			if _, visible, err := rows.VertexAt(view.Rows(), key, deadline); err != nil || visible {
				t.Fatalf("Vertex visibility at exact deadline = %t/%v", visible, err)
			}
			if _, visible, err := rows.VertexAt(view.Rows(), key, deadline.Add(-time.Nanosecond)); err != nil || !visible {
				t.Fatalf("Vertex visibility just before deadline = %t/%v", visible, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := rt.Close(); err != nil {
			t.Fatal(err)
		}

		rt, executor = newStagedGraphFirstVertexRuntime(t, dir)
		if executor.LocalSeq(origin) != 2 {
			t.Fatal("recovery lost the accepted Put's origin position")
		}
		stale := hlc.NodeID{9}
		old := &pb.Mutation{Origin: stale[:], Seq: 1, Hlc: newHLC(stamp.WallNs-1, stale), Op: &pb.MutationOp{
			Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: key}}},
		}}
		if err := executor.ApplyMutation(ctx, old); err != nil {
			t.Fatal(err)
		}
		if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			if _, found, err := rows.GetVertexMetadata(view.Snapshot, view.Generation, key); err != nil || found {
				t.Fatalf("startup expiry left or resurrected the Vertex: %t/%v", found, err)
			}
			floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: key})
			if err != nil || !found || floor.HLC != stamp || !floor.Expiration.IsZero() {
				t.Fatalf("startup expiry did not retain the original HLC: %+v/%t/%v", floor, found, err)
			}
			watermark, err := graphstore.VertexExpiryWatermark(ctx, view.Snapshot, view.Generation)
			if err != nil || !watermark.Equal(deadline) {
				t.Fatalf("expiry watermark = %v/%v, want %v", watermark, err, deadline)
			}
			if _, visible, err := rows.VertexAt(view.Rows(), key, deadline.Add(-time.Nanosecond)); err != nil || visible {
				t.Fatalf("earlier wall reading resurrected a reclaimed Vertex: %t/%v", visible, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}

func TestExpiredPeerVertexOwnerRetriesThroughOrdinaryBarrier(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		rt, executor := newStagedGraphFirstVertexRuntime(t, t.TempDir())
		stage := rt.tarp.stage
		rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject first local WAL")}
		rt.tarp.stage = func(context.Context, uint64, *tarp.Snapshot, graphstore.Writer, graphcache.StorageKeys[string], graphcache.StorageRowWriter[string, *pb.Vertex]) error {
			return rejected
		}
		local := &pb.PutVertexRequest{IfAbsent: true, Vertex: &pb.Vertex{
			Key: "k", Value: &pb.Vertex_String_{String_: "pending local"},
		}}
		_, err := executor.PutVertex(ctx, local)
		rt.tarp.stage = stage
		if connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, rejected) {
			t.Fatalf("failed original Put = %v", err)
		}
		peer := hlc.NodeID{7}
		deadline := time.Now().Add(time.Second)
		stamp := newHLC(deadline.UnixNano(), peer)
		write := &pb.Mutation{Origin: peer[:], Seq: 1, Hlc: stamp, Op: &pb.MutationOp{
			Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{
				Key: "k", Expiration: timestamppb.New(deadline),
			}}},
		}}
		time.Sleep(time.Until(deadline))
		err = executor.ApplyMutation(ctx, write)
		if connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, graphcache.ErrReplicatedVertexPutExpired) {
			t.Fatalf("overlapping Put at expiry = %v", err)
		}
		queued := executor.pendingMutations[peer][1]
		if queued == nil || queued.applied || queued.faulted || queued.walOp != nil || executor.LocalSeq(peer) != 0 ||
			executor.publicationFaultCount != 1 {
			t.Fatalf("expired Put changed pending state = %+v", queued)
		}
		if value, found := rt.graph.GetVertex("k"); !found || value.GetString_() != "pending local" ||
			len(rt.graph.SnapshotCausalBarriers().Vertices) != 0 {
			t.Fatalf("expired Put changed the graph: %v/%t", value, found)
		}

		out, err := executor.PutVertex(ctx, local)
		if err != nil || out.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_CONDITION_NOT_MET ||
			executor.LocalSeq(rt.clock.NodeID()) != 1 || executor.publicationFaultCount != 0 {
			t.Fatalf("local owner's repair = %v/%v", out, err)
		}
		if err := executor.ApplyMutation(ctx, write); err != nil || executor.LocalSeq(peer) != 1 {
			t.Fatalf("ordinary retry after local repair = %v, origin %d", err, executor.LocalSeq(peer))
		}
		rows, err := graphstorage.Rows()
		if err != nil {
			t.Fatal(err)
		}
		if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
			if _, found, err := rows.GetVertexMetadata(snap, gen, "k"); err != nil || found {
				t.Fatalf("expired retry retained a Vertex row: %t/%v", found, err)
			}
			floor, found, err := rows.GetFloor(snap, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: "k"})
			if err != nil || !found || floor.HLC != hlcFromProto(stamp) || !floor.Expiration.IsZero() {
				t.Fatalf("expired retry lost its authoritative barrier: %+v/%t/%v", floor, found, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}

func TestEqualHLCPeerVertexPutDefersBeforeApply(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	rt, executor := newStagedGraphFirstVertexRuntime(t, dir)
	const key = "equal"
	local := &pb.PutVertexRequest{IfAbsent: true, Vertex: &pb.Vertex{
		Key: key, Value: &pb.Vertex_String_{String_: "pending local"},
	}}
	stage := rt.tarp.stage
	rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject original local WAL")}
	rt.tarp.stage = func(context.Context, uint64, *tarp.Snapshot, graphstore.Writer, graphcache.StorageKeys[string], graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		return rejected
	}
	_, err := executor.PutVertex(ctx, local)
	rt.tarp.stage = stage
	if connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, rejected) {
		t.Fatalf("initial local Put = %v", err)
	}
	pending := executor.pendingLocalMutation
	if pending == nil {
		t.Fatal("local Put was not retained")
	}
	origin, peer := rt.clock.NodeID(), hlc.NodeID{7}
	stamp := newHLC(pending.mutation.GetHlc().GetWallNs(), peer)
	stamp.Logical = pending.mutation.GetHlc().GetLogical()
	put := func(seq uint64, value string) *pb.Mutation {
		return &pb.Mutation{Origin: peer[:], Seq: seq, Hlc: stamp, Op: &pb.MutationOp{
			Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{
				Key: key, Value: &pb.Vertex_String_{String_: value},
			}}},
		}}
	}
	if err := executor.ApplyMutation(ctx, put(1, "first peer")); err != nil || executor.LocalSeq(peer) != 1 {
		t.Fatalf("first peer Put = %v, origin %d", err, executor.LocalSeq(peer))
	}
	equal := put(2, "equal later peer")
	err = executor.ApplyMutation(ctx, equal)
	queued := executor.pendingMutations[peer][2]
	value, found := rt.graph.GetVertex(key)
	if connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, errPendingVertexPutRepair) ||
		queued == nil || queued.applied || queued.faulted || queued.walOp != nil ||
		executor.LocalSeq(peer) != 1 || executor.LocalSeq(origin) != 0 || executor.publicationFaultCount != 1 ||
		!found || value.GetString_() != "first peer" {
		t.Fatalf("equal Put after first commit = %v, queue %+v, origins %d/%d, faults %d, applied %v/%t",
			err, queued, executor.LocalSeq(origin), executor.LocalSeq(peer), executor.publicationFaultCount, value, found)
	}

	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	checkSelected := func(want string, wantPeerSeq uint64) {
		t.Helper()
		if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
			stored, found, err := rows.GetVertex(snap, gen, key)
			if err != nil || !found || stored.Value.GetString_() != want || stored.HLC != hlcFromProto(stamp) {
				t.Fatalf("selected Vertex = %+v/%t/%v, want %q at %+v", stored, found, err, want, stamp)
			}
			raw, err := snap.Get(tarpOriginKey(gen, peer))
			if err != nil {
				return err
			}
			cursor, err := readTarpOrigin(raw, peer)
			if err != nil || cursor.LastSeq != wantPeerSeq {
				t.Fatalf("selected peer seq = %d/%v, want %d", cursor.LastSeq, err, wantPeerSeq)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	checkSelected("first peer", 1)
	out, err := executor.PutVertex(ctx, local)
	if err != nil || out.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_CONDITION_NOT_MET ||
		executor.LocalSeq(origin) != 1 || executor.publicationFaultCount != 0 {
		t.Fatalf("repair original local Put = %v/%v", out, err)
	}
	checkSelected("first peer", 1)
	if err := executor.ApplyMutation(ctx, equal); err != nil || executor.LocalSeq(peer) != 2 {
		t.Fatalf("ordinary equal-HLC replay = %v, origin %d", err, executor.LocalSeq(peer))
	}
	checkSelected("equal later peer", 2)

	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	_, reopened := newStagedGraphFirstVertexRuntime(t, dir)
	got, err := reopened.GetVertex(ctx, &pb.GetVertexRequest{Key: key})
	if err != nil || got.GetVertex().GetString_() != "equal later peer" ||
		reopened.LocalSeq(origin) != 1 || reopened.LocalSeq(peer) != 2 {
		t.Fatalf("reopened equal-HLC Vertex = %v/%v, origins %d/%d", got, err, reopened.LocalSeq(origin), reopened.LocalSeq(peer))
	}
}

func TestDirtyPeerVertexBatchRepairsIndividualPostimages(t *testing.T) {
	for _, localFirst := range []bool{true, false} {
		name := "PeerFirstWithNewerCommittedIndependentSlot"
		if localFirst {
			name = "LocalFirst"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			rt, executor := newStagedGraphFirstVertexRuntime(t, dir)
			rt.graph.EnableSearchIndex(func(_ string, v *pb.Vertex) search.Document { return search.Text(v.GetString_()) }, strings.Compare)
			rt.tarp.trackSearch = true
			vertex := func(key, value string) *pb.Vertex {
				return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}}
			}
			if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: vertex("independent", "seed")}); err != nil {
				t.Fatal(err)
			}
			origin, peer, later := rt.clock.NodeID(), hlc.NodeID{7}, hlc.NodeID{8}
			stage := rt.tarp.stage
			reject := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject WAL after staging")}
			rejectLocal, rejectPeer := true, true
			rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
				if err := stage(ctx, gen, snap, batch, keys, writer); err != nil {
					return err
				}
				if owned, ok := writer.(*storedVertexWALWrite); rejectLocal || rejectPeer && ok && owned.owner.stamp.NodeID == peer {
					return reject
				}
				return nil
			}
			_, err := executor.PutVertex(ctx, &pb.PutVertexRequest{IfAbsent: true, Vertex: vertex("shared", "localowner")})
			rejectLocal = false
			if !errors.Is(err, reject) || executor.pendingLocalMutation == nil {
				t.Fatalf("initial local Put did not retain its owner: %v", err)
			}
			localStamp := hlcFromProto(executor.pendingLocalMutation.mutation.GetHlc())
			peerStamp := newHLC(localStamp.WallNs, peer)
			peerStamp.Logical = localStamp.Logical
			batch := &pb.Mutation{Origin: peer[:], Seq: 1, Hlc: peerStamp, Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertices{
				PutVertices: &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
					vertex("shared", "cobalt"), nil, vertex("independent", "vermilion"),
					vertex("shared", "quartz"), vertex("new", "jade"),
				}},
			}}}
			if err := executor.ApplyMutation(ctx, batch); connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, reject) {
				t.Fatalf("peer batch did not reach its own WAL: %v", err)
			}
			pending := executor.pendingMutations[peer][1]
			if pending == nil || !pending.applied || !pending.faulted {
				t.Fatalf("peer batch was not retained after application: %+v", pending)
			}
			effect, ok := pending.walOp.(*graphPutEffectEnvelope)
			if !ok || effect.ownedVertices == nil || len(effect.ownedVertices.items) != 3 || !slices.Equal(effect.Accepted, []graphPutAcceptedEffect{
				{Index: 0, Kind: graphPutEffectLive}, {Index: 2, Kind: graphPutEffectLive},
				{Index: 3, Kind: graphPutEffectLive}, {Index: 4, Kind: graphPutEffectLive},
			}) {
				t.Fatalf("peer WAL evidence = %+v", pending.walOp)
			}
			if hits := rt.graph.SearchVertices("quartz", 10, ""); len(hits) != 1 || hits[0].ID != "shared" {
				t.Fatalf("final duplicate missing from applied Search: %+v", hits)
			}
			if hits := rt.graph.SearchVertices("cobalt", 10, ""); len(hits) != 0 {
				t.Fatalf("overwritten duplicate leaked into applied Search: %+v", hits)
			}
			rows, err := diskRows()
			if err != nil {
				t.Fatal(err)
			}
			laterStamp := newHLC(localStamp.WallNs, later)
			laterStamp.Logical = localStamp.Logical
			check := func(shared string, sharedStamp hlc.Timestamp, independent string, independentStamp hlc.Timestamp, newKey bool, localSeq, peerSeq, laterSeq uint64) {
				t.Helper()
				if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
					for _, want := range []struct {
						key, value string
						stamp      hlc.Timestamp
					}{{"shared", shared, sharedStamp}, {"independent", independent, independentStamp}, {"new", "jade", hlcFromProto(peerStamp)}} {
						if want.key == "new" && !newKey {
							want.value = ""
						}
						row, found, err := rows.GetVertex(snap, gen, want.key)
						if err != nil || found != (want.value != "") || found && (row.Value.GetString_() != want.value || (want.stamp != (hlc.Timestamp{}) && row.HLC != want.stamp)) {
							t.Fatalf("selected Vertex %q = %+v/%t/%v, want %q at %+v", want.key, row, found, err, want.value, want.stamp)
						}
					}
					for _, want := range []struct {
						origin hlc.NodeID
						seq    uint64
					}{{origin, localSeq}, {peer, peerSeq}, {later, laterSeq}} {
						raw, err := snap.Get(tarpOriginKey(gen, want.origin))
						if want.seq == 0 && errors.Is(err, tarp.ErrNotFound) {
							continue
						}
						if err != nil {
							return err
						}
						progress, err := readTarpOrigin(raw, want.origin)
						if err != nil || progress.LastSeq != want.seq {
							t.Fatalf("durable origin %x = %d/%v, want %d", want.origin, progress.LastSeq, err, want.seq)
						}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			check("", hlc.Timestamp{}, "seed", hlc.Timestamp{}, false, 1, 0, 0)
			repairLocal := func() {
				t.Helper()
				gate := executor.lockPublicationGate("test_vertex_repair", false)
				defer gate.Unlock()
				if err := executor.prepareLocalMutationLocked(); err != nil {
					t.Fatal(err)
				}
			}
			wantIndependent, wantIndependentStamp, localSeq, laterSeq := "vermilion", hlcFromProto(peerStamp), uint64(1), uint64(0)
			if localFirst {
				repairLocal()
				localSeq = 2
				check("localowner", localStamp, "seed", hlc.Timestamp{}, false, localSeq, 0, 0)
			} else {
				newer := &pb.Mutation{Origin: later[:], Seq: 1, Hlc: laterStamp, Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{
					PutVertex: &pb.PutVertexRequest{Vertex: vertex("independent", "laterpeer")},
				}}}
				if err := executor.ApplyMutation(ctx, newer); err != nil {
					t.Fatalf("newer peer Put on one pending batch key: %v", err)
				}
				wantIndependent, wantIndependentStamp, laterSeq = "laterpeer", hlcFromProto(laterStamp), 1
				check("", hlc.Timestamp{}, wantIndependent, wantIndependentStamp, false, 1, 0, laterSeq)
			}
			var searchBefore tarpSearchCut
			if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
				var err error
				searchBefore, err = readTarpSearchCut(ctx, snap, gen)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			rejectPeer = false
			if err := executor.ApplyMutation(ctx, batch); err != nil {
				t.Fatalf("peer batch repair: %v", err)
			}
			check("quartz", hlcFromProto(peerStamp), wantIndependent, wantIndependentStamp, true, localSeq, 1, laterSeq)
			if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
				after, err := readTarpSearchCut(ctx, snap, gen)
				if err != nil {
					return err
				}
				var changed []string
				if err := visitTarpSearchChanges(ctx, snap, gen, after, searchBefore.last, searchBefore.digest, 1024, 3, func(_ uint64, key string) error {
					changed = append(changed, key)
					return nil
				}); err != nil {
					return err
				}
				want := []string{"new", "shared"}
				if localFirst {
					want = []string{"independent", "new", "shared"}
				}
				if after.last != searchBefore.last+1 || !slices.Equal(changed, want) {
					t.Fatalf("Search journal changed %v, want %v in one transaction", changed, want)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if !localFirst {
				repairLocal()
			}
			if executor.publicationFaultCount != 0 {
				t.Fatalf("finished repairs left %d faults", executor.publicationFaultCount)
			}
			if err := rt.Close(); err != nil {
				t.Fatal(err)
			}
			rt, executor = newStagedGraphFirstVertexRuntime(t, dir)
			check("quartz", hlcFromProto(peerStamp), wantIndependent, wantIndependentStamp, true, 2, 1, laterSeq)
			got, err := executor.GetVertex(ctx, &pb.GetVertexRequest{Key: "shared"})
			if err != nil || got.GetVertex().GetString_() != "quartz" || executor.LocalSeq(origin) != 2 ||
				executor.LocalSeq(peer) != 1 || executor.LocalSeq(later) != laterSeq {
				t.Fatalf("reopened Vertex and origins: %v/%v, %d/%d/%d", got, err, executor.LocalSeq(origin), executor.LocalSeq(peer), executor.LocalSeq(later))
			}
		})
	}
}

func TestDirtyPeerVertexBatchDefersUnsupportedPreimages(t *testing.T) {
	for _, barrier := range []bool{false, true} {
		name := "GenericPendingEdgeEndpoint"
		if barrier {
			name = "AcceptedBarrier"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			rt, executor := newStagedGraphFirstVertexRuntime(t, t.TempDir())
			const shared, disjoint = "shared", "disjoint"
			vertex := func(key, value string) *pb.Vertex {
				return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}}
			}
			if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: vertex(disjoint, "original")}); err != nil {
				t.Fatal(err)
			}
			stage := rt.tarp.stage
			reject := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject original WAL")}
			rt.tarp.stage = func(context.Context, uint64, *tarp.Snapshot, graphstore.Writer, graphcache.StorageKeys[string], graphcache.StorageRowWriter[string, *pb.Vertex]) error {
				return reject
			}
			_, err := executor.PutVertex(ctx, &pb.PutVertexRequest{IfAbsent: true, Vertex: vertex(shared, "localowner")})
			if !errors.Is(err, reject) || executor.pendingLocalMutation == nil {
				t.Fatalf("original local Put = %v", err)
			}
			localStamp := hlcFromProto(executor.pendingLocalMutation.mutation.GetHlc())
			peer, edgeOrigin := hlc.NodeID{7}, hlc.NodeID{8}
			stamp := newHLC(localStamp.WallNs, peer)
			stamp.Logical = localStamp.Logical
			var edge *pb.Mutation
			if !barrier {
				edge = &pb.Mutation{Origin: edgeOrigin[:], Seq: 1, Hlc: newHLC(stamp.WallNs, edgeOrigin), Op: &pb.MutationOp{Op: &pb.MutationOp_PutEdge{
					PutEdge: &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: disjoint, Head: "endpoint", Weight: 2}},
				}}}
				if err := executor.ApplyMutation(ctx, edge); !errors.Is(err, reject) {
					t.Fatalf("generic endpoint writer did not reach WAL: %v", err)
				}
				pending := executor.pendingMutations[edgeOrigin][1]
				if pending == nil || !pending.applied || !pending.faulted {
					t.Fatalf("generic endpoint writer did not remain applied: %+v", pending)
				}
			}
			rt.tarp.stage = stage
			batch := &pb.Mutation{Origin: peer[:], Seq: 1, Hlc: stamp, Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertices{
				PutVertices: &pb.PutVerticesRequest{Vertices: []*pb.Vertex{vertex(shared, "peer"), vertex(disjoint, "replacement")}},
			}}}
			if barrier {
				batch.Op.Op = &pb.MutationOp_ReplicatedPutVertices{ReplicatedPutVertices: &pb.ReplicatedPutVertices{Entries: []*pb.ReplicatedPutVertex{
					{Outcome: &pb.ReplicatedPutVertex_Live{Live: vertex(shared, "peer")}},
					{Outcome: &pb.ReplicatedPutVertex_CausalBarrier{CausalBarrier: &pb.VertexCausalBarrier{Key: disjoint}}},
				}}}
			}
			faults := executor.publicationFaultCount
			err = executor.ApplyMutation(ctx, batch)
			pending := executor.pendingMutations[peer][1]
			if connect.CodeOf(err) != connect.CodeUnavailable || pending == nil || pending.applied || pending.walOp != nil || pending.faulted ||
				executor.LocalSeq(peer) != 0 || executor.publicationFaultCount != faults {
				t.Fatalf("ineligible batch changed publication: %v, %+v", err, pending)
			}
			for key, want := range map[string]string{shared: "localowner", disjoint: "original"} {
				if got, found := rt.graph.GetVertex(key); !found || got.GetString_() != want {
					t.Fatalf("ineligible batch changed %q: %v/%t", key, got, found)
				}
			}
			if barrier {
				gate := executor.lockPublicationGate("test_vertex_repair", false)
				err := executor.prepareLocalMutationLocked()
				gate.Unlock()
				if err != nil {
					t.Fatal(err)
				}
			} else if err := executor.ApplyMutation(ctx, edge); err != nil {
				t.Fatal(err)
			}
			if err := executor.ApplyMutation(ctx, batch); err != nil || executor.LocalSeq(peer) != 1 {
				t.Fatalf("retry after blocking owner repaired = %v, progress %d", err, executor.LocalSeq(peer))
			}
			if barrier {
				if got, found := rt.graph.GetVertex(disjoint); found {
					t.Fatalf("ordinary retry did not apply barrier: %v", got)
				}
			}
		})
	}
}

type rejectedLocalGraphWrite struct{}

func (rejectedLocalGraphWrite) Error() string { return "injected admission rejection" }
func (e rejectedLocalGraphWrite) graphWriteRejection() error {
	return connect.NewError(connect.CodeResourceExhausted, e)
}

func TestStagedGraphFirstVertexAdmissionRejectionAbortsGraph(t *testing.T) {
	ctx := t.Context()
	rt, s := newStagedGraphFirstVertexRuntime(t, t.TempDir())
	stage := rt.tarp.stage
	rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
		keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		local, ok := writer.(*localVertexWALWriter)
		if !ok || local.repairing {
			t.Fatal("fresh write did not supply a reversible staged writer")
		}
		if err := stage(ctx, gen, snap, batch, keys, writer); err != nil {
			return err
		}
		local.approval.diskRequired = true
		return &mutationlog.DefiniteWALAbort{Cause: rejectedLocalGraphWrite{}}
	}
	request := &pb.PutVertexRequest{IfAbsent: true, Vertex: &pb.Vertex{
		Key: "blocked", Value: &pb.Vertex_String_{String_: "value"},
	}}
	if _, err := s.PutVertex(ctx, request); connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("admission rejection = %v", err)
	}
	if s.pendingLocalMutation != nil || s.publicationFaultCount != 0 || s.LocalSeq(rt.clock.NodeID()) != 0 {
		t.Fatal("an unaccepted write became repairable or advanced its origin")
	}
	if _, live := rt.graph.GetVertex("blocked"); live {
		t.Fatal("admission rejection left the staged GraphCache candidate visible")
	}
	rt.tarp.stage = stage
	if out, err := s.PutVertex(ctx, request); err != nil || out.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		t.Fatalf("retry after rejected admission = %v, %v", out, err)
	}
}

func TestStagedGraphFirstVertexDeleteRepairsOriginalBeforeUsingAppliedView(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	rt, s := newStagedGraphFirstVertexRuntime(t, dir)
	s.WithTombstoneTTL(time.Hour)
	const overlap, pendingOnly = "overlap", "pending-only"
	vertex := func(key, value string) *pb.Vertex {
		return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}}
	}
	if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: vertex(overlap, "original")}); err != nil {
		t.Fatal(err)
	}
	stage := rt.tarp.stage
	fail := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("injected write rejection")}
	var original *graphDeleteEffectEnvelope
	var originalApproval *localVertexWALApproval
	var repaired, usedAppliedView bool
	rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
		keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		if err := stage(ctx, gen, snap, batch, keys, writer); err != nil {
			return err
		}
		local, ok := writer.(*localVertexWALWriter)
		if !ok {
			return fail // The peer applies its graph effect but cannot append yet.
		}
		if local.requiresSearchAdmission() {
			t.Fatal("an ordinary exact Delete requested a strict Search admission")
		}
		effect, ok := local.approval.effect.(*graphDeleteEffectEnvelope)
		if !ok || !local.matches(effect) {
			t.Fatal("local Delete lacks its exact graph-effect envelope")
		}
		if local.repairing {
			if effect != original || local.approval != originalApproval {
				t.Fatal("repair rebuilt the original Delete decision")
			}
			copy := *effect
			if local.matches(&copy) {
				t.Fatal("a separate Delete borrowed the original effect")
			}
			repaired = true
			return nil
		}
		if original == nil {
			if local.dirtyCut || !slices.Equal(effect.AcceptedIndexes, []uint32{0, 1, 2}) {
				t.Fatalf("clean Delete evidence = %+v", effect.AcceptedIndexes)
			}
			original, originalApproval = effect, local.approval
			return fail
		}
		if !repaired || !local.dirtyCut || !slices.Equal(effect.AcceptedIndexes, []uint32{0, 1}) {
			t.Fatalf("new Delete did not use the applied cut after original repair: repaired=%t dirty=%t accepted=%v",
				repaired, local.dirtyCut, effect.AcceptedIndexes)
		}
		usedAppliedView = true
		return nil
	}
	request := &pb.DeleteVerticesRequest{Keys: []string{overlap, "absent", overlap}}
	if _, err := s.DeleteVertices(ctx, request); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("failed local Delete publication = %v", err)
	}
	pending := s.pendingLocalMutation
	if pending == nil || original == nil || pending.walOp != original || pending.vertexApproval != originalApproval {
		t.Fatal("definite append failure did not keep the original Delete envelope")
	}
	if _, live := rt.graph.GetVertex(overlap); live {
		t.Fatal("definite append failure discarded the already-applied Delete")
	}
	request.Keys[0] = "changed after return"
	if got := original.Mutation.GetOp().GetDeleteVertices().GetKeys(); !slices.Equal(got, []string{overlap, "absent", overlap}) {
		t.Fatalf("pending Delete retained caller-owned keys: %q", got)
	}
	origin, peer := rt.clock.NodeID(), hlc.NodeID{7}
	remote := &pb.Mutation{
		Origin: peer[:], Seq: 1, Hlc: newHLC(pending.mutation.GetHlc().GetWallNs()+1, peer),
		Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertices{PutVertices: &pb.PutVerticesRequest{
			Vertices: []*pb.Vertex{vertex(overlap, "newer peer"), vertex(pendingOnly, "peer pending only")},
		}}},
	}
	if err := s.ApplyMutation(ctx, remote); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("failed peer publication = %v", err)
	}
	deleted, err := s.DeleteVertices(ctx, &pb.DeleteVerticesRequest{Keys: []string{pendingOnly, pendingOnly}})
	if err != nil || deleted.GetDeleted() != 1 || !slices.Equal(deleted.GetExisted(), []bool{true, false}) || !usedAppliedView {
		t.Fatalf("Delete on applied cut = %v, %v, usedAppliedView=%t", deleted, err, usedAppliedView)
	}
	if s.pendingLocalMutation != nil || s.LocalSeq(origin) != 3 || s.LocalSeq(peer) != 0 || s.publicationFaultCount != 1 {
		t.Fatal("local repair published the wrong origin or cleared the peer's pending fault")
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		stored, found, err := rows.GetVertex(snap, gen, overlap)
		if err != nil || !found || stored.Value.GetString_() != "newer peer" {
			t.Fatalf("local Delete repair overwrote the newer peer postimage: %+v, %v", stored, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	rt.tarp.stage = stage
	if err := s.ApplyMutation(ctx, remote); err != nil || s.LocalSeq(peer) != 1 || s.publicationFaultCount != 0 {
		t.Fatalf("peer repair = %v, seq=%d faults=%d", err, s.LocalSeq(peer), s.publicationFaultCount)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	_, reopened := newStagedGraphFirstVertexRuntime(t, dir)
	read, err := reopened.GetVertex(ctx, &pb.GetVertexRequest{Key: overlap})
	if err != nil || read.GetVertex().GetString_() != "newer peer" || reopened.LocalSeq(origin) != 3 || reopened.LocalSeq(peer) != 1 {
		t.Fatalf("reopen = %v, %v", read, err)
	}
	if _, err := reopened.GetVertex(ctx, &pb.GetVertexRequest{Key: pendingOnly}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("reopen resurrected the peer Vertex after a newer local Delete: %v", err)
	}
}

func TestGraphFirstVertexDeleteStillAllowsIncompleteSearch(t *testing.T) {
	ctx := t.Context()
	rt, s := newStagedGraphFirstVertexRuntime(t, t.TempDir())
	s.WithTombstoneTTL(time.Hour)
	rt.graph.EnableSearchIndex(func(_ string, v *pb.Vertex) search.Document { return search.Text(v.GetString_()) }, strings.Compare)
	const key = "item"
	if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: "value"}}}); err != nil {
		t.Fatal(err)
	}
	rt.graph.BeginSearchIndexRecovery()
	deleted, err := s.DeleteVertices(ctx, &pb.DeleteVerticesRequest{Keys: []string{key, key, "absent"}})
	if err != nil || deleted.GetDeleted() != 1 || !slices.Equal(deleted.GetExisted(), []bool{true, false, false}) {
		t.Fatalf("Delete with incomplete Search = %v, %v", deleted, err)
	}
	if _, err := s.GetVertex(ctx, &pb.GetVertexRequest{Key: key}); connect.CodeOf(err) != connect.CodeNotFound || s.LocalSeq(rt.clock.NodeID()) != 2 {
		t.Fatalf("Delete with incomplete Search did not publish: %v", err)
	}
}

func TestDirtyPeerVertexDeleteDoesNotPublishRejectedSlot(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	rt, executor := newStagedGraphFirstVertexRuntime(t, dir)
	executor.WithTombstoneTTL(time.Hour)
	const victim, pendingKey = "committed-victim", "unpublished-vertex"
	if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: victim}}); err != nil {
		t.Fatal(err)
	}

	owner, deleter := hlc.NodeID{0x45}, hlc.NodeID{0x46}
	stamp := rt.clock.Now().WallNs
	put := &pb.Mutation{Origin: owner[:], Seq: 1, Hlc: newHLC(stamp+2, owner), Op: &pb.MutationOp{
		Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{
			Key: pendingKey, Value: &pb.Vertex_String_{String_: "not yet committed"},
		}}},
	}}
	original := rt.tarp.stage
	rejection := errors.New("reject newer peer Vertex Put")
	rt.tarp.stage = func(context.Context, uint64, *tarp.Snapshot, graphstore.Writer, graphcache.StorageKeys[string], graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		return &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: rejection}
	}
	putErr := executor.ApplyMutation(ctx, put)
	rt.tarp.stage = original
	if !errors.Is(putErr, rejection) || executor.LocalSeq(owner) != 0 {
		t.Fatalf("peer Put = %v, seq %d", putErr, executor.LocalSeq(owner))
	}

	request := &pb.DeleteVerticesRequest{Keys: []string{victim, pendingKey, victim}}
	deadline := time.Unix(0, stamp+1).Add(time.Minute)
	del := &pb.Mutation{Origin: deleter[:], Seq: 1, Hlc: newHLC(stamp+1, deleter), TombstoneExpiration: timestamppb.New(deadline),
		Op: &pb.MutationOp{Op: &pb.MutationOp_DeleteVertices{DeleteVertices: request}}}
	if err := executor.ApplyMutation(ctx, del); err != nil || executor.LocalSeq(deleter) != 1 || executor.LocalSeq(owner) != 0 {
		t.Fatalf("peer Delete = %v, origins %d/%d", err, executor.LocalSeq(deleter), executor.LocalSeq(owner))
	}
	if _, exists := rt.graph.GetVertex(pendingKey); !exists {
		t.Fatal("rejected Delete slot changed the applied view")
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	rt, executor = newStagedGraphFirstVertexRuntime(t, dir)
	if executor.LocalSeq(owner) != 0 || executor.LocalSeq(deleter) != 1 {
		t.Fatalf("reopened origin positions %d/%d", executor.LocalSeq(owner), executor.LocalSeq(deleter))
	}
	for _, key := range request.Keys[:2] {
		if v, err := executor.GetVertex(ctx, &pb.GetVertexRequest{Key: key}); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("reopened Vertex %q was unexpectedly present: %v, %v", key, v, err)
		}
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		victimFloor := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: victim}
		floor, found, err := rows.GetFloor(snap, gen, victimFloor)
		if err != nil || !found || floor.HLC != hlcFromProto(del.Hlc) || !floor.Expiration.Equal(deadline) {
			t.Fatalf("accepted Delete floor = %+v, %t, %v", floor, found, err)
		}
		victimFloor.Key = pendingKey
		if _, found, err := rows.GetFloor(snap, gen, victimFloor); err != nil || found {
			t.Fatalf("rejected Delete slot left a durable floor: %t, %v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := executor.ApplyMutation(ctx, put); err != nil || executor.LocalSeq(owner) != 1 {
		t.Fatalf("peer Put replay = %v, seq %d", err, executor.LocalSeq(owner))
	}
	got, err := executor.GetVertex(ctx, &pb.GetVertexRequest{Key: pendingKey})
	if err != nil || got.GetVertex().GetString_() != "not yet committed" {
		t.Fatalf("peer Put replay payload = %v, %v", got, err)
	}
}
