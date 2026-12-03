package dataruntime

import (
	"encoding/hex"
	"testing"

	"connectrpc.com/connect"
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
