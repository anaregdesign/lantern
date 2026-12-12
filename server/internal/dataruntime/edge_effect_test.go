package dataruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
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
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/core/search"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestReceiptStoredEdgePutStagesOrderedBatch(t *testing.T) {
	ctx := t.Context()
	cfg := durableRuntimeTestConfig(t.TempDir())
	cfg.DefaultTTL = 0
	cfg.NamespaceFormat = keyspace.Version
	cfg.ConfigureGraph = func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
		graph.RetainDanglingEdgeHistory()
		graphcache.EnableStorageKeyPrefixIndex(graph)
		return nil
	}
	seed, initial := openTarpReceiptTestRuntime(t, cfg.Path, cfg, true)
	put := &pb.PutVerticesRequest{
		Vertices:       []*pb.Vertex{{Key: "tail"}, {Key: "head"}, {Key: "other"}},
		ReceiptContext: publicReceiptContext(t, seed, 0x72, 3),
	}
	original, err := initial.Public().PutVertices(ctx, put)
	if err != nil {
		t.Fatal(err)
	}
	contribution := graphcache.ContribID{0x73}
	if _, err := initial.Public().AddEdge(ctx, &pb.AddEdgeRequest{
		Edge: &pb.Edge{Tail: "tail", Head: "head", Weight: 2}, ContribId: contribution[:],
	}); err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	runtime, svc := openCertifiedReceiptGraph(t, cfg)
	old, err := runtime.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	priorRelay, err := runtime.TarpBackupWitness(old.Snapshot, old.Generation)
	if err != nil {
		t.Fatal(err)
	}
	oldKey := graphstore.EdgeKey[string]{Tail: keyspace.DataPrefix + "tail", Head: keyspace.DataPrefix + "head"}
	assertOld := func(view *graphstore.ReadView) {
		t.Helper()
		source, present, err := rows.GetSource(view.Snapshot, view.Generation, oldKey, graphstore.SourceID{ContribID: contribution})
		if err != nil || !present || source.Weight != 2 {
			t.Fatalf("old Source changed: %+v, %t, %v", source, present, err)
		}
	}
	stage := runtime.tarp.stage
	refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse ordered Receipt Put")}
	called := 0
	runtime.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, writer graphstore.Writer,
		keys graphcache.StorageKeys[string], scope graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		if _, ok := scope.(*graphcache.EdgeResetTransaction[string, *pb.Vertex]); !ok {
			t.Fatalf("ordered Receipt Put writer = %T, want staged transaction", scope)
		}
		if err := stage(ctx, gen, snap, writer, keys, scope); err != nil {
			return err
		}
		called++
		if called == 1 {
			return refusal
		}
		return nil
	}
	t.Cleanup(func() { runtime.tarp.stage = stage })
	initialSeq := svc.LocalSeq(cfg.NodeID)
	request := &pb.PutEdgesRequest{Edges: []*pb.Edge{
		{Tail: "tail", Head: "head", Weight: 4},
		{Tail: "tail", Head: "other", Weight: 8},
		{Tail: "tail", Head: "head", Weight: 9},
		{Tail: "other", Head: "head", Weight: 10, Expiration: timestamppb.New(time.Now().Add(-time.Hour))},
	}}
	if _, err := svc.Public().PutEdges(ctx, request); !errors.Is(err, refusal) || called != 1 || svc.LocalSeq(cfg.NodeID) != initialSeq {
		t.Fatalf("refused ordered Put = %v, writer calls %d, Origin %d", err, called, svc.LocalSeq(cfg.NodeID))
	}
	if runtime.graph.StorageError() != nil || svc.pendingLocalMutation != nil || svc.publicationFaultCount != 0 ||
		runtime.GraphStore().CommittedRevision() != old.Revision {
		t.Fatal("definite refusal installed an unselected local effect")
	}
	assertRelay := func(view *graphstore.ReadView, seq uint64, expected []byte) {
		t.Helper()
		raw, err := view.Snapshot.Get(tarpEntryKey(view.Generation, seq))
		if err != nil || len(raw) <= sha256.Size || !bytes.Equal(raw[sha256.Size:], expected) {
			t.Fatalf("Relay sequence %d changed its original ordered evidence: %v", seq, err)
		}
	}
	if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error { assertOld(view); return nil }); err != nil {
		t.Fatal(err)
	}
	retry, err := svc.Public().PutEdges(ctx, request)
	liveWire := pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE
	if err != nil || called != 2 || svc.LocalSeq(cfg.NodeID) != initialSeq+1 ||
		!slices.Equal(retry.GetOutcomes(), []pb.PutOutcome{liveWire, liveWire, liveWire, pb.PutOutcome_PUT_OUTCOME_EXPIRED}) {
		t.Fatalf("ordered Put retry = %v/%v, writer calls %d, Origin %d", retry, err, called, svc.LocalSeq(cfg.NodeID))
	}
	entries := mustRetainedPayloads(t, runtime.log)
	wantLocal, err := encodeRelayRecord(entries[len(entries)-1].Op, 0)
	if err != nil {
		t.Fatal(err)
	}
	peer := hlc.NodeID{0x75}
	peerPut := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: peer[:], Seq: 1,
		Hlc: newHLC(runtime.clock.Now().WallNs+1, peer), Op: &pb.MutationOp{NoEndpointCreation: true,
			Op: &pb.MutationOp_PutEdges{PutEdges: &pb.PutEdgesRequest{Edges: []*pb.Edge{
				{Tail: oldKey.Tail, Head: oldKey.Head, Weight: 12},
				{Tail: keyspace.DataPrefix + "other", Head: oldKey.Tail, Weight: 13},
				{Tail: oldKey.Tail, Head: oldKey.Head, Weight: 14},
			}}}}}
	barrierOrigin := hlc.NodeID{0x76}
	barrier := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: barrierOrigin[:], Seq: 1,
		Hlc: newHLC(runtime.clock.Now().WallNs+2, barrierOrigin), Op: &pb.MutationOp{NoEndpointCreation: true,
			Op: &pb.MutationOp_ReplicatedPutEdges{ReplicatedPutEdges: &pb.ReplicatedPutEdges{
				Entries: []*pb.ReplicatedPutEdge{{Outcome: &pb.ReplicatedPutEdge_CausalBarrier{
					CausalBarrier: &pb.EdgeCausalBarrier{Tail: oldKey.Tail, Head: oldKey.Head},
				}}},
			}}}}
	if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		assertRelay(view, priorRelay.LocalSeq+1, wantLocal)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	assertOld(old)
	checkEdge := func(owner *Executor, tail, head string, want float32) {
		t.Helper()
		got, err := owner.Public().GetEdge(ctx, &pb.GetEdgeRequest{Tail: tail, Head: head})
		if err != nil || got.GetEdge().GetWeight() != want {
			t.Fatalf("%s to %s = %v, %v, want %g", tail, head, got, err, want)
		}
	}
	checkEdge(svc, "tail", "head", 9)
	checkEdge(svc, "tail", "other", 8)
	if _, err := svc.Public().GetEdge(ctx, &pb.GetEdgeRequest{Tail: "other", Head: "head"}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("born-expired Put left a live Edge: %v", err)
	}
	if err := svc.ApplyMutation(ctx, peerPut); err != nil || requireCommittedOriginSequence(t, svc, peer) != 1 || called != 3 {
		t.Fatalf("original ordered peer Put repair = %v, writer calls %d", err, called)
	}
	checkEdge(svc, "tail", "head", 14)
	checkEdge(svc, "other", "tail", 13)
	if err := svc.ApplyMutation(ctx, barrier); err != nil || requireCommittedOriginSequence(t, svc, barrierOrigin) != 1 || called != 4 {
		t.Fatalf("later barrier after original repairs = %v, writer calls %d", err, called)
	}
	encodeDecision := func(m *pb.Mutation, outcomes ...graphcache.PutOutcome) []byte {
		t.Helper()
		effect, err := newOwnedGraphPutEffectEnvelope(m, outcomes)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := encodeRelayRecord(effect, 0)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	live := graphcache.PutOutcomeAppliedAndLive
	wantPeer := encodeDecision(peerPut, live, live, live)
	wantBarrier := encodeDecision(barrier, graphcache.PutOutcomeExpired)
	checkFinal := func(runtime *ServingRuntime, service *Executor) {
		t.Helper()
		if _, err := service.Public().GetEdge(ctx, &pb.GetEdgeRequest{Tail: "tail", Head: "head"}); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("later barrier retained or resurrected an earlier Edge: %v", err)
		}
		checkEdge(service, "tail", "other", 8)
		checkEdge(service, "other", "tail", 13)
		if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: oldKey.Tail, Head: oldKey.Head})
			if err != nil || !found || floor.HLC != hlcFromProto(barrier.GetHlc()) {
				t.Fatalf("selected later barrier = %+v/%t/%v", floor, found, err)
			}
			assertRelay(view, priorRelay.LocalSeq+1, wantLocal)
			assertRelay(view, priorRelay.LocalSeq+2, wantPeer)
			assertRelay(view, priorRelay.LocalSeq+3, wantBarrier)
			return rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, oldKey)
		}); err != nil {
			t.Fatal(err)
		}
	}
	checkFinal(runtime, svc)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, restarted := openCertifiedReceiptGraph(t, cfg)
	checkFinal(reopened, restarted)
	if result, err := restarted.Public().PutVertices(ctx, put); err != nil || !proto.Equal(result, original) {
		t.Fatalf("original Receipt changed across ordered Edge Puts: %v, %v", result, err)
	}
}

func TestReceiptOrderedEdgePutSettlesFiniteRevival(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		seed, _ := openCertifiedReceiptOrdinaryAddRuntime(t)
		cfg := certifiedReceiptOrdinaryAddConfig(seed.GraphStore().Directory())
		rows, err := diskRows()
		if err != nil {
			t.Fatal(err)
		}
		target, probe := keyspace.DataPrefix+"b", keyspace.DataPrefix+"y"
		elapsed := time.Now().Add(time.Minute)
		probeDeadline := elapsed.Add(time.Hour)
		if err := seed.GraphStore().UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			for _, key := range []string{target, probe} {
				row, present, err := rows.GetVertex(snap, gen, key)
				if err != nil || !present || row.HLC == (hlc.Timestamp{}) {
					t.Fatalf("fixture Vertex %q = %+v/%t/%v", key, row, present, err)
				}
				row.Expiration = elapsed
				if key == probe {
					row.Expiration = probeDeadline
				}
				row.Value.Expiration = timestamppb.New(row.Expiration)
				if err := rows.PutVertex(w, gen, key, row); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := seed.Close(); err != nil {
			t.Fatal(err)
		}
		rt, svc := reopenCertifiedReceiptOrdinaryAddRuntime(t, cfg, 2)
		resident := func(key string) bool {
			return slices.ContainsFunc(rt.graph.SnapshotVertices(), func(slot graphcache.SnapshotVertex[string, *pb.Vertex]) bool {
				return slot.Key == key
			})
		}
		// The untouched connected descriptor identifies the startup policy.
		wantResident := resident(probe)
		if resident(target) != wantResident || !rt.graph.UsesSettledUnprojectedEdgeHeaders() {
			t.Fatal("startup did not install a consistent certified Receipt profile")
		}
		old, err := rt.GraphStore().Read()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = old.Close() })
		priorRelay, err := rt.TarpBackupWitness(old.Snapshot, old.Generation)
		if err != nil {
			t.Fatal(err)
		}
		prior, found, err := rows.GetVertexHeader(ctx, old.Snapshot, old.Generation, target)
		if err != nil || !found || !prior.Metadata.Expiration.Equal(elapsed) {
			t.Fatalf("old endpoint header = %+v/%t/%v", prior, found, err)
		}
		time.Sleep(time.Until(elapsed))
		if _, err := svc.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: "b"}); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("elapsed endpoint still live: %v", err)
		}
		vertexDeadline := elapsed.Add(20 * time.Minute)
		edgeDeadline := vertexDeadline.Add(time.Minute)
		request := &pb.PutEdgesRequest{Edges: []*pb.Edge{
			{Tail: "a", Head: "b", Weight: 4, Expiration: timestamppb.New(vertexDeadline)},
			{Tail: "a", Head: "b", Weight: 9, Expiration: timestamppb.New(edgeDeadline)},
		}}
		stage := rt.tarp.stage
		t.Cleanup(func() { rt.tarp.stage = stage })
		refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse ordered endpoint revival")}
		calls := 0
		rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, w graphstore.Writer,
			keys graphcache.StorageKeys[string], owner graphcache.StorageRowWriter[string, *pb.Vertex],
		) error {
			if _, ok := owner.(*graphcache.EdgeResetTransaction[string, *pb.Vertex]); !ok {
				t.Fatalf("implicit endpoint revival writer = %T, want staged transaction", owner)
			}
			if err := stage(ctx, gen, snap, w, keys, owner); err != nil {
				return err
			}
			calls++
			if calls == 1 {
				return refusal
			}
			return nil
		}
		seq := svc.LocalSeq(rt.NodeID())
		descriptorBefore := resident(target)
		if _, err := svc.Public().PutEdges(ctx, request); !errors.Is(err, refusal) || calls != 1 || svc.LocalSeq(rt.NodeID()) != seq ||
			resident(target) != descriptorBefore || rt.GraphStore().CommittedRevision() != old.Revision || svc.pendingLocalMutation != nil {
			t.Fatalf("refused implicit revival = %v, writer calls=%d, descriptor=%t", err, calls, resident(target))
		}
		if _, err := svc.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: "b"}); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("refused revival changed the endpoint: %v", err)
		}
		peer := hlc.NodeID{0x78}
		contribution := graphcache.ContribID{0x79}
		disjoint := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: peer[:], Seq: 1,
			Hlc: newHLC(rt.clock.Now().WallNs+1, peer), Op: &pb.MutationOp{NoEndpointCreation: true,
				Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
					Edge: &pb.Edge{Tail: target, Head: keyspace.DataPrefix + "x", Weight: 11}, ContribId: contribution[:],
				}}}}
		if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			header, found, err := rows.GetVertexHeader(ctx, view.Snapshot, view.Generation, target)
			if err != nil || !found || header != prior {
				t.Fatalf("definite refusal changed the selected endpoint: %+v/%t/%v", header, found, err)
			}
			return rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, graphstore.EdgeKey[string]{Tail: target, Head: keyspace.DataPrefix + "x"})
		}); err != nil {
			t.Fatal(err)
		}
		retry, err := svc.Public().PutEdges(ctx, request)
		live := pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE
		if err != nil || calls != 2 || svc.LocalSeq(rt.NodeID()) != seq+1 || resident(target) != wantResident || resident(probe) != wantResident ||
			!slices.Equal(retry.GetOutcomes(), []pb.PutOutcome{live, live}) {
			t.Fatalf("ordered revival retry = %v/%v, writer calls=%d, descriptor=%t want=%t", retry, err, calls, resident(target), wantResident)
		}
		entries := mustRetainedPayloads(t, rt.log)
		wantRelay, err := encodeRelayRecord(entries[len(entries)-1].Op, 0)
		if err != nil {
			t.Fatal(err)
		}
		rt.tarp.stage = stage
		if err := svc.ApplyMutation(ctx, disjoint); err != nil || requireCommittedOriginSequence(t, svc, peer) != 1 {
			t.Fatalf("protected disjoint Add did not follow the selected endpoint revival: %v", err)
		}
		if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			raw, err := view.Snapshot.Get(tarpEntryKey(view.Generation, priorRelay.LocalSeq+1))
			if err != nil || len(raw) <= sha256.Size || !bytes.Equal(raw[sha256.Size:], wantRelay) {
				t.Fatalf("retry selected a different revival Relay record: %v", err)
			}
			vertex, present, err := rows.GetVertexHeader(ctx, view.Snapshot, view.Generation, target)
			if err != nil || !present || vertex.Metadata.HLC != prior.Metadata.HLC || !vertex.Metadata.Expiration.Equal(vertexDeadline) {
				t.Fatalf("revived endpoint header = %+v/%t/%v", vertex, present, err)
			}
			return view.Rows().VerifyGraphMetadata(ctx)
		}); err != nil {
			t.Fatal(err)
		}
		if previous, present, err := rows.GetVertexHeader(ctx, old.Snapshot, old.Generation, target); err != nil || !present || previous != prior {
			t.Fatalf("old pin acquired the revival: %+v/%t/%v", previous, present, err)
		}
		if edge, err := svc.Public().GetEdge(ctx, &pb.GetEdgeRequest{Tail: "a", Head: "b"}); err != nil || edge.GetEdge().GetWeight() != 9 ||
			!edge.GetEdge().GetExpiration().AsTime().Equal(edgeDeadline) {
			t.Fatalf("ordered selected Edge = %v/%v", edge, err)
		}
		if edge, err := svc.Public().GetEdge(ctx, &pb.GetEdgeRequest{Tail: "b", Head: "x"}); err != nil || edge.GetEdge().GetWeight() != 11 {
			t.Fatalf("protected Edge after endpoint revival = %v/%v", edge, err)
		}
	})
}

func TestReceiptRuntimeOwnsExistingEdgeReset(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	cfg := durableRuntimeTestConfig(dir)
	cfg.NamespaceFormat = keyspace.Version
	open := func(fresh bool) (*ServingRuntime, *Executor) {
		t.Helper()
		db, err := graphstore.Open(ctx, dir, cfg.NodeID)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](cfg.DefaultTTL)
		graph.RetainDanglingEdgeHistory()
		graphcache.EnableStorageKeyPrefixIndex(graph)
		stage, err := RestoreReceiptStorage(ctx, graph, db)
		if err != nil {
			t.Fatal(err)
		}
		rt, err := NewTarpReceiptServingRuntime(ctx, graph, db, stage, cfg, fresh)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rt.Close() })
		svc, replication := rt.Executor().WithTombstoneTTL(time.Hour), rt.Replication()
		if err := rt.CertifyInstallation(svc, replication); err != nil {
			t.Fatal(err)
		}
		if err := rt.CertifyReceiptBackup(svc, replication); err != nil {
			t.Fatal(err)
		}
		if err := rt.ActivatePublicReceipts(svc, replication); err != nil {
			t.Fatal(err)
		}
		return rt, svc
	}
	rt, s := open(true)
	endpoint := func(key string) *pb.Vertex {
		return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: "endpoint"}}
	}
	put := &pb.PutVerticesRequest{Vertices: []*pb.Vertex{endpoint("tail"), endpoint("head")},
		ReceiptContext: publicReceiptContext(t, rt, 0x64, 2), IfAbsent: true}
	receipt, err := s.Public().PutVertices(ctx, put)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Public().PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "tail", Head: "head", Weight: 2}}); err != nil {
		t.Fatal(err)
	}
	id := graphcache.ContribID{0x65}
	if _, err := s.Public().AddEdge(ctx, &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: "tail", Head: "head", Weight: 3}, ContribId: id[:]}); err != nil {
		t.Fatal(err)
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
	key := graphstore.EdgeKey[string]{Tail: keyspace.DataPrefix + "tail", Head: keyspace.DataPrefix + "head"}
	assertRows := func(view *graphstore.ReadView, weight float32, hasAdd bool) {
		t.Helper()
		source, found, err := rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{})
		if err != nil || !found || source.Weight != weight {
			t.Fatalf("reset Source = %+v/%t/%v, want %v", source, found, err, weight)
		}
		if _, found, err := rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{ContribID: id}); err != nil || found != hasAdd {
			t.Fatalf("original Add = %t/%v, want %t", found, err, hasAdd)
		}
	}
	stage := rt.tarp.stage
	t.Cleanup(func() { rt.tarp.stage = stage })
	var saved *graphcache.StoredEdgeResetOwner[string, *pb.Vertex]
	called := 0
	refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse Receipt runtime Reset")}
	rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, w graphstore.Writer,
		keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		if called == 0 {
			if _, ok := writer.(*graphcache.EdgeResetTransaction[string, *pb.Vertex]); !ok {
				t.Fatalf("first Receipt Edge Reset writer = %T, want staged Reset", writer)
			}
		} else {
			owners, ok := writer.(graphcache.StoredEdgeResetBatch[string, *pb.Vertex])
			if !ok || len(owners) != 1 || owners[0] != saved {
				t.Fatalf("local repair replaced the original Reset owner: %T", writer)
			}
		}
		if err := stage(ctx, gen, snap, w, keys, writer); err != nil {
			return err
		}
		called++
		if called == 1 {
			return refusal
		}
		return nil
	}
	sequence := s.LocalSeq(cfg.NodeID)
	reset := &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "tail", Head: "head", Weight: 7}}
	if _, err := s.Public().PutEdge(ctx, reset); !errors.Is(err, refusal) || called != 1 || s.LocalSeq(cfg.NodeID) != sequence {
		t.Fatalf("definite refusal = %v, writer calls %d, Origin %d", err, called, s.LocalSeq(cfg.NodeID))
	}
	if s.pendingLocalMutation == nil || rt.graph.StorageError() != nil {
		t.Fatalf("local Reset repair state = %v, fault %v", s.pendingLocalMutation, rt.graph.StorageError())
	}
	originalReset, ok := s.pendingLocalMutation.walOp.(*graphPutEffectEnvelope)
	if !ok || len(originalReset.ownedReset) != 1 {
		t.Fatal("local repair did not retain its exact Reset scope")
	}
	saved = originalReset.ownedReset[0]
	if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error { assertRows(view, 2, true); return nil }); err != nil {
		t.Fatal(err)
	}
	stamp := rt.clock.Now().WallNs
	peerAdd := func(node byte, edge graphstore.EdgeKey[string]) (*pb.Mutation, hlc.NodeID) {
		origin, id := hlc.NodeID{node}, graphcache.ContribID{node}
		return &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: origin[:], Seq: 1,
			Hlc: newHLC(stamp+int64(node), origin), Op: &pb.MutationOp{
				NoEndpointCreation: true,
				Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
					Edge: &pb.Edge{Tail: edge.Tail, Head: edge.Head, Weight: 4}, ContribId: id[:],
				}},
			}}, origin
	}
	blocked, blockedOrigin := peerAdd(0x67, key)
	if err := s.ApplyMutation(ctx, blocked); connect.CodeOf(err) != connect.CodeUnavailable || requireCommittedOriginSequence(t, s, blockedOrigin) != 0 {
		t.Fatalf("overlapping peer Add crossed the pending Receipt Reset: %v, Origin %d", err, requireCommittedOriginSequence(t, s, blockedOrigin))
	}
	if queued := s.pendingMutations[blockedOrigin][1]; queued == nil || queued.applied || rt.graph.StorageError() != nil {
		t.Fatalf("overlapping peer Add left state: %+v, fault %v", queued, rt.graph.StorageError())
	}
	resetStage := rt.tarp.stage
	rt.tarp.stage = stage
	disjoint, disjointOrigin := peerAdd(0x68, graphstore.EdgeKey[string]{Tail: key.Head, Head: key.Tail})
	err = s.ApplyMutation(ctx, disjoint)
	rt.tarp.stage = resetStage
	if err != nil || requireCommittedOriginSequence(t, s, disjointOrigin) != 1 || s.LocalSeq(cfg.NodeID) != sequence {
		t.Fatalf("disjoint protected Add = %v, remote Origin %d, local Origin %d", err, requireCommittedOriginSequence(t, s, disjointOrigin), s.LocalSeq(cfg.NodeID))
	}
	repair := func() error {
		gate := s.lockPublicationGate("test_repair", false)
		defer gate.Unlock()
		return s.prepareLocalMutationLocked()
	}
	if err := repair(); err != nil || called != 2 || s.pendingLocalMutation != nil || s.LocalSeq(cfg.NodeID) != sequence+1 {
		t.Fatalf("exact local repair = %v, writer calls %d, Origin %d", err, called, s.LocalSeq(cfg.NodeID))
	}
	rt.tarp.stage = stage
	assertRows(old, 2, true)
	if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error { assertRows(view, 7, false); return nil }); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	reopenedRuntime, reopened := open(false)
	if result, err := reopened.Public().PutVertices(ctx, put); err != nil || !proto.Equal(result, receipt) || reopened.LocalSeq(cfg.NodeID) != sequence+1 {
		t.Fatalf("original receipt after Reset recovery = %v/%v, Origin %d", result, err, reopened.LocalSeq(cfg.NodeID))
	}
	if edge, err := reopened.Public().GetEdge(ctx, &pb.GetEdgeRequest{Tail: "tail", Head: "head"}); err != nil || edge.GetEdge().GetWeight() != 7 {
		t.Fatalf("recovered Edge = %v/%v", edge, err)
	}
	peer := hlc.NodeID{0x66}
	var peerOwner *graphcache.StoredEdgeResetOwner[string, *pb.Vertex]
	peerCalls := 0
	peerStage := reopenedRuntime.tarp.stage
	reopenedRuntime.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, w graphstore.Writer,
		keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		if peerCalls == 0 {
			if _, ok := writer.(*graphcache.EdgeResetTransaction[string, *pb.Vertex]); !ok {
				t.Fatalf("first peer Receipt Edge Reset writer = %T, want staged Reset", writer)
			}
		} else {
			owners, ok := writer.(graphcache.StoredEdgeResetBatch[string, *pb.Vertex])
			if !ok || len(owners) != 1 || owners[0] != peerOwner {
				t.Fatalf("peer repair replaced the original Reset owner: %T", writer)
			}
		}
		if err := peerStage(ctx, gen, snap, w, keys, writer); err != nil {
			return err
		}
		peerCalls++
		if peerCalls == 1 {
			return refusal
		}
		return nil
	}
	remote := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: peer[:], Seq: 1,
		Hlc: newHLC(reopened.clock.Now().WallNs+1, peer), Op: &pb.MutationOp{
			NoEndpointCreation: true,
			Op:                 &pb.MutationOp_PutEdge{PutEdge: &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: 11}}},
		}}
	if err := reopened.ApplyMutation(ctx, remote); !errors.Is(err, refusal) || peerCalls != 1 || requireCommittedOriginSequence(t, reopened, peer) != 0 {
		t.Fatalf("refused peer Reset = %v, writer calls %d, peer Origin %d", err, peerCalls, requireCommittedOriginSequence(t, reopened, peer))
	}
	peerPending := reopened.pendingMutations[peer][1]
	if peerPending == nil {
		t.Fatal("peer repair lost its original mutation")
	}
	peerReset, ok := peerPending.walOp.(*graphPutEffectEnvelope)
	if !ok || len(peerReset.ownedReset) != 1 {
		t.Fatal("peer repair did not retain its exact Reset scope")
	}
	peerOwner = peerReset.ownedReset[0]
	err = reopened.ApplyMutation(ctx, remote)
	reopenedRuntime.tarp.stage = peerStage
	if err != nil || peerCalls != 2 || requireCommittedOriginSequence(t, reopened, peer) != 1 || reopened.LocalSeq(cfg.NodeID) != sequence+1 {
		t.Fatalf("Receipt peer Reset = %v, peer Origin %d, local Origin %d", err, requireCommittedOriginSequence(t, reopened, peer), reopened.LocalSeq(cfg.NodeID))
	}
	if err := reopenedRuntime.GraphStore().WithReadView(func(view *graphstore.ReadView) error { assertRows(view, 11, false); return nil }); err != nil {
		t.Fatal(err)
	}
	if reopenedRuntime.graph.UsesSettledUnprojectedEdgeHeaders() || reopenedRuntime.graph.ResidentEdgeCount() != 2 {
		t.Fatal("fixture did not retain both Receipt Edge buckets in its projected graph")
	}
	terminalCalls := 0
	reopenedRuntime.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, w graphstore.Writer,
		keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		stage, ok := writer.(*graphcache.EdgeResetTransaction[string, *pb.Vertex])
		if !ok || !slices.Equal(stage.Result(), []graphcache.PutOutcome{graphcache.PutOutcomeExpired}) {
			t.Fatalf("born-expired Receipt Edge Put writer = %T, want staged terminal Reset", writer)
		}
		terminalCalls++
		return peerStage(ctx, gen, snap, w, keys, writer)
	}
	expired := timestamppb.New(time.Now().Add(-time.Hour))
	localTerminal, err := reopened.Public().PutEdge(ctx, &pb.PutEdgeRequest{
		Edge: &pb.Edge{Tail: "tail", Head: "head", Weight: 12, Expiration: expired},
	})
	if err != nil || localTerminal.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_EXPIRED || terminalCalls != 1 {
		t.Fatalf("local born-expired Receipt Edge Put = %v/%v, writer calls %d", localTerminal, err, terminalCalls)
	}
	entries := mustRetainedPayloads(t, reopenedRuntime.log)
	localStamp := entries[len(entries)-1].HLC
	reverse := graphstore.EdgeKey[string]{Tail: key.Head, Head: key.Tail}
	peerTerminal := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: peer[:], Seq: 2,
		Hlc: newHLC(reopened.clock.Now().WallNs+1, peer), Op: &pb.MutationOp{
			NoEndpointCreation: true,
			Op: &pb.MutationOp_PutEdge{PutEdge: &pb.PutEdgeRequest{
				Edge: &pb.Edge{Tail: reverse.Tail, Head: reverse.Head, Weight: 13, Expiration: expired},
			}},
		}}
	err = reopened.ApplyMutation(ctx, peerTerminal)
	reopenedRuntime.tarp.stage = peerStage
	if err != nil || terminalCalls != 2 {
		t.Fatalf("peer born-expired Receipt Edge Put = %v, writer calls %d", err, terminalCalls)
	}
	wantStamps := []hlc.Timestamp{localStamp, hlcFromProto(peerTerminal.GetHlc())}
	checkTerminal := func(runtime *ServingRuntime, service *Executor) {
		t.Helper()
		if runtime.graph.EdgeCount() != 0 || requireCommittedOriginSequence(t, service, cfg.NodeID) != sequence+2 ||
			requireCommittedOriginSequence(t, service, peer) != 2 {
			t.Fatal("terminal Receipt Reset selected the wrong graph or Origin frontier")
		}
		if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			for i, edge := range []graphstore.EdgeKey[string]{key, reverse} {
				if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, edge); err != nil {
					return err
				}
				barrier := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: edge.Tail, Head: edge.Head}
				floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, barrier)
				if err != nil || !found || floor.HLC != wantStamps[i] || !floor.Expiration.IsZero() {
					t.Fatalf("terminal Receipt D3 for %v = %+v/%t/%v, want %v", edge, floor, found, err, wantStamps[i])
				}
			}
			return view.Rows().VerifyGraphMetadata(ctx)
		}); err != nil {
			t.Fatal(err)
		}
	}
	checkTerminal(reopenedRuntime, reopened)
	if err := reopenedRuntime.Close(); err != nil {
		t.Fatal(err)
	}
	checkTerminal(open(false))
}

func TestStagedImplicitEdgePutDoesNotRetainInvalidWALPreimage(t *testing.T) {
	ctx := t.Context()
	runtime, executor := openNamespacedStoredPrefixRuntime(t, t.TempDir())
	oldRevision := runtime.GraphStore().CommittedRevision()
	write := runtime.tarp.stage
	runtime.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
		keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		if _, ok := writer.(*graphcache.EdgeResetTransaction[string, *pb.Vertex]); !ok {
			t.Fatalf("implicit Put writer = %T", writer)
		}
		if err := write(ctx, gen, snap, batch, keys, writer); err != nil {
			return err
		}
		return &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: graphstore.ErrInvalidRow}
	}
	public := executor.Public()
	req := &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "a", Head: "b", Weight: 1}}
	_, err := public.PutEdge(ctx, req)
	runtime.tarp.stage = write
	if !errors.Is(err, graphstore.ErrInvalidRow) || executor.pendingLocalMutation != nil || executor.publicationFaultCount != 0 ||
		executor.LocalSeq(runtime.NodeID()) != 0 || runtime.GraphStore().CommittedRevision() != oldRevision {
		t.Fatalf("invalid WAL preimage retained an implicit Put: %v", err)
	}
	if _, err := public.GetVertex(ctx, &pb.GetVertexRequest{Key: "a"}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("refused Put installed its endpoint: %v", err)
	}
	if got, err := public.PutEdge(ctx, req); err != nil || got.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		t.Fatalf("clean retry after a definite refusal = %v, %v", got, err)
	}
}

func TestSelectedGraphOnlyPutStagesLiveAndTerminalResets(t *testing.T) {
	for _, tc := range []struct {
		name                                         string
		peer, dirty, newEdges, detached, repairFirst bool
	}{
		{name: "local"},
		{name: "peer", peer: true},
		{name: "local over disjoint Original", dirty: true},
		{name: "peer over disjoint Original", peer: true, dirty: true},
		{name: "local new Edges over disjoint Original", dirty: true, newEdges: true},
		{name: "peer new Edges over disjoint Original", peer: true, dirty: true, newEdges: true},
		{name: "local live endpoint beside detached Reset", dirty: true, newEdges: true, detached: true},
		{name: "local live endpoint repair first", dirty: true, newEdges: true, detached: true, repairFirst: true},
		{name: "peer live endpoint beside detached Reset", peer: true, dirty: true, newEdges: true, detached: true},
		{name: "peer live endpoint repair first", peer: true, dirty: true, newEdges: true, detached: true, repairFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, dir := t.Context(), t.TempDir()
			rt, service := openNamespacedStoredPrefixRuntime(t, dir)
			api := service.Public()
			const tail, live, terminal = "tail", "live", "terminal"
			id := graphcache.ContribID{0x73}
			if !tc.newEdges {
				if _, err := api.PutEdges(ctx, &pb.PutEdgesRequest{Edges: []*pb.Edge{
					{Tail: tail, Head: live, Weight: 2}, {Tail: tail, Head: terminal, Weight: 3},
				}}); err != nil {
					t.Fatal(err)
				}
				if _, err := api.AddEdge(ctx, &pb.AddEdgeRequest{
					Edge: &pb.Edge{Tail: tail, Head: live, Weight: 4}, ContribId: id[:],
				}); err != nil {
					t.Fatal(err)
				}
			}
			heldKey := graphstore.EdgeKey[string]{Tail: keyspace.DataPrefix + "held-tail", Head: keyspace.DataPrefix + "held-head"}
			tailExpiry := timestamppb.New(time.Now().Add(time.Hour))
			if tc.detached {
				if _, err := api.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
					Key: tail, Value: &pb.Vertex_String_{String_: "selected tail"}, Expiration: tailExpiry,
				}}); err != nil {
					t.Fatal(err)
				}
				if _, err := api.PutEdges(ctx, &pb.PutEdgesRequest{Edges: []*pb.Edge{
					{Tail: "held-tail", Head: "held-head", Weight: 4},
					{Tail: tail, Head: "settled-head", Weight: 5},
				}}); err != nil {
					t.Fatal(err)
				}
				for _, slot := range rt.graph.SnapshotVertices() {
					if slot.Key == keyspace.DataPrefix+tail {
						t.Fatalf("setup did not omit the finite connected tail: %+v", slot)
					}
				}
			}
			if !rt.graph.UsesSettledUnprojectedEdgeHeaders() || rt.graph.ResidentEdgeCount() != 0 {
				t.Fatal("fixture did not select durable Edge headers")
			}
			physical := func(head string) graphstore.EdgeKey[string] {
				return graphstore.EdgeKey[string]{Tail: keyspace.DataPrefix + tail, Head: keyspace.DataPrefix + head}
			}
			liveKey, terminalKey := physical(live), physical(terminal)
			barrierKey := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: terminalKey.Tail, Head: terminalKey.Head}
			rows, err := diskRows()
			if err != nil {
				t.Fatal(err)
			}
			old, err := rt.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			assertOld := func(view *graphstore.ReadView) {
				t.Helper()
				if tc.newEdges {
					for _, key := range []graphstore.EdgeKey[string]{liveKey, terminalKey} {
						if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, key); err != nil {
							t.Fatal(err)
						}
						if _, found, err := rows.GetVertex(view.Snapshot, view.Generation, key.Head); err != nil || found {
							t.Fatalf("prior pin acquired implicit endpoint %q: %t/%v", key.Head, found, err)
						}
					}
					if tc.detached {
						if vertex, found, err := rows.GetVertex(view.Snapshot, view.Generation, liveKey.Tail); err != nil || !found ||
							vertex.Value.GetString_() != "selected tail" || !vertex.Expiration.Equal(tailExpiry.AsTime()) {
							t.Fatalf("prior pin changed its live tail: %+v/%t/%v", vertex, found, err)
						}
						if _, found, err := rows.GetEdge(view.Snapshot, view.Generation, heldKey); err != nil || !found {
							t.Fatalf("prior pin lost the detached Reset's predecessor: %t/%v", found, err)
						}
					}
					return
				}
				for key, weight := range map[graphstore.EdgeKey[string]]float32{liveKey: 2, terminalKey: 3} {
					row, found, err := rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{})
					if err != nil || !found || row.Weight != weight {
						t.Fatalf("old reset Source for %v = %+v/%t/%v, want %g", key, row, found, err, weight)
					}
				}
				row, found, err := rows.GetSource(view.Snapshot, view.Generation, liveKey, graphstore.SourceID{ContribID: id})
				if err != nil || !found || row.Weight != 4 {
					t.Fatalf("old additive Source = %+v/%t/%v", row, found, err)
				}
				if _, found, err := rows.GetFloor(view.Snapshot, view.Generation, barrierKey); err != nil || found {
					t.Fatalf("old pin acquired the terminal D3: %t/%v", found, err)
				}
			}
			priorRelay, err := rt.TarpBackupWitness(old.Snapshot, old.Generation)
			if err != nil {
				t.Fatal(err)
			}
			request := &pb.PutEdgesRequest{Edges: []*pb.Edge{
				{Tail: tail, Head: live, Weight: 7},
				{Tail: tail, Head: terminal, Weight: 8, Expiration: timestamppb.New(time.Now().Add(-time.Hour))},
			}}
			origin := rt.NodeID()
			var remote *pb.Mutation
			if tc.peer {
				origin = hlc.NodeID{0x74}
				for i, key := range []graphstore.EdgeKey[string]{liveKey, terminalKey} {
					request.Edges[i].Tail, request.Edges[i].Head = key.Tail, key.Head
				}
				remote = &pb.Mutation{Origin: origin[:], Seq: 1, Hlc: newHLC(rt.clock.Now().WallNs+1, origin), NamespaceFormat: keyspace.Version,
					Op: &pb.MutationOp{NoEndpointCreation: !tc.newEdges, Op: &pb.MutationOp_PutEdges{PutEdges: request}}}
			}
			priorSeq := requireCommittedOriginSequence(t, service, origin)
			write := rt.tarp.stage
			t.Cleanup(func() { rt.tarp.stage = write })
			refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse staged GraphOnly Reset")}
			heldOrigin := hlc.NodeID{0x75}
			var held *pendingMutation
			var original *pb.Mutation
			if tc.dirty {
				original = &pb.Mutation{Origin: heldOrigin[:], Seq: 1, Hlc: newHLC(rt.clock.Now().WallNs+1, heldOrigin), NamespaceFormat: keyspace.Version,
					Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{
						Vertex: &pb.Vertex{Key: keyspace.DataPrefix + "held", Value: &pb.Vertex_String_{String_: "original"}},
					}}}}
				if tc.detached {
					original.Op = &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_ReplicatedPutEdges{ReplicatedPutEdges: &pb.ReplicatedPutEdges{
						Entries: []*pb.ReplicatedPutEdge{{Outcome: &pb.ReplicatedPutEdge_CausalBarrier{CausalBarrier: &pb.EdgeCausalBarrier{Tail: heldKey.Tail, Head: heldKey.Head}}}},
					}}}
				}
				rt.tarp.stage = func(context.Context, uint64, *tarp.Snapshot, graphstore.Writer,
					graphcache.StorageKeys[string], graphcache.StorageRowWriter[string, *pb.Vertex]) error {
					return refusal
				}
				err := retainPeerGraphOriginalForTest(t, service, original)
				rt.tarp.stage = write
				held = service.provedPeerGraphOwner(heldOrigin)
				if !errors.Is(err, refusal) || held == nil || requireCommittedOriginSequence(t, service, heldOrigin) != 0 {
					t.Fatalf("setup did not retain a disjoint, unselected Original: %v", err)
				}
				if tc.detached {
					effect, ok := held.walOp.(*graphPutEffectEnvelope)
					if !ok || len(effect.ownedReset) != 1 || rt.graph.EdgeCount() != 1 {
						t.Fatal("setup did not detach the earlier Reset")
					}
					_, err := api.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "held-tail", Head: "overlap", Weight: 6}})
					if err == nil || rt.GraphStore().CommittedRevision() != old.Revision || service.provedPeerGraphOwner(heldOrigin) != held {
						t.Fatalf("overlapping Put crossed the detached Reset's scope: %v", err)
					}
				}
			}
			repairHeld := func() {
				t.Helper()
				if service.provedPeerGraphOwner(heldOrigin) != held || requireCommittedOriginSequence(t, service, heldOrigin) != 0 {
					t.Fatal("disjoint Reset selected or replaced the held Original")
				}
				if err := service.ApplyMutation(ctx, original); err != nil {
					t.Fatal(err)
				}
				entries := mustRetainedPayloads(t, rt.log)
				got, ok := graphMutationFromLog(entries[len(entries)-1].Op)
				if !ok || !proto.Equal(got, original) || service.publicationFaultCount != 0 ||
					requireCommittedOriginSequence(t, service, heldOrigin) != 1 {
					t.Fatalf("held Original did not settle independently: %v", got)
				}
			}
			faults := service.publicationFaultCount
			views := rt.GraphStore().StorageObservation().GraphReadViews
			calls := 0
			stagedPut := func(ctx context.Context, gen uint64, snap *tarp.Snapshot, w graphstore.Writer,
				keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
			) error {
				if _, ok := writer.(*graphcache.EdgeResetTransaction[string, *pb.Vertex]); !ok {
					t.Fatalf("selected GraphOnly PutEdge writer = %T, want staged Reset", writer)
				}
				if err := write(ctx, gen, snap, w, keys, writer); err != nil {
					return err
				}
				calls++
				if calls == 1 {
					return refusal
				}
				return nil
			}
			rt.tarp.stage = stagedPut
			if remote == nil {
				_, err = api.PutEdges(ctx, request)
			} else {
				err = service.ApplyMutation(ctx, remote)
			}
			if tip, _ := rt.log.LastSeq(); !errors.Is(err, refusal) || calls != 1 || tip != priorRelay.LocalSeq ||
				requireCommittedOriginSequence(t, service, origin) != priorSeq ||
				rt.GraphStore().CommittedRevision() != old.Revision || service.receiptCommitFaulted ||
				rt.GraphStore().StorageObservation().GraphReadViews != views {
				t.Fatalf("definite refusal changed the selected cut: %v, stages %d", err, calls)
			}
			if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error { assertOld(view); return nil }); err != nil {
				t.Fatal(err)
			}
			want := []graphPutAcceptedEffect{{Index: 0, Kind: graphPutEffectLive}, {Index: 1, Kind: graphPutEffectBarrier}}
			if service.pendingLocalMutation != nil || service.publicationFaultCount != faults || rt.graph.ResidentEdgeCount() != 0 {
				t.Fatal("definitely refused Reset left an applied owner")
			}
			if tc.newEdges {
				absent := []string{liveKey.Head, terminalKey.Head}
				if !tc.detached {
					absent = append(absent, liveKey.Tail)
				}
				for _, key := range absent {
					if _, found, err := rt.graph.ReadVertex(key); err != nil || found {
						t.Fatalf("refused Reset left implicit endpoint %q: %t/%v", key, found, err)
					}
				}
			}
			for _, check := range []struct {
				head   string
				weight float32
			}{{live, 6}, {terminal, 3}} {
				got, err := api.GetEdge(ctx, &pb.GetEdgeRequest{Tail: tail, Head: check.head})
				if tc.dirty {
					if connect.CodeOf(err) != connect.CodeFailedPrecondition {
						t.Fatalf("GetEdge crossed the old Original: %v/%v", got, err)
					}
				} else if err != nil || got.GetEdge().GetWeight() != check.weight {
					t.Fatalf("refused Reset changed %q: %v/%v", check.head, got, err)
				}
			}
			if remote != nil {
				pending := service.pendingMutations[origin][priorSeq+1]
				if pending == nil || pending.applied || pending.faulted || pending.walOp != nil || pending.originProof != nil || !proto.Equal(pending.mutation, remote) {
					t.Fatalf("refused Reset changed the sender Original: %+v", pending)
				}
			}
			resetRelaySeq := priorRelay.LocalSeq + 1
			resetRevision := old.Revision + 1
			if tc.repairFirst {
				rt.tarp.stage = write
				repairHeld()
				rt.tarp.stage = stagedPut
				resetRelaySeq++
				resetRevision++
				faults = 0
				if requireCommittedOriginSequence(t, service, origin) != priorSeq {
					t.Fatal("detached Reset repair acknowledged the disjoint Put")
				}
			}
			if remote == nil {
				response, retryErr := api.PutEdges(ctx, request)
				err = retryErr
				if err == nil && !slices.Equal(response.GetOutcomes(), []pb.PutOutcome{pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE, pb.PutOutcome_PUT_OUTCOME_EXPIRED}) {
					t.Fatalf("local retry returned different outcomes: %v", response)
				}
			} else {
				err = service.ApplyMutation(ctx, remote)
			}
			selectedEntries := mustRetainedPayloads(t, rt.log)
			effect, _ := selectedEntries[len(selectedEntries)-1].Op.(*graphPutEffectEnvelope)
			if effect == nil || !slices.Equal(effect.Accepted, want) || remote != nil && !proto.Equal(effect.GraphMutation(), remote) {
				t.Fatalf("exact Reset evidence = %+v", effect)
			}
			rawEffect, encodeErr := encodeRelayRecord(effect, 0)
			if encodeErr != nil {
				t.Fatal(encodeErr)
			}
			rt.tarp.stage = write
			if err != nil || calls != 2 || service.publicationFaultCount != faults || rt.GraphStore().CommittedRevision() != resetRevision {
				t.Fatalf("Reset retry = %v, writer calls %d, faults %d", err, calls, service.publicationFaultCount)
			}
			assertOld(old)
			if relay, err := rt.TarpBackupWitness(old.Snapshot, old.Generation); err != nil || relay != priorRelay {
				t.Fatalf("old pin acquired repaired Relay: %+v/%v", relay, err)
			}
			finalRelaySeq := resetRelaySeq
			if held != nil && !tc.repairFirst {
				repairHeld()
				finalRelaySeq++
			}
			if service.pendingCount != 0 || service.pendingBytes != 0 {
				t.Fatal("settled Originals retained deliveries")
			}
			assertOld(old)
			checkSelected := func(rt *ServingRuntime, service *Executor) {
				t.Helper()
				if got := requireCommittedOriginSequence(t, service, origin); got != priorSeq+1 {
					t.Fatalf("Reset advanced Origin to %d, want %d", got, priorSeq+1)
				}
				if got, err := service.Public().GetEdge(ctx, &pb.GetEdgeRequest{Tail: tail, Head: live}); err != nil || got.GetEdge().GetWeight() != 7 {
					t.Fatalf("selected live Reset = %v/%v", got, err)
				}
				if _, err := service.Public().GetEdge(ctx, &pb.GetEdgeRequest{Tail: tail, Head: terminal}); connect.CodeOf(err) != connect.CodeNotFound {
					t.Fatalf("born-expired Reset retained a live Edge: %v", err)
				}
				if tc.newEdges {
					if _, err := service.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: terminal}); connect.CodeOf(err) != connect.CodeNotFound {
						t.Fatalf("born-expired Reset created an implicit endpoint: %v", err)
					}
				}
				if tc.detached {
					if got, err := service.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: tail}); err != nil ||
						got.GetVertex().GetString_() != "selected tail" || !proto.Equal(got.GetVertex().GetExpiration(), tailExpiry) {
						t.Fatalf("disjoint Reset changed the live tail: %v/%v", got, err)
					}
					if got, err := service.Public().GetEdge(ctx, &pb.GetEdgeRequest{Tail: tail, Head: "settled-head"}); err != nil ||
						got.GetEdge().GetWeight() != 5 {
						t.Fatalf("disjoint Reset changed the live tail's existing Edge: %v/%v", got, err)
					}
				}
				if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
					if tc.detached {
						if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, heldKey); err != nil {
							return err
						}
					}
					if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, terminalKey); err != nil {
						return err
					}
					if floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, barrierKey); err != nil || !found ||
						floor.HLC != hlcFromProto(effect.GraphMutation().GetHlc()) {
						t.Fatalf("selected terminal D3 = %+v/%t/%v", floor, found, err)
					}
					relay, err := rt.TarpBackupWitness(view.Snapshot, view.Generation)
					if err != nil || relay.LocalSeq != finalRelaySeq {
						t.Fatalf("repaired Relay = %+v/%v, before %+v", relay, err, priorRelay)
					}
					raw, err := view.Snapshot.Get(tarpEntryKey(view.Generation, resetRelaySeq))
					if err != nil || len(raw) <= sha256.Size || !bytes.Equal(raw[sha256.Size:], rawEffect) {
						t.Fatalf("Relay did not preserve original Reset bytes: %v", err)
					}
					return view.Rows().VerifyGraphMetadata(ctx)
				}); err != nil {
					t.Fatal(err)
				}
			}
			checkSelected(rt, service)
			if err := errors.Join(old.Close(), rt.Close()); err != nil {
				t.Fatal(err)
			}
			reopened, recovered := openNamespacedStoredPrefixRuntime(t, dir)
			checkSelected(reopened, recovered)
			if remote == nil {
				return
			}
			if err := recovered.ApplyMutation(ctx, remote); err != nil {
				t.Fatalf("reopened replay of selected Original: %v", err)
			}
			checkSelected(reopened, recovered)
			staleOrigin := hlc.NodeID{0x76}
			stale := &pb.Mutation{Origin: staleOrigin[:], Seq: 1, Hlc: newHLC(remote.GetHlc().GetWallNs()-1, staleOrigin), NamespaceFormat: keyspace.Version,
				Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_PutEdge{PutEdge: &pb.PutEdgeRequest{
					Edge: &pb.Edge{Tail: liveKey.Tail, Head: liveKey.Head, Weight: 11},
				}}}}
			writeStale := reopened.tarp.stage
			staleCalls := 0
			reopened.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, w graphstore.Writer,
				keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
			) error {
				stage, ok := writer.(*graphcache.EdgeResetTransaction[string, *pb.Vertex])
				if !ok || !slices.Equal(stage.Result(), []graphcache.PutOutcome{graphcache.PutOutcomeSuperseded}) {
					t.Fatalf("stale Put writer = %T, want all-superseded Reset stage", writer)
				}
				staleCalls++
				return writeStale(ctx, gen, snap, w, keys, writer)
			}
			err = recovered.ApplyMutation(ctx, stale)
			reopened.tarp.stage = writeStale
			wantEdges := 1
			if tc.detached {
				wantEdges++ // The existing Edge of the live endpoint still owns its header.
			}
			if err != nil || staleCalls != 1 || requireCommittedOriginSequence(t, recovered, staleOrigin) != 1 ||
				reopened.graph.EdgeCount() != wantEdges || reopened.graph.ResidentEdgeCount() != 0 {
				t.Fatalf("all-superseded Put did not publish only Origin and Relay: %v, stage calls %d", err, staleCalls)
			}
			entries := mustRetainedPayloads(t, reopened.log)
			last := entries[len(entries)-1]
			decision, ok := last.Op.(*graphPutEffectEnvelope)
			if last.Seq != finalRelaySeq+1 || !ok || len(decision.Accepted) != 0 || !proto.Equal(decision.GraphMutation(), stale) {
				t.Fatalf("all-superseded Put changed its Relay evidence: %+v", last)
			}
			if got, err := recovered.Public().GetEdge(ctx, &pb.GetEdgeRequest{Tail: tail, Head: live}); err != nil || got.GetEdge().GetWeight() != 7 {
				t.Fatalf("all-superseded Put changed the selected Edge: %v/%v", got, err)
			}
		})
	}
}

func TestSelectedGraphOnlyPutRollsBackClosedWAL(t *testing.T) {
	ctx := t.Context()
	rt, service := openNamespacedStoredPrefixRuntime(t, t.TempDir())
	api := service.Public()
	if _, err := api.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "tail", Head: "head", Weight: 2}}); err != nil {
		t.Fatal(err)
	}
	if !rt.graph.UsesSettledUnprojectedEdgeHeaders() || rt.graph.ResidentEdgeCount() != 0 {
		t.Fatal("fixture did not select durable Edge headers")
	}
	local, peer := rt.NodeID(), hlc.NodeID{0x75}
	localSeq, revision := requireCommittedOriginSequence(t, service, local), rt.GraphStore().CommittedRevision()
	if err := rt.log.Close(); err != nil {
		t.Fatal(err)
	}
	request := &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "tail", Head: "head", Weight: 7}}
	if response, err := api.PutEdge(ctx, request); response != nil || !errors.Is(err, mutationlog.ErrClosed) || connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("local Put against closed WAL = %v/%v", response, err)
	}
	request.Edge.Tail, request.Edge.Head = keyspace.DataPrefix+request.Edge.Tail, keyspace.DataPrefix+request.Edge.Head
	remote := &pb.Mutation{Origin: peer[:], Seq: 1, Hlc: newHLC(rt.clock.Now().WallNs+1, peer), NamespaceFormat: keyspace.Version,
		Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_PutEdge{PutEdge: request}}}
	if err := service.ApplyMutation(ctx, remote); !errors.Is(err, mutationlog.ErrClosed) || connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("peer Put against closed WAL = %v", err)
	}
	if pending := service.pendingMutations[peer][1]; pending != nil && (pending.applied || pending.faulted || pending.walOp != nil) {
		t.Fatalf("closed WAL created a peer repair owner: %+v", pending)
	}
	if service.pendingLocalMutation != nil || service.publicationFaultCount != 0 || service.receiptCommitFaulted ||
		requireCommittedOriginSequence(t, service, local) != localSeq || requireCommittedOriginSequence(t, service, peer) != 0 ||
		rt.GraphStore().CommittedRevision() != revision {
		t.Fatal("closed WAL retained a Reset or changed its selected cut")
	}
	if weight, found := rt.graph.GetWeight(request.Edge.Tail, request.Edge.Head); !found || weight != 2 {
		t.Fatalf("applied Edge after closed WAL = %g/%t", weight, found)
	}
}

func TestDirtyPeerEdgeWritesDoNotPublishSupersededBucket(t *testing.T) {
	t.Run("Put", func(t *testing.T) { checkDirtyPeerEdgeWriteIsolation(t, false) })
	t.Run("Delete", func(t *testing.T) { checkDirtyPeerEdgeWriteIsolation(t, true) })
}

func TestDirtyPeerEdgeWritesPreservePendingEndpointOwner(t *testing.T) {
	for _, operation := range []string{"Delete", "ProtectedPut"} {
		t.Run(operation, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			rt, s := newStagedGraphFirstVertexRuntime(t, dir)
			s.WithTombstoneTTL(time.Hour)
			const tail, head = "endpoint-owned-elsewhere", "head"
			vertex := func(value string) *pb.Vertex {
				return &pb.Vertex{Key: tail, Value: &pb.Vertex_String_{String_: value}}
			}
			if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: vertex("committed")}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: tail, Head: head, Weight: 3}}); err != nil {
				t.Fatal(err)
			}
			owner, edgeOwner := hlc.NodeID{0x61}, hlc.NodeID{0x62}
			stamp := rt.clock.Now().WallNs
			put := &pb.Mutation{Origin: owner[:], Seq: 1, Hlc: newHLC(stamp+1, owner), Op: &pb.MutationOp{
				Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: vertex("pending")}},
			}}
			rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject endpoint owner")}
			stage := rt.tarp.stage
			rt.tarp.stage = func(context.Context, uint64, *tarp.Snapshot, graphstore.Writer, graphcache.StorageKeys[string], graphcache.StorageRowWriter[string, *pb.Vertex]) error {
				return rejected
			}
			err := s.ApplyMutation(ctx, put)
			rt.tarp.stage = stage
			if !errors.Is(err, rejected) || s.LocalSeq(owner) != 0 {
				t.Fatalf("endpoint owner initial Put = %v, seq %d", err, s.LocalSeq(owner))
			}
			pending := s.pendingMutations[owner][1]
			if pending == nil || !pending.applied || !pending.faulted {
				t.Fatal("no applied pending endpoint owner")
			}
			cut := newHLC(stamp+2, edgeOwner)
			edgeMutation := &pb.Mutation{Origin: edgeOwner[:], Seq: 1, Hlc: cut, TombstoneExpiration: timestamppb.New(time.Unix(0, stamp+2).Add(time.Hour)),
				Op: &pb.MutationOp{Op: &pb.MutationOp_DeleteEdge{DeleteEdge: &pb.DeleteEdgeRequest{Tail: tail, Head: head}}}}
			if operation == "ProtectedPut" {
				edgeMutation.TombstoneExpiration = nil
				edgeMutation.Op = &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_PutEdge{PutEdge: &pb.PutEdgeRequest{
					Edge: &pb.Edge{Tail: tail, Head: head, Weight: 9},
				}}}
			}
			if err := s.ApplyMutation(ctx, edgeMutation); err != nil || s.LocalSeq(edgeOwner) != 1 || s.pendingMutations[owner][1] != pending {
				t.Fatalf("peer Edge write = %v, frontier %d", err, s.LocalSeq(edgeOwner))
			}
			rows, err := graphstorage.Rows()
			if err != nil {
				t.Fatal(err)
			}
			if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
				value, found, err := rows.GetVertex(snap, gen, tail)
				if err != nil || !found || value.Value.GetString_() != "committed" {
					t.Fatalf("Edge write selected pending endpoint: %v/%t/%v", value.Value, found, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if value, found := rt.graph.GetVertex(tail); !found || value.GetString_() != "pending" {
				t.Fatalf("Edge write released the pending endpoint payload: %v/%t", value, found)
			}
			if err := s.ApplyMutation(ctx, put); err != nil || s.LocalSeq(owner) != 1 || s.publicationFaultCount != 0 {
				t.Fatalf("endpoint owner repair = %v, seq %d faults %d", err, s.LocalSeq(owner), s.publicationFaultCount)
			}
			if err := rt.Close(); err != nil {
				t.Fatal(err)
			}
			_, reopened := newStagedGraphFirstVertexRuntime(t, dir)
			if value, err := reopened.GetVertex(ctx, &pb.GetVertexRequest{Key: tail}); err != nil || value.GetVertex().GetString_() != "pending" {
				t.Fatalf("reopened endpoint = %v/%v", value, err)
			}
			response, err := reopened.GetEdge(ctx, &pb.GetEdgeRequest{Tail: tail, Head: head})
			if operation == "Delete" {
				if connect.CodeOf(err) != connect.CodeNotFound {
					t.Fatalf("reopened deleted Edge = %v/%v", response, err)
				}
			} else if err != nil || response.GetEdge().GetWeight() != 9 {
				t.Fatalf("reopened protected Edge = %v/%v", response, err)
			}
		})
	}
}

func TestImplicitPeerEdgeWaitsForPendingVertexEndpoint(t *testing.T) {
	for _, operation := range []string{"Put", "Add"} {
		t.Run(operation, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			rt, s := newStagedGraphFirstVertexRuntime(t, dir)
			const tail, head = "pending-endpoint", "committed-endpoint"
			if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: head}}); err != nil {
				t.Fatal(err)
			}

			stamp := rt.clock.Now().WallNs
			owner, edgeOwner := hlc.NodeID{0x63}, hlc.NodeID{0x64}
			put := &pb.Mutation{Origin: owner[:], Seq: 1, Hlc: newHLC(stamp+1, owner), Op: &pb.MutationOp{
				Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{
					Key: tail, Value: &pb.Vertex_String_{String_: "pending payload"},
				}}},
			}}
			stage := rt.tarp.stage
			rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject Vertex WAL")}
			rt.tarp.stage = func(context.Context, uint64, *tarp.Snapshot, graphstore.Writer, graphcache.StorageKeys[string], graphcache.StorageRowWriter[string, *pb.Vertex]) error {
				return rejected
			}
			err := s.ApplyMutation(ctx, put)
			rt.tarp.stage = stage
			pending := s.pendingMutations[owner][1]
			if !errors.Is(err, rejected) || pending == nil || !pending.applied || !pending.faulted {
				t.Fatalf("Vertex WAL rejection = %v, pending = %+v", err, pending)
			}

			edge := &pb.Edge{Tail: tail, Head: head, Weight: 9}
			write := &pb.Mutation{Origin: edgeOwner[:], Seq: 1, Hlc: newHLC(stamp+2, edgeOwner), Op: &pb.MutationOp{
				Op: &pb.MutationOp_PutEdge{PutEdge: &pb.PutEdgeRequest{Edge: edge}},
			}}
			if operation == "Add" {
				write.Op.Op = &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{Edge: edge}}
			}
			peerErr := s.ApplyMutation(ctx, write)
			rows, err := graphstorage.Rows()
			if err != nil {
				t.Fatal(err)
			}
			if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
				if value, found, err := rows.GetVertex(snap, gen, tail); err != nil || found {
					t.Fatalf("foreign WAL selected pending Vertex %q/%t/%v, peer result %v, origins %d/%d",
						value.Value.GetString_(), found, err, peerErr, s.LocalSeq(owner), s.LocalSeq(edgeOwner))
				}
				if _, found, err := rows.GetEdge(snap, gen, graphstore.EdgeKey[string]{Tail: tail, Head: head}); err != nil || found {
					t.Fatalf("the foreign WAL selected the deferred Edge: %t/%v", found, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if connect.CodeOf(peerErr) != connect.CodeUnavailable {
				t.Fatalf("overlapping Edge returned %v, want Unavailable before apply", peerErr)
			}
			if operation == "Put" {
				_, err = s.PutEdge(ctx, write.GetOp().GetPutEdge())
			} else {
				_, err = s.AddEdge(ctx, write.GetOp().GetAddEdge())
			}
			if connect.CodeOf(err) != connect.CodeUnavailable || s.LocalSeq(rt.clock.NodeID()) != 1 {
				t.Fatalf("overlapping public Edge returned %v, local origin %d", err, s.LocalSeq(rt.clock.NodeID()))
			}
			queued := s.pendingMutations[edgeOwner][1]
			if queued == nil || queued.applied || queued.faulted || s.pendingMutations[owner][1] != pending ||
				s.LocalSeq(owner) != 0 || s.LocalSeq(edgeOwner) != 0 || s.publicationFaultCount != 1 {
				t.Fatalf("the overlapping Edge altered pending ownership: edge=%+v, origins=%d/%d, faults=%d",
					queued, s.LocalSeq(owner), s.LocalSeq(edgeOwner), s.publicationFaultCount)
			}
			if value, found := rt.graph.GetVertex(tail); !found || value.GetString_() != "pending payload" {
				t.Fatalf("foreign Edge lost the applied Vertex: %v/%t", value, found)
			}
			if _, found := rt.graph.GetWeight(tail, head); found {
				t.Fatal("deferred Edge became applied")
			}

			if err := s.ApplyMutation(ctx, put); err != nil || s.LocalSeq(owner) != 1 || s.LocalSeq(edgeOwner) != 0 {
				t.Fatalf("repair original Vertex = %v, origins=%d/%d", err, s.LocalSeq(owner), s.LocalSeq(edgeOwner))
			}
			if err := s.ApplyMutation(ctx, write); err != nil || s.LocalSeq(edgeOwner) != 1 || s.publicationFaultCount != 0 {
				t.Fatalf("retry foreign Edge = %v, origin=%d, faults=%d", err, s.LocalSeq(edgeOwner), s.publicationFaultCount)
			}
			if err := rt.Close(); err != nil {
				t.Fatal(err)
			}
			_, reopened := newStagedGraphFirstVertexRuntime(t, dir)
			if reopened.LocalSeq(owner) != 1 || reopened.LocalSeq(edgeOwner) != 1 {
				t.Fatalf("reopened origins = %d/%d", reopened.LocalSeq(owner), reopened.LocalSeq(edgeOwner))
			}
			if got, err := reopened.GetVertex(ctx, &pb.GetVertexRequest{Key: tail}); err != nil || got.GetVertex().GetString_() != "pending payload" {
				t.Fatalf("reopened Vertex = %v/%v", got, err)
			}
			if got, err := reopened.GetEdge(ctx, &pb.GetEdgeRequest{Tail: tail, Head: head}); err != nil || got.GetEdge().GetWeight() != 9 {
				t.Fatalf("reopened Edge = %v/%v", got, err)
			}
		})
	}
}

func TestGraphFirstPeerEdgeRevivalAcknowledgesOnlyItsEndpointClock(t *testing.T) {
	for _, operation := range []string{"Add", "Put"} {
		t.Run(operation, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				dir := t.TempDir()
				rt, s := newStagedGraphFirstVertexRuntime(t, dir)
				const revived, other = "revived", "other-owner"
				oldDeadline := time.Now().Add(time.Second)
				original := ownedBarrierTestVertex(revived, "original")
				original.Expiration = timestamppb.New(oldDeadline)
				if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: original}); err != nil {
					t.Fatal(err)
				}
				rows, err := graphstorage.Rows()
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
				before, found, err := rows.GetVertex(old.Snapshot, old.Generation, revived)
				if err != nil || !found || before.HLC == (hlc.Timestamp{}) || rt.graph.VertexHLCCount() != 0 {
					t.Fatalf("expected an acknowledged cold Vertex, got %+v/%t/%v", before, found, err)
				}
				time.Sleep(time.Until(oldDeadline))
				at := rt.clock.Now().WallNs
				otherOrigin, edgeOrigin := hlc.NodeID{0xb1}, hlc.NodeID{0xb2}
				pending := &pb.Mutation{Origin: otherOrigin[:], Seq: 1, Hlc: newHLC(at, otherOrigin), Op: &pb.MutationOp{
					Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: ownedBarrierTestVertex(other, "pending")}},
				}}
				deadline := time.Now().Add(time.Hour)
				edge := &pb.Edge{Tail: revived, Head: "new-zero-clock", Weight: 9, Expiration: timestamppb.New(deadline)}
				write := &pb.Mutation{Origin: edgeOrigin[:], Seq: 1, Hlc: newHLC(at+1, edgeOrigin), Op: &pb.MutationOp{
					Op: &pb.MutationOp_PutEdge{PutEdge: &pb.PutEdgeRequest{Edge: edge}},
				}}
				if operation == "Add" {
					write.Op.Op = &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{Edge: edge}}
				}
				stage := rt.tarp.stage
				rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject graph-first WAL")}
				rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, w graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
					if len(keys.Edges) != 0 && writer != nil {
						t.Fatal("test requires ordinary graph-first Edge rows")
					}
					if err := stage(ctx, gen, snap, w, keys, writer); err != nil {
						return err
					}
					return rejected
				}
				for _, m := range []*pb.Mutation{pending, write} {
					if err := s.ApplyMutation(ctx, m); !errors.Is(err, rejected) {
						t.Fatalf("expected definite WAL rejection: %v", err)
					}
				}
				rt.tarp.stage = stage
				if got := rt.graph.VertexHLCCount(); got != 2 || s.LocalSeq(edgeOrigin) != 0 || s.LocalSeq(otherOrigin) != 0 {
					t.Fatalf("definite rejection acknowledged a Vertex clock or origin: clocks=%d", got)
				}
				expectRows := func(selected, unrelated bool) {
					t.Helper()
					if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
						row, found, err := rows.GetVertex(snap, gen, revived)
						if err != nil || !found || row.HLC != before.HLC || selected && (row.Value != nil || !row.Expiration.Equal(deadline)) ||
							!selected && (row.Value.GetString_() != "original" || !row.Expiration.Equal(oldDeadline)) {
							t.Fatalf("revived durable endpoint selected=%t is %+v/%t/%v", selected, row, found, err)
						}
						if _, found, err := rows.GetVertex(snap, gen, other); err != nil || found != unrelated {
							t.Fatalf("unrelated durable endpoint=%t/%v, want %t", found, err, unrelated)
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}
				expectRows(false, false)
				if err := s.ApplyMutation(ctx, write); err != nil || s.LocalSeq(edgeOrigin) != 1 || s.LocalSeq(otherOrigin) != 0 {
					t.Fatalf("Edge retry = %v, origins=%d/%d", err, s.LocalSeq(edgeOrigin), s.LocalSeq(otherOrigin))
				}
				if got := rt.graph.VertexHLCCount(); got != 1 || rt.graph.CausalMetadataStats().VertexEntries != 2 {
					t.Fatalf("Edge acknowledgement should drain only its warm clock, got %d, causal stats %+v", got, rt.graph.CausalMetadataStats())
				}
				expectRows(true, false)
				if row, found, err := rows.GetVertex(old.Snapshot, old.Generation, revived); err != nil || !found || row.HLC != before.HLC || !row.Expiration.Equal(oldDeadline) || row.Value.GetString_() != "original" {
					t.Fatalf("old pin changed after revival: %+v/%t/%v", row, found, err)
				}
				if err := s.ApplyMutation(ctx, pending); err != nil || rt.graph.VertexHLCCount() != 0 {
					t.Fatalf("unrelated Vertex retry = %v", err)
				}
				if err := errors.Join(old.Close(), rt.Close()); err != nil {
					t.Fatal(err)
				}
				rt, s = newStagedGraphFirstVertexRuntime(t, dir)
				expectRows(true, true)
				if s.LocalSeq(edgeOrigin) != 1 || s.LocalSeq(otherOrigin) != 1 || rt.graph.VertexHLCCount() != 0 {
					t.Fatalf("reopened origins and clocks = %d/%d/%d", s.LocalSeq(edgeOrigin), s.LocalSeq(otherOrigin), rt.graph.VertexHLCCount())
				}
			})
		})
	}
}

func checkDirtyPeerEdgeWriteIsolation(t *testing.T, deleting bool) {
	t.Helper()
	ctx := t.Context()
	directory := t.TempDir()
	rt, executor := newStagedGraphFirstVertexRuntime(t, directory)
	executor.WithTombstoneTTL(time.Hour)
	const tail, head, acceptedHead = "tail", "pending-head", "accepted-head"
	if _, err := executor.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: tail, Head: head, Weight: 2}}); err != nil {
		t.Fatal(err)
	}
	if _, err := executor.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: tail, Head: acceptedHead, Weight: 4}}); err != nil {
		t.Fatal(err)
	}
	owner, writer := hlc.NodeID{0x61}, hlc.NodeID{0x62}
	stamp := rt.clock.Now().WallNs
	pending := &pb.Mutation{Origin: owner[:], Seq: 1, Hlc: newHLC(stamp+2, owner), Op: &pb.MutationOp{
		Op: &pb.MutationOp_PutEdge{PutEdge: &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: tail, Head: head, Weight: 7}}},
	}}
	original := rt.tarp.stage
	rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject first peer Put")}
	rt.tarp.stage = func(context.Context, uint64, *tarp.Snapshot, graphstore.Writer, graphcache.StorageKeys[string], graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		return rejected
	}
	err := executor.ApplyMutation(ctx, pending)
	rt.tarp.stage = original
	if !errors.Is(err, rejected) || executor.LocalSeq(owner) != 0 {
		t.Fatalf("first Put = %v, origin %d", err, executor.LocalSeq(owner))
	}
	owned := executor.pendingMutations[owner][1]
	if owned == nil || !owned.applied || !owned.faulted || !proto.Equal(owned.mutation, pending) {
		t.Fatalf("pending owner = %+v", owned)
	}
	ownerBytes, err := encodeRelayRecord(owned.walOp, 0)
	if err != nil {
		t.Fatal(err)
	}
	other := &pb.Mutation{Origin: writer[:], Seq: 1, Hlc: newHLC(stamp+1, writer), Op: &pb.MutationOp{
		Op: &pb.MutationOp_PutEdges{PutEdges: &pb.PutEdgesRequest{Edges: []*pb.Edge{
			{Tail: tail, Head: head, Weight: 11}, nil, {Tail: tail, Head: acceptedHead, Weight: 3},
		}}},
	}}
	if deleting {
		other.TombstoneExpiration = timestamppb.New(time.Unix(0, stamp+1).Add(time.Minute))
		other.Op.Op = &pb.MutationOp_DeleteEdges{DeleteEdges: &pb.DeleteEdgesRequest{Edges: []*pb.EdgeKey{
			{Tail: tail, Head: head}, {Tail: tail, Head: acceptedHead},
		}}}
	}
	if err := executor.ApplyMutation(ctx, other); !errors.Is(err, errPendingGraphFirstEdgeRepair) ||
		connect.CodeOf(err) != connect.CodeUnavailable || executor.LocalSeq(writer) != 0 || executor.LocalSeq(owner) != 0 {
		t.Fatalf("second peer write = %v, origins %d/%d", err, executor.LocalSeq(writer), executor.LocalSeq(owner))
	}
	if queued := executor.pendingMutations[writer][1]; queued == nil || queued.applied || queued.faulted ||
		!proto.Equal(queued.mutation, other) || executor.pendingMutations[owner][1] != owned {
		t.Fatalf("overlapping write did not preserve the original owner and queue the later mutation: %+v", queued)
	}
	independent := hlc.NodeID{0x63}
	unrelated := &pb.Mutation{Origin: independent[:], Seq: 1, Hlc: newHLC(stamp+3, independent), Op: &pb.MutationOp{
		Op: &pb.MutationOp_PutEdge{PutEdge: &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "other-tail", Head: "other-head", Weight: 9}}},
	}}
	if err := executor.ApplyMutation(ctx, unrelated); err != nil || executor.LocalSeq(independent) != 1 ||
		executor.LocalSeq(writer) != 0 || executor.LocalSeq(owner) != 0 {
		t.Fatalf("independent peer write = %v, origins %d/%d/%d", err, executor.LocalSeq(independent), executor.LocalSeq(writer), executor.LocalSeq(owner))
	}
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		for key, want := range map[string]float32{head: 2, acceptedHead: 4} {
			identity := graphstore.EdgeKey[string]{Tail: tail, Head: key}
			source, found, err := rows.GetSource(view.Snapshot, view.Generation, identity, graphstore.SourceID{})
			if err != nil || !found || source.Weight != want {
				t.Fatalf("committed Edge %q = %+v/%t/%v, want weight %g", key, source, found, err, want)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	checkEdge := func(target string, weight float32) {
		t.Helper()
		edge, err := executor.GetEdge(ctx, &pb.GetEdgeRequest{Tail: tail, Head: target})
		if err != nil || edge.GetEdge().GetWeight() != weight {
			t.Fatalf("Edge %q = %v, %v, want %g", target, edge, err, weight)
		}
	}
	checkAccepted := func() {
		t.Helper()
		if deleting {
			if _, err := executor.GetEdge(ctx, &pb.GetEdgeRequest{Tail: tail, Head: acceptedHead}); connect.CodeOf(err) != connect.CodeNotFound {
				t.Fatalf("accepted Edge Delete = %v", err)
			}
			return
		}
		checkEdge(acceptedHead, 3)
	}
	if err := executor.ApplyMutation(ctx, pending); err != nil || executor.LocalSeq(owner) != 1 || executor.LocalSeq(writer) != 0 {
		t.Fatalf("original Put repair = %v, origins %d/%d", err, executor.LocalSeq(owner), executor.LocalSeq(writer))
	}
	checkEdge(head, 7)
	checkEdge(acceptedHead, 4)
	if err := executor.ApplyMutation(ctx, other); err != nil || executor.LocalSeq(writer) != 1 {
		t.Fatalf("deferred peer write retry = %v, origin %d", err, executor.LocalSeq(writer))
	}
	checkEdge(head, 7)
	checkAccepted()
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	rt, executor = newStagedGraphFirstVertexRuntime(t, directory)
	if executor.LocalSeq(writer) != 1 || executor.LocalSeq(owner) != 1 || executor.LocalSeq(independent) != 1 {
		t.Fatalf("reopened origins %d/%d/%d", executor.LocalSeq(writer), executor.LocalSeq(owner), executor.LocalSeq(independent))
	}
	checkEdge(head, 7)
	checkAccepted()
	if got, err := executor.GetEdge(ctx, &pb.GetEdgeRequest{Tail: "other-tail", Head: "other-head"}); err != nil || got.GetEdge().GetWeight() != 9 {
		t.Fatalf("reopened independent Edge = %v/%v", got, err)
	}
	var sawOwner, sawWriter bool
	if err := rt.log.VisitRetained(func(entry mutationlog.Entry) error {
		m, ok := graphMutationFromLog(entry.Op)
		if !ok {
			return nil
		}
		switch hlc.NodeID(m.GetOrigin()) {
		case owner:
			sawOwner = true
			got, err := encodeRelayRecord(entry.Op, 0)
			if err != nil || !bytes.Equal(got, ownerBytes) {
				t.Fatalf("original owner WAL changed: %v", err)
			}
		case writer:
			sawWriter = true
			switch effect := entry.Op.(type) {
			case *graphDeleteEffectEnvelope:
				if !deleting || !slices.Equal(effect.AcceptedIndexes, []uint32{1}) || !proto.Equal(m, other) {
					t.Fatalf("later Delete WAL selected a superseded slot: %+v", effect)
				}
			case *graphPutEffectEnvelope:
				if deleting || !slices.Equal(effect.Accepted, []graphPutAcceptedEffect{{Index: 2, Kind: graphPutEffectLive}}) || !proto.Equal(m, other) {
					t.Fatalf("later Put WAL selected a superseded slot: %+v", effect)
				}
			default:
				t.Fatalf("unexpected writer WAL %T", entry.Op)
			}
		}
		return nil
	}); err != nil || !sawOwner || !sawWriter {
		t.Fatalf("missing owner/writer relay effect: %t/%t/%v", sawOwner, sawWriter, err)
	}
}

func TestGraphOnlyEmptyAddRetriesWithoutAppliedOwner(t *testing.T) {
	ctx := t.Context()
	donor := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 1)
	receiver := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 2)
	source, follower := donor.Executor(), receiver.Executor()
	request := &pb.AddEdgesRequest{}
	refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse empty Add relay")}
	refuse := func(rt *ServingRuntime, call func() error) {
		t.Helper()
		before := rt.GraphStore().CommittedRevision()
		write := rt.tarp.stage
		rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
			keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
		) error {
			if len(keys.Vertices) != 0 || len(keys.Edges) != 0 || len(keys.Contributions) != 0 {
				t.Fatalf("empty Add planned Graph rows: %+v", keys)
			}
			if err := write(ctx, gen, snap, batch, keys, writer); err != nil {
				return err
			}
			return refusal
		}
		defer func() { rt.tarp.stage = write }()
		if err := call(); !errors.Is(err, refusal) || connect.CodeOf(err) != connect.CodeUnavailable ||
			rt.GraphStore().CommittedRevision() != before || rt.log.Len() != 0 ||
			requireCommittedOriginSequence(t, rt.Executor(), donor.NodeID()) != 0 {
			t.Fatalf("empty Add refusal changed the selected cut: revision %d (was %d), relay %d, err %v",
				rt.GraphStore().CommittedRevision(), before, rt.log.Len(), err)
		}
	}
	refuse(donor, func() error {
		_, err := source.Public().AddEdges(ctx, request)
		return err
	})
	if source.pendingLocalMutation != nil || source.publicationFaultCount != 0 {
		t.Fatal("a refused Graph-free Add cannot leave an applied local Original")
	}
	if result, err := source.Public().AddEdges(ctx, request); err != nil ||
		result.GetWritten() != 0 || len(result.GetEffectiveWeights()) != 0 {
		t.Fatalf("retry of public empty Add = %v/%v", result, err)
	}
	originals := mustRetainedPayloads(t, donor.log)
	if len(originals) != 1 || requireCommittedOriginSequence(t, source, donor.NodeID()) != 1 {
		t.Fatal("retry must publish exactly one local empty Add")
	}
	original, ok := originals[0].Op.(*graphAddEffectEnvelope)
	if !ok || original.GraphMutation().GetOp().GetAddEdges() == nil ||
		len(original.GraphMutation().GetOp().GetAddEdges().GetEdges()) != 0 || len(original.AcceptedIndexes) != 0 {
		t.Fatalf("expected a sequenced empty Add, got %+v", originals[0].Op)
	}
	mutation := proto.CloneOf(original.GraphMutation())
	refuse(receiver, func() error { return follower.ApplyMutation(ctx, mutation) })
	pending := follower.pendingMutations[donor.NodeID()][1]
	if follower.publicationFaultCount != 0 || pending == nil || pending.applied || pending.faulted ||
		pending.walOp != nil || !proto.Equal(pending.mutation, mutation) {
		t.Fatal("peer refusal must leave only the immutable unapplied delivery")
	}
	for range 2 {
		if err := follower.ApplyMutation(ctx, mutation); err != nil {
			t.Fatal(err)
		}
	}
	retained := mustRetainedPayloads(t, receiver.log)
	if len(retained) != 1 || requireCommittedOriginSequence(t, follower, donor.NodeID()) != 1 ||
		follower.pendingMutations[donor.NodeID()] != nil {
		t.Fatal("peer retry and duplicate must publish the Original exactly once")
	}
	want, err := encodeGraphAddEffectWAL(original)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := encodeGraphAddEffectWAL(retained[0].Op); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("empty Add relay differs from the Original: %v", err)
	}
}

func TestStoredGraphFirstAddRepairsImplicitEndpointsWithoutSearchAdmission(t *testing.T) {
	ctx := t.Context()
	rt, service := newStagedGraphFirstVertexRuntime(t, t.TempDir())
	derived, err := tarpstorage.OpenSearch(ctx, t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer derived.Close()
	if _, err := rt.tarp.openDiskSearch(ctx, derived, tarpSearchStartup{
		corpus: "test", fingerprint: "implicit-endpoints/v1",
		project:        func(key string, _ *pb.Vertex) search.Document { return search.Text(key) },
		analyzer:       search.NewAnalyzer(nil, search.WhitespaceTokenizer{}, nil),
		maxChangeBytes: 1 << 20, maxChangeKeys: 64,
		options: []search.IndexOption{search.WithAnalysisLimits(search.SearchAnalysisLimits{MaxLiveTerms: 1})},
	}); err != nil {
		t.Fatal(err)
	}
	rt.tarp.diskAdmission = true
	request := &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: "tail", Head: "head", Weight: 7}}
	id := graphcache.ContribID{8}
	request.ContribId = id[:]
	rejected := &tarp.OpError{Operation: "apply", Phase: "publish", Outcome: tarp.NotApplied, Err: errors.New("reject new Edge")}
	restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Effective: 7, Accepted: true}}, rejected)
	_, err = service.AddEdge(ctx, request)
	restore()
	if !errors.Is(err, rejected) || service.LocalSeq(rt.clock.NodeID()) != 0 {
		t.Fatalf("definite publication rejection = %v, seq %d", err, service.LocalSeq(rt.clock.NodeID()))
	}
	if retry, err := service.AddEdge(ctx, request); err != nil || retry.GetEffectiveWeight() != 7 {
		t.Fatalf("repaired Add followed by duplicate = %v, %v", retry, err)
	}
	for _, key := range []string{"tail", "head"} {
		if _, err := service.GetVertex(ctx, &pb.GetVertexRequest{Key: key}); err != nil {
			t.Fatalf("implicit Vertex %q after repair: %v", key, err)
		}
	}
	if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		cut, err := readTarpSearchCut(ctx, snap, gen)
		if err == nil && cut.last != 1 {
			t.Fatalf("implicit endpoint WAL repair journal last = %d", cut.last)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestStoredSingleAddRetainsSourceAcrossDefiniteWALRejection(t *testing.T) {
	for _, name := range []string{"local", "peer", "disordered peer"} {
		t.Run(name, func(t *testing.T) {
			viaPeer := name != "local"
			ctx := t.Context()
			dir := t.TempDir()
			rt, s := newStagedGraphFirstVertexRuntime(t, dir)
			s.WithTombstoneTTL(time.Hour)
			seedStoredContributionDelete(t, s)

			id := graphcache.ContribID{0x83}
			add := &pb.AddEdgeRequest{
				Edge:      &pb.Edge{Tail: "tail", Head: "head", Weight: 7},
				ContribId: id[:],
			}
			origin := rt.clock.NodeID()
			seq := s.LocalSeq(origin) + 1
			stamp := time.Unix(0, rt.clock.Now().WallNs)
			if viaPeer {
				origin = hlc.NodeID{0x91}
				seq = 1
			}
			if name == "disordered peer" {
				// This Add precedes both committed seed Sources and must stay
				// in canonical order in the faulted applied view.
				stamp = time.Unix(0, rt.graph.SnapshotEdges()[0].Contributions[0].HLC.WallNs-2)
			}
			remote := &pb.Mutation{
				Origin: origin[:], Seq: seq, Hlc: newHLC(stamp.UnixNano()+1, origin),
				Op: &pb.MutationOp{Op: &pb.MutationOp_AddEdge{AddEdge: add}},
			}

			stage := rt.tarp.stage
			attempts := 0
			rejection := &tarp.OpError{Operation: "apply", Phase: "publish", Outcome: tarp.NotApplied, Err: errors.New("reject Add before publication")}
			rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
				if _, ok := writer.(*graphcache.EdgeAddTransaction[string, *pb.Vertex]); !ok {
					t.Fatal("single Add bypassed the staged WAL writer")
				}
				attempts++
				if err := stage(ctx, gen, snap, batch, keys, writer); err != nil {
					return err
				}
				return rejection
			}
			var err error
			if viaPeer {
				err = s.ApplyMutation(ctx, remote)
			} else {
				_, err = s.AddEdge(ctx, add)
			}
			rt.tarp.stage = stage
			if !errors.Is(err, rejection) || connect.CodeOf(err) != connect.CodeUnavailable ||
				attempts != 1 || s.LocalSeq(origin) != seq-1 || s.publicationFaultCount != 1 {
				t.Fatalf("definite Add failure = %v, attempts=%d seq=%d faults=%d", err, attempts, s.LocalSeq(origin), s.publicationFaultCount)
			}
			pending := s.pendingLocalMutation
			if viaPeer {
				pending = s.pendingMutations[origin][seq]
			}
			if pending == nil || !pending.applied {
				t.Fatalf("missing exact applied Add for repair: %+v", pending)
			}
			assertStoredContributionWeight(t, rt, 12)

			// A different origin may edit this bucket before the Add is
			// repaired. The already applied Source must be visible to it.
			want := float32(12)
			if viaPeer {
				edges := rt.graph.SnapshotEdges()
				if len(edges) != 1 || !slices.ContainsFunc(edges[0].Contributions, func(source graphcache.SnapshotContribution) bool {
					return source.ContribID == id && source.Weight == 7
				}) {
					t.Fatalf("applied peer view lost the exact pending Source: %+v", edges)
				}
				if name == "disordered peer" && edges[0].Contributions[0].ContribID != id {
					t.Fatalf("pending disordered Source is not first: %+v", edges[0].Contributions)
				}
				deletingPeer := hlc.NodeID{0x92}
				deletion := &pb.Mutation{
					Origin: deletingPeer[:], Seq: 1,
					Hlc:                 newHLC(stamp.Add(time.Millisecond).UnixNano(), deletingPeer),
					TombstoneExpiration: timestamppb.New(stamp.Add(time.Hour)),
					Op: &pb.MutationOp{Op: &pb.MutationOp_DeleteEdgeContribution{DeleteEdgeContribution: &pb.DeleteEdgeContributionRequest{
						Tail: "tail", Head: "head", ContribId: id[:],
					}}},
				}
				if err := s.ApplyMutation(ctx, deletion); err != nil {
					t.Fatal(err)
				}
				want = 5
				assertStoredContributionWeight(t, rt, want)
				for range 2 {
					if err := s.ApplyMutation(ctx, remote); err != nil {
						t.Fatal(err)
					}
				}
			} else {
				if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "unrelated"}}); err != nil {
					t.Fatal(err)
				}
				retry, err := s.AddEdge(ctx, add)
				if err != nil || retry.GetEffectiveWeight() != want {
					t.Fatalf("deduplicated Add = %v, %v", retry, err)
				}
			}
			if s.publicationFaultCount != 0 {
				t.Fatalf("repair left %d publication faults", s.publicationFaultCount)
			}
			finalSeq := s.LocalSeq(origin)
			if err := rt.Close(); err != nil {
				t.Fatal(err)
			}
			rt, s = newStagedGraphFirstVertexRuntime(t, dir)
			if s.LocalSeq(origin) != finalSeq {
				t.Fatalf("reopened origin = %d, want %d", s.LocalSeq(origin), finalSeq)
			}
			assertStoredContributionWeight(t, rt, want)
			rows, err := graphstorage.Rows()
			if err != nil {
				t.Fatal(err)
			}
			if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
				row, found, err := rows.GetSource(snap, gen, graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}, graphstore.SourceID{ContribID: id})
				if err == nil && (found == viaPeer || found && (row.Weight != 7 || !row.HLC.Equal(hlcFromProto(pending.mutation.GetHlc())))) {
					t.Fatalf("reopened Source = %+v, found=%t, deleted=%t", row, found, viaPeer)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestGraphOnlyForeignAddDoesNotPublishPendingSource(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		name := "singleton duplicate"
		if mixed {
			name = "disjoint mixed accepted and rejected wire slots"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			rt, s := newStagedGraphFirstVertexRuntime(t, dir)
			seedStoredContributionDelete(t, s)
			owner, foreign := hlc.NodeID{0x91}, hlc.NodeID{0x92}
			id := graphcache.ContribID{0x83}
			otherID := graphcache.ContribID{0x84}
			disjointDuplicateID := graphcache.ContribID{0x85}
			key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
			unrelated := graphstore.EdgeKey[string]{Tail: "other-tail", Head: "other-head"}
			disjointDuplicate := &pb.Edge{Tail: "duplicate-tail", Head: "duplicate-head", Weight: 3}
			if mixed {
				if _, err := s.AddEdge(ctx, &pb.AddEdgeRequest{Edge: disjointDuplicate, ContribId: disjointDuplicateID[:]}); err != nil {
					t.Fatal(err)
				}
				disjointDuplicate.Weight = 99
			}
			now := rt.clock.Now().WallNs
			original := &pb.Mutation{
				Origin: owner[:], Seq: 1, Hlc: newHLC(now, owner),
				Op: &pb.MutationOp{Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
					Edge: &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: 7}, ContribId: id[:],
				}}},
			}
			rejected := &tarp.OpError{Operation: "apply", Phase: "publish", Outcome: tarp.NotApplied, Err: errors.New("reject owner Add")}
			restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Effective: 12, Accepted: true}}, rejected)
			err := s.ApplyMutation(ctx, original)
			restore()
			if !errors.Is(err, rejected) || s.LocalSeq(owner) != 0 || s.publicationFaultCount != 1 {
				t.Fatalf("original rejection = %v, owner seq = %d, faults = %d", err, s.LocalSeq(owner), s.publicationFaultCount)
			}
			pending := s.pendingMutations[owner][1]
			if pending == nil {
				t.Fatal("missing queued owner after WAL rejection")
			}
			if effect, ok := pending.walOp.(*graphAddEffectEnvelope); !ok || effect.GraphMutation() != pending.mutation {
				t.Fatal("pending Add WAL does not reuse the immutable queued Mutation")
			}

			duplicate := &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: 99}
			other := &pb.Edge{Tail: unrelated.Tail, Head: unrelated.Head, Weight: 4}
			m := &pb.Mutation{Origin: foreign[:], Seq: 1, Hlc: newHLC(now+1, foreign)}
			var wantKeys []graphcache.EdgeKey[string]
			if mixed {
				m.Op = &pb.MutationOp{Op: &pb.MutationOp_AddEdges{AddEdges: &pb.AddEdgesRequest{
					Edges: []*pb.Edge{nil, disjointDuplicate, other}, ContribIds: [][]byte{nil, disjointDuplicateID[:], otherID[:]},
				}}}
				wantKeys = []graphcache.EdgeKey[string]{graphcache.EdgeKey[string](unrelated)}
			} else {
				m.Op = &pb.MutationOp{Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{Edge: duplicate, ContribId: id[:]}}}
			}
			stage := rt.tarp.stage
			rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
				if !slices.Equal(keys.Edges, wantKeys) || len(keys.Vertices)+len(keys.Contributions) != 0 {
					t.Fatalf("foreign Add staged keys %+v with %T, want only %v", keys, writer, wantKeys)
				}
				if addStage, ok := writer.(*graphcache.EdgeAddTransaction[string, *pb.Vertex]); writer != nil &&
					(mixed || !ok || !addStage.StoredEdgeAddOwner().WALOnly()) {
					t.Fatalf("foreign Add received unexpected graph writer %T", writer)
				}
				return stage(ctx, gen, snap, batch, keys, writer)
			}
			err = s.ApplyMutation(ctx, m)
			rt.tarp.stage = stage
			if err != nil || s.LocalSeq(foreign) != 1 || s.LocalSeq(owner) != 0 || s.publicationFaultCount != 1 {
				t.Fatalf("foreign Add = %v, foreign seq = %d, owner = %d, faults = %d", err, s.LocalSeq(foreign), s.LocalSeq(owner), s.publicationFaultCount)
			}
			rows, err := graphstorage.Rows()
			if err != nil {
				t.Fatal(err)
			}
			check := func(wantOwner bool) {
				t.Helper()
				err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
					got, found, err := rows.GetSource(snap, gen, key, graphstore.SourceID{ContribID: id})
					if err != nil || found != wantOwner || found && (got.Weight != 7 || !got.HLC.Equal(hlcFromProto(original.Hlc))) {
						t.Errorf("owner Source = %+v, found %t, err %v, want present %t", got, found, err, wantOwner)
					}
					got, found, err = rows.GetSource(snap, gen, unrelated, graphstore.SourceID{ContribID: otherID})
					if err != nil || found != mixed || found && got.Weight != 4 {
						t.Errorf("unrelated Source = %+v, found %t, err %v, want present %t", got, found, err, mixed)
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			check(false)
			assertStoredContributionWeight(t, rt, 12)
			if err := s.ApplyMutation(ctx, original); err != nil || s.LocalSeq(owner) != 1 || s.publicationFaultCount != 0 {
				t.Fatalf("original Add repair = %v, owner seq = %d, faults = %d", err, s.LocalSeq(owner), s.publicationFaultCount)
			}
			check(true)
			if err := rt.Close(); err != nil {
				t.Fatal(err)
			}
			rt, s = newStagedGraphFirstVertexRuntime(t, dir)
			check(true)
			if s.LocalSeq(owner) != 1 || s.LocalSeq(foreign) != 1 {
				t.Fatal("reopen changed published origin positions")
			}
		})
	}
}

func TestGraphOnlyOverlappingAddOwnsItsCommittedRows(t *testing.T) {
	for _, tc := range []struct {
		name          string
		reject        bool
		originalFirst bool
		local         bool
		reopen        bool
		batch         bool
	}{
		{name: "peer commits first"},
		{name: "consecutive successful peers before original repair"},
		{name: "peer commits before reopen", reopen: true},
		{name: "foreign peer repairs first", reject: true},
		{name: "original peer repairs first", reject: true, originalFirst: true},
		{name: "foreign batch repairs first", reject: true, batch: true},
		{name: "public Add commits first", local: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			rt, s := newStagedGraphFirstVertexRuntime(t, dir)
			key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
			const large = 1 << 30
			if _, err := s.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: large}}); err != nil {
				t.Fatal(err)
			}
			owners := [3]hlc.NodeID{{0xa1}, {0xa2}, {0xa3}}
			ids := [3]graphcache.ContribID{{0xb1}, {0xb2}, {0xb3}}
			now := rt.clock.Now().WallNs
			add := func(i int, weight float32) *pb.Mutation {
				return &pb.Mutation{
					Origin: owners[i][:], Seq: 1, Hlc: newHLC(now+int64(i+1), owners[i]),
					Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
						Edge: &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: weight}, ContribId: ids[i][:],
					}}},
				}
			}
			original, following := add(0, -large), add(1, 7)
			extra := graphcache.ContribID{0xb4}
			wantFold := float32(18)
			followingOutcomes := []graphcache.EdgeAddOutcome{{Accepted: true, Effective: wantFold}}
			if tc.batch {
				additional := &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: 9}
				following.Op = &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdges{
					AddEdges: &pb.AddEdgesRequest{
						Edges:      []*pb.Edge{nil, additional, following.GetOp().GetAddEdge().GetEdge()},
						ContribIds: [][]byte{nil, extra[:], ids[1][:]},
					},
				}}
				wantFold = 27
				followingOutcomes = []graphcache.EdgeAddOutcome{{Accepted: true, Effective: 20}, {Accepted: true, Effective: wantFold}}
			}
			if err := s.ApplyMutation(ctx, add(2, 11)); err != nil {
				t.Fatal(err)
			}
			rejection := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject owned Add")}
			restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Accepted: true, Effective: 11}}, rejection)
			err := s.ApplyMutation(ctx, original)
			restore()
			if !errors.Is(err, rejection) || s.LocalSeq(owners[0]) != 0 {
				t.Fatalf("original rejection = %v, frontier = %d", err, s.LocalSeq(owners[0]))
			}
			firstWAL, err := encodeRelayRecord(s.pendingMutations[owners[0]][1].walOp, 0)
			if err != nil {
				t.Fatal(err)
			}
			rows, err := graphstorage.Rows()
			if err != nil {
				t.Fatal(err)
			}
			checkRows := func(first, second bool) {
				t.Helper()
				if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
					for i, present := range []bool{first, second} {
						row, found, err := rows.GetSource(snap, gen, key, graphstore.SourceID{ContribID: ids[i]})
						if err != nil || found != present || found && row.Weight != []float32{-large, 7}[i] {
							t.Fatalf("Source %d = %+v, found %t, err %v, expected presence %t", i, row, found, err, present)
						}
					}
					if tc.batch {
						row, found, err := rows.GetSource(snap, gen, key, graphstore.SourceID{ContribID: extra})
						if err != nil || found != second || found && row.Weight != 9 {
							t.Fatalf("extra Source = %+v, found %t, err %v, expected presence %t", row, found, err, second)
						}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			checkRows(false, false)
			var secondWAL []byte
			if tc.reject {
				restore := rejectStoredAddStage(t, rt, followingOutcomes, rejection)
				err := s.ApplyMutation(ctx, following)
				restore()
				if !errors.Is(err, rejection) || s.LocalSeq(owners[1]) != 0 || s.publicationFaultCount != 2 {
					t.Fatalf("overlapping rejection = %v, frontier = %d, faults = %d", err, s.LocalSeq(owners[1]), s.publicationFaultCount)
				}
				checkRows(false, false)
				secondWAL, err = encodeRelayRecord(s.pendingMutations[owners[1]][1].walOp, 0)
				if err != nil {
					t.Fatal(err)
				}
				_, err = s.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: 1}})
				if connect.CodeOf(err) != connect.CodeUnavailable {
					t.Fatalf("unscoped reset intersecting both owners = %v", err)
				}
				checkRows(false, false)
				if weight, ok := rt.graph.GetWeight(key.Tail, key.Head); !ok || weight != wantFold {
					t.Fatalf("refused reset changed the applied Edge: %g, %t", weight, ok)
				}
				if tc.originalFirst {
					if err := s.ApplyMutation(ctx, original); err != nil || s.LocalSeq(owners[0]) != 1 ||
						s.LocalSeq(owners[1]) != 0 || s.publicationFaultCount != 1 {
						t.Fatalf("first repair = %v, origins = %d/%d, faults = %d",
							err, s.LocalSeq(owners[0]), s.LocalSeq(owners[1]), s.publicationFaultCount)
					}
					checkRows(true, false)
				}
			}
			if tc.local {
				local := rt.clock.NodeID()
				before := s.LocalSeq(local)
				result, err := s.AddEdge(ctx, following.GetOp().GetAddEdge())
				if err != nil || result.GetEffectiveWeight() != wantFold || s.LocalSeq(local) != before+1 {
					t.Fatalf("public overlapping Add = %v, %v, frontier = %d", result, err, s.LocalSeq(local))
				}
			} else if err := s.ApplyMutation(ctx, following); err != nil || s.LocalSeq(owners[1]) != 1 {
				t.Fatalf("peer committed only its own Add: %v, frontier = %d", err, s.LocalSeq(owners[1]))
			}
			checkRows(tc.originalFirst, true)
			if tc.name == "consecutive successful peers before original repair" {
				thirdOrigin, thirdID := hlc.NodeID{0xd5}, graphcache.ContribID{0xe5}
				third := &pb.Mutation{Origin: thirdOrigin[:], Seq: 1, Hlc: newHLC(now+4, thirdOrigin),
					Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
						Edge: &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: 13}, ContribId: thirdID[:],
					}}}}
				if err := s.ApplyMutation(ctx, third); err != nil || s.LocalSeq(thirdOrigin) != 1 || s.LocalSeq(owners[0]) != 0 {
					t.Fatalf("third owner = %v, frontier %d, original frontier %d", err, s.LocalSeq(thirdOrigin), s.LocalSeq(owners[0]))
				}
				checkRows(false, true)
				if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
					row, found, err := rows.GetSource(snap, gen, key, graphstore.SourceID{ContribID: thirdID})
					if err != nil || !found || row.Weight != 13 {
						t.Fatalf("third durable Source = %+v, present %t, error %v", row, found, err)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				wantFold += 13
			}
			if weight, ok := rt.graph.GetWeight(key.Tail, key.Head); !ok || weight != wantFold {
				t.Fatalf("applied fold with pending and durable Sources = %g, present %t", weight, ok)
			}
			if !tc.originalFirst {
				if s.LocalSeq(owners[0]) != 0 || s.publicationFaultCount != 1 {
					t.Fatalf("independent commit advanced original owner: frontier = %d, faults = %d", s.LocalSeq(owners[0]), s.publicationFaultCount)
				}
				if tc.reopen {
					if err := rt.Close(); err != nil {
						t.Fatal(err)
					}
					rt, s = newStagedGraphFirstVertexRuntime(t, dir)
					checkRows(false, true)
					if s.LocalSeq(owners[0]) != 0 || s.LocalSeq(owners[1]) != 1 {
						t.Fatalf("reopened before repair: origins = %d/%d", s.LocalSeq(owners[0]), s.LocalSeq(owners[1]))
					}
				}
				if err := s.ApplyMutation(ctx, original); err != nil || s.LocalSeq(owners[0]) != 1 || s.publicationFaultCount != 0 {
					t.Fatalf("original owner repair = %v, frontier = %d, faults = %d", err, s.LocalSeq(owners[0]), s.publicationFaultCount)
				}
			}
			checkRows(true, true)
			if err := rt.Close(); err != nil {
				t.Fatal(err)
			}
			rt, s = newStagedGraphFirstVertexRuntime(t, dir)
			checkRows(true, true)
			if result, err := s.GetEdge(ctx, &pb.GetEdgeRequest{Tail: key.Tail, Head: key.Head}); err != nil || result.GetEdge().GetWeight() != wantFold {
				t.Fatalf("reopened Edge = %v, %v", result, err)
			}
			if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
				cut, err := rt.tarp.readCut(snap, gen)
				if err != nil {
					return err
				}
				byReverseRelaySeq := [][]byte{firstWAL, secondWAL}
				if tc.originalFirst {
					byReverseRelaySeq[0], byReverseRelaySeq[1] = byReverseRelaySeq[1], byReverseRelaySeq[0]
				}
				for i, expected := range byReverseRelaySeq {
					if expected == nil {
						continue
					}
					raw, err := snap.Get(tarpEntryKey(gen, cut.last-uint64(i)))
					if err != nil || len(raw) <= sha256.Size || !slices.Equal(raw[sha256.Size:], expected) {
						t.Fatalf("owner %d relay bytes differ after repair: %v", i, err)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestGraphOnlyOverlappingAddsShareNewEdgeHeader(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	rt, s := newStagedGraphFirstVertexRuntime(t, dir)
	key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
	if _, err := s.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: key.Tail}, {Key: key.Head}}}); err != nil {
		t.Fatal(err)
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	old, err := rt.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	checkOldPin := func() {
		t.Helper()
		if err := rows.VerifyNoEdgeRows(ctx, old.Snapshot, old.Generation, key); err != nil {
			t.Fatalf("original pin no longer proves absent Edge: %v", err)
		}
	}
	checkOldPin()
	owners := [2]hlc.NodeID{{0xa1}, {0xa2}}
	ids := [2]graphcache.ContribID{{0xb1}, {0xb2}}
	weights := [2]float32{3, 5}
	wall := rt.clock.Now().WallNs
	deadline := time.Now().Add(time.Hour)
	add := func(i int) *pb.Mutation {
		return &pb.Mutation{
			Origin: owners[i][:], Seq: 1, Hlc: newHLC(wall+int64(i), owners[i]),
			Op: &pb.MutationOp{NoEndpointCreation: i != 0, Op: &pb.MutationOp_AddEdge{
				AddEdge: &pb.AddEdgeRequest{
					Edge:      &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: weights[i], Expiration: timestamppb.New(deadline)},
					ContribId: ids[i][:],
				},
			}},
		}
	}
	original, peer := add(0), add(1)
	rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject initial Edge header and Source")}
	restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Effective: weights[0], Accepted: true}}, rejected)
	err = s.ApplyMutation(ctx, original)
	restore()
	if !errors.Is(err, rejected) || s.LocalSeq(owners[0]) != 0 || s.publicationFaultCount != 1 {
		t.Fatalf("initial Add rejection = %v, frontier=%d faults=%d", err, s.LocalSeq(owners[0]), s.publicationFaultCount)
	}
	if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		return rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, key)
	}); err != nil {
		t.Fatalf("rejected Add left physical Edge rows: %v", err)
	}
	if err := s.ApplyMutation(ctx, peer); err != nil || s.LocalSeq(owners[0]) != 0 ||
		s.LocalSeq(owners[1]) != 1 || s.publicationFaultCount != 1 {
		t.Fatalf("peer Add = %v, frontiers=%d/%d faults=%d", err, s.LocalSeq(owners[0]), s.LocalSeq(owners[1]), s.publicationFaultCount)
	}
	checkOldPin()
	checkCommitted := func(wantOriginal bool) {
		t.Helper()
		if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
			header, found, err := rows.GetEdge(snap, gen, key)
			if err != nil || !found || header != (graphstore.Edge{}) {
				t.Fatalf("shared header = %+v/%t/%v", header, found, err)
			}
			want := map[graphstore.SourceID]graphstore.Source{
				{ContribID: ids[1]}: {Weight: weights[1], HLC: hlcFromProto(peer.Hlc), Expiration: deadline},
			}
			if wantOriginal {
				want[graphstore.SourceID{ContribID: ids[0]}] = graphstore.Source{Weight: weights[0], HLC: hlcFromProto(original.Hlc), Expiration: deadline}
			}
			for row, err := range rows.Sources(ctx, snap, gen, key) {
				expected, found := want[row.ID]
				if err != nil || !found || !row.Source.Equal(expected) {
					t.Fatalf("unexpected committed Source %+v/%v, want %+v", row, err, expected)
				}
				delete(want, row.ID)
			}
			if len(want) != 0 {
				t.Fatalf("missing committed Sources %+v", want)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	checkCommitted(false)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	rt, s = newStagedGraphFirstVertexRuntime(t, dir)
	checkCommitted(false)
	checkWeight := func(want float32) {
		t.Helper()
		got, err := s.GetEdge(ctx, &pb.GetEdgeRequest{Tail: key.Tail, Head: key.Head})
		if err != nil || got.GetEdge().GetWeight() != want {
			t.Fatalf("visible Edge = %v/%v, want weight %g", got, err, want)
		}
	}
	checkWeight(weights[1])
	if s.LocalSeq(owners[0]) != 0 || s.LocalSeq(owners[1]) != 1 {
		t.Fatalf("reopened origin frontiers = %d/%d", s.LocalSeq(owners[0]), s.LocalSeq(owners[1]))
	}
	if err := s.ApplyMutation(ctx, original); err != nil || s.LocalSeq(owners[0]) != 1 || s.LocalSeq(owners[1]) != 1 {
		t.Fatalf("original Add replay = %v, frontiers=%d/%d", err, s.LocalSeq(owners[0]), s.LocalSeq(owners[1]))
	}
	checkCommitted(true)
	checkWeight(weights[0] + weights[1])
}

func TestGraphOnlyDelayedPutAndAddRepairIndependently(t *testing.T) {
	for _, tc := range []struct {
		name     string
		addFirst bool
		reopen   bool
		masksAdd bool
	}{
		{name: "Put first"},
		{name: "Add first", addFirst: true},
		{name: "reopen after Put", reopen: true},
		{name: "mask Add and repair Put first", masksAdd: true},
		{name: "mask Add and repair Add first", masksAdd: true, addFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			directory := t.TempDir()
			rt, service := newStagedGraphFirstVertexRuntime(t, directory)
			const tail, head = "tail", "head"
			key := graphstore.EdgeKey[string]{Tail: tail, Head: head}
			if _, err := service.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: tail, Head: head, Weight: 2}}); err != nil {
				t.Fatal(err)
			}
			addOrigin, putOrigin := hlc.NodeID{0x18}, hlc.NodeID{0x19}
			sourceID := graphcache.ContribID{0x20}
			stamp := rt.clock.Now().WallNs
			add := &pb.Mutation{Origin: addOrigin[:], Seq: 1, Hlc: newHLC(stamp+2, addOrigin), Op: &pb.MutationOp{
				NoEndpointCreation: true, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
					Edge: &pb.Edge{Tail: tail, Head: head, Weight: 7}, ContribId: sourceID[:],
				}},
			}}
			putWall := stamp + 1
			if tc.masksAdd {
				putWall = stamp + 3
			}
			put := &pb.Mutation{Origin: putOrigin[:], Seq: 1, Hlc: newHLC(putWall, putOrigin), Op: &pb.MutationOp{
				NoEndpointCreation: true, Op: &pb.MutationOp_PutEdges{PutEdges: &pb.PutEdgesRequest{
					Edges: []*pb.Edge{nil, {Tail: tail, Head: head, Weight: 5}},
				}},
			}}
			reject := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject original owner")}
			restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Accepted: true, Effective: 9}}, reject)
			err := service.ApplyMutation(ctx, add)
			restore()
			if !errors.Is(err, reject) || service.LocalSeq(addOrigin) != 0 {
				t.Fatalf("original Add = %v, progress %d", err, service.LocalSeq(addOrigin))
			}
			addRecord := pendingEdgeRelayRecord(t, service, addOrigin)
			putEffect, err := newOwnedGraphPutEffectEnvelope(put, []graphcache.PutOutcome{graphcache.PutOutcomeAppliedAndLive})
			if err != nil {
				t.Fatal(err)
			}
			putRecord, err := encodeRelayRecord(putEffect, 0)
			if err != nil {
				t.Fatal(err)
			}
			var priorRelay uint64
			if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				witness, err := rt.TarpBackupWitness(view.Snapshot, view.Generation)
				priorRelay = witness.LocalSeq
				return err
			}); err != nil {
				t.Fatal(err)
			}
			applyPut := func(initial bool, failure error) error {
				t.Helper()
				stage := rt.tarp.stage
				called := false
				rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
					keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
				) error {
					if initial {
						tx, ok := writer.(*graphcache.EdgeResetTransaction[string, *pb.Vertex])
						if !ok || !slices.Equal(tx.Result(), []graphcache.PutOutcome{graphcache.PutOutcomeAppliedAndLive}) {
							t.Fatalf("fresh delayed Put writer = %T, want staged live Reset", writer)
						}
					} else if owners, ok := writer.(graphcache.StoredEdgeResetBatch[string, *pb.Vertex]); !ok || len(owners) != 1 {
						t.Fatalf("retained delayed Put writer = %T, want one exact Reset owner", writer)
					}
					called = true
					if err := stage(ctx, gen, snap, batch, keys, writer); err != nil {
						return err
					}
					return failure
				}
				defer func() { rt.tarp.stage = stage }()
				err := service.ApplyMutation(ctx, put)
				if !called {
					t.Fatalf("delayed Put bypassed the selected writer: %v", err)
				}
				return err
			}
			if !tc.reopen {
				err := applyPut(true, reject)
				if !errors.Is(err, reject) || service.LocalSeq(putOrigin) != 0 {
					t.Fatalf("original Put = %v, progress %d", err, service.LocalSeq(putOrigin))
				}
				if got := pendingEdgeRelayRecord(t, service, putOrigin); !bytes.Equal(got, putRecord) {
					t.Fatal("retained Put changed its wire slot or acceptance")
				}
			}
			rows, err := graphstorage.Rows()
			if err != nil {
				t.Fatal(err)
			}
			check := func(weight float32, hasAdd bool) {
				t.Helper()
				if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
					reset, found, err := rows.GetSource(snap, gen, key, graphstore.SourceID{})
					if err != nil || !found || reset.Weight != weight {
						t.Fatalf("committed reset = %+v, %t, %v, want %g", reset, found, err, weight)
					}
					source, found, err := rows.GetSource(snap, gen, key, graphstore.SourceID{ContribID: sourceID})
					if err != nil || found != hasAdd || found && source.Weight != 7 {
						t.Fatalf("committed Add = %+v, %t, %v, want presence %t", source, found, err, hasAdd)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			check(2, false)
			if tc.addFirst {
				if err := service.ApplyMutation(ctx, add); err != nil || service.LocalSeq(putOrigin) != 0 {
					t.Fatalf("Add repaired ahead of pending Put: %v", err)
				}
				check(2, true)
				_, err := service.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: tail, Head: head, Weight: 80}})
				if connect.CodeOf(err) != connect.CodeUnavailable {
					t.Fatalf("unscoped Put against remaining owner = %v", err)
				}
			}
			if err := applyPut(tc.reopen, nil); err != nil || service.LocalSeq(putOrigin) != 1 {
				t.Fatalf("owned Put = %v, progress %d", err, service.LocalSeq(putOrigin))
			}
			check(5, tc.addFirst && !tc.masksAdd)
			if tc.reopen {
				if err := rt.Close(); err != nil {
					t.Fatal(err)
				}
				rt, service = newStagedGraphFirstVertexRuntime(t, directory)
				check(5, false)
				if service.LocalSeq(addOrigin) != 0 || service.LocalSeq(putOrigin) != 1 {
					t.Fatalf("reopened progress Add/Put %d/%d", service.LocalSeq(addOrigin), service.LocalSeq(putOrigin))
				}
			}
			if err := service.ApplyMutation(ctx, add); err != nil || service.LocalSeq(addOrigin) != 1 {
				t.Fatalf("owned Add = %v, progress %d", err, service.LocalSeq(addOrigin))
			}
			check(5, !tc.masksAdd)
			if err := rt.Close(); err != nil {
				t.Fatal(err)
			}
			rt, service = newStagedGraphFirstVertexRuntime(t, directory)
			ordered := [2][]byte{putRecord, addRecord}
			if tc.addFirst {
				ordered = [2][]byte{addRecord, putRecord}
			}
			if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				for i, want := range ordered {
					assertSelectedEdgeRelayRecord(t, view.Snapshot, view.Generation, priorRelay+uint64(i)+1, want)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			got, err := service.GetEdge(ctx, &pb.GetEdgeRequest{Tail: tail, Head: head})
			want := float32(12)
			if tc.masksAdd {
				want = 5
			}
			if err != nil || got.GetEdge().GetWeight() != want {
				t.Fatalf("reopened Edge = %v, %v, want weight %g", got, err, want)
			}
		})
	}
}

func pendingEdgeRelayRecord(t *testing.T, service *Executor, origin hlc.NodeID) []byte {
	t.Helper()
	pending := service.pendingMutations[origin][1]
	if pending == nil || !pending.applied || pending.walOp == nil {
		t.Fatalf("Origin %x did not retain the original accepted effect", origin)
	}
	raw, err := encodeRelayRecord(pending.walOp, 0)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func assertSelectedEdgeRelayRecord(t *testing.T, snap *tarp.Snapshot, generation, seq uint64, want []byte) {
	t.Helper()
	raw, err := snap.Get(tarpEntryKey(generation, seq))
	if err != nil || len(raw) <= sha256.Size || !bytes.Equal(raw[sha256.Size:], want) {
		t.Fatalf("selected Relay entry %d changed the original accepted effect: %v", seq, err)
	}
}

func TestSelectedGraphOnlyAddRetainsExpiredSourceReplacement(t *testing.T) {
	for _, mode := range []string{"local", "protected peer"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, dir := t.Context(), t.TempDir()
				rt, service := openNamespacedStoredPrefixRuntime(t, dir)
				api := service.Public()
				if _, err := api.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "tail", Head: "head", Weight: 1}}); err != nil {
					t.Fatal(err)
				}
				if !rt.graph.UsesSettledUnprojectedEdgeHeaders() {
					t.Fatal("fixture did not select durable Edge topology")
				}
				id, survivor := graphcache.ContribID{0xb1}, graphcache.ContribID{0xb2}
				ends := &pb.GetEdgeRequest{Tail: "tail", Head: "head"}
				deadline := time.Now().Add(time.Minute)
				add := func(id graphcache.ContribID, weight float32, expiry *timestamppb.Timestamp) *pb.AddEdgeRequest {
					return &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: ends.Tail, Head: ends.Head, Weight: weight, Expiration: expiry}, ContribId: id[:]}
				}
				for _, seed := range []*pb.AddEdgeRequest{add(id, 2, timestamppb.New(deadline)), add(survivor, 3, nil)} {
					if _, err := api.AddEdge(ctx, seed); err != nil {
						t.Fatal(err)
					}
				}
				time.Sleep(time.Until(deadline))
				if got, err := api.GetEdge(ctx, ends); err != nil || got.GetEdge().GetWeight() != 4 {
					t.Fatalf("weight after original Source expired = %v/%v", got, err)
				}
				key := graphstore.EdgeKey[string]{Tail: keyspace.DataPrefix + ends.Tail, Head: keyspace.DataPrefix + ends.Head}
				rows, err := graphstorage.Rows()
				if err != nil {
					t.Fatal(err)
				}
				old, err := rt.GraphStore().Read()
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = old.Close() }()
				idRow := graphstore.SourceID{ContribID: id}
				original, found, err := rows.GetSource(old.Snapshot, old.Generation, key, idRow)
				if err != nil || !found || original.Weight != 2 || !original.Expiration.Equal(deadline) {
					t.Fatalf("expired Source must still have a selected row: %+v/%t/%v", original, found, err)
				}
				checkSources := func(view *graphstore.ReadView, want graphstore.Source, order []graphcache.ContribID) {
					t.Helper()
					got, found, err := rows.GetSource(view.Snapshot, view.Generation, key, idRow)
					if err != nil || !found || !got.Equal(want) {
						t.Fatalf("selected Source = %+v/%t/%v, want %+v", got, found, err, want)
					}
					header, found, err := rows.GetEdge(view.Snapshot, view.Generation, key)
					if err != nil || !found {
						t.Fatalf("selected Edge header = %+v/%t/%v", header, found, err)
					}
					var ids []graphcache.ContribID
					err = rows.VisitOrderedEdgeSources(ctx, view, key, header, func(id graphstore.SourceID, _ graphstore.Source) error {
						ids = append(ids, id.ContribID)
						return nil
					})
					if err != nil || !slices.Equal(ids, order) {
						t.Fatalf("selected Source order = %v/%v, want %v", ids, err, order)
					}
				}
				oldOrder := []graphcache.ContribID{{}, id, survivor}
				newOrder := []graphcache.ContribID{{}, survivor, id}
				checkSources(old, original, oldOrder)
				priorRelay, err := rt.TarpBackupWitness(old.Snapshot, old.Generation)
				if err != nil {
					t.Fatal(err)
				}

				origin := rt.clock.NodeID()
				request := add(id, 7, timestamppb.New(time.Now().Add(time.Hour)))
				var peerMutation *pb.Mutation
				if mode == "protected peer" {
					origin = hlc.NodeID{0xb3}
					peerAdd := proto.CloneOf(request)
					peerAdd.Edge.Tail, peerAdd.Edge.Head = key.Tail, key.Head
					peerMutation = &pb.Mutation{Origin: origin[:], Seq: 1, Hlc: newHLC(rt.clock.Now().WallNs, origin), NamespaceFormat: keyspace.Version,
						Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdge{AddEdge: peerAdd}}}
				}
				priorSeq := requireCommittedOriginSequence(t, service, origin)
				refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse selected replacement")}
				restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Accepted: true, Effective: 11}}, refusal)
				if peerMutation == nil {
					_, err = api.AddEdge(ctx, request)
				} else {
					err = retainPeerGraphOriginalForTest(t, service, peerMutation)
				}
				restore()
				if !errors.Is(err, refusal) || requireCommittedOriginSequence(t, service, origin) != priorSeq ||
					rt.GraphStore().CommittedRevision() != old.Revision {
					t.Fatalf("original replacement refusal advanced the selected cut: %v", err)
				}
				var effect *graphAddEffectEnvelope
				if peerMutation == nil {
					if service.pendingLocalMutation != nil || service.publicationFaultCount != 0 || rt.graph.ResidentEdgeCount() != 0 {
						t.Fatal("refused local replacement left an applied owner")
					}
					if got, err := api.GetEdge(ctx, ends); err != nil || got.GetEdge().GetWeight() != 4 {
						t.Fatalf("refused replacement changed the live fold: %v/%v", got, err)
					}
					if retry, err := api.AddEdge(ctx, request); err != nil || retry.GetEffectiveWeight() != 11 {
						t.Fatalf("fresh replacement retry = %v/%v", retry, err)
					}
					entries := mustRetainedPayloads(t, rt.log)
					effect, _ = entries[len(entries)-1].Op.(*graphAddEffectEnvelope)
				} else {
					pending := service.pendingMutations[origin][priorSeq+1]
					if pending == nil || !pending.applied || !pending.faulted {
						t.Fatalf("peer replacement lost its retained effect: %+v", pending)
					}
					effect, _ = pending.walOp.(*graphAddEffectEnvelope)
					if effect == nil || effect.ownedRows == nil || !effect.ownedRows.RequiresIsolatedStorage() {
						t.Fatalf("peer replacement lost its scoped Source owner: %+v", effect)
					}
					write := rt.tarp.stage
					rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
						if writer != effect.ownedRows {
							t.Fatal("repair used a different Source writer")
						}
						return write(ctx, gen, snap, batch, keys, writer)
					}
					for range 2 {
						if err := service.ApplyMutation(ctx, peerMutation); err != nil {
							t.Fatal(err)
						}
					}
					rt.tarp.stage = write
				}
				if effect == nil || !slices.Equal(effect.AcceptedIndexes, []uint32{0}) {
					t.Fatalf("replacement lost its aligned relay effect: %+v", effect)
				}
				rawEffect, err := encodeRelayRecord(effect, 0)
				if err != nil {
					t.Fatal(err)
				}
				replacement := graphstore.Source{Weight: 7, Expiration: request.Edge.Expiration.AsTime(), HLC: hlcFromProto(effect.GraphMutation().GetHlc())}
				checkSelected := func() {
					t.Helper()
					if seq := requireCommittedOriginSequence(t, service, origin); seq != priorSeq+1 || service.publicationFaultCount != 0 {
						t.Fatalf("repaired Origin sequence = %d, want %d, faults = %d", seq, priorSeq+1, service.publicationFaultCount)
					}
					if got, err := service.Public().GetEdge(ctx, ends); err != nil || got.GetEdge().GetWeight() != 11 {
						t.Fatalf("repaired Edge = %v/%v", got, err)
					}
					if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
						checkSources(view, replacement, newOrder)
						relay, err := rt.TarpBackupWitness(view.Snapshot, view.Generation)
						if err != nil || relay.LocalSeq != priorRelay.LocalSeq+1 {
							t.Fatalf("replacement relay = %+v/%v, before %+v", relay, err, priorRelay)
						}
						raw, err := view.Snapshot.Get(tarpEntryKey(view.Generation, relay.LocalSeq))
						if err != nil || len(raw) <= sha256.Size || !bytes.Equal(raw[sha256.Size:], rawEffect) {
							t.Fatalf("relay did not preserve the original accepted Add bytes: %v", err)
						}
						return view.Rows().VerifyGraphMetadata(ctx)
					}); err != nil {
						t.Fatal(err)
					}
				}
				checkSelected()
				checkSources(old, original, oldOrder)
				if relay, err := rt.TarpBackupWitness(old.Snapshot, old.Generation); err != nil || relay != priorRelay {
					t.Fatalf("old pin acquired repaired relay: %+v/%v", relay, err)
				}
				if err := errors.Join(old.Close(), rt.Close()); err != nil {
					t.Fatal(err)
				}
				rt, service = openNamespacedStoredPrefixRuntime(t, dir)
				checkSelected()
			})
		})
	}
}

func TestSelectedGraphOnlyAddRollsBackClosedWAL(t *testing.T) {
	ctx := t.Context()
	rt, service := openNamespacedStoredPrefixRuntime(t, t.TempDir())
	api := service.Public()
	ends := &pb.GetEdgeRequest{Tail: "tail", Head: "head"}
	if _, err := api.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: ends.Tail, Head: ends.Head, Weight: 2}}); err != nil {
		t.Fatal(err)
	}
	if !rt.graph.UsesSettledUnprojectedEdgeHeaders() {
		t.Fatal("fixture did not select durable Edge topology")
	}
	revision := rt.GraphStore().CommittedRevision()
	local, peer := rt.clock.NodeID(), hlc.NodeID{0xb4}
	localSeq := requireCommittedOriginSequence(t, service, local)
	if err := rt.log.Close(); err != nil {
		t.Fatal(err)
	}
	id := graphcache.ContribID{0xb5}
	request := &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: ends.Tail, Head: ends.Head, Weight: 7}, ContribId: id[:]}
	if got, err := api.AddEdge(ctx, request); got != nil || connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, mutationlog.ErrClosed) {
		t.Fatalf("local Add against closed WAL = %v/%v", got, err)
	}
	request.Edge.Tail, request.Edge.Head = keyspace.DataPrefix+ends.Tail, keyspace.DataPrefix+ends.Head
	mutation := &pb.Mutation{Origin: peer[:], Seq: 1, Hlc: newHLC(rt.clock.Now().WallNs, peer), NamespaceFormat: keyspace.Version,
		Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdge{AddEdge: request}}}
	if err := service.ApplyMutation(ctx, mutation); !errors.Is(err, mutationlog.ErrClosed) {
		t.Fatalf("peer Add against closed WAL = %v", err)
	}
	if pending := service.pendingMutations[peer][1]; pending != nil && (pending.applied || pending.faulted || pending.walOp != nil) {
		t.Fatalf("closed WAL created a peer repair owner: %+v", pending)
	}
	if service.pendingLocalMutation != nil || service.publicationFaultCount != 0 || service.receiptCommitFaulted ||
		requireCommittedOriginSequence(t, service, local) != localSeq || requireCommittedOriginSequence(t, service, peer) != 0 ||
		rt.GraphStore().CommittedRevision() != revision {
		t.Fatal("closed WAL retained an Add or changed its selected cut")
	}
	if weight, found := rt.graph.GetWeight(request.Edge.Tail, request.Edge.Head); !found || weight != 2 {
		t.Fatalf("applied Edge after closed WAL = %g/%t", weight, found)
	}
}

func TestGraphOnlyOverlappingAddOwnsExpiredRenewal(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	rt, s := newStagedGraphFirstVertexRuntime(t, dir)
	key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
	if _, err := s.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: 2}}); err != nil {
		t.Fatal(err)
	}
	origins := [3]hlc.NodeID{{0x41}, {0x42}, {0x43}}
	expiringID, pendingID := graphcache.ContribID{0x51}, graphcache.ContribID{0x52}
	stamp := rt.clock.Now().WallNs
	add := func(i int, id graphcache.ContribID, weight float32, expiration *timestamppb.Timestamp) *pb.Mutation {
		return &pb.Mutation{Origin: origins[i][:], Seq: 1, Hlc: newHLC(stamp+int64(i)+1, origins[i]),
			Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdge{
				AddEdge: &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: weight, Expiration: expiration}, ContribId: id[:]},
			}}}
	}
	deadline := time.Now().Add(time.Second)
	old := add(0, expiringID, 5, timestamppb.New(deadline))
	if err := s.ApplyMutation(ctx, old); err != nil {
		t.Fatal(err)
	}
	pending := add(1, pendingID, 7, nil)
	rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject independent Add")}
	restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Accepted: true, Effective: 14}}, rejected)
	err := s.ApplyMutation(ctx, pending)
	restore()
	if !errors.Is(err, rejected) || s.LocalSeq(origins[1]) != 0 {
		t.Fatalf("original Add rejection = %v, frontier=%d", err, s.LocalSeq(origins[1]))
	}
	expiry := time.NewTimer(time.Until(deadline))
	defer expiry.Stop()
	select {
	case <-expiry.C:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	renewal := add(2, expiringID, 13, nil)
	if err := s.ApplyMutation(ctx, renewal); err != nil || s.LocalSeq(origins[2]) != 1 || s.LocalSeq(origins[1]) != 0 {
		t.Fatalf("renewal while original pending = %v, frontiers=%d/%d", err, s.LocalSeq(origins[1]), s.LocalSeq(origins[2]))
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	checkCommitted := func(wantOriginal bool) {
		t.Helper()
		if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			row, found, err := rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{ContribID: expiringID})
			want := graphstore.Source{Weight: 13, HLC: hlcFromProto(renewal.Hlc)}
			if err != nil || !found || !row.Equal(want) {
				t.Fatalf("renewed Source = %+v/%t/%v, want %+v", row, found, err, want)
			}
			row, found, err = rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{ContribID: pendingID})
			want = graphstore.Source{Weight: 7, HLC: hlcFromProto(pending.Hlc)}
			if err != nil || found != wantOriginal || found && !row.Equal(want) {
				t.Fatalf("original Source after renewal = %+v/%t/%v, want %+v/%t", row, found, err, want, wantOriginal)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	checkCommitted(false)
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	rt, s = newStagedGraphFirstVertexRuntime(t, dir)
	checkCommitted(false)
	edge := &pb.GetEdgeRequest{Tail: key.Tail, Head: key.Head}
	if got, err := s.GetEdge(ctx, edge); err != nil || got.GetEdge().GetWeight() != 15 {
		t.Fatalf("reopened renewal = %v/%v, want weight 15", got, err)
	}
	if err := s.ApplyMutation(ctx, pending); err != nil || s.LocalSeq(origins[1]) != 1 {
		t.Fatalf("replayed original Add = %v, frontier=%d", err, s.LocalSeq(origins[1]))
	}
	checkCommitted(true)
	if got, err := s.GetEdge(ctx, edge); err != nil || got.GetEdge().GetWeight() != 22 {
		t.Fatalf("Edge after original replay = %v/%v, want weight 22", got, err)
	}
}

func TestGraphOnlyMaskedAddAndDeleteRepairAfterD4Expiry(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		deleteFirst, survivor bool
	}{
		{name: "Add first with survivor", survivor: true},
		{name: "Delete first with survivor", deleteFirst: true, survivor: true},
		{name: "Add first with no survivor"},
		{name: "Delete first with no survivor", deleteFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			rt, s := newStagedGraphFirstVertexRuntime(t, dir)
			s.WithTombstoneTTL(time.Hour)
			if !tc.survivor {
				graphcache.EnableStorageKeyPrefixIndex(rt.graph)
			}
			key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
			if _, err := s.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: 2}}); err != nil {
				t.Fatal(err)
			}
			wall := rt.clock.Now().WallNs
			origins := [3]hlc.NodeID{{0x31}, {0x32}, {0x33}}
			older, survivor := graphcache.ContribID{0x21}, graphcache.ContribID{0x23}
			add := func(origin int, id graphcache.ContribID, weight float32) *pb.Mutation {
				return &pb.Mutation{Origin: origins[origin][:], Seq: 1, Hlc: newHLC(wall+int64(origin)+1, origins[origin]),
					Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdge{
						AddEdge: &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: weight}, ContribId: id[:]},
					}}}
			}
			kept := add(2, survivor, 3)
			var keptFrontier uint64
			effective := float32(9)
			if tc.survivor {
				if err := s.ApplyMutation(ctx, kept); err != nil {
					t.Fatal(err)
				}
				effective, keptFrontier = 12, 1
			}
			old, err := rt.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = old.Close() }()
			original := add(0, older, 7)
			rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject WAL")}
			restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Effective: effective, Accepted: true}}, rejected)
			err = s.ApplyMutation(ctx, original)
			restore()
			if !errors.Is(err, rejected) || s.LocalSeq(origins[0]) != 0 {
				t.Fatalf("initial Add = %v, frontier=%d", err, s.LocalSeq(origins[0]))
			}

			deadline := time.Now().Add(time.Second)
			deletion := &pb.Mutation{Origin: origins[1][:], Seq: 1, Hlc: newHLC(wall+2, origins[1]),
				TombstoneExpiration: timestamppb.New(deadline), Op: &pb.MutationOp{Op: &pb.MutationOp_DeleteEdge{
					DeleteEdge: &pb.DeleteEdgeRequest{Tail: key.Tail, Head: key.Head},
				}}}
			stage := rt.tarp.stage
			rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
				if _, ok := writer.(*graphcache.EdgeResetTransaction[string, *pb.Vertex]); !ok {
					t.Fatalf("fresh masking Delete writer = %T, want staged Reset", writer)
				}
				if err := stage(ctx, gen, snap, batch, keys, writer); err != nil {
					return err
				}
				return rejected
			}
			err = s.ApplyMutation(ctx, deletion)
			rt.tarp.stage = stage
			if !errors.Is(err, rejected) || s.LocalSeq(origins[1]) != 0 || s.publicationFaultCount != 2 {
				t.Fatalf("initial Delete = %v, frontier=%d faults=%d", err, s.LocalSeq(origins[1]), s.publicationFaultCount)
			}
			if weight, ok := rt.graph.GetWeight(key.Tail, key.Head); ok != tc.survivor || ok && weight != 3 || !ok && rt.graph.EdgeCount() != 0 {
				t.Fatalf("applied deletion = %g/%t, applied topology=%d, want survivor=%t", weight, ok, rt.graph.EdgeCount(), tc.survivor)
			}
			var wal [2][]byte
			for i := range wal {
				wal[i] = pendingEdgeRelayRecord(t, s, origins[i])
			}

			expiry := time.NewTimer(time.Until(deadline))
			defer expiry.Stop()
			select {
			case <-expiry.C:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if time.Now().Before(deadline) {
				t.Fatal("D4 is still live before repair")
			}
			rows, err := graphstorage.Rows()
			if err != nil {
				t.Fatal(err)
			}
			floorKey := graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: key.Tail, Head: key.Head}
			check := func(published [2]bool, last int) {
				t.Helper()
				if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
					floor, found, err := rows.GetFloor(snap, gen, floorKey)
					if err != nil || found != published[1] ||
						found && (floor.HLC != hlcFromProto(deletion.Hlc) || !floor.Expiration.Equal(deadline)) {
						t.Fatalf("original D4 bytes = %+v/%t/%v, want present=%t", floor, found, err, published[1])
					}
					if !tc.survivor && published[1] {
						if err := rows.VerifyNoEdgeRows(ctx, snap, gen, key); err != nil {
							t.Fatalf("terminal Delete retained graph rows: %v", err)
						}
					}
					for _, claim := range []struct {
						id      graphstore.SourceID
						present bool
						source  graphstore.Source
					}{
						{id: graphstore.SourceID{ContribID: older}, present: published[0] && !published[1], source: graphstore.Source{Weight: 7, HLC: hlcFromProto(original.Hlc)}},
						{id: graphstore.SourceID{ContribID: survivor}, present: tc.survivor, source: graphstore.Source{Weight: 3, HLC: hlcFromProto(kept.Hlc)}},
					} {
						got, found, err := rows.GetSource(snap, gen, key, claim.id)
						if err != nil || found != claim.present || found && !got.Equal(claim.source) {
							t.Fatalf("committed Source %x = %+v/%t/%v, want %+v/%t", claim.id.ContribID, got, found, err, claim.source, claim.present)
						}
					}
					if last >= 0 {
						cut, err := rt.tarp.readCut(snap, gen)
						if err != nil {
							return err
						}
						assertSelectedEdgeRelayRecord(t, snap, gen, cut.last, wal[last])
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				wantFaults := 2
				for i, durable := range published {
					var want uint64
					if durable {
						want = 1
						wantFaults--
					}
					if got := s.LocalSeq(origins[i]); got != want {
						t.Fatalf("owner %d frontier=%d, want %d", i, got, want)
					}
				}
				if s.publicationFaultCount != wantFaults || s.LocalSeq(origins[2]) != keptFrontier {
					t.Fatalf("repair changed unrelated frontier or fault count: survivor=%d faults=%d want=%d",
						s.LocalSeq(origins[2]), s.publicationFaultCount, wantFaults)
				}
			}
			order := [2]int{0, 1}
			if tc.deleteFirst {
				order = [2]int{1, 0}
			}
			mutations := [2]*pb.Mutation{original, deletion}
			var published [2]bool
			check(published, -1)
			if !tc.survivor {
				checkDetachedEdgeThirdWrites(t, rt, s, key, original, deletion, kept)
				check(published, -1)
			}
			repairedDelete := false
			repairStage := func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
				if owners, ok := writer.(graphcache.StoredEdgeResetBatch[string, *pb.Vertex]); !ok || len(owners) != 1 {
					t.Fatalf("retained masking Delete writer = %T, want one exact Reset owner", writer)
				}
				repairedDelete = true
				return stage(ctx, gen, snap, batch, keys, writer)
			}
			for _, i := range order {
				if i == 1 {
					rt.tarp.stage = repairStage
				}
				err := s.ApplyMutation(ctx, mutations[i])
				rt.tarp.stage = stage
				if err != nil {
					t.Fatalf("repair owner %d after its D4 deadline: %v", i, err)
				}
				published[i] = true
				check(published, i)
				if !tc.survivor && (!published[0] || !published[1]) {
					checkDetachedEdgeThirdWrites(t, rt, s, key, original, deletion, kept)
					check(published, -1)
				}
			}
			if !repairedDelete {
				t.Fatal("retained Delete bypassed the exact writer")
			}
			if _, found, err := rows.GetEdge(old.Snapshot, old.Generation, key); err != nil || !found {
				t.Fatalf("old pinned Edge = present %t/%v", found, err)
			}
			if source, found, err := rows.GetSource(old.Snapshot, old.Generation, key, graphstore.SourceID{}); err != nil || !found || source.Weight != 2 {
				t.Fatalf("old pinned reset Source = %+v/%t/%v", source, found, err)
			}
			if err := old.Close(); err != nil {
				t.Fatal(err)
			}
			edge := &pb.GetEdgeRequest{Tail: key.Tail, Head: key.Head}
			got, err := s.GetEdge(ctx, edge)
			if tc.survivor {
				if err != nil || got.GetEdge().GetWeight() != 3 {
					t.Fatalf("Edge after both repairs = %+v/%v, want the newer survivor", got, err)
				}
				return
			}
			if connect.CodeOf(err) != connect.CodeNotFound {
				t.Fatalf("terminal Edge after both repairs = %+v/%v", got, err)
			}
			frontier, revision := s.LocalSeq(rt.NodeID()), rt.GraphStore().CommittedRevision()
			prefix, err := s.DeleteEdgesByPrefix(ctx, &pb.DeleteEdgesByPrefixRequest{TailPrefix: key.Tail})
			if err != nil || prefix == nil || prefix.GetDeleted() != 0 ||
				s.LocalSeq(rt.NodeID()) != frontier || rt.GraphStore().CommittedRevision() != revision {
				t.Fatalf("prefix Delete after both repairs must be a durable no-op: %+v/%v", prefix, err)
			}
			if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				matches, err := rt.graph.MatchesCleanStorageGeneration(ctx, rows, view)
				if err != nil || !matches {
					t.Fatalf("completed terminal owners still block the clean cut: %t/%v", matches, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := rt.Close(); err != nil {
				t.Fatal(err)
			}
			_, s = newStagedGraphFirstVertexRuntime(t, dir)
			if got, err := s.GetEdge(ctx, edge); connect.CodeOf(err) != connect.CodeNotFound || s.LocalSeq(origins[0]) != 1 || s.LocalSeq(origins[1]) != 1 {
				t.Fatalf("terminal Edge reopened = %+v/%v, frontiers=%d/%d", got, err, s.LocalSeq(origins[0]), s.LocalSeq(origins[1]))
			}
		})
	}
}

func checkDetachedEdgeThirdWrites(t *testing.T, rt *ServingRuntime, s *Executor, key graphstore.EdgeKey[string], original, deletion, peerAdd *pb.Mutation) {
	t.Helper()
	ctx := t.Context()
	edge := &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: 5}
	wantBlocked := func(name string, err error) {
		t.Helper()
		if connect.CodeOf(err) != connect.CodeUnavailable {
			t.Fatalf("%s on detached Edge = %v, want Unavailable", name, err)
		}
	}
	_, err := s.AddEdge(ctx, &pb.AddEdgeRequest{Edge: edge})
	wantBlocked("local Add", err)
	_, err = s.PutEdge(ctx, &pb.PutEdgeRequest{Edge: edge})
	wantBlocked("local Put", err)
	_, err = s.DeleteEdge(ctx, &pb.DeleteEdgeRequest{Tail: key.Tail, Head: key.Head})
	wantBlocked("local Edge Delete", err)
	_, err = s.DeleteVertex(ctx, &pb.DeleteVertexRequest{Key: key.Tail})
	wantBlocked("local endpoint Delete", err)
	_, err = s.DeleteEdgeContribution(ctx, &pb.DeleteEdgeContributionRequest{
		Tail: key.Tail, Head: key.Head, ContribId: original.GetOp().GetAddEdge().GetContribId(),
	})
	wantBlocked("local contribution Delete", err)
	// A detached owner still prevents the prefix path from certifying its
	// candidate order, even after the terminal Delete reached the WAL.
	frontier, revision := s.LocalSeq(rt.NodeID()), rt.GraphStore().CommittedRevision()
	prefix, err := s.DeleteEdgesByPrefix(ctx, &pb.DeleteEdgesByPrefixRequest{TailPrefix: key.Tail})
	if prefix != nil || connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, graphcache.ErrStoredEdgePrefixOrder) ||
		s.LocalSeq(rt.NodeID()) != frontier || rt.GraphStore().CommittedRevision() != revision {
		t.Fatalf("prefix Delete with detached ownership must refuse before publication: %+v/%v", prefix, err)
	}
	remotePut, remoteDelete := hlc.NodeID{0x41}, hlc.NodeID{0x42}
	stamp := peerAdd.GetHlc().GetWallNs()
	peerPut := &pb.Mutation{Origin: remotePut[:], Seq: 1, Hlc: newHLC(stamp+1, remotePut), Op: &pb.MutationOp{
		NoEndpointCreation: true, Op: &pb.MutationOp_PutEdge{PutEdge: &pb.PutEdgeRequest{Edge: edge}},
	}}
	peerDelete := &pb.Mutation{Origin: remoteDelete[:], Seq: 1, Hlc: newHLC(stamp+2, remoteDelete),
		TombstoneExpiration: timestamppb.New(time.Unix(0, stamp).Add(time.Hour / 2)), Op: &pb.MutationOp{
			Op: &pb.MutationOp_DeleteEdge{DeleteEdge: &pb.DeleteEdgeRequest{Tail: key.Tail, Head: key.Head}},
		}}
	for _, peer := range []*pb.Mutation{peerAdd, peerPut, peerDelete} {
		wantBlocked("new peer operation", s.ApplyMutation(ctx, peer))
		if seq := s.LocalSeq(hlc.NodeID(peer.Origin)); seq != 0 {
			t.Fatalf("third peer origin advanced to %d", seq)
		}
	}
	initial := &initialTarpGraphSnapshot{header: &pb.SnapshotHeader{
		CutoffHlc: peerAdd.GetHlc(),
		CutoffSeqPerOrigin: map[string]uint64{
			hex.EncodeToString(original.GetOrigin()): original.GetSeq(),
			hex.EncodeToString(deletion.GetOrigin()): deletion.GetSeq(),
		},
	}}
	finish, err := s.beginSnapshotInstallChecked(ctx, func() error { return nil }, initial)
	if finish != nil {
		_ = finish(false)
	}
	if finish != nil || connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("covering GraphOnly Snapshot on detached Edge = %v, want FailedPrecondition", err)
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		matches, err := rt.graph.MatchesCleanStorageGeneration(ctx, rows, view)
		if err != nil || matches {
			t.Fatalf("detached Edge certified a clean generation: %t/%v", matches, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestGraphOnlyDelayedBarrierAndDeleteOwnOnlyCommittedRows(t *testing.T) {
	for _, deleting := range []bool{false, true} {
		t.Run(fmt.Sprintf("delete=%t", deleting), func(t *testing.T) {
			ctx := t.Context()
			directory := t.TempDir()
			rt, service := newStagedGraphFirstVertexRuntime(t, directory)
			service.WithTombstoneTTL(time.Hour)
			const tail, head = "tail", "head"
			key := graphstore.EdgeKey[string]{Tail: tail, Head: head}
			if _, err := service.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: tail, Head: head, Weight: 2}}); err != nil {
				t.Fatal(err)
			}
			stamp := rt.clock.Now().WallNs
			owners := [3]hlc.NodeID{{0x26}, {0x27}, {0x28}}
			ids := [2]graphcache.ContribID{{0x21}, {0x22}}
			add := func(i int, weight float32) *pb.Mutation {
				return &pb.Mutation{Origin: owners[i][:], Seq: 1, Hlc: newHLC(stamp+int64(i)+2, owners[i]), Op: &pb.MutationOp{
					NoEndpointCreation: true, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
						Edge: &pb.Edge{Tail: tail, Head: head, Weight: weight}, ContribId: ids[i][:],
					}},
				}}
			}
			if err := service.ApplyMutation(ctx, add(1, 3)); err != nil {
				t.Fatal(err)
			}
			reject := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject original Add")}
			restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Accepted: true, Effective: 12}}, reject)
			err := service.ApplyMutation(ctx, add(0, 7))
			restore()
			if !errors.Is(err, reject) {
				t.Fatalf("initial Add = %v", err)
			}
			reset := &pb.Mutation{Origin: owners[2][:], Seq: 1, Hlc: newHLC(stamp+1, owners[2])}
			floorKey := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: tail, Head: head}
			var deadline time.Time
			if deleting {
				deadline = time.Unix(0, stamp+1).Add(time.Minute)
				reset.TombstoneExpiration = timestamppb.New(deadline)
				reset.Op = &pb.MutationOp{Op: &pb.MutationOp_DeleteEdge{DeleteEdge: &pb.DeleteEdgeRequest{Tail: tail, Head: head}}}
				floorKey.Kind = graphstore.EdgeTombstone
			} else {
				reset.Op = &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_PutEdge{PutEdge: &pb.PutEdgeRequest{
					Edge: &pb.Edge{Tail: tail, Head: head, Weight: 99, Expiration: timestamppb.New(time.Unix(0, stamp).Add(-time.Second))},
				}}}
			}
			stage := rt.tarp.stage
			attempts := 0
			rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
				if _, ok := writer.(*graphcache.EdgeResetTransaction[string, *pb.Vertex]); !ok {
					t.Fatalf("fresh terminal peer writer = %T, want staged Reset", writer)
				}
				if err := stage(ctx, gen, snap, batch, keys, writer); err != nil {
					return err
				}
				attempts++
				if attempts == 1 {
					return graphcache.ErrStoredEdgeResetPreimage
				}
				return nil
			}
			revision := rt.GraphStore().CommittedRevision()
			err = service.ApplyMutation(ctx, reset)
			queued := service.pendingMutations[owners[2]][1]
			if !errors.Is(err, graphcache.ErrStoredEdgeResetPreimage) || attempts != 1 || queued == nil || queued.applied || queued.walOp != nil ||
				service.LocalSeq(owners[2]) != 0 || service.publicationFaultCount != 1 || rt.GraphStore().CommittedRevision() != revision {
				t.Fatalf("preimage failure did not leave only the original Add pending: %v, reset=%+v, attempts=%d", err, queued, attempts)
			}
			if weight, found := rt.graph.GetWeight(tail, head); !found || weight != 12 {
				t.Fatalf("aborted terminal operation changed the applied Add weight: %g/%t", weight, found)
			}
			if err := service.ApplyMutation(ctx, reset); err != nil || service.LocalSeq(owners[2]) != 1 || service.LocalSeq(owners[0]) != 0 {
				t.Fatalf("scoped reset = %v, reset and Add frontiers %d/%d", err, service.LocalSeq(owners[2]), service.LocalSeq(owners[0]))
			}
			rt.tarp.stage = stage
			if attempts != 2 {
				t.Fatalf("terminal retry did not stage a fresh plan: attempts=%d", attempts)
			}
			rows, err := graphstorage.Rows()
			if err != nil {
				t.Fatal(err)
			}
			if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
				floor, found, err := rows.GetFloor(snap, gen, floorKey)
				if err != nil || !found || floor.HLC != hlcFromProto(reset.Hlc) || !floor.Expiration.Equal(deadline) {
					t.Fatalf("durable reset floor = %+v, %t, %v", floor, found, err)
				}
				for _, id := range []graphstore.SourceID{{}, {ContribID: ids[0]}} {
					if row, found, err := rows.GetSource(snap, gen, key, id); err != nil || found {
						t.Fatalf("removed or pending Source = %+v, %t, %v", row, found, err)
					}
				}
				if row, found, err := rows.GetSource(snap, gen, key, graphstore.SourceID{ContribID: ids[1]}); err != nil || !found || row.Weight != 3 {
					t.Fatalf("committed survivor = %+v, %t, %v", row, found, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := service.ApplyMutation(ctx, add(0, 7)); err != nil || service.LocalSeq(owners[0]) != 1 {
				t.Fatalf("repair Add after scoped reset = %v", err)
			}
			if err := rt.Close(); err != nil {
				t.Fatal(err)
			}
			_, service = newStagedGraphFirstVertexRuntime(t, directory)
			got, err := service.GetEdge(ctx, &pb.GetEdgeRequest{Tail: tail, Head: head})
			if err != nil || got.GetEdge().GetWeight() != 10 {
				t.Fatalf("reopened survivors = %v, %v", got, err)
			}
		})
	}
}

func TestGraphOnlyOverlappingMixedAddKeepsExactWALSlots(t *testing.T) {
	for _, tc := range []struct {
		name    string
		expired bool
	}{
		{name: "duplicate and new Source"},
		{name: "duplicate and born-expired Source", expired: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			rt, s := newStagedGraphFirstVertexRuntime(t, dir)
			key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
			const large = 1 << 30
			if _, err := s.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: large}}); err != nil {
				t.Fatal(err)
			}
			owner, foreign, seedOrigin := hlc.NodeID{0xa1}, hlc.NodeID{0xa2}, hlc.NodeID{0xa3}
			x, y, z := graphcache.ContribID{0xb1}, graphcache.ContribID{0xb2}, graphcache.ContribID{0xb3}
			now := rt.clock.Now().WallNs
			peerAdd := func(origin hlc.NodeID, at int64, id graphcache.ContribID, weight float32) *pb.Mutation {
				return &pb.Mutation{
					Origin: origin[:], Seq: 1, Hlc: newHLC(at, origin),
					Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
						Edge: &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: weight}, ContribId: id[:],
					}}},
				}
			}
			// A late committed Source makes the exact applied fold observable
			// even with X and Y rounding differently from the stored sum.
			if err := s.ApplyMutation(ctx, peerAdd(seedOrigin, now+3, z, 11)); err != nil {
				t.Fatal(err)
			}
			original := peerAdd(owner, now+1, x, -large)
			following := peerAdd(foreign, now+2, y, 7)
			yEdge := following.GetOp().GetAddEdge().GetEdge()
			if tc.expired {
				yEdge.Expiration = timestamppb.New(time.Unix(0, now).Add(-time.Minute))
			}
			following.Op = &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdges{AddEdges: &pb.AddEdgesRequest{
				Edges:      []*pb.Edge{nil, {Tail: key.Tail, Head: key.Head, Weight: 99}, yEdge},
				ContribIds: [][]byte{nil, x[:], y[:]},
			}}}
			wantAccepted := []uint32{2}
			rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject original Edge Add")}
			restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Accepted: true, Effective: 11}}, rejected)
			err := s.ApplyMutation(ctx, original)
			restore()
			if !errors.Is(err, rejected) || s.LocalSeq(owner) != 0 {
				t.Fatalf("owner rejection = %v, frontier = %d", err, s.LocalSeq(owner))
			}
			pendingOwner := s.pendingMutations[owner][1]
			if pendingOwner == nil || !pendingOwner.applied {
				t.Fatal("original owner lost its applied pending effect")
			}
			ownerBytes, err := encodeRelayRecord(pendingOwner.walOp, 0)
			if err != nil {
				t.Fatal(err)
			}
			rows, err := graphstorage.Rows()
			if err != nil {
				t.Fatal(err)
			}
			checkRows := func(wantX, wantY bool) {
				t.Helper()
				if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
					for _, check := range []struct {
						id    graphcache.ContribID
						want  bool
						stamp hlc.Timestamp
						value float32
					}{
						{x, wantX, hlcFromProto(original.Hlc), -large},
						{y, wantY, hlcFromProto(following.Hlc), 7},
					} {
						got, present, err := rows.GetSource(snap, gen, key, graphstore.SourceID{ContribID: check.id})
						if err != nil {
							return err
						}
						want := graphstore.Source{HLC: check.stamp, Weight: check.value}
						if present != check.want || present && !got.Equal(want) {
							t.Fatalf("Source %x = %+v, present=%t, want %+v/%t", check.id, got, present, want, check.want)
						}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			checkRows(false, false)
			wantWeight := float32(18)
			if tc.expired {
				wantWeight = 11
			}
			restore = rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{
				{Accepted: false, Effective: 11}, {Accepted: true, Effective: wantWeight},
			}, rejected)
			err = s.ApplyMutation(ctx, following)
			restore()
			if !errors.Is(err, rejected) {
				t.Fatalf("mixed overlap = %v, want definite rejection", err)
			}
			if queued := s.pendingMutations[foreign][1]; queued == nil || !queued.applied ||
				s.LocalSeq(owner) != 0 || s.LocalSeq(foreign) != 0 || s.publicationFaultCount != 2 {
				t.Fatalf("mixed retry state = %+v, seq X=%d seq Y=%d faults=%d",
					queued, s.LocalSeq(owner), s.LocalSeq(foreign), s.publicationFaultCount)
			}
			checkRows(false, false)
			if got, live := rt.graph.GetWeight(key.Tail, key.Head); !live || got != wantWeight {
				t.Fatalf("mixed applied fold = %g, live=%t, want %g", got, live, wantWeight)
			}
			if err := s.ApplyMutation(ctx, following); err != nil {
				t.Fatal(err)
			}
			checkRows(false, !tc.expired)
			if err := s.ApplyMutation(ctx, original); err != nil {
				t.Fatal(err)
			}
			if err := rt.Close(); err != nil {
				t.Fatal(err)
			}
			rt, s = newStagedGraphFirstVertexRuntime(t, dir)
			checkRows(true, !tc.expired)
			if s.LocalSeq(owner) != 1 || s.LocalSeq(foreign) != 1 || s.publicationFaultCount != 0 {
				t.Fatal("reopen changed the repaired origin cut")
			}
			got, err := s.GetEdge(ctx, &pb.GetEdgeRequest{Tail: key.Tail, Head: key.Head})
			if err != nil || got.GetEdge().GetWeight() != wantWeight {
				t.Fatalf("reopen folded weight = %v/%v, want %g", got, err, wantWeight)
			}
			if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
				cut, err := rt.tarp.readCut(snap, gen)
				if err != nil {
					return err
				}
				raw, err := snap.Get(tarpEntryKey(gen, cut.last))
				if err != nil {
					return err
				}
				if len(raw) < sha256.Size || !slices.Equal(raw[sha256.Size:], ownerBytes) {
					t.Fatal("owner repair changed the original accepted relay bytes")
				}
				raw, err = snap.Get(tarpEntryKey(gen, cut.last-1))
				if err != nil {
					return err
				}
				if len(raw) < sha256.Size {
					t.Fatal("truncated foreign Add relay")
				}
				op, err := decodeReceiptWALUnion(raw[sha256.Size:])
				if err != nil {
					return err
				}
				effect, ok := op.(*graphAddEffectEnvelope)
				if !ok || !slices.Equal(effect.AcceptedIndexes, wantAccepted) || !proto.Equal(effect.GraphMutation(), following) {
					t.Fatalf("foreign Add relay effect = %+v, want accepted slots %v", effect, wantAccepted)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestGraphOnlyOverlappingMultiBucketAddsPublishAtomically(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	rt, service := newStagedGraphFirstVertexRuntime(t, dir)
	edges := []graphstore.EdgeKey[string]{{Tail: "a", Head: "head"}, {Tail: "b", Head: "head"}, {Tail: "c", Head: "head"}}
	for i, key := range edges {
		if _, err := service.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: float32(i + 1)}}); err != nil {
			t.Fatal(err)
		}
	}
	owners := [2]hlc.NodeID{{0x31}, {0x32}}
	ids := [4]graphcache.ContribID{{0x21}, {0x22}, {0x23}, {0x24}}
	stamp := rt.clock.Now().WallNs
	batch := func(origin int, targets []int, weights []float32) *pb.Mutation {
		req := &pb.AddEdgesRequest{}
		for i, target := range targets {
			key := edges[target]
			req.Edges = append(req.Edges, &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: weights[i]})
			req.ContribIds = append(req.ContribIds, ids[2*origin+i][:])
		}
		return &pb.Mutation{Origin: owners[origin][:], Seq: 1, Hlc: newHLC(stamp+int64(origin)+1, owners[origin]), Op: &pb.MutationOp{
			NoEndpointCreation: true, Op: &pb.MutationOp_AddEdges{AddEdges: req},
		}}
	}
	first := batch(0, []int{0, 1}, []float32{10, 20})
	second := batch(1, []int{0, 2}, []float32{30, 40})
	rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject cross-bucket batch")}
	for i, mutation := range []*pb.Mutation{first, second} {
		outcomes := [][]graphcache.EdgeAddOutcome{
			{{Accepted: true, Effective: 11}, {Accepted: true, Effective: 22}},
			{{Accepted: true, Effective: 41}, {Accepted: true, Effective: 43}},
		}
		restore := rejectStoredAddStage(t, rt, outcomes[i], rejected)
		err := service.ApplyMutation(ctx, mutation)
		restore()
		if !errors.Is(err, rejected) || service.LocalSeq(owners[i]) != 0 {
			t.Fatalf("failed batch %d = %v, frontier %d", i, err, service.LocalSeq(owners[i]))
		}
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	check := func(first, second bool) {
		t.Helper()
		if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
			for i, target := range []int{0, 1, 0, 2} {
				row, found, err := rows.GetSource(snap, gen, edges[target], graphstore.SourceID{ContribID: ids[i]})
				want := i < 2 && first || i >= 2 && second
				if err != nil || found != want || found && row.Weight != 10*float32(i+1) {
					t.Fatalf("Source %d = %+v, %t, %v, want presence %t", i, row, found, err, want)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	check(false, false)
	if err := service.ApplyMutation(ctx, second); err != nil || service.LocalSeq(owners[1]) != 1 {
		t.Fatalf("second batch repair = %v", err)
	}
	check(false, true)
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	rt, service = newStagedGraphFirstVertexRuntime(t, dir)
	check(false, true)
	if err := service.ApplyMutation(ctx, first); err != nil || service.LocalSeq(owners[0]) != 1 {
		t.Fatalf("replayed first batch = %v", err)
	}
	check(true, true)
}

func TestGraphOnlyAddSeparatesProtectedWriteFromPendingImplicitEndpointOwner(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	rt, s := newStagedGraphFirstVertexRuntime(t, dir)
	const head = "pending-head"
	if _, err := s.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: "a"}, {Key: "b"}}}); err != nil {
		t.Fatal(err)
	}
	owner, foreign := hlc.NodeID{0xa1}, hlc.NodeID{0xa2}
	x, y := graphcache.ContribID{0xb1}, graphcache.ContribID{0xb2}
	now := rt.clock.Now().WallNs
	originalKey := graphstore.EdgeKey[string]{Tail: "a", Head: head}
	foreignKey := graphstore.EdgeKey[string]{Tail: "b", Head: head}
	add := func(origin hlc.NodeID, stamp int64, key graphstore.EdgeKey[string], id graphcache.ContribID, weight float32, edgeOnly bool) *pb.Mutation {
		return &pb.Mutation{
			Origin: origin[:], Seq: 1, Hlc: newHLC(stamp, origin),
			Op: &pb.MutationOp{NoEndpointCreation: edgeOnly, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
				Edge: &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: weight}, ContribId: id[:],
			}}},
		}
	}
	original := add(owner, now, originalKey, x, 3, false)
	following := add(foreign, now+1, foreignKey, y, 5, true)
	unprotectedOrigin := hlc.NodeID{0xa3}
	unprotected := add(unprotectedOrigin, now+2, foreignKey, graphcache.ContribID{0xb3}, 9, false)
	rejection := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject original implicit endpoint")}
	restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Accepted: true, Effective: 3}}, rejection)
	err := s.ApplyMutation(ctx, original)
	restore()
	if !errors.Is(err, rejection) || s.LocalSeq(owner) != 0 {
		t.Fatalf("endpoint owner rejection = %v, frontier = %d", err, s.LocalSeq(owner))
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	check := func(wantOwner, wantForeign bool) {
		t.Helper()
		if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
			if _, found, err := rows.GetVertex(snap, gen, head); err != nil || found != wantOwner {
				t.Fatalf("implicit endpoint present = %t/%v, want %t", found, err, wantOwner)
			}
			for _, entry := range []struct {
				key   graphstore.EdgeKey[string]
				id    graphcache.ContribID
				want  bool
				stamp hlc.Timestamp
				value float32
			}{
				{originalKey, x, wantOwner, hlcFromProto(original.Hlc), 3},
				{foreignKey, y, wantForeign, hlcFromProto(following.Hlc), 5},
			} {
				row, found, err := rows.GetSource(snap, gen, entry.key, graphstore.SourceID{ContribID: entry.id})
				want := graphstore.Source{Weight: entry.value, HLC: entry.stamp}
				if err != nil || found != entry.want || found && !row.Equal(want) {
					t.Fatalf("Source for %+v = %+v/%t/%v, want %+v/%t", entry.key, row, found, err, want, entry.want)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	check(false, false)
	if err := s.ApplyMutation(ctx, unprotected); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("foreign implicit-endpoint Add = %v, want unavailable", err)
	}
	if pending := s.pendingMutations[unprotectedOrigin][1]; pending == nil || pending.applied ||
		s.LocalSeq(owner) != 0 || s.LocalSeq(unprotectedOrigin) != 0 || s.publicationFaultCount != 1 {
		t.Fatalf("deferred endpoint Add progressed: queued=%+v seq X=%d seq Z=%d faults=%d",
			pending, s.LocalSeq(owner), s.LocalSeq(unprotectedOrigin), s.publicationFaultCount)
	}
	if got, live := rt.graph.GetWeight(foreignKey.Tail, foreignKey.Head); live {
		t.Fatalf("deferred endpoint Add changed applied graph: %g", got)
	}
	check(false, false)
	foreignRejection := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject protected peer Add")}
	restore = rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Accepted: true, Effective: 5}}, foreignRejection)
	err = s.ApplyMutation(ctx, following)
	restore()
	if !errors.Is(err, foreignRejection) || s.LocalSeq(foreign) != 0 || s.publicationFaultCount != 2 {
		t.Fatalf("protected Add rejection = %v, seq %d, faults %d", err, s.LocalSeq(foreign), s.publicationFaultCount)
	}
	s.replicationCutMu.Lock()
	protectedEndpoint := []string{foreignKey.Tail}
	vertexIndependent := s.canOwnDisjointVertexWritesLocked(protectedEndpoint)
	incidenceIndependent := s.canUseGraphOnlyConnectedVertexCutLocked(protectedEndpoint)
	disjoint := s.canUseGraphOnlyConnectedVertexCutLocked([]string{"unrelated"})
	prefixVertices, prefixIncidence := s.prefixDeletePendingScope(ctx, foreignKey.Tail)
	s.replicationCutMu.Unlock()
	if !vertexIndependent || incidenceIndependent || !disjoint || !prefixVertices || prefixIncidence {
		t.Fatalf("protected owner scope: Vertex %t, incidence %t, disjoint %t, prefix %t/%t",
			vertexIndependent, incidenceIndependent, disjoint, prefixVertices, prefixIncidence)
	}
	check(false, false)
	if err := s.ApplyMutation(ctx, following); err != nil {
		t.Fatal(err)
	}
	if s.LocalSeq(owner) != 0 || s.LocalSeq(foreign) != 1 || s.publicationFaultCount != 1 {
		t.Fatalf("protected repair moved the wrong frontier or faults: %d/%d/%d", s.LocalSeq(owner), s.LocalSeq(foreign), s.publicationFaultCount)
	}
	check(false, true)
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	rt, s = newStagedGraphFirstVertexRuntime(t, dir)
	check(false, true)
	if got, live := rt.graph.GetWeight(foreignKey.Tail, foreignKey.Head); live {
		t.Fatalf("reopen exposed a dangling Edge: %g", got)
	}
	if err := s.ApplyMutation(ctx, original); err != nil {
		t.Fatal(err)
	}
	check(true, true)
	if s.LocalSeq(owner) != 1 || s.LocalSeq(foreign) != 1 || s.publicationFaultCount != 0 {
		t.Fatal("reopen changed both repaired origin cuts")
	}
}

func TestGraphOnlyAddOwnsImplicitEndpointInSharedBucket(t *testing.T) {
	for _, first := range []int{0, 1} {
		name := []string{"implicit-first", "protected-first-then-expired"}[first]
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				dir := t.TempDir()
				rt, service := newStagedGraphFirstVertexRuntime(t, dir)
				key := graphstore.EdgeKey[string]{Tail: "existing", Head: "implicit"}
				if _, err := service.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: key.Tail}}); err != nil {
					t.Fatal(err)
				}
				origins := [2]hlc.NodeID{{0xa1}, {0xa2}}
				ids := [2]graphcache.ContribID{{0xb1}, {0xb2}}
				weights := [2]float32{3, 5}
				at := rt.clock.Now().WallNs
				var expires [2]*timestamppb.Timestamp
				if first == 1 {
					expires[0] = timestamppb.New(time.Now().Add(time.Second))
				}
				var mutations [2]*pb.Mutation
				rejection := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject initial commit")}
				for i := range origins {
					mutations[i] = &pb.Mutation{
						Origin: origins[i][:], Seq: 1, Hlc: newHLC(at+int64(i), origins[i]),
						Op: &pb.MutationOp{NoEndpointCreation: i == 1, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
							Edge: &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: weights[i], Expiration: expires[i]}, ContribId: ids[i][:],
						}}},
					}
					effective := weights[0]
					if i == 1 {
						effective += weights[1]
					}
					restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Accepted: true, Effective: effective}}, rejection)
					err := service.ApplyMutation(ctx, mutations[i])
					restore()
					if !errors.Is(err, rejection) || service.LocalSeq(origins[i]) != 0 {
						t.Fatalf("owner %d initial commit = %v, origin %d", i, err, service.LocalSeq(origins[i]))
					}
					pending := service.pendingMutations[origins[i]][1]
					effect, ok := pending.walOp.(*graphAddEffectEnvelope)
					if !ok || !effect.ownedRows.RequiresIsolatedStorage() {
						t.Fatalf("owner %d did not retain independent rows", i)
					}
				}
				rows, err := graphstorage.Rows()
				if err != nil {
					t.Fatal(err)
				}
				expectedExpiration := func(i int) time.Time {
					if expires[i] == nil {
						return time.Time{}
					}
					return expires[i].AsTime()
				}
				check := func(wantRows, wantOrigins [2]bool) {
					t.Helper()
					if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
						vertex, present, err := rows.GetVertex(snap, gen, key.Head)
						if err != nil || present != wantRows[0] || vertex.Value != nil || vertex.HLC != (hlc.Timestamp{}) ||
							present && !vertex.Expiration.Equal(expectedExpiration(0)) {
							t.Fatalf("implicit Vertex = %+v/%t/%v, want present %t with deadline %v", vertex, present, err, wantRows[0], expectedExpiration(0))
						}
						for i, id := range ids {
							row, found, err := rows.GetSource(snap, gen, key, graphstore.SourceID{ContribID: id})
							expected := graphstore.Source{Weight: weights[i], HLC: hlcFromProto(mutations[i].Hlc), Expiration: expectedExpiration(i)}
							if err != nil || found != wantRows[i] || found && !row.Equal(expected) {
								t.Fatalf("Source %d = %+v/%t/%v, want %+v present %t", i, row, found, err, expected, wantRows[i])
							}
							if got := service.LocalSeq(origins[i]); (got == 1) != wantOrigins[i] || got > 1 {
								t.Fatalf("origin %d = %d, want present %t", i, got, wantOrigins[i])
							}
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}
				var selected [2]bool
				check(selected, selected)
				for _, owner := range []int{first, 1 - first} {
					if expires[owner] != nil {
						time.Sleep(time.Until(expires[owner].AsTime()))
					}
					if err := service.ApplyMutation(ctx, mutations[owner]); err != nil {
						t.Fatalf("repair owner %d: %v", owner, err)
					}
					selected[owner] = true
					check(selected, selected)
				}
				if err := rt.Close(); err != nil {
					t.Fatal(err)
				}
				rt, service = newStagedGraphFirstVertexRuntime(t, dir)
				recoveredRows := selected
				if expires[0] != nil {
					recoveredRows[0] = false
				}
				check(recoveredRows, selected)
			})
		})
	}
}

func TestGraphOnlyAddInReceiptRuntimeKeepsTheSupportedRepairWriter(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	config := durableRuntimeTestConfig("")
	rt, service := openTarpReceiptTestRuntime(t, dir, config, true)
	if _, err := service.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: "a"}, {Key: "b"}, {Key: "c"}}}); err != nil {
		t.Fatal(err)
	}
	origin := hlc.NodeID{0xa1}
	ids := [2]graphcache.ContribID{{0xb1}, {0xb2}}
	mutation := &pb.Mutation{
		Origin: origin[:], Seq: 1, Hlc: newHLC(rt.clock.Now().WallNs, origin),
		Op: &pb.MutationOp{Op: &pb.MutationOp_AddEdges{AddEdges: &pb.AddEdgesRequest{
			Edges:      []*pb.Edge{{Tail: "a", Head: "b", Weight: 3}, {Tail: "c", Head: "b", Weight: 5}},
			ContribIds: [][]byte{ids[0][:], ids[1][:]},
		}}},
	}
	rejection := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject peer Add in receipt runtime")}
	restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Accepted: true, Effective: 3}, {Accepted: true, Effective: 5}}, rejection)
	err := service.ApplyMutation(ctx, mutation)
	restore()
	if !errors.Is(err, rejection) || service.LocalSeq(origin) != 0 {
		t.Fatalf("initial Add = %v, origin %d", err, service.LocalSeq(origin))
	}
	pending := service.pendingMutations[origin][1]
	effect, ok := pending.walOp.(*graphAddEffectEnvelope)
	if !ok || effect.ownedRows != nil || !proto.Equal(effect.GraphMutation(), mutation) {
		t.Fatalf("unexpected retained Add %T", pending.walOp)
	}
	if err := service.ApplyMutation(ctx, mutation); err != nil || service.LocalSeq(origin) != 1 {
		t.Fatalf("append-only repair = %v, origin %d", err, service.LocalSeq(origin))
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	rt, service = openTarpReceiptTestRuntime(t, dir, config, false)
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	err = rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		for i, edge := range mutation.Op.GetAddEdges().GetEdges() {
			key := graphstore.EdgeKey[string]{Tail: edge.GetTail(), Head: edge.GetHead()}
			row, found, err := rows.GetSource(snap, gen, key, graphstore.SourceID{ContribID: ids[i]})
			if err != nil || !found || row.Weight != edge.GetWeight() || row.HLC != hlcFromProto(mutation.Hlc) {
				t.Fatalf("reopened Source %d = %+v/%t/%v", i, row, found, err)
			}
		}
		return nil
	})
	if err != nil || service.LocalSeq(origin) != 1 {
		t.Fatalf("reopened state = %v, origin %d", err, service.LocalSeq(origin))
	}
}

func TestCertifiedReceiptOrdinaryAddUsesExactWALCustody(t *testing.T) {
	for _, local := range []bool{false, true} {
		name := "peer with disjoint staged Add"
		if local {
			name = "local definite refusal and a single retry commit"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			rt, svc := openCertifiedReceiptOrdinaryAddRuntime(t)
			graph := rt.graph
			old, err := rt.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			key := graphcache.EdgeKey[string]{Tail: keyspace.DataPrefix + "a", Head: keyspace.DataPrefix + "b"}
			peer := hlc.NodeID{0xa1}
			stamp := rt.clock.Now().WallNs
			id := graphcache.ContribID{0xb1}
			wire := func(origin hlc.NodeID, at int64, edges []*pb.Edge, ids ...[]byte) *pb.Mutation {
				return &pb.Mutation{Origin: origin[:], Seq: 1, Hlc: newHLC(at, origin), NamespaceFormat: keyspace.Version, Op: &pb.MutationOp{
					NoEndpointCreation: true, Op: &pb.MutationOp_AddEdges{AddEdges: &pb.AddEdgesRequest{Edges: edges, ContribIds: ids}},
				}}
			}
			peerEdge := &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: 3}
			operation := wire(peer, stamp, []*pb.Edge{peerEdge}, id[:])
			localRequest := &pb.AddEdgeRequest{ContribId: id[:], Edge: &pb.Edge{Tail: "a", Head: "b", Weight: 3}}
			beforeLocal := svc.LocalSeq(rt.NodeID())
			refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject exact staged Receipt-runtime Add")}
			restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Accepted: true, Effective: 8}}, refusal)
			if local {
				_, err = svc.Public().AddEdge(ctx, localRequest)
			} else {
				err = retainPeerGraphOriginalForTest(t, svc, operation)
			}
			restore()
			if !errors.Is(err, refusal) || svc.LocalSeq(rt.NodeID()) != beforeLocal {
				t.Fatalf("rejected ordinary Add = %v, resident Edges = %d", err, graph.ResidentEdgeCount())
			}
			rows, err := graphstorage.Rows()
			if err != nil {
				t.Fatal(err)
			}
			checkSelected := func(edge graphcache.EdgeKey[string], sourceID graphcache.ContribID, weight float32, wanted bool) {
				t.Helper()
				if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
					source, found, err := rows.GetSource(view.Snapshot, view.Generation, graphstore.EdgeKey[string](edge),
						graphstore.SourceID{ContribID: sourceID})
					if err != nil || found != wanted || found && source.Weight != weight {
						t.Fatalf("selected Source %v = %+v/%t/%v", edge, source, found, err)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			checkSelected(key, id, 3, false)
			if local {
				if svc.pendingLocalMutation != nil || svc.publicationFaultCount != 0 ||
					graph.ResidentEdgeCount() != 0 || graph.StorageError() != nil {
					t.Fatal("definite refusal left a local Add to repair")
				}
				if current, err := svc.Public().GetEdge(ctx, &pb.GetEdgeRequest{Tail: "a", Head: "b"}); err != nil || current.GetEdge().GetWeight() != 5 {
					t.Fatalf("refused Add changed the visible fold: %v/%v", current, err)
				}
				response, err := svc.Public().AddEdge(ctx, localRequest)
				if err != nil || response.GetEffectiveWeight() != 8 || svc.LocalSeq(rt.NodeID()) != beforeLocal+1 ||
					graph.ResidentEdgeCount() != 0 || graph.StorageError() != nil {
					t.Fatalf("fresh local retry did not publish once: %v/%v", response, err)
				}
				checkSelected(key, id, 3, true)
				if _, found, err := rows.GetSource(old.Snapshot, old.Generation, graphstore.EdgeKey[string](key), graphstore.SourceID{ContribID: id}); err != nil || found {
					t.Fatalf("old pin observed the retried Source: %t/%v", found, err)
				}
				return
			}
			pending := svc.pendingMutations[peer][1]
			if pending == nil || !pending.applied || !pending.faulted || graph.ResidentEdgeCount() != 1 {
				t.Fatalf("rejected ordinary Add lost custody: %+v", pending)
			}
			effect, ok := pending.walOp.(*graphAddEffectEnvelope)
			if !ok || !effect.ownedRows.RequiresIsolatedStorage() || !slices.Equal(effect.AcceptedIndexes, []uint32{0}) {
				t.Fatalf("rejected Add did not carry its exact accepted row owner: %+v", pending.walOp)
			}
			write := rt.tarp.stage
			if !local {
				overlap := hlc.NodeID{0xa2}
				overlapID := graphcache.ContribID{0xb2}
				blocked := wire(overlap, stamp+1, []*pb.Edge{peerEdge}, overlapID[:])
				if err := svc.ApplyMutation(ctx, blocked); connect.CodeOf(err) != connect.CodeUnavailable ||
					!errors.Is(err, errReceiptEdgeAddPreimage) || svc.receiptCommitFaulted || graph.StorageError() != nil {
					t.Fatalf("overlapping peer Add did not defer without fencing: %v", err)
				}
				if seq, err := svc.CommittedOriginSequence(ctx, overlap); err != nil || seq != 0 {
					t.Fatalf("deferred peer Add Origin = %d/%v", seq, err)
				}
				checkSelected(key, overlapID, 3, false)
				x, y, fresh := keyspace.DataPrefix+"x", keyspace.DataPrefix+"y", keyspace.DataPrefix+"fresh"
				xy, xz := graphcache.EdgeKey[string]{Tail: x, Head: y}, graphcache.EdgeKey[string]{Tail: x, Head: fresh}
				addID, newID := graphcache.ContribID{0xb3}, graphcache.ContribID{0xb4}
				disjoint := wire(hlc.NodeID{0xa3}, stamp+2, []*pb.Edge{
					{Tail: x, Head: y, Weight: 7}, {Tail: x, Head: y, Weight: 99}, {Tail: x, Head: fresh, Weight: 11},
				}, addID[:], addID[:], newID[:])
				disjoint.Op.NoEndpointCreation = false
				stagedObserved := false
				rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
					keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
				) error {
					tx, ok := writer.(*graphcache.EdgeAddTransaction[string, *pb.Vertex])
					if !ok ||
						!slices.Equal(tx.Result(), []graphcache.EdgeAddOutcome{{Accepted: true, Effective: 9}, {Effective: 9}, {Accepted: true, Effective: 11}}) ||
						!slices.Equal(keys.Edges, []graphcache.EdgeKey[string]{xy, xy, xz}) {
						t.Fatalf("disjoint stage lost its exact append plan: writer=%T, edges=%v", writer, keys.Edges)
					}
					stagedObserved = true
					return write(ctx, gen, snap, batch, keys, writer)
				}
				err := svc.ApplyMutation(ctx, disjoint)
				rt.tarp.stage = write
				if err != nil || !stagedObserved || graph.ResidentEdgeCount() != 1 || graph.EdgeCount() != 3 {
					t.Fatalf("disjoint staged Add = %v, resident/all=%d/%d", err, graph.ResidentEdgeCount(), graph.EdgeCount())
				}
				checkSelected(xy, addID, 7, true)
				checkSelected(xz, newID, 11, true)
				checkSelected(key, id, 3, false)
				if graph.VertexCount() != 6 || len(graph.SnapshotVertices()) != 0 {
					t.Fatal("disjoint implicit Add did not preserve the new endpoint without a descriptor")
				}
			}

			repairObserved := false
			rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
				keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
			) error {
				if !repairObserved {
					if writer != effect.ownedRows {
						t.Fatalf("original Add repair used %T", writer)
					}
					repairObserved = true
				}
				return write(ctx, gen, snap, batch, keys, writer)
			}
			if err := svc.ApplyMutation(ctx, operation); err != nil {
				t.Fatal(err)
			}
			if seq, err := svc.CommittedOriginSequence(ctx, peer); err != nil || seq != 1 {
				t.Fatalf("repaired Origin = %d/%v", seq, err)
			}
			rt.tarp.stage = write
			if !repairObserved || graph.ResidentEdgeCount() != 0 || len(graph.SnapshotVertices()) != 0 || graph.StorageError() != nil {
				t.Fatal("acknowledged repair left a resident Edge, endpoint descriptor or storage fault")
			}
			checkSelected(key, id, 3, true)
			if _, found, err := rows.GetSource(old.Snapshot, old.Generation, graphstore.EdgeKey[string](key), graphstore.SourceID{ContribID: id}); err != nil || found {
				t.Fatalf("old pin observed the repaired Source: %t/%v", found, err)
			}
		})
	}
}

func TestCertifiedReceiptDirtyOrdinaryAddRollsBackOnDefiniteRefusal(t *testing.T) {
	for _, test := range []struct {
		name                               string
		existing, creates, local, oldFirst bool
	}{
		{name: "existing Edge peer retries first", existing: true},
		{name: "new Edge local retries second", creates: true, local: true, oldFirst: true},
		{name: "mixed peer retries second", existing: true, creates: true, oldFirst: true},
		{name: "mixed local retries first", existing: true, creates: true, local: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			runtime, service := openCertifiedReceiptOrdinaryAddRuntime(t)
			prior, peer := hlc.NodeID{0xe1}, hlc.NodeID{0xe2}
			priorID, existingID, newID := graphcache.ContribID{0xf1}, graphcache.ContribID{0xf2}, graphcache.ContribID{0xf3}
			wall := runtime.clock.Now().WallNs
			earlier := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: prior[:], Seq: 1, Hlc: newHLC(wall, prior),
				Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
					Edge: &pb.Edge{Tail: "data:a", Head: "data:b", Weight: 3}, ContribId: priorID[:],
				}}}}
			refused := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("definite Add refusal")}
			restore := rejectStoredAddStage(t, runtime, []graphcache.EdgeAddOutcome{{Accepted: true, Effective: 8}}, refused)
			err := retainPeerGraphOriginalForTest(t, service, earlier)
			restore()
			held := service.provedPeerGraphOwner(prior)
			if !errors.Is(err, refused) || held == nil {
				t.Fatalf("earlier applied Add has no exact Original: %v", err)
			}
			original, err := encodeReceiptWALUnion(held.walOp)
			if err != nil {
				t.Fatal(err)
			}
			old, err := runtime.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = old.Close() }()
			request := &pb.AddEdgesRequest{}
			var outcomes graphcache.EdgeAddOutcomes
			var accepted []uint32
			if test.existing {
				request.Edges = append(request.Edges, &pb.Edge{Tail: "x", Head: "y", Weight: 7}, &pb.Edge{Tail: "x", Head: "y", Weight: 99})
				request.ContribIds = append(request.ContribIds, existingID[:], existingID[:])
				outcomes = append(outcomes, graphcache.EdgeAddOutcome{Accepted: true, Effective: 9}, graphcache.EdgeAddOutcome{Effective: 9})
				accepted = append(accepted, 0)
			}
			if test.creates {
				accepted = append(accepted, uint32(len(request.Edges)))
				request.Edges = append(request.Edges, &pb.Edge{Tail: "x", Head: "fresh", Weight: 11})
				request.ContribIds = append(request.ContribIds, newID[:])
				outcomes = append(outcomes, graphcache.EdgeAddOutcome{Accepted: true, Effective: 11})
			}
			physical := proto.CloneOf(request)
			for _, edge := range physical.Edges {
				edge.Tail, edge.Head = keyspace.DataPrefix+edge.Tail, keyspace.DataPrefix+edge.Head
			}
			incoming := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: peer[:], Seq: 1, Hlc: newHLC(wall+1, peer),
				Op: &pb.MutationOp{Op: &pb.MutationOp_AddEdges{AddEdges: physical}}}
			origin := peer
			if test.local {
				origin = runtime.NodeID()
			}
			apply := func() error {
				t.Helper()
				if !test.local {
					return service.ApplyMutation(ctx, incoming)
				}
				reply, err := service.Public().AddEdges(ctx, request)
				if err == nil {
					if int(reply.GetWritten()) != len(outcomes) || len(reply.GetEffectiveWeights()) != len(outcomes) {
						t.Fatalf("local Add did not report every input: %v", reply)
					}
					for i, want := range outcomes {
						if reply.GetEffectiveWeights()[i] != want.Effective {
							t.Fatalf("local Add result at %d = %v, want %g", i, reply, want.Effective)
						}
					}
				}
				return err
			}
			graph := runtime.graph
			edges, vertices, resident := graph.EdgeCount(), graph.VertexCount(), graph.ResidentEdgeCount()
			beforeOrigin := requireCommittedOriginSequence(t, service, origin)
			beforeTip, _ := runtime.log.LastSeq()
			restore = rejectStoredAddStage(t, runtime, outcomes, refused)
			err = apply()
			restore()
			if tip, _ := runtime.log.LastSeq(); !errors.Is(err, refused) || tip != beforeTip ||
				requireCommittedOriginSequence(t, service, origin) != beforeOrigin || service.publicationFaultCount != 1 ||
				service.pendingLocalMutation != nil || service.provedPeerGraphOwner(prior) != held ||
				graph.EdgeCount() != edges || graph.VertexCount() != vertices || graph.ResidentEdgeCount() != resident || graph.StorageError() != nil {
				t.Fatalf("refused fresh Add changed the projection, Relay or prior owner: %v, faults = %d", err, service.publicationFaultCount)
			}
			if !test.local {
				pending := service.pendingMutations[peer][1]
				if pending == nil || pending.applied || pending.faulted || pending.walOp != nil ||
					pending.originProof != nil || !proto.Equal(pending.mutation, incoming) {
					t.Fatalf("refusal did not preserve just the unapplied sender delivery: %+v", pending)
				}
			}
			if weight, ok := graph.GetWeight("data:x", "data:y"); !ok || weight != 2 {
				t.Fatalf("refused Append changed the existing Edge weight: %g/%t", weight, ok)
			}
			if _, present, err := graph.ReadVertex("data:fresh"); present || err != nil {
				t.Fatalf("refused Add retained the implicit endpoint: %t/%v", present, err)
			}
			rows, err := diskRows()
			if err != nil {
				t.Fatal(err)
			}
			checkSources := func(view *graphstore.ReadView, earlier, fresh hlc.Timestamp) error {
				t.Helper()
				for _, source := range []struct {
					key    graphstore.EdgeKey[string]
					id     graphcache.ContribID
					weight float32
					stamp  hlc.Timestamp
				}{
					{graphstore.EdgeKey[string]{Tail: "data:a", Head: "data:b"}, priorID, 3, earlier},
					{graphstore.EdgeKey[string]{Tail: "data:x", Head: "data:y"}, existingID, 7, fresh},
					{graphstore.EdgeKey[string]{Tail: "data:x", Head: "data:fresh"}, newID, 11, fresh},
				} {
					needed := source.stamp != (hlc.Timestamp{}) &&
						(source.id == priorID || source.id == existingID && test.existing || source.id == newID && test.creates)
					row, found, err := rows.GetSource(view.Snapshot, view.Generation, source.key, graphstore.SourceID{ContribID: source.id})
					want := graphstore.Source{HLC: source.stamp, Weight: source.weight}
					if err != nil || found != needed || found && !row.Equal(want) {
						t.Fatalf("Source at %v = %+v/%t/%v, want %+v/%t", source.key, row, found, err, want, needed)
					}
				}
				return view.Rows().VerifyGraphMetadata(ctx)
			}
			var absent hlc.Timestamp
			if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				return checkSources(view, absent, absent)
			}); err != nil {
				t.Fatal(err)
			}
			var olderSeq uint64
			repairEarlier := func() {
				t.Helper()
				tip, _ := runtime.log.LastSeq()
				if err := service.ApplyMutation(ctx, earlier); err != nil || requireCommittedOriginSequence(t, service, prior) != 1 {
					t.Fatalf("earlier original repair: %v", err)
				}
				olderSeq = tip + 1
			}
			if test.oldFirst {
				repairEarlier()
			}
			if requireCommittedOriginSequence(t, service, origin) != beforeOrigin {
				t.Fatal("the earlier repair selected the refused Add")
			}
			tip, _ := runtime.log.LastSeq()
			if err := apply(); err != nil || requireCommittedOriginSequence(t, service, origin) != beforeOrigin+1 {
				t.Fatalf("fresh retry did not publish at the original Origin: %v", err)
			}
			if !test.local {
				if err := apply(); err != nil {
					t.Fatalf("duplicate peer delivery after selection: %v", err)
				}
			}
			entries := mustRetainedPayloads(t, runtime.log)
			entry := entries[len(entries)-1]
			effect, ok := entry.Op.(*graphAddEffectEnvelope)
			if !ok || entry.Seq != tip+1 || !slices.Equal(effect.AcceptedIndexes, accepted) ||
				!proto.Equal(effect.GraphMutation().GetOp().GetAddEdges(), physical) ||
				!test.local && !proto.Equal(effect.GraphMutation(), incoming) {
				t.Fatalf("retry did not publish the exact Add slots once: %+v", entry)
			}
			if !test.oldFirst {
				if requireCommittedOriginSequence(t, service, prior) != 0 || service.provedPeerGraphOwner(prior) != held {
					t.Fatal("independent Add selected another Original")
				}
				repairEarlier()
			}
			selected, err := encodeReceiptWALUnion(effect)
			if err != nil {
				t.Fatal(err)
			}
			checkSelected := func(view *graphstore.ReadView) error {
				t.Helper()
				assertSelectedEdgeRelayRecord(t, view.Snapshot, view.Generation, olderSeq, original)
				assertSelectedEdgeRelayRecord(t, view.Snapshot, view.Generation, entry.Seq, selected)
				return checkSources(view, hlcFromProto(earlier.GetHlc()), hlcFromProto(effect.GraphMutation().GetHlc()))
			}
			if tip, _ := runtime.log.LastSeq(); tip != beforeTip+2 || service.publicationFaultCount != 0 ||
				service.pendingCount != 0 || graph.ResidentEdgeCount() != 0 || len(graph.SnapshotVertices()) != 0 {
				t.Fatal("both acknowledgments did not settle exactly two publications")
			}
			if err := errors.Join(runtime.GraphStore().WithReadView(checkSelected), checkSources(old, absent, absent)); err != nil {
				t.Fatal(err)
			}
			if test.creates {
				edges++
			}
			cfg := certifiedReceiptOrdinaryAddConfig(runtime.GraphStore().Directory())
			if err := errors.Join(old.Close(), runtime.Close()); err != nil {
				t.Fatal(err)
			}
			reopened, executor := reopenCertifiedReceiptOrdinaryAddRuntime(t, cfg, edges)
			if err := reopened.GraphStore().WithReadView(checkSelected); err != nil {
				t.Fatal(err)
			}
			if requireCommittedOriginSequence(t, executor, prior) != 1 ||
				requireCommittedOriginSequence(t, executor, origin) != beforeOrigin+1 {
				t.Fatal("reopen lost the two independent Origin advances")
			}
		})
	}
}

func TestCertifiedReceiptOrdinaryAddDuringDetachedReset(t *testing.T) {
	for _, tc := range []struct {
		name                                      string
		peer, resetFirst, cold, existing, corrupt bool
	}{
		{name: "local Add first"},
		{name: "local Reset first", resetFirst: true},
		{name: "peer Add first", peer: true},
		{name: "peer Reset first", peer: true, resetFirst: true},
		{name: "local cold endpoints Add first", cold: true},
		{name: "local cold endpoints Reset first", cold: true, resetFirst: true},
		{name: "peer cold endpoints Add first", cold: true, peer: true},
		{name: "peer cold endpoints Reset first", cold: true, peer: true, resetFirst: true},
		{name: "local existing bucket waits for Reset", cold: true, existing: true, resetFirst: true},
		{name: "peer existing bucket waits for Reset", cold: true, existing: true, peer: true, resetFirst: true},
		{name: "peer existing bucket with broken Source order fences", cold: true, existing: true, peer: true, corrupt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				rt, svc := openCertifiedReceiptOrdinaryAddRuntime(t)
				cfg := certifiedReceiptOrdinaryAddConfig(rt.GraphStore().Directory())
				resetOrigin, addOrigin := hlc.NodeID{0xe1}, rt.NodeID()
				if tc.peer {
					addOrigin = hlc.NodeID{0xe2}
				}
				resetPair := graphstore.EdgeKey[string]{Tail: "data:a", Head: "data:b"}
				reset := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: resetOrigin[:], Seq: 1,
					Hlc: newHLC(time.Now().UnixNano()+1, resetOrigin),
					Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_ReplicatedPutEdges{ReplicatedPutEdges: &pb.ReplicatedPutEdges{
						Entries: []*pb.ReplicatedPutEdge{{Outcome: &pb.ReplicatedPutEdge_CausalBarrier{CausalBarrier: &pb.EdgeCausalBarrier{
							Tail: resetPair.Tail, Head: resetPair.Head,
						}}}},
					}}},
				}
				refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("hold exact Edge rows before selection")}
				restore := rejectGraphStageAfterRowsForTest(rt, refusal)
				err := retainPeerGraphOriginalForTest(t, svc, reset)
				restore()
				held := svc.provedPeerGraphOwner(resetOrigin)
				if !errors.Is(err, refusal) || held == nil ||
					rt.graph.EdgeCount() != 1 || requireCommittedOriginSequence(t, svc, resetOrigin) != 0 {
					t.Fatalf("earlier Reset was not applied and detached: %v", err)
				}
				if effect, ok := held.walOp.(*graphPutEffectEnvelope); !ok || len(effect.ownedReset) != 1 {
					t.Fatalf("Reset is missing its exact row owner: %T", held.walOp)
				}
				original, err := encodeReceiptWALUnion(held.walOp)
				if err != nil {
					t.Fatal(err)
				}
				expiry := time.Now().Add(10 * time.Minute)
				pair := graphstore.EdgeKey[string]{Tail: "data:new-tail", Head: "data:new-head"}
				seedPair := graphstore.EdgeKey[string]{Tail: pair.Head, Head: pair.Tail}
				seedFirst, seedLast := graphcache.ContribID{0xf2}, graphcache.ContribID{0xf3}
				wantEdges := 1
				if tc.cold {
					// A disjoint Add selects the reverse bucket and its implicit
					// finite endpoints. The detached Reset prevents cold slot elision.
					reply, err := svc.Public().AddEdges(ctx, &pb.AddEdgesRequest{
						Edges: []*pb.Edge{
							{Tail: "new-head", Head: "new-tail", Weight: 3, Expiration: timestamppb.New(expiry.Add(-time.Minute))},
							{Tail: "new-head", Head: "new-tail", Weight: 5, Expiration: timestamppb.New(expiry.Add(-time.Minute))},
						},
						ContribIds: [][]byte{seedLast[:], seedFirst[:]},
					})
					wantEdges++
					if err != nil || !slices.Equal(reply.GetEffectiveWeights(), []float32{3, 8}) ||
						rt.graph.EdgeCount() != wantEdges || rt.graph.ResidentEdgeCount() != 0 ||
						svc.provedPeerGraphOwner(resetOrigin) != held {
						t.Fatalf("cold endpoint fixture did not select the reverse bucket beside the Reset: %v/%v", reply, err)
					}
				}
				old, err := rt.GraphStore().Read()
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = old.Close() }()

				wantWeight, wantBucketIncrease := float32(7), 1
				if tc.existing {
					pair = seedPair
					wantWeight, wantBucketIncrease = 15, 0
				}
				tail, head := strings.TrimPrefix(pair.Tail, keyspace.DataPrefix), strings.TrimPrefix(pair.Head, keyspace.DataPrefix)
				id := graphcache.ContribID{0xf1}
				request := &pb.AddEdgesRequest{
					Edges: []*pb.Edge{
						{Tail: tail, Head: head, Weight: 7, Expiration: timestamppb.New(expiry)},
						{Tail: tail, Head: head, Weight: 99, Expiration: timestamppb.New(expiry.Add(time.Minute))},
					},
					ContribIds: [][]byte{id[:], id[:]},
				}
				physical := proto.CloneOf(request)
				for _, edge := range physical.Edges {
					edge.Tail, edge.Head = pair.Tail, pair.Head
				}
				beforeTip, _ := rt.log.LastSeq()
				beforeOrigin := requireCommittedOriginSequence(t, svc, addOrigin)
				incoming := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: addOrigin[:], Seq: beforeOrigin + 1,
					Hlc: newHLC(time.Now().Add(2*time.Millisecond).UnixNano(), addOrigin),
					Op:  &pb.MutationOp{Op: &pb.MutationOp_AddEdges{AddEdges: physical}},
				}
				outcomes := []graphcache.EdgeAddOutcome{{Accepted: true, Effective: wantWeight}, {Effective: wantWeight}}
				apply := func(reject error) error {
					t.Helper()
					if tc.existing && reject != nil {
						write := rt.tarp.stage
						defer func() { rt.tarp.stage = write }()
						rt.tarp.stage = func(context.Context, uint64, *tarp.Snapshot, graphstore.Writer, graphcache.StorageKeys[string], graphcache.StorageRowWriter[string, *pb.Vertex]) error {
							t.Fatal("waiting Add reached a Graph row writer")
							return reject
						}
					} else {
						defer rejectStoredAddStage(t, rt, outcomes, reject)()
					}
					if tc.peer {
						return svc.ApplyMutation(ctx, incoming)
					}
					reply, err := svc.Public().AddEdges(ctx, request)
					if err == nil && (reply.GetWritten() != 2 || !slices.Equal(reply.GetEffectiveWeights(), []float32{wantWeight, wantWeight})) {
						t.Fatalf("Add reply lost its ordered results: %v", reply)
					}
					return err
				}
				rows, err := diskRows()
				if err != nil {
					t.Fatal(err)
				}
				vertexHeader := func(view *graphstore.ReadView, key string) graphstore.VertexHeader {
					t.Helper()
					header, found, err := rows.GetVertexHeader(ctx, view.Snapshot, view.Generation, key)
					if err != nil || !found || !header.Metadata.Expiration.Equal(expiry.Add(-time.Minute)) {
						t.Fatalf("cold endpoint %q has no exact selected header: %+v/%t/%v", key, header, found, err)
					}
					return header
				}
				readSeedHeader := func(view *graphstore.ReadView) graphstore.Edge {
					t.Helper()
					header, found, err := rows.GetEdge(view.Snapshot, view.Generation, seedPair)
					if err != nil || !found {
						t.Fatalf("missing seed bucket: %t/%v", found, err)
					}
					return header
				}
				orderedSeed := func(view *graphstore.ReadView) []graphstore.SourceEntry {
					t.Helper()
					var sources []graphstore.SourceEntry
					for source, err := range rows.Recovery(view.Rows()).OrderedSources(ctx, seedPair, readSeedHeader(view)) {
						if err != nil {
							t.Fatal(err)
						}
						sources = append(sources, source)
					}
					return sources
				}
				var priorHeaders [2]graphstore.VertexHeader
				var priorEdge graphstore.Edge
				var priorSources []graphstore.SourceEntry
				if tc.cold {
					priorHeaders = [2]graphstore.VertexHeader{vertexHeader(old, pair.Tail), vertexHeader(old, pair.Head)}
					priorEdge = readSeedHeader(old)
					priorSources = orderedSeed(old)
					if len(priorSources) != 2 || priorSources[0].ID.ContribID != seedFirst || priorSources[1].ID.ContribID != seedLast {
						t.Fatalf("fixture did not select both reverse Sources in canonical order: %+v", priorSources)
					}
				}
				checkCut := func(view *graphstore.ReadView, addStamp hlc.Timestamp, resetSelected bool) error {
					t.Helper()
					selected := addStamp != (hlc.Timestamp{})
					if _, found, err := rows.GetEdge(view.Snapshot, view.Generation, resetPair); err != nil || found == resetSelected {
						t.Fatalf("Reset preimage header = %t/%v, selected=%t", found, err, resetSelected)
					}
					wantFloor := graphstore.EdgeCausalFloors{}
					if resetSelected {
						wantFloor.Barrier = hlcFromProto(reset.GetHlc())
					}
					if floors, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), resetPair); err != nil || floors != wantFloor {
						t.Fatalf("Reset floors = %+v/%v, want %+v", floors, err, wantFloor)
					}
					if floors, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), pair); err != nil || floors != (graphstore.EdgeCausalFloors{}) {
						t.Fatalf("Add changed the target causal floors: %+v/%v", floors, err)
					}
					if !selected && !tc.existing {
						if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, pair); err != nil {
							t.Fatal(err)
						}
					} else if _, found, err := rows.GetEdge(view.Snapshot, view.Generation, pair); err != nil || !found {
						t.Fatalf("selected Add has no Edge header: %t/%v", found, err)
					}
					wantSource := graphstore.Source{Weight: 7, Expiration: expiry, HLC: addStamp}
					if source, found, err := rows.GetSource(view.Snapshot, view.Generation, pair, graphstore.SourceID{ContribID: id}); err != nil ||
						found != selected || found && !source.Equal(wantSource) {
						t.Fatalf("Add Source = %+v/%t/%v, want %+v/%t", source, found, err, wantSource, selected)
					}
					if tc.cold {
						wantSources := priorSources
						if tc.existing && selected {
							wantSources = append(slices.Clone(priorSources), graphstore.SourceEntry{ID: graphstore.SourceID{ContribID: id}, Source: wantSource})
						}
						got := orderedSeed(view)
						if readSeedHeader(view) != priorEdge || !slices.EqualFunc(got, wantSources, func(a, b graphstore.SourceEntry) bool {
							return a.ID == b.ID && a.Source.Equal(b.Source)
						}) {
							t.Fatalf("Add changed the seed header or the exact ordered Sources: %+v, want %+v", got, wantSources)
						}
					}
					for i, key := range []string{pair.Tail, pair.Head} {
						want := graphstore.TopologyDegree{}
						if tc.cold {
							if got := vertexHeader(view, key); got != priorHeaders[i] {
								t.Fatalf("Add changed the selected Vertex %q: %+v, want %+v", key, got, priorHeaders[i])
							}
							if key == seedPair.Tail {
								want.Out = 1
							} else {
								want.In = 1
							}
						} else if vertex, found, err := rows.GetVertex(view.Snapshot, view.Generation, key); err != nil ||
							found != selected || found && (vertex.Value != nil || !vertex.Expiration.Equal(expiry)) {
							t.Fatalf("implicit Vertex %q = %+v/%t/%v", key, vertex, found, err)
						}
						for _, kind := range []graphstore.FloorKind{graphstore.VertexBarrier, graphstore.VertexTombstone} {
							if floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{Kind: kind, Key: key}); err != nil || found {
								t.Fatalf("Add unexpectedly wrote Vertex floor %d for %q: %+v/%t/%v", kind, key, floor, found, err)
							}
						}
						if selected && !tc.existing {
							if key == pair.Tail {
								want.Out++
							} else {
								want.In++
							}
						}
						if degree, err := rows.GetTopologyDegree(view.Snapshot, view.Generation, key); err != nil || degree != want {
							t.Fatalf("implicit Vertex %q degree = %+v/%v, want %+v", key, degree, err, want)
						}
					}
					return view.Rows().VerifyGraphMetadata(ctx)
				}
				wantRevision, wantClock := old.Revision, rt.ReceiptStats().HighWaterMillis
				if tc.peer {
					wantClock = time.Unix(0, incoming.GetHlc().GetWallNs()).UnixMilli()
					if wantClock <= rt.ReceiptStats().HighWaterMillis {
						t.Fatal("fixture cannot distinguish the peer retention clock write")
					}
					wantRevision++
				}
				if tc.corrupt {
					// Deliberately remove only the primary; the ordered fold must
					// fail rather than treating the damaged cut as a deferral.
					if err := rt.GraphStore().UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, batch graphstore.Writer) error {
						return rows.DeleteSource(batch, gen, seedPair, graphstore.SourceID{ContribID: seedFirst})
					}); err != nil {
						t.Fatal(err)
					}
					err := apply(refusal)
					if connect.CodeOf(err) != connect.CodeInternal || !errors.Is(err, graphstore.ErrInvalidRow) ||
						!strings.Contains(err.Error(), "Source order does not match primary") || errors.Is(err, errReceiptEdgeAddPreimage) ||
						!errors.Is(rt.graph.StorageError(), graphstore.ErrInvalidRow) || !svc.receiptCommitFaulted ||
						svc.provedPeerGraphOwner(resetOrigin) != held {
						t.Fatalf("corrupt checked cut was not fenced: %v", err)
					}
					if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
						if _, err := view.Snapshot.Get(tarpOriginKey(view.Generation, addOrigin)); !errors.Is(err, tarp.ErrNotFound) {
							t.Fatalf("corrupt cut changed durable Add Origin: %v", err)
						}
						if _, err := view.Snapshot.Get(tarpEntryKey(view.Generation, beforeTip+1)); !errors.Is(err, tarp.ErrNotFound) {
							t.Fatalf("corrupt cut added a durable Relay entry: %v", err)
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					if err := checkCut(old, hlc.Timestamp{}, false); err != nil {
						t.Fatal(err)
					}
					return
				}
				attempts := 1
				var wantRefusal error = refusal
				if tc.existing {
					attempts, wantRefusal = 2, errReceiptEdgeAddPreimage
				}
				for range attempts {
					if err := apply(refusal); !errors.Is(err, wantRefusal) || connect.CodeOf(err) != connect.CodeUnavailable {
						t.Errorf("definite Add refusal: %v", err)
					}
					if tip, _ := rt.log.LastSeq(); tip != beforeTip || rt.GraphStore().CommittedRevision() != wantRevision ||
						rt.ReceiptStats().HighWaterMillis != wantClock || requireCommittedOriginSequence(t, svc, addOrigin) != beforeOrigin ||
						svc.publicationFaultCount != 1 || svc.pendingLocalMutation != nil || svc.receiptCommitFaulted ||
						svc.provedPeerGraphOwner(resetOrigin) != held || requireCommittedOriginSequence(t, svc, resetOrigin) != 0 ||
						rt.graph.StorageError() != nil ||
						rt.graph.EdgeCount() != wantEdges || rt.graph.ResidentEdgeCount() != 0 {
						t.Errorf("refused Add changed the cut or custody: revision %d (want %d), faults %d, Receipt fence %t, Graph fault %v",
							rt.GraphStore().CommittedRevision(), wantRevision, svc.publicationFaultCount, svc.receiptCommitFaulted, rt.graph.StorageError())
					}
					if tc.peer {
						queued := svc.pendingMutations[addOrigin][incoming.Seq]
						if queued == nil || queued.applied || queued.faulted || queued.walOp != nil || queued.originProof != nil ||
							!proto.Equal(queued.mutation, incoming) {
							t.Fatalf("peer Add did not keep only its immutable delivery: %+v", queued)
						}
					}
					if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
						if _, err := view.Snapshot.Get(tarpEntryKey(view.Generation, beforeTip+1)); !errors.Is(err, tarp.ErrNotFound) {
							t.Fatalf("refused Add changed durable Relay after %d: %v", beforeTip, err)
						}
						return checkCut(view, hlc.Timestamp{}, false)
					}); err != nil {
						t.Fatal(err)
					}
					if t.Failed() {
						return
					}
				}

				repairReset := func() {
					t.Helper()
					if err := svc.ApplyMutation(ctx, reset); err != nil || requireCommittedOriginSequence(t, svc, resetOrigin) != 1 {
						t.Fatalf("Reset Original did not select: %v", err)
					}
				}
				resetSeq, addSeq := beforeTip+2, beforeTip+1
				if tc.resetFirst {
					repairReset()
					resetSeq, addSeq = addSeq, resetSeq
				}
				if requireCommittedOriginSequence(t, svc, addOrigin) != beforeOrigin {
					t.Fatal("Reset acknowledgement selected the refused Add")
				}
				if err := apply(nil); err != nil || requireCommittedOriginSequence(t, svc, addOrigin) != beforeOrigin+1 {
					t.Fatalf("Add retry did not select once: %v", err)
				}
				entries := mustRetainedPayloads(t, rt.log)
				last := entries[len(entries)-1]
				effect, ok := last.Op.(*graphAddEffectEnvelope)
				if !ok || last.Seq != addSeq || !slices.Equal(effect.AcceptedIndexes, []uint32{0}) ||
					!proto.Equal(effect.GraphMutation().GetOp().GetAddEdges(), physical) ||
					tc.peer && !proto.Equal(effect.GraphMutation(), incoming) {
					t.Fatalf("selected Add lost the exact request and accepted positions: %+v", last)
				}
				stamp := hlcFromProto(effect.GraphMutation().GetHlc())
				if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
					return checkCut(view, stamp, tc.resetFirst)
				}); err != nil {
					t.Fatal(err)
				}
				if !tc.resetFirst {
					if svc.provedPeerGraphOwner(resetOrigin) != held || requireCommittedOriginSequence(t, svc, resetOrigin) != 0 {
						t.Fatal("Add selection crossed the detached Reset's custody")
					}
					repairReset()
				}
				addEvidence, err := encodeReceiptWALUnion(effect)
				if err != nil {
					t.Fatal(err)
				}
				checkSelected := func(view *graphstore.ReadView) error {
					t.Helper()
					assertSelectedEdgeRelayRecord(t, view.Snapshot, view.Generation, resetSeq, original)
					assertSelectedEdgeRelayRecord(t, view.Snapshot, view.Generation, addSeq, addEvidence)
					return checkCut(view, stamp, true)
				}
				if tip, _ := rt.log.LastSeq(); tip != beforeTip+2 || svc.publicationFaultCount != 0 || svc.pendingCount != 0 ||
					rt.graph.ResidentEdgeCount() != 0 || svc.pendingLocalMutation != nil {
					t.Fatal("retry and repair must settle exactly two effects without pending custody")
				}
				if err := errors.Join(rt.GraphStore().WithReadView(checkSelected), checkCut(old, hlc.Timestamp{}, false)); err != nil {
					t.Fatal(err)
				}
				if err := errors.Join(old.Close(), rt.Close()); err != nil {
					t.Fatal(err)
				}
				rt, svc = reopenCertifiedReceiptOrdinaryAddRuntime(t, cfg, wantEdges+wantBucketIncrease)
				if err := svc.ApplyMutation(ctx, reset); err != nil {
					t.Fatal(err)
				}
				if tc.peer {
					if err := svc.ApplyMutation(ctx, incoming); err != nil {
						t.Fatal(err)
					}
				}
				if tip, _ := rt.log.LastSeq(); tip != beforeTip+2 || requireCommittedOriginSequence(t, svc, addOrigin) != beforeOrigin+1 ||
					requireCommittedOriginSequence(t, svc, resetOrigin) != 1 {
					t.Fatal("Full reopen or duplicate replay changed the exact Origin and Relay")
				}
				if err := rt.GraphStore().WithReadView(checkSelected); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

func TestCertifiedReceiptOrdinaryAddRollsBackWhenOriginalRowsHaveNoScopedOwner(t *testing.T) {
	ctx := t.Context()
	rt, svc := openCertifiedReceiptOrdinaryAddRuntime(t)
	graph := rt.graph
	before := svc.LocalSeq(rt.NodeID())
	id := graphcache.ContribID{0xd1}
	req := &pb.AddEdgeRequest{ContribId: id[:], Edge: &pb.Edge{
		Tail: "b", Head: "z", Weight: 4, Expiration: timestamppb.New(time.Now().Add(-time.Second)),
	}}
	refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse born-expired Add")}
	restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Accepted: true}}, refusal)
	_, err := svc.Public().AddEdge(ctx, req)
	restore()
	if !errors.Is(err, refusal) || svc.pendingLocalMutation != nil || svc.receiptCommitFaulted || svc.LocalSeq(rt.NodeID()) != before ||
		graph.EdgeCount() != 2 || graph.ResidentEdgeCount() != 0 || graph.StorageError() != nil {
		t.Fatalf("unscopable rejected Add left an applied effect: %v", err)
	}
	req.Edge.Expiration = nil
	req.Edge.Head = "fresh"
	result, err := svc.Public().AddEdge(ctx, req)
	if err != nil || result.GetEffectiveWeight() != 4 || svc.LocalSeq(rt.NodeID()) != before+1 ||
		graph.ResidentEdgeCount() != 0 || graph.VertexCount() != 6 || len(graph.SnapshotVertices()) != 0 {
		t.Fatalf("later staged Add did not settle its implicit Vertex: %v/%v, resident Edges %d, Vertices %d",
			result, err, graph.ResidentEdgeCount(), graph.VertexCount())
	}
}

func TestCertifiedReceiptOrdinaryAddRevivesDormantEdgeEndpoint(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		elapsed, newBucket, receipt bool
	}{
		{name: "missing"},
		{name: "elapsed", elapsed: true},
		{name: "elapsed on new bucket", elapsed: true, newBucket: true},
		{name: "elapsed on new receipt-bearing bucket", elapsed: true, newBucket: true, receipt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				elapsed, newBucket := tc.elapsed, tc.newBucket
				seed, _ := openCertifiedReceiptOrdinaryAddRuntime(t)
				cfg := certifiedReceiptOrdinaryAddConfig(seed.GraphStore().Directory())
				rows, err := graphstorage.Rows()
				if err != nil {
					t.Fatal(err)
				}
				key := graphstore.EdgeKey[string]{Tail: keyspace.DataPrefix + "a", Head: keyspace.DataPrefix + "b"}
				target, tail, weight := key, "a", float32(8)
				if newBucket {
					target.Tail, tail, weight = keyspace.DataPrefix+"x", "x", 3
				}
				deadline := time.Now().Add(time.Minute)
				// Prepare the accepted dormant Edge with either a physically
				// absent endpoint or a cold endpoint that expires below.
				if err := seed.GraphStore().UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, batch graphstore.Writer) error {
					if !elapsed {
						return rows.DeleteVertex(batch, gen, key.Head)
					}
					vertex, found, err := rows.GetVertex(snap, gen, key.Head)
					if err != nil || !found {
						t.Fatalf("starting endpoint = %t/%v", found, err)
					}
					vertex.Expiration = deadline
					vertex.Value.Expiration = timestamppb.New(deadline)
					return rows.PutVertex(batch, gen, key.Head, vertex)
				}); err != nil {
					t.Fatal(err)
				}
				if err := seed.Close(); err != nil {
					t.Fatal(err)
				}
				rt, svc := reopenCertifiedReceiptOrdinaryAddRuntime(t, cfg, 2)
				db := rt.GraphStore()
				old, err := db.Read()
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = old.Close() })
				prior, found, err := rows.GetVertexHeader(ctx, old.Snapshot, old.Generation, key.Head)
				if err != nil || found != elapsed {
					t.Fatalf("dormant endpoint preimage = %+v/%t/%v", prior, found, err)
				}
				if elapsed {
					time.Sleep(time.Until(deadline))
				}
				if _, err := svc.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: "b"}); connect.CodeOf(err) != connect.CodeNotFound {
					t.Fatalf("dormant endpoint still served before Add: %v", err)
				}
				id := graphcache.ContribID{0xd5}
				req := &pb.AddEdgeRequest{ContribId: id[:], Edge: &pb.Edge{Tail: tail, Head: "b", Weight: 3}}
				if tc.receipt {
					req.ReceiptContext = publicReceiptContext(t, rt, 0x31, 1)
				}
				refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse dormant endpoint revival")}
				restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Accepted: true, Effective: weight}}, refusal)
				seq := svc.LocalSeq(rt.NodeID())
				_, err = svc.Public().AddEdge(ctx, req)
				restore()
				if !errors.Is(err, refusal) || svc.LocalSeq(rt.NodeID()) != seq || svc.receiptCommitFaulted || rt.graph.StorageError() != nil {
					t.Fatalf("definite dormant Add refusal = %v", err)
				}
				if err := db.WithReadView(func(view *graphstore.ReadView) error {
					head, found, err := rows.GetVertexHeader(ctx, view.Snapshot, view.Generation, key.Head)
					if err != nil || found != elapsed || head != prior {
						t.Fatalf("definite refusal changed the selected endpoint: %+v/%t/%v", head, found, err)
					}
					if _, found, err := rows.GetSource(view.Snapshot, view.Generation, target, graphstore.SourceID{ContribID: id}); err != nil || found {
						t.Fatalf("definite refusal published the Source: %t/%v", found, err)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if svc.pendingLocalMutation != nil || rt.graph.ResidentEdgeCount() != 0 {
					t.Fatal("definite refusal retained a dormant endpoint revival")
				}
				replay, err := svc.Public().AddEdge(ctx, req)
				if err != nil || replay.GetEffectiveWeight() != weight || svc.LocalSeq(rt.NodeID()) != seq+1 ||
					rt.graph.ResidentEdgeCount() != 0 || len(rt.graph.SnapshotVertices()) != 0 {
					t.Fatalf("dormant Add repair/retry = %v/%v, resident Edge count %d", replay, err, rt.graph.ResidentEdgeCount())
				}
				if oldBefore, found, err := rows.GetVertexHeader(ctx, old.Snapshot, old.Generation, key.Head); err != nil || found != elapsed || oldBefore != prior {
					t.Fatalf("old dormant endpoint pin = %+v/%t/%v", oldBefore, found, err)
				}
				if err := errors.Join(old.Close(), rt.Close()); err != nil {
					t.Fatal(err)
				}
				wantEdges := 2
				if newBucket {
					wantEdges++
				}
				reopened, next := reopenCertifiedReceiptOrdinaryAddRuntime(t, cfg, wantEdges)
				if reply, err := next.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: "b"}); err != nil || reply.GetVertex().GetExpiration() != nil {
					t.Fatalf("reopened permanent endpoint = %v/%v", reply, err)
				}
				if reply, err := next.Public().GetEdge(ctx, &pb.GetEdgeRequest{Tail: tail, Head: "b"}); err != nil ||
					reply.GetEdge().GetWeight() != weight || next.LocalSeq(reopened.NodeID()) != seq+1 || reopened.graph.ResidentEdgeCount() != 0 {
					t.Fatalf("reopened dormant Edge = %v/%v", reply, err)
				}
				if tc.receipt {
					original, err := next.Public().AddEdge(ctx, req)
					if err != nil || !proto.Equal(original, replay) || next.LocalSeq(reopened.NodeID()) != seq+1 {
						t.Fatalf("reopened Add original = %v/%v, want %v", original, err, replay)
					}
				}
			})
		})
	}
}

func TestCertifiedReceiptPeerBornExpiredAppendStagesEndpoint(t *testing.T) {
	checkCertifiedPeerBornExpiredAppend(t, true, "", 0)
}

func TestCertifiedPeerBornExpiredAppendBesideNewEdge(t *testing.T) {
	t.Run("GraphOnly", func(t *testing.T) { checkCertifiedPeerBornExpiredAppend(t, false, "isolated-tail", 0) })
	t.Run("Receipt", func(t *testing.T) { checkCertifiedPeerBornExpiredAppend(t, true, "isolated-tail", 0) })
}

func TestCertifiedPeerBornExpiredAppendBesideNewEdgeWithSharedHead(t *testing.T) {
	t.Run("GraphOnly", func(t *testing.T) { checkCertifiedPeerBornExpiredAppend(t, false, "head", 0) })
	t.Run("Receipt", func(t *testing.T) { checkCertifiedPeerBornExpiredAppend(t, true, "head", 0) })
}

func TestCertifiedPeerBornExpiredAppendBesideNewEdgeWithFiniteSharedHead(t *testing.T) {
	t.Run("GraphOnly", func(t *testing.T) { checkCertifiedPeerBornExpiredAppend(t, false, "head", 45*time.Minute) })
	t.Run("Receipt", func(t *testing.T) { checkCertifiedPeerBornExpiredAppend(t, true, "head", 45*time.Minute) })
}

func TestCertifiedPeerBornExpiredAppendBesideNewEdgeRevivesSharedHead(t *testing.T) {
	t.Run("GraphOnly", func(t *testing.T) { checkCertifiedPeerBornExpiredAppend(t, false, "head", -time.Second) })
	t.Run("Receipt", func(t *testing.T) { checkCertifiedPeerBornExpiredAppend(t, true, "head", -time.Second) })
}

func checkCertifiedPeerBornExpiredAppend(t *testing.T, receipts bool, newTail string, sharedHeadFromDeadline time.Duration) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		newEdge := newTail != ""
		finiteSharedHead := sharedHeadFromDeadline > 0
		revivesHead := sharedHeadFromDeadline < 0
		cfg := certifiedReceiptOrdinaryAddConfig(t.TempDir())
		open := func(fresh bool, wantEdges int) (*ServingRuntime, *Executor) {
			t.Helper()
			if receipts {
				return openCertifiedReceiptOrdinaryAddDatabase(t, cfg, fresh, wantEdges)
			}
			rt := openDurableD3SnapshotTestRuntime(t, cfg.Path, cfg.NodeID[0])
			svc := rt.Executor().WithTombstoneTTL(time.Hour)
			if err := rt.CertifyInstallation(svc, rt.Replication()); err != nil {
				t.Fatal(err)
			}
			if !rt.graph.UsesSettledUnprojectedEdgeHeaders() || rt.graph.ResidentEdgeCount() != 0 || rt.graph.EdgeCount() != wantEdges {
				t.Fatalf("expected %d certified GraphOnly Edges, got %d (%d resident)", wantEdges, rt.graph.EdgeCount(), rt.graph.ResidentEdgeCount())
			}
			return rt, svc
		}
		seed, svc := open(true, 0)
		deadline := time.Now().Add(time.Minute)
		put := &pb.PutVerticesRequest{
			Vertices: []*pb.Vertex{{Key: "tail", Value: &pb.Vertex_String_{String_: "selected finite"}, Expiration: timestamppb.New(deadline)}},
		}
		if receipts {
			put.ReceiptContext = publicReceiptContext(t, seed, 0xe1, 1)
		}
		if _, err := svc.Public().PutVertices(ctx, put); err != nil {
			t.Fatal(err)
		}
		const newHead, newTailValue = "absent-head", "selected payload"
		var newTailExpiry time.Time
		if newEdge {
			vertex := &pb.Vertex{Key: newTail, Value: &pb.Vertex_String_{String_: newTailValue}}
			if sharedHeadFromDeadline != 0 {
				newTailExpiry = deadline.Add(sharedHeadFromDeadline)
				vertex.Expiration = timestamppb.New(newTailExpiry)
			}
			if _, err := svc.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: vertex}); err != nil {
				t.Fatal(err)
			}
		}
		const weight = float32(5)
		kept, expired := graphcache.ContribID{0xe2}, graphcache.ContribID{0xe3}
		if _, err := svc.Public().AddEdge(ctx, &pb.AddEdgeRequest{
			Edge: &pb.Edge{Tail: "tail", Head: "head", Weight: weight}, ContribId: kept[:],
		}); err != nil {
			t.Fatal(err)
		}
		if err := seed.Close(); err != nil {
			t.Fatal(err)
		}
		rt, svc := open(false, 1)
		if len(rt.graph.SnapshotVertices()) != 0 {
			t.Fatal("qualified cut retained a Vertex descriptor")
		}
		rows, err := diskRows()
		if err != nil {
			t.Fatal(err)
		}
		old, err := rt.GraphStore().Read()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = old.Close() })
		key := graphstore.EdgeKey[string]{Tail: keyspace.DataPrefix + "tail", Head: keyspace.DataPrefix + "head"}
		before, found, err := rows.GetVertex(old.Snapshot, old.Generation, key.Tail)
		if err != nil || !found || !before.Expiration.Equal(deadline) || before.Value.GetString_() != "selected finite" {
			t.Fatalf("selected finite endpoint = %+v/%t/%v", before, found, err)
		}
		head, found, err := rows.GetVertexHeader(ctx, old.Snapshot, old.Generation, key.Head)
		if err != nil || !found || !head.Metadata.Expiration.Equal(newTailExpiry) {
			t.Fatalf("selected head = %+v/%t/%v, wanted expiry %v", head, found, err, newTailExpiry)
		}
		barrierKey := graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: key.Tail}
		barrier, _, err := rows.GetFloor(old.Snapshot, old.Generation, barrierKey)
		if err != nil {
			t.Fatal(err)
		}
		tombstoneKey := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: key.Tail}
		tombstone, _, err := rows.GetFloor(old.Snapshot, old.Generation, tombstoneKey)
		if err != nil {
			t.Fatal(err)
		}
		header, found, err := rows.GetEdge(old.Snapshot, old.Generation, key)
		if err != nil || !found {
			t.Fatalf("selected Edge = %+v/%t/%v", header, found, err)
		}
		floors, err := rows.ReadEdgeCausalFloors(ctx, old.Rows(), key)
		if err != nil {
			t.Fatal(err)
		}
		sourceID := graphstore.SourceID{ContribID: kept}
		source, found, err := rows.GetSource(old.Snapshot, old.Generation, key, sourceID)
		if err != nil || !found || source.Weight != weight || !source.Expiration.IsZero() {
			t.Fatalf("selected permanent Source = %+v/%t/%v", source, found, err)
		}
		var receiptKey, receipt []byte
		var receiptCount uint64
		if receipts {
			receiptCount = 1
			receiptKey = append(tarpServiceKey(old.Generation, tarpReceiptRow), put.GetReceiptContext().GetOperationIds()[0]...)
			receipt, err = old.Snapshot.Get(receiptKey)
			if err != nil || len(receipt) == 0 {
				t.Fatalf("selected Receipt bytes = %d/%v", len(receipt), err)
			}
		}
		readWitness := func(owner *ServingRuntime, view *graphstore.ReadView) TarpBackupWitness {
			t.Helper()
			witness, err := owner.TarpBackupWitness(view.Snapshot, view.Generation)
			if err != nil || witness.ReceiptCount != receiptCount {
				t.Fatalf("selected Receipt/Relay witness = %+v/%v", witness, err)
			}
			if receipts {
				if raw, err := view.Snapshot.Get(receiptKey); err != nil || !bytes.Equal(raw, receipt) {
					t.Fatalf("selected Receipt row changed: %v", err)
				}
			}
			return witness
		}
		oldWitness := readWitness(rt, old)
		time.Sleep(time.Until(deadline))
		if _, err := svc.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: "tail"}); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("elapsed endpoint still served before Add: %v", err)
		}
		origin := hlc.NodeID{0xe4}
		elapsed := deadline.Add(-time.Second)
		adds := &pb.AddEdgesRequest{
			Edges: []*pb.Edge{
				{Tail: key.Tail, Head: key.Head, Weight: 50},
				{Tail: key.Tail, Head: key.Head, Weight: 7, Expiration: timestamppb.New(elapsed)},
			},
			ContribIds: [][]byte{kept[:], expired[:]},
		}
		newKey := graphstore.EdgeKey[string]{Tail: keyspace.DataPrefix + newTail, Head: keyspace.DataPrefix + newHead}
		liveExpiry, liveID := deadline.Add(time.Hour), graphcache.ContribID{0xe5}
		if finiteSharedHead {
			liveExpiry = deadline.Add(30 * time.Minute)
		}
		const liveWeight = float32(-3)
		want := graphcache.EdgeAddOutcomes{{Effective: weight}, {Accepted: true, Effective: weight}}
		accepted := []uint32{1}
		wantEdges := 1
		var newTailBefore graphstore.VertexHeader
		if newEdge {
			newTailBefore, found, err = rows.GetVertexHeader(ctx, old.Snapshot, old.Generation, newKey.Tail)
			if err != nil || !found || !newTailBefore.Metadata.Expiration.Equal(newTailExpiry) || newTailBefore.PayloadBytes == 0 {
				t.Fatalf("new Edge needs a selected tail: %+v/%t/%v", newTailBefore, found, err)
			}
			adds.Edges = append(adds.Edges, &pb.Edge{
				Tail: newKey.Tail, Head: newKey.Head, Weight: liveWeight, Expiration: timestamppb.New(liveExpiry),
			})
			adds.ContribIds = append(adds.ContribIds, liveID[:])
			want = append(want, graphcache.EdgeAddOutcome{Accepted: true, Effective: liveWeight})
			accepted = append(accepted, 2)
			wantEdges++
		}
		delivery := &pb.Mutation{
			NamespaceFormat: keyspace.Version, Origin: origin[:], Seq: 1, Hlc: newHLC(time.Now().UnixNano(), origin),
			Op: &pb.MutationOp{Op: &pb.MutationOp_AddEdges{AddEdges: adds}},
		}
		stamp := hlcFromProto(delivery.GetHlc())
		clocked := oldWitness
		wantClockRevision := old.Revision
		if receipts {
			wantClockRevision++
			clocked.ReceiptHighWaterMillis = time.Unix(0, stamp.WallNs).UnixMilli()
			if clocked.ReceiptHighWaterMillis <= oldWitness.ReceiptHighWaterMillis {
				t.Fatal("fixture needs an independent CLOCK advance")
			}
		}
		checkNewEdge := func(view *graphstore.ReadView, selected bool) error {
			t.Helper()
			gen, snap := view.Generation, view.Snapshot
			if revivesHead && selected {
				if got, present, err := rows.GetVertex(snap, gen, newKey.Tail); err != nil || !present ||
					got.HLC != newTailBefore.Metadata.HLC || !got.Expiration.Equal(liveExpiry) || got.Value.GetValue() != nil {
					t.Fatalf("revived shared Vertex: %+v/%t/%v", got, present, err)
				}
			} else {
				if got, present, err := rows.GetVertexHeader(ctx, snap, gen, newKey.Tail); err != nil || !present || got != newTailBefore {
					t.Fatalf("added incidence changed the selected Vertex: %+v/%t/%v, want %+v", got, present, err, newTailBefore)
				}
				if got, present, err := rows.GetVertex(snap, gen, newKey.Tail); err != nil || !present || got.Value.GetString_() != newTailValue {
					t.Fatalf("added incidence changed the selected Vertex payload: %+v/%t/%v", got, present, err)
				}
			}
			if sharedHeadFromDeadline != 0 {
				for _, kind := range [...]graphstore.FloorKind{graphstore.VertexBarrier, graphstore.VertexTombstone} {
					floor := graphstore.FloorKey[string]{Kind: kind, Key: newKey.Tail}
					if got, present, err := rows.GetFloor(snap, gen, floor); err != nil || present {
						t.Fatalf("unexpected shared Vertex floor %v: %+v/%t/%v", kind, got, present, err)
					}
				}
			}
			if got, present, err := rows.GetVertex(snap, gen, newKey.Head); err != nil || present != selected ||
				present && (!got.Expiration.Equal(liveExpiry) || got.Value.GetValue() != nil || got.HLC != (hlc.Timestamp{})) {
				t.Fatalf("implicit head selected=%t: %+v/%t/%v", selected, got, present, err)
			}
			wantTail, wantHead := graphstore.TopologyDegree{}, graphstore.TopologyDegree{}
			if newKey.Tail == key.Head {
				wantTail.In = 1
			}
			if selected {
				wantTail.Out, wantHead.In = 1, 1
			}
			if got, err := rows.GetTopologyDegree(snap, gen, newKey.Tail); err != nil || got != wantTail {
				t.Fatalf("new tail degree = %+v/%v, want %+v", got, err, wantTail)
			}
			if got, err := rows.GetTopologyDegree(snap, gen, newKey.Head); err != nil || got != wantHead {
				t.Fatalf("new head degree = %+v/%v, want %+v", got, err, wantHead)
			}
			if !selected {
				return rows.VerifyNoEdgeRows(ctx, snap, gen, newKey)
			}
			header, present, err := rows.GetEdge(snap, gen, newKey)
			if err != nil || !present || header != (graphstore.Edge{}) {
				t.Fatalf("new OUT = %+v/%t/%v", header, present, err)
			}
			id := graphstore.SourceID{ContribID: liveID}
			wantSource := graphstore.Source{HLC: stamp, Weight: liveWeight, Expiration: liveExpiry}
			if got, present, err := rows.GetSource(snap, gen, newKey, id); err != nil || !present || !got.Equal(wantSource) {
				t.Fatalf("new primary Source = %+v/%t/%v, want %+v", got, present, err, wantSource)
			}
			count := 0
			if err := rows.VisitOrderedEdgeSources(ctx, view, newKey, header, func(gotID graphstore.SourceID, source graphstore.Source) error {
				if gotID != id || !source.Equal(wantSource) {
					t.Fatalf("new ordered Source = %+v/%+v, want %+v/%+v", gotID, source, id, wantSource)
				}
				count++
				return nil
			}); err != nil || count != 1 {
				t.Fatalf("new ordered Source count = %d/%v", count, err)
			}
			return rows.CheckIncomingEdge(snap, gen, newKey)
		}
		checkRows := func(view *graphstore.ReadView, selected, reopened bool) error {
			t.Helper()
			gen, snap := view.Generation, view.Snapshot
			if gen != old.Generation {
				t.Fatalf("generation = %d, want %d", gen, old.Generation)
			}
			vertex, present, err := rows.GetVertex(snap, gen, key.Tail)
			if err != nil || present == reopened || present && (vertex.HLC != before.HLC ||
				selected && (!vertex.Expiration.Equal(elapsed) || vertex.Value.GetValue() != nil) ||
				!selected && (!vertex.Expiration.Equal(deadline) || !proto.Equal(vertex.Value, before.Value))) {
				t.Fatalf("endpoint selected=%t reopened=%t: %+v/%t/%v", selected, reopened, vertex, present, err)
			}
			if !revivesHead {
				if got, present, err := rows.GetVertexHeader(ctx, snap, gen, key.Head); err != nil || !present || got != head {
					t.Fatalf("selected head changed: %+v/%t/%v, want %+v", got, present, err, head)
				}
			}
			wantBarrier := barrier
			if reopened {
				wantBarrier.HLC = before.HLC
			}
			if got, _, err := rows.GetFloor(snap, gen, barrierKey); err != nil || got != wantBarrier {
				t.Fatalf("Vertex barrier = %+v/%v, want %+v", got, err, wantBarrier)
			}
			if got, _, err := rows.GetFloor(snap, gen, tombstoneKey); err != nil || got != tombstone {
				t.Fatalf("Vertex tombstone = %+v/%v, want %+v", got, err, tombstone)
			}
			if degree, err := rows.GetTopologyDegree(snap, gen, key.Tail); err != nil || degree != (graphstore.TopologyDegree{Out: 1}) {
				t.Fatalf("endpoint degree = %+v/%v", degree, err)
			}
			if got, present, err := rows.GetEdge(snap, gen, key); err != nil || !present || got != header {
				t.Fatalf("selected Edge = %+v/%t/%v, want %+v", got, present, err, header)
			}
			if got, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), key); err != nil || got != floors {
				t.Fatalf("selected Edge floors = %+v/%v, want %+v", got, err, floors)
			}
			count := 0
			if err := rows.VisitOrderedEdgeSources(ctx, view, key, header, func(id graphstore.SourceID, got graphstore.Source) error {
				if id != sourceID || !got.Equal(source) {
					t.Fatalf("selected Source = %+v/%+v, want %+v/%+v", id, got, sourceID, source)
				}
				count++
				return nil
			}); err != nil || count != 1 {
				t.Fatalf("selected Source count = %d/%v", count, err)
			}
			if err := rows.CheckIncomingEdge(snap, gen, key); err != nil {
				return err
			}
			if newEdge {
				return checkNewEdge(view, selected)
			}
			return nil
		}

		refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse certified peer Add")}
		stage := rt.tarp.stage
		defer func() { rt.tarp.stage = stage }()
		var writer graphcache.StorageRowWriter[string, *pb.Vertex]
		var outcomes graphcache.EdgeAddOutcomes
		calls, staged := 0, 0
		rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
			keys graphcache.StorageKeys[string], owner graphcache.StorageRowWriter[string, *pb.Vertex],
		) error {
			writer = owner
			calls++
			if err := stage(ctx, gen, snap, batch, keys, owner); err != nil {
				return err
			}
			staged++
			if tx, ok := owner.(*graphcache.EdgeAddTransaction[string, *pb.Vertex]); ok {
				outcomes = tx.Result()
			}
			if staged == 1 {
				return refusal
			}
			return nil
		}
		err = svc.ApplyMutation(ctx, delivery)
		if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			if got := readWitness(rt, view); got != clocked || view.Revision != wantClockRevision {
				t.Fatalf("unselected revision = %d from %d, want %d; witness %+v, want %+v",
					view.Revision, old.Revision, wantClockRevision, got, clocked)
			}
			if _, err := view.Snapshot.Get(tarpOriginKey(view.Generation, origin)); !errors.Is(err, tarp.ErrNotFound) {
				t.Fatalf("unselected Add wrote an Origin row: %v", err)
			}
			return checkRows(view, false, false)
		}); err != nil {
			t.Fatal(err)
		}
		pending := svc.pendingMutations[origin][1]
		var definite *mutationlog.DefiniteWALAbort
		if !errors.Is(err, refusal) || !errors.As(err, &definite) || calls != 1 || staged != 1 ||
			pending == nil || !proto.Equal(pending.mutation, delivery) || pending.applied || pending.faulted || pending.walOp != nil ||
			pending.originProof != nil || svc.pendingGraphOwners[origin] != nil || svc.publicationFaultCount != 0 || svc.receiptCommitFaulted {
			var positions []uint32
			var sameDelivery, typedOwner bool
			if pending != nil {
				if effect, ok := pending.walOp.(*graphAddEffectEnvelope); ok {
					positions = effect.AcceptedIndexes
					sameDelivery = proto.Equal(effect.GraphMutation(), delivery)
					typedOwner = effect.ownedRows != nil
				}
			}
			t.Fatalf("peer Add did not leave only the unapplied delivery: writer=%T calls=%d staged=%d pending=%+v faults=%d Original matches=%t accepted=%v typedOwner=%t error=%v",
				writer, calls, staged, pending, svc.publicationFaultCount, sameDelivery, positions, typedOwner, err)
		}
		if got := requireCommittedOriginSequence(t, svc, origin); got != 0 {
			t.Fatalf("unselected Add committed Origin %d", got)
		}
		if rt.graph.EdgeCount() != 1 || rt.graph.ResidentEdgeCount() != 0 || len(rt.graph.SnapshotVertices()) != 0 {
			t.Fatal("definitely refused Add left an applied Graph projection")
		}
		if !slices.Equal(outcomes, want) {
			t.Fatalf("refused Add outcomes = %+v, want %+v", outcomes, want)
		}
		if err := svc.ApplyMutation(ctx, delivery); err != nil || calls != 2 || staged != 2 || !slices.Equal(outcomes, want) ||
			rt.GraphStore().CommittedRevision() != wantClockRevision+1 || svc.pendingMutations[origin][1] != nil {
			t.Fatalf("retry did not apply once: %v, writer=%T calls=%d staged=%d outcomes=%+v", err, writer, calls, staged, outcomes)
		}
		if finiteSharedHead {
			for _, vertex := range rt.graph.SnapshotVertices() {
				if vertex.Key == newKey.Tail {
					t.Fatal("new incidence promoted the unchanged finite endpoint")
				}
			}
		}
		rt.tarp.stage = stage
		if got := readWitness(rt, old); got != oldWitness {
			t.Fatalf("retry changed independent old pin: %+v, want %+v", got, oldWitness)
		}
		if _, err := old.Snapshot.Get(tarpOriginKey(old.Generation, origin)); !errors.Is(err, tarp.ErrNotFound) {
			t.Fatalf("retry changed the Origin on the old pin: %v", err)
		}
		if err := errors.Join(checkRows(old, false, false), old.Close()); err != nil {
			t.Fatal(err)
		}
		checkSelected := func(owner *ServingRuntime, svc *Executor, reopened bool) TarpBackupWitness {
			t.Helper()
			var witness TarpBackupWitness
			if err := owner.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				witness = readWitness(owner, view)
				raw, err := view.Snapshot.Get(tarpOriginKey(view.Generation, origin))
				if err != nil {
					return err
				}
				if row, err := readTarpOrigin(raw, origin); err != nil || row.LastSeq != 1 || row.LastHLC != stamp {
					t.Fatalf("selected Origin = %+v/%v, want seq 1 at %v", row, err, stamp)
				}
				return checkRows(view, true, reopened)
			}); err != nil {
				t.Fatal(err)
			}
			entries := mustRetainedPayloads(t, owner.log)
			last := entries[len(entries)-1]
			effect, ok := last.Op.(*graphAddEffectEnvelope)
			want := clocked
			want.LocalSeq, want.Digest = clocked.LocalSeq+1, witness.Digest
			want.OriginCount, want.OriginRoot = clocked.OriginCount+1, witness.OriginRoot
			want.Clock = witness.Clock
			if !ok || last.Seq != want.LocalSeq || last.HLC != stamp || witness != want ||
				witness.Digest == clocked.Digest || witness.OriginRoot == clocked.OriginRoot ||
				witness.Clock.WallNs < stamp.WallNs || witness.Clock.NodeID != witness.NodeID ||
				!proto.Equal(effect.GraphMutation(), delivery) || !slices.Equal(effect.AcceptedIndexes, accepted) ||
				requireCommittedOriginSequence(t, svc, origin) != 1 {
				t.Fatalf("selected Add Relay/Origin/Receipt = %+v/%+v, want witness %+v", last, witness, want)
			}
			if next := owner.clock.Now(); !stamp.Less(next) {
				t.Fatalf("local HLC %v did not follow selected peer %v", next, stamp)
			}
			return witness
		}
		selected := checkSelected(rt, svc, false)
		if err := rt.Close(); err != nil {
			t.Fatal(err)
		}
		reopened, next := open(false, wantEdges)
		revision := reopened.GraphStore().CommittedRevision()
		if got := checkSelected(reopened, next, true); got != selected {
			t.Fatalf("Full reopen changed selected witness: %+v, want %+v", got, selected)
		}
		if err := next.ApplyMutation(ctx, delivery); err != nil || reopened.GraphStore().CommittedRevision() != revision ||
			checkSelected(reopened, next, true) != selected {
			t.Fatalf("duplicate after Full reopen changed the selected cut: %v", err)
		}
	})
}

func certifiedReceiptOrdinaryAddConfig(dir string) ReceiptDatabaseConfig {
	cfg := durableRuntimeTestConfig(dir)
	cfg.NamespaceFormat, cfg.DefaultTTL = keyspace.Version, 0
	cfg.ConfigureGraph = func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
		graph.RetainDanglingEdgeHistory()
		graphcache.EnableStorageKeyPrefixIndex(graph)
		return nil
	}
	return cfg
}

func openCertifiedReceiptOrdinaryAddRuntime(t *testing.T) (*ServingRuntime, *Executor) {
	t.Helper()
	ctx, dir := t.Context(), t.TempDir()
	cfg := certifiedReceiptOrdinaryAddConfig(dir)
	seed, service := openTarpReceiptTestRuntime(t, dir, cfg, true)
	if _, err := service.Public().PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
		{Key: "a"}, {Key: "b"}, {Key: "x"}, {Key: "y"}, {Key: "z"},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Public().AddEdges(ctx, &pb.AddEdgesRequest{Edges: []*pb.Edge{
		{Tail: "a", Head: "b", Weight: 5}, {Tail: "x", Head: "y", Weight: 2},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	return reopenCertifiedReceiptOrdinaryAddRuntime(t, cfg, 2)
}

func reopenCertifiedReceiptOrdinaryAddRuntime(t *testing.T, cfg ReceiptDatabaseConfig, wantEdges int) (*ServingRuntime, *Executor) {
	t.Helper()
	return openCertifiedReceiptOrdinaryAddDatabase(t, cfg, false, wantEdges)
}

func openCertifiedReceiptOrdinaryAddDatabase(t *testing.T, cfg ReceiptDatabaseConfig, fresh bool, wantEdges int) (*ServingRuntime, *Executor) {
	t.Helper()
	ctx := t.Context()
	open := graphstore.OpenExisting
	if fresh {
		open = graphstore.Open
	}
	db, err := open(ctx, cfg.Path, cfg.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0)
	if err := cfg.ConfigureGraph(graph); err != nil {
		t.Fatal(err)
	}
	stage, err := RestoreNamespacedReceiptStorage(ctx, graph, db)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := NewTarpReceiptServingRuntime(ctx, graph, db, stage, cfg, fresh)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	service, replication := rt.Executor().WithTombstoneTTL(time.Hour), rt.Replication()
	if err := rt.CertifyInstallation(service, replication); err != nil {
		t.Fatal(err)
	}
	if err := rt.CertifyReceiptBackup(service, replication); err != nil {
		t.Fatal(err)
	}
	if err := rt.ActivatePublicReceipts(service, replication); err != nil {
		t.Fatal(err)
	}
	if !graph.UsesSettledUnprojectedEdgeHeaders() || graph.ResidentEdgeCount() != 0 || graph.EdgeCount() != wantEdges {
		t.Fatalf("Receipt fixture reopened with %d Edges (%d resident), want %d certified durable Edges",
			graph.EdgeCount(), graph.ResidentEdgeCount(), wantEdges)
	}
	return rt, service
}

func TestGraphOnlyPeerResetBatchKeepsIndependentPendingAddRows(t *testing.T) {
	t.Run("Put", func(t *testing.T) { checkGraphOnlyPeerResetBatch(t, false, 2, "") })
	t.Run("Delete", func(t *testing.T) { checkGraphOnlyPeerResetBatch(t, true, 2, "") })
	t.Run("PutMixed", func(t *testing.T) { checkGraphOnlyPeerResetBatch(t, false, 1, "") })
	t.Run("DeleteMixed", func(t *testing.T) { checkGraphOnlyPeerResetBatch(t, true, 1, "") })
	t.Run("PutWithPendingVertexDelete", func(t *testing.T) { checkGraphOnlyPeerResetBatch(t, false, 2, "a") })
	t.Run("PutWithDisjointPendingVertexDelete", func(t *testing.T) { checkGraphOnlyPeerResetBatch(t, false, 2, "unrelated") })
}

func TestGraphOnlyPointResetOverPendingAdd(t *testing.T) {
	for _, tc := range []struct {
		name, operation  string
		refuse, addFirst bool
	}{
		{name: "local Delete selects", operation: "local Delete"},
		{name: "local Delete retries first", operation: "local Delete", refuse: true},
		{name: "local Delete retries second", operation: "local Delete", refuse: true, addFirst: true},
		{name: "peer Delete retries first", operation: "peer Delete", refuse: true},
		{name: "peer Delete retries second", operation: "peer Delete", refuse: true, addFirst: true},
		{name: "peer Put retries first", operation: "peer Put", refuse: true},
		{name: "peer Put retries second", operation: "peer Put", refuse: true, addFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, dir := t.Context(), t.TempDir()
			rt, service := openNamespacedStoredPrefixRuntime(t, dir)
			service.WithTombstoneTTL(time.Hour)
			api := service.Public()
			key := graphstore.EdgeKey[string]{Tail: "data:tail", Head: "data:head"}
			if _, err := api.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "tail", Head: "head", Weight: 1}}); err != nil {
				t.Fatal(err)
			}
			if !rt.graph.UsesSettledUnprojectedEdgeHeaders() {
				t.Fatal("fixture does not serve certified settled headers")
			}
			old, err := rt.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			rows, err := graphstorage.Rows()
			if err != nil {
				t.Fatal(err)
			}
			base := rt.clock.Now().WallNs
			addOrigin, resetOrigin, id := hlc.NodeID{0x74}, hlc.NodeID{0x76}, graphcache.ContribID{0x75}
			add := &pb.Mutation{Origin: addOrigin[:], Seq: 1, Hlc: newHLC(base+2, addOrigin), NamespaceFormat: keyspace.Version,
				Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
					Edge: &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: 5}, ContribId: id[:],
				}}}}
			refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse prepared publication")}
			restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Accepted: true, Effective: 6}}, refusal)
			err = retainPeerGraphOriginalForTest(t, service, add)
			restore()
			held := service.provedPeerGraphOwner(addOrigin)
			if !errors.Is(err, refusal) || held == nil || requireCommittedOriginSequence(t, service, addOrigin) != 0 || service.publicationFaultCount != 1 {
				t.Fatalf("prior Add did not retain its applied Original: %v", err)
			}
			addRecord := pendingEdgeRelayRecord(t, service, addOrigin)
			input := &pb.EdgeKey{Tail: "tail", Head: "head"}
			local, put := tc.operation == "local Delete", tc.operation == "peer Put"
			var wire *pb.Mutation
			if local {
				resetOrigin = rt.NodeID()
			} else {
				wire = &pb.Mutation{Origin: resetOrigin[:], Seq: 1, NamespaceFormat: keyspace.Version}
				if put {
					wire.Hlc = newHLC(base+1, resetOrigin) // The later Add Source must survive.
					wire.Op = &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_PutEdge{PutEdge: &pb.PutEdgeRequest{
						Edge: &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: 7},
					}}}
				} else {
					wire.Hlc = newHLC(base+3, resetOrigin) // The Delete must mask the pending Source.
					wire.TombstoneExpiration = timestamppb.New(time.Now().Add(time.Minute))
					wire.Op = &pb.MutationOp{Op: &pb.MutationOp_DeleteEdge{DeleteEdge: &pb.DeleteEdgeRequest{Tail: key.Tail, Head: key.Head}}}
				}
			}
			before := requireCommittedOriginSequence(t, service, resetOrigin)
			if local {
				if res, err := api.DeleteEdges(ctx, &pb.DeleteEdgesRequest{Edges: []*pb.EdgeKey{input, {Tail: "tail", Head: "missing"}}}); res != nil ||
					connect.CodeOf(err) != connect.CodeUnavailable || requireCommittedOriginSequence(t, service, resetOrigin) != before || service.pendingLocalMutation != nil {
					t.Fatalf("partially eligible batch crossed pending Add = %v/%v", res, err)
				}
			}
			apply := func() error {
				if !local {
					return service.ApplyMutation(ctx, wire)
				}
				res, err := api.DeleteEdges(ctx, &pb.DeleteEdgesRequest{Edges: []*pb.EdgeKey{input, input}})
				if err == nil && (res.GetDeleted() != 1 || !slices.Equal(res.GetExisted(), []bool{true, false})) || err != nil && res != nil {
					t.Fatalf("duplicate exact Delete = %v/%v", res, err)
				}
				return err
			}
			tip, _ := rt.log.LastSeq()
			resident := rt.graph.ResidentEdgeCount()
			attempts := 0
			write := rt.tarp.stage
			err = func() error {
				rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, w graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
					if _, ok := writer.(*graphcache.EdgeResetTransaction[string, *pb.Vertex]); !ok {
						t.Fatalf("overlapping operation used %T instead of the scoped Reset writer", writer)
					}
					attempts++
					if err := write(ctx, gen, snap, w, keys, writer); err != nil || !tc.refuse {
						return err
					}
					return refusal
				}
				defer func() { rt.tarp.stage = write }()
				return apply()
			}()
			if attempts != 1 {
				t.Fatalf("overlapping operation reached WAL staging %d times: %v", attempts, err)
			}
			if tc.refuse {
				if last, _ := rt.log.LastSeq(); !errors.Is(err, refusal) || last != tip || rt.GraphStore().CommittedRevision() != old.Revision ||
					requireCommittedOriginSequence(t, service, resetOrigin) != before || service.pendingLocalMutation != nil ||
					service.publicationFaultCount != 1 || service.provedPeerGraphOwner(addOrigin) != held || rt.graph.ResidentEdgeCount() != resident {
					t.Fatalf("refused operation changed the selected cut or added applied ownership: %v, faults %d", err, service.publicationFaultCount)
				}
				if weight, found := rt.graph.GetWeight(key.Tail, key.Head); !found || weight != 6 {
					t.Fatalf("refusal changed the prior accepted fold: %g/%t", weight, found)
				}
				if !local {
					pending := service.pendingMutations[resetOrigin][1]
					if pending == nil || pending.applied || pending.faulted || pending.walOp != nil || pending.originProof != nil ||
						!proto.Equal(pending.mutation, wire) {
						t.Fatalf("refusal did not retain just the sender delivery: %+v", pending)
					}
				}
			} else if err != nil {
				t.Fatal(err)
			}
			repairAdd := func() {
				t.Helper()
				if err := service.ApplyMutation(ctx, add); err != nil || requireCommittedOriginSequence(t, service, addOrigin) != 1 {
					t.Fatalf("repair original Add: %v", err)
				}
			}
			addSeq, resetSeq := tip+2, tip+1
			if tc.addFirst {
				repairAdd()
				addSeq, resetSeq = resetSeq, addSeq
				if requireCommittedOriginSequence(t, service, resetOrigin) != before {
					t.Fatal("Add repair selected the refused operation")
				}
			}
			if tc.refuse {
				if err := apply(); err != nil {
					t.Fatalf("fresh retry: %v", err)
				}
			}
			if !tc.addFirst {
				if requireCommittedOriginSequence(t, service, addOrigin) != 0 || service.provedPeerGraphOwner(addOrigin) != held {
					t.Fatal("fresh operation selected the earlier Add Origin")
				}
				repairAdd()
			}
			if last, _ := rt.log.LastSeq(); last != tip+2 || requireCommittedOriginSequence(t, service, resetOrigin) != before+1 ||
				service.publicationFaultCount != 0 || rt.graph.StorageError() != nil {
				t.Fatal("settled owners left the runtime faulted")
			}
			if source, found, err := rows.GetSource(old.Snapshot, old.Generation, key, graphstore.SourceID{}); err != nil || !found || source.Weight != 1 {
				t.Fatalf("old cut lost its original Source: %+v/%t/%v", source, found, err)
			}
			var selected *pb.Mutation
			if err := rt.log.VisitRetained(func(entry mutationlog.Entry) error {
				if entry.Seq != resetSeq {
					return nil
				}
				selected, _ = graphMutationFromLog(entry.Op)
				if !local && !proto.Equal(selected, wire) {
					t.Fatalf("selected operation changed the sender Original: %v", selected)
				}
				if put {
					effect, ok := entry.Op.(*graphPutEffectEnvelope)
					if !ok || !slices.Equal(effect.Accepted, []graphPutAcceptedEffect{{Index: 0, Kind: graphPutEffectLive}}) {
						t.Fatalf("selected Put lost its accepted slot: %+v", entry.Op)
					}
				} else {
					effect, ok := entry.Op.(*graphDeleteEffectEnvelope)
					want := []uint32{0}
					if local {
						want = []uint32{0, 1}
					}
					if !ok || !slices.Equal(effect.AcceptedIndexes, want) {
						t.Fatalf("selected Delete lost its exact slots: %+v", entry.Op)
					}
				}
				return nil
			}); err != nil || selected == nil {
				t.Fatalf("fresh operation did not select its relay evidence: %v", err)
			}
			if err := errors.Join(old.Close(), rt.Close()); err != nil {
				t.Fatal(err)
			}
			rt, service = openNamespacedStoredPrefixRuntime(t, dir)
			if requireCommittedOriginSequence(t, service, addOrigin) != 1 || requireCommittedOriginSequence(t, service, resetOrigin) != before+1 {
				t.Fatal("reopen lost a selected Origin")
			}
			if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				assertSelectedEdgeRelayRecord(t, view.Snapshot, view.Generation, addSeq, addRecord)
				if put {
					source, found, err := rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{ContribID: id})
					if err != nil || !found || !source.Equal(graphstore.Source{Weight: 5, HLC: hlcFromProto(add.Hlc)}) {
						t.Fatalf("Reset lost the later accepted Source: %+v/%t/%v", source, found, err)
					}
					replacement, found, err := rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{})
					if err != nil || !found || !replacement.Equal(graphstore.Source{Weight: 7, HLC: hlcFromProto(wire.Hlc)}) {
						t.Fatalf("Reset did not replace the base Source: %+v/%t/%v", replacement, found, err)
					}
				} else {
					if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, key); err != nil {
						return err
					}
					floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: key.Tail, Head: key.Head})
					want := graphstore.Floor{HLC: hlcFromProto(selected.Hlc), Expiration: selected.GetTombstoneExpiration().AsTime()}
					if err != nil || !found || floor.HLC != want.HLC || !floor.Expiration.Equal(want.Expiration) || !hlcFromProto(add.Hlc).Less(floor.HLC) {
						t.Fatalf("committed Delete lost its exact causal floor: %+v/%t/%v, want %+v", floor, found, err, want)
					}
				}
				return view.Rows().VerifyGraphMetadata(ctx)
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestGraphOnlyPeerBarrierBesideAppliedVertexPut(t *testing.T) {
	for _, vertexFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("vertex-first=%t", vertexFirst), func(t *testing.T) {
			ctx, dir := t.Context(), t.TempDir()
			rt, service := openNamespacedStoredPrefixRuntime(t, dir)
			selectedExpiry := time.Now().Add(time.Hour).UTC()
			if _, err := service.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
				Key: "tail", Value: &pb.Vertex_String_{String_: "selected"}, Expiration: timestamppb.New(selectedExpiry),
			}}); err != nil {
				t.Fatal(err)
			}
			const tail = keyspace.DataPrefix + "tail"
			blocked := graphstore.EdgeKey[string]{Tail: tail, Head: keyspace.DataPrefix + "blocked"}
			target := graphstore.EdgeKey[string]{Tail: tail, Head: keyspace.DataPrefix + "new"}
			barrier := func(origin hlc.NodeID, wall int64, keys ...graphstore.EdgeKey[string]) *pb.Mutation {
				entries := make([]*pb.ReplicatedPutEdge, len(keys))
				for i, key := range keys {
					entries[i] = &pb.ReplicatedPutEdge{Outcome: &pb.ReplicatedPutEdge_CausalBarrier{
						CausalBarrier: &pb.EdgeCausalBarrier{Tail: key.Tail, Head: key.Head},
					}}
				}
				return &pb.Mutation{Origin: origin[:], Seq: 1, Hlc: newHLC(wall, origin), NamespaceFormat: keyspace.Version,
					Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_ReplicatedPutEdges{ReplicatedPutEdges: &pb.ReplicatedPutEdges{Entries: entries}}}}
			}
			base := rt.clock.Now().WallNs
			vertexOrigin, barrierOrigin := hlc.NodeID{0x71}, hlc.NodeID{0x72}
			seed := barrier(hlc.NodeID{0x73}, base+3, blocked)
			mutation := barrier(barrierOrigin, base+2, blocked, target)
			if err := service.ApplyMutation(ctx, seed); err != nil {
				t.Fatal(err)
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
			acceptedExpiry := selectedExpiry.Add(time.Hour)
			check := func(view *graphstore.ReadView, vertexSelected, barrierSelected bool) {
				t.Helper()
				snap, gen := view.Snapshot, view.Generation
				vertex, found, err := rows.GetVertex(snap, gen, tail)
				wantValue, wantExpiry := "selected", selectedExpiry
				if vertexSelected {
					wantValue, wantExpiry = "accepted", acceptedExpiry
				}
				if err != nil || !found || vertex.Value.GetString_() != wantValue || !vertex.Expiration.Equal(wantExpiry) {
					t.Fatalf("Vertex = %+v/%t/%v, want %q", vertex, found, err, wantValue)
				}
				for key, stamp := range map[graphstore.EdgeKey[string]]hlc.Timestamp{
					blocked: hlcFromProto(seed.Hlc),
					target:  {},
				} {
					if barrierSelected && key == target {
						stamp = hlcFromProto(mutation.Hlc)
					}
					if err := rows.VerifyNoEdgeRows(ctx, snap, gen, key); err != nil {
						t.Fatal(err)
					}
					floor, present, err := rows.GetFloor(snap, gen, graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: key.Tail, Head: key.Head})
					if err != nil || present != (stamp != hlc.Timestamp{}) || floor.HLC != stamp {
						t.Fatalf("Edge barrier %q = %+v/%t/%v, want %v", key.Head, floor, present, err, stamp)
					}
				}
			}
			vertex := &pb.Mutation{Origin: vertexOrigin[:], Seq: 1, Hlc: newHLC(base+1, vertexOrigin), NamespaceFormat: keyspace.Version,
				Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{
					Key: tail, Value: &pb.Vertex_String_{String_: "accepted"}, Expiration: timestamppb.New(acceptedExpiry),
				}}}}}
			write := rt.tarp.stage
			refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse prepared Edge barrier")}
			rt.tarp.stage = func(context.Context, uint64, *tarp.Snapshot, graphstore.Writer, graphcache.StorageKeys[string], graphcache.StorageRowWriter[string, *pb.Vertex]) error {
				return refusal
			}
			err = retainPeerGraphOriginalForTest(t, service, vertex)
			rt.tarp.stage = write
			held := service.provedPeerGraphOwner(vertexOrigin)
			if !errors.Is(err, refusal) || held == nil {
				t.Fatalf("fixture did not retain the applied Vertex Put: %v", err)
			}
			if owner := ownedVertexEffect(held.walOp); owner == nil || owner.putRepair == nil {
				t.Fatalf("fixture did not retain exact Vertex repair: %T", held.walOp)
			}
			vertexRelay := pendingEdgeRelayRecord(t, service, vertexOrigin)
			wantOutcomes := []graphcache.PutOutcome{graphcache.PutOutcomeSuperseded, graphcache.PutOutcomeExpired}
			attempts, staged := 0, false
			rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, w graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
				attempts++
				stage, ok := writer.(*graphcache.EdgeResetTransaction[string, *pb.Vertex])
				staged = ok
				if ok && !slices.Equal(stage.Result(), wantOutcomes) {
					t.Fatalf("staged barrier outcomes = %v, want %v", stage.Result(), wantOutcomes)
				}
				if err := write(ctx, gen, snap, w, keys, writer); err != nil {
					return err
				}
				return refusal
			}
			tip, _ := rt.log.LastSeq()
			err = service.ApplyMutation(ctx, mutation)
			rt.tarp.stage = write
			pending := service.pendingMutations[barrierOrigin][1]
			if !errors.Is(err, refusal) || attempts != 1 || !staged || pending == nil || pending.applied ||
				pending.faulted || pending.walOp != nil || pending.originProof != nil || !proto.Equal(pending.mutation, mutation) {
				t.Fatalf("refused barrier = %v; attempts=%d staged=%t pending=%+v", err, attempts, staged, pending)
			}
			if last, _ := rt.log.LastSeq(); last != tip || rt.GraphStore().CommittedRevision() != old.Revision ||
				service.LocalSeq(barrierOrigin) != 0 || service.LocalSeq(vertexOrigin) != 0 ||
				service.publicationFaultCount != 1 || service.provedPeerGraphOwner(vertexOrigin) != held {
				t.Fatal("refused barrier changed the selected cut or replaced the applied Original")
			}
			if got, found, err := rt.graph.ReadVertex(tail); err != nil || !found || !proto.Equal(got, vertex.GetOp().GetPutVertex().GetVertex()) {
				t.Fatalf("refused barrier changed the applied Vertex: %v/%t/%v", got, found, err)
			}
			check(old, false, false)
			first, second := mutation, vertex
			barrierSeq, vertexSeq := tip+1, tip+2
			if vertexFirst {
				first, second = second, first
				barrierSeq, vertexSeq = vertexSeq, barrierSeq
			}
			if err := service.ApplyMutation(ctx, first); err != nil {
				t.Fatalf("select first Original: %v", err)
			}
			if requireCommittedOriginSequence(t, service, hlc.NodeID(first.GetOrigin())) != 1 ||
				requireCommittedOriginSequence(t, service, hlc.NodeID(second.GetOrigin())) != 0 {
				t.Fatal("first selection advanced the other Original")
			}
			if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				check(view, vertexFirst, !vertexFirst)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := service.ApplyMutation(ctx, second); err != nil {
				t.Fatalf("select second Original: %v", err)
			}
			if err := service.ApplyMutation(ctx, mutation); err != nil {
				t.Fatal(err)
			}
			if last, _ := rt.log.LastSeq(); last != tip+2 || service.publicationFaultCount != 0 {
				t.Fatal("barrier retry did not settle each Original exactly once")
			}
			check(old, false, false)
			if err := errors.Join(old.Close(), rt.Close()); err != nil {
				t.Fatal(err)
			}
			rt, service = openNamespacedStoredPrefixRuntime(t, dir)
			if requireCommittedOriginSequence(t, service, barrierOrigin) != 1 || requireCommittedOriginSequence(t, service, vertexOrigin) != 1 {
				t.Fatal("Full reopen lost a selected Original")
			}
			want, err := newOwnedGraphPutEffectEnvelope(mutation, wantOutcomes)
			if err != nil {
				t.Fatal(err)
			}
			barrierRelay, err := encodeRelayRecord(want, 0)
			if err != nil {
				t.Fatal(err)
			}
			if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				check(view, true, true)
				assertSelectedEdgeRelayRecord(t, view.Snapshot, view.Generation, barrierSeq, barrierRelay)
				assertSelectedEdgeRelayRecord(t, view.Snapshot, view.Generation, vertexSeq, vertexRelay)
				return view.Rows().VerifyGraphMetadata(ctx)
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func checkGraphOnlyPeerResetBatch(t *testing.T, deleting bool, pendingBuckets int, pendingVertexKey string) {
	t.Helper()
	ctx, dir := t.Context(), t.TempDir()
	open := func() (*ServingRuntime, *Executor) {
		t.Helper()
		if pendingVertexKey == "" {
			return newStagedGraphFirstVertexRuntime(t, dir)
		}
		graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](time.Hour)
		graph.RetainDanglingEdgeHistory()
		rt, err := OpenGraphDatabase(ctx, dir, hlc.NodeID{1}, graph, mutationlog.Options{Capacity: 16}, "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rt.Close() })
		return rt, rt.Executor()
	}
	rt, service := open()
	service.WithTombstoneTTL(time.Hour)
	edges := func(weight float32) []*pb.Edge {
		return []*pb.Edge{{Tail: "a", Head: "b", Weight: weight}, {Tail: "c", Head: "d", Weight: weight}}
	}
	if _, err := service.PutEdges(ctx, &pb.PutEdgesRequest{Edges: edges(1)}); err != nil {
		t.Fatal(err)
	}
	if pendingVertexKey == "unrelated" {
		if _, err := service.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
			Key: pendingVertexKey, Value: &pb.Vertex_String_{String_: "disjoint"},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	base := rt.clock.Now().WallNs
	initialOrigin, addOrigin, putOrigin, declinedOrigin := hlc.NodeID{0x61}, hlc.NodeID{0x62}, hlc.NodeID{0x63}, hlc.NodeID{0x64}
	initial, pending := graphcache.ContribID{0x71}, graphcache.ContribID{0x72}
	add := func(origin hlc.NodeID, offset int64, weight float32, id graphcache.ContribID) *pb.Mutation {
		return &pb.Mutation{Origin: origin[:], Seq: 1, Hlc: newHLC(base+offset, origin),
			Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdges{AddEdges: &pb.AddEdgesRequest{
				Edges: edges(weight), ContribIds: [][]byte{id[:], id[:]},
			}}}}
	}
	if err := service.ApplyMutation(ctx, add(initialOrigin, 60, 3, initial)); err != nil {
		t.Fatal(err)
	}
	addBatch := add(addOrigin, 40, 5, pending)
	adds := addBatch.GetOp().GetAddEdges()
	adds.Edges = adds.Edges[:pendingBuckets]
	adds.ContribIds = adds.ContribIds[:pendingBuckets]
	addOutcomes := make([]graphcache.EdgeAddOutcome, pendingBuckets)
	for i := range addOutcomes {
		addOutcomes[i] = graphcache.EdgeAddOutcome{Accepted: true, Effective: 9}
	}
	rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject the Add batch")}
	restore := rejectStoredAddStage(t, rt, addOutcomes, rejected)
	err := service.ApplyMutation(ctx, addBatch)
	restore()
	if !errors.Is(err, rejected) || service.LocalSeq(addOrigin) != 0 {
		t.Fatalf("Add result = %v, frontier %d", err, service.LocalSeq(addOrigin))
	}
	committedEndpoints := func(items []graphcache.EdgeItem[string]) bool {
		gate := service.lockPublicationGate("test_reset_endpoints", false)
		defer gate.Unlock()
		return service.pendingEffectsPreserveResetEndpointsLocked(items)
	}
	if !committedEndpoints(nil) {
		t.Fatal("the protected Add did not certify the committed Vertex view")
	}
	reset := func(origin hlc.NodeID, items []*pb.Edge) *pb.Mutation {
		m := &pb.Mutation{Origin: origin[:], Seq: 1, Hlc: newHLC(base+20, origin)}
		if deleting {
			keys := []*pb.EdgeKey{{Tail: items[0].Tail, Head: items[0].Head}, {Tail: items[1].Tail, Head: items[1].Head}}
			m.TombstoneExpiration = timestamppb.New(time.Now().Add(time.Minute))
			m.Op = &pb.MutationOp{Op: &pb.MutationOp_DeleteEdges{DeleteEdges: &pb.DeleteEdgesRequest{Edges: keys}}}
		} else {
			m.Op = &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_PutEdges{PutEdges: &pb.PutEdgesRequest{Edges: items}}}
		}
		return m
	}
	var pendingVertexDelete *pb.Mutation
	if pendingVertexKey != "" {
		at := rt.clock.Now().WallNs
		del := &pb.Mutation{Origin: declinedOrigin[:], Seq: 1, Hlc: newHLC(at+1, declinedOrigin),
			TombstoneExpiration: timestamppb.New(time.Now().Add(time.Minute)),
			Op:                  &pb.MutationOp{Op: &pb.MutationOp_DeleteVertex{DeleteVertex: &pb.DeleteVertexRequest{Key: pendingVertexKey}}}}
		stage := rt.tarp.stage
		rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, w graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
			if err := stage(ctx, gen, snap, w, keys, writer); err != nil {
				return err
			}
			return rejected
		}
		err := service.ApplyMutation(ctx, del)
		rt.tarp.stage = stage
		if !errors.Is(err, rejected) || service.LocalSeq(declinedOrigin) != 0 || committedEndpoints(nil) {
			t.Fatalf("pending Delete did not revoke the committed Vertex proof: %v", err)
		}
		if _, found := rt.graph.GetVertex(pendingVertexKey); found {
			t.Fatal("pending Delete did not remove the applied endpoint")
		}
		protected := []graphcache.EdgeItem[string]{{Tail: "a", Head: "b", NoEndpointCreation: true}}
		if got, want := committedEndpoints(protected), pendingVertexKey != "a"; got != want {
			t.Fatalf("committed Vertex proof over pending %q Delete = %t, want %t", pendingVertexKey, got, want)
		}
		gate := service.lockPublicationGate("test_append_endpoints", false)
		implicit := []graphcache.EdgeItem[string]{{Tail: "a", Head: "b"}}
		preservesImplicit := service.pendingEffectsPreserveAppendEndpointsLocked(implicit)
		gate.Unlock()
		if want := pendingVertexKey != "a"; preservesImplicit != want {
			t.Fatalf("committed implicit Add proof over pending %q Delete = %t, want %t", pendingVertexKey, preservesImplicit, want)
		}
		pendingVertexDelete = del
	}
	if pendingVertexKey == "a" {
		if err := service.ApplyMutation(ctx, reset(putOrigin, edges(7))); connect.CodeOf(err) != connect.CodeUnavailable {
			t.Fatalf("reset crossed the pending endpoint deletion: %v", err)
		}
		if pending := service.pendingMutations[putOrigin][1]; pending == nil || pending.applied || service.LocalSeq(putOrigin) != 0 {
			t.Fatalf("reset did not remain unapplied: %+v", pending)
		}
		rows, err := graphstorage.Rows()
		if err != nil {
			t.Fatal(err)
		}
		if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
			if _, found, err := rows.GetVertexMetadata(snap, gen, "a"); err != nil || !found {
				t.Fatalf("pending Delete changed the committed endpoint: %t/%v", found, err)
			}
			source, found, err := rows.GetSource(snap, gen, graphstore.EdgeKey[string]{Tail: "a", Head: "b"}, graphstore.SourceID{})
			if err != nil || !found || source.Weight != 1 {
				t.Fatalf("unapplied reset changed the committed Source: %+v/%t/%v", source, found, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return
	}
	if pendingVertexDelete == nil {
		invalid := edges(99)
		invalid[1].Head = "missing"
		if err := service.ApplyMutation(ctx, reset(declinedOrigin, invalid)); connect.CodeOf(err) != connect.CodeUnavailable {
			t.Fatalf("partially eligible reset = %v, want queued refusal", err)
		}
		if weight, found := rt.graph.GetWeight("a", "b"); !found || weight != 9 || service.LocalSeq(declinedOrigin) != 0 {
			t.Fatalf("partially eligible Put changed applied state: %v/%t, seq %d", weight, found, service.LocalSeq(declinedOrigin))
		}
	}
	items := edges(7)
	items[1].Expiration = timestamppb.New(time.Now().Add(-time.Minute))
	putBatch := reset(putOrigin, items)
	putFailure := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject the Put batch")}
	writeStage := rt.tarp.stage
	rt.tarp.stage = func(ctx context.Context, generation uint64, snap *tarp.Snapshot, writer graphstore.Writer, sk graphcache.StorageKeys[string], candidate graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		tx, ok := candidate.(*graphcache.EdgeResetTransaction[string, *pb.Vertex])
		if !ok {
			t.Fatalf("fresh peer Reset batch writer = %T, want staged Reset", candidate)
		}
		if !deleting && !slices.Equal(tx.Result(), []graphcache.PutOutcome{graphcache.PutOutcomeAppliedAndLive, graphcache.PutOutcomeExpired}) {
			t.Fatalf("ordered staged Put results = %v, want live then terminal", tx.Result())
		}
		if err := writeStage(ctx, generation, snap, writer, sk, candidate); err != nil {
			return err
		}
		return putFailure
	}
	err = service.ApplyMutation(ctx, putBatch)
	rt.tarp.stage = writeStage
	if !errors.Is(err, putFailure) || service.LocalSeq(putOrigin) != 0 {
		t.Fatalf("Put result = %v, frontier %d", err, service.LocalSeq(putOrigin))
	}
	resetRecord := pendingEdgeRelayRecord(t, service, putOrigin)
	addRecord := pendingEdgeRelayRecord(t, service, addOrigin)
	if pendingVertexDelete != nil {
		implicitOrigin := hlc.NodeID{0x65}
		implicitID := graphcache.ContribID{0x65}
		implicit := &pb.Mutation{Origin: implicitOrigin[:], Seq: 1, Hlc: newHLC(base+80, implicitOrigin),
			Op: &pb.MutationOp{Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{Edge: &pb.Edge{
				Tail: "a", Head: "implicit", Weight: 2,
			}, ContribId: implicitID[:]}}},
		}
		if err := service.ApplyMutation(ctx, implicit); !errors.Is(err, errPendingGraphFirstEdgeRepair) || service.LocalSeq(implicitOrigin) != 0 {
			t.Fatalf("implicit Add crossed the owned Reset endpoint: %v", err)
		}
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	check := func(putStored, addStored bool) {
		t.Helper()
		if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
			for i, item := range items {
				key := graphstore.EdgeKey[string]{Tail: item.GetTail(), Head: item.GetHead()}
				for _, expected := range []struct {
					id      graphcache.ContribID
					weight  float32
					present bool
				}{{initial, 3, true}, {pending, 5, addStored && i < pendingBuckets}, {graphcache.ContribID{}, 1, !putStored}} {
					if expected.id.IsZero() && putStored && i == 0 && !deleting {
						expected.weight, expected.present = 7, true
					}
					source, present, err := rows.GetSource(snap, gen, key, graphstore.SourceID{ContribID: expected.id})
					if err != nil || present != expected.present || present && source.Weight != expected.weight {
						t.Fatalf("Edge %d Source %x = %+v/%t/%v, want %g/%t", i, expected.id, source, present, err, expected.weight, expected.present)
					}
				}
				kind := graphstore.EdgeBarrier
				if deleting {
					kind = graphstore.EdgeTombstone
				}
				floorKey := graphstore.FloorKey[string]{Kind: kind, Tail: key.Tail, Head: key.Head}
				floor, found, err := rows.GetFloor(snap, gen, floorKey)
				if err != nil || found != (putStored && (deleting || i == 1)) || found && floor.HLC != hlcFromProto(putBatch.Hlc) {
					t.Fatalf("scoped floor %d = %+v/%t/%v", i, floor, found, err)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	check(false, false)
	repairedReset := false
	rt.tarp.stage = func(ctx context.Context, generation uint64, snap *tarp.Snapshot, writer graphstore.Writer, sk graphcache.StorageKeys[string], candidate graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		owners, ok := candidate.(graphcache.StoredEdgeResetBatch[string, *pb.Vertex])
		if !ok || len(owners) != 2 {
			t.Fatalf("retained peer Reset batch writer = %T, want two exact Reset owners", candidate)
		}
		if !deleting && (!owners.TouchesProtectedEndpoints(func(key string) bool { return key == "a" }) ||
			owners.TouchesProtectedEndpoints(func(key string) bool { return key == "c" })) {
			t.Fatal("scoped Reset did not restrict the Vertex proof to its live replacement")
		}
		repairedReset = true
		return writeStage(ctx, generation, snap, writer, sk, candidate)
	}
	err = service.ApplyMutation(ctx, putBatch)
	rt.tarp.stage = writeStage
	if err != nil || !repairedReset || service.LocalSeq(putOrigin) != 1 || service.LocalSeq(addOrigin) != 0 {
		t.Fatalf("Put repair = %v, frontiers %d/%d", err, service.LocalSeq(putOrigin), service.LocalSeq(addOrigin))
	}
	check(true, false)
	if err := service.ApplyMutation(ctx, addBatch); err != nil || service.LocalSeq(addOrigin) != 1 {
		t.Fatalf("Add repair = %v, frontier %d", err, service.LocalSeq(addOrigin))
	}
	check(true, true)
	var addRelaySeq uint64
	if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		witness, err := rt.TarpBackupWitness(view.Snapshot, view.Generation)
		addRelaySeq = witness.LocalSeq
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if pendingVertexDelete != nil {
		if err := service.ApplyMutation(ctx, pendingVertexDelete); err != nil || service.LocalSeq(declinedOrigin) != 1 {
			t.Fatalf("disjoint Vertex owner could not repair after the reset: %v", err)
		}
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	rt, service = newStagedGraphFirstVertexRuntime(t, dir)
	check(true, true)
	if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		assertSelectedEdgeRelayRecord(t, view.Snapshot, view.Generation, addRelaySeq-1, resetRecord)
		assertSelectedEdgeRelayRecord(t, view.Snapshot, view.Generation, addRelaySeq, addRecord)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if service.LocalSeq(putOrigin) != 1 || service.LocalSeq(addOrigin) != 1 {
		t.Fatalf("reopened frontiers = %d/%d", service.LocalSeq(putOrigin), service.LocalSeq(addOrigin))
	}
}

func TestStoredBatchAddPreservesRequestOrderAndCanonicalFold(t *testing.T) {
	const large = 1 << 30
	ctx := t.Context()
	dir := t.TempDir()
	rt, s := newStagedGraphFirstVertexRuntime(t, dir)
	initial := []*pb.Edge{
		{Tail: "a", Head: "b", Weight: 7},
		{Tail: "c", Head: "d", Weight: 11},
		{Tail: "x", Head: "y", Weight: large},
	}
	if _, err := s.PutEdges(ctx, &pb.PutEdgesRequest{Edges: initial}); err != nil {
		t.Fatal(err)
	}
	original := rt.tarp.stage
	attempts := 0
	rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		_, staged := writer.(*graphcache.EdgeAddTransaction[string, *pb.Vertex])
		if !staged {
			t.Fatal("eligible Add batch bypassed staged rows")
		}
		attempts++
		return original(ctx, gen, snap, batch, keys, writer)
	}

	out, err := s.AddEdges(ctx, &pb.AddEdgesRequest{Edges: []*pb.Edge{
		{Tail: "a", Head: "b", Weight: 1},
		{Tail: "c", Head: "d", Weight: 2},
		{Tail: "a", Head: "b", Weight: 3},
	}})
	if err != nil || !slices.Equal(out.GetEffectiveWeights(), []float32{8, 13, 11}) || attempts != 1 {
		t.Fatalf("ordered interleaved Add = %v, %v, attempts=%d", out, err, attempts)
	}
	later, earlier := graphcache.ContribID{0xe0}, graphcache.ContribID{0xd0}
	out, err = s.AddEdges(ctx, &pb.AddEdgesRequest{Edges: []*pb.Edge{
		{Tail: "x", Head: "y", Weight: 1},
		{Tail: "x", Head: "y", Weight: -large},
	}, ContribIds: [][]byte{later[:], earlier[:]}})
	if err != nil || !slices.Equal(out.GetEffectiveWeights(), []float32{large, 1}) || attempts != 2 {
		t.Fatalf("out-of-order Add = %v, %v, attempts=%d", out, err, attempts)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	_, s = newStagedGraphFirstVertexRuntime(t, dir)
	for i, weight := range []float32{11, 13, 1} {
		key := initial[i]
		out, err := s.GetEdge(ctx, &pb.GetEdgeRequest{Tail: key.GetTail(), Head: key.GetHead()})
		if err != nil || out.GetEdge().GetWeight() != weight {
			t.Fatalf("reopened %s→%s = %v, %v, want %g", key.GetTail(), key.GetHead(), out, err, weight)
		}
	}
}

func TestDisorderedPeerBatchRetainsDistinctSourcesAcrossDefiniteWALRejection(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	rt, s := newStagedGraphFirstVertexRuntime(t, dir)
	peer := hlc.NodeID{0xa1}
	deadline := timestamppb.New(time.Now().Add(time.Hour))
	const large = 1 << 50
	if _, err := s.PutEdges(ctx, &pb.PutEdgesRequest{Edges: []*pb.Edge{
		{Tail: "a", Head: "b", Weight: large}, {Tail: "c", Head: "d", Weight: large},
	}}); err != nil {
		t.Fatal(err)
	}
	stamp := newHLC(rt.clock.Now().WallNs, peer)
	local, err := s.AddEdges(ctx, &pb.AddEdgesRequest{Edges: []*pb.Edge{
		{Tail: "a", Head: "b", Weight: 1}, {Tail: "c", Head: "d", Weight: 2},
	}})
	if err != nil || !slices.Equal(local.GetEffectiveWeights(), []float32{large, large}) {
		t.Fatalf("local ordered Add = %v, %v", local, err)
	}
	request := &pb.AddEdgesRequest{Edges: []*pb.Edge{
		{Tail: "c", Head: "d", Weight: -large, Expiration: deadline},
		{Tail: "a", Head: "b", Weight: -large, Expiration: deadline},
	}}
	m := &pb.Mutation{Origin: peer[:], Seq: 1, Hlc: stamp, Op: &pb.MutationOp{Op: &pb.MutationOp_AddEdges{AddEdges: request}}}
	rejection := &tarp.OpError{Operation: "apply", Phase: "publish", Outcome: tarp.NotApplied, Err: errors.New("reject peer batch")}
	restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Effective: 2, Accepted: true}, {Effective: 1, Accepted: true}}, rejection)
	err = s.ApplyMutation(ctx, m)
	restore()
	if !errors.Is(err, rejection) || connect.CodeOf(err) != connect.CodeUnavailable || s.LocalSeq(peer) != 0 || s.publicationFaultCount != 1 {
		t.Fatalf("peer rejection = %v, seq %d, faults %d", err, s.LocalSeq(peer), s.publicationFaultCount)
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	check := func(committed bool) {
		t.Helper()
		if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
			for i, edge := range request.GetEdges() {
				key := graphstore.EdgeKey[string]{Tail: edge.GetTail(), Head: edge.GetHead()}
				if got, ok := rt.graph.GetWeight(key.Tail, key.Head); !ok || got != float32(2-i) {
					t.Fatalf("applied weight for %v = %g, found %t", key, got, ok)
				}
				id := graphstore.SourceID{ContribID: contribIDFor(peer[:], 1, uint16(i))}
				row, found, err := rows.GetSource(snap, gen, key, id)
				if err != nil {
					return err
				}
				if found != committed || found && (row.Weight != -large || !row.HLC.Equal(hlcFromProto(stamp)) || !row.Expiration.Equal(deadline.AsTime())) {
					t.Fatalf("durable Source for slot %d = %+v, found %t, committed %t", i, row, found, committed)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	check(false)
	for range 2 {
		if err := s.ApplyMutation(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	check(true)
	if s.LocalSeq(peer) != 1 || s.publicationFaultCount != 0 {
		t.Fatalf("retry left seq %d, faults %d", s.LocalSeq(peer), s.publicationFaultCount)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	rt, s = newStagedGraphFirstVertexRuntime(t, dir)
	if s.LocalSeq(peer) != 1 {
		t.Fatalf("reopened peer seq = %d", s.LocalSeq(peer))
	}
	check(true)
}

func rejectStoredAddStage(t *testing.T, rt *ServingRuntime, want []graphcache.EdgeAddOutcome, rejection error) func() {
	t.Helper()
	stage := rt.tarp.stage
	rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, w graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		tx, ok := writer.(*graphcache.EdgeAddTransaction[string, *pb.Vertex])
		if !ok {
			t.Fatal("Add batch bypassed staged rows")
		}
		if got := tx.Result(); !slices.Equal(got, want) {
			t.Fatalf("original peer outcomes = %v, want %v", got, want)
		}
		if err := stage(ctx, gen, snap, w, keys, writer); err != nil {
			return err
		}
		return rejection
	}
	return func() { rt.tarp.stage = stage }
}

func TestInterleavedStoredAddsDefiniteWALFailureAndPeerRepair(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	rt, s := newStagedGraphFirstVertexRuntime(t, dir)
	s.WithTombstoneTTL(time.Hour)
	const large = 1 << 30
	key := graphstore.EdgeKey[string]{Tail: "x", Head: "y"}
	if _, err := s.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: large}}); err != nil {
		t.Fatal(err)
	}
	peer := hlc.NodeID{0xa1}
	stamp := newHLC(rt.clock.Now().WallNs, peer)
	stored, later, earlier, middle := graphcache.ContribID{0xc0}, graphcache.ContribID{0xe0}, graphcache.ContribID{0xd0}, graphcache.ContribID{0xd8}
	// The later stored Source must follow the delayed peer Adds in every
	// prefix. It rounds away before -large is inserted, then contributes 7.
	if out, err := s.AddEdge(ctx, &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: 7}, ContribId: stored[:]}); err != nil || out.GetEffectiveWeight() != large {
		t.Fatalf("seed Add = %v, %v", out, err)
	}
	expiration := timestamppb.New(time.Unix(0, stamp.WallNs).Add(time.Hour))
	m := &pb.Mutation{Origin: peer[:], Seq: 1, Hlc: stamp, Op: &pb.MutationOp{Op: &pb.MutationOp_AddEdges{AddEdges: &pb.AddEdgesRequest{
		Edges: []*pb.Edge{
			{Tail: key.Tail, Head: key.Head, Weight: 1},
			{Tail: key.Tail, Head: key.Head, Weight: -large, Expiration: expiration},
			{Tail: key.Tail, Head: key.Head, Weight: 3},
		},
		ContribIds: [][]byte{later[:], earlier[:], middle[:]},
	}}}}
	rejected := &tarp.OpError{Operation: "apply", Phase: "publish", Outcome: tarp.NotApplied, Err: errors.New("reject interleaved batch")}
	restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Effective: large, Accepted: true}, {Effective: 8, Accepted: true}, {Effective: 11, Accepted: true}}, rejected)
	err := s.ApplyMutation(ctx, m)
	restore()
	if !errors.Is(err, rejected) || connect.CodeOf(err) != connect.CodeUnavailable || s.LocalSeq(peer) != 0 || s.publicationFaultCount != 1 {
		t.Fatalf("definite rejection = %v, seq %d, faults %d", err, s.LocalSeq(peer), s.publicationFaultCount)
	}
	pending := s.pendingMutations[peer][1]
	if pending == nil || !pending.applied {
		t.Fatal("rejected WAL lost the applied batch")
	}
	effect, ok := pending.walOp.(*graphAddEffectEnvelope)
	if !ok || !slices.Equal(effect.AcceptedIndexes, []uint32{0, 1, 2}) || !proto.Equal(effect.GraphMutation(), m) {
		t.Fatal("retained WAL changed the original Add slot order, HLC or TTL")
	}
	if got, ok := rt.graph.GetWeight(key.Tail, key.Head); !ok || got != 11 {
		t.Fatalf("retained batch weight = %g, found %t", got, ok)
	}
	// A different origin deletes the finite negative Source while the original
	// batch is awaiting WAL repair. Replaying the batch must not re-add it.
	deleter := hlc.NodeID{0xa2}
	remove := &pb.Mutation{Origin: deleter[:], Seq: 1, Hlc: newHLC(stamp.WallNs+1, deleter), TombstoneExpiration: expiration,
		Op: &pb.MutationOp{Op: &pb.MutationOp_DeleteEdgeContribution{DeleteEdgeContribution: &pb.DeleteEdgeContributionRequest{Tail: key.Tail, Head: key.Head, ContribId: earlier[:]}}}}
	if err := s.ApplyMutation(ctx, remove); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.ApplyMutation(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	rt, s = newStagedGraphFirstVertexRuntime(t, dir)
	if s.LocalSeq(peer) != 1 || s.LocalSeq(deleter) != 1 || s.publicationFaultCount != 0 {
		t.Fatal("origin progress or repair drifted")
	}
	if got, ok := rt.graph.GetWeight(key.Tail, key.Head); !ok || got != large {
		t.Fatalf("reopened weight = %g, found %t", got, ok)
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		for _, expected := range []struct {
			id     graphcache.ContribID
			weight float32
		}{{later, 1}, {earlier, 0}, {middle, 3}} {
			id := expected.id
			row, ok, err := rows.GetSource(snap, gen, key, graphstore.SourceID{ContribID: id})
			if err != nil {
				return err
			}
			if ok != (expected.weight != 0) || ok && (row.Weight != expected.weight || !row.Expiration.IsZero() || row.HLC != hlcFromProto(stamp)) {
				t.Fatalf("reopened Source %x = %+v, found %t", id, row, ok)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestDirtyPeerContributionDeleteDoesNotPublishAnotherOrigin(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		survivor, liveRepair bool
	}{
		{name: "other committed source survives restart", survivor: true},
		{name: "last committed source deleted before restart"},
		{name: "repair recreates the emptied durable bucket", liveRepair: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testDirtyPeerContributionDelete(t, tc.survivor, tc.liveRepair)
		})
	}
}

func testDirtyPeerContributionDelete(t *testing.T, keepSurvivor, liveRepair bool) {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	rt, s := newStagedGraphFirstVertexRuntime(t, dir)
	s.WithTombstoneTTL(time.Hour)
	const tail, head = "tail", "head"
	removed, survivor, pendingID := graphcache.ContribID{0x23}, graphcache.ContribID{0x24}, graphcache.ContribID{0x25}
	seeds := []struct {
		id     graphcache.ContribID
		weight float32
	}{{removed, 2}, {survivor, 3}}
	survivorWeight := float32(3)
	if !keepSurvivor {
		seeds = seeds[:1]
		survivorWeight = 0
	}
	for _, seed := range seeds {
		if _, err := s.AddEdge(ctx, &pb.AddEdgeRequest{
			Edge: &pb.Edge{Tail: tail, Head: head, Weight: seed.weight}, ContribId: seed.id[:],
		}); err != nil {
			t.Fatal(err)
		}
	}
	owner, deleter := hlc.NodeID{0x21}, hlc.NodeID{0x22}
	stamp := rt.clock.Now().WallNs
	add := &pb.Mutation{Origin: owner[:], Seq: 1, Hlc: newHLC(stamp, owner),
		Op: &pb.MutationOp{Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
			Edge: &pb.Edge{Tail: tail, Head: head, Weight: 7}, ContribId: pendingID[:],
		}}}}
	refusal := &tarp.OpError{Operation: "apply", Phase: "publish", Outcome: tarp.NotApplied, Err: errors.New("retain Add without WAL")}
	restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Effective: 9 + survivorWeight, Accepted: true}}, refusal)
	err := s.ApplyMutation(ctx, add)
	restore()
	if !errors.Is(err, refusal) || s.LocalSeq(owner) != 0 {
		t.Fatalf("pending Add = %v, origin = %d", err, s.LocalSeq(owner))
	}
	deleteStamp := stamp + 1
	deadline := time.Unix(0, deleteStamp).Add(time.Minute)
	remove := &pb.Mutation{Origin: deleter[:], Seq: 1, Hlc: newHLC(deleteStamp, deleter), TombstoneExpiration: timestamppb.New(deadline),
		Op: &pb.MutationOp{Op: &pb.MutationOp_DeleteEdgeContribution{DeleteEdgeContribution: &pb.DeleteEdgeContributionRequest{
			Tail: tail, Head: head, ContribId: removed[:],
		}}}}
	if err := s.ApplyMutation(ctx, remove); err != nil || s.LocalSeq(deleter) != 1 || s.LocalSeq(owner) != 0 {
		t.Fatalf("Delete publish = %v, origin positions %d/%d", err, s.LocalSeq(deleter), s.LocalSeq(owner))
	}
	if got, ok := rt.graph.GetWeight(tail, head); !ok || got != 7+survivorWeight {
		t.Fatalf("applied weight after deleting the other Source = %v, %t", got, ok)
	}
	if liveRepair {
		if err := s.ApplyMutation(ctx, add); err != nil || s.LocalSeq(owner) != 1 {
			t.Fatalf("in-process repair after last committed Source Delete = %v, origin = %d", err, s.LocalSeq(owner))
		}
		rows, err := graphstorage.Rows()
		if err != nil {
			t.Fatal(err)
		}
		if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
			var incoming []graphstore.EdgeKey[string]
			for key, err := range rows.IncomingEdges(ctx, snap, gen, head) {
				if err != nil {
					return err
				}
				incoming = append(incoming, key)
			}
			if !slices.Equal(incoming, []graphstore.EdgeKey[string]{{Tail: tail, Head: head}}) {
				t.Fatalf("repair did not recreate the incoming Edge: %v", incoming)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	// When Add is still pending, simulate process loss. Only the Delete's graph
	// effect is allowed to survive its independent origin publication.
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	rt, s = newStagedGraphFirstVertexRuntime(t, dir)
	if liveRepair {
		if got, ok := rt.graph.GetWeight(tail, head); !ok || got != 7 ||
			s.LocalSeq(owner) != 1 || s.LocalSeq(deleter) != 1 {
			t.Fatalf("reopened repaired Edge = %v, %t, origins %d/%d",
				got, ok, s.LocalSeq(owner), s.LocalSeq(deleter))
		}
		return
	}
	if s.LocalSeq(deleter) != 1 || s.LocalSeq(owner) != 0 {
		t.Fatalf("reopened origin positions = %d/%d", s.LocalSeq(deleter), s.LocalSeq(owner))
	}
	if got, ok := rt.graph.GetWeight(tail, head); ok != keepSurvivor || got != survivorWeight {
		t.Fatalf("reopened weight before Add repair = %v, %t, want %v, %t", got, ok, survivorWeight, keepSurvivor)
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		edge := graphstore.EdgeKey[string]{Tail: tail, Head: head}
		_, found, err := rows.GetSource(snap, gen, edge, graphstore.SourceID{ContribID: pendingID})
		if err != nil || found {
			t.Fatalf("unpublished Source reached disk: found=%t err=%v", found, err)
		}
		floor, found, err := rows.GetFloor(snap, gen, graphstore.FloorKey[string]{
			Kind: graphstore.ContributionTombstone, Tail: tail, Head: head, ContribID: removed,
		})
		if err != nil || !found || floor.HLC != hlcFromProto(remove.Hlc) || !floor.Expiration.Equal(deadline) {
			t.Fatalf("published Delete floor = %+v, %t, %v", floor, found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.ApplyMutation(ctx, add); err != nil || s.LocalSeq(owner) != 1 {
		t.Fatalf("replayed Add = %v, origin = %d", err, s.LocalSeq(owner))
	}
	if got, ok := rt.graph.GetWeight(tail, head); !ok || got != 7+survivorWeight {
		t.Fatalf("weight after replay = %v, %t", got, ok)
	}
}

func BenchmarkSameBucketTailPair(b *testing.B) {
	for _, count := range []int{8, 1024} {
		for _, order := range []string{"ordered", "inverted"} {
			b.Run(fmt.Sprintf("seed=%d/%s", count, order), func(b *testing.B) {
				ctx := b.Context()
				_, s := newStagedGraphFirstVertexRuntime(b, b.TempDir())
				edge := &pb.Edge{Tail: "a", Head: "b", Weight: 1}
				seed := make([]*pb.Edge, count)
				for i := range seed {
					seed[i] = edge
				}
				if _, err := s.AddEdges(ctx, &pb.AddEdgesRequest{Edges: seed}); err != nil {
					b.Fatal(err)
				}
				var seq uint64
				b.ReportAllocs()
				for b.Loop() {
					seq++
					lo, hi := graphcache.ContribID{0xa3}, graphcache.ContribID{0xa4}
					binary.BigEndian.PutUint64(lo[16:], seq)
					binary.BigEndian.PutUint64(hi[16:], seq)
					if order == "inverted" {
						lo, hi = hi, lo
					}
					if _, err := s.AddEdges(ctx, &pb.AddEdgesRequest{Edges: []*pb.Edge{edge, edge}, ContribIds: [][]byte{lo[:], hi[:]}}); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

// Two established buckets receive one new Source each per peer sequence.
// The earlier peer HLC inserts ahead of the seed Sources in both buckets.
func BenchmarkDistinctPeerAdds(b *testing.B) {
	for _, existing := range []int{8, 1024} {
		for _, order := range []string{"append", "insert"} {
			b.Run(fmt.Sprintf("seed=%d/%s", existing, order), func(b *testing.B) {
				ctx := b.Context()
				rt, s := newStagedGraphFirstVertexRuntime(b, b.TempDir())
				edges := []*pb.Edge{{Tail: "a", Head: "b", Weight: 1}, {Tail: "c", Head: "d", Weight: 1}}
				if _, err := s.PutEdges(ctx, &pb.PutEdgesRequest{Edges: edges}); err != nil {
					b.Fatal(err)
				}
				wall := rt.clock.Now().WallNs
				seed := make([]*pb.Edge, 0, 2*existing)
				for range existing {
					seed = append(seed, edges...)
				}
				if _, err := s.AddEdges(ctx, &pb.AddEdgesRequest{Edges: seed}); err != nil {
					b.Fatal(err)
				}
				if order == "append" {
					wall = rt.clock.Now().WallNs
				}
				peer := hlc.NodeID{0xa1}
				var seq uint64
				b.ReportAllocs()
				for b.Loop() {
					seq++
					stamp := newHLC(wall, peer)
					stamp.Logical = uint32(seq)
					m := &pb.Mutation{Origin: peer[:], Seq: seq, Hlc: stamp, Op: &pb.MutationOp{Op: &pb.MutationOp_AddEdges{AddEdges: &pb.AddEdgesRequest{Edges: edges}}}}
					if err := s.ApplyMutation(ctx, m); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

func TestEdgeOnlyOriginConstraints(t *testing.T) {
	for _, method := range []string{"Add", "Put"} {
		t.Run(method, func(t *testing.T) {
			cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
			cache.RetainDanglingEdgeHistory()
			ttl := time.Now().Add(time.Minute)
			for _, key := range []string{"tail", "head"} {
				v := &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: key}, Expiration: timestamppb.New(ttl)}
				if err := cache.PutVertexWithExpiration(key, v, ttl); err != nil {
					t.Fatal(err)
				}
			}
			svc := NewExecutor(cache)
			svc.dataAuthorization = true // trusted policy composition; wire admission has separate coverage
			write := func(edges []*pb.Edge) error {
				if method == "Add" {
					_, err := svc.AddEdges(context.Background(), &pb.AddEdgesRequest{Edges: edges})
					return err
				}
				_, err := svc.PutEdges(context.Background(), &pb.PutEdgesRequest{Edges: edges})
				return err
			}
			live := &pb.Edge{Tail: "tail", Head: "head", Weight: 2, Expiration: timestamppb.New(time.Now().Add(time.Hour))}
			if err := write([]*pb.Edge{live}); err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"tail", "head"} {
				value, ok := cache.GetVertex(key)
				if !ok || value.GetString_() != key || !value.GetExpiration().AsTime().Equal(ttl) {
					t.Fatal("Edge extended or changed endpoint", key)
				}
			}
			for _, row := range cache.SnapshotVertices() {
				if !row.Expiration.Equal(ttl) {
					t.Fatal("Edge extended physical endpoint TTL", row.Key)
				}
			}
			err := write([]*pb.Edge{{Tail: "tail", Head: "head", Weight: 7}, {Tail: "tail", Head: "missing", Weight: 3}})
			if connect.CodeOf(err) != connect.CodeFailedPrecondition || !errors.Is(err, graphcache.ErrEdgeEndpointNotLive) {
				t.Fatal("missing endpoint error", err)
			}
			if weight, ok := cache.GetWeight("tail", "head"); !ok || weight != 2 {
				t.Fatal("partial constrained batch", weight, ok)
			}
			if _, ok := cache.GetVertex("missing"); ok {
				t.Fatal("fabricated endpoint")
			}
			if !blindReceiptDisposition(err) {
				t.Fatal("private liveness escaped blind disposition")
			}
		})
	}
	t.Run("OFF preserves implicit endpoints", func(t *testing.T) {
		cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
		svc := NewExecutor(cache)
		if _, err := svc.AddEdges(context.Background(), &pb.AddEdgesRequest{Edges: []*pb.Edge{{Tail: "tail", Head: "head", Weight: 1}}}); err != nil {
			t.Fatal(err)
		}
		if _, ok := cache.GetVertex("head"); !ok {
			t.Fatal("OFF legacy endpoint creation lost")
		}
	})
}

func TestEdgeEndpointEffectRejectsOtherArms(t *testing.T) {
	if err := validateEdgeEndpointEffect(&pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{}}}); err == nil {
		t.Fatal("misplaced effect accepted")
	}
	if err := validateEdgeEndpointEffect(&pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdges{AddEdges: &pb.AddEdgesRequest{}}}); err != nil {
		t.Fatal(err)
	}
}

func TestProtectedPeerRejectsLegacyEndpointEffectsBeforeProgress(t *testing.T) {
	cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
	svc := NewExecutor(cache)
	svc.dataAuthorization = true
	m := receiptWALUnionGraphFixture(&pb.MutationOp{Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: "tail", Head: "head", Weight: 1}}}})
	if err := svc.ApplyMutation(t.Context(), m); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatal("legacy endpoint effect admitted", err)
	}
	if len(cache.SnapshotVertices()) != 0 || len(cache.SnapshotEdges()) != 0 {
		t.Fatal("rejected legacy peer changed graph")
	}
}

func TestSparseLocalProtectedEdgePutKeepsEndpointRows(t *testing.T) {
	ctx := t.Context()
	rt := openSparseTarpGraphOnlyTestRuntime(t, t.TempDir(), 1, "")
	service := rt.Executor()
	key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
	headExpiration := timestamppb.New(time.Unix(0, rt.clock.Now().WallNs).Add(time.Hour))
	if _, err := service.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
		{Key: key.Tail, Value: &pb.Vertex_String_{String_: "tail value"}},
		{Key: key.Head, Value: &pb.Vertex_String_{String_: "head value"}, Expiration: headExpiration},
	}}); err != nil {
		t.Fatal(err)
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	old, err := rt.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	service.dataAuthorization = true
	first := &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: 4}
	last := &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: 7}
	missing := &pb.Edge{Tail: key.Tail, Head: "missing", Weight: 9}
	seq := service.localOriginSequence()
	if _, err := service.PutEdges(ctx, &pb.PutEdgesRequest{Edges: []*pb.Edge{first, missing}}); connect.CodeOf(err) != connect.CodeFailedPrecondition ||
		service.localOriginSequence() != seq || rt.graph.EdgeCount() != 0 {
		t.Fatalf("missing endpoint changed the protected batch or Origin: %v", err)
	}
	got, err := service.PutEdges(ctx, &pb.PutEdgesRequest{Edges: []*pb.Edge{first, last}})
	want := []pb.PutOutcome{pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE, pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE}
	if err != nil || !slices.Equal(got.GetOutcomes(), want) || service.localOriginSequence() != seq+1 {
		t.Fatalf("duplicate protected Put = %v/%v", got, err)
	}
	if err := rt.GraphStore().WithReadView(func(current *graphstore.ReadView) error {
		source, found, err := rows.GetSource(current.Snapshot, current.Generation, key, graphstore.SourceID{})
		if err != nil || !found || source.Weight != last.GetWeight() {
			t.Fatalf("selected Reset Source = %+v/%t/%v", source, found, err)
		}
		for _, endpoint := range []string{key.Tail, key.Head} {
			before, beforeFound, err := rows.GetVertex(old.Snapshot, old.Generation, endpoint)
			if err != nil || !beforeFound {
				t.Fatalf("missing endpoint in original cut for %q: %t/%v", endpoint, beforeFound, err)
			}
			after, afterFound, err := rows.GetVertex(current.Snapshot, current.Generation, endpoint)
			if err != nil || !afterFound || before.HLC != after.HLC || !before.Expiration.Equal(after.Expiration) ||
				!proto.Equal(before.Value, after.Value) {
				t.Fatalf("protected Put changed endpoint %q: %+v/%t/%v", endpoint, after, afterFound, err)
			}
		}
		return rows.VerifyNoEdgeRows(ctx, old.Snapshot, old.Generation, key)
	}); err != nil {
		t.Fatal(err)
	}
}

func TestExactVertexDeleteRepairsAcrossProtectedAdd(t *testing.T) {
	for _, tc := range []struct {
		name               string
		local, deleteFirst bool
		protected, retain  bool
		implicit, sparse   bool
	}{
		{name: "peer Delete first", deleteFirst: true, protected: true, retain: true},
		{name: "sparse peer Delete waits for Add", deleteFirst: true, protected: true, retain: true, sparse: true},
		{name: "protected Add first before peer Delete", protected: true, retain: true},
		{name: "local Delete first", local: true, deleteFirst: true, protected: true, retain: true},
		{name: "protected Add first before local Delete", local: true, protected: true, retain: true},
		{name: "ordinary Add remains fenced", retain: true},
		{name: "local Delete over ordinary Add remains fenced", local: true, retain: true},
		{name: "implicit endpoint owner remains fenced", retain: true, implicit: true},
		{name: "without dangling history remains fenced", protected: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			open := func() (*ServingRuntime, *Executor) {
				graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](time.Hour)
				if tc.retain {
					graph.RetainDanglingEdgeHistory()
				}
				var rt *ServingRuntime
				var err error
				if tc.sparse {
					graphcache.EnableStorageKeyPrefixIndex(graph)
					db, openErr := graphstore.Open(ctx, dir, hlc.NodeID{1})
					if openErr != nil {
						t.Fatal(openErr)
					}
					stage, restoreErr := RestoreGraphOnlyStorage(ctx, graph, db)
					if restoreErr != nil {
						t.Fatal(errors.Join(restoreErr, db.Close()))
					}
					rt, err = NewTarpGraphServingRuntime(ctx, graph, db, mutationlog.Options{Capacity: 16}, stage, "")
					if err != nil {
						t.Fatal(errors.Join(err, db.Close()))
					}
				} else {
					rt, err = OpenGraphDatabase(ctx, dir, hlc.NodeID{1}, graph, mutationlog.Options{Capacity: 16}, "")
					if err != nil {
						t.Fatal(err)
					}
				}
				t.Cleanup(func() { _ = rt.Close() })
				return rt, rt.Executor().WithTombstoneTTL(time.Hour)
			}
			rt, executor := open()
			rt.tarp.trackSearch = true
			key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
			vertices := []*pb.Vertex{ownedBarrierTestVertex(key.Tail, "tail payload")}
			if !tc.implicit {
				vertices = append(vertices, ownedBarrierTestVertex(key.Head, "head payload"))
			}
			if _, err := executor.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: vertices}); err != nil {
				t.Fatal(err)
			}
			rows, err := graphstorage.Rows()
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
			oldSearch, err := readTarpSearchCut(ctx, old.Snapshot, old.Generation)
			if err != nil {
				t.Fatal(err)
			}
			addID, deleteID := hlc.NodeID{0xa1}, hlc.NodeID{0xa2}
			deleteSeq := uint64(1)
			if tc.local {
				deleteID = rt.clock.NodeID()
				deleteSeq = executor.LocalSeq(deleteID) + 1
			}
			id := graphcache.ContribID{0xb1}
			at := rt.clock.Now().WallNs
			add := &pb.Mutation{
				Origin: addID[:], Seq: 1, Hlc: newHLC(at, addID),
				Op: &pb.MutationOp{NoEndpointCreation: tc.protected, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
					Edge: &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: 3}, ContribId: id[:],
				}}},
			}
			del := &pb.Mutation{
				Origin: deleteID[:], Seq: deleteSeq, Hlc: newHLC(at+1, deleteID),
				TombstoneExpiration: timestamppb.New(time.Unix(0, at+1).Add(time.Hour)),
				Op:                  &pb.MutationOp{Op: &pb.MutationOp_DeleteVertex{DeleteVertex: &pb.DeleteVertexRequest{Key: key.Head}}},
			}
			reject := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject independent WAL")}
			restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Accepted: true, Effective: 3}}, reject)
			err = executor.ApplyMutation(ctx, add)
			restore()
			if !errors.Is(err, reject) || executor.LocalSeq(addID) != 0 {
				t.Fatalf("Add did not retain a pending owner: %v", err)
			}
			initialAdd := executor.pendingMutations[addID][1]
			if initialAdd == nil || !initialAdd.applied || !initialAdd.walOp.(*graphAddEffectEnvelope).ownedRows.RequiresIsolatedStorage() {
				t.Fatalf("Add failed to establish independent ownership: %+v", initialAdd)
			}
			stage := rt.tarp.stage
			rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
				if err := stage(ctx, gen, snap, batch, keys, writer); err != nil {
					return err
				}
				return reject
			}
			if tc.local {
				_, err = executor.DeleteVertex(ctx, &pb.DeleteVertexRequest{Key: key.Head})
			} else {
				err = executor.ApplyMutation(ctx, del)
			}
			rt.tarp.stage = stage
			pendingDelete := executor.pendingMutations[deleteID][deleteSeq]
			if tc.local {
				pendingDelete = executor.pendingLocalMutation
			}
			if tc.sparse {
				if !errors.Is(err, errPendingVertexPutRepair) || pendingDelete == nil || pendingDelete.applied ||
					executor.LocalSeq(deleteID) != deleteSeq-1 {
					t.Fatalf("sparse Vertex Delete did not stay queued: %v, pending=%+v", err, pendingDelete)
				}
				if err := executor.ApplyMutation(ctx, add); err != nil || executor.LocalSeq(addID) != 1 {
					t.Fatalf("original protected Add repair = %v", err)
				}
				if err := executor.ApplyMutation(ctx, del); err != nil || executor.LocalSeq(deleteID) != deleteSeq {
					t.Fatalf("queued sparse Delete after Add repair = %v", err)
				}
				if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
					if _, found, err := rows.GetVertex(view.Snapshot, view.Generation, key.Head); err != nil || found {
						t.Fatalf("queued sparse Delete did not remove its endpoint: %t/%v", found, err)
					}
					source, found, err := rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{ContribID: id})
					if err != nil || !found || source.Weight != 3 {
						t.Fatalf("queued sparse Delete changed protected history: %+v/%t/%v", source, found, err)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				return
			}
			if !tc.protected || !tc.retain {
				if connect.CodeOf(err) != connect.CodeUnavailable || errors.Is(err, reject) || pendingDelete != nil && pendingDelete.applied ||
					executor.LocalSeq(deleteID) != deleteSeq-1 {
					t.Fatalf("unproved overlap reached Vertex Delete application: %v, pending=%+v", err, pendingDelete)
				}
				if _, found := rt.graph.GetVertex(key.Head); !found {
					t.Fatal("refused Delete removed the applied endpoint")
				}
				return
			}
			if !errors.Is(err, reject) || pendingDelete == nil || !pendingDelete.applied ||
				ownedVertexEffect(pendingDelete.walOp) == nil || executor.LocalSeq(deleteID) != deleteSeq-1 {
				t.Fatalf("Delete did not retain its independent exact effect: %v, %+v", err, pendingDelete)
			}
			del = pendingDelete.mutation
			assertRows := func(gen uint64, snap *tarp.Snapshot, added, deleted bool) {
				t.Helper()
				v, found, err := rows.GetVertex(snap, gen, key.Head)
				if err != nil || found == deleted || found && v.Value.GetString_() != "head payload" {
					t.Fatalf("endpoint = %+v/%t/%v, delete durable=%t", v, found, err, deleted)
				}
				floor, found, err := rows.GetFloor(snap, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: key.Head})
				if err != nil || found != deleted || found && (floor.HLC != hlcFromProto(del.GetHlc()) || !floor.Expiration.Equal(del.GetTombstoneExpiration().AsTime())) {
					t.Fatalf("Delete floor = %+v/%t/%v, durable=%t", floor, found, err, deleted)
				}
				_, found, err = rows.GetEdge(snap, gen, key)
				if err != nil || found != added {
					t.Fatalf("Edge header=%t/%v, Add durable=%t", found, err, added)
				}
				source, found, err := rows.GetSource(snap, gen, key, graphstore.SourceID{ContribID: id})
				if err != nil || found != added || found && !source.Equal(graphstore.Source{Weight: 3, HLC: hlcFromProto(add.GetHlc())}) {
					t.Fatalf("protected Source = %+v/%t/%v, durable=%t", source, found, err, added)
				}
			}
			assertActive := func(added, deleted bool) {
				t.Helper()
				if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
					assertRows(gen, snap, added, deleted)
					current, err := readTarpSearchCut(ctx, snap, gen)
					wantSearchSeq := oldSearch.last
					if deleted {
						wantSearchSeq++
					}
					if err != nil || current.last != wantSearchSeq || current.epoch != oldSearch.epoch {
						t.Fatalf("Search journal = %+v/%v, want sequence %d", current, err, wantSearchSeq)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				wantAddSeq, wantDeleteSeq := uint64(0), deleteSeq-1
				if added {
					wantAddSeq = 1
				}
				if deleted {
					wantDeleteSeq = deleteSeq
				}
				if executor.LocalSeq(addID) != wantAddSeq || executor.LocalSeq(deleteID) != wantDeleteSeq {
					t.Fatalf("origin frontiers Add=%d, Delete=%d; want %d and %d", executor.LocalSeq(addID), executor.LocalSeq(deleteID), wantAddSeq, wantDeleteSeq)
				}
			}
			repairDelete := func() error {
				if !tc.local {
					return executor.ApplyMutation(ctx, del)
				}
				gate := executor.lockPublicationGate("test_repair", false)
				defer gate.Unlock()
				return executor.prepareLocalMutationLocked()
			}
			assertActive(false, false)
			thirdID := hlc.NodeID{0xa3}
			third := &pb.Mutation{
				Origin: thirdID[:], Seq: 1, Hlc: newHLC(del.GetHlc().GetWallNs()+int64(time.Millisecond), thirdID),
				Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{
					Vertex: ownedBarrierTestVertex(key.Head, "unrelated later payload"),
				}}},
			}
			if err := executor.ApplyMutation(ctx, third); connect.CodeOf(err) != connect.CodeUnavailable {
				t.Fatalf("a third write reached an unresolved Delete postimage: %v", err)
			}
			if blocked := executor.pendingMutations[thirdID][1]; blocked == nil || blocked.applied || executor.LocalSeq(thirdID) != 0 {
				t.Fatalf("third write did not remain unapplied: %+v", blocked)
			}

			repairs := []func() error{func() error { return executor.ApplyMutation(ctx, add) }, repairDelete}
			if tc.deleteFirst {
				repairs[0], repairs[1] = repairs[1], repairs[0]
			}
			for i, repair := range repairs {
				if err := repair(); err != nil {
					t.Fatalf("repair %d: %v", i, err)
				}
				assertActive(i == 1 || !tc.deleteFirst, i == 1 || tc.deleteFirst)
			}
			assertRows(old.Generation, old.Snapshot, false, false)
			if err := old.Close(); err != nil {
				t.Fatal(err)
			}
			if err := rt.Close(); err != nil {
				t.Fatal(err)
			}
			rt, executor = open()
			assertActive(true, true)
			if response, err := executor.GetEdge(ctx, &pb.GetEdgeRequest{Tail: key.Tail, Head: key.Head}); connect.CodeOf(err) != connect.CodeNotFound {
				t.Fatalf("reopen exposed a dangling Edge: %v/%v", response, err)
			}
			remaining := map[hlc.NodeID]mutationlog.MutationOp{addID: initialAdd.walOp, deleteID: pendingDelete.walOp}
			if err := rt.log.VisitRetained(func(entry mutationlog.Entry) error {
				m, ok := graphMutationFromLog(entry.Op)
				if !ok {
					return nil
				}
				origin := hlc.NodeID(m.GetOrigin())
				want, ok := graphMutationFromLog(remaining[origin])
				if !ok || want.GetSeq() != m.GetSeq() {
					return nil
				}
				original, originalErr := encodeRelayRecord(remaining[origin], 0)
				reopened, reopenedErr := encodeRelayRecord(entry.Op, 0)
				if originalErr != nil || reopenedErr != nil || !bytes.Equal(original, reopened) {
					t.Fatalf("reopen changed relay bytes for origin %x: %v/%v", origin, originalErr, reopenedErr)
				}
				delete(remaining, origin)
				return nil
			}); err != nil || len(remaining) != 0 {
				t.Fatalf("reopen retained WAL entries missing=%v err=%v", remaining, err)
			}
		})
	}
}

func TestExactPeerVertexPutRepairsAcrossProtectedAdd(t *testing.T) {
	for _, putFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("put-first=%t", putFirst), func(t *testing.T) {
			ctx, dir := t.Context(), t.TempDir()
			open := func() (*ServingRuntime, *Executor) {
				t.Helper()
				graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](time.Hour)
				graph.RetainDanglingEdgeHistory()
				rt, err := OpenGraphDatabase(ctx, dir, hlc.NodeID{1}, graph, mutationlog.Options{Capacity: 16}, "")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = rt.Close() })
				return rt, rt.Executor()
			}
			rt, executor := open()
			edge := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
			vertices := []*pb.Vertex{ownedBarrierTestVertex(edge.Tail, "tail"), ownedBarrierTestVertex(edge.Head, "old")}
			if _, err := executor.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: vertices}); err != nil {
				t.Fatal(err)
			}
			rows, err := graphstorage.Rows()
			if err != nil {
				t.Fatal(err)
			}
			old, err := rt.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = old.Close() }()
			addOrigin, putOrigin := hlc.NodeID{0xa1}, hlc.NodeID{0xa2}
			id := graphcache.ContribID{0xb1}
			at := rt.clock.Now().WallNs
			add := &pb.Mutation{Origin: addOrigin[:], Seq: 1, Hlc: newHLC(at, addOrigin), Op: &pb.MutationOp{
				NoEndpointCreation: true,
				Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
					Edge: &pb.Edge{Tail: edge.Tail, Head: edge.Head, Weight: 3}, ContribId: id[:],
				}},
			}}
			replacement := ownedBarrierTestVertex(edge.Head, "replacement")
			replacement.Expiration = timestamppb.New(time.Unix(0, at).Add(time.Hour))
			put := &pb.Mutation{Origin: putOrigin[:], Seq: 1, Hlc: newHLC(at+1, putOrigin), Op: &pb.MutationOp{
				Op: &pb.MutationOp_PutVertices{PutVertices: &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
					ownedBarrierTestVertex(edge.Head, "earlier slot"), replacement,
				}}},
			}}
			reject := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject independent WAL")}
			restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Accepted: true, Effective: 3}}, reject)
			err = executor.ApplyMutation(ctx, add)
			restore()
			if !errors.Is(err, reject) {
				t.Fatalf("expected a pending Add: %v", err)
			}
			stage := rt.tarp.stage
			rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
				if err := stage(ctx, gen, snap, batch, keys, writer); err != nil {
					return err
				}
				return reject
			}
			err = executor.ApplyMutation(ctx, put)
			rt.tarp.stage = stage
			pending := executor.pendingMutations[putOrigin][1]
			if !errors.Is(err, reject) || pending == nil || !pending.applied || ownedVertexEffect(pending.walOp) == nil {
				t.Fatalf("expected a pending exact Put: %v, %+v", err, pending)
			}
			assertRows := func(gen uint64, snap *tarp.Snapshot, added, replaced bool) {
				t.Helper()
				v, found, err := rows.GetVertex(snap, gen, edge.Head)
				if !found || err != nil {
					t.Fatalf("endpoint: %t/%v", found, err)
				}
				if replaced {
					if !proto.Equal(v.Value, replacement) || !v.Expiration.Equal(replacement.GetExpiration().AsTime()) || v.HLC != hlcFromProto(put.GetHlc()) {
						t.Fatalf("replacement changed: %+v", v)
					}
				} else if v.Value.GetString_() != "old" || !v.Expiration.IsZero() {
					t.Fatalf("unselected replacement appeared in the old cut: %+v", v)
				}
				source, found, err := rows.GetSource(snap, gen, edge, graphstore.SourceID{ContribID: id})
				if err != nil || found != added || found && !source.Equal(graphstore.Source{Weight: 3, HLC: hlcFromProto(add.GetHlc())}) {
					t.Fatalf("Source = %+v/%t/%v, Add selected=%t", source, found, err, added)
				}
			}
			active := func(added, replaced bool) {
				t.Helper()
				if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
					assertRows(gen, snap, added, replaced)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			active(false, false)
			first, second := add, put
			if putFirst {
				first, second = put, add
			}
			if err := executor.ApplyMutation(ctx, first); err != nil {
				t.Fatal(err)
			}
			active(!putFirst, putFirst)
			if err := executor.ApplyMutation(ctx, second); err != nil {
				t.Fatal(err)
			}
			active(true, true)
			assertRows(old.Generation, old.Snapshot, false, false)
			if err := old.Close(); err != nil {
				t.Fatal(err)
			}
			if err := rt.Close(); err != nil {
				t.Fatal(err)
			}
			rt, executor = open()
			active(true, true)
			if executor.LocalSeq(addOrigin) != 1 || executor.LocalSeq(putOrigin) != 1 {
				t.Fatal("reopen lost the independent origin frontiers")
			}
		})
	}
}

func TestPeerTerminalEdgePutKeepsOriginalWALAndDefersOverlappingAdd(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		t.Run(fmt.Sprintf("explicit barrier=%t", explicit), func(t *testing.T) {
			checkPeerTerminalEdgePutKeepsOriginalWAL(t, explicit, false)
		})
	}
}

func TestPeerGenericTerminalEdgePutKeepsOriginalWALAndDefersOverlappingAdd(t *testing.T) {
	checkPeerTerminalEdgePutKeepsOriginalWAL(t, true, true)
}

func checkPeerTerminalEdgePutKeepsOriginalWAL(t *testing.T, explicit, mixed bool) {
	t.Helper()
	ctx, dir := t.Context(), t.TempDir()
	rt := openSparseTarpGraphOnlyTestRuntime(t, dir, 1, "")
	s := rt.Executor()
	const tail, head = "tail", "head"
	key := graphstore.EdgeKey[string]{Tail: tail, Head: head}
	barrierKey := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: tail, Head: head}
	if _, err := s.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: tail, Head: head, Weight: 2}}); err != nil {
		t.Fatal(err)
	}
	old, err := rt.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	originalHeader, found, err := rows.GetEdge(old.Snapshot, old.Generation, key)
	if err != nil || !found {
		t.Fatalf("original Edge header: %t/%v", found, err)
	}
	originalSource, found, err := rows.GetSource(old.Snapshot, old.Generation, key, graphstore.SourceID{})
	if err != nil || !found || originalSource.Weight != 2 {
		t.Fatalf("original reset Source = %+v/%t/%v", originalSource, found, err)
	}

	owner, writer, other := hlc.NodeID{0x62}, hlc.NodeID{0x63}, hlc.NodeID{0x64}
	stamp := rt.clock.Now().WallNs
	reset := &pb.Mutation{Origin: owner[:], Seq: 1, Hlc: newHLC(stamp+1, owner), Op: &pb.MutationOp{
		NoEndpointCreation: true,
		Op: &pb.MutationOp_PutEdge{PutEdge: &pb.PutEdgeRequest{Edge: &pb.Edge{
			Tail: tail, Head: head, Weight: 11, Expiration: timestamppb.New(time.Unix(0, stamp).Add(-time.Second)),
		}}},
	}}
	if explicit {
		reset.Op.Op = &pb.MutationOp_ReplicatedPutEdges{ReplicatedPutEdges: &pb.ReplicatedPutEdges{
			Entries: []*pb.ReplicatedPutEdge{{Outcome: &pb.ReplicatedPutEdge_CausalBarrier{
				CausalBarrier: &pb.EdgeCausalBarrier{Tail: tail, Head: head},
			}}},
		}}
	}
	wantAppliedBuckets, wantResetOwners := 0, 1
	wantEffects := []graphPutAcceptedEffect{{Index: 0, Kind: graphPutEffectBarrier}}
	if mixed {
		reset.Op.GetReplicatedPutEdges().Entries = append(reset.Op.GetReplicatedPutEdges().Entries, &pb.ReplicatedPutEdge{Outcome: &pb.ReplicatedPutEdge_Live{
			Live: &pb.Edge{Tail: "other-tail", Head: "other-head", Weight: 6},
		}})
		wantAppliedBuckets, wantResetOwners = 1, 0
		wantEffects = append(wantEffects, graphPutAcceptedEffect{Index: 1, Kind: graphPutEffectLive})
	}
	addID, independentID := graphcache.ContribID{0x63}, graphcache.ContribID{0x64}
	makeAdd := func(id hlc.NodeID, delta int64, edge graphstore.EdgeKey[string], identity graphcache.ContribID) *pb.Mutation {
		return &pb.Mutation{Origin: id[:], Seq: 1, Hlc: newHLC(stamp+delta, id), Op: &pb.MutationOp{
			NoEndpointCreation: true,
			Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
				Edge: &pb.Edge{Tail: edge.Tail, Head: edge.Head, Weight: 7}, ContribId: identity[:],
			}},
		}}
	}
	overlap := makeAdd(writer, 2, key, addID)
	disjoint := makeAdd(other, 3, graphstore.EdgeKey[string]{Tail: head, Head: tail}, independentID)
	implicitOrigin := hlc.NodeID{0x65}
	implicit := makeAdd(implicitOrigin, 4, graphstore.EdgeKey[string]{Tail: tail, Head: "implicit-head"}, graphcache.ContribID{0x65})
	implicit.Op.NoEndpointCreation = false
	originalStage := rt.tarp.stage
	rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject terminal peer Put")}
	rt.tarp.stage = func(context.Context, uint64, *tarp.Snapshot, graphstore.Writer, graphcache.StorageKeys[string], graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		return rejected
	}
	err = s.ApplyMutation(ctx, reset)
	rt.tarp.stage = originalStage
	if !errors.Is(err, rejected) || s.LocalSeq(owner) != 0 || rt.graph.EdgeCount() != wantAppliedBuckets {
		t.Fatalf("terminal Put did not remain applied but unselected: %v (frontier %d, buckets %d)", err, s.LocalSeq(owner), rt.graph.EdgeCount())
	}
	retained := s.pendingGraphOwners[owner]
	if retained == nil || retained != s.pendingMutations[owner][1] {
		t.Fatal("the refused peer WAL has no matching proved graph owner")
	}
	func() {
		s.replicationCutMu.Lock()
		defer s.replicationCutMu.Unlock()
		delete(s.pendingGraphOwners, owner)
		s.origins.mu.Lock()
		s.origins.m[owner] = originRow{seq: ^uint64(0), hlc: hlcFromProto(reset.GetHlc())}
		s.origins.mu.Unlock()
		if !s.anyPendingGraphEffect(func(op mutationlog.MutationOp) bool { return op == retained.walOp }) {
			t.Fatal("the native pending queue lost an applied overlap without the index and tracker")
		}
		s.pendingGraphOwners[owner] = retained
	}()
	if err := s.ApplyMutation(ctx, overlap); connect.CodeOf(err) != connect.CodeUnavailable || rt.graph.StorageError() != nil {
		t.Fatalf("overlapping Add should wait without a storage fault: %v (storage %v)", err, rt.graph.StorageError())
	}
	if queued := s.pendingMutations[writer][1]; queued == nil || queued.applied || s.LocalSeq(writer) != 0 {
		t.Fatalf("overlapping Add was not queued unapplied: %+v", queued)
	}
	pending := s.pendingMutations[owner][1]
	if pending == nil || !pending.applied {
		t.Fatalf("original terminal Put was not retained: %+v", pending)
	}
	effect, ok := pending.walOp.(*graphPutEffectEnvelope)
	if !ok || len(effect.ownedReset) != wantResetOwners || !proto.Equal(effect.GraphMutation(), reset) ||
		!slices.Equal(effect.Accepted, wantEffects) || effect.edgeRemovals.HasProtectedEndpointPreimage() != mixed {
		t.Fatalf("original terminal Put owner = %+v", pending)
	}
	wantRelay, err := encodeRelayRecord(effect, 0)
	if err != nil {
		t.Fatal(err)
	}

	assertPreimage := func(view *graphstore.ReadView) error {
		t.Helper()
		header, found, err := rows.GetEdge(view.Snapshot, view.Generation, key)
		if err != nil || !found || header != originalHeader {
			t.Fatalf("old committed Edge header = %+v/%t/%v", header, found, err)
		}
		source, found, err := rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{})
		if err != nil || !found || !source.Equal(originalSource) {
			t.Fatalf("old committed reset Source = %+v/%t/%v", source, found, err)
		}
		if _, found, err := rows.GetFloor(view.Snapshot, view.Generation, barrierKey); err != nil || found {
			t.Fatalf("unselected Put leaked its D3: %t/%v", found, err)
		}
		if _, found, err := rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{ContribID: addID}); err != nil || found {
			t.Fatalf("blocked Add leaked its Source: %t/%v", found, err)
		}
		return nil
	}
	if mixed {
		if err := s.ApplyMutation(ctx, implicit); connect.CodeOf(err) != connect.CodeUnavailable || s.LocalSeq(implicitOrigin) != 0 {
			t.Fatalf("implicit Edge crossed a pending qualified Put: %v (frontier %d)", err, s.LocalSeq(implicitOrigin))
		}
	}
	if err := s.ApplyMutation(ctx, disjoint); err != nil || s.LocalSeq(other) != 1 {
		t.Fatalf("disjoint Add = %v (frontier %d)", err, s.LocalSeq(other))
	}
	if seq, err := s.CommittedOriginSequence(ctx, owner); err != nil || seq != 0 {
		t.Fatalf("unreleased Origin = %d, %v", seq, err)
	}
	if err := rt.GraphStore().WithReadView(assertPreimage); err != nil {
		t.Fatal(err)
	}
	if err := s.ApplyMutation(ctx, reset); err != nil || s.LocalSeq(owner) != 1 || s.LocalSeq(writer) != 0 ||
		s.pendingGraphOwners[owner] != nil {
		t.Fatalf("repair original Put = %v (frontiers %d/%d)", err, s.LocalSeq(owner), s.LocalSeq(writer))
	}
	assertBarrier := func(view *graphstore.ReadView) error {
		t.Helper()
		floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, barrierKey)
		if err != nil || !found || floor.HLC != hlcFromProto(reset.GetHlc()) || !floor.Expiration.IsZero() {
			t.Fatalf("selected D3 = %+v/%t/%v", floor, found, err)
		}
		return nil
	}
	if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		if err := assertBarrier(view); err != nil {
			return err
		}
		return rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, key)
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.ApplyMutation(ctx, overlap); err != nil || s.LocalSeq(writer) != 1 {
		t.Fatalf("repair original queued Add = %v (frontier %d)", err, s.LocalSeq(writer))
	}
	var extraBuckets int
	if mixed {
		if err := s.ApplyMutation(ctx, implicit); err != nil || s.LocalSeq(implicitOrigin) != 1 {
			t.Fatalf("implicit Edge after proof release = %v (frontier %d)", err, s.LocalSeq(implicitOrigin))
		}
		extraBuckets = 1
	}
	if err := assertPreimage(old); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(old.Close(), rt.Close()); err != nil {
		t.Fatal(err)
	}
	rt = openSparseTarpGraphOnlyTestRuntime(t, dir, 1, "")
	s = rt.Executor()
	if s.LocalSeq(owner) != 1 || s.LocalSeq(writer) != 1 || s.LocalSeq(other) != 1 ||
		rt.graph.EdgeCount() != wantAppliedBuckets+2+extraBuckets || rt.graph.StorageError() != nil {
		t.Fatalf("reopened frontiers %d/%d/%d, buckets %d, fault %v",
			s.LocalSeq(owner), s.LocalSeq(writer), s.LocalSeq(other), rt.graph.EdgeCount(), rt.graph.StorageError())
	}
	if response, err := s.GetEdge(ctx, &pb.GetEdgeRequest{Tail: tail, Head: head}); err != nil || response.GetEdge().GetWeight() != 7 {
		t.Fatalf("reopened Edge = %v/%v", response, err)
	}
	if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		if err := assertBarrier(view); err != nil {
			return err
		}
		source, found, err := rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{ContribID: addID})
		if err != nil || !found || !source.Equal(graphstore.Source{Weight: 7, HLC: hlcFromProto(overlap.GetHlc())}) {
			t.Fatalf("selected newer Add Source = %+v/%t/%v", source, found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var foundRelay bool
	if err := rt.log.VisitRetained(func(entry mutationlog.Entry) error {
		m, ok := graphMutationFromLog(entry.Op)
		if !ok || !bytes.Equal(m.GetOrigin(), owner[:]) {
			return nil
		}
		foundRelay = true
		got, err := encodeRelayRecord(entry.Op, 0)
		if err != nil || !bytes.Equal(got, wantRelay) {
			t.Fatalf("terminal Put original WAL changed: %v", err)
		}
		return nil
	}); err != nil || !foundRelay {
		t.Fatalf("original Put relay frame missing: %v", err)
	}
}

func TestPeerFloorFreeEdgeDeleteKeepsOriginalWALAndDefersOverlappingPut(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	rt := openSparseTarpGraphOnlyTestRuntime(t, dir, 1, "")
	s := rt.Executor().WithTombstoneTTL(0)
	key := graphstore.EdgeKey[string]{Tail: "a", Head: "b"}
	if _, err := s.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: 2}}); err != nil {
		t.Fatal(err)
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
	owner, later := hlc.NodeID{0x61}, hlc.NodeID{0x62}
	stamp := rt.clock.Now().WallNs
	remove := &pb.Mutation{Origin: owner[:], Seq: 1, Hlc: newHLC(stamp+1, owner), Op: &pb.MutationOp{
		Op: &pb.MutationOp_DeleteEdge{DeleteEdge: &pb.DeleteEdgeRequest{Tail: key.Tail, Head: key.Head}},
	}}
	put := &pb.Mutation{Origin: later[:], Seq: 1, Hlc: newHLC(stamp+2, later), Op: &pb.MutationOp{
		Op: &pb.MutationOp_PutEdge{PutEdge: &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: 7}}},
	}}
	original := rt.tarp.stage
	rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject floor-free peer Edge Delete WAL")}
	rt.tarp.stage = func(context.Context, uint64, *tarp.Snapshot, graphstore.Writer, graphcache.StorageKeys[string], graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		return rejected
	}
	err = s.ApplyMutation(ctx, remove)
	rt.tarp.stage = original
	if !errors.Is(err, rejected) || s.LocalSeq(owner) != 0 || rt.graph.EdgeCount() != 0 {
		t.Fatalf("terminal Delete not retained applied: %v, frontier %d, buckets %d", err, s.LocalSeq(owner), rt.graph.EdgeCount())
	}
	if err := s.ApplyMutation(ctx, put); connect.CodeOf(err) != connect.CodeUnavailable || rt.graph.StorageError() != nil || s.LocalSeq(later) != 0 {
		t.Fatalf("overlapping Put was not deferred: %v, storage %v, frontier %d", err, rt.graph.StorageError(), s.LocalSeq(later))
	}
	if pending := s.pendingMutations[later][1]; pending == nil || pending.applied {
		t.Fatalf("later Put was not queued unapplied: %+v", pending)
	}
	if err := s.ApplyMutation(ctx, remove); err != nil || s.LocalSeq(owner) != 1 || s.LocalSeq(later) != 0 {
		t.Fatalf("exact Delete repair = %v, frontiers %d/%d", err, s.LocalSeq(owner), s.LocalSeq(later))
	}
	if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		if _, found, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: key.Tail, Head: key.Head}); found || err != nil {
			t.Fatalf("floor-free repair installed D4: %t/%v", found, err)
		}
		return rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, key)
	}); err != nil {
		t.Fatal(err)
	}
	if got, found, err := rows.GetSource(old.Snapshot, old.Generation, key, graphstore.SourceID{}); err != nil || !found || got.Weight != 2 {
		t.Fatalf("old pin changed: %+v/%t/%v", got, found, err)
	}
	if err := s.ApplyMutation(ctx, put); err != nil || s.LocalSeq(later) != 1 {
		t.Fatalf("later Put retry = %v, frontier %d", err, s.LocalSeq(later))
	}
	if err := errors.Join(old.Close(), rt.Close()); err != nil {
		t.Fatal(err)
	}
	rt = openSparseTarpGraphOnlyTestRuntime(t, dir, 1, "")
	s = rt.Executor()
	if got, err := s.GetEdge(ctx, &pb.GetEdgeRequest{Tail: key.Tail, Head: key.Head}); err != nil || got.GetEdge().GetWeight() != 7 || s.LocalSeq(owner) != 1 || s.LocalSeq(later) != 1 {
		t.Fatalf("post-reopen Edge %v/%v, frontiers %d/%d", got, err, s.LocalSeq(owner), s.LocalSeq(later))
	}
}

func TestSparseGraphFirstProtectedAddRefusalAndOriginalRepair(t *testing.T) {
	for _, tc := range []struct {
		name     string
		outcome  tarp.Outcome
		endpoint bool
	}{
		{name: "endpoint refusal", outcome: tarp.NotApplied, endpoint: true},
		{name: "ordinary definite rejection", outcome: tarp.NotApplied},
		{name: "uncertain outcome wrapping endpoint cause", outcome: tarp.Unknown, endpoint: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			rt := openSparseTarpGraphOnlyTestRuntime(t, t.TempDir(), 1, "")
			service := rt.Executor().WithTombstoneTTL(time.Hour)
			key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
			disjoint := graphstore.EdgeKey[string]{Tail: key.Tail, Head: "other"}
			if _, err := service.PutEdges(ctx, &pb.PutEdgesRequest{Edges: []*pb.Edge{
				{Tail: key.Tail, Head: key.Head, Weight: 1},
				{Tail: disjoint.Tail, Head: disjoint.Head, Weight: 2},
			}}); err != nil {
				t.Fatal(err)
			}
			rows, err := graphstorage.Rows()
			if err != nil {
				t.Fatal(err)
			}
			old, err := rt.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			peer, resetPeer, appendPeer := hlc.NodeID{0x91}, hlc.NodeID{0x92}, hlc.NodeID{0x93}
			id := graphcache.ContribID{3}
			at := rt.clock.Now().WallNs
			operation := &pb.Mutation{
				Origin: peer[:], Seq: 1, Hlc: newHLC(at, peer),
				Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
					Edge: &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: 3}, ContribId: id[:],
				}}},
			}
			cause := errors.New("reject prepared Add")
			if tc.endpoint {
				cause = graphcache.ErrProtectedEdgeAddEndpointChanged
			}
			rejection := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tc.outcome, Err: cause}
			restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Accepted: true, Effective: 4}}, rejection)
			err = service.ApplyMutation(ctx, operation)
			restore()
			if !errors.Is(err, cause) || service.LocalSeq(peer) != 0 {
				t.Fatalf("first Add advanced its origin or lost refusal: %v", err)
			}
			pending := service.pendingMutations[peer][1]
			if tc.endpoint {
				if pending != nil && pending.applied || service.receiptCommitFaulted != (tc.outcome == tarp.Unknown) {
					t.Fatalf("endpoint refusal retained applied rows or used the wrong fault: %+v", pending)
				}
				if weight, found := rt.graph.GetWeight(key.Tail, key.Head); !found || weight != 1 {
					t.Fatalf("unselected Source changed applied weight: %g/%t", weight, found)
				}
				if tc.outcome == tarp.Unknown {
					if pending == nil || !proto.Equal(pending.mutation, operation) || pending.directStructure == 0 ||
						service.pendingDirectStructure != pending.directStructure || service.pendingDirectFrontier != nil {
						t.Fatalf("ambiguous publish released or changed its charged original: %+v", pending)
					}
					return
				}
			} else {
				if pending == nil || !pending.applied || !pending.faulted {
					t.Fatalf("ordinary rejection lost the applied owner: %+v", pending)
				}
				original := pending.walOp.(*graphAddEffectEnvelope)
				if !original.ownedRows.RequiresIsolatedStorage() || !original.ownedRows.PreservesEndpoints() {
					t.Fatal("protected Add on an existing bucket did not retain a typed Edge-only owner")
				}
				reset := &pb.Mutation{
					Origin: resetPeer[:], Seq: 1, Hlc: newHLC(at+1, resetPeer),
					Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_PutEdge{PutEdge: &pb.PutEdgeRequest{
						Edge: &pb.Edge{Tail: disjoint.Tail, Head: disjoint.Head, Weight: 7},
					}}},
				}
				if err := service.ApplyMutation(ctx, reset); err != nil || service.LocalSeq(resetPeer) != 1 || service.LocalSeq(peer) != 0 {
					t.Fatalf("disjoint protected Reset crossed the Add owner: %v", err)
				}
				// Another protected peer can also create a disjoint header
				// sharing the endpoint, changing the original admission degree.
				reverse := graphstore.EdgeKey[string]{Tail: key.Head, Head: key.Tail}
				appendID := graphcache.ContribID{4}
				another := &pb.Mutation{
					Origin: appendPeer[:], Seq: 1, Hlc: newHLC(at+2, appendPeer),
					Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
						Edge: &pb.Edge{Tail: reverse.Tail, Head: reverse.Head, Weight: 9}, ContribId: appendID[:],
					}}},
				}
				if err := service.ApplyMutation(ctx, another); err != nil || service.LocalSeq(appendPeer) != 1 || service.LocalSeq(peer) != 0 {
					t.Fatalf("disjoint protected Add crossed the original owner: %v", err)
				}
				if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
					if _, found, err := rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{ContribID: id}); err != nil || found {
						t.Fatalf("disjoint Reset published the wrong Source: %t/%v", found, err)
					}
					source, found, err := rows.GetSource(view.Snapshot, view.Generation, disjoint, graphstore.SourceID{})
					if err != nil || !found || source.Weight != 7 {
						t.Fatalf("disjoint Reset Source = %+v/%t/%v", source, found, err)
					}
					source, found, err = rows.GetSource(view.Snapshot, view.Generation, reverse, graphstore.SourceID{ContribID: appendID})
					if err != nil || !found || source.Weight != 9 {
						t.Fatalf("disjoint Add Source = %+v/%t/%v", source, found, err)
					}
					before, err := rows.GetTopologyDegree(old.Snapshot, old.Generation, key.Tail)
					if err != nil {
						return err
					}
					want := graphstore.TopologyDegree{In: before.In + 1, Out: before.Out}
					if after, err := rows.GetTopologyDegree(view.Snapshot, view.Generation, key.Tail); err != nil || after != want {
						t.Fatalf("disjoint Add degree = %+v/%v, want %+v", after, err, want)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				write := rt.tarp.stage
				rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
					if writer != original.ownedRows {
						t.Fatal("retry bypassed the original typed owner")
					}
					return write(ctx, gen, snap, batch, keys, writer)
				}
				defer func() { rt.tarp.stage = write }()
			}
			if err := service.ApplyMutation(ctx, operation); err != nil || service.LocalSeq(peer) != 1 {
				t.Fatalf("protected Add repair = %v, frontier %d", err, service.LocalSeq(peer))
			}
			if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				source, found, err := rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{ContribID: id})
				if err != nil || !found || source.Weight != 3 || source.HLC != hlcFromProto(operation.GetHlc()) {
					t.Fatalf("original Source = %+v/%t/%v", source, found, err)
				}
				if _, found, err := rows.GetSource(old.Snapshot, old.Generation, key, graphstore.SourceID{ContribID: id}); err != nil || found {
					t.Fatalf("old pin observed the repaired Source: %t/%v", found, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestGraphOnlyOrdinaryAddAfterProtectedFiniteEndpointRepair(t *testing.T) {
	ctx := t.Context()
	rt, service := openNamespacedStoredPrefixRuntime(t, t.TempDir())
	api := service.Public()
	const anchor, finite, other = "anchor", "finite", "other"
	deadline := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	vertex := &pb.Vertex{Key: finite, Value: &pb.Vertex_String_{String_: "finite"}, Expiration: timestamppb.New(deadline)}
	if _, err := api.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: anchor}, vertex, {Key: other}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := api.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: anchor, Head: anchor, Weight: 1}}); err != nil {
		t.Fatal(err)
	}
	if !rt.graph.UsesSettledUnprojectedEdgeHeaders() || len(rt.graph.SnapshotVertices()) != 0 {
		t.Fatal("test requires durable Vertex and Edge membership")
	}
	old, err := rt.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	physical := func(key string) string { return keyspace.DataPrefix + key }
	protected := func(node hlc.NodeID, tail, head string, id graphcache.ContribID) *pb.Mutation {
		return &pb.Mutation{Origin: node[:], Seq: 1, Hlc: newHLC(rt.clock.Now().WallNs, node), NamespaceFormat: keyspace.Version,
			Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
				Edge: &pb.Edge{Tail: physical(tail), Head: physical(head), Weight: 3}, ContribId: id[:],
			}}},
		}
	}
	firstID, linkedID, nextID := graphcache.ContribID{0xa1}, graphcache.ContribID{0xa2}, graphcache.ContribID{0xa3}
	pending := protected(hlc.NodeID{2}, anchor, anchor, firstID)
	linked := protected(hlc.NodeID{3}, finite, anchor, linkedID)
	linkedDeadline := deadline.Add(-time.Minute)
	linked.GetOp().GetAddEdge().GetEdge().Expiration = timestamppb.New(linkedDeadline)
	refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse original protected Add")}
	for _, attempt := range []struct {
		mutation  *pb.Mutation
		effective float32
	}{{pending, 4}, {linked, 3}} {
		restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Accepted: true, Effective: attempt.effective}}, refusal)
		err := retainPeerGraphOriginalForTest(t, service, attempt.mutation)
		restore()
		if !errors.Is(err, refusal) {
			t.Fatalf("protected Add did not retain a definite original: %v", err)
		}
		owner := service.pendingMutations[hlc.NodeID(attempt.mutation.GetOrigin())][1]
		if owner == nil || !owner.applied || !owner.faulted {
			t.Fatal("definite rejection lost the original applied owner")
		}
	}
	for _, original := range []*pb.Mutation{pending, linked} {
		if err := service.ApplyMutation(ctx, original); err != nil || requireCommittedOriginSequence(t, service, hlc.NodeID(original.GetOrigin())) != 1 {
			t.Fatalf("repair protected Add = %v", err)
		}
	}
	if len(rt.graph.SnapshotVertices()) != 0 || rt.graph.VertexCount() != 3 || rt.graph.EdgeCount() != 2 {
		t.Fatal("repaired protected Add did not leave the finite connected descriptor omitted")
	}
	afterRepair, err := rt.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = afterRepair.Close() })
	first := graphstore.EdgeKey[string]{Tail: physical(finite), Head: physical(anchor)}
	source, present, err := rows.GetSource(afterRepair.Snapshot, afterRepair.Generation, first, graphstore.SourceID{ContribID: linkedID})
	if err != nil || !present || source.HLC != hlcFromProto(linked.GetHlc()) || !source.Expiration.Equal(linkedDeadline) || source.Weight != 3 {
		t.Fatalf("protected original Source = %+v/%t/%v", source, present, err)
	}
	if _, present, err := rows.GetSource(old.Snapshot, old.Generation, first, graphstore.SourceID{ContribID: linkedID}); err != nil || present {
		t.Fatalf("older pin acquired the repaired Source: %t/%v", present, err)
	}
	next := graphstore.EdgeKey[string]{Tail: physical(finite), Head: physical(other)}
	originalVertex, present, err := rows.GetVertex(old.Snapshot, old.Generation, physical(finite))
	if err != nil || !present {
		t.Fatalf("older pin lost the original finite Vertex: %t/%v", present, err)
	}
	assertVertex := func(view *graphstore.ReadView) {
		t.Helper()
		got, present, err := rows.GetVertex(view.Snapshot, view.Generation, physical(finite))
		if err != nil || !present || !got.Expiration.Equal(deadline) || got.HLC != originalVertex.HLC || !proto.Equal(got.Value, originalVertex.Value) {
			t.Fatalf("finite Vertex changed = %+v/%t/%v", got, present, err)
		}
	}
	nextDeadline := deadline.Add(time.Minute)
	req := &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: finite, Head: other, Weight: 7, Expiration: timestamppb.New(nextDeadline)}, ContribId: nextID[:]}
	refusedEndpoint := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: graphcache.ErrProtectedEdgeAddEndpointChanged}
	restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Accepted: true, Effective: 7}}, refusedEndpoint)
	_, err = api.AddEdge(ctx, req)
	restore()
	if !errors.Is(err, refusedEndpoint) || service.pendingLocalMutation != nil || rt.graph.StorageError() != nil ||
		len(rt.graph.SnapshotVertices()) != 0 || rt.graph.EdgeCount() != 2 || rt.GraphStore().CommittedRevision() != afterRepair.Revision {
		t.Fatalf("ordinary Add did not reach the exact writer or failed to roll back: %v", err)
	}
	result, err := api.AddEdge(ctx, req)
	if err != nil || result.GetEffectiveWeight() != 7 {
		t.Fatalf("ordinary Add after exact repair = %v/%v", result, err)
	}
	if descriptors := rt.graph.SnapshotVertices(); len(descriptors) != 0 {
		t.Fatalf("ordinary Add retained finite connected descriptors after acknowledgement: %+v", descriptors)
	}
	assertVertex(old)
	assertVertex(afterRepair)
	for _, pin := range []*graphstore.ReadView{old, afterRepair} {
		if _, present, err := rows.GetSource(pin.Snapshot, pin.Generation, next, graphstore.SourceID{ContribID: nextID}); err != nil || present {
			t.Fatalf("older pin acquired the subsequent Source: %t/%v", present, err)
		}
	}
	if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		assertVertex(view)
		for _, expect := range []struct {
			edge   graphstore.EdgeKey[string]
			id     graphcache.ContribID
			weight float32
			expiry time.Time
		}{{first, linkedID, 3, linkedDeadline}, {next, nextID, 7, nextDeadline}} {
			current, present, err := rows.GetSource(view.Snapshot, view.Generation, expect.edge, graphstore.SourceID{ContribID: expect.id})
			if err != nil || !present || current.Weight != expect.weight || !current.Expiration.Equal(expect.expiry) ||
				expect.edge == first && !current.Equal(source) {
				t.Fatalf("selected Source %v = %+v/%t/%v", expect.edge, current, present, err)
			}
		}
		return view.Rows().VerifyGraphMetadata(ctx)
	}); err != nil {
		t.Fatal(err)
	}
}

func TestGraphOnlyOrdinaryPutAfterProtectedFiniteEndpointRepair(t *testing.T) {
	ctx := t.Context()
	rt, service := openNamespacedStoredPrefixRuntime(t, t.TempDir())
	api := service.Public()
	deadline := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	vertex := ownedBarrierTestVertex("finite", "original")
	vertex.Expiration = timestamppb.New(deadline)
	protectedEdge, protectedID, protectedStamp := repairProtectedAddsConnectingFiniteTestVertex(t, rt, service, vertex)
	if _, err := api.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "other"}}); err != nil {
		t.Fatal(err)
	}
	old, err := rt.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	original, found, err := rows.GetVertex(old.Snapshot, old.Generation, protectedEdge.Tail)
	if err != nil || !found {
		t.Fatalf("old finite Vertex = %+v/%t/%v", original, found, err)
	}
	newEdge := graphstore.EdgeKey[string]{Tail: protectedEdge.Tail, Head: keyspace.DataPrefix + "other"}
	expiration := deadline.Add(time.Minute)
	request := &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "finite", Head: "other", Weight: 7, Expiration: timestamppb.New(expiration)}}
	refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse ordinary finite endpoint Put")}
	stage := rt.tarp.stage
	rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
		keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		if _, ok := writer.(*graphcache.EdgeResetTransaction[string, *pb.Vertex]); !ok ||
			!slices.Equal(keys.Edges, []graphcache.EdgeKey[string]{graphcache.EdgeKey[string](newEdge)}) {
			t.Fatalf("ordinary Put did not reach the staged writer: %T, edges=%v", writer, keys.Edges)
		}
		if err := stage(ctx, gen, snap, batch, keys, writer); err != nil {
			return err
		}
		return refusal
	}
	local := service.LocalSeq(rt.NodeID())
	_, err = api.PutEdge(ctx, request)
	rt.tarp.stage = stage
	if !errors.Is(err, refusal) || connect.CodeOf(err) != connect.CodeUnavailable || service.pendingLocalMutation != nil ||
		rt.graph.StorageError() != nil || service.LocalSeq(rt.NodeID()) != local || rt.GraphStore().CommittedRevision() != old.Revision {
		t.Fatalf("ordinary Put refusal changed the selected graph: %v", err)
	}
	if _, err := api.GetEdge(ctx, &pb.GetEdgeRequest{Tail: request.GetEdge().GetTail(), Head: request.GetEdge().GetHead()}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("definite refusal published the new Edge: %v", err)
	}
	if _, err := api.PutEdge(ctx, request); err != nil || service.LocalSeq(rt.NodeID()) != local+1 || service.publicationFaultCount != 0 {
		t.Fatalf("ordinary Put retry did not publish once: %v", err)
	}
	entries := mustRetainedPayloads(t, rt.log)
	selected, ok := graphMutationFromLog(entries[len(entries)-1].Op)
	if !ok {
		t.Fatal("ordinary Put retry lost the selected relay evidence")
	}
	stamp := hlcFromProto(selected.GetHlc())
	visible, err := api.GetVertex(ctx, &pb.GetVertexRequest{Key: vertex.GetKey()})
	if err != nil || !proto.Equal(visible.GetVertex(), vertex) {
		t.Fatalf("ordinary Put changed the live endpoint: %v/%v", visible, err)
	}
	if _, found, err := rows.GetSource(old.Snapshot, old.Generation, newEdge, graphstore.SourceID{}); err != nil || found {
		t.Fatalf("older pin acquired the new reset Source: %t/%v", found, err)
	}
	if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		current, found, err := rows.GetVertex(view.Snapshot, view.Generation, protectedEdge.Tail)
		if err != nil || !found || !proto.Equal(current.Value, original.Value) || current.HLC != original.HLC ||
			!current.Expiration.Equal(original.Expiration) {
			t.Fatalf("selected finite Vertex = %+v/%t/%v", current, found, err)
		}
		protected, found, err := rows.GetSource(view.Snapshot, view.Generation, protectedEdge, protectedID)
		if err != nil || !found || !protected.Equal(graphstore.Source{HLC: protectedStamp, Weight: 3}) {
			t.Fatalf("original protected Source = %+v/%t/%v", protected, found, err)
		}
		reset, found, err := rows.GetSource(view.Snapshot, view.Generation, newEdge, graphstore.SourceID{})
		if err != nil || !found || !reset.Equal(graphstore.Source{HLC: stamp, Weight: 7, Expiration: expiration}) {
			t.Fatalf("selected reset Source = %+v/%t/%v", reset, found, err)
		}
		return view.Rows().VerifyGraphMetadata(ctx)
	}); err != nil {
		t.Fatal(err)
	}
}

func TestGraphOnlyRejectedFloorFreeDeletePreservesDurableAddEndpoints(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	runtime, executor := openNamespacedStoredPrefixRuntime(t, dir)
	if _, err := executor.Public().PutEdges(ctx, &pb.PutEdgesRequest{Edges: []*pb.Edge{
		{Tail: "tail", Head: "keep", Weight: 1},
		{Tail: "tail", Head: "remove", Weight: 2},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	runtime, executor = openNamespacedStoredPrefixRuntime(t, dir)
	executor.WithTombstoneTTL(0)
	wall := runtime.clock.Now().WallNs
	deleteOrigin, addOrigin := hlc.NodeID{21}, hlc.NodeID{22}
	deletion := &pb.Mutation{
		Origin: deleteOrigin[:], Seq: 1, Hlc: newHLC(wall+1, deleteOrigin), NamespaceFormat: keyspace.Version,
		Op: &pb.MutationOp{Op: &pb.MutationOp_DeleteEdge{DeleteEdge: &pb.DeleteEdgeRequest{Tail: "data:tail", Head: "data:remove"}}},
	}
	id := graphcache.ContribID{7}
	insertion := &pb.Mutation{
		Origin: addOrigin[:], Seq: 1, Hlc: newHLC(wall+2, addOrigin), NamespaceFormat: keyspace.Version,
		Op: &pb.MutationOp{Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
			Edge: &pb.Edge{Tail: "data:tail", Head: "data:new", Weight: 3}, ContribId: id[:],
		}}},
	}
	original := runtime.tarp.stage
	refused := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject original WAL")}
	runtime.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, w graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		if err := original(ctx, gen, snap, w, keys, writer); err != nil {
			return err
		}
		return refused
	}
	t.Cleanup(func() { runtime.tarp.stage = original })
	if err := executor.ApplyMutation(ctx, deletion); !errors.Is(err, refused) || requireCommittedOriginSequence(t, executor, deleteOrigin) != 0 {
		t.Fatalf("floor-free Delete refusal = %v", err)
	}
	pendingDelete := executor.pendingMutations[deleteOrigin][1]
	if pendingDelete == nil || pendingDelete.applied || pendingDelete.faulted || executor.publicationFaultCount != 0 {
		t.Fatal("refused staged Delete changed the applied topology")
	}
	if err := retainPeerGraphOriginalForTest(t, executor, insertion); !errors.Is(err, refused) || requireCommittedOriginSequence(t, executor, addOrigin) != 0 {
		t.Fatalf("ordinary Add did not admit its shared omitted endpoint: %v", err)
	}
	retained := executor.pendingMutations[addOrigin][1]
	if retained == nil {
		t.Fatal("the refused Add has no original WAL to repair")
	}
	add, ok := retained.walOp.(*graphAddEffectEnvelope)
	inserted := graphcache.EdgeKey[string]{Tail: "data:tail", Head: "data:new"}
	if !ok || !retained.applied {
		t.Fatalf("the original Add has no applied owner: %+v", retained)
	}
	if add.ownedRows == nil && !add.addStorage.Floors.ChangesEdgeMembership(inserted) ||
		add.ownedRows != nil && add.ownedRows.WALOnly() {
		t.Fatalf("the original Add did not own the new header: typed=%t accepted=%v", add.ownedRows != nil, add.AcceptedIndexes)
	}
	runtime.tarp.stage = original
	executor.WithTombstoneTTL(time.Hour)
	local := runtime.NodeID()
	before := requireCommittedOriginSequence(t, executor, local)
	if res, err := executor.Public().DeleteEdgeContribution(ctx, &pb.DeleteEdgeContributionRequest{
		Tail: "tail", Head: "new", ContribId: id[:],
	}); res != nil || connect.CodeOf(err) != connect.CodeUnavailable ||
		requireCommittedOriginSequence(t, executor, local) != before || requireCommittedOriginSequence(t, executor, addOrigin) != 0 || executor.publicationFaultCount != 1 {
		t.Fatalf("point Delete crossed the unpublished header: %v/%v", res, err)
	}
	executor.WithTombstoneTTL(0)
	if err := executor.ApplyMutation(ctx, insertion); err != nil || requireCommittedOriginSequence(t, executor, addOrigin) != 1 || requireCommittedOriginSequence(t, executor, deleteOrigin) != 0 {
		t.Fatalf("original Add could not repair independently: %v", err)
	}
	if err := executor.ApplyMutation(ctx, deletion); err != nil || requireCommittedOriginSequence(t, executor, deleteOrigin) != 1 || executor.publicationFaultCount != 0 {
		t.Fatalf("original floor-free Delete could not repair independently: %v", err)
	}
	for _, resident := range runtime.graph.SnapshotVertices() {
		if resident.Key == "data:tail" {
			t.Fatal("the durable-only permanent endpoint acquired a resident descriptor")
		}
	}
	for _, item := range []struct {
		head   string
		weight float32
	}{{head: "new", weight: 3}, {head: "keep", weight: 1}} {
		got, err := executor.Public().GetEdge(ctx, &pb.GetEdgeRequest{Tail: "tail", Head: item.head})
		if err != nil || got.GetEdge().GetWeight() != item.weight {
			t.Fatalf("repaired Edge to %q = %v/%v", item.head, got, err)
		}
	}
	if _, err := executor.Public().GetEdge(ctx, &pb.GetEdgeRequest{Tail: "tail", Head: "remove"}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("deleted Edge still visible after repair: %v", err)
	}
}

func TestGraphOnlyPeerVertexPutAfterProtectedFiniteEndpointRepair(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	runtime, executor := openNamespacedStoredPrefixRuntime(t, dir)
	const physicalKey = "data:finite"
	deadline := timestamppb.New(time.Now().Add(time.Hour))
	original := ownedBarrierTestVertex("finite", "original")
	original.Expiration = deadline
	edge, sourceID, sourceStamp := repairProtectedAddsConnectingFiniteTestVertex(t, runtime, executor, original)
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	old, err := runtime.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	before, found, err := rows.GetVertex(old.Snapshot, old.Generation, physicalKey)
	if err != nil || !found || before.Value.GetString_() != "original" || !before.Expiration.Equal(deadline.AsTime()) {
		t.Fatalf("old admitted finite endpoint = %+v/%t/%v", before, found, err)
	}
	base, err := runtime.graph.CertifyColdVertexSnapshotBase(ctx, rows, old)
	if err != nil || !base.CanRebuildSelectedProjection(old) || base.CanReuseDescriptors(old) {
		t.Fatalf("finite endpoint prevented certification of the exact Snapshot base: %t/%v", base != nil, err)
	}
	checkSelected := func(want string, stamp hlc.Timestamp) {
		t.Helper()
		if value, found, err := runtime.graph.ReadVertex(physicalKey); err != nil || !found || value.GetString_() != want {
			t.Fatalf("selected Core endpoint = %v/%t/%v", value, found, err)
		}
		if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			vertex, found, err := rows.GetVertex(view.Snapshot, view.Generation, physicalKey)
			if err != nil || !found || vertex.Value.GetString_() != want || vertex.HLC != stamp || !vertex.Expiration.Equal(deadline.AsTime()) {
				t.Fatalf("selected finite endpoint = %+v/%t/%v", vertex, found, err)
			}
			source, found, err := rows.GetSource(view.Snapshot, view.Generation, edge, sourceID)
			if err != nil || !found || !source.Equal(graphstore.Source{Weight: 3, HLC: sourceStamp}) {
				t.Fatalf("selected original protected Source = %+v/%t/%v", source, found, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, trial := range []struct {
		value, want string
		wall        int64
		origin      hlc.NodeID
	}{{"late", "original", before.HLC.WallNs - 1, hlc.NodeID{0xa3}}, {"new", "new", sourceStamp.WallNs + 1, hlc.NodeID{0xa4}}} {
		put := ownedBarrierTestVertex(physicalKey, trial.value)
		put.Expiration = deadline
		op := &pb.Mutation{Origin: trial.origin[:], Seq: 1, Hlc: newHLC(trial.wall, trial.origin), NamespaceFormat: keyspace.Version,
			Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertices{PutVertices: &pb.PutVerticesRequest{Vertices: []*pb.Vertex{put}}}},
		}
		if err := executor.ApplyMutation(ctx, op); err != nil || requireCommittedOriginSequence(t, executor, trial.origin) != 1 {
			t.Fatalf("peer Put %q = %v", trial.value, err)
		}
		stamp := before.HLC
		if trial.value == trial.want {
			stamp = hlcFromProto(op.GetHlc())
		}
		checkSelected(trial.want, stamp)
	}
	if pinned, found, err := rows.GetVertex(old.Snapshot, old.Generation, physicalKey); err != nil || !found || pinned.HLC != before.HLC || !proto.Equal(pinned.Value, before.Value) {
		t.Fatalf("old pinned endpoint = %+v/%t/%v", pinned, found, err)
	}
}

func TestGraphOnlyPeerBornExpiredAppendStagesEndpoint(t *testing.T) {
	t.Run("endpoint only", func(t *testing.T) { checkGraphOnlyPeerBornExpiredAppend(t, false) })
	t.Run("beside live append", func(t *testing.T) { checkGraphOnlyPeerBornExpiredAppend(t, true) })
}

func checkGraphOnlyPeerBornExpiredAppend(t *testing.T, mixLiveAppend bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx, dir := t.Context(), t.TempDir()
		rt := openDurableD3SnapshotTestRuntime(t, dir, 1)
		s := rt.Executor()
		if err := rt.CertifyInstallation(s, rt.Replication()); err != nil {
			t.Fatal(err)
		}
		if !rt.graph.UsesSettledUnprojectedEdgeHeaders() {
			t.Fatal("fixture must own the certified durable topology")
		}
		deadline := time.Now().Add(time.Minute)
		vertex := &pb.Vertex{Key: "tail", Value: &pb.Vertex_String_{String_: "selected finite"}, Expiration: timestamppb.New(deadline)}
		if _, err := s.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: vertex}); err != nil {
			t.Fatal(err)
		}
		const baseWeight = 1 << 24
		if _, err := s.Public().PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "tail", Head: "head", Weight: baseWeight}}); err != nil {
			t.Fatal(err)
		}
		survivor, expired := graphcache.ContribID{2}, graphcache.ContribID{3}
		if _, err := s.Public().AddEdge(ctx, &pb.AddEdgeRequest{
			Edge: &pb.Edge{Tail: "tail", Head: "head", Weight: 3}, ContribId: survivor[:],
		}); err != nil {
			t.Fatal(err)
		}
		const liveTail, liveHead = "other-tail", "other-head"
		liveKey := graphstore.EdgeKey[string]{Tail: keyspace.DataPrefix + liveTail, Head: keyspace.DataPrefix + liveHead}
		if mixLiveAppend {
			if _, err := s.Public().PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{
				Tail: liveTail, Head: liveHead, Weight: -baseWeight,
			}}); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(time.Until(deadline))

		old, err := rt.GraphStore().Read()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = old.Close() }()
		rows, err := diskRows()
		if err != nil {
			t.Fatal(err)
		}
		key := graphstore.EdgeKey[string]{Tail: "data:tail", Head: "data:head"}
		before, found, err := rows.GetVertex(old.Snapshot, old.Generation, key.Tail)
		if err != nil || !found || !before.Expiration.Equal(deadline) || before.Value.GetString_() != vertex.GetString_() ||
			before.HLC == (hlc.Timestamp{}) {
			t.Fatalf("selected predecessor = %+v/%t/%v", before, found, err)
		}
		floors, err := rows.ReadEdgeCausalFloors(ctx, old.Rows(), key)
		if err != nil {
			t.Fatal(err)
		}
		edgeBefore, found, err := rows.GetEdge(old.Snapshot, old.Generation, key)
		if err != nil || !found {
			t.Fatalf("selected Edge header = %+v/%t/%v", edgeBefore, found, err)
		}
		sourceID := graphstore.SourceID{ContribID: survivor}
		orderedSources := func(view *graphstore.ReadView, key graphstore.EdgeKey[string], header graphstore.Edge) []graphstore.SourceEntry {
			t.Helper()
			var sources []graphstore.SourceEntry
			if err := rows.VisitOrderedEdgeSources(ctx, view, key, header, func(id graphstore.SourceID, source graphstore.Source) error {
				sources = append(sources, graphstore.SourceEntry{ID: id, Source: source})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			return sources
		}
		sameSources := func(a, b graphstore.SourceEntry) bool { return a.ID == b.ID && a.Source.Equal(b.Source) }
		sourcesBefore := orderedSources(old, key, edgeBefore)
		if len(sourcesBefore) != 2 || !sourcesBefore[0].ID.IsReset() ||
			sourcesBefore[1].ID != sourceID || sourcesBefore[1].Source.Weight != 3 || !sourcesBefore[1].Source.Expiration.IsZero() {
			t.Fatalf("selected permanent Sources = %+v", sourcesBefore)
		}
		var liveHeader graphstore.Edge
		var liveFloors graphstore.EdgeCausalFloors
		var liveBefore []graphstore.SourceEntry
		type endpointCut struct {
			header graphstore.VertexHeader
			floor  graphstore.Floor
			degree graphstore.TopologyDegree
		}
		readLiveEndpoints := func(view *graphstore.ReadView) (out [2]endpointCut) {
			t.Helper()
			for i, endpoint := range [...]string{liveKey.Tail, liveKey.Head} {
				snap, gen := view.Snapshot, view.Generation
				header, found, err := rows.GetVertexHeader(ctx, snap, gen, endpoint)
				if err != nil || !found {
					t.Fatalf("live Append endpoint %q = %+v/%t/%v", endpoint, header, found, err)
				}
				floor, _, err := rows.GetFloor(snap, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: endpoint})
				if err != nil {
					t.Fatal(err)
				}
				degree, err := rows.GetTopologyDegree(snap, gen, endpoint)
				if err != nil {
					t.Fatal(err)
				}
				out[i] = endpointCut{header, floor, degree}
			}
			return out
		}
		var liveEndpointsBefore [2]endpointCut
		if mixLiveAppend {
			liveHeader, found, err = rows.GetEdge(old.Snapshot, old.Generation, liveKey)
			if err != nil || !found {
				t.Fatalf("selected live Append predecessor = %+v/%t/%v", liveHeader, found, err)
			}
			liveFloors, err = rows.ReadEdgeCausalFloors(ctx, old.Rows(), liveKey)
			if err != nil {
				t.Fatal(err)
			}
			liveBefore = orderedSources(old, liveKey, liveHeader)
			if len(liveBefore) != 1 || !liveBefore[0].ID.IsReset() || liveBefore[0].Source.Weight != -baseWeight {
				t.Fatalf("selected live Append Sources = %+v", liveBefore)
			}
			liveEndpointsBefore = readLiveEndpoints(old)
		}
		vertexBarrier := graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: key.Tail}
		barrierBefore, _, err := rows.GetFloor(old.Snapshot, old.Generation, vertexBarrier)
		if err != nil {
			t.Fatal(err)
		}
		tip, _ := rt.log.LastSeq()
		oldRelay, err := rt.TarpBackupWitness(old.Snapshot, old.Generation)
		if err != nil || oldRelay.LocalSeq != tip {
			t.Fatalf("selected Relay witness = %+v/%v, want tip %d", oldRelay, err, tip)
		}
		origin := hlc.NodeID{2}
		newDeadline := deadline.Add(-time.Second)
		adds := &pb.AddEdgesRequest{
			Edges: []*pb.Edge{
				{Tail: key.Tail, Head: key.Head, Weight: 100},
				{Tail: key.Tail, Head: key.Head, Weight: 7, Expiration: timestamppb.New(newDeadline)},
			},
			ContribIds: [][]byte{survivor[:], expired[:]},
		}
		const effective = baseWeight + 4
		want := graphcache.EdgeAddOutcomes{{Effective: effective}, {Accepted: true, Effective: effective}}
		accepted := []uint32{1}
		liveID := graphcache.ContribID{4}
		liveDeadline := deadline.Add(time.Hour)
		if mixLiveAppend {
			adds.Edges = append(adds.Edges, &pb.Edge{
				Tail: liveKey.Tail, Head: liveKey.Head, Weight: -3, Expiration: timestamppb.New(liveDeadline),
			})
			adds.ContribIds = append(adds.ContribIds, liveID[:])
			want = append(want, graphcache.EdgeAddOutcome{Accepted: true, Effective: -effective})
			accepted = append(accepted, 2)
		}
		delivery := &pb.Mutation{
			NamespaceFormat: keyspace.Version, Origin: origin[:], Seq: 1, Hlc: newHLC(time.Now().UnixNano(), origin),
			Op: &pb.MutationOp{Op: &pb.MutationOp_AddEdges{AddEdges: adds}},
		}
		liveAfter := append(slices.Clone(liveBefore), graphstore.SourceEntry{
			ID:     graphstore.SourceID{ContribID: liveID},
			Source: graphstore.Source{HLC: hlcFromProto(delivery.GetHlc()), Weight: -3, Expiration: liveDeadline},
		})
		checkLiveAppend := func(view *graphstore.ReadView, selected bool) error {
			t.Helper()
			snap, gen := view.Snapshot, view.Generation
			header, present, err := rows.GetEdge(snap, gen, liveKey)
			if err != nil || !present || header != liveHeader {
				t.Fatalf("live Append header = %+v/%t/%v, want %+v", header, present, err, liveHeader)
			}
			if got, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), liveKey); err != nil || got != liveFloors {
				t.Fatalf("live Append changed Edge floors: %+v/%v, want %+v", got, err, liveFloors)
			}
			if got := readLiveEndpoints(view); got != liveEndpointsBefore {
				t.Fatalf("live Append changed endpoints: %+v, want %+v", got, liveEndpointsBefore)
			}
			wantSources, wantWeight := liveBefore, float32(-baseWeight)
			if selected {
				wantSources, wantWeight = liveAfter, -effective
			}
			if got := orderedSources(view, liveKey, header); !slices.EqualFunc(got, wantSources, sameSources) {
				t.Fatalf("live Append selected=%t Sources = %+v, want %+v", selected, got, wantSources)
			}
			summary, err := rows.Recovery(view.Rows()).SummarizeEdgeSources(ctx, liveKey, header, time.Now())
			if err != nil || summary.Count != len(wantSources) || summary.Weight != wantWeight {
				t.Fatalf("live Append selected=%t fold = %+v/%v, want %g", selected, summary, err, wantWeight)
			}
			return rows.CheckIncomingEdge(snap, gen, liveKey)
		}
		checkRows := func(view *graphstore.ReadView, selected, reopened bool) error {
			t.Helper()
			if view.Generation != old.Generation {
				t.Fatalf("generation = %d, want %d", view.Generation, old.Generation)
			}
			snap, gen := view.Snapshot, view.Generation
			tail, present, err := rows.GetVertex(snap, gen, key.Tail)
			if err != nil || present == reopened || present && (tail.HLC != before.HLC ||
				selected && (!tail.Expiration.Equal(newDeadline) || tail.Value.GetValue() != nil) ||
				!selected && (!tail.Expiration.Equal(before.Expiration) || !proto.Equal(tail.Value, before.Value))) {
				t.Fatalf("endpoint selected=%t reopened=%t: %+v/%t/%v", selected, reopened, tail, present, err)
			}
			wantBarrier := barrierBefore
			if reopened {
				wantBarrier.HLC = before.HLC
			}
			if got, _, err := rows.GetFloor(snap, gen, vertexBarrier); err != nil || got != wantBarrier {
				t.Fatalf("endpoint D3 = %+v/%v, want %+v", got, err, wantBarrier)
			}
			if got, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), key); err != nil || got != floors {
				t.Fatalf("Edge floors changed: %+v/%v, want %+v", got, err, floors)
			}
			if degree, err := rows.GetTopologyDegree(snap, gen, key.Tail); err != nil || degree != (graphstore.TopologyDegree{Out: 1}) {
				t.Fatalf("tail incidence changed: %+v/%v", degree, err)
			}
			if err := rows.CheckIncomingEdge(snap, gen, key); err != nil {
				t.Fatal(err)
			}
			header, present, err := rows.GetEdge(snap, gen, key)
			if err != nil || !present || header != edgeBefore {
				t.Fatalf("selected Edge header = %+v/%t/%v, want %+v", header, present, err, edgeBefore)
			}
			if got := orderedSources(view, key, header); !slices.EqualFunc(got, sourcesBefore, sameSources) {
				t.Fatalf("endpoint-only Append changed ordered Sources: %+v, want %+v", got, sourcesBefore)
			}
			if _, present, err := rows.GetSource(snap, gen, key, graphstore.SourceID{ContribID: expired}); err != nil || present {
				t.Fatalf("born-expired Source was materialized: %t/%v", present, err)
			}
			summary, err := rows.Recovery(view.Rows()).SummarizeEdgeSources(ctx, key, header, time.Now())
			if err != nil || summary.Count != 2 || summary.Weight != effective {
				t.Fatalf("selected Source fold = %+v/%v", summary, err)
			}
			if mixLiveAppend {
				return checkLiveAppend(view, selected)
			}
			return nil
		}
		refused := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse born-expired peer Add")}
		write := rt.tarp.stage
		defer func() { rt.tarp.stage = write }()
		var staged graphcache.EdgeAddOutcomes
		var rowWriter graphcache.StorageRowWriter[string, *pb.Vertex]
		attempts := 0
		rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
			keys graphcache.StorageKeys[string], owner graphcache.StorageRowWriter[string, *pb.Vertex],
		) error {
			if err := write(ctx, gen, snap, batch, keys, owner); err != nil {
				return err
			}
			attempts++
			rowWriter = owner
			if tx, ok := owner.(*graphcache.EdgeAddTransaction[string, *pb.Vertex]); ok {
				staged = tx.Result()
			} else {
				staged = nil
			}
			if attempts == 1 {
				return refused
			}
			return nil
		}
		err = s.ApplyMutation(ctx, delivery)
		var definite *mutationlog.DefiniteWALAbort
		pending := s.pendingMutations[origin][1]
		if !errors.Is(err, refused) || !errors.As(err, &definite) || attempts != 1 || pending == nil || !proto.Equal(pending.mutation, delivery) {
			t.Fatalf("real row staging did not leave a retryable delivery: writer=%T pending=%+v err=%v", rowWriter, pending, err)
		}
		if rt.GraphStore().CommittedRevision() != old.Revision || requireCommittedOriginSequence(t, s, origin) != 0 {
			t.Fatal("refused Add selected Graph or Origin")
		}
		if last, _ := rt.log.LastSeq(); last != tip {
			t.Fatalf("refused Add advanced Relay: %d, want %d", last, tip)
		}
		if pending.applied || pending.faulted || pending.walOp != nil || s.publicationFaultCount != 0 {
			var positions []uint32
			var sameDelivery, typedOwner bool
			if effect, ok := pending.walOp.(*graphAddEffectEnvelope); ok {
				positions = effect.AcceptedIndexes
				sameDelivery = proto.Equal(effect.GraphMutation(), delivery)
				typedOwner = effect.ownedRows != nil
			}
			t.Fatalf("refused Add acquired an Original: writer=%T applied=%t faulted=%t Original=%T sameDelivery=%t accepted=%v typedOwner=%t faults=%d",
				rowWriter, pending.applied, pending.faulted, pending.walOp, sameDelivery, positions, typedOwner, s.publicationFaultCount)
		}
		if !slices.Equal(staged, want) {
			t.Fatalf("typed Add results = %+v, want %+v (writer %T)", staged, want, rowWriter)
		}
		if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error { return checkRows(view, false, false) }); err != nil {
			t.Fatal(err)
		}
		if err := s.ApplyMutation(ctx, delivery); err != nil {
			t.Fatalf("retry exact delivery: %v", err)
		}
		rt.tarp.stage = write
		if attempts != 2 || !slices.Equal(staged, want) {
			t.Fatalf("retry did not use the same typed writer: attempts=%d writer=%T outcomes=%+v", attempts, rowWriter, staged)
		}
		if rt.GraphStore().CommittedRevision() != old.Revision+1 || requireCommittedOriginSequence(t, s, origin) != 1 ||
			s.pendingMutations[origin][1] != nil {
			t.Fatal("retry did not select exactly one Graph and Origin")
		}
		if witness, err := rt.TarpBackupWitness(old.Snapshot, old.Generation); err != nil || witness != oldRelay {
			t.Fatalf("retry changed Relay on old pin: %+v/%v, want %+v", witness, err, oldRelay)
		}
		if err := errors.Join(checkRows(old, false, false), old.Close()); err != nil {
			t.Fatal(err)
		}
		checkSelected := func(rt *ServingRuntime, reopened bool) TarpBackupWitness {
			t.Helper()
			var witness TarpBackupWitness
			if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				if err := checkRows(view, true, reopened); err != nil {
					return err
				}
				var err error
				witness, err = rt.TarpBackupWitness(view.Snapshot, view.Generation)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			entries := mustRetainedPayloads(t, rt.log)
			last := entries[len(entries)-1]
			effect, ok := last.Op.(*graphAddEffectEnvelope)
			if !ok || last.Seq != tip+1 || witness.LocalSeq != last.Seq || witness.Digest == oldRelay.Digest ||
				!proto.Equal(effect.GraphMutation(), delivery) || !slices.Equal(effect.AcceptedIndexes, accepted) {
				t.Fatalf("selected Relay = %+v, witness %+v", last, witness)
			}
			return witness
		}
		selected := checkSelected(rt, false)
		if err := rt.Close(); err != nil {
			t.Fatal(err)
		}
		reopened := openDurableD3SnapshotTestRuntime(t, dir, 1)
		receiver := reopened.Executor()
		if err := reopened.CertifyInstallation(receiver, reopened.Replication()); err != nil {
			t.Fatal(err)
		}
		revision := reopened.GraphStore().CommittedRevision()
		if got := checkSelected(reopened, true); got != selected || requireCommittedOriginSequence(t, receiver, origin) != 1 {
			t.Fatalf("Full reopen changed Relay or Origin: %+v, want %+v", got, selected)
		}
		if err := receiver.ApplyMutation(ctx, delivery); err != nil {
			t.Fatal(err)
		}
		if got := checkSelected(reopened, true); got != selected || reopened.GraphStore().CommittedRevision() != revision ||
			requireCommittedOriginSequence(t, receiver, origin) != 1 {
			t.Fatal("duplicate after Full reopen selected a second effect or append")
		}
	})
}

func TestGraphOnlyImplicitEdgeRevivesElapsedEndpointAfterProtectedRepair(t *testing.T) {
	for _, trial := range []struct {
		name                       string
		peer, add, reset, fail, d4 bool
	}{
		{name: "local Put", fail: true, d4: true},
		{name: "peer Put", peer: true},
		{name: "local Add", add: true, fail: true},
		{name: "local Add after Delete", add: true, d4: true},
		{name: "local Reset", reset: true},
	} {
		t.Run(trial.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, dir := t.Context(), t.TempDir()
				runtime := openDurableD3SnapshotTestRuntime(t, dir, 2)
				service := runtime.Executor().WithTombstoneTTL(time.Hour)
				public := service.Public()
				deadline := time.Now().Add(time.Minute)
				vertex := &pb.Vertex{Key: "tail", Value: &pb.Vertex_String_{String_: "old finite"}, Expiration: timestamppb.New(deadline)}
				priorEdge, priorID, priorStamp := repairProtectedAddsConnectingFiniteTestVertex(t, runtime, service, vertex)
				loop := graphstore.EdgeKey[string]{Tail: priorEdge.Tail, Head: priorEdge.Tail}
				applyPut := func(origin hlc.NodeID, wall int64, input *pb.Edge, protected bool) error {
					peer := proto.CloneOf(input)
					peer.Tail, peer.Head = loop.Tail, loop.Head
					return service.ApplyMutation(ctx, &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: origin[:], Seq: 1,
						Hlc: newHLC(wall, origin), Op: &pb.MutationOp{NoEndpointCreation: protected,
							Op: &pb.MutationOp_PutEdge{PutEdge: &pb.PutEdgeRequest{Edge: peer}}},
					})
				}
				if trial.reset {
					if err := applyPut(hlc.NodeID{0xb3}, priorStamp.WallNs+1, &pb.Edge{Weight: 2}, true); err != nil {
						t.Fatal(err)
					}
				} else {
					expired := &pb.Edge{Tail: vertex.Key, Head: vertex.Key, Weight: 1, Expiration: timestamppb.New(time.Now())}
					if got, err := public.PutEdge(ctx, &pb.PutEdgeRequest{Edge: expired}); err != nil || got.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_EXPIRED {
						t.Fatalf("seed loop D3 = %v/%v", got, err)
					}
					if trial.d4 {
						if _, err := public.DeleteEdge(ctx, &pb.DeleteEdgeRequest{Tail: vertex.Key, Head: vertex.Key}); err != nil {
							t.Fatalf("seed loop D4: %v", err)
						}
					}
				}
				old, err := runtime.GraphStore().Read()
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = old.Close() })
				rows, err := diskRows()
				if err != nil {
					t.Fatal(err)
				}
				before, present, err := rows.GetVertex(old.Snapshot, old.Generation, priorEdge.Tail)
				if err != nil || !present || !before.Expiration.Equal(deadline) || before.Value.GetString_() != "old finite" {
					t.Fatalf("original finite Vertex = %+v/%t/%v", before, present, err)
				}
				floorsBefore, err := rows.ReadEdgeCausalFloors(ctx, old.Rows(), loop)
				hasBarrier := floorsBefore.Barrier != (hlc.Timestamp{})
				hasTombstone := floorsBefore.Tombstone.HLC != (hlc.Timestamp{})
				if err != nil || hasBarrier != (!trial.reset && !trial.d4) || hasTombstone != trial.d4 {
					t.Fatalf("original loop D3/D4 = %+v/%v", floorsBefore, err)
				}
				count := runtime.graph.VertexCount()
				time.Sleep(time.Minute)
				if _, err := public.GetVertex(ctx, &pb.GetVertexRequest{Key: vertex.Key}); connect.CodeOf(err) != connect.CodeNotFound {
					t.Fatalf("endpoint before revival = %v", err)
				}
				expires := time.Now().Add(10 * time.Minute)
				edge := &pb.Edge{Tail: vertex.Key, Head: vertex.Key, Weight: 7, Expiration: timestamppb.New(expires)}
				stage := runtime.tarp.stage
				refused := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject exact implicit revival")}
				if trial.fail {
					runtime.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, writer graphstore.Writer,
						keys graphcache.StorageKeys[string], owner graphcache.StorageRowWriter[string, *pb.Vertex],
					) error {
						if err := stage(ctx, gen, snap, writer, keys, owner); err != nil {
							return err
						}
						return refused
					}
				}
				seq := service.LocalSeq(runtime.NodeID())
				var sourceID graphstore.SourceID
				if trial.add {
					sourceID.ContribID = graphcache.ContribID{0xb2}
				}
				applyLocal := func() error {
					t.Helper()
					if trial.add {
						got, err := public.AddEdge(ctx, &pb.AddEdgeRequest{Edge: edge, ContribId: sourceID.ContribID[:]})
						if err == nil && got.GetEffectiveWeight() != edge.Weight {
							t.Fatalf("local Add revival = %v", got)
						}
						return err
					}
					got, err := public.PutEdge(ctx, &pb.PutEdgeRequest{Edge: edge})
					if err == nil && got.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
						t.Fatalf("local reset revival = %v", got)
					}
					return err
				}
				if trial.peer {
					origin := hlc.NodeID{0xb1}
					if err := applyPut(origin, runtime.clock.Now().WallNs+1, edge, false); err != nil || requireCommittedOriginSequence(t, service, origin) != 1 {
						t.Fatalf("peer Put revival = %v", err)
					}
				} else {
					writeErr := applyLocal()
					runtime.tarp.stage = stage
					if trial.fail {
						if !errors.Is(writeErr, refused) || service.pendingLocalMutation != nil || service.publicationFaultCount != 0 ||
							service.LocalSeq(runtime.NodeID()) != seq || runtime.GraphStore().CommittedRevision() != old.Revision {
							t.Fatalf("definite revival refusal changed the selected cut: %v", writeErr)
						}
						if _, err := public.GetVertex(ctx, &pb.GetVertexRequest{Key: vertex.Key}); connect.CodeOf(err) != connect.CodeNotFound {
							t.Fatalf("refused operation revived its endpoint: %v", err)
						}
						writeErr = applyLocal()
					}
					if writeErr != nil || service.LocalSeq(runtime.NodeID()) != seq+1 {
						t.Fatalf("revival did not publish exactly once: %v", writeErr)
					}
				}
				stale := &pb.Edge{Weight: 99, Expiration: timestamppb.New(expires.Add(time.Minute))}
				if err := applyPut(hlc.NodeID{0xb4}, priorStamp.WallNs-1, stale, false); err != nil {
					t.Fatalf("stale peer reset = %v", err)
				}
				if runtime.graph.VertexCount() != count {
					t.Fatalf("existing endpoint revival changed the Vertex census: %d, want %d", runtime.graph.VertexCount(), count)
				}
				if reply, err := public.GetVertex(ctx, &pb.GetVertexRequest{Key: vertex.Key}); err != nil || !reply.GetVertex().GetNil() {
					t.Fatalf("revived Vertex = %v/%v", reply, err)
				}
				if source, found, err := rows.GetSource(old.Snapshot, old.Generation, loop, sourceID); err != nil || found != trial.reset || found && source.Weight != 2 {
					t.Fatalf("old pin changed the loop Source = %+v/%t/%v", source, found, err)
				}
				if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
					var wantFloors graphstore.EdgeCausalFloors
					if trial.add {
						wantFloors = floorsBefore
					}
					floors, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), loop)
					if err != nil || floors != wantFloors {
						t.Fatalf("loop D3/D4 after revival and stale peer reset = %+v/%v, want %+v", floors, err, wantFloors)
					}
					row, present, err := rows.GetVertex(view.Snapshot, view.Generation, loop.Tail)
					if err != nil || !present || row.HLC != before.HLC || !row.Expiration.Equal(expires) {
						t.Fatalf("selected revived endpoint = %+v/%t/%v", row, present, err)
					}
					degree, err := rows.GetTopologyDegree(view.Snapshot, view.Generation, loop.Tail)
					if err != nil || degree != (graphstore.TopologyDegree{Out: 2, In: 1}) {
						t.Fatalf("revived loop degree = %+v/%v", degree, err)
					}
					prior, found, err := rows.GetSource(view.Snapshot, view.Generation, priorEdge, priorID)
					if err != nil || !found || !prior.Equal(graphstore.Source{HLC: priorStamp, Weight: 3}) {
						t.Fatalf("protected history = %+v/%t/%v", prior, found, err)
					}
					source, found, err := rows.GetSource(view.Snapshot, view.Generation, loop, sourceID)
					if err != nil || !found || source.Weight != edge.Weight || !source.Expiration.Equal(expires) {
						t.Fatalf("revived Edge Source = %+v/%t/%v", source, found, err)
					}
					return view.Rows().VerifyGraphMetadata(ctx)
				}); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

func TestGraphOnlyPutStagesSelectedEdgeOverIndependentOriginal(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		local, refuse, mixed bool
	}{
		{name: "local publication", local: true},
		{name: "local mixed retry after disjoint peer repair", local: true, refuse: true, mixed: true},
		{name: "peer retry before disjoint peer repair", refuse: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			runtime := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 2)
			executor := runtime.Executor()
			public := executor.Public()
			for _, edge := range []*pb.Edge{
				{Tail: "victim", Head: "peer", Weight: 2},
				{Tail: "other", Head: "elsewhere", Weight: 1},
			} {
				if _, err := public.PutEdge(ctx, &pb.PutEdgeRequest{Edge: edge}); err != nil {
					t.Fatal(err)
				}
			}
			target := graphstore.EdgeKey[string]{Tail: "data:victim", Head: "data:peer"}
			other := graphstore.EdgeKey[string]{Tail: "data:other", Head: "data:elsewhere"}
			rows, err := diskRows()
			if err != nil {
				t.Fatal(err)
			}
			var baseHeader, otherHeader graphstore.Edge
			if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				for _, entry := range []struct {
					key    graphstore.EdgeKey[string]
					header *graphstore.Edge
				}{{target, &baseHeader}, {other, &otherHeader}} {
					header, exists, err := rows.GetEdge(view.Snapshot, view.Generation, entry.key)
					if !exists || err != nil {
						t.Fatalf("original selected Edge %v = %+v/%t/%v", entry.key, header, exists, err)
					}
					*entry.header = header
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			seed, otherOrigin, putOrigin := hlc.NodeID{0xd1}, hlc.NodeID{0xd2}, hlc.NodeID{0xd3}
			suffix, unrelated := graphcache.ContribID{0x61}, graphcache.ContribID{0x62}
			add := func(key graphstore.EdgeKey[string], origin hlc.NodeID, id graphcache.ContribID, wall int64, weight float32) *pb.Mutation {
				return &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: origin[:], Seq: 1, Hlc: newHLC(wall, origin),
					Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
						Edge: &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: weight}, ContribId: id[:],
					}}}}
			}
			survivor := add(target, seed, suffix, baseHeader.HLC.WallNs+2, 5)
			if err := executor.ApplyMutation(ctx, survivor); err != nil {
				t.Fatal(err)
			}
			held := add(other, otherOrigin, unrelated, otherHeader.HLC.WallNs+1, 3)
			refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject staged Edge publication")}
			restore := rejectStoredAddStage(t, runtime, []graphcache.EdgeAddOutcome{{Accepted: true, Effective: 4}}, refusal)
			err = retainPeerGraphOriginalForTest(t, executor, held)
			restore()
			if !errors.Is(err, refusal) || executor.provedPeerGraphOwner(otherOrigin) == nil {
				t.Fatalf("unrelated Add did not retain the first Original: %v", err)
			}
			old, err := runtime.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			resident := runtime.graph.ResidentEdgeCount()
			put := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: putOrigin[:], Seq: 1, Hlc: newHLC(baseHeader.HLC.WallNs+1, putOrigin),
				Op: &pb.MutationOp{Op: &pb.MutationOp_PutEdge{PutEdge: &pb.PutEdgeRequest{
					Edge: &pb.Edge{Tail: target.Tail, Head: target.Head, Weight: 7},
				}}}}
			write := runtime.tarp.stage
			staged := false
			runtime.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, w graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
				if _, ok := writer.(*graphcache.EdgeResetTransaction[string, *pb.Vertex]); !ok {
					t.Fatalf("settled Edge Put used %T, want its staged Reset", writer)
				}
				staged = true
				if err := write(ctx, gen, snap, w, keys, writer); err != nil {
					return err
				}
				if tc.refuse {
					return refusal
				}
				return nil
			}
			apply := func() error {
				if tc.mixed {
					_, err := public.PutEdges(ctx, &pb.PutEdgesRequest{Edges: []*pb.Edge{
						{Tail: "victim", Head: "peer", Weight: 7},
						{Tail: "first", Head: "incident", Weight: 13},
					}})
					return err
				}
				if tc.local {
					_, err := public.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "victim", Head: "peer", Weight: 7}})
					return err
				}
				return executor.ApplyMutation(ctx, put)
			}
			err = apply()
			runtime.tarp.stage = write
			if !staged || requireCommittedOriginSequence(t, executor, otherOrigin) != 0 {
				t.Fatalf("Put did not stage independently: %v", err)
			}
			if !tc.refuse {
				if err != nil || runtime.graph.ResidentEdgeCount() != resident {
					t.Fatalf("ordinary local Put did not settle cold: %v", err)
				}
			} else {
				if !errors.Is(err, refusal) || runtime.GraphStore().CommittedRevision() != old.Revision ||
					executor.publicationFaultCount != 1 || executor.pendingLocalMutation != nil ||
					executor.provedPeerGraphOwner(putOrigin) != nil || runtime.graph.ResidentEdgeCount() != resident {
					t.Fatalf("the rejected Put changed the cut or retained an applied owner: %v", err)
				}
				want := []graphPutAcceptedEffect{{Index: 0, Kind: graphPutEffectLive}}
				if tc.mixed {
					want = append(want, graphPutAcceptedEffect{Index: 1, Kind: graphPutEffectLive})
				}
				if tc.local {
					if err := executor.ApplyMutation(ctx, held); err != nil {
						t.Fatal(err)
					}
				} else if pending := executor.pendingMutations[putOrigin][1]; pending == nil || pending.applied ||
					pending.walOp != nil || pending.originProof != nil || !proto.Equal(pending.mutation, put) {
					t.Fatalf("the rejected Reset changed the queued peer delivery: %+v", pending)
				}
				tip, _ := runtime.log.LastSeq()
				if err := apply(); err != nil {
					t.Fatalf("exact Put retry = %v", err)
				}
				entries := mustRetainedPayloads(t, runtime.log)
				last := entries[len(entries)-1]
				effect, ok := last.Op.(*graphPutEffectEnvelope)
				if !ok || last.Seq != tip+1 || !slices.Equal(effect.Accepted, want) ||
					!tc.local && !proto.Equal(effect.GraphMutation(), put) {
					t.Fatalf("retry did not select exactly one Put at its original slots: %+v", last)
				}
				original, err := encodeReceiptWALUnion(effect)
				if err != nil {
					t.Fatal(err)
				}
				if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
					assertSelectedEdgeRelayRecord(t, view.Snapshot, view.Generation, tip+1, original)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			if !tc.local || !tc.refuse {
				if requireCommittedOriginSequence(t, executor, otherOrigin) != 0 {
					t.Fatal("the Reset selected the unrelated Original")
				}
				if err := executor.ApplyMutation(ctx, held); err != nil {
					t.Fatal(err)
				}
			}
			got, err := public.GetEdge(ctx, &pb.GetEdgeRequest{Tail: "victim", Head: "peer"})
			want := float32(12)
			if tc.local {
				want = 7
			}
			if err != nil || got.GetEdge().GetWeight() != want || executor.publicationFaultCount != 0 {
				t.Fatalf("selected Edge weight = %v/%v, want %g", got, err, want)
			}
			if tc.mixed {
				fresh, err := public.GetEdge(ctx, &pb.GetEdgeRequest{Tail: "first", Head: "incident"})
				if err != nil || fresh.GetEdge().GetWeight() != 13 {
					t.Fatalf("mixed retry did not select its new Edge and implicit endpoints: %v/%v", fresh, err)
				}
				if err := rows.VerifyNoEdgeRows(ctx, old.Snapshot, old.Generation, graphstore.EdgeKey[string]{Tail: "data:first", Head: "data:incident"}); err != nil {
					t.Fatalf("old cut acquired the mixed Put's new Edge: %v", err)
				}
			}
			if _, found, err := rows.GetSource(old.Snapshot, old.Generation, target, graphstore.SourceID{ContribID: suffix}); err != nil || !found {
				t.Fatalf("original read pin lost the committed Source: %t/%v", found, err)
			}
		})
	}
}

func TestGraphOnlyEdgePutBesidePendingFloorOnlyContributionDelete(t *testing.T) {
	for _, tc := range []struct {
		name           string
		peer, putFirst bool
	}{
		{name: "local C2 first"},
		{name: "local Put first", putFirst: true},
		{name: "peer C2 first", peer: true},
		{name: "peer Put first", peer: true, putFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, dir := t.Context(), t.TempDir()
			rt := openDurableD3SnapshotTestRuntime(t, dir, 1)
			s := rt.Executor().WithTombstoneTTL(time.Hour)
			if _, err := s.Public().PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "a", Head: "b", Weight: 2}}); err != nil {
				t.Fatal(err)
			}
			live := graphstore.EdgeKey[string]{Tail: "data:a", Head: "data:b"}
			absent := graphstore.EdgeKey[string]{Tail: live.Tail, Head: "data:c2-only"}
			target := graphstore.EdgeKey[string]{Tail: live.Tail, Head: "data:new"}
			refused := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse adjacent Edge Put")}
			_, deletion := holdPeerFloorOnlyContributionDeleteForTest(t, rt, s, live, absent, refused)
			deleteOrigin, putOrigin := hlc.NodeID(deletion.GetOrigin()), hlc.NodeID{4}
			held := s.provedPeerGraphOwner(deleteOrigin)
			c2Frame, err := encodeRelayRecord(held.walOp, 0)
			if err != nil {
				t.Fatal(err)
			}
			gate := s.lockPublicationGate("test_edge_put_scope", false)
			_, allowed := s.disjointEdgePutOwnersLocked(rt.graph, []graphcache.EdgeItem[string]{
				{Tail: target.Tail, Head: target.Head, Weight: 7},
				{Tail: absent.Tail, Head: absent.Head, Weight: 9},
			})
			gate.Unlock()
			if allowed {
				t.Fatal("a batch touching the C2's own pair must not borrow the disjoint writer")
			}
			original := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: putOrigin[:], Seq: 1, Hlc: newHLC(rt.clock.Now().WallNs, putOrigin),
				Op: &pb.MutationOp{Op: &pb.MutationOp_PutEdge{PutEdge: &pb.PutEdgeRequest{
					Edge: &pb.Edge{Tail: target.Tail, Head: target.Head, Weight: 7},
				}}},
			}
			put := func() error {
				if tc.peer {
					return s.ApplyMutation(ctx, original)
				}
				res, err := s.Public().PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "a", Head: "new", Weight: 7}})
				if err == nil && res.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
					t.Fatalf("local adjacent Put = %v", res)
				}
				return err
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
			origin := putOrigin
			if !tc.peer {
				origin = rt.NodeID()
			}
			previous := requireCommittedOriginSequence(t, s, origin)
			rows, err := diskRows()
			if err != nil {
				t.Fatal(err)
			}
			floorKey := graphstore.FloorKey[string]{Kind: graphstore.ContributionTombstone, Tail: absent.Tail, Head: absent.Head,
				ContribID: graphcache.ContribID(deletion.GetOp().GetDeleteEdgeContribution().GetContribId())}
			check := func(view *graphstore.ReadView, wantPut, wantFloor bool) {
				t.Helper()
				value, found, err := rows.GetSource(view.Snapshot, view.Generation, target, graphstore.SourceID{})
				if err != nil || found != wantPut || found && value.Weight != 7 {
					t.Fatalf("selected replacement = %+v/%t/%v, want %t", value, found, err, wantPut)
				}
				if wantPut {
					if err := rows.CheckIncomingEdge(view.Snapshot, view.Generation, target); err != nil {
						t.Fatal(err)
					}
				} else if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, target); err != nil {
					t.Fatal(err)
				}
				if _, found, err := rows.GetVertex(view.Snapshot, view.Generation, target.Head); err != nil || found != wantPut {
					t.Fatalf("selected implicit endpoint = %t/%v, want %t", found, err, wantPut)
				}
				floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, floorKey)
				if err != nil || found != wantFloor || found && (floor.HLC != hlcFromProto(deletion.GetHlc()) ||
					!floor.Expiration.Equal(deletion.GetTombstoneExpiration().AsTime())) {
					t.Fatalf("selected C2 floor = %+v/%t/%v, want %t", floor, found, err, wantFloor)
				}
				if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, absent); err != nil {
					t.Fatal(err)
				}
			}
			current := func(put, floor bool) {
				t.Helper()
				if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
					check(view, put, floor)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			restore := rejectGraphStageAfterRowsForTest(rt, refused)
			err = put()
			restore()
			after, _ := rt.log.LastSeq()
			if pending := s.pendingMutations[putOrigin][1]; !errors.Is(err, refused) || rt.GraphStore().CommittedRevision() != old.Revision ||
				after != tip || s.pendingLocalMutation != nil || s.provedPeerGraphOwner(deleteOrigin) != held ||
				requireCommittedOriginSequence(t, s, origin) != previous ||
				s.publicationFaultCount != 1 || pending != nil && (pending.applied || pending.walOp != nil || pending.originProof != nil) {
				t.Fatalf("refused Put changed selection or took a repair owner: %v", err)
			}
			if _, found, err := rt.graph.ReadVertex(target.Head); err != nil || found {
				t.Fatalf("refused Put changed the applied endpoint: %t/%v", found, err)
			}
			current(false, false)
			if tc.putFirst {
				if err := put(); err != nil {
					t.Fatal(err)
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
			last, _ := rt.log.LastSeq()
			if s.publicationFaultCount != 0 || last != tip+2 || requireCommittedOriginSequence(t, s, deleteOrigin) != 1 ||
				requireCommittedOriginSequence(t, s, origin) != previous+1 {
				t.Fatal("both Originals must select once and release their owners")
			}
			current(true, true)
			check(old, false, false)
			if err := errors.Join(old.Close(), rt.Close()); err != nil {
				t.Fatal(err)
			}
			rt = openDurableD3SnapshotTestRuntime(t, dir, 1)
			s = rt.Executor()
			current(true, true)
			entries := mustRetainedPayloads(t, rt.log)
			c2, edge := entries[len(entries)-2], entries[len(entries)-1]
			if tc.putFirst {
				edge, c2 = c2, edge
			}
			frame, err := encodeRelayRecord(c2.Op, 0)
			published, ok := graphMutationFromLog(edge.Op)
			if err != nil || !bytes.Equal(frame, c2Frame) || !ok || tc.peer && !proto.Equal(published, original) ||
				requireCommittedOriginSequence(t, s, deleteOrigin) != 1 || requireCommittedOriginSequence(t, s, origin) != previous+1 {
				t.Fatalf("reopen lost the exact Originals or their frontiers: C2=%v, Put=%v", err, published)
			}
		})
	}
}

func TestGraphOnlyAdjacentAppendStagesSelectedBucket(t *testing.T) {
	for _, tc := range []struct {
		name                                string
		c2, peer, originalFirst, expiredNew bool
	}{
		{name: "local before floor-only C2", c2: true},
		{name: "peer after floor-only C2", c2: true, peer: true, originalFirst: true},
		{name: "peer before protected Source", peer: true},
		{name: "local after protected Source", originalFirst: true},
		{name: "local revives endpoint before floor-only C2", c2: true, expiredNew: true},
		{name: "peer revives endpoint before floor-only C2", c2: true, peer: true, expiredNew: true},
		{name: "peer revives endpoint after floor-only C2", c2: true, peer: true, originalFirst: true, expiredNew: true},
	} {
		run := func(t *testing.T) {
			ctx, dir := t.Context(), t.TempDir()
			rt := openDurableD3SnapshotTestRuntime(t, dir, 1)
			s := rt.Executor().WithTombstoneTTL(time.Hour)
			heads := []string{"b"}
			if !tc.expiredNew {
				heads = append(heads, "target")
			}
			for _, head := range heads {
				if _, err := s.Public().PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "a", Head: head, Weight: 2}}); err != nil {
					t.Fatal(err)
				}
			}
			live := graphstore.EdgeKey[string]{Tail: "data:a", Head: "data:b"}
			absent := graphstore.EdgeKey[string]{Tail: live.Tail, Head: "data:absent"}
			target := graphstore.EdgeKey[string]{Tail: live.Tail, Head: "data:target"}
			deadline := time.Unix(0, rt.clock.Now().WallNs).Add(20 * time.Minute)
			if _, err := s.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
				Key: "a", Value: &pb.Vertex_String_{String_: "shared"}, Expiration: timestamppb.New(deadline),
			}}); err != nil {
				t.Fatal(err)
			}
			refused := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse adjacent Append")}
			var prior *pb.Mutation
			if tc.c2 {
				_, prior = holdPeerFloorOnlyContributionDeleteForTest(t, rt, s, live, absent, refused)
			} else {
				prior = holdPeerProtectedAddForTest(t, rt, s, live, true, refused)
			}
			priorOrigin, peer := hlc.NodeID(prior.GetOrigin()), hlc.NodeID{4}
			held := s.provedPeerGraphOwner(priorOrigin)
			if tc.c2 {
				effect, ok := held.walOp.(*graphDeleteEffectEnvelope)
				if !ok || !effect.contributionRows.FloorOnly() {
					t.Fatal("fixture did not hold a floor-only C2")
				}
			}
			priorFrame, err := encodeRelayRecord(held.walOp, 0)
			if err != nil {
				t.Fatal(err)
			}
			id := graphcache.ContribID{7}
			origin := rt.NodeID()
			effective := float32(9)
			sourceExpiry := timestamppb.New(deadline.Add(-time.Minute))
			if tc.expiredNew {
				time.Sleep(time.Until(deadline))
				if _, live, err := rt.graph.ReadVertex(target.Tail); err != nil || live {
					t.Fatalf("setup did not retain an elapsed connected Vertex: %t/%v", live, err)
				}
				effective = 7
				sourceExpiry = timestamppb.New(deadline.Add(time.Minute))
			}
			if tc.peer {
				origin = peer
			}
			request := &pb.AddEdgesRequest{
				Edges: []*pb.Edge{
					{Tail: target.Tail, Head: target.Head, Weight: 7, Expiration: sourceExpiry},
					{Tail: target.Tail, Head: target.Head, Weight: 99, Expiration: sourceExpiry},
				},
				ContribIds: [][]byte{id[:], id[:]},
			}
			logical := proto.Clone(request).(*pb.AddEdgesRequest)
			for _, edge := range logical.GetEdges() {
				edge.Tail, edge.Head = "a", "target"
			}
			original := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: peer[:], Seq: 1, Hlc: newHLC(rt.clock.Now().WallNs, peer),
				Op: &pb.MutationOp{Op: &pb.MutationOp_AddEdges{AddEdges: request}},
			}
			appendSource := func() error {
				if tc.peer {
					return s.ApplyMutation(ctx, original)
				}
				out, err := s.Public().AddEdges(ctx, logical)
				if err == nil && (out.GetWritten() != 2 || !slices.Equal(out.GetEffectiveWeights(), []float32{effective, effective})) {
					t.Fatalf("local staged Append = %v", out)
				}
				return err
			}
			old, err := rt.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = old.Close() }()
			tip, _ := rt.log.LastSeq()
			previous := requireCommittedOriginSequence(t, s, origin)
			resident := rt.graph.ResidentEdgeCount()
			rows, err := diskRows()
			if err != nil {
				t.Fatal(err)
			}
			degree, err := rows.GetTopologyDegree(old.Snapshot, old.Generation, target.Tail)
			if err != nil || degree == (graphstore.TopologyDegree{}) {
				t.Fatalf("initial shared incidence = %+v/%v", degree, err)
			}
			before, present, err := rows.GetVertex(old.Snapshot, old.Generation, target.Tail)
			if err != nil || !present || before.Value.GetString_() != "shared" || !before.Expiration.Equal(deadline) {
				t.Fatalf("missing original shared Vertex: %+v/%t/%v", before, present, err)
			}
			check := func(view *graphstore.ReadView, added, repaired bool) {
				t.Helper()
				source, found, err := rows.GetSource(view.Snapshot, view.Generation, target, graphstore.SourceID{ContribID: id})
				if err != nil || found != added || found && (source.Weight != 7 || source.HLC.NodeID != origin ||
					!source.Expiration.Equal(sourceExpiry.AsTime()) || tc.peer && source.HLC != hlcFromProto(original.GetHlc())) {
					t.Fatalf("selected Append Source = %+v/%t/%v, want %t", source, found, err, added)
				}
				endpoint, found, err := rows.GetVertex(view.Snapshot, view.Generation, target.Tail)
				wantExpiry, wantValue, wantDegree := deadline, before.Value, degree
				if tc.expiredNew && added {
					wantExpiry, wantValue = sourceExpiry.AsTime(), nil
					wantDegree.Out++
				}
				if err != nil || !found || endpoint.HLC != before.HLC || !proto.Equal(endpoint.Value, wantValue) || !endpoint.Expiration.Equal(wantExpiry) {
					t.Fatalf("shared Vertex = %+v/%t/%v, want lifetime %v and value %v", endpoint, found, err, wantExpiry, wantValue)
				}
				if got, err := rows.GetTopologyDegree(view.Snapshot, view.Generation, target.Tail); err != nil || got != wantDegree {
					t.Fatalf("shared incidence = %+v/%v, want %+v", got, err, wantDegree)
				}
				if tc.expiredNew {
					head, found, err := rows.GetVertex(view.Snapshot, view.Generation, target.Head)
					if err != nil || found != added || found && (head.Value != nil || !head.Expiration.Equal(wantExpiry)) {
						t.Fatalf("implicit head = %+v/%t/%v, want %t", head, found, err, added)
					}
					if !added {
						if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, target); err != nil {
							t.Fatal(err)
						}
					} else if err := rows.CheckIncomingEdge(view.Snapshot, view.Generation, target); err != nil {
						t.Fatal(err)
					}
				}
				if tc.c2 {
					floorKey := graphstore.FloorKey[string]{Kind: graphstore.ContributionTombstone, Tail: absent.Tail, Head: absent.Head,
						ContribID: graphcache.ContribID(prior.GetOp().GetDeleteEdgeContribution().GetContribId())}
					floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, floorKey)
					if err != nil || found != repaired || found && (floor.HLC != hlcFromProto(prior.GetHlc()) ||
						!floor.Expiration.Equal(prior.GetTombstoneExpiration().AsTime())) {
						t.Fatalf("selected C2 = %+v/%t/%v, want %t", floor, found, err, repaired)
					}
				} else {
					priorID := graphcache.ContribID(prior.GetOp().GetAddEdge().GetContribId())
					value, found, err := rows.GetSource(view.Snapshot, view.Generation, live, graphstore.SourceID{ContribID: priorID})
					if err != nil || found != repaired || found && (value.Weight != 3 || value.HLC != hlcFromProto(prior.GetHlc())) {
						t.Fatalf("selected prior Source = %+v/%t/%v, want %t", value, found, err, repaired)
					}
				}
			}
			current := func(added, repaired bool) {
				t.Helper()
				if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
					check(view, added, repaired)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				restore := rejectGraphStageAfterRowsForTest(rt, refused)
				err := appendSource()
				restore()
				after, _ := rt.log.LastSeq()
				if !errors.Is(err, refused) || rt.GraphStore().CommittedRevision() != old.Revision ||
					after != tip || s.pendingLocalMutation != nil || s.provedPeerGraphOwner(priorOrigin) != held ||
					requireCommittedOriginSequence(t, s, origin) != previous || rt.graph.ResidentEdgeCount() != resident ||
					s.publicationFaultCount != 1 {
					t.Fatalf("refused adjacent Append changed selection or took a second applied owner: %v", err)
				}
				if tc.peer {
					pending := s.pendingMutations[peer][1]
					if pending == nil || pending.applied || pending.faulted || pending.walOp != nil ||
						pending.originProof != nil || !proto.Equal(pending.mutation, original) {
						t.Fatalf("refusal lost or published the peer's queued delivery: %+v", pending)
					}
				}
				if tc.expiredNew {
					for _, endpoint := range []string{target.Tail, target.Head} {
						if _, present, err := rt.graph.ReadVertex(endpoint); err != nil || present {
							t.Fatalf("refusal left an applied endpoint %s: %t/%v", endpoint, present, err)
						}
					}
				}
				current(false, false)
			}
			if tc.originalFirst {
				if err := s.ApplyMutation(ctx, prior); err != nil {
					t.Fatal(err)
				}
				current(false, true)
			}
			if err := appendSource(); err != nil {
				t.Fatal(err)
			}
			if tc.peer {
				if err := appendSource(); err != nil {
					t.Fatalf("duplicate delivery of selected Append: %v", err)
				}
			}
			if !tc.originalFirst {
				current(true, false)
				if err := s.ApplyMutation(ctx, prior); err != nil {
					t.Fatal(err)
				}
			}
			last, _ := rt.log.LastSeq()
			if s.publicationFaultCount != 0 || s.pendingCount != 0 || s.pendingBytes != 0 ||
				last != tip+2 || rt.graph.ResidentEdgeCount() != 0 {
				t.Fatal("both Originals must publish once and release their owners")
			}
			check(old, false, false)
			current(true, true)
			if err := errors.Join(old.Close(), rt.Close()); err != nil {
				t.Fatal(err)
			}
			rt = openDurableD3SnapshotTestRuntime(t, dir, 1)
			s = rt.Executor()
			current(true, true)
			entries := mustRetainedPayloads(t, rt.log)
			first, second := entries[len(entries)-2].Op, entries[len(entries)-1].Op
			if !tc.originalFirst {
				first, second = second, first
			}
			frame, err := encodeRelayRecord(first, 0)
			effect, ok := second.(*graphAddEffectEnvelope)
			if err != nil || !bytes.Equal(frame, priorFrame) || !ok || !slices.Equal(effect.AcceptedIndexes, []uint32{0}) ||
				!proto.Equal(effect.GraphMutation().GetOp().GetAddEdges(), request) ||
				tc.peer && !proto.Equal(effect.GraphMutation(), original) || requireCommittedOriginSequence(t, s, priorOrigin) != 1 ||
				requireCommittedOriginSequence(t, s, origin) != previous+1 {
				t.Fatalf("reopen lost exact Originals or their frontiers: prior=%v, Add=%v", err, second)
			}
		}
		t.Run(tc.name, func(t *testing.T) {
			if tc.expiredNew {
				synctest.Test(t, run)
			} else {
				run(t)
			}
		})
	}
}

func TestGraphOnlyStalePeerAppendDoesNotTakeRepairOwnership(t *testing.T) {
	for _, tc := range []struct{ originalFirst, implicit bool }{
		{false, false}, {true, false}, {false, true}, {true, true},
	} {
		originalFirst := tc.originalFirst
		t.Run(fmt.Sprintf("original first=%t/implicit=%t", originalFirst, tc.implicit), func(t *testing.T) {
			ctx, dir := t.Context(), t.TempDir()
			rt, s := openNamespacedStoredPrefixRuntime(t, dir)
			var finiteUntil time.Time
			if tc.implicit {
				finiteUntil = time.Now().UTC().Add(time.Hour)
				if _, err := s.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
					Key: "a", Value: &pb.Vertex_String_{String_: "finite endpoint"}, Expiration: timestamppb.New(finiteUntil),
				}}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.Public().PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "a", Head: "b", Weight: 2}}); err != nil {
				t.Fatal(err)
			}
			if tc.implicit {
				if err := rt.Close(); err != nil {
					t.Fatal(err)
				}
				rt, s = openNamespacedStoredPrefixRuntime(t, dir)
			}
			key := graphstore.EdgeKey[string]{Tail: "data:a", Head: "data:b"}
			refused := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse stale peer Add")}
			original := holdPeerProtectedAddForTest(t, rt, s, key, true, refused)
			owner, peer := hlc.NodeID(original.GetOrigin()), hlc.NodeID{3}
			held := s.provedPeerGraphOwner(owner)
			record := pendingEdgeRelayRecord(t, s, owner)
			old, err := rt.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			rows, err := diskRows()
			if err != nil {
				t.Fatal(err)
			}
			header, found, err := rows.GetEdge(old.Snapshot, old.Generation, key)
			if err != nil || !found || header.HLC.WallNs == 0 {
				t.Fatalf("missing certified Reset predecessor: %+v/%t/%v", header, found, err)
			}
			stale := proto.Clone(original).(*pb.Mutation)
			stale.Origin, stale.Hlc = peer[:], newHLC(header.HLC.WallNs-1, peer)
			stale.GetOp().NoEndpointCreation = !tc.implicit
			stale.GetOp().GetAddEdge().Edge.Weight = 99
			_, items := replicatedEdgeAddItems(stale)
			proof, err := rt.graph.TryPendingStoredEdgeAddDuplicate(ctx, items[0], hlcFromProto(stale.Hlc))
			if err != nil || proof == nil || proof.Outcome != (graphcache.EdgeAddOutcome{Effective: 5}) || !proof.Rows.WALOnly() {
				t.Fatalf("same-cut cold duplicate proof = %+v/%v", proof, err)
			}
			tip, _ := rt.log.LastSeq()
			for range 2 {
				restore := rejectGraphStageAfterRowsForTest(rt, refused)
				err := s.ApplyMutation(ctx, stale)
				restore()
				pending := s.pendingMutations[peer][1]
				if last, _ := rt.log.LastSeq(); !errors.Is(err, refused) || last != tip ||
					rt.GraphStore().CommittedRevision() != old.Revision || s.publicationFaultCount != 1 ||
					s.provedPeerGraphOwner(owner) != held || requireCommittedOriginSequence(t, s, peer) != 0 ||
					pending == nil || pending.applied || pending.faulted || pending.walOp != nil || pending.originProof != nil ||
					!proto.Equal(pending.mutation, stale) {
					t.Fatalf("definite refusal promoted the stale duplicate to an applied owner: %v", err)
				}
			}
			id := graphstore.SourceID{ContribID: items[0].ContribID}
			checkSource := func(view *graphstore.ReadView, want bool) {
				t.Helper()
				source, found, err := rows.GetSource(view.Snapshot, view.Generation, key, id)
				if err != nil || found != want || found && !source.Equal(graphstore.Source{HLC: hlcFromProto(original.Hlc), Weight: 3}) {
					t.Fatalf("stale Add changed original Source = %+v/%t/%v, want present %t", source, found, err, want)
				}
				if tc.implicit {
					vertex, present, err := rows.GetVertex(view.Snapshot, view.Generation, key.Tail)
					degree, degreeErr := rows.GetTopologyDegree(view.Snapshot, view.Generation, key.Tail)
					if err != nil || !present || vertex.Value.GetString_() != "finite endpoint" ||
						!vertex.Expiration.Equal(finiteUntil) || degreeErr != nil || degree != (graphstore.TopologyDegree{Out: 1}) {
						t.Fatalf("stale duplicate edited the finite endpoint or degree: %+v/%t/%+v/%v",
							vertex, present, degree, errors.Join(err, degreeErr))
					}
				}
			}
			first, second := stale, original
			originalSeq := tip + 2
			if originalFirst {
				first, second = second, first
				originalSeq--
			}
			if err := s.ApplyMutation(ctx, first); err != nil {
				t.Fatal(err)
			}
			if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				checkSource(view, originalFirst)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := s.ApplyMutation(ctx, second); err != nil {
				t.Fatal(err)
			}
			checkSource(old, false)
			if last, _ := rt.log.LastSeq(); last != tip+2 || s.pendingCount != 0 || s.pendingBytes != 0 ||
				s.publicationFaultCount != 0 || rt.graph.ResidentEdgeCount() != 0 {
				t.Fatal("each delivery should select once and release its custody")
			}
			if err := errors.Join(old.Close(), rt.Close()); err != nil {
				t.Fatal(err)
			}
			rt, s = openNamespacedStoredPrefixRuntime(t, dir)
			if requireCommittedOriginSequence(t, s, owner) != 1 || requireCommittedOriginSequence(t, s, peer) != 1 {
				t.Fatal("reopened cut lost an Origin")
			}
			if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				checkSource(view, true)
				assertSelectedEdgeRelayRecord(t, view.Snapshot, view.Generation, originalSeq, record)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			entries := mustRetainedPayloads(t, rt.log)
			entry := entries[len(entries)-2]
			if originalFirst {
				entry = entries[len(entries)-1]
			}
			effect, ok := entry.Op.(*graphAddEffectEnvelope)
			if !ok || len(effect.AcceptedIndexes) != 0 || !proto.Equal(effect.GraphMutation(), stale) {
				t.Fatal("stale Add did not publish its exact no-row Relay evidence")
			}
		})
	}
}

func TestGraphOnlyDisjointAppendStagesCommittedDuplicate(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		local, mixed, originalFirst bool
	}{
		{name: "local mixed cold buckets", local: true, mixed: true},
		{name: "peer mixed cold buckets, Original first", mixed: true, originalFirst: true},
		{name: "peer duplicate only"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, dir := t.Context(), t.TempDir()
			rt, s := openNamespacedStoredPrefixRuntime(t, dir)
			id, added := graphcache.ContribID{9}, graphcache.ContribID{10}
			if _, err := s.Public().PutEdges(ctx, &pb.PutEdgesRequest{Edges: []*pb.Edge{
				{Tail: "older", Head: "older", Weight: 2},
				{Tail: "target", Head: "target", Weight: 2},
			}}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Public().AddEdge(ctx, &pb.AddEdgeRequest{
				Edge: &pb.Edge{Tail: "duplicate", Head: "duplicate", Weight: 5}, ContribId: id[:],
			}); err != nil {
				t.Fatal(err)
			}
			if err := rt.Close(); err != nil {
				t.Fatal(err)
			}
			rt, s = openNamespacedStoredPrefixRuntime(t, dir)
			pair := func(key string) graphstore.EdgeKey[string] {
				return graphstore.EdgeKey[string]{Tail: "data:" + key, Head: "data:" + key}
			}
			refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse disjoint Add")}
			original := holdPeerProtectedAddForTest(t, rt, s, pair("older"), true, refusal)
			owner, peer := hlc.NodeID(original.GetOrigin()), hlc.NodeID{3}
			held := s.provedPeerGraphOwner(owner)
			originalRecord := pendingEdgeRelayRecord(t, s, owner)
			resident := rt.graph.ResidentEdgeCount()
			physical := &pb.AddEdgesRequest{
				Edges: []*pb.Edge{{Tail: "data:duplicate", Head: "data:duplicate", Weight: 99}}, ContribIds: [][]byte{id[:]},
			}
			var accepted []uint32
			if tc.mixed {
				physical.Edges = append(physical.Edges, &pb.Edge{Tail: "data:target", Head: "data:target", Weight: 7})
				physical.ContribIds = append(physical.ContribIds, added[:])
				accepted = []uint32{1}
			}
			request := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: peer[:], Seq: 1, Hlc: newHLC(rt.clock.Now().WallNs, peer),
				Op: &pb.MutationOp{Op: &pb.MutationOp_AddEdges{AddEdges: proto.CloneOf(physical)}}}
			logical := proto.CloneOf(physical)
			for _, edge := range logical.GetEdges() {
				edge.Tail, edge.Head = strings.TrimPrefix(edge.Tail, "data:"), strings.TrimPrefix(edge.Head, "data:")
			}
			origin := peer
			if tc.local {
				origin = rt.NodeID()
			}
			apply := func() error {
				if !tc.local {
					return s.ApplyMutation(ctx, proto.CloneOf(request))
				}
				reply, err := s.Public().AddEdges(ctx, logical)
				if err == nil && (reply.GetWritten() != 2 || !slices.Equal(reply.GetEffectiveWeights(), []float32{5, 9})) {
					t.Fatalf("local Add lost its duplicate or accepted outcome: %v", reply)
				}
				return err
			}
			old, err := rt.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = old.Close() }()
			tip, _ := rt.log.LastSeq()
			before := requireCommittedOriginSequence(t, s, origin)
			readViews := rt.GraphStore().StorageObservation().GraphReadViews
			for range 2 {
				restore := rejectGraphStageAfterRowsForTest(rt, refusal)
				err := apply()
				restore()
				if last, _ := rt.log.LastSeq(); !errors.Is(err, refusal) || last != tip ||
					rt.GraphStore().CommittedRevision() != old.Revision || s.provedPeerGraphOwner(owner) != held ||
					s.publicationFaultCount != 1 || s.pendingLocalMutation != nil || rt.graph.ResidentEdgeCount() != resident ||
					rt.GraphStore().StorageObservation().GraphReadViews != readViews ||
					requireCommittedOriginSequence(t, s, origin) != before {
					t.Fatalf("refused disjoint Add changed the cut or acquired applied custody: %v (faults=%d)", err, s.publicationFaultCount)
				}
				if !tc.local {
					pending := s.pendingMutations[peer][1]
					if pending == nil || pending.applied || pending.faulted || pending.walOp != nil ||
						pending.originProof != nil || !proto.Equal(pending.mutation, request) {
						t.Fatalf("refusal lost or applied the immutable sender delivery: %+v", pending)
					}
				}
			}
			originalSeq, requestSeq := tip+2, tip+1
			if tc.originalFirst {
				originalSeq, requestSeq = requestSeq, originalSeq
				if err := s.ApplyMutation(ctx, original); err != nil {
					t.Fatal(err)
				}
			}
			if err := apply(); err != nil {
				t.Fatal(err)
			}
			if !tc.local {
				if err := apply(); err != nil {
					t.Fatalf("redelivery of selected Add: %v", err)
				}
			}
			if !tc.originalFirst {
				if s.provedPeerGraphOwner(owner) != held || requireCommittedOriginSequence(t, s, owner) != 0 {
					t.Fatal("disjoint Add selected another Original")
				}
				if err := s.ApplyMutation(ctx, original); err != nil {
					t.Fatal(err)
				}
			}
			if last, _ := rt.log.LastSeq(); last != tip+2 || s.publicationFaultCount != 0 || s.pendingCount != 0 || s.pendingBytes != 0 {
				t.Fatal("each Original must select exactly once")
			}
			rows, err := diskRows()
			if err != nil {
				t.Fatal(err)
			}
			duplicate, present, err := rows.GetSource(old.Snapshot, old.Generation, pair("duplicate"), graphstore.SourceID{ContribID: id})
			if err != nil || !present || duplicate.Weight != 5 {
				t.Fatalf("old pin lost its committed duplicate Source: %+v/%t/%v", duplicate, present, err)
			}
			duplicateHeader, present, err := rows.GetEdge(old.Snapshot, old.Generation, pair("duplicate"))
			if err != nil || !present {
				t.Fatalf("old pin lost its duplicate Edge header: %t/%v", present, err)
			}
			if _, present, err := rows.GetSource(old.Snapshot, old.Generation, pair("target"), graphstore.SourceID{ContribID: added}); err != nil || present {
				t.Fatalf("old pin acquired the accepted Source: %t/%v", present, err)
			}
			if err := errors.Join(old.Close(), rt.Close()); err != nil {
				t.Fatal(err)
			}
			rt, s = openNamespacedStoredPrefixRuntime(t, dir)
			entries := mustRetainedPayloads(t, rt.log)
			if len(entries) < 2 {
				t.Fatalf("reopened relay has only %d entries", len(entries))
			}
			published := entries[len(entries)-2]
			if tc.originalFirst {
				published = entries[len(entries)-1]
			}
			effect, ok := published.Op.(*graphAddEffectEnvelope)
			if !ok || published.Seq != requestSeq || !slices.Equal(effect.AcceptedIndexes, accepted) ||
				!proto.Equal(effect.GraphMutation().GetOp().GetAddEdges(), physical) || !tc.local && !proto.Equal(effect.GraphMutation(), request) ||
				requireCommittedOriginSequence(t, s, origin) != before+1 || requireCommittedOriginSequence(t, s, owner) != 1 {
				t.Fatalf("reopened cut lost the exact Add outcomes or Origin: %+v", published)
			}
			if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				assertSelectedEdgeRelayRecord(t, view.Snapshot, view.Generation, originalSeq, originalRecord)
				header, present, err := rows.GetEdge(view.Snapshot, view.Generation, pair("duplicate"))
				if err != nil || !present || header != duplicateHeader {
					t.Fatalf("duplicate changed its Edge header: %+v/%t/%v", header, present, err)
				}
				row, present, err := rows.GetSource(view.Snapshot, view.Generation, pair("duplicate"), graphstore.SourceID{ContribID: id})
				if err != nil || !present || !row.Equal(duplicate) {
					t.Fatalf("duplicate changed its committed Source: %+v/%t/%v", row, present, err)
				}
				row, present, err = rows.GetSource(view.Snapshot, view.Generation, pair("target"), graphstore.SourceID{ContribID: added})
				if err != nil || present != tc.mixed || present && (row.Weight != 7 || row.HLC != hlcFromProto(effect.GraphMutation().GetHlc())) {
					t.Fatalf("accepted Source differs after reopen: %+v/%t/%v", row, present, err)
				}
				return view.Rows().VerifyGraphMetadata(ctx)
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestGraphOnlyPutWithPendingWALAfterProtectedFiniteEndpointRepair(t *testing.T) {
	for _, tc := range []struct {
		name                                                                 string
		peerPut, protected, repairOwnerFirst, changedPayload, sharedEndpoint bool
		expired, newHeader, reply, zeroDegree, terminal, driftedHeader       bool
	}{
		{name: "local Put retries first"},
		{name: "peer Put retries first", peerPut: true},
		{name: "unrelated Add repairs before peer Put retries", peerPut: true, repairOwnerFirst: true},
		{name: "refused Put retries against changed selected payload", peerPut: true, changedPayload: true},
		{name: "protected peer Put retries first", peerPut: true, protected: true},
		{name: "unrelated Add repairs before protected peer Put retries", peerPut: true, protected: true, repairOwnerFirst: true},
		{name: "shared endpoint protected Put repairs first", peerPut: true, protected: true, sharedEndpoint: true},
		{name: "shared endpoint Add repairs first", peerPut: true, protected: true, sharedEndpoint: true, repairOwnerFirst: true},
		{name: "shared endpoint ordinary peer Put repairs first", peerPut: true, sharedEndpoint: true},
		{name: "shared endpoint Add repairs before ordinary Put", peerPut: true, sharedEndpoint: true, repairOwnerFirst: true},
		{name: "ordinary peer expiry revival repairs first", peerPut: true, sharedEndpoint: true, expired: true},
		{name: "ordinary peer expiry revival repairs second", peerPut: true, sharedEndpoint: true, expired: true, repairOwnerFirst: true},
		{name: "ordinary local shared endpoint Put repairs first", sharedEndpoint: true},
		{name: "ordinary local shared endpoint Put repairs second", sharedEndpoint: true, repairOwnerFirst: true},
		{name: "ordinary local shared endpoint expiry revival repairs first", sharedEndpoint: true, expired: true},
		{name: "ordinary local shared endpoint expiry revival repairs second", sharedEndpoint: true, expired: true, repairOwnerFirst: true},
		{name: "ordinary local shared endpoint reply", sharedEndpoint: true, reply: true},
		{name: "ordinary peer Put before pending new header", peerPut: true, sharedEndpoint: true, newHeader: true},
		{name: "pending new header before ordinary peer Put", peerPut: true, sharedEndpoint: true, newHeader: true, repairOwnerFirst: true},
		{name: "protected peer Put before pending new header", peerPut: true, protected: true, sharedEndpoint: true, newHeader: true},
		{name: "pending new header before protected peer Put", peerPut: true, protected: true, sharedEndpoint: true, newHeader: true, repairOwnerFirst: true},
		{name: "protected terminal Put before pending new header", peerPut: true, protected: true, sharedEndpoint: true, newHeader: true, terminal: true},
		{name: "pending new header before protected terminal Put", peerPut: true, protected: true, sharedEndpoint: true, newHeader: true, terminal: true, repairOwnerFirst: true},
		{name: "ordinary local Put before pending new header", sharedEndpoint: true, newHeader: true},
		{name: "pending new header before ordinary local Put", sharedEndpoint: true, newHeader: true, repairOwnerFirst: true},
		{name: "ordinary peer revival before pending new header", peerPut: true, sharedEndpoint: true, newHeader: true, expired: true},
		{name: "refused Put retries against changed payload with pending new header", peerPut: true, sharedEndpoint: true, newHeader: true, changedPayload: true},
		{name: "ordinary local revival before pending new header", sharedEndpoint: true, newHeader: true, expired: true},
		{name: "pending new header before ordinary local revival", sharedEndpoint: true, newHeader: true, repairOwnerFirst: true, expired: true},
		{name: "ordinary Put from zero physical degree", sharedEndpoint: true, newHeader: true, zeroDegree: true},
		{name: "ordinary revival from zero physical degree", sharedEndpoint: true, newHeader: true, zeroDegree: true, expired: true},
		{name: "pending new header repairs first from zero physical degree", peerPut: true, sharedEndpoint: true, newHeader: true, zeroDegree: true, repairOwnerFirst: true, expired: true},
		{name: "ordinary Put refuses a drifted borrowed header", sharedEndpoint: true, newHeader: true, zeroDegree: true, driftedHeader: true},
	} {
		run := func(t *testing.T) {
			ctx := t.Context()
			runtime := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 2)
			executor := runtime.Executor().WithTombstoneTTL(time.Hour)
			public := executor.Public()
			vertex := &pb.Vertex{Key: "finite", Value: &pb.Vertex_String_{String_: "exact original"}, Expiration: timestamppb.New(time.Now().Add(time.Minute))}
			var incident graphstore.EdgeKey[string]
			var incidentID graphstore.SourceID
			var incidentStamp hlc.Timestamp
			var owner *pb.Mutation
			origin, putOrigin := hlc.NodeID{0xb1}, hlc.NodeID{0xb2}
			queued, queuedID := graphstore.EdgeKey[string]{Tail: "data:queued", Head: "data:queued"}, graphcache.ContribID{0xb3}
			queuedWeight, queuedEffective := float32(2), float32(3)
			if tc.zeroDegree {
				owner = holdProtectedAddConnectingFiniteTestVertex(t, runtime, executor, vertex)
				add := owner.GetOp().GetAddEdge()
				incident = graphstore.EdgeKey[string]{Tail: add.GetEdge().GetTail(), Head: add.GetEdge().GetHead()}
				queued, queuedID, queuedWeight = incident, graphcache.ContribID(add.GetContribId()), add.GetEdge().GetWeight()
				origin = hlcFromProto(owner.GetHlc()).NodeID
			} else {
				incident, incidentID, incidentStamp = repairProtectedAddsConnectingFiniteTestVertex(t, runtime, executor, vertex)
				if tc.sharedEndpoint {
					queued, queuedEffective = incident, 5
					if tc.newHeader {
						queued.Head, queuedEffective = "data:new-pending-head", 2
					}
				} else if _, err := public.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "queued", Head: "queued", Weight: 1}}); err != nil {
					t.Fatal(err)
				}
			}
			put := graphstore.EdgeKey[string]{Tail: incident.Tail, Head: "data:fresh"}
			if tc.terminal {
				put = incident
			}
			stamp := runtime.clock.Now().WallNs + 1
			refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject original publication")}
			if owner == nil {
				owner = &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: origin[:], Seq: 1, Hlc: newHLC(stamp, origin),
					Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
						Edge: &pb.Edge{Tail: queued.Tail, Head: queued.Head, Weight: queuedWeight}, ContribId: queuedID[:],
					}}},
				}
				restore := rejectStoredAddStage(t, runtime, []graphcache.EdgeAddOutcome{{Accepted: true, Effective: queuedEffective}}, refusal)
				err := retainPeerGraphOriginalForTest(t, executor, owner)
				restore()
				if !errors.Is(err, refusal) {
					t.Fatalf("reject protected Add publication = %v", err)
				}
			}
			originalAdd := executor.provedPeerGraphOwner(origin)
			if originalAdd == nil || requireCommittedOriginSequence(t, executor, origin) != 0 {
				t.Fatal("protected Add did not retain its original WAL owner")
			}
			if tc.sharedEndpoint {
				func() {
					executor.replicationCutMu.Lock()
					defer executor.replicationCutMu.Unlock()
					endpoints := map[string]struct{}{put.Tail: {}, put.Head: {}}
					candidate := []graphcache.EdgeItem[string]{{Tail: put.Tail, Head: put.Head, NoEndpointCreation: tc.protected}}
					borrowed, admitted := executor.stageEdgeWriteSharedEndpointOwnersLocked(candidate, endpoints)
					if executor.canStageDisjointEdgeEndpointsLocked(endpoints) || !admitted || (len(borrowed) != 0) != (tc.newHeader && !tc.protected) {
						t.Fatal("shared endpoint scope did not match the original Add's physical incidence")
					}
					if _, admitted := executor.stageEdgeWriteSharedEndpointOwnersLocked([]graphcache.EdgeItem[string]{{
						Tail: queued.Tail, Head: queued.Head, NoEndpointCreation: tc.protected,
					}}, map[string]struct{}{queued.Tail: {}, queued.Head: {}}); admitted {
						t.Fatal("shared endpoint proof admitted the Edge and Sources of the pending Add")
					}
					tracked := executor.pendingGraphOwners[origin]
					delete(executor.pendingGraphOwners, origin)
					_, admitted = executor.stageEdgeWriteSharedEndpointOwnersLocked(candidate, endpoints)
					executor.pendingGraphOwners[origin] = tracked
					if admitted {
						t.Fatal("applied owner without tracked WAL evidence qualified the shared proof")
					}
				}()
			}
			rows, err := diskRows()
			if err != nil {
				t.Fatal(err)
			}
			prior, err := runtime.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = prior.Close() })
			before, present, err := rows.GetVertex(prior.Snapshot, prior.Generation, incident.Tail)
			if err != nil || !present {
				t.Fatalf("prior Vertex = %+v/%t/%v", before, present, err)
			}
			if tc.newHeader {
				if _, present, err := rows.GetEdge(prior.Snapshot, prior.Generation, queued); err != nil || present {
					t.Fatalf("held Add already owns a selected header = %t/%v", present, err)
				}
				degree, err := rows.GetTopologyDegree(prior.Snapshot, prior.Generation, put.Tail)
				if err != nil || (degree == (graphstore.TopologyDegree{})) != tc.zeroDegree {
					t.Fatalf("prior physical degree = %+v/%v", degree, err)
				}
			}
			if tc.expired {
				time.Sleep(time.Minute)
			}
			write := &pb.Edge{Tail: vertex.Key, Head: strings.TrimPrefix(put.Head, keyspace.DataPrefix), Weight: 7, Expiration: timestamppb.New(time.Now().Add(10 * time.Minute))}
			if tc.terminal {
				write.Expiration = timestamppb.New(time.Now().Add(-time.Minute))
			}
			local := executor.LocalSeq(runtime.NodeID())
			if tc.driftedHeader {
				other := hlc.Timestamp{WallNs: stamp + 1, NodeID: putOrigin}
				if err := runtime.GraphStore().UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
					return errors.Join(rows.PutEdge(w, gen, queued, graphstore.Edge{HLC: other}),
						rows.ReplaceSource(w, gen, queued, graphstore.SourceID{}, nil, &graphstore.Source{HLC: other, Weight: 1}))
				}); err != nil {
					t.Fatal(err)
				}
				revision := runtime.GraphStore().CommittedRevision()
				tip, _ := runtime.log.LastSeq()
				got, err := public.PutEdge(ctx, &pb.PutEdgeRequest{Edge: write})
				if got != nil || !errors.Is(err, graphstore.ErrInvalidRow) ||
					!strings.Contains(err.Error(), "selected shared Edge header differs from its Add owner") {
					t.Fatalf("ordinary Put did not check the borrowed header: %v/%v", got, err)
				}
				if last, _ := runtime.log.LastSeq(); last != tip || runtime.GraphStore().CommittedRevision() != revision ||
					executor.LocalSeq(runtime.NodeID()) != local || executor.pendingLocalMutation != nil ||
					executor.provedPeerGraphOwner(origin) != originalAdd || !errors.Is(runtime.graph.StorageError(), graphstore.ErrInvalidRow) {
					t.Fatal("borrowed header mismatch published or changed an Original")
				}
				return
			}
			if !tc.peerPut && tc.sharedEndpoint {
				limits := executor.capacityLimits()
				_, edges := runtime.graph.CapacityFootprint()
				executor.WithCapacityLimits(CapacityLimits{MaxEdges: edges})
				_, err := public.PutEdge(ctx, &pb.PutEdgeRequest{Edge: write})
				executor.WithCapacityLimits(limits)
				if connect.CodeOf(err) != connect.CodeResourceExhausted || executor.LocalSeq(runtime.NodeID()) != local ||
					runtime.GraphStore().CommittedRevision() != prior.Revision || executor.pendingLocalMutation != nil {
					t.Fatalf("local Edge capacity did not refuse before assigning an owner: %v", err)
				}
			}
			if tc.reply {
				got, err := public.PutEdge(ctx, &pb.PutEdgeRequest{Edge: write})
				if err != nil || got.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE || executor.LocalSeq(runtime.NodeID()) != local+1 ||
					requireCommittedOriginSequence(t, executor, origin) != 0 {
					t.Fatalf("ordinary local shared-endpoint Put = %v/%v", got, err)
				}
				if err := executor.ApplyMutation(ctx, owner); err != nil || requireCommittedOriginSequence(t, executor, origin) != 1 {
					t.Fatalf("repair held Add after successful Put = %v", err)
				}
				edge, err := public.GetEdge(ctx, &pb.GetEdgeRequest{Tail: write.Tail, Head: write.Head})
				if err != nil || !proto.Equal(edge.GetEdge(), write) {
					t.Fatalf("selected ordinary Edge = %v/%v", edge, err)
				}
				return
			}
			peer := proto.CloneOf(write)
			peer.Tail, peer.Head = put.Tail, put.Head
			mutation := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: putOrigin[:], Seq: 1, Hlc: newHLC(stamp+1, putOrigin),
				Op: &pb.MutationOp{NoEndpointCreation: tc.protected, Op: &pb.MutationOp_PutEdge{PutEdge: &pb.PutEdgeRequest{Edge: peer}}},
			}
			apply := func() error {
				if tc.peerPut {
					return executor.ApplyMutation(ctx, mutation)
				}
				out, err := public.PutEdge(ctx, &pb.PutEdgeRequest{Edge: write})
				if err == nil && out.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE || err != nil && out != nil {
					t.Fatalf("local Put did not return a single definitive outcome: %v/%v", out, err)
				}
				return err
			}
			resident := runtime.graph.ResidentEdgeCount()
			readViews := runtime.GraphStore().StorageObservation().GraphReadViews
			tip, _ := runtime.log.LastSeq()
			stage := runtime.tarp.stage
			runtime.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
				keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
			) error {
				_, staged := writer.(*graphcache.EdgeResetTransaction[string, *pb.Vertex])
				if !staged || keys.SkipImplicitVertices != tc.protected ||
					!slices.Equal(keys.Edges, []graphcache.EdgeKey[string]{graphcache.EdgeKey[string](put)}) {
					t.Fatalf("unexpected Put writer = %T/%v", writer, keys.Edges)
				}
				if err := stage(ctx, gen, snap, batch, keys, writer); err != nil {
					return err
				}
				return refusal
			}
			err = apply()
			runtime.tarp.stage = stage
			if !errors.Is(err, refusal) || runtime.GraphStore().CommittedRevision() != prior.Revision || executor.publicationFaultCount != 1 {
				t.Fatalf("refused Put changed the selected cut or fault custody: %v", err)
			}
			if last, _ := runtime.log.LastSeq(); last != tip || executor.provedPeerGraphOwner(origin) != originalAdd ||
				runtime.graph.ResidentEdgeCount() != resident || runtime.GraphStore().StorageObservation().GraphReadViews != readViews {
				t.Fatal("refusal changed the prior Original, relay tip, projection or read pins")
			}
			if executor.pendingLocalMutation != nil || executor.provedPeerGraphOwner(putOrigin) != nil ||
				requireCommittedOriginSequence(t, executor, origin) != 0 {
				t.Fatal("refused Put has the wrong applied-owner evidence")
			}
			if tc.peerPut {
				pending := executor.pendingMutations[putOrigin][1]
				if pending == nil || pending.applied || pending.faulted || pending.walOp != nil ||
					pending.originProof != nil || !proto.Equal(pending.mutation, mutation) {
					t.Fatalf("refused staged Put changed its queued peer delivery: %+v", pending)
				}
			}
			wantValue := before.Value
			if tc.changedPayload {
				value := proto.CloneOf(before.Value)
				value.Value = &pb.Vertex_String_{String_: "different physical payload at the same HLC and TTL"}
				if err := runtime.GraphStore().UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
					return rows.PutVertex(w, gen, incident.Tail, graphstore.Vertex[*pb.Vertex]{Value: value, HLC: before.HLC, Expiration: before.Expiration})
				}); err != nil {
					t.Fatal(err)
				}
				wantValue = value
			}
			acceptedStamp := hlcFromProto(mutation.GetHlc())
			retryPut := func() {
				t.Helper()
				if tc.peerPut {
					if err := apply(); err != nil || requireCommittedOriginSequence(t, executor, putOrigin) != 1 {
						t.Fatalf("retry peer Put = %v", err)
					}
					return
				}
				if err := apply(); err != nil || executor.LocalSeq(runtime.NodeID()) != local+1 || executor.pendingLocalMutation != nil {
					t.Fatalf("retry local Put = %v", err)
				}
				entries := mustRetainedPayloads(t, runtime.log)
				effect, ok := entries[len(entries)-1].Op.(*graphPutEffectEnvelope)
				if !ok || effect.GraphMutation().GetSeq() != local+1 {
					t.Fatal("retry did not publish its own local Put")
				}
				acceptedStamp = hlcFromProto(effect.GraphMutation().GetHlc())
			}
			repairAdd := func() {
				t.Helper()
				if err := executor.ApplyMutation(ctx, owner); err != nil || requireCommittedOriginSequence(t, executor, origin) != 1 {
					t.Fatalf("repair unrelated Add = %v", err)
				}
			}
			if tc.repairOwnerFirst {
				repairAdd()
				if tc.peerPut {
					if requireCommittedOriginSequence(t, executor, putOrigin) != 0 {
						t.Fatal("repairing the Add advanced the retained peer Put")
					}
				} else if executor.LocalSeq(runtime.NodeID()) != local || executor.pendingLocalMutation != nil {
					t.Fatal("repairing the Add published a local Put")
				}
				retryPut()
			} else {
				retryPut()
				if requireCommittedOriginSequence(t, executor, origin) != 0 {
					t.Fatal("retrying the Put advanced the earlier Add")
				}
				if tc.newHeader {
					if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
						return rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, queued)
					}); err != nil {
						t.Fatalf("retrying the Put selected the borrowed Edge: %v", err)
					}
				}
				repairAdd()
			}
			if executor.publicationFaultCount != 0 {
				t.Fatal("the selected Add kept repair custody")
			}
			if _, found, err := rows.GetSource(prior.Snapshot, prior.Generation, put, graphstore.SourceID{}); err != nil || found {
				t.Fatalf("old pin acquired the protected Put Source = %t/%v", found, err)
			}
			if _, found, err := rows.GetSource(prior.Snapshot, prior.Generation, queued, graphstore.SourceID{ContribID: queuedID}); err != nil || found {
				t.Fatalf("old pin acquired the original Add Source = %t/%v", found, err)
			}
			if tc.terminal {
				if source, found, err := rows.GetSource(prior.Snapshot, prior.Generation, incident, incidentID); err != nil || !found || !source.Equal(graphstore.Source{HLC: incidentStamp, Weight: 3}) {
					t.Fatalf("old pin lost the Source retired by the terminal Put = %+v/%t/%v", source, found, err)
				}
			}
			if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				got, present, err := rows.GetVertex(view.Snapshot, view.Generation, incident.Tail)
				wantExpiry := before.Expiration
				if tc.expired {
					wantValue, wantExpiry = nil, write.Expiration.AsTime()
				}
				if err != nil || !present || got.HLC != before.HLC || !got.Expiration.Equal(wantExpiry) || !proto.Equal(got.Value, wantValue) {
					t.Fatalf("independent finite Vertex = %+v/%t/%v", got, present, err)
				}
				if _, present, err := rows.GetVertex(view.Snapshot, view.Generation, put.Head); err != nil || present != (!tc.protected || tc.terminal) {
					t.Fatalf("target Vertex presence = %t/%v, protected %t, terminal %t", present, err, tc.protected, tc.terminal)
				}
				type sourceCheck struct {
					key  graphstore.EdgeKey[string]
					id   graphstore.SourceID
					want graphstore.Source
				}
				checks := []sourceCheck{
					{queued, graphstore.SourceID{ContribID: queuedID}, graphstore.Source{HLC: hlcFromProto(owner.Hlc), Weight: queuedWeight}},
				}
				if tc.terminal {
					if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, put); err != nil {
						t.Fatal(err)
					}
					floors, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), put)
					if err != nil || floors.Barrier != acceptedStamp || floors.Tombstone != (graphstore.Floor{}) {
						t.Fatalf("terminal Put lost its D3 or installed D4: %+v/%v", floors, err)
					}
				} else {
					checks = append(checks, sourceCheck{put, graphstore.SourceID{}, graphstore.Source{HLC: acceptedStamp, Weight: 7, Expiration: write.Expiration.AsTime()}})
				}
				if !tc.zeroDegree && !tc.terminal {
					checks = append(checks, sourceCheck{incident, incidentID, graphstore.Source{HLC: incidentStamp, Weight: 3}})
				}
				for _, check := range checks {
					got, present, err := rows.GetSource(view.Snapshot, view.Generation, check.key, check.id)
					if err != nil || !present || !got.Equal(check.want) {
						t.Fatalf("Source %v/%v = %+v/%t/%v, want %+v", check.key, check.id, got, present, err, check.want)
					}
				}
				return view.Rows().VerifyGraphMetadata(ctx)
			}); err != nil {
				t.Fatal(err)
			}
		}
		t.Run(tc.name, func(t *testing.T) {
			if tc.expired {
				synctest.Test(t, run)
			} else {
				run(t)
			}
		})
	}
}

func TestGraphOnlyDisjointImplicitAddStagesNewEndpointsOverPendingWAL(t *testing.T) {
	t.Run("local", func(t *testing.T) { testDisjointImplicitAddStagesNewEndpoints(t, true) })
	t.Run("peer", func(t *testing.T) { testDisjointImplicitAddStagesNewEndpoints(t, false) })
}

func testDisjointImplicitAddStagesNewEndpoints(t *testing.T, local bool) {
	t.Helper()
	ctx, dir := t.Context(), t.TempDir()
	runtime := openDurableD3SnapshotTestRuntime(t, dir, 2)
	executor := runtime.Executor()
	if _, err := executor.Public().PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "base-tail", Head: "base-head", Weight: 1}}); err != nil {
		t.Fatal(err)
	}
	if !runtime.graph.UsesSettledUnprojectedEdgeHeaders() {
		t.Fatal("test requires selected Edge topology")
	}
	base := graphstore.EdgeKey[string]{Tail: "data:base-tail", Head: "data:base-head"}
	fresh := graphstore.EdgeKey[string]{Tail: "data:new-tail", Head: "data:new-head"}
	owner, next := hlc.NodeID{0xe0}, hlc.NodeID{0xe1}
	baseID, firstID, secondID := graphcache.ContribID{0x80}, graphcache.ContribID{0x81}, graphcache.ContribID{0x82}
	wall := runtime.clock.Now().WallNs
	baseMutation := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: owner[:], Seq: 1, Hlc: newHLC(wall, owner),
		Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
			Edge: &pb.Edge{Tail: base.Tail, Head: base.Head, Weight: 2}, ContribId: baseID[:],
		}}}}
	refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject Add publication")}
	restore := rejectStoredAddStage(t, runtime, []graphcache.EdgeAddOutcome{{Accepted: true, Effective: 3}}, refusal)
	err := retainPeerGraphOriginalForTest(t, executor, baseMutation)
	restore()
	held := executor.provedPeerGraphOwner(owner)
	if !errors.Is(err, refusal) || held == nil {
		t.Fatalf("original Add has no repair custody: %v", err)
	}
	old, err := runtime.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	request := &pb.AddEdgesRequest{ContribIds: [][]byte{firstID[:], firstID[:], secondID[:]}}
	for _, weight := range []float32{2, 99, 3} {
		request.Edges = append(request.Edges, &pb.Edge{Tail: fresh.Tail, Head: fresh.Head, Weight: weight})
	}
	newMutation := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: next[:], Seq: 1, Hlc: newHLC(wall+1, next),
		Op: &pb.MutationOp{Op: &pb.MutationOp_AddEdges{AddEdges: request}}}
	logical := proto.CloneOf(request)
	for _, edge := range logical.GetEdges() {
		edge.Tail, edge.Head = "new-tail", "new-head"
	}
	origin := next
	if local {
		origin = runtime.NodeID()
	}
	apply := func() error {
		if !local {
			return executor.ApplyMutation(ctx, newMutation)
		}
		reply, err := executor.Public().AddEdges(ctx, logical)
		if err == nil && (reply.GetWritten() != 3 || !slices.Equal(reply.GetEffectiveWeights(), []float32{2, 2, 5})) {
			t.Fatalf("local Add returned the wrong ordered outcomes: %v", reply)
		}
		return err
	}
	beforeTip, _ := runtime.log.LastSeq()
	beforeOrigin := requireCommittedOriginSequence(t, executor, origin)
	resident := runtime.graph.ResidentEdgeCount()
	readViews := runtime.GraphStore().StorageObservation().GraphReadViews
	restore = rejectStoredAddStage(t, runtime, []graphcache.EdgeAddOutcome{{Accepted: true, Effective: 2}, {Effective: 2},
		{Accepted: true, Effective: 5}}, refusal)
	err = apply()
	restore()
	if !errors.Is(err, refusal) || runtime.GraphStore().CommittedRevision() != old.Revision || executor.publicationFaultCount != 1 ||
		executor.pendingLocalMutation != nil || executor.provedPeerGraphOwner(owner) != held ||
		requireCommittedOriginSequence(t, executor, origin) != beforeOrigin || runtime.graph.ResidentEdgeCount() != resident ||
		runtime.GraphStore().StorageObservation().GraphReadViews != readViews {
		t.Fatalf("disjoint stage refusal changed its cut or owners: %v, faults = %d", err, executor.publicationFaultCount)
	}
	if !local {
		pending := executor.pendingMutations[next][1]
		if pending == nil || pending.applied || pending.faulted || pending.walOp != nil ||
			pending.originProof != nil || !proto.Equal(pending.mutation, newMutation) {
			t.Fatalf("disjoint refusal changed the unapplied sender Original: %+v", pending)
		}
	}
	for _, key := range [...]string{fresh.Tail, fresh.Head} {
		if _, present, err := runtime.graph.ReadVertex(key); err != nil || present {
			t.Fatalf("disjoint refusal retained an implicit endpoint %s: %t/%v", key, present, err)
		}
	}
	if tip, _ := runtime.log.LastSeq(); tip != beforeTip {
		t.Fatal("disjoint refusal advanced the Relay")
	}
	if err := apply(); err != nil || requireCommittedOriginSequence(t, executor, origin) != beforeOrigin+1 ||
		requireCommittedOriginSequence(t, executor, owner) != 0 || executor.provedPeerGraphOwner(owner) != held {
		t.Fatalf("disjoint retry advanced the wrong cut: %v", err)
	}
	if !local {
		if err := apply(); err != nil {
			t.Fatalf("duplicate delivery of the selected Add: %v", err)
		}
	}
	entries := mustRetainedPayloads(t, runtime.log)
	last := entries[len(entries)-1]
	effect, ok := last.Op.(*graphAddEffectEnvelope)
	if !ok || last.Seq != beforeTip+1 || !slices.Equal(effect.AcceptedIndexes, []uint32{0, 2}) ||
		!proto.Equal(effect.GraphMutation().GetOp().GetAddEdges(), request) ||
		!local && !proto.Equal(effect.GraphMutation(), newMutation) {
		t.Fatalf("disjoint retry did not select the exact slots once: %+v", last)
	}
	original, err := encodeReceiptWALUnion(effect)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	if err := rows.VerifyNoEdgeRows(ctx, old.Snapshot, old.Generation, fresh); err != nil {
		t.Fatalf("old cut acquired the disjoint Edge: %v", err)
	}
	if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		assertSelectedEdgeRelayRecord(t, view.Snapshot, view.Generation, beforeTip+1, original)
		for _, key := range []string{fresh.Tail, fresh.Head} {
			row, found, err := rows.GetVertex(view.Snapshot, view.Generation, key)
			if err != nil || !found || row.HLC != (hlc.Timestamp{}) || row.Value != nil || !row.Expiration.IsZero() {
				t.Fatalf("new implicit Vertex %s = %+v/%t/%v", key, row, found, err)
			}
		}
		for i, id := range []graphcache.ContribID{firstID, secondID} {
			row, found, err := rows.GetSource(view.Snapshot, view.Generation, fresh, graphstore.SourceID{ContribID: id})
			want := graphstore.Source{HLC: hlcFromProto(effect.GraphMutation().GetHlc()), Weight: float32(i + 2)}
			if err != nil || !found || !row.Equal(want) {
				t.Fatalf("new Source %x = %+v/%t/%v, want %+v", id, row, found, err, want)
			}
		}
		_, found, err := rows.GetSource(view.Snapshot, view.Generation, base, graphstore.SourceID{ContribID: baseID})
		if err != nil || found {
			t.Fatalf("disjoint retry selected the other pending Source: %t/%v", found, err)
		}
		return view.Rows().VerifyGraphMetadata(ctx)
	}); err != nil {
		t.Fatal(err)
	}
	if err := executor.ApplyMutation(ctx, baseMutation); err != nil || executor.publicationFaultCount != 0 ||
		executor.pendingCount != 0 || executor.pendingBytes != 0 {
		t.Fatalf("first Add did not keep its independent repair: %v", err)
	}
	if err := errors.Join(old.Close(), runtime.Close()); err != nil {
		t.Fatal(err)
	}
	reopened := openDurableD3SnapshotTestRuntime(t, dir, 2)
	executor = reopened.Executor()
	if got, err := executor.Public().GetEdge(ctx, &pb.GetEdgeRequest{Tail: "new-tail", Head: "new-head"}); err != nil ||
		got.GetEdge().GetWeight() != 5 || requireCommittedOriginSequence(t, executor, origin) != beforeOrigin+1 {
		t.Fatalf("reopened disjoint Add = %v/%v", got, err)
	}
	if err := reopened.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		assertSelectedEdgeRelayRecord(t, view.Snapshot, view.Generation, beforeTip+1, original)
		return view.Rows().VerifyGraphMetadata(ctx)
	}); err != nil {
		t.Fatal(err)
	}
}

func TestGraphOnlyDisjointMixedAppendRepairsAfterContributionDelete(t *testing.T) {
	t.Run("local publication", func(t *testing.T) { testGraphOnlyDisjointMixedAppend(t, true) })
	t.Run("peer repair after C2", func(t *testing.T) { testGraphOnlyDisjointMixedAppend(t, false) })
}

func testGraphOnlyDisjointMixedAppend(t *testing.T, local bool) {
	t.Helper()
	ctx, dir := t.Context(), t.TempDir()
	runtime, executor := openNamespacedStoredPrefixRuntime(t, dir)
	settled := graphstore.EdgeKey[string]{Tail: "data:tail", Head: "data:head"}
	fresh := graphstore.EdgeKey[string]{Tail: "data:new-tail", Head: "data:new-head"}
	target, appended, created := graphcache.ContribID{1}, graphcache.ContribID{2}, graphcache.ContribID{3}
	if _, err := executor.Public().AddEdge(ctx, &pb.AddEdgeRequest{
		Edge: &pb.Edge{Tail: "tail", Head: "head", Weight: 2}, ContribId: target[:],
	}); err != nil {
		t.Fatal(err)
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	runtime, executor = openNamespacedStoredPrefixRuntime(t, dir)
	executor.WithTombstoneTTL(time.Hour)
	origin, unrelated := hlc.NodeID{0xe4}, hlc.NodeID{0xe5}
	wall := runtime.clock.Now().WallNs
	otherMutation := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: unrelated[:], Seq: 1, Hlc: newHLC(wall, unrelated),
		Op: &pb.MutationOp{Op: &pb.MutationOp_PutEdge{PutEdge: &pb.PutEdgeRequest{
			Edge: &pb.Edge{Tail: "data:other", Head: "data:other", Weight: 1},
		}}}}
	refused := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject mixed Add WAL")}
	originalStage := runtime.tarp.stage
	runtime.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, w graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		if err := originalStage(ctx, gen, snap, w, keys, writer); err != nil {
			return err
		}
		return refused
	}
	err := retainPeerGraphOriginalForTest(t, executor, otherMutation)
	runtime.tarp.stage = originalStage
	if !errors.Is(err, refused) || executor.provedPeerGraphOwner(unrelated) == nil {
		t.Fatalf("unrelated mutation has no pending Original: %v", err)
	}
	outcomes := []graphcache.EdgeAddOutcome{
		{Accepted: true, Effective: 9}, {Accepted: true, Effective: 11}, {Effective: 9},
	}
	if local {
		before := runtime.graph.ResidentEdgeCount()
		request := &pb.AddEdgesRequest{
			Edges: []*pb.Edge{
				{Tail: "tail", Head: "head", Weight: 7},
				{Tail: "new-tail", Head: "new-head", Weight: 11},
				{Tail: "tail", Head: "head", Weight: 99},
			},
			ContribIds: [][]byte{appended[:], created[:], appended[:]},
		}
		restore := rejectStoredAddStage(t, runtime, outcomes, refused)
		_, err := executor.Public().AddEdges(ctx, request)
		restore()
		if !errors.Is(err, refused) || executor.pendingLocalMutation != nil || executor.publicationFaultCount != 1 ||
			runtime.graph.ResidentEdgeCount() != before {
			t.Fatalf("refused disjoint mixed Add acquired applied custody: %v", err)
		}
		restore = rejectStoredAddStage(t, runtime, outcomes, nil)
		resp, err := executor.Public().AddEdges(ctx, request)
		restore()
		if err != nil || !slices.Equal(resp.GetEffectiveWeights(), []float32{9, 11, 9}) ||
			runtime.graph.ResidentEdgeCount() != before || requireCommittedOriginSequence(t, executor, unrelated) != 0 {
			t.Fatalf("local mixed staged Add = %v/%v", resp, err)
		}
		if err := executor.ApplyMutation(ctx, otherMutation); err != nil {
			t.Fatalf("unrelated Original repair after the local Add = %v", err)
		}
		selected, err := executor.Public().GetEdge(ctx, &pb.GetEdgeRequest{Tail: "new-tail", Head: "new-head"})
		if err != nil || selected.GetEdge().GetWeight() != 11 {
			t.Fatalf("public cold Edge = %v/%v", selected, err)
		}
		return
	}
	mixed := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: origin[:], Seq: 1, Hlc: newHLC(wall+1, origin),
		Op: &pb.MutationOp{Op: &pb.MutationOp_AddEdges{AddEdges: &pb.AddEdgesRequest{
			Edges: []*pb.Edge{
				{Tail: settled.Tail, Head: settled.Head, Weight: 7},
				{Tail: fresh.Tail, Head: fresh.Head, Weight: 11},
				{Tail: settled.Tail, Head: settled.Head, Weight: 99},
			},
			ContribIds: [][]byte{appended[:], created[:], appended[:]},
		}}}}
	restore := rejectStoredAddStage(t, runtime, outcomes, refused)
	err = retainPeerGraphOriginalForTest(t, executor, mixed)
	restore()
	if !errors.Is(err, refused) {
		t.Fatalf("mixed staged Add = %v", err)
	}
	pending := executor.provedPeerGraphOwner(origin)
	if pending == nil {
		t.Fatal("mixed Add lost the exact Original")
	}
	effect, ok := pending.walOp.(*graphAddEffectEnvelope)
	if !ok || effect.ownedRows != nil || !slices.Equal(effect.AcceptedIndexes, []uint32{0, 1}) ||
		!effect.addStorage.Floors.HasWriteScope() || effect.addStorage.Floors.ChangesEdgeMembership(graphcache.EdgeKey[string](settled)) ||
		!effect.addStorage.Floors.ChangesEdgeMembership(graphcache.EdgeKey[string](fresh)) {
		t.Fatalf("mixed Original has the wrong positions or row authority: %v", pending.walOp)
	}
	wal, err := encodeReceiptWALUnion(effect)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	old, err := runtime.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	deleted, err := executor.Public().DeleteEdgeContribution(ctx, &pb.DeleteEdgeContributionRequest{
		Tail: "tail", Head: "head", ContribId: target[:],
	})
	if err != nil || !deleted.GetExisted() || requireCommittedOriginSequence(t, executor, origin) != 0 ||
		requireCommittedOriginSequence(t, executor, unrelated) != 0 {
		t.Fatalf("C2 could not use the existing bucket independently: %v/%v", deleted, err)
	}
	if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		return errors.Join(
			rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, settled),
			rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, fresh),
		)
	}); err != nil {
		t.Fatal(err)
	}
	beforeTip, _ := runtime.log.LastSeq()
	if err := executor.ApplyMutation(ctx, mixed); err != nil || requireCommittedOriginSequence(t, executor, origin) != 1 ||
		requireCommittedOriginSequence(t, executor, unrelated) != 0 {
		t.Fatalf("repair of the mixed Original = %v", err)
	}
	if err := rows.VerifyNoEdgeRows(ctx, old.Snapshot, old.Generation, fresh); err != nil {
		t.Fatalf("the old pin acquired the fresh header: %v", err)
	}
	if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		assertSelectedEdgeRelayRecord(t, view.Snapshot, view.Generation, beforeTip+1, wal)
		for _, check := range []struct {
			key    graphstore.EdgeKey[string]
			id     graphcache.ContribID
			weight float32
		}{{settled, appended, 7}, {fresh, created, 11}} {
			row, present, err := rows.GetSource(view.Snapshot, view.Generation, check.key, graphstore.SourceID{ContribID: check.id})
			want := graphstore.Source{HLC: hlcFromProto(mixed.GetHlc()), Weight: check.weight}
			if err != nil || !present || !row.Equal(want) {
				t.Fatalf("selected mixed Source %v = %v/%t/%v, want %v", check.key, row, present, err, want)
			}
		}
		for _, key := range []string{fresh.Tail, fresh.Head} {
			row, present, err := rows.GetVertex(view.Snapshot, view.Generation, key)
			if err != nil || !present || row.Value != nil || !row.Expiration.IsZero() || row.HLC != (hlc.Timestamp{}) {
				t.Fatalf("implicit Vertex %q = %v/%t/%v", key, row, present, err)
			}
		}
		return view.Rows().VerifyGraphMetadata(ctx)
	}); err != nil {
		t.Fatal(err)
	}
	if err := executor.ApplyMutation(ctx, otherMutation); err != nil || executor.publicationFaultCount != 0 {
		t.Fatalf("unrelated Original did not keep its own repair: %v", err)
	}
}

func TestGraphOnlyOrdinaryAddWithPendingWALAfterProtectedFiniteEndpointRepair(t *testing.T) {
	for _, tc := range []struct {
		name                              string
		refuse, peer, repairFirst         bool
		sharedHeader, sharedSettled       bool
		zeroDegree, expired, existingHead bool
	}{
		{name: "public ordered outcomes"},
		{name: "refused disjoint local Add retries first", refuse: true},
		{name: "refused disjoint peer Add retries second", refuse: true, peer: true, repairFirst: true},
		{name: "new Edge with two live endpoints", refuse: true, peer: true, existingHead: true},
		{name: "selected shared endpoint local retries first", refuse: true, sharedSettled: true},
		{name: "selected shared endpoint peer retries second", refuse: true, sharedSettled: true, peer: true, repairFirst: true},
		{name: "shared header public ordered outcomes", sharedHeader: true},
		{name: "shared header local retries first", refuse: true, sharedHeader: true},
		{name: "shared header local retries second", refuse: true, sharedHeader: true, repairFirst: true},
		{name: "shared header local retry revives elapsed endpoint", refuse: true, sharedHeader: true, repairFirst: true, expired: true},
		{name: "zero physical degree peer retries first", refuse: true, peer: true, sharedHeader: true, zeroDegree: true},
		{name: "zero physical degree peer retries second", refuse: true, peer: true, sharedHeader: true, zeroDegree: true, repairFirst: true},
	} {
		run := func(t *testing.T) {
			ctx := t.Context()
			runtime := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 2)
			executor := runtime.Executor()
			public := executor.Public()
			vertex := &pb.Vertex{Key: "finite", Value: &pb.Vertex_String_{String_: "exact original"}, Expiration: timestamppb.New(time.Now().Add(time.Minute))}
			var incident graphstore.EdgeKey[string]
			var incidentID graphstore.SourceID
			var incidentStamp hlc.Timestamp
			var owner *pb.Mutation
			origin, addOrigin := hlc.NodeID{0xc1}, hlc.NodeID{0xc2}
			queued := graphstore.EdgeKey[string]{Tail: "data:queued", Head: "data:queued"}
			queuedID := graphcache.ContribID{0xc3}
			queuedWeight, queuedEffective := float32(2), float32(3)
			if tc.zeroDegree {
				owner = holdProtectedAddConnectingFiniteTestVertex(t, runtime, executor, vertex)
				add := owner.GetOp().GetAddEdge()
				incident = graphstore.EdgeKey[string]{Tail: add.GetEdge().GetTail(), Head: add.GetEdge().GetHead()}
				queued, queuedID, queuedWeight = incident, graphcache.ContribID(add.GetContribId()), add.GetEdge().GetWeight()
				origin = hlcFromProto(owner.GetHlc()).NodeID
			} else {
				incident, incidentID, incidentStamp = repairProtectedAddsConnectingFiniteTestVertex(t, runtime, executor, vertex)
				if tc.sharedHeader {
					queued.Tail, queuedEffective = incident.Tail, queuedWeight
				} else {
					if tc.sharedSettled {
						queued.Tail = incident.Tail
					}
					edge := &pb.Edge{Tail: strings.TrimPrefix(queued.Tail, keyspace.DataPrefix), Head: "queued", Weight: 1}
					if _, err := public.PutEdge(ctx, &pb.PutEdgeRequest{Edge: edge}); err != nil {
						t.Fatal(err)
					}
				}
			}
			if tc.existingHead {
				if _, err := public.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "fresh"}}); err != nil {
					t.Fatal(err)
				}
			}
			wall := runtime.clock.Now().WallNs + 1
			refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject original publication")}
			if owner == nil {
				owner = &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: origin[:], Seq: 1, Hlc: newHLC(wall, origin),
					Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
						Edge: &pb.Edge{Tail: queued.Tail, Head: queued.Head, Weight: queuedWeight}, ContribId: queuedID[:],
					}}},
				}
				restore := rejectStoredAddStage(t, runtime, []graphcache.EdgeAddOutcome{{Accepted: true, Effective: queuedEffective}}, refusal)
				err := retainPeerGraphOriginalForTest(t, executor, owner)
				restore()
				if !errors.Is(err, refusal) {
					t.Fatalf("reject protected Add publication = %v", err)
				}
			}
			held := executor.provedPeerGraphOwner(origin)
			if held == nil || requireCommittedOriginSequence(t, executor, origin) != 0 {
				t.Fatal("protected Add did not retain its original WAL owner")
			}
			original, err := encodeReceiptWALUnion(held.walOp)
			if err != nil {
				t.Fatal(err)
			}
			old, err := runtime.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			rows, err := diskRows()
			if err != nil {
				t.Fatal(err)
			}
			before, present, err := rows.GetVertex(old.Snapshot, old.Generation, incident.Tail)
			if err != nil || !present {
				t.Fatalf("prior Vertex = %+v/%t/%v", before, present, err)
			}
			if tc.sharedHeader {
				if err := rows.VerifyNoEdgeRows(ctx, old.Snapshot, old.Generation, queued); err != nil {
					t.Fatalf("protected Add already selected its new header: %v", err)
				}
				degree, err := rows.GetTopologyDegree(old.Snapshot, old.Generation, incident.Tail)
				if err != nil || (degree == (graphstore.TopologyDegree{})) != tc.zeroDegree {
					t.Fatalf("old degree = %+v/%v", degree, err)
				}
				_, err = public.AddEdge(ctx, &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: vertex.Key, Head: strings.TrimPrefix(queued.Head, keyspace.DataPrefix), Weight: 1}, ContribId: bytes.Repeat([]byte{0xf1}, 16)})
				if connect.CodeOf(err) != connect.CodeUnavailable || executor.pendingLocalMutation != nil ||
					runtime.GraphStore().CommittedRevision() != old.Revision || requireCommittedOriginSequence(t, executor, origin) != 0 {
					t.Fatalf("same target escaped its original protected owner: %v", err)
				}
			}
			key := graphstore.EdgeKey[string]{Tail: incident.Tail, Head: "data:fresh"}
			ids := []graphcache.ContribID{{3}, {1}, {2}}
			weights := []float32{1 << 30, -(1 << 30), 1}
			if tc.expired {
				time.Sleep(time.Minute)
			}
			expires := timestamppb.New(time.Now().Add(10 * time.Minute))
			request := &pb.AddEdgesRequest{}
			for i, id := range ids {
				request.Edges = append(request.Edges, &pb.Edge{Tail: vertex.Key, Head: "fresh", Weight: weights[i], Expiration: expires})
				request.ContribIds = append(request.ContribIds, append([]byte(nil), id[:]...))
			}
			peer := proto.CloneOf(request)
			for _, edge := range peer.Edges {
				edge.Tail, edge.Head = key.Tail, key.Head
			}
			mutation := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: addOrigin[:], Seq: 1, Hlc: newHLC(wall+1, addOrigin),
				Op: &pb.MutationOp{Op: &pb.MutationOp_AddEdges{AddEdges: peer}},
			}
			stage := runtime.tarp.stage
			if tc.refuse {
				runtime.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
					keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
				) error {
					if _, ok := writer.(*graphcache.EdgeAddTransaction[string, *pb.Vertex]); !ok {
						t.Fatalf("ordinary Add bypassed its staged row owner: %T", writer)
					}
					if len(keys.Edges) != len(ids) ||
						slices.ContainsFunc(keys.Edges, func(edge graphcache.EdgeKey[string]) bool { return edge != graphcache.EdgeKey[string](key) }) {
						t.Fatalf("unexpected ordinary Add writer = %T/%v", writer, keys.Edges)
					}
					if err := stage(ctx, gen, snap, batch, keys, writer); err != nil {
						return err
					}
					return refusal
				}
			}
			local := executor.LocalSeq(runtime.NodeID())
			last, _ := runtime.log.LastSeq()
			edgeCount, vertexCount := runtime.graph.EdgeCount(), runtime.graph.VertexCount()
			resident := runtime.graph.ResidentEdgeCount()
			var reply *pb.AddEdgesResponse
			if tc.peer {
				err = executor.ApplyMutation(ctx, mutation)
			} else {
				reply, err = public.AddEdges(ctx, request)
			}
			runtime.tarp.stage = stage
			repairUnrelated := func() {
				t.Helper()
				if err := executor.ApplyMutation(ctx, owner); err != nil || requireCommittedOriginSequence(t, executor, origin) != 1 {
					t.Fatalf("repair unrelated Add = %v", err)
				}
			}
			if tc.refuse {
				if tip, _ := runtime.log.LastSeq(); !errors.Is(err, refusal) || runtime.GraphStore().CommittedRevision() != old.Revision ||
					executor.publicationFaultCount != 1 || executor.pendingLocalMutation != nil || executor.provedPeerGraphOwner(origin) != held ||
					executor.LocalSeq(runtime.NodeID()) != local || tip != last || runtime.graph.ResidentEdgeCount() != resident ||
					runtime.graph.EdgeCount() != edgeCount || runtime.graph.VertexCount() != vertexCount || runtime.graph.StorageError() != nil {
					t.Fatalf("refused Add changed the selected cut, applied topology or owners: %v, faults = %d", err, executor.publicationFaultCount)
				}
				if tc.peer {
					pending := executor.pendingMutations[addOrigin][1]
					if pending == nil || pending.applied || pending.faulted || pending.walOp != nil || pending.originProof != nil ||
						!proto.Equal(pending.mutation, mutation) {
						t.Fatalf("refusal must retain only the queued sender delivery: %+v", pending)
					}
				}
			}
			retryOrdinary := func() {
				t.Helper()
				if tc.peer {
					if err := executor.ApplyMutation(ctx, mutation); err != nil || requireCommittedOriginSequence(t, executor, addOrigin) != 1 {
						t.Fatalf("fresh peer Add retry = %v", err)
					}
				} else {
					if tc.refuse {
						reply, err = public.AddEdges(ctx, request)
					}
					if err != nil || reply.GetWritten() != 3 || !slices.Equal(reply.GetEffectiveWeights(), []float32{1 << 30, 0, 0}) {
						t.Fatalf("ordinary Add aligned fold = %v/%v", reply, err)
					}
				}
			}
			if tc.repairFirst {
				repairUnrelated()
				if tc.peer && requireCommittedOriginSequence(t, executor, addOrigin) != 0 ||
					!tc.peer && executor.LocalSeq(runtime.NodeID()) != local {
					t.Fatal("repairing the protected Add selected the blocked ordinary Add")
				}
				retryOrdinary()
			} else {
				retryOrdinary()
				if requireCommittedOriginSequence(t, executor, origin) != 0 || executor.provedPeerGraphOwner(origin) != held {
					t.Fatal("ordinary Add selected other protected Sources")
				}
				repairUnrelated()
			}
			wantOrigin, wantSeq := runtime.NodeID(), local+1
			if tc.peer {
				wantOrigin, wantSeq = addOrigin, 1
			}
			var selectedStamp hlc.Timestamp
			var originalSelected bool
			if err := runtime.log.VisitRetained(func(entry mutationlog.Entry) error {
				m, ok := graphMutationFromLog(entry.Op)
				if !ok {
					return nil
				}
				switch {
				case hlc.NodeID(m.GetOrigin()) == origin && m.GetSeq() == 1:
					raw, err := encodeReceiptWALUnion(entry.Op)
					if err != nil || !bytes.Equal(raw, original) || originalSelected {
						t.Fatalf("protected Add repair changed the Original relay bytes or published twice: %v", err)
					}
					originalSelected = true
				case hlc.NodeID(m.GetOrigin()) == wantOrigin && m.GetSeq() == wantSeq:
					effect, ok := entry.Op.(*graphAddEffectEnvelope)
					if !ok || !slices.Equal(effect.AcceptedIndexes, []uint32{0, 1, 2}) ||
						!proto.Equal(m.GetOp().GetAddEdges(), peer) || selectedStamp != (hlc.Timestamp{}) {
						t.Fatalf("fresh Add changed its slots, inputs or publication count: %+v", entry)
					}
					selectedStamp = hlcFromProto(m.GetHlc())
				}
				return nil
			}); err != nil || !originalSelected || selectedStamp == (hlc.Timestamp{}) || executor.publicationFaultCount != 0 {
				t.Fatalf("selected Add/owner = %+v/%v, pending %d", selectedStamp, err, executor.publicationFaultCount)
			}
			if err := rows.VerifyNoEdgeRows(ctx, old.Snapshot, old.Generation, key); err != nil {
				t.Fatalf("old pin acquired the new Add: %v", err)
			}
			if tc.sharedHeader {
				if err := rows.VerifyNoEdgeRows(ctx, old.Snapshot, old.Generation, queued); err != nil {
					t.Fatalf("old pin acquired the protected Add: %v", err)
				}
			}
			if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				got, present, err := rows.GetVertex(view.Snapshot, view.Generation, incident.Tail)
				wantValue, wantExpiry := before.Value, before.Expiration
				if tc.expired {
					wantValue, wantExpiry = nil, expires.AsTime()
				}
				if err != nil || !present || got.HLC != before.HLC || !got.Expiration.Equal(wantExpiry) || !proto.Equal(got.Value, wantValue) {
					t.Fatalf("ordinary Add finite Vertex = %+v/%t/%v", got, present, err)
				}
				if !tc.zeroDegree {
					protected, present, err := rows.GetSource(view.Snapshot, view.Generation, incident, incidentID)
					if err != nil || !present || !protected.Equal(graphstore.Source{HLC: incidentStamp, Weight: 3}) {
						t.Fatalf("protected predecessor Source = %+v/%t/%v", protected, present, err)
					}
				}
				protected, present, err := rows.GetSource(view.Snapshot, view.Generation, queued, graphstore.SourceID{ContribID: queuedID})
				if err != nil || !present || !protected.Equal(graphstore.Source{HLC: hlcFromProto(owner.GetHlc()), Weight: queuedWeight}) {
					t.Fatalf("protected pending Source = %+v/%t/%v", protected, present, err)
				}
				header, present, err := rows.GetEdge(view.Snapshot, view.Generation, key)
				if err != nil || !present {
					t.Fatalf("selected Edge header = %+v/%t/%v", header, present, err)
				}
				order := []int{1, 2, 0}
				for source, err := range rows.Recovery(view.Rows()).OrderedSources(ctx, key, header) {
					if err != nil || len(order) == 0 {
						t.Fatalf("unexpected ordered Add Source = %+v/%v", source, err)
					}
					i := order[0]
					order = order[1:]
					if source.ID != (graphstore.SourceID{ContribID: ids[i]}) || !source.Source.Equal(graphstore.Source{HLC: selectedStamp, Weight: weights[i], Expiration: expires.AsTime()}) {
						t.Fatalf("ordered Add Source = %+v, want slot %d", source, i)
					}
				}
				if len(order) != 0 {
					t.Fatal("selected Edge lost an accepted Add Source")
				}
				fold, err := rows.Recovery(view.Rows()).SummarizeEdgeSources(ctx, key, header, time.Now())
				if err != nil || fold.Count != 3 || fold.Weight != 0 {
					t.Fatalf("committed canonical fold = %+v/%v", fold, err)
				}
				return view.Rows().VerifyGraphMetadata(ctx)
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := public.GetEdge(ctx, &pb.GetEdgeRequest{Tail: vertex.Key, Head: "fresh"}); connect.CodeOf(err) != connect.CodeNotFound {
				t.Fatalf("zero aggregate became public: %v", err)
			}
		}
		t.Run(tc.name, func(t *testing.T) {
			if tc.expired {
				synctest.Test(t, run)
			} else {
				run(t)
			}
		})
	}
}

func TestGraphOnlyFiniteEndpointsSettleAfterAcknowledgement(t *testing.T) {
	for _, trial := range []struct {
		name     string
		action   string
		isolated bool
		elapsed  bool
	}{
		{name: "explicit Vertex Put", action: "vertex"},
		{name: "peer new Put", action: "peer"},
		{name: "local new Put", action: "put"},
		{name: "staged Add", action: "add"},
		{name: "existing Reset", action: "reset"},
		{name: "first incidence Create", action: "create", isolated: true},
		{name: "first incidence protected Put", action: "protectedPut", isolated: true},
		{name: "protected Add repair", action: "repair", isolated: true},
		{name: "elapsed peer new Put", action: "peer", elapsed: true},
		{name: "elapsed local new Put", action: "put", elapsed: true},
		{name: "elapsed staged Add", action: "add", elapsed: true},
	} {
		t.Run(trial.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, dir := t.Context(), t.TempDir()
				rt := openDurableD3SnapshotTestRuntime(t, dir, 2)
				api := rt.Executor().Public()
				deadline := time.Now().Add(time.Minute)
				const finite = "finite"
				const physicalFinite = keyspace.DataPrefix + finite
				if _, err := api.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
					{Key: finite, Value: &pb.Vertex_String_{String_: finite}, Expiration: timestamppb.New(deadline)},
					{Key: "head"}, {Key: "other"},
				}}); err != nil {
					t.Fatal(err)
				}
				anchor := &pb.Edge{Tail: finite, Head: "head", Weight: 3}
				if !trial.isolated {
					if _, err := api.PutEdge(ctx, &pb.PutEdgeRequest{Edge: anchor}); err != nil {
						t.Fatal(err)
					}
				}
				if err := rt.Close(); err != nil {
					t.Fatal(err)
				}
				rt = openDurableD3SnapshotTestRuntime(t, dir, 2)
				service := rt.Executor()
				api = service.Public()
				requireNoResidentFinite := func() {
					t.Helper()
					for _, slot := range rt.graph.SnapshotVertices() {
						if slot.Key == physicalFinite {
							t.Fatalf("descriptor remains resident after acknowledgment: %+v", slot)
						}
					}
					if err := rt.graph.StorageError(); err != nil {
						t.Fatal(err)
					}
				}
				if !rt.graph.UsesSettledUnprojectedEdgeHeaders() {
					t.Fatal("fixture did not elect certified topology")
				}
				requireNoResidentFinite()
				old, err := rt.GraphStore().Read()
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = old.Close() }()
				vertexCount := rt.graph.VertexCount()
				if trial.elapsed {
					time.Sleep(time.Minute)
				}

				edge := &pb.Edge{Tail: finite, Head: "other", Weight: 4, Expiration: timestamppb.New(time.Now().Add(15 * time.Minute))}
				wantValue, wantDeadline := finite, deadline
				if trial.elapsed {
					wantValue, wantDeadline = "", edge.Expiration.AsTime()
				}
				switch trial.action {
				case "vertex":
					edge = anchor
					wantValue, wantDeadline = "replacement", deadline.Add(time.Hour)
					request := &pb.PutVertexRequest{Vertex: &pb.Vertex{
						Key: finite, Value: &pb.Vertex_String_{String_: wantValue}, Expiration: timestamppb.New(wantDeadline),
					}}
					if reply, err := api.PutVertex(ctx, request); err != nil || reply.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
						t.Fatalf("Vertex Put: %v/%v", reply, err)
					}
				case "peer", "protectedPut":
					origin := hlc.NodeID{3}
					peer := &pb.Edge{Tail: physicalFinite, Head: keyspace.DataPrefix + edge.Head, Weight: edge.Weight, Expiration: edge.Expiration}
					if err := service.ApplyMutation(ctx, &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: origin[:], Seq: 1,
						Hlc: newHLC(rt.clock.Now().WallNs+1, origin), Op: &pb.MutationOp{NoEndpointCreation: trial.action == "protectedPut", Op: &pb.MutationOp_PutEdge{PutEdge: &pb.PutEdgeRequest{Edge: peer}}},
					}); err != nil || requireCommittedOriginSequence(t, service, origin) != 1 {
						t.Fatalf("peer Put: %v", err)
					}
				case "create":
					stage := rt.tarp.stage
					refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse Create")}
					rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
						keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
					) error {
						if err := stage(ctx, gen, snap, batch, keys, writer); err != nil {
							return err
						}
						return refusal
					}
					request := &pb.CreateEdgesRequest{Edges: []*pb.Edge{edge}}
					seq := service.LocalSeq(rt.NodeID())
					_, err := api.CreateEdges(ctx, request)
					rt.tarp.stage = stage
					if !errors.Is(err, refusal) || rt.GraphStore().CommittedRevision() != old.Revision || service.LocalSeq(rt.NodeID()) != seq {
						t.Fatalf("first incidence Create changed the selected cut on refusal: %v", err)
					}
					requireNoResidentFinite()
					if reply, err := api.CreateEdges(ctx, request); err != nil ||
						!slices.Equal(reply.GetOutcomes(), []pb.CreateEdgeOutcome{pb.CreateEdgeOutcome_CREATE_EDGE_OUTCOME_CREATED_AND_LIVE}) {
						t.Fatalf("first incidence Create: %v/%v", reply, err)
					}
				case "add":
					id := graphcache.ContribID{4}
					if reply, err := api.AddEdge(ctx, &pb.AddEdgeRequest{Edge: edge, ContribId: id[:]}); err != nil || reply.GetEffectiveWeight() != edge.Weight {
						t.Fatalf("staged Add: %v/%v", reply, err)
					}
				case "repair":
					origin, id := hlc.NodeID{3}, graphcache.ContribID{9}
					peer := &pb.Edge{Tail: physicalFinite, Head: keyspace.DataPrefix + edge.Head, Weight: edge.Weight, Expiration: edge.Expiration}
					mutation := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: origin[:], Seq: 1,
						Hlc: newHLC(rt.clock.Now().WallNs+1, origin), Op: &pb.MutationOp{NoEndpointCreation: true,
							Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{Edge: peer, ContribId: id[:]}}},
					}
					stage := rt.tarp.stage
					refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse protected Add")}
					rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
						keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
					) error {
						if err := stage(ctx, gen, snap, batch, keys, writer); err != nil {
							return err
						}
						return refusal
					}
					err := retainPeerGraphOriginalForTest(t, service, mutation)
					rt.tarp.stage = stage
					if !errors.Is(err, refusal) || rt.GraphStore().CommittedRevision() != old.Revision || requireCommittedOriginSequence(t, service, origin) != 0 {
						t.Fatalf("protected Add selected despite definite refusal: %v", err)
					}
					if err := service.ApplyMutation(ctx, mutation); err != nil || requireCommittedOriginSequence(t, service, origin) != 1 {
						t.Fatalf("repair exact protected Add: %v", err)
					}
				default:
					if trial.action == "reset" {
						edge.Head = anchor.Head
					}
					if reply, err := api.PutEdge(ctx, &pb.PutEdgeRequest{Edge: edge}); err != nil || reply.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
						t.Fatalf("local Put: %v/%v", reply, err)
					}
				}
				requireNoResidentFinite()
				if rt.graph.VertexCount() != vertexCount {
					t.Fatalf("Vertex census = %d, want %d", rt.graph.VertexCount(), vertexCount)
				}
				if got, err := api.GetEdge(ctx, &pb.GetEdgeRequest{Tail: edge.Tail, Head: edge.Head}); err != nil || got.GetEdge().GetWeight() != edge.Weight {
					t.Fatalf("published Edge = %v/%v", got, err)
				}
				if got, err := api.GetVertex(ctx, &pb.GetVertexRequest{Key: finite}); err != nil ||
					got.GetVertex().GetString_() != wantValue || (trial.elapsed && !got.GetVertex().GetNil()) ||
					(!trial.elapsed && !got.GetVertex().GetExpiration().AsTime().Equal(wantDeadline)) {
					t.Fatalf("published Vertex = %v/%v", got, err)
				}
				rows, err := diskRows()
				if err != nil {
					t.Fatal(err)
				}
				prior, found, err := rows.GetVertex(old.Snapshot, old.Generation, physicalFinite)
				if err != nil || !found || !prior.Expiration.Equal(deadline) || prior.Value.GetString_() != finite {
					t.Fatalf("old pin = %+v/%t/%v", prior, found, err)
				}
				if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
					current, present, err := rows.GetVertex(view.Snapshot, view.Generation, physicalFinite)
					if err != nil || !present || !current.Expiration.Equal(wantDeadline) || current.Value.GetString_() != wantValue ||
						(trial.action == "vertex" && !prior.HLC.Less(current.HLC)) || (trial.action != "vertex" && current.HLC != prior.HLC) {
						t.Fatalf("selected finite Vertex = %+v/%t/%v", current, present, err)
					}
					degree, err := rows.GetTopologyDegree(view.Snapshot, view.Generation, physicalFinite)
					wantDegree := uint64(2)
					if trial.isolated || trial.action == "vertex" || trial.action == "reset" {
						wantDegree = 1
					}
					if err != nil || degree != (graphstore.TopologyDegree{Out: wantDegree}) {
						t.Fatalf("selected endpoint degree = %+v/%v, want out %d", degree, err, wantDegree)
					}
					return view.Rows().VerifyGraphMetadata(ctx)
				}); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

func TestGraphOnlyLastProtectedAddSettlesFiniteEndpoint(t *testing.T) {
	for _, order := range []struct {
		name        string
		owners      [2]int
		bothApplied bool
	}{
		{name: "promoting owner acknowledges first", owners: [2]int{0, 1}, bothApplied: true},
		{name: "promoting owner acknowledges last", owners: [2]int{1, 0}, bothApplied: true},
		{name: "fresh retry before promoting owner", owners: [2]int{1, 0}},
		{name: "fresh retry after promoting owner", owners: [2]int{0, 1}},
	} {
		t.Run(order.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				rt := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 2)
				service := rt.Executor()
				const endpoint = "finite"
				const physicalEndpoint = keyspace.DataPrefix + endpoint
				const physicalHead = keyspace.DataPrefix + "head"
				deadline := time.Now().Add(24 * time.Hour)
				if _, err := service.Public().PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
					{Key: endpoint, Value: &pb.Vertex_String_{String_: "first"}, Expiration: timestamppb.New(deadline)},
					{Key: "head"},
				}}); err != nil {
					t.Fatal(err)
				}
				checkResident := func(want bool) {
					t.Helper()
					got := slices.ContainsFunc(rt.graph.SnapshotVertices(), func(slot graphcache.SnapshotVertex[string, *pb.Vertex]) bool {
						return slot.Key == physicalEndpoint
					})
					if got != want || rt.graph.StorageError() != nil {
						t.Fatalf("finite descriptor resident=%t want=%t, storage=%v", got, want, rt.graph.StorageError())
					}
				}
				checkResident(false)
				rows, err := diskRows()
				if err != nil {
					t.Fatal(err)
				}
				old, err := rt.GraphStore().Read()
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = old.Close() }()
				edge := graphstore.EdgeKey[string]{Tail: physicalEndpoint, Head: physicalHead}
				origins := [2]hlc.NodeID{{3}, {4}}
				ids := [2]graphcache.ContribID{{5}, {6}}
				var mutations [2]*pb.Mutation
				at := rt.clock.Now().WallNs + 1
				refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse both original protected Adds")}
				for i, origin := range origins {
					mutations[i] = &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: origin[:], Seq: 1,
						Hlc: newHLC(at+int64(i), origin), Op: &pb.MutationOp{NoEndpointCreation: true,
							Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
								Edge: &pb.Edge{Tail: edge.Tail, Head: edge.Head, Weight: float32(i + 3)}, ContribId: ids[i][:],
							}}},
					}
					restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Accepted: true, Effective: []float32{3, 7}[i]}}, refusal)
					fresh := i == 1 && !order.bothApplied
					first := service.provedPeerGraphOwner(origins[0])
					var err error
					if fresh {
						err = service.ApplyMutation(ctx, mutations[i])
					} else {
						err = retainPeerGraphOriginalForTest(t, service, mutations[i])
					}
					restore()
					if !errors.Is(err, refusal) || requireCommittedOriginSequence(t, service, origin) != 0 {
						t.Fatalf("original %d rejection = %v", i, err)
					}
					pending := service.pendingMutations[origin][1]
					if fresh {
						if pending == nil || pending.applied || pending.faulted || pending.walOp != nil || !proto.Equal(pending.mutation, mutations[i]) ||
							service.publicationFaultCount != 1 || service.provedPeerGraphOwner(origins[0]) != first {
							t.Fatalf("refused overlapping Add changed prior custody: %+v", pending)
						}
						if weight, found := rt.graph.GetWeight(edge.Tail, edge.Head); !found || weight != 3 {
							t.Fatalf("refused overlapping Add remained in the fold: %g/%t", weight, found)
						}
					} else if pending == nil || !pending.applied || !pending.walOp.(*graphAddEffectEnvelope).ownedRows.RequiresIsolatedStorage() {
						t.Fatalf("original %d did not retain its independent row owner", i)
					}
					checkResident(true)
				}
				if rt.GraphStore().CommittedRevision() != old.Revision {
					t.Fatal("definite refusals changed the selected revision")
				}
				for step, i := range order.owners {
					origin := origins[i]
					if err := service.ApplyMutation(ctx, mutations[i]); err != nil || requireCommittedOriginSequence(t, service, origin) != 1 {
						t.Fatalf("repair %d = %v", i, err)
					}
					if step == 0 && requireCommittedOriginSequence(t, service, origins[1-i]) != 0 {
						t.Fatal("first repair crossed the other origin")
					}
					checkResident(step == 0 && (order.bothApplied || i == 1))
				}
				if service.publicationFaultCount != 0 || len(service.pendingMutations) != 0 {
					t.Fatal("both exact repairs must finish")
				}
				if _, err := service.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "unrelated"}}); err != nil {
					t.Fatal(err)
				}
				checkResident(false)
				if _, found, err := rows.GetEdge(old.Snapshot, old.Generation, edge); err != nil || found {
					t.Fatalf("old pin changed: present=%t err=%v", found, err)
				}
				previous, found, err := rows.GetVertex(old.Snapshot, old.Generation, physicalEndpoint)
				if err != nil || !found || !previous.Expiration.Equal(deadline) || previous.Value.GetString_() != "first" {
					t.Fatalf("old finite Vertex = %+v present=%t err=%v", previous, found, err)
				}
				if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
					for i, id := range ids {
						row, found, err := rows.GetSource(view.Snapshot, view.Generation, edge, graphstore.SourceID{ContribID: id})
						want := graphstore.Source{Weight: float32(i + 3), HLC: hlcFromProto(mutations[i].GetHlc())}
						if err != nil || !found || !row.Equal(want) {
							t.Fatalf("source %d = %+v present=%t err=%v", i, row, found, err)
						}
					}
					var sourceCount int
					for _, err := range rows.Sources(ctx, view.Snapshot, view.Generation, edge) {
						if err != nil {
							return err
						}
						sourceCount++
					}
					if sourceCount != len(ids) {
						t.Fatalf("selected Source count = %d, want %d", sourceCount, len(ids))
					}
					vertex, found, err := rows.GetVertex(view.Snapshot, view.Generation, physicalEndpoint)
					if err != nil || !found || !vertex.Expiration.Equal(deadline) || vertex.Value.GetString_() != "first" || vertex.HLC != previous.HLC {
						t.Fatalf("selected Vertex = %+v present=%t err=%v", vertex, found, err)
					}
					return view.Rows().VerifyGraphMetadata(ctx)
				}); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

func TestGraphOnlyDisjointFinitePointsDuringDetachedReset(t *testing.T) {
	for _, tc := range []struct {
		name                                                string
		resetFirst, heldAdd, liveTail, connected, permanent bool
	}{
		{name: "Add acknowledges first"},
		{name: "Reset acknowledges first", resetFirst: true, heldAdd: true},
		{name: "live endpoint Add acknowledges first", liveTail: true},
		{name: "live endpoint Reset acknowledges first", liveTail: true, resetFirst: true},
		{name: "live connected endpoint Add acknowledges first", liveTail: true, connected: true},
		{name: "permanent endpoint Reset acknowledges first", liveTail: true, permanent: true, resetFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				rt := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 2)
				service := rt.Executor()
				deadline := time.Now().Add(time.Hour)
				seed := &pb.Vertex{Key: "reset-tail", Value: &pb.Vertex_String_{String_: "reset endpoint"}, Expiration: timestamppb.New(deadline)}
				if _, err := service.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: seed}); err != nil {
					t.Fatal(err)
				}
				oldEdge := graphstore.EdgeKey[string]{Tail: "data:reset-tail", Head: "data:reset-head"}
				if _, err := service.Public().PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: seed.Key, Head: "reset-head", Weight: 1}}); err != nil {
					t.Fatal(err)
				}
				newEdge := graphstore.EdgeKey[string]{Tail: "data:new-tail", Head: "data:new-head"}
				initialTail := ""
				initialExpiry := deadline
				settledEdges := 0
				if tc.liveTail {
					initialTail = "live selected endpoint"
					vertex := &pb.Vertex{Key: "new-tail", Value: &pb.Vertex_String_{String_: initialTail}}
					if tc.permanent {
						initialExpiry = time.Time{}
					} else {
						vertex.Expiration = timestamppb.New(initialExpiry)
					}
					if _, err := service.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: vertex}); err != nil {
						t.Fatal(err)
					}
				}
				if tc.connected {
					if _, err := service.Public().PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{
						Tail: "new-tail", Head: "settled-head", Weight: 2, Expiration: timestamppb.New(deadline),
					}}); err != nil {
						t.Fatal(err)
					}
					settledEdges++
				}
				rows, err := diskRows()
				if err != nil {
					t.Fatal(err)
				}
				old, err := rt.GraphStore().Read()
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = old.Close() }()
				checkPoint := func(key string, value string) {
					t.Helper()
					var found bool
					var got *pb.Vertex
					err := rt.graph.VisitVertices(ctx, []string{key}, func(_ string, v *pb.Vertex, present bool) {
						got, found = v, present
					})
					if err != nil || !found || got.GetString_() != value {
						t.Fatalf("Core point %q = %v/%t/%v", key, got, found, err)
					}
				}
				checkOmitted := func(keys ...string) {
					t.Helper()
					for _, slot := range rt.graph.SnapshotVertices() {
						if slices.Contains(keys, slot.Key) {
							t.Fatalf("finite descriptor still resident: %+v", slot)
						}
					}
					if err := rt.graph.StorageError(); err != nil {
						t.Fatal(err)
					}
				}
				checkOmitted(oldEdge.Tail)
				if tc.liveTail {
					checkOmitted(newEdge.Tail)
				}
				resetOrigin, addOrigin, putOrigin := hlc.NodeID{3}, hlc.NodeID{4}, hlc.NodeID{5}
				at := rt.clock.Now().WallNs + 1
				reset := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: resetOrigin[:], Seq: 1, Hlc: newHLC(at, resetOrigin),
					Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_ReplicatedPutEdges{ReplicatedPutEdges: &pb.ReplicatedPutEdges{
						Entries: []*pb.ReplicatedPutEdge{{Outcome: &pb.ReplicatedPutEdge_CausalBarrier{CausalBarrier: &pb.EdgeCausalBarrier{Tail: oldEdge.Tail, Head: oldEdge.Head}}}},
					}}},
				}
				refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("hold the original owner")}
				holdOriginal := func(m *pb.Mutation) {
					t.Helper()
					stage := rt.tarp.stage
					defer func() { rt.tarp.stage = stage }()
					rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, w graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
						if err := stage(ctx, gen, snap, w, keys, writer); err != nil {
							return err
						}
						return refusal
					}
					err := retainPeerGraphOriginalForTest(t, service, m)
					origin := hlcFromProto(m.GetHlc()).NodeID
					pending := service.pendingMutations[origin][1]
					if !errors.Is(err, refusal) || pending == nil || !pending.applied || requireCommittedOriginSequence(t, service, origin) != 0 {
						t.Fatalf("failed to retain original %x: %v", origin, err)
					}
				}
				holdOriginal(reset)
				pending := service.pendingMutations[resetOrigin][1]
				if len(pending.walOp.(*graphPutEffectEnvelope).ownedReset) != 1 || rt.graph.EdgeCount() != settledEdges {
					t.Fatal("terminal Put did not retain a detached Reset owner")
				}
				if err := rt.graph.VisitVertices(ctx, []string{oldEdge.Tail}, func(string, *pb.Vertex, bool) {
					t.Fatal("same-endpoint point read crossed a detached Reset")
				}); !errors.Is(err, graphcache.ErrStoredVertexPutPreimage) {
					t.Fatalf("same-endpoint point read = %v", err)
				}
				acknowledge := func(m *pb.Mutation) {
					t.Helper()
					if err := service.ApplyMutation(ctx, m); err != nil || requireCommittedOriginSequence(t, service, hlcFromProto(m.GetHlc()).NodeID) != 1 {
						t.Fatalf("acknowledge %x = %v", m.GetOrigin(), err)
					}
				}
				id := graphcache.ContribID{9}
				add := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: addOrigin[:], Seq: 1, Hlc: newHLC(at+1, addOrigin),
					Op: &pb.MutationOp{Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
						Edge: &pb.Edge{Tail: newEdge.Tail, Head: newEdge.Head, Weight: 3, Expiration: timestamppb.New(deadline)}, ContribId: id[:],
					}}},
				}
				if tc.liveTail && !tc.resetFirst && !tc.connected {
					overlap := proto.CloneOf(add)
					overlapOrigin := hlc.NodeID{6}
					overlap.Origin, overlap.Hlc = overlapOrigin[:], newHLC(at+1, overlapOrigin)
					overlap.GetOp().GetAddEdge().GetEdge().Tail = oldEdge.Tail
					revision := rt.GraphStore().CommittedRevision()
					if err := service.ApplyMutation(ctx, overlap); err == nil ||
						rt.GraphStore().CommittedRevision() != revision || service.publicationFaultCount != 1 ||
						requireCommittedOriginSequence(t, service, overlapOrigin) != 0 {
						t.Fatalf("new Add crossed the detached Reset's endpoint scope: %v", err)
					}
				}
				if tc.heldAdd {
					holdOriginal(add)
				} else {
					revision := rt.GraphStore().CommittedRevision()
					readViews := rt.GraphStore().StorageObservation().GraphReadViews
					tip, _ := rt.log.LastSeq()
					restore := rejectGraphStageAfterRowsForTest(rt, refusal)
					err := service.ApplyMutation(ctx, add)
					restore()
					queued := service.pendingMutations[addOrigin][1]
					if seq, _ := rt.log.LastSeq(); !errors.Is(err, refusal) || seq != tip ||
						rt.GraphStore().CommittedRevision() != revision || service.publicationFaultCount != 1 ||
						service.provedPeerGraphOwner(resetOrigin) != pending || rt.graph.EdgeCount() != settledEdges ||
						rt.GraphStore().StorageObservation().GraphReadViews != readViews ||
						requireCommittedOriginSequence(t, service, addOrigin) != 0 {
						t.Fatalf("definite disjoint Add refusal took custody beside detached Reset: %v (faults=%d)", err, service.publicationFaultCount)
					}
					if queued == nil || queued.applied || queued.faulted || queued.walOp != nil ||
						queued.originProof != nil || !proto.Equal(queued.mutation, add) {
						t.Fatalf("Add did not leave its sender delivery unapplied: %+v", queued)
					}
					if tc.liveTail {
						checkOmitted(newEdge.Tail)
						if !tc.permanent {
							checkPoint(newEdge.Tail, initialTail)
						}
					}
				}
				if tc.resetFirst {
					acknowledge(reset)
					if requireCommittedOriginSequence(t, service, addOrigin) != 0 {
						t.Fatal("Reset acknowledgement crossed the pending Add")
					}
				}
				acknowledge(add)
				checkOmitted(newEdge.Tail, newEdge.Head)
				checkPoint(newEdge.Tail, initialTail)
				checkPoint(newEdge.Head, "")
				beforePut, err := rt.GraphStore().Read()
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = beforePut.Close() }()
				if _, found, err := rows.GetEdge(beforePut.Snapshot, beforePut.Generation, oldEdge); err != nil || found == tc.resetFirst {
					t.Fatalf("intermediate reset header = %t/%v", found, err)
				}
				if !tc.resetFirst {
					if requireCommittedOriginSequence(t, service, resetOrigin) != 0 {
						t.Fatal("disjoint Add acknowledged the detached Reset")
					}
					if _, err := service.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: "new-tail"}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
						t.Fatalf("public publication-gap guard = %v", err)
					}
				}
				newDeadline := deadline.Add(time.Hour)
				put := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: putOrigin[:], Seq: 1, Hlc: newHLC(at+2, putOrigin),
					Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{
						Vertex: &pb.Vertex{Key: newEdge.Tail, Value: &pb.Vertex_String_{String_: "replacement"}, Expiration: timestamppb.New(newDeadline)},
					}}},
				}
				acknowledge(put)
				checkOmitted(newEdge.Tail, newEdge.Head)
				checkPoint(newEdge.Tail, "replacement")
				if !tc.resetFirst {
					if requireCommittedOriginSequence(t, service, resetOrigin) != 0 {
						t.Fatal("point Put acknowledged the detached Reset")
					}
					acknowledge(reset)
				}
				if service.publicationFaultCount != 0 {
					t.Fatal("both originals must settle")
				}
				checkPoint(oldEdge.Tail, seed.GetString_())
				checkOmitted(newEdge.Tail, newEdge.Head)
				if got, err := service.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: "new-tail"}); err != nil ||
					got.GetVertex().GetString_() != "replacement" || !got.GetVertex().GetExpiration().AsTime().Equal(newDeadline) {
					t.Fatalf("published Vertex = %v/%v", got, err)
				}
				if _, found, err := rows.GetEdge(old.Snapshot, old.Generation, oldEdge); err != nil || !found {
					t.Fatalf("old pin lost pre-Reset Edge: %t/%v", found, err)
				}
				if prior, found, err := rows.GetVertex(old.Snapshot, old.Generation, newEdge.Tail); err != nil ||
					found != tc.liveTail || prior.Value.GetString_() != initialTail {
					t.Fatalf("old pin changed its disjoint Vertex: %t/%v", found, err)
				}
				prior, found, err := rows.GetVertex(beforePut.Snapshot, beforePut.Generation, newEdge.Tail)
				if err != nil || !found || (prior.Value != nil) != tc.liveTail || prior.Value.GetString_() != initialTail || !prior.Expiration.Equal(initialExpiry) {
					t.Fatalf("pre-Put pin = %+v/%t/%v", prior, found, err)
				}
				if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
					if _, found, err := rows.GetEdge(view.Snapshot, view.Generation, oldEdge); err != nil || found {
						t.Fatalf("selected terminal header = %t/%v", found, err)
					}
					row, found, err := rows.GetSource(view.Snapshot, view.Generation, newEdge, graphstore.SourceID{ContribID: id})
					want := graphstore.Source{HLC: hlcFromProto(add.GetHlc()), Weight: 3, Expiration: deadline}
					if err != nil || !found || !row.Equal(want) {
						t.Fatalf("selected disjoint Source = %+v/%t/%v", row, found, err)
					}
					return view.Rows().VerifyGraphMetadata(ctx)
				}); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

func TestGraphOnlySelectedAppendRevivalSurvivesTerminalContributionDelete(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		local, c2First, mixed bool
	}{
		{name: "first publication", local: true},
		{name: "Original then terminal C2"},
		{name: "terminal C2 then Original", c2First: true},
		{name: "mixed first publication", local: true, mixed: true},
		{name: "mixed Original then terminal C2", mixed: true},
		{name: "mixed terminal C2 then Original", c2First: true, mixed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				runtime := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 2)
				executor := runtime.Executor().WithTombstoneTTL(time.Hour)
				public := executor.Public()
				beforeExpiry := time.Now().Add(time.Minute)
				target, previous, _ := repairProtectedAddsConnectingFiniteTestVertex(t, runtime, executor, &pb.Vertex{
					Key: "finite", Value: &pb.Vertex_String_{String_: "selected payload"}, Expiration: timestamppb.New(beforeExpiry),
				})
				if _, err := public.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "unrelated", Head: "unrelated", Weight: 1}}); err != nil {
					t.Fatal(err)
				}
				refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse staged Add")}
				otherOrigin, addOrigin := hlc.NodeID{0xc6}, hlc.NodeID{0xc7}
				otherID, addedID := graphcache.ContribID{0xc6}, graphcache.ContribID{0xc7}
				other := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: otherOrigin[:], Seq: 1,
					Hlc: newHLC(runtime.clock.Now().WallNs+1, otherOrigin),
					Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
						Edge: &pb.Edge{Tail: "data:unrelated", Head: "data:unrelated", Weight: 2}, ContribId: otherID[:],
					}}}}
				restore := rejectStoredAddStage(t, runtime, []graphcache.EdgeAddOutcome{{Accepted: true, Effective: 3}}, refusal)
				err := retainPeerGraphOriginalForTest(t, executor, other)
				restore()
				if !errors.Is(err, refusal) || executor.provedPeerGraphOwner(otherOrigin) == nil {
					t.Fatalf("independent Original = %v", err)
				}

				time.Sleep(time.Until(beforeExpiry))
				expiry := time.Now().Add(time.Minute)
				fresh := graphstore.EdgeKey[string]{Tail: "data:fresh-tail", Head: "data:fresh-head"}
				createdID := graphcache.ContribID{0xc8}
				request := &pb.AddEdgesRequest{
					Edges:      []*pb.Edge{{Tail: "finite", Head: "head", Weight: 7, Expiration: timestamppb.New(expiry)}},
					ContribIds: [][]byte{addedID[:]},
				}
				positions := []uint32{0}
				outcomes := []graphcache.EdgeAddOutcome{{Accepted: true, Effective: 10}}
				weights := []float32{10}
				if tc.mixed {
					request.Edges = append(request.Edges, &pb.Edge{Tail: "fresh-tail", Head: "fresh-head", Weight: 11},
						&pb.Edge{Tail: "finite", Head: "head", Weight: 99, Expiration: timestamppb.New(expiry)})
					request.ContribIds = append(request.ContribIds, createdID[:], addedID[:])
					positions = append(positions, 1)
					outcomes = append(outcomes, graphcache.EdgeAddOutcome{Accepted: true, Effective: 11}, graphcache.EdgeAddOutcome{Effective: 10})
					weights = append(weights, 11, 10)
				}
				peer := proto.CloneOf(request)
				for _, edge := range peer.Edges {
					edge.Tail, edge.Head = keyspace.DataPrefix+edge.Tail, keyspace.DataPrefix+edge.Head
				}
				add := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: addOrigin[:], Seq: 1,
					Hlc: newHLC(runtime.clock.Now().WallNs, addOrigin),
					Op:  &pb.MutationOp{Op: &pb.MutationOp_AddEdges{AddEdges: peer}}}
				old, err := runtime.GraphStore().Read()
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = old.Close() })
				rows, err := diskRows()
				if err != nil {
					t.Fatal(err)
				}
				base, present, err := rows.GetVertex(old.Snapshot, old.Generation, target.Tail)
				if err != nil || !present || base.Value.GetString_() != "selected payload" || !base.Expiration.Equal(beforeExpiry) {
					t.Fatalf("selected expired endpoint = %+v/%t/%v", base, present, err)
				}
				assertSelected := func(view *graphstore.ReadView, revived, appended, terminal bool) error {
					t.Helper()
					vertex, found, err := rows.GetVertex(view.Snapshot, view.Generation, target.Tail)
					if err != nil || !found || vertex.HLC != base.HLC {
						t.Fatalf("selected endpoint = %+v/%t/%v, initial HLC %v", vertex, found, err, base.HLC)
					}
					if revived {
						if vertex.Value != nil || !vertex.Expiration.Equal(expiry) {
							t.Fatalf("selected revival = %+v, want implicit endpoint through %v", vertex, expiry)
						}
					} else if !proto.Equal(vertex.Value, base.Value) || !vertex.Expiration.Equal(base.Expiration) {
						t.Fatalf("unselected revival changed the prior endpoint: %+v", vertex)
					}
					if tc.mixed {
						if !revived {
							if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, fresh); err != nil {
								return err
							}
						} else {
							got, present, err := rows.GetSource(view.Snapshot, view.Generation, fresh, graphstore.SourceID{ContribID: createdID})
							if err != nil || !present || got.Weight != 11 || !got.Expiration.IsZero() {
								t.Fatalf("new bucket did not keep its own accepted Source: %+v/%t/%v", got, present, err)
							}
						}
						for _, key := range [...]string{fresh.Tail, fresh.Head} {
							got, present, err := rows.GetVertex(view.Snapshot, view.Generation, key)
							if err != nil || present != revived || present && (got.Value != nil || !got.Expiration.IsZero() || got.HLC != (hlc.Timestamp{})) {
								t.Fatalf("new implicit endpoint %q = %+v/%t/%v, want presence %t", key, got, present, err, revived)
							}
						}
					}
					if terminal {
						return rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, target)
					}
					got, found, err := rows.GetSource(view.Snapshot, view.Generation, target, graphstore.SourceID{ContribID: addedID})
					if err != nil || found != appended || found && (got.Weight != 7 || !got.Expiration.Equal(expiry)) {
						t.Fatalf("selected appended Source = %+v/%t/%v, want presence %t", got, found, err, appended)
					}
					return nil
				}
				check := func(revived, appended, terminal bool) {
					t.Helper()
					if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
						return assertSelected(view, revived, appended, terminal)
					}); err != nil {
						t.Fatal(err)
					}
				}
				resident := runtime.graph.ResidentEdgeCount()
				if tc.local {
					writer := runtime.tarp.stage
					staged := false
					runtime.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, w graphstore.Writer, keys graphcache.StorageKeys[string], stage graphcache.StorageRowWriter[string, *pb.Vertex]) error {
						_, staged = stage.(*graphcache.EdgeAddTransaction[string, *pb.Vertex])
						return writer(ctx, gen, snap, w, keys, stage)
					}
					local := runtime.NodeID()
					sequence := requireCommittedOriginSequence(t, executor, local)
					response, err := public.AddEdges(ctx, request)
					runtime.tarp.stage = writer
					if !staged || err != nil || !slices.Equal(response.GetEffectiveWeights(), weights) ||
						requireCommittedOriginSequence(t, executor, local) != sequence+1 || executor.pendingLocalMutation != nil {
						t.Fatalf("first ordinary Add did not stage and select: %t/%v/%v", staged, response, err)
					}
					check(true, true, false)
				} else {
					restore := rejectStoredAddStage(t, runtime, outcomes, refusal)
					err := retainPeerGraphOriginalForTest(t, executor, add)
					restore()
					if !errors.Is(err, refusal) || runtime.GraphStore().CommittedRevision() != old.Revision || requireCommittedOriginSequence(t, executor, addOrigin) != 0 {
						t.Fatalf("definite Add refusal changed selected authority: %v", err)
					}
					check(false, false, false)
					pending := executor.provedPeerGraphOwner(addOrigin)
					if pending == nil {
						t.Fatal("fixture did not establish an applied Original")
					}
					effect, ok := pending.walOp.(*graphAddEffectEnvelope)
					if !ok || effect.ownedRows != nil || !effect.addStorage.Floors.HasWriteScope() || len(effect.addStorage.EndpointRevivals) != 1 ||
						!slices.Equal(effect.AcceptedIndexes, positions) {
						t.Fatal("applied Add lacked independent C2 and Endpoint custody")
					}
					original, err := encodeReceiptWALUnion(effect)
					if err != nil {
						t.Fatal(err)
					}
					repair := func() {
						t.Helper()
						tip, _ := runtime.log.LastSeq()
						if err := executor.ApplyMutation(ctx, add); err != nil || requireCommittedOriginSequence(t, executor, addOrigin) != 1 {
							t.Fatalf("repair expired Original = %v", err)
						}
						if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
							assertSelectedEdgeRelayRecord(t, view.Snapshot, view.Generation, tip+1, original)
							return nil
						}); err != nil {
							t.Fatal(err)
						}
					}
					time.Sleep(time.Until(expiry))
					c2First := tc.c2First
					if !c2First {
						repair()
						check(true, true, false)
					}
					request := &pb.DeleteEdgeContributionsRequest{Contributions: []*pb.EdgeContributionKey{
						{Tail: "finite", Head: "head", ContribId: previous.ContribID[:]},
						{Tail: "finite", Head: "head", ContribId: addedID[:]},
					}}
					writer := runtime.tarp.stage
					var scoped bool
					runtime.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, w graphstore.Writer, keys graphcache.StorageKeys[string], stage graphcache.StorageRowWriter[string, *pb.Vertex]) error {
						if tx, ok := stage.(*graphcache.EdgeContributionDeleteTransaction[string, *pb.Vertex]); ok {
							scoped = tx.UsesPendingContributionAppend()
						}
						return writer(ctx, gen, snap, w, keys, stage)
					}
					response, err := public.DeleteEdgeContributions(ctx, request)
					runtime.tarp.stage = writer
					if err != nil || c2First != scoped {
						t.Fatalf("terminal C2 for expired accepted Source = %v/%v, pending overlap used %t", response, err, scoped)
					}
					check(!c2First, false, true)
					if c2First {
						if requireCommittedOriginSequence(t, executor, addOrigin) != 0 {
							t.Fatal("terminal C2 selected a separate Original")
						}
						repair()
					}
					check(true, false, true)
				}
				if err := assertSelected(old, false, false, false); err != nil {
					t.Fatal(err)
				}
				if otherSeq, residentAfter := requireCommittedOriginSequence(t, executor, otherOrigin), runtime.graph.ResidentEdgeCount(); otherSeq != 0 || residentAfter != resident || executor.publicationFaultCount != 1 {
					t.Fatalf("unrelated Origin = %d, resident Edges = %d (before %d), publication faults = %d", otherSeq, residentAfter, resident, executor.publicationFaultCount)
				}
				if err := executor.ApplyMutation(ctx, other); err != nil || requireCommittedOriginSequence(t, executor, otherOrigin) != 1 || executor.publicationFaultCount != 0 {
					t.Fatalf("independent Original repair = %v", err)
				}
			})
		})
	}
}

func TestCertifiedReceiptOrdinaryPutRetriesAfterDefiniteRefusal(t *testing.T) {
	ctx := t.Context()
	runtime, service := openCertifiedReceiptOrdinaryAddRuntime(t)
	request := &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "a", Head: "b", Weight: 7}}
	previous, _ := runtime.log.LastSeq()
	revision := runtime.GraphStore().CommittedRevision()
	origin := requireCommittedOriginSequence(t, service, runtime.NodeID())
	stage := runtime.tarp.stage
	refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse fresh certified local Put")}
	runtime.tarp.stage = func(ctx context.Context, gen uint64, pin *tarp.Snapshot, w graphstore.Writer,
		keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		if _, ok := writer.(*graphcache.EdgeResetTransaction[string, *pb.Vertex]); !ok {
			t.Fatalf("local certified Put used %T", writer)
		}
		if err := stage(ctx, gen, pin, w, keys, writer); err != nil {
			return err
		}
		return refusal
	}
	response, err := service.Public().PutEdge(ctx, request)
	runtime.tarp.stage = stage
	if response != nil || !errors.Is(err, refusal) || service.pendingLocalMutation != nil ||
		service.publicationFaultCount != 0 || service.receiptCommitFaulted || runtime.GraphStore().CommittedRevision() != revision {
		t.Fatalf("definitely refused Receipt Put = %v/%v, pending Original: %+v", response, err, service.pendingLocalMutation)
	}
	current, err := service.Public().GetEdge(ctx, &pb.GetEdgeRequest{Tail: "a", Head: "b"})
	if err != nil || current.GetEdge().GetWeight() != 5 {
		t.Fatalf("refused Receipt Put changed selected fold: %v/%v", current, err)
	}
	response, err = service.Public().PutEdge(ctx, request)
	if err != nil || response.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		t.Fatalf("fresh Receipt Put retry = %v/%v", response, err)
	}
	if after, _ := runtime.log.LastSeq(); after != previous+1 || requireCommittedOriginSequence(t, service, runtime.NodeID()) != origin+1 {
		t.Fatalf("fresh local Put kept an extra repair write: relay %d -> %d", previous, after)
	}
}

func TestCertifiedReceiptDisjointPutsDuringOrdinaryAddRepair(t *testing.T) {
	for _, tc := range []struct {
		name            string
		local, addFirst bool
	}{
		{name: "local Put selects first", local: true},
		{name: "local Put selects second", local: true, addFirst: true},
		{name: "peer Put selects first"},
		{name: "peer Put selects second", addFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			rt, service := openCertifiedReceiptOrdinaryAddRuntime(t)
			cfg := certifiedReceiptOrdinaryAddConfig(rt.GraphStore().Directory())
			addOrigin, putOrigin, overlapOrigin := hlc.NodeID{0xe1}, hlc.NodeID{0xe2}, hlc.NodeID{0xe3}
			addID := graphcache.ContribID{0xf1}
			wall := rt.clock.Now().WallNs
			add := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: addOrigin[:], Seq: 1, Hlc: newHLC(wall, addOrigin),
				Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
					Edge: &pb.Edge{Tail: "data:a", Head: "data:b", Weight: 3}, ContribId: addID[:],
				}}}}
			refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse fresh Receipt Edge Put")}
			restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Accepted: true, Effective: 8}}, refusal)
			err := retainPeerGraphOriginalForTest(t, service, add)
			restore()
			held := service.provedPeerGraphOwner(addOrigin)
			if !errors.Is(err, refusal) || held == nil {
				t.Fatalf("earlier accepted Add has no exact Original: %v", err)
			}
			original, err := encodeReceiptWALUnion(held.walOp)
			if err != nil {
				t.Fatal(err)
			}

			request := &pb.PutEdgesRequest{Edges: []*pb.Edge{
				{Tail: "x", Head: "y", Weight: 7},
				{Tail: "x", Head: "fresh", Weight: 9},
				{Tail: "x", Head: "expired", Weight: 4, Expiration: timestamppb.New(time.Unix(0, wall).Add(-time.Second))},
			}}
			physical := proto.CloneOf(request)
			for _, edge := range physical.Edges {
				edge.Tail, edge.Head = keyspace.DataPrefix+edge.Tail, keyspace.DataPrefix+edge.Head
			}
			put := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: putOrigin[:], Seq: 1,
				Hlc: newHLC(wall+int64(2*time.Millisecond), putOrigin),
				Op:  &pb.MutationOp{Op: &pb.MutationOp_PutEdges{PutEdges: physical}}}
			if tc.local {
				putOrigin = rt.NodeID()
			}
			apply := func() error {
				t.Helper()
				if !tc.local {
					return service.ApplyMutation(ctx, put)
				}
				response, err := service.Public().PutEdges(ctx, request)
				want := []pb.PutOutcome{pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE, pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE, pb.PutOutcome_PUT_OUTCOME_EXPIRED}
				if err == nil && !slices.Equal(response.GetOutcomes(), want) {
					t.Fatalf("Put response does not preserve accepted positions: %v", response)
				}
				return err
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
			checkCut := func(view *graphstore.ReadView, putStamp hlc.Timestamp, repaired bool) {
				t.Helper()
				selected := putStamp != (hlc.Timestamp{})
				prior := graphstore.EdgeKey[string]{Tail: "data:a", Head: "data:b"}
				source, found, err := rows.GetSource(view.Snapshot, view.Generation, prior, graphstore.SourceID{ContribID: addID})
				if err != nil || found != repaired || found && !source.Equal(graphstore.Source{Weight: 3, HLC: hlcFromProto(add.GetHlc())}) {
					t.Fatalf("selected Add Source = %+v/%t/%v, want selected=%t", source, found, err, repaired)
				}
				at := time.Unix(0, wall)
				addWeight, putWeight := float32(5), float32(2)
				if repaired {
					addWeight = 8
				}
				if selected {
					putWeight = 7
				}
				for _, edge := range []struct {
					key    graphstore.EdgeKey[string]
					weight float32
				}{
					{key: prior, weight: addWeight},
					{key: graphstore.EdgeKey[string]{Tail: "data:x", Head: "data:y"}, weight: putWeight},
				} {
					detail, err := rows.OrderedEdgeAt(ctx, view.Rows(), edge.key, at)
					if err != nil || !detail.Found || detail.Weight != edge.weight {
						t.Fatalf("selected fold %v = %+v/%v, want %g", edge.key, detail, err, edge.weight)
					}
				}
				for _, item := range physical.Edges {
					key := graphstore.EdgeKey[string]{Tail: item.Tail, Head: item.Head}
					source, ok, err := rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{})
					live := selected && item.Expiration == nil
					if err != nil || ok != live || ok && !source.Equal(graphstore.Source{Weight: item.Weight, HLC: putStamp}) {
						t.Fatalf("selected reset %v = %+v/%t/%v, want live=%t", key, source, ok, err, live)
					}
				}
				for _, key := range []string{"data:fresh", "data:expired"} {
					if _, found, err := rows.GetVertexHeader(ctx, view.Snapshot, view.Generation, key); err != nil ||
						found != (selected && key == "data:fresh") {
						t.Fatalf("implicit Vertex %q = %t/%v at selected=%t", key, found, err, selected)
					}
				}
				floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{
					Kind: graphstore.EdgeBarrier, Tail: "data:x", Head: "data:expired",
				})
				if err != nil || found != selected || found && floor.HLC != putStamp {
					t.Fatalf("born-expired Put barrier = %+v/%t/%v, want %v", floor, found, err, putStamp)
				}
			}
			checkSelected := func(stamp hlc.Timestamp, repaired bool) {
				t.Helper()
				if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
					checkCut(view, stamp, repaired)
					_, err := view.Rows().VerifyTopology(ctx)
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			before := requireCommittedOriginSequence(t, service, putOrigin)
			beforeTip, _ := rt.log.LastSeq()
			var attempted bool
			stage := rt.tarp.stage
			rt.tarp.stage = func(ctx context.Context, gen uint64, pin *tarp.Snapshot, w graphstore.Writer,
				keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
			) error {
				attempted = true
				if tx, ok := writer.(*graphcache.EdgeResetTransaction[string, *pb.Vertex]); !ok ||
					!slices.Equal(tx.Result(), []graphcache.PutOutcome{graphcache.PutOutcomeAppliedAndLive, graphcache.PutOutcomeAppliedAndLive, graphcache.PutOutcomeExpired}) {
					t.Fatalf("disjoint mixed Put was not planned by the exact Reset writer: %T", writer)
				}
				if err := stage(ctx, gen, pin, w, keys, writer); err != nil {
					return err
				}
				return refusal
			}
			err = apply()
			rt.tarp.stage = stage
			if tip, _ := rt.log.LastSeq(); !attempted || !errors.Is(err, refusal) || tip != beforeTip ||
				requireCommittedOriginSequence(t, service, putOrigin) != before || service.publicationFaultCount != 1 ||
				service.pendingLocalMutation != nil || service.provedPeerGraphOwner(addOrigin) != held || service.receiptCommitFaulted {
				t.Fatalf("fresh Put did not refuse through staged publication: %v, attempted=%t, faults=%d", err, attempted, service.publicationFaultCount)
			}
			if !tc.local {
				pending := service.pendingMutations[putOrigin][1]
				if pending == nil || pending.applied || pending.faulted || pending.walOp != nil ||
					pending.originProof != nil || !proto.Equal(pending.mutation, put) {
					t.Fatalf("refused Put did not retain only its sender delivery: %+v", pending)
				}
			}
			retained, err := encodeReceiptWALUnion(held.walOp)
			if err != nil || !bytes.Equal(retained, original) {
				t.Fatalf("refused Put changed earlier Add evidence: %v", err)
			}
			checkSelected(hlc.Timestamp{}, false)

			if resp, err := service.Public().PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "a", Head: "x", Weight: 20}}); resp != nil ||
				connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, errPendingGraphFirstEdgeRepair) ||
				service.pendingLocalMutation != nil || service.receiptCommitFaulted {
				t.Fatalf("overlapping local Put acquired publication ownership: %v/%v", resp, err)
			}
			overlap := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: overlapOrigin[:], Seq: 1,
				Hlc: newHLC(service.remoteValidationWall().Add(hlc.DefaultMaxSkew/2).UnixNano(), overlapOrigin),
				Op: &pb.MutationOp{Op: &pb.MutationOp_PutEdge{PutEdge: &pb.PutEdgeRequest{
					Edge: &pb.Edge{Tail: "data:a", Head: "data:x", Weight: 20},
				}}}}
			highWater := rt.ReceiptStats().HighWaterMillis
			if hlcFromProto(overlap.GetHlc()).WallNs/int64(time.Millisecond) <= highWater {
				t.Fatal("overlap fixture would not advance the peer clock")
			}
			if err := service.ApplyMutation(ctx, overlap); connect.CodeOf(err) != connect.CodeUnavailable ||
				!errors.Is(err, errPendingGraphFirstEdgeRepair) ||
				rt.ReceiptStats().HighWaterMillis != highWater || requireCommittedOriginSequence(t, service, overlapOrigin) != 0 {
				t.Fatalf("overlapping Put passed repair admission or persisted its peer clock: %v", err)
			}
			repairAdd := func() {
				t.Helper()
				if err := service.ApplyMutation(ctx, add); err != nil || requireCommittedOriginSequence(t, service, addOrigin) != 1 {
					t.Fatalf("exact Add repair: %v", err)
				}
			}
			if tc.addFirst {
				repairAdd()
				checkSelected(hlc.Timestamp{}, true)
			}
			if err := apply(); err != nil || requireCommittedOriginSequence(t, service, putOrigin) != before+1 {
				t.Fatalf("disjoint Put retry: %v", err)
			}
			entries := mustRetainedPayloads(t, rt.log)
			if len(entries) == 0 {
				t.Fatal("missing selected Put Relay entry")
			}
			last := entries[len(entries)-1]
			effect, ok := last.Op.(*graphPutEffectEnvelope)
			if !ok || !slices.Equal(effect.Accepted, []graphPutAcceptedEffect{
				{Index: 0, Kind: graphPutEffectLive}, {Index: 1, Kind: graphPutEffectLive}, {Index: 2, Kind: graphPutEffectBarrier},
			}) ||
				!tc.local && !proto.Equal(effect.GraphMutation(), put) {
				t.Fatalf("selected Put lost its exact accepted positions or Original: %+v", last)
			}
			stamp := hlcFromProto(effect.GraphMutation().GetHlc())
			checkSelected(stamp, tc.addFirst)
			if !tc.addFirst {
				repairAdd()
			}
			if tip, _ := rt.log.LastSeq(); tip != beforeTip+2 || service.publicationFaultCount != 0 {
				t.Fatal("retry and repair did not select exactly two Relay entries")
			}
			checkSelected(stamp, true)
			checkCut(old, hlc.Timestamp{}, false)
			if err := errors.Join(old.Close(), rt.Close()); err != nil {
				t.Fatal(err)
			}
			reopened, service := reopenCertifiedReceiptOrdinaryAddRuntime(t, cfg, 3)
			rt = reopened
			checkSelected(stamp, true)
			if err := service.ApplyMutation(ctx, add); err != nil {
				t.Fatal(err)
			}
			if !tc.local {
				if err := service.ApplyMutation(ctx, put); err != nil {
					t.Fatal(err)
				}
			}
			if tip, _ := reopened.log.LastSeq(); tip != beforeTip+2 ||
				requireCommittedOriginSequence(t, service, putOrigin) != before+1 {
				t.Fatal("Full reopen or replay changed the selected Origin or Relay")
			}
		})
	}
}

func TestCertifiedOrdinaryAddCancellationBeforeWAL(t *testing.T) {
	for _, profile := range []string{"GraphOnly", "Receipt"} {
		t.Run(profile, func(t *testing.T) {
			ctx := t.Context()
			var rt *ServingRuntime
			var service *Executor
			if profile == "Receipt" {
				rt, service = openCertifiedReceiptOrdinaryAddRuntime(t)
			} else {
				rt, service = openNamespacedStoredPrefixRuntime(t, t.TempDir())
			}
			if !rt.graph.UsesSettledUnprojectedEdgeHeaders() {
				t.Fatal("fixture must own the certified durable cut")
			}
			api := service.Public()
			request := &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: "cancel-tail", Head: "cancel-head", Weight: 7}}
			previous := requireCommittedOriginSequence(t, service, rt.NodeID())
			before, _ := rt.log.LastSeq()
			revision := rt.GraphStore().CommittedRevision()
			attempt, cancel := context.WithCancel(ctx)
			defer cancel()
			service.WithHotPathMetrics(cancelOnBatch{operation: "AddEdges", cancel: cancel})
			response, err := api.AddEdge(attempt, request)
			service.WithHotPathMetrics(noopHotPathMetrics{})
			after, _ := rt.log.LastSeq()
			if response != nil || connect.CodeOf(err) != connect.CodeCanceled || !errors.Is(err, context.Canceled) ||
				after != before || requireCommittedOriginSequence(t, service, rt.NodeID()) != previous ||
				rt.GraphStore().CommittedRevision() != revision || service.pendingLocalMutation != nil ||
				service.publicationFaultCount != 0 || rt.graph.StorageError() != nil {
				t.Fatalf("pre-WAL cancellation = %v/%v; relay %d -> %d; Graph revision %d -> %d",
					response, err, before, after, revision, rt.GraphStore().CommittedRevision())
			}
			for _, key := range []string{"cancel-tail", "cancel-head"} {
				if _, err := api.GetVertex(ctx, &pb.GetVertexRequest{Key: key}); connect.CodeOf(err) != connect.CodeNotFound {
					t.Fatalf("canceled Add left implicit endpoint %q: %v", key, err)
				}
			}
			committing, cancelCommitting := context.WithCancel(ctx)
			defer cancelCommitting()
			stage := rt.tarp.stage
			rt.tarp.stage = func(ctx context.Context, gen uint64, pin *tarp.Snapshot, w graphstore.Writer,
				keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
				err := stage(ctx, gen, pin, w, keys, writer)
				cancelCommitting()
				return err
			}
			response, err = api.AddEdge(committing, request)
			rt.tarp.stage = stage
			after, _ = rt.log.LastSeq()
			if committing.Err() != context.Canceled || err != nil || response.GetEffectiveWeight() != 7 || after != before+1 ||
				requireCommittedOriginSequence(t, service, rt.NodeID()) != previous+1 {
				t.Fatalf("Add canceled after WAL entry = %v/%v; relay %d -> %d", response, err, before, after)
			}
		})
	}
}

func TestCertifiedReceiptPeerOrdinaryAddCancellationKeepsAppliedOriginal(t *testing.T) {
	ctx := t.Context()
	rt, service := openCertifiedReceiptOrdinaryAddRuntime(t)
	oldOrigin, newOrigin, overlapOrigin := hlc.NodeID{0xe1}, hlc.NodeID{0xe2}, hlc.NodeID{0xe3}
	add := func(origin hlc.NodeID, wall time.Time, tail, head string, weight float32, protected bool) *pb.Mutation {
		return &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: origin[:], Seq: 1, Hlc: newHLC(wall.UnixNano(), origin),
			Op: &pb.MutationOp{NoEndpointCreation: protected, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
				Edge: &pb.Edge{Tail: keyspace.DataPrefix + tail, Head: keyspace.DataPrefix + head, Weight: weight},
			}}}}
	}
	original := add(oldOrigin, time.Now(), "a", "b", 3, true)
	refusal := &mutationlog.DefiniteWALAbort{Cause: errors.New("hold the applied peer Add Original")}
	restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Accepted: true, Effective: 8}}, refusal)
	err := retainPeerGraphOriginalForTest(t, service, original)
	restore()
	held := service.provedPeerGraphOwner(oldOrigin)
	if !errors.Is(err, refusal) || held == nil {
		t.Fatalf("fixture did not retain an applied Original: %v", err)
	}
	evidence, err := encodeReceiptWALUnion(held.walOp)
	if err != nil {
		t.Fatal(err)
	}
	priorTip, _ := rt.log.LastSeq()
	priorRevision := rt.GraphStore().CommittedRevision()
	startup := rt.receipt.policy
	startup.ClockHighWater = time.UnixMilli(rt.receipt.store.Stats().HighWaterMillis)
	wall := startup.ClockHighWater.Add(time.Millisecond)
	overlap := add(overlapOrigin, wall, "a", "b", 4, true)
	err = service.ApplyMutation(ctx, overlap)
	blocked := service.pendingMutations[overlapOrigin][1]
	tip, _ := rt.log.LastSeq()
	blockedHighWater, blockedRevision := rt.ReceiptStats().HighWaterMillis, rt.GraphStore().CommittedRevision()
	if connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, errReceiptEdgeAddPreimage) ||
		blockedHighWater != startup.ClockHighWater.UnixMilli() || blockedRevision != priorRevision || tip != priorTip ||
		requireCommittedOriginSequence(t, service, overlapOrigin) != 0 ||
		service.provedPeerGraphOwner(oldOrigin) != held || service.publicationFaultCount != 1 || service.receiptCommitFaulted ||
		blocked == nil || !proto.Equal(blocked.mutation, overlap) || blocked.applied || blocked.faulted || blocked.walOp != nil || blocked.originProof != nil {
		t.Fatalf("overlapping peer Add = %v; clock %d -> %d; revision %d -> %d; relay %d -> %d; pending = %+v",
			err, startup.ClockHighWater.UnixMilli(), blockedHighWater, priorRevision, blockedRevision, priorTip, tip, blocked)
	}

	fresh := add(newOrigin, wall, "fresh-tail", "fresh-head", 7, false)
	attempt, cancel := context.WithCancel(ctx)
	defer cancel()
	store, err := mutationreceipt.NewExternalAdmissionStore(startup, func(ms int64) error {
		err := rt.tarp.advanceReceiptClock(ms)
		if ms == wall.UnixMilli() {
			cancel()
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	rt.receipt.store = store

	err = service.ApplyMutation(attempt, fresh)
	pending := service.pendingMutations[newOrigin][1]
	tip, _ = rt.log.LastSeq()
	revision := rt.GraphStore().CommittedRevision()
	highWater := store.Stats().HighWaterMillis
	// The separate clock write advances the manifest but selects no Graph effect.
	if connect.CodeOf(err) != connect.CodeCanceled || !errors.Is(err, context.Canceled) ||
		highWater != wall.UnixMilli() || pending == nil || !proto.Equal(pending.mutation, fresh) ||
		pending.applied || pending.faulted || pending.walOp != nil || pending.originProof != nil ||
		tip != priorTip || revision != priorRevision+1 ||
		requireCommittedOriginSequence(t, service, newOrigin) != 0 || service.receiptCommitFaulted {
		t.Fatalf("canceled peer Add = %v; relay %d -> %d; revision %d -> %d; clock = %d, pending = %+v",
			err, priorTip, tip, priorRevision, revision, highWater, pending)
	}
	retained, err := encodeReceiptWALUnion(held.walOp)
	if err != nil || !bytes.Equal(evidence, retained) || service.provedPeerGraphOwner(oldOrigin) != held ||
		service.publicationFaultCount != 1 || requireCommittedOriginSequence(t, service, oldOrigin) != 0 {
		t.Fatalf("cancellation changed the earlier repair owner or evidence: %v", err)
	}

	for _, delivery := range []*pb.Mutation{fresh, fresh, original} {
		if err := service.ApplyMutation(ctx, delivery); err != nil {
			t.Fatal(err)
		}
	}
	tip, _ = rt.log.LastSeq()
	got, err := service.Public().GetEdge(ctx, &pb.GetEdgeRequest{Tail: "fresh-tail", Head: "fresh-head"})
	if err != nil || got.GetEdge().GetWeight() != 7 || tip != priorTip+2 || service.pendingCount != 1 ||
		service.publicationFaultCount != 0 || requireCommittedOriginSequence(t, service, newOrigin) != 1 ||
		requireCommittedOriginSequence(t, service, oldOrigin) != 1 {
		t.Fatalf("retry did not publish the two Originals exactly once: %v/%v; relay %d -> %d", got, err, priorTip, tip)
	}
	for i := 0; i < 2; i++ {
		if err := service.ApplyMutation(ctx, overlap); err != nil {
			t.Fatal(err)
		}
	}
	tip, _ = rt.log.LastSeq()
	got, err = service.Public().GetEdge(ctx, &pb.GetEdgeRequest{Tail: "a", Head: "b"})
	if err != nil || got.GetEdge().GetWeight() != 12 || tip != priorTip+3 || service.pendingCount != 0 ||
		requireCommittedOriginSequence(t, service, overlapOrigin) != 1 {
		t.Fatalf("deferred Add did not publish once after repair: %v/%v; relay=%d", got, err, tip)
	}
}

func TestSelectedGraphOnlyUnkeyedAddPublishesSyntheticSourceWithOrigin(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	rt, service := openNamespacedStoredPrefixRuntime(t, dir)
	if !rt.graph.UsesSettledUnprojectedEdgeHeaders() {
		t.Fatal("fixture did not select durable Edge topology")
	}
	public := service.Public()
	local, peer := rt.NodeID(), hlc.NodeID{0xe4}
	beforeLocal := requireCommittedOriginSequence(t, service, local)
	pair := &pb.GetEdgeRequest{Tail: "tail", Head: "head"}
	request := &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: pair.Tail, Head: pair.Head, Weight: 2}}
	refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse the selected unkeyed Append")}
	reject := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Effective: 2, Accepted: true}}, refusal)
	_, err := public.AddEdge(ctx, request)
	reject()
	if !errors.Is(err, refusal) || service.pendingLocalMutation != nil || service.publicationFaultCount != 0 ||
		requireCommittedOriginSequence(t, service, local) != beforeLocal {
		t.Fatalf("definitely refused local implicit Add = %v", err)
	}
	for _, key := range []string{pair.Tail, pair.Head} {
		if _, err := public.GetVertex(ctx, &pb.GetVertexRequest{Key: key}); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("definitely refused Add left endpoint %q: %v", key, err)
		}
	}
	if response, err := public.AddEdge(ctx, request); err != nil || response.GetEffectiveWeight() != 2 ||
		requireCommittedOriginSequence(t, service, local) != beforeLocal+1 {
		t.Fatalf("successful implicit Add = %v/%v", response, err)
	}
	for _, key := range []string{pair.Tail, pair.Head} {
		if _, err := public.GetVertex(ctx, &pb.GetVertexRequest{Key: key}); err != nil {
			t.Fatalf("implicit Add did not publish endpoint %q: %v", key, err)
		}
	}

	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	key := graphstore.EdgeKey[string]{Tail: keyspace.DataPrefix + pair.Tail, Head: keyspace.DataPrefix + pair.Head}
	localID := contribIDFor(local[:], beforeLocal+1, 0)
	peerID := contribIDFor(peer[:], 1, 0)
	check := func(view *graphstore.ReadView, want map[graphcache.ContribID]float32) {
		t.Helper()
		edge, found, err := rows.GetEdge(view.Snapshot, view.Generation, key)
		if err != nil || !found || edge.LastOrdinal != 0 {
			t.Fatalf("stored Edge = %+v/%t/%v, want only identified Sources", edge, found, err)
		}
		got := make(map[graphcache.ContribID]float32)
		err = rows.VisitOrderedEdgeSources(ctx, view, key, edge, func(id graphstore.SourceID, row graphstore.Source) error {
			if id.Ordinal != 0 || id.IsReset() {
				t.Fatalf("unexpected selected Source %v", id)
			}
			got[id.ContribID] = row.Weight
			return nil
		})
		if err != nil || !maps.Equal(got, want) {
			t.Fatalf("stored Sources = %v/%v, want %v", got, err, want)
		}
	}
	localSources := map[graphcache.ContribID]float32{localID: 2}
	allSources := map[graphcache.ContribID]float32{localID: 2, peerID: 7}
	old, err := rt.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	check(old, localSources)
	stamp := rt.clock.Now().WallNs
	mutation := &pb.Mutation{
		Origin: peer[:], Seq: 1, Hlc: newHLC(stamp, peer), NamespaceFormat: keyspace.Version,
		Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
			Edge: &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: 7},
		}}},
	}
	reject = rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Effective: 9, Accepted: true}}, refusal)
	err = service.ApplyMutation(ctx, mutation)
	reject()
	if !errors.Is(err, refusal) || requireCommittedOriginSequence(t, service, peer) != 0 ||
		rt.GraphStore().CommittedRevision() != old.Revision || service.publicationFaultCount != 0 ||
		rt.graph.ResidentEdgeCount() != 0 {
		t.Fatalf("definitely refused peer unkeyed Add changed the published cut: %v", err)
	}
	pending := service.pendingMutations[peer][1]
	if pending == nil || pending.applied || pending.faulted || pending.walOp != nil ||
		pending.originProof != nil || !proto.Equal(pending.mutation, mutation) {
		t.Fatalf("definitely refused peer unkeyed Add did not keep the identical unapplied delivery: %+v", pending)
	}
	if got, err := public.GetEdge(ctx, pair); err != nil || got.GetEdge().GetWeight() != 2 {
		t.Fatalf("refused peer Add changed the visible fold: %v/%v", got, err)
	}
	conflict := proto.CloneOf(mutation)
	conflict.GetOp().GetAddEdge().GetEdge().Weight++
	if err := service.ApplyMutation(ctx, conflict); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("different retry replaced the queued delivery: %v", err)
	}
	if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		check(view, localSources)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := service.ApplyMutation(ctx, mutation); err != nil {
			t.Fatalf("republish peer Add %d: %v", i, err)
		}
	}
	if requireCommittedOriginSequence(t, service, peer) != 1 || rt.graph.ResidentEdgeCount() != 0 {
		t.Fatal("peer Append changed the settled projection or published duplicate progress")
	}
	if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		check(view, allSources)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	check(old, localSources)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, service := openNamespacedStoredPrefixRuntime(t, dir)
	if err := service.ApplyMutation(ctx, mutation); err != nil {
		t.Fatal(err)
	}
	if response, err := service.Public().GetEdge(ctx, pair); err != nil || response.GetEdge().GetWeight() != 9 {
		t.Fatalf("reopened implicitly appended Edge = %v/%v", response, err)
	}
	if requireCommittedOriginSequence(t, service, peer) != 1 || reopened.graph.ResidentEdgeCount() != 0 {
		t.Fatal("reopened graph lost peer progress or source ownership")
	}
	if err := reopened.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		check(view, allSources)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestCertifiedReceiptCleanPeerAddRetainsOnlyTheQueuedDelivery(t *testing.T) {
	ctx := t.Context()
	rt, service := openCertifiedReceiptOrdinaryAddRuntime(t)
	peer, id, other := hlc.NodeID{0xd1}, graphcache.ContribID{0xd2}, graphcache.ContribID{0xd3}
	tail, head := keyspace.DataPrefix+"a", keyspace.DataPrefix+"b"
	mutation := &pb.Mutation{
		NamespaceFormat: keyspace.Version, Origin: peer[:], Seq: 1, Hlc: newHLC(rt.clock.Now().WallNs, peer),
		Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdges{AddEdges: &pb.AddEdgesRequest{
			Edges: []*pb.Edge{
				{Tail: tail, Head: head, Weight: 3},
				{Tail: tail, Head: head, Weight: 99},
				{Tail: tail, Head: head, Weight: -2},
			},
			ContribIds: [][]byte{id[:], id[:], other[:]},
		}}},
	}
	before, _ := rt.log.LastSeq()
	refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse staged Receipt peer Add")}
	restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Accepted: true, Effective: 8}, {Effective: 8}, {Accepted: true, Effective: 6}}, refusal)
	err := service.ApplyMutation(ctx, mutation)
	restore()
	after, _ := rt.log.LastSeq()
	if !errors.Is(err, refusal) || after != before || service.publicationFaultCount != 0 ||
		service.receiptCommitFaulted || rt.graph.ResidentEdgeCount() != 0 ||
		requireCommittedOriginSequence(t, service, peer) != 0 {
		t.Fatalf("definitely refused peer Add changed the selected cut: %v", err)
	}
	pending := service.pendingMutations[peer][1]
	if pending == nil || pending.applied || pending.faulted || pending.walOp != nil ||
		pending.originProof != nil || !proto.Equal(pending.mutation, mutation) {
		t.Fatalf("definitely refused Add did not retain its unapplied delivery: %+v", pending)
	}
	pair := &pb.GetEdgeRequest{Tail: "a", Head: "b"}
	if got, err := service.Public().GetEdge(ctx, pair); err != nil || got.GetEdge().GetWeight() != 5 {
		t.Fatalf("definitely refused Add changed the live weight: %v/%v", got, err)
	}
	for range 2 {
		if err := service.ApplyMutation(ctx, mutation); err != nil {
			t.Fatal(err)
		}
	}
	if requireCommittedOriginSequence(t, service, peer) != 1 || rt.graph.ResidentEdgeCount() != 0 {
		t.Fatal("retry did not settle exactly one peer delivery")
	}
	if got, err := service.Public().GetEdge(ctx, pair); err != nil || got.GetEdge().GetWeight() != 6 {
		t.Fatalf("retry did not publish the exact Source once: %v/%v", got, err)
	}
	entries := mustRetainedPayloads(t, rt.log)
	last := entries[len(entries)-1]
	effect, ok := last.Op.(*graphAddEffectEnvelope)
	if !ok || last.Seq != before+1 || !proto.Equal(effect.GraphMutation(), mutation) ||
		!slices.Equal(effect.AcceptedIndexes, []uint32{0, 2}) {
		t.Fatalf("retry changed the immutable wire slots: %+v", last)
	}
}
