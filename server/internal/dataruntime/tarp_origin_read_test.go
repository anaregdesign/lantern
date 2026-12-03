package dataruntime

import (
	"encoding/hex"
	"errors"
	"maps"
	"testing"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/tarp"
)

func TestTarpPublishedOriginsKeepTheirPinnedFrontier(t *testing.T) {
	rt, s := openTarpTestRuntime(t, t.TempDir(), 16)
	ctx := t.Context()
	put := func(key string) {
		t.Helper()
		if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: key}}); err != nil {
			t.Fatal(err)
		}
	}
	put("before")
	s.replicationCutMu.RLock()
	cut, err := s.pinPublishedOrigins(ctx)
	s.replicationCutMu.RUnlock()
	if err != nil {
		t.Fatal(err)
	}
	defer cut.close()
	put("after")
	var older []OriginState
	if err := cut.visit(ctx, func(row OriginState) error { older = append(older, row); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(older) != 1 || older[0].Origin != rt.NodeID() || older[0].LastSeq != 1 {
		t.Fatalf("pinned origin result = %+v", older)
	}
	status, err := rt.Replication().PeerStatus(ctx, &pb.PeerStatusRequest{})
	if err != nil || len(status.GetOrigins()) != 1 || status.GetOrigins()[0].GetLastSeq() != 2 {
		t.Fatalf("fresh PeerStatus = %v, %v", status, err)
	}
	id := rt.NodeID()
	if cursor, err := s.SubscribeResumeCursor(); err != nil || cursor[hex.EncodeToString(id[:])] != 3 {
		t.Fatalf("fresh resume cursor = %v, %v", cursor, err)
	}
}

func TestTarpPublishedOriginsRejectUnprovedCut(t *testing.T) {
	for _, scenario := range []string{"missing origin", "corrupt origin", "different relay"} {
		t.Run(scenario, func(t *testing.T) {
			rt, s := openTarpTestRuntime(t, t.TempDir(), 16)
			ctx := t.Context()
			if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "kept"}}); err != nil {
				t.Fatal(err)
			}
			if err := rt.tarp.db.Update(func(gen uint64, snap *tarp.Snapshot, b *tarp.WriteBatch) error {
				key := tarpOriginKey(gen, rt.NodeID())
				switch scenario {
				case "missing origin":
					b.Delete(key)
				case "corrupt origin":
					b.Put(key, []byte{0})
				case "different relay":
					manifest, err := rt.tarp.readCut(snap, gen)
					if err != nil {
						return err
					}
					manifest.last++
					b.Put(tarpServiceKey(gen, tarpRelayManifest), manifest.encode(rt.namespaceFormat))
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if status, err := rt.Replication().PeerStatus(ctx, &pb.PeerStatusRequest{}); status != nil || connect.CodeOf(err) != connect.CodeDataLoss {
				t.Fatalf("unproved PeerStatus = %v, %v", status, err)
			}
			if cursor, err := s.SubscribeResumeCursor(); cursor != nil || connect.CodeOf(err) != connect.CodeDataLoss {
				t.Fatalf("unproved resume cursor = %v, %v", cursor, err)
			}
			if seq, err := s.CommittedOriginSequence(ctx, rt.NodeID()); seq != 0 || connect.CodeOf(err) != connect.CodeDataLoss {
				t.Fatalf("unproved committed origin = %d, %v", seq, err)
			}
			if finish, err := s.BeginSnapshotInstall(); finish != nil || connect.CodeOf(err) != connect.CodeDataLoss {
				t.Fatalf("Snapshot admitted an unproved Origin cut: %v, %v", finish != nil, err)
			}
		})
	}
}

func TestTarpResumeCursorKeepsPublishedCutDuringFault(t *testing.T) {
	rt, s := openTarpTestRuntime(t, t.TempDir(), 16)
	ctx := t.Context()
	id := rt.NodeID()
	if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "kept"}}); err != nil {
		t.Fatal(err)
	}
	finish, err := s.BeginSnapshotInstall()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { finish(false) })
	if rt.tarp.snapshotOrigins.prior.view == nil {
		t.Fatal("native Snapshot retained no published Origin cut")
	}
	// Inject a durable postimage whose visibility step has not run. A
	// recovering consumer must keep using the process's published frontier.
	stamp := rt.clock.Now()
	if err := rt.tarp.db.Update(func(gen uint64, snap *tarp.Snapshot, b *tarp.WriteBatch) error {
		manifest, err := rt.tarp.readCut(snap, gen)
		if err != nil {
			return err
		}
		manifest.last++
		b.Put(tarpOriginKey(gen, id), encodeTarpOrigin(2, stamp))
		b.Put(tarpServiceKey(gen, tarpRelayManifest), manifest.encode(rt.namespaceFormat))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Simulate a failure before marker release after a tentative mirror
	// postimage was installed. The prior cut is still the published owner.
	s.replicationCutMu.Lock()
	advanced := s.origins.Record(id, 2, stamp)
	s.replicationCutMu.Unlock()
	if !advanced {
		t.Fatal("could not construct a partially published Origin")
	}
	if cursor, err := s.SubscribeResumeCursor(); err != nil || len(cursor) != 1 || cursor[hex.EncodeToString(id[:])] != 2 {
		t.Fatalf("faulted recovery cursor = %v, %v", cursor, err)
	}
	if seq, err := s.CommittedOriginSequence(ctx, id); err != nil || seq != 1 {
		t.Fatalf("faulted point read = %d, %v", seq, err)
	}
	if status, err := rt.Replication().PeerStatus(ctx, &pb.PeerStatusRequest{}); status != nil || connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("faulted PeerStatus = %v, %v", status, err)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	if !rt.tarp.snapshotOrigins.closed || rt.tarp.snapshotOrigins.prior.view != nil {
		t.Fatal("shutdown retained the Snapshot Origin pin")
	}
}

func TestTarpResumeCursorUsesCurrentCutForCoveredGraphWALFaults(t *testing.T) {
	ctx := t.Context()
	rt, s := newStagedGraphFirstVertexRuntime(t, t.TempDir())
	peer, firstWrite, unrelated := hlc.NodeID{0xa1}, hlc.NodeID{0xa2}, hlc.NodeID{0xa3}
	peerFirst := observationMutation(peer, 1)
	if err := s.ApplyMutation(ctx, peerFirst); err != nil {
		t.Fatal(err)
	}
	refuse := func(origin hlc.NodeID, seq uint64, suffix string, id graphcache.ContribID) *pb.Mutation {
		t.Helper()
		tail, head := "tail-"+suffix, "head-"+suffix
		if _, err := s.AddEdge(ctx, &pb.AddEdgeRequest{
			Edge: &pb.Edge{Tail: tail, Head: head, Weight: 3}, ContribId: id[:],
		}); err != nil {
			t.Fatal(err)
		}
		mutation := &pb.Mutation{Origin: origin[:], Seq: seq, Hlc: newHLC(rt.clock.Now().WallNs, origin), Op: &pb.MutationOp{
			NoEndpointCreation: true,
			Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
				Edge: &pb.Edge{Tail: tail, Head: head, Weight: 99}, ContribId: id[:],
			}},
		}}
		rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("test definite WAL refusal")}
		restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Effective: 3}}, rejected)
		err := s.ApplyMutation(ctx, mutation)
		restore()
		if !errors.Is(err, rejected) {
			t.Fatalf("peer Add = %v, want definite WAL rejection", err)
		}
		return mutation
	}
	peerRetry := refuse(peer, 2, "present", graphcache.ContribID{0xb1})
	firstRetry := refuse(firstWrite, 1, "absent", graphcache.ContribID{0xb2})
	for _, seq := range []uint64{1, 3, 2, 5} {
		next := observationMutation(unrelated, seq)
		next.GetOp().GetPutVertex().GetVertex().Key = "unrelated"
		if err := s.ApplyMutation(ctx, next); err != nil {
			t.Fatal(err)
		}
	}
	local := rt.NodeID()
	want := map[string]uint64{
		hex.EncodeToString(local[:]):     3,
		hex.EncodeToString(peer[:]):      2,
		hex.EncodeToString(unrelated[:]): 4,
	}
	check := func() {
		t.Helper()
		if cursor, err := s.SubscribeResumeCursor(); err != nil || !maps.Equal(cursor, want) {
			t.Fatalf("resume cursor = %v, %v, want %v", cursor, err, want)
		}
	}
	check()
	if rt.tarp.snapshotOrigins.prior.view != nil {
		t.Fatal("graph-first recovery retained a historical pin")
	}

	// A held proof owns this row. The healthy rows in this same cursor
	// still need exact agreement with the acknowledged current frontier.
	prior := originRow{seq: 1, hlc: hlcFromProto(peerFirst.GetHlc())}
	s.replicationCutMu.Lock()
	s.origins.mu.Lock()
	s.origins.m[peer] = originRow{seq: 2, hlc: hlcFromProto(peerRetry.GetHlc())}
	s.origins.mu.Unlock()
	s.replicationCutMu.Unlock()
	check()
	s.replicationCutMu.Lock()
	s.origins.mu.Lock()
	s.origins.m[peer] = prior
	s.origins.mu.Unlock()
	s.replicationCutMu.Unlock()

	write := func(change func(uint64, *tarp.WriteBatch)) {
		t.Helper()
		if err := rt.tarp.db.Update(func(gen uint64, _ *tarp.Snapshot, batch *tarp.WriteBatch) error {
			change(gen, batch)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	expectCorrupt := func() {
		t.Helper()
		if cursor, err := s.SubscribeResumeCursor(); cursor != nil || connect.CodeOf(err) != connect.CodeDataLoss {
			t.Fatalf("unproved resume cursor = %v, %v", cursor, err)
		}
	}
	write(func(gen uint64, batch *tarp.WriteBatch) {
		batch.Delete(tarpOriginKey(gen, peer))
		batch.Put(tarpOriginKey(gen, firstWrite), encodeTarpOrigin(1, hlcFromProto(firstRetry.GetHlc())))
	})
	expectCorrupt()
	write(func(gen uint64, batch *tarp.WriteBatch) {
		batch.Delete(tarpOriginKey(gen, firstWrite))
		batch.Put(tarpOriginKey(gen, peer), encodeTarpOrigin(prior.seq, prior.hlc))
	})
	other, _ := s.origins.rowAndCount(unrelated)
	write(func(gen uint64, batch *tarp.WriteBatch) {
		altered := other.hlc
		altered.Logical++
		batch.Put(tarpOriginKey(gen, unrelated), encodeTarpOrigin(other.seq, altered))
	})
	expectCorrupt()

	// An unaccounted fault retains the existing ambiguity fallback.
	unknown := new(pendingMutation)
	s.replicationCutMu.Lock()
	s.markPublicationFault(unknown)
	s.replicationCutMu.Unlock()
	check()
	s.replicationCutMu.Lock()
	s.clearPublicationFault(unknown)
	s.replicationCutMu.Unlock()
	write(func(gen uint64, batch *tarp.WriteBatch) {
		batch.Put(tarpOriginKey(gen, unrelated), encodeTarpOrigin(other.seq, other.hlc))
	})
	for _, retry := range []*pb.Mutation{peerRetry, firstRetry} {
		if err := s.ApplyMutation(ctx, retry); err != nil {
			t.Fatal(err)
		}
	}
	want[hex.EncodeToString(peer[:])] = 3
	want[hex.EncodeToString(firstWrite[:])] = 2
	check()
}

func TestTarpResumeCursorCoversTheLocalPendingWAL(t *testing.T) {
	ctx := t.Context()
	rt, s := newStagedGraphFirstVertexRuntime(t, t.TempDir())
	add := func(weight float32, id graphcache.ContribID) error {
		_, err := s.AddEdge(ctx, &pb.AddEdgeRequest{
			Edge: &pb.Edge{Tail: "tail", Head: "head", Weight: weight}, ContribId: id[:],
		})
		return err
	}
	if err := add(3, graphcache.ContribID{0xb1}); err != nil {
		t.Fatal(err)
	}
	rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("test definite WAL refusal")}
	restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Effective: 5, Accepted: true}}, rejected)
	err := add(2, graphcache.ContribID{0xb2})
	restore()
	if !errors.Is(err, rejected) {
		t.Fatalf("local Add = %v, want definite WAL rejection", err)
	}
	id := rt.NodeID()
	key := hex.EncodeToString(id[:])
	if cursor, err := s.SubscribeResumeCursor(); err != nil || len(cursor) != 1 || cursor[key] != 2 {
		t.Fatalf("pending local resume cursor = %v, %v", cursor, err)
	}
	prior, _ := s.origins.rowAndCount(id)
	write := func(stamp hlc.Timestamp) {
		t.Helper()
		if err := rt.tarp.db.Update(func(gen uint64, _ *tarp.Snapshot, batch *tarp.WriteBatch) error {
			batch.Put(tarpOriginKey(gen, id), encodeTarpOrigin(prior.seq, stamp))
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	altered := prior.hlc
	altered.Logical++
	write(altered)
	if cursor, err := s.SubscribeResumeCursor(); cursor != nil || connect.CodeOf(err) != connect.CodeDataLoss {
		t.Fatalf("unproved local resume cursor = %v, %v", cursor, err)
	}
	write(prior.hlc)
	if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "after repair"}}); err != nil {
		t.Fatal(err)
	}
	if cursor, err := s.SubscribeResumeCursor(); err != nil || len(cursor) != 1 || cursor[key] != 4 {
		t.Fatalf("repaired local resume cursor = %v, %v", cursor, err)
	}
}
