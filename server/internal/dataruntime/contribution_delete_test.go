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
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestReceiptStoredDeletesKeepPendingOrderedEdgePut(t *testing.T) {
	ctx := t.Context()
	cfg := durableRuntimeTestConfig(t.TempDir())
	cfg.NamespaceFormat, cfg.DefaultTTL = keyspace.Version, 0
	cfg.ConfigureGraph = func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
		graph.RetainDanglingEdgeHistory()
		graphcache.EnableStorageKeyPrefixIndex(graph)
		return nil
	}
	seed, setup := openTarpReceiptTestRuntime(t, cfg.Path, cfg, true)
	firstID, secondID := graphcache.ContribID{0x41}, graphcache.ContribID{0x42}
	for _, req := range []*pb.AddEdgeRequest{
		{Edge: &pb.Edge{Tail: "tail", Head: "head", Weight: 2}, ContribId: firstID[:]},
		{Edge: &pb.Edge{Tail: "other-tail", Head: "other-head", Weight: 3}, ContribId: secondID[:]},
		{Edge: &pb.Edge{Tail: "disjoint-tail", Head: "disjoint-head", Weight: 4}, ContribId: firstID[:]},
	} {
		if _, err := setup.Public().AddEdge(ctx, req); err != nil {
			t.Fatal(err)
		}
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	rt, service := openCertifiedReceiptGraph(t, cfg)
	tail, head := keyspace.DataPrefix+"tail", keyspace.DataPrefix+"head"
	putPeer, deletePeer := hlc.NodeID{0x43}, hlc.NodeID{0x44}
	stamp := time.Now()
	put := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: putPeer[:], Seq: 1, Hlc: newHLC(stamp.UnixNano(), putPeer),
		Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_PutEdges{PutEdges: &pb.PutEdgesRequest{Edges: []*pb.Edge{
			{Tail: tail, Head: head, Weight: 5}, {Tail: tail, Head: head, Weight: 7},
		}}}}}
	stage := rt.tarp.stage
	refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse peer Edge Put")}
	rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, writer graphstore.Writer,
		keys graphcache.StorageKeys[string], scope graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		if err := stage(ctx, gen, snap, writer, keys, scope); err != nil {
			return err
		}
		return refusal
	}
	err := retainPeerGraphOriginalForTest(t, service, put)
	rt.tarp.stage = stage
	if !errors.Is(err, refusal) || requireCommittedOriginSequence(t, service, putPeer) != 0 || service.publicationFaultCount != 1 {
		t.Fatalf("pending ordered Put = %v, faults %d", err, service.publicationFaultCount)
	}
	held := service.provedPeerGraphOwner(putPeer)
	if held == nil {
		t.Fatal("test did not retain a proved Put Original")
	}
	original, err := encodeReceiptWALUnion(held.walOp)
	if err != nil {
		t.Fatal(err)
	}
	peerDelete := func(origin hlc.NodeID, stamp time.Time, op *pb.MutationOp) *pb.Mutation {
		return &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: origin[:], Seq: 1,
			Hlc: newHLC(stamp.UnixNano(), origin), TombstoneExpiration: timestamppb.New(stamp.Add(time.Hour)), Op: op}
	}
	pointDelete := func(tail, head string) *pb.MutationOp {
		return &pb.MutationOp{Op: &pb.MutationOp_DeleteEdges{DeleteEdges: &pb.DeleteEdgesRequest{Edges: []*pb.EdgeKey{{Tail: tail, Head: head}}}}}
	}
	contributionPeer := hlc.NodeID{0x45}
	overlaps := []struct {
		name     string
		origin   hlc.NodeID
		op       *pb.MutationOp
		original *pb.Mutation
	}{
		{name: "Edge", origin: deletePeer, op: pointDelete(tail, head)},
		{name: "Contribution", origin: contributionPeer, op: &pb.MutationOp{Op: &pb.MutationOp_DeleteEdgeContributions{
			DeleteEdgeContributions: &pb.DeleteEdgeContributionsRequest{Contributions: []*pb.EdgeContributionKey{
				{Tail: tail, Head: head, ContribId: firstID[:]},
			}},
		}}},
	}
	for i := range overlaps {
		tc := &overlaps[i]
		t.Run(tc.name, func(t *testing.T) {
			at := service.remoteValidationWall().Add(hlc.DefaultMaxSkew / 4)
			request := peerDelete(tc.origin, at, tc.op)
			tc.original = request
			highWater := rt.ReceiptStats().HighWaterMillis
			if at.UnixMilli() <= highWater {
				t.Fatal("refused delivery would not advance the clock")
			}
			tip, _ := rt.log.LastSeq()
			revision := rt.GraphStore().CommittedRevision()
			err := service.ApplyMutation(ctx, request)
			if connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, errPendingGraphFirstEdgeRepair) ||
				requireCommittedOriginSequence(t, service, tc.origin) != 0 {
				t.Fatalf("overlapping peer Delete = %v", err)
			}
			if got := rt.ReceiptStats().HighWaterMillis; got != highWater {
				t.Errorf("refused Delete advanced high-water from %d to %d", highWater, got)
			}
			if after, _ := rt.log.LastSeq(); after != tip || rt.GraphStore().CommittedRevision() != revision ||
				service.publicationFaultCount != 1 || service.provedPeerGraphOwner(putPeer) != held || service.receiptCommitFaulted {
				t.Errorf("refused Delete changed the selected cut or earlier Put custody")
			}
			pending := service.pendingMutations[tc.origin][1]
			if pending == nil || pending.applied || pending.walOp != nil || pending.originProof != nil || !proto.Equal(pending.mutation, request) {
				t.Errorf("refused Delete did not retain only its sender delivery: %+v", pending)
			}
			retained, err := encodeReceiptWALUnion(held.walOp)
			if err != nil || !bytes.Equal(retained, original) {
				t.Errorf("refused Delete changed the exact Put Original: %v", err)
			}
		})
	}
	if _, err := service.Public().DeleteEdge(ctx, &pb.DeleteEdgeRequest{Tail: "tail", Head: "head"}); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("overlapping local Delete = %v", err)
	}
	before := service.LocalSeq(cfg.NodeID)
	out, err := service.Public().DeleteEdgeContribution(ctx, &pb.DeleteEdgeContributionRequest{
		Tail: "other-tail", Head: "other-head", ContribId: secondID[:],
	})
	if err != nil || !out.GetExisted() || service.LocalSeq(cfg.NodeID) != before+1 || service.publicationFaultCount != 1 || service.receiptCommitFaulted {
		t.Fatalf("disjoint Contribution Delete = %v, %v, faults %d", out, err, service.publicationFaultCount)
	}
	disjointPeer := hlc.NodeID{0x46}
	disjoint := peerDelete(disjointPeer, service.remoteValidationWall().Add(hlc.DefaultMaxSkew/4),
		pointDelete(keyspace.DataPrefix+"disjoint-tail", keyspace.DataPrefix+"disjoint-head"))
	if err := service.ApplyMutation(ctx, disjoint); err != nil || requireCommittedOriginSequence(t, service, disjointPeer) != 1 ||
		service.publicationFaultCount != 1 || rt.ReceiptStats().HighWaterMillis < hlcFromProto(disjoint.GetHlc()).WallNs/int64(time.Millisecond) {
		t.Fatalf("disjoint peer Delete failed while the Put waited: %v", err)
	}
	if err := service.ApplyMutation(ctx, put); err != nil || requireCommittedOriginSequence(t, service, putPeer) != 1 {
		t.Fatalf("original peer Put repair = %v", err)
	}
	for _, tc := range overlaps {
		if err := service.ApplyMutation(ctx, tc.original); err != nil || requireCommittedOriginSequence(t, service, tc.origin) != 1 {
			t.Fatalf("original overlapping peer %s Delete retry = %v", tc.name, err)
		}
		tip, _ := rt.log.LastSeq()
		err := service.ApplyMutation(ctx, tc.original)
		if got, _ := rt.log.LastSeq(); err != nil || got != tip {
			t.Fatalf("replayed peer %s Delete changed the relay at %d: %v", tc.name, got, err)
		}
	}
	for _, key := range []*pb.GetEdgeRequest{
		{Tail: "tail", Head: "head"}, {Tail: "other-tail", Head: "other-head"}, {Tail: "disjoint-tail", Head: "disjoint-head"},
	} {
		if _, err := service.Public().GetEdge(ctx, key); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("accepted Delete did not retire Edge %v: %v", key, err)
		}
	}
}

func TestStoredContributionDeleteWALFailureAndRetry(t *testing.T) {
	for _, test := range []struct {
		name    string
		outcome tarp.Outcome
	}{{"definite rejection", tarp.NotApplied}, {"unknown commit", tarp.Unknown}} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			runtime, executor := newStagedGraphFirstVertexRuntime(t, dir)
			executor.WithTombstoneTTL(time.Hour)
			target := seedStoredContributionDelete(t, executor)
			origin := runtime.clock.NodeID()
			before := executor.LocalSeq(origin)
			request := &pb.DeleteEdgeContributionsRequest{Contributions: []*pb.EdgeContributionKey{target, target}}
			injected := &tarp.OpError{Operation: "apply", Phase: "publish", Outcome: test.outcome, Err: errors.New("injected contribution Delete WAL failure")}
			restore := failStoredContributionDeleteStage(t, runtime, injected)
			if _, err := executor.DeleteEdgeContributions(t.Context(), request); connect.CodeOf(err) != connect.CodeUnavailable {
				t.Fatalf("failed local contribution Delete = %v", err)
			}
			restore()
			if got := executor.LocalSeq(origin); got != before || executor.pendingLocalMutation != nil {
				t.Fatalf("failed local stage advanced origin to %d or retained a graph-first pending effect", got)
			}
			assertStoredContributionWeight(t, runtime, 5)
			if test.outcome == tarp.Unknown {
				if _, err := executor.DeleteEdgeContributions(t.Context(), request); connect.CodeOf(err) != connect.CodeFailedPrecondition || !executor.receiptCommitFaulted {
					t.Fatalf("unknown WAL failure allowed a second attempt: %v, faulted=%t", err, executor.receiptCommitFaulted)
				}
				return
			}
			response, err := executor.DeleteEdgeContributions(t.Context(), request)
			if err != nil || response.GetDeleted() != 1 || !slices.Equal(response.GetExisted(), []bool{true, false}) {
				t.Fatalf("retried local contribution Delete = %v, %v", response, err)
			}
			assertStoredContributionWeight(t, runtime, 3)
			if err := runtime.Close(); err != nil {
				t.Fatal(err)
			}
			runtime, executor = newStagedGraphFirstVertexRuntime(t, dir)
			if got := executor.LocalSeq(origin); got != before+1 {
				t.Fatalf("restored local origin = %d, want %d", got, before+1)
			}
			assertStoredContributionWeight(t, runtime, 3)
		})
	}
}

func TestStoredReplicatedContributionDeleteWALFailureAndNoOp(t *testing.T) {
	dir := t.TempDir()
	runtime, executor := newStagedGraphFirstVertexRuntime(t, dir)
	executor.WithTombstoneTTL(time.Hour)
	target := seedStoredContributionDelete(t, executor)
	stamp := time.Now()
	peer := hlc.NodeID{0x91}
	mutation := &pb.Mutation{
		Origin: peer[:], Seq: 1, Hlc: newHLC(stamp.UnixNano(), peer),
		TombstoneExpiration: timestamppb.New(stamp.Add(time.Hour)),
		Op: &pb.MutationOp{Op: &pb.MutationOp_DeleteEdgeContribution{DeleteEdgeContribution: &pb.DeleteEdgeContributionRequest{
			Tail: target.GetTail(), Head: target.GetHead(), ContribId: target.GetContribId(),
		}}},
	}
	injected := &tarp.OpError{Operation: "apply", Phase: "publish", Outcome: tarp.NotApplied, Err: errors.New("injected peer Delete WAL rejection")}
	restore := failStoredContributionDeleteStage(t, runtime, injected)
	if err := executor.ApplyMutation(t.Context(), mutation); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("failed peer contribution Delete = %v", err)
	}
	restore()
	if pending := executor.pendingMutations[peer][1]; pending == nil || pending.applied || pending.walOp != nil || executor.LocalSeq(peer) != 0 {
		t.Fatalf("definite peer failure retained an applied stage: %v", pending)
	}
	assertStoredContributionWeight(t, runtime, 5)
	if err := executor.ApplyMutation(t.Context(), mutation); err != nil {
		t.Fatalf("retried peer contribution Delete = %v", err)
	}
	assertStoredContributionWeight(t, runtime, 3)
	// A different origin's earlier contribution Delete has no accepted graph
	// effect. Its sequenced envelope still advances that origin durably.
	delayed := hlc.NodeID{0x92}
	older := stamp.Add(-time.Second)
	noOp := &pb.Mutation{
		Origin: delayed[:], Seq: 1, Hlc: newHLC(older.UnixNano(), delayed),
		TombstoneExpiration: timestamppb.New(older.Add(time.Hour)),
		Op: &pb.MutationOp{Op: &pb.MutationOp_DeleteEdgeContributions{DeleteEdgeContributions: &pb.DeleteEdgeContributionsRequest{
			Contributions: []*pb.EdgeContributionKey{target},
		}}},
	}
	if err := executor.ApplyMutation(t.Context(), noOp); err != nil {
		t.Fatalf("peer no-op contribution Delete = %v", err)
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	runtime, executor = newStagedGraphFirstVertexRuntime(t, dir)
	if first, second := executor.LocalSeq(peer), executor.LocalSeq(delayed); first != 1 || second != 1 {
		t.Fatalf("restored peer frontiers = %d, %d", first, second)
	}
	assertStoredContributionWeight(t, runtime, 3)
}

func TestStoredContributionDeleteKeepsAppliedPeerEffectDuringRepair(t *testing.T) {
	runtime, executor := newStagedGraphFirstVertexRuntime(t, t.TempDir())
	executor.WithTombstoneTTL(time.Hour)
	seedStoredContributionDelete(t, executor)
	pendingID := graphcache.ContribID{0x83}
	peer := hlc.NodeID{0x94}
	now := time.Now()
	mutation := &pb.Mutation{Origin: peer[:], Seq: 1, Hlc: newHLC(now.UnixNano(), peer), Op: &pb.MutationOp{
		Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
			Edge:      &pb.Edge{Tail: "tail", Head: "head", Weight: 7, Expiration: timestamppb.New(now.Add(time.Hour))},
			ContribId: pendingID[:],
		}},
	}}
	original := runtime.tarp.stage
	runtime.tarp.stage = func(context.Context, uint64, *tarp.Snapshot, graphstore.Writer, graphcache.StorageKeys[string], graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		return &tarp.OpError{Operation: "apply", Phase: "publish", Outcome: tarp.NotApplied, Err: errors.New("injected peer Add WAL rejection")}
	}
	if err := executor.ApplyMutation(t.Context(), mutation); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("failed peer Add = %v", err)
	}
	runtime.tarp.stage = original
	pending := executor.pendingMutations[peer][1]
	if pending == nil || !pending.applied || pending.walOp == nil || executor.LocalSeq(peer) != 0 {
		t.Fatalf("peer Add did not leave an applied pending effect: %v", pending)
	}
	assertStoredContributionWeight(t, runtime, 12)
	response, err := executor.DeleteEdgeContribution(t.Context(), &pb.DeleteEdgeContributionRequest{
		Tail: "tail", Head: "head", ContribId: pendingID[:],
	})
	if err != nil || !response.GetExisted() || executor.LocalSeq(peer) != 0 {
		t.Fatalf("Delete missed the pending applied source: %v, %v", response, err)
	}
	if err := executor.ApplyMutation(t.Context(), mutation); err != nil {
		t.Fatalf("repair of the exact older Add = %v", err)
	}
	if executor.LocalSeq(peer) != 1 || executor.publicationFaultCount != 0 {
		t.Fatal("original peer sequence did not repair")
	}
	assertStoredContributionWeight(t, runtime, 5)
}

func seedStoredContributionDelete(t *testing.T, executor *Executor) *pb.EdgeContributionKey {
	t.Helper()
	target, other := graphcache.ContribID{0x81}, graphcache.ContribID{0x82}
	expiration := timestamppb.New(time.Now().Add(time.Hour))
	_, err := executor.AddEdges(t.Context(), &pb.AddEdgesRequest{
		Edges: []*pb.Edge{
			{Tail: "tail", Head: "head", Weight: 2, Expiration: expiration},
			{Tail: "tail", Head: "head", Weight: 3, Expiration: expiration},
		},
		ContribIds: [][]byte{target[:], other[:]},
	})
	if err != nil {
		t.Fatal(err)
	}
	return &pb.EdgeContributionKey{Tail: "tail", Head: "head", ContribId: target[:]}
}

func assertStoredContributionWeight(t *testing.T, runtime *ServingRuntime, expected float32) {
	t.Helper()
	if weight, found := runtime.graph.GetWeight("tail", "head"); !found || weight != expected {
		t.Fatalf("tail -> head = %v (found %t), want %v", weight, found, expected)
	}
}

func failStoredContributionDeleteStage(t *testing.T, runtime *ServingRuntime, failure error) func() {
	t.Helper()
	original := runtime.tarp.stage
	runtime.tarp.stage = func(ctx context.Context, gen uint64, snapshot *tarp.Snapshot, batch graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		if _, ok := writer.(*graphcache.EdgeContributionDeleteTransaction[string, *pb.Vertex]); !ok {
			t.Fatal("contribution Delete bypassed its staged WAL writer")
		}
		if err := original(ctx, gen, snapshot, batch, keys, writer); err != nil {
			return err
		}
		return failure
	}
	return func() { runtime.tarp.stage = original }
}

func TestStoredEdgeDeleteRollsBackAndRetriesThroughThePublicAndPeerPaths(t *testing.T) {
	for _, peer := range []bool{false, true} {
		name := "local"
		if peer {
			name = "peer"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			runtime, executor := newStagedGraphFirstVertexRuntime(t, dir)
			executor.WithTombstoneTTL(time.Hour)
			target := seedStoredContributionDelete(t, executor)
			now := time.Now()
			origin := runtime.clock.NodeID()
			if peer {
				origin = hlc.NodeID{0x95}
			}
			seq := executor.LocalSeq(origin)
			key := &pb.EdgeKey{Tail: target.Tail, Head: target.Head}
			request := &pb.DeleteEdgesRequest{Edges: []*pb.EdgeKey{key, key}}
			m := &pb.Mutation{Origin: origin[:], Seq: seq + 1, Hlc: newHLC(now.UnixNano(), origin), TombstoneExpiration: timestamppb.New(now.Add(time.Hour)), Op: &pb.MutationOp{Op: &pb.MutationOp_DeleteEdges{DeleteEdges: request}}}
			apply := func() error {
				if peer {
					return executor.ApplyMutation(t.Context(), m)
				}
				res, err := executor.DeleteEdges(t.Context(), request)
				if err == nil && (res.GetDeleted() != 1 || !slices.Equal(res.GetExisted(), []bool{true, false})) {
					t.Fatalf("local DeleteEdges returned %v", res)
				}
				return err
			}
			original := runtime.tarp.stage
			runtime.tarp.stage = func(ctx context.Context, gen uint64, s *tarp.Snapshot, b graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
				if _, ok := writer.(*graphcache.EdgeDeleteTransaction[string, *pb.Vertex]); !ok {
					t.Fatal("exact Edge Delete bypassed its staged WAL writer")
				}
				if err := original(ctx, gen, s, b, keys, writer); err != nil {
					return err
				}
				return &tarp.OpError{Operation: "apply", Phase: "publish", Outcome: tarp.NotApplied, Err: errors.New("injected source edit rejection")}
			}
			if err := apply(); connect.CodeOf(err) != connect.CodeUnavailable {
				t.Fatalf("rejection: %v", err)
			}
			runtime.tarp.stage = original
			assertStoredContributionWeight(t, runtime, 5)
			if got := executor.LocalSeq(origin); got != seq {
				t.Fatalf("rejection advanced origin from %d to %d", seq, got)
			}
			if err := apply(); err != nil {
				t.Fatal(err)
			}
			if err := runtime.Close(); err != nil {
				t.Fatal(err)
			}
			runtime, executor = newStagedGraphFirstVertexRuntime(t, dir)
			if got := executor.LocalSeq(origin); got != seq+1 {
				t.Fatalf("reopened origin=%d, want %d", got, seq+1)
			}
			if _, found := runtime.graph.GetWeight(key.Tail, key.Head); found {
				t.Fatal("restored deleted edge")
			}
		})
	}
}

func TestFloorFreeExactEdgeDeleteFromDurableTopology(t *testing.T) {
	for _, tc := range []struct {
		name  string
		peer  bool
		dirty bool
	}{
		{name: "public"},
		{name: "peer", peer: true},
		{name: "public with unrelated retained WAL", dirty: true},
		{name: "peer with unrelated retained WAL", peer: true, dirty: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, dir := t.Context(), t.TempDir()
			rt, executor := openNamespacedStoredPrefixRuntime(t, dir)
			executor.WithTombstoneTTL(time.Hour)
			tombstoned := &pb.EdgeKey{Tail: "tail", Head: "tombstoned"}
			barrier := &pb.EdgeKey{Tail: "tail", Head: "barrier"}
			if _, err := executor.Public().DeleteEdge(ctx, &pb.DeleteEdgeRequest{Tail: tombstoned.GetTail(), Head: tombstoned.GetHead()}); err != nil {
				t.Fatal(err)
			}
			if _, err := executor.Public().AddEdge(ctx, &pb.AddEdgeRequest{
				Edge: &pb.Edge{Tail: tombstoned.GetTail(), Head: tombstoned.GetHead(), Weight: 2},
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := executor.Public().PutEdge(ctx, &pb.PutEdgeRequest{
				Edge: &pb.Edge{Tail: barrier.GetTail(), Head: barrier.GetHead(), Weight: 3, Expiration: timestamppb.New(time.Now().Add(-time.Minute))},
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := executor.Public().AddEdge(ctx, &pb.AddEdgeRequest{
				Edge: &pb.Edge{Tail: barrier.GetTail(), Head: barrier.GetHead(), Weight: 3},
			}); err != nil {
				t.Fatal(err)
			}
			if err := rt.Close(); err != nil {
				t.Fatal(err)
			}
			rt, executor = openNamespacedStoredPrefixRuntime(t, dir)
			if !rt.graph.UsesSettledUnprojectedEdgeHeaders() {
				t.Fatal("normalized reopen did not elect durable Edge topology")
			}
			executor.WithTombstoneTTL(0)
			rows, err := diskRows()
			if err != nil {
				t.Fatal(err)
			}
			old, err := rt.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			tombstonedKey := graphstore.EdgeKey[string]{Tail: "data:tail", Head: "data:tombstoned"}
			barrierKey := graphstore.EdgeKey[string]{Tail: "data:tail", Head: "data:barrier"}
			d4, err := rows.ReadEdgeCausalFloors(ctx, old.Rows(), tombstonedKey)
			if err != nil || d4.Tombstone.HLC == (hlc.Timestamp{}) {
				t.Fatalf("fixture D4 = %+v/%v", d4, err)
			}
			d3, err := rows.ReadEdgeCausalFloors(ctx, old.Rows(), barrierKey)
			if err != nil || d3.Barrier == (hlc.Timestamp{}) {
				t.Fatalf("fixture D3 = %+v/%v", d3, err)
			}
			check := func(view *graphstore.ReadView, present bool) {
				t.Helper()
				for key, want := range map[graphstore.EdgeKey[string]]graphstore.EdgeCausalFloors{tombstonedKey: d4, barrierKey: d3} {
					if !present {
						want.Barrier = hlc.Timestamp{}
					}
					got, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), key)
					if err != nil || got.Barrier != want.Barrier || got.Tombstone.HLC != want.Tombstone.HLC ||
						!got.Tombstone.Expiration.Equal(want.Tombstone.Expiration) {
						t.Fatalf("floor-free Edge Delete for %v = %+v/%v, want %+v", key, got, err, want)
					}
					if present {
						if _, found, err := rows.GetEdge(view.Snapshot, view.Generation, key); err != nil || !found {
							t.Fatalf("original Edge %v = %t/%v", key, found, err)
						}
					} else if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, key); err != nil {
						t.Fatal(err)
					}
				}
			}
			original := rt.tarp.stage
			t.Cleanup(func() { rt.tarp.stage = original })
			refused := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("injected WAL refusal")}
			unrelated := hlc.NodeID{13}
			pending := &pb.Mutation{
				NamespaceFormat: keyspace.Version, Origin: unrelated[:], Seq: 1,
				Hlc: newHLC(rt.clock.Now().WallNs, unrelated),
				Op: &pb.MutationOp{Op: &pb.MutationOp_PutEdge{PutEdge: &pb.PutEdgeRequest{
					Edge: &pb.Edge{Tail: "data:unrelated", Head: "data:unrelated", Weight: 7},
				}}},
			}
			if tc.dirty {
				rt.tarp.stage = func(context.Context, uint64, *tarp.Snapshot, graphstore.Writer, graphcache.StorageKeys[string], graphcache.StorageRowWriter[string, *pb.Vertex]) error {
					return refused
				}
				if err := executor.ApplyMutation(ctx, pending); !errors.Is(err, refused) || requireCommittedOriginSequence(t, executor, unrelated) != 0 {
					t.Fatalf("unrelated peer WAL = %v, frontier %d", err, requireCommittedOriginSequence(t, executor, unrelated))
				}
			}
			origin := rt.NodeID()
			request := &pb.DeleteEdgesRequest{Edges: []*pb.EdgeKey{tombstoned, barrier, tombstoned}}
			apply := func() error {
				response, err := executor.Public().DeleteEdges(ctx, request)
				if err == nil && (response.GetDeleted() != 2 || !slices.Equal(response.GetExisted(), []bool{true, true, false})) {
					t.Fatalf("floor-free Delete outcomes = %+v", response)
				}
				return err
			}
			if tc.peer {
				origin = hlc.NodeID{14}
				mutation := &pb.Mutation{
					NamespaceFormat: keyspace.Version, Origin: origin[:], Seq: 1,
					Hlc: newHLC(rt.clock.Now().WallNs, origin),
					Op: &pb.MutationOp{Op: &pb.MutationOp_DeleteEdges{DeleteEdges: &pb.DeleteEdgesRequest{
						Edges: []*pb.EdgeKey{
							{Tail: tombstonedKey.Tail, Head: tombstonedKey.Head},
							{Tail: barrierKey.Tail, Head: barrierKey.Head},
							{Tail: tombstonedKey.Tail, Head: tombstonedKey.Head},
						},
					}}},
				}
				apply = func() error { return executor.ApplyMutation(ctx, mutation) }
			}
			seq := requireCommittedOriginSequence(t, executor, origin)
			rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, w graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
				if _, ok := writer.(*graphcache.EdgeDeleteTransaction[string, *pb.Vertex]); !ok {
					t.Fatalf("floor-free Edge Delete used writer %T", writer)
				}
				if err := original(ctx, gen, snap, w, keys, writer); err != nil {
					return err
				}
				return refused
			}
			if err := apply(); !errors.Is(err, refused) || requireCommittedOriginSequence(t, executor, origin) != seq {
				t.Fatalf("rejected Edge Delete = %v, frontier %d/%d", err, requireCommittedOriginSequence(t, executor, origin), seq)
			}
			rt.tarp.stage = original
			if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error { check(view, true); return nil }); err != nil {
				t.Fatal(err)
			}
			if err := apply(); err != nil || requireCommittedOriginSequence(t, executor, origin) != seq+1 || requireCommittedOriginSequence(t, executor, unrelated) != 0 {
				t.Fatalf("retried Edge Delete = %v, frontiers %d/%d", err, requireCommittedOriginSequence(t, executor, origin), requireCommittedOriginSequence(t, executor, unrelated))
			}
			if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error { check(view, false); return nil }); err != nil {
				t.Fatal(err)
			}
			check(old, true)
			if tc.dirty {
				if err := executor.ApplyMutation(ctx, pending); err != nil || requireCommittedOriginSequence(t, executor, unrelated) != 1 {
					t.Fatalf("original unrelated WAL retry = %v, frontier %d", err, requireCommittedOriginSequence(t, executor, unrelated))
				}
			}
		})
	}
}

func TestDirtyLocalContributionDeleteDoesNotPublishPendingPeerSource(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	runtime, executor := newStagedGraphFirstVertexRuntime(t, dir)
	executor.WithTombstoneTTL(time.Hour)
	const tail, head = "tail", "head"
	target := graphcache.ContribID{0x81}
	if _, err := executor.AddEdge(ctx, &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: tail, Head: head, Weight: 2}, ContribId: target[:]}); err != nil {
		t.Fatal(err)
	}
	peer, addID := hlc.NodeID{0x94}, graphcache.ContribID{0x83}
	stamp := time.Now()
	mutation := &pb.Mutation{Origin: peer[:], Seq: 1, Hlc: newHLC(stamp.UnixNano(), peer), Op: &pb.MutationOp{
		Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
			Edge: &pb.Edge{Tail: tail, Head: head, Weight: 7}, ContribId: addID[:],
		}},
	}}
	original := runtime.tarp.stage
	rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject peer Add WAL")}
	runtime.tarp.stage = func(context.Context, uint64, *tarp.Snapshot, graphstore.Writer, graphcache.StorageKeys[string], graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		return rejected
	}
	err := executor.ApplyMutation(ctx, mutation)
	runtime.tarp.stage = original
	if !errors.Is(err, rejected) || executor.LocalSeq(peer) != 0 {
		t.Fatalf("peer Add was not retained applied after rejection: %v", err)
	}
	assertStoredContributionWeight(t, runtime, 9)
	local := runtime.NodeID()
	before := executor.LocalSeq(local)
	deleted, err := executor.DeleteEdgeContribution(ctx, &pb.DeleteEdgeContributionRequest{Tail: tail, Head: head, ContribId: target[:]})
	if err != nil || !deleted.GetExisted() || executor.LocalSeq(peer) != 0 || executor.LocalSeq(local) != before+1 {
		t.Fatalf("independent local point Delete = %v/%v, frontiers %d/%d", deleted, err, executor.LocalSeq(peer), executor.LocalSeq(local))
	}
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	edge := graphstore.EdgeKey[string]{Tail: tail, Head: head}
	if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{
			Kind: graphstore.ContributionTombstone, Tail: tail, Head: head, ContribID: target,
		})
		if err != nil || !found || floor.HLC.NodeID != local || !floor.Expiration.After(stamp) {
			t.Fatalf("original local Source D4 = %+v/%t/%v", floor, found, err)
		}
		return rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, edge)
	}); err != nil {
		t.Fatalf("terminal local point Delete selected a foreign Source or Edge header: %v", err)
	}
	assertStoredContributionWeight(t, runtime, 7)
	if err := executor.ApplyMutation(ctx, mutation); err != nil || executor.LocalSeq(peer) != 1 {
		t.Fatalf("original Add repair = %v, origin %d", err, executor.LocalSeq(peer))
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	runtime, executor = newStagedGraphFirstVertexRuntime(t, dir)
	assertStoredContributionWeight(t, runtime, 7)
	if executor.LocalSeq(peer) != 1 || executor.LocalSeq(local) != before+1 {
		t.Fatalf("reopened frontiers %d/%d", executor.LocalSeq(peer), executor.LocalSeq(local))
	}
}

func TestDisjointContributionDeleteStageKeepsUnrelatedGraphOwner(t *testing.T) {
	ctx := t.Context()
	runtime, executor := newStagedGraphFirstVertexRuntime(t, t.TempDir())
	executor.WithTombstoneTTL(time.Hour)
	target := seedStoredContributionDelete(t, executor)
	add := func(id graphcache.ContribID, weight float32) *pb.AddEdgeRequest {
		return &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: "other-tail", Head: "other-head", Weight: weight}, ContribId: id[:]}
	}
	if _, err := executor.AddEdge(ctx, add(graphcache.ContribID{1}, 7)); err != nil {
		t.Fatal(err)
	}
	peer := hlc.NodeID{0xa5}
	mutation := &pb.Mutation{Origin: peer[:], Seq: 1, Hlc: newHLC(time.Now().UnixNano(), peer), Op: &pb.MutationOp{
		Op: &pb.MutationOp_AddEdge{AddEdge: add(graphcache.ContribID{2}, 9)},
	}}
	original := runtime.tarp.stage
	refused := &tarp.OpError{Operation: "apply", Phase: "publish", Outcome: tarp.NotApplied, Err: errors.New("injected Add WAL rejection")}
	runtime.tarp.stage = func(context.Context, uint64, *tarp.Snapshot, graphstore.Writer, graphcache.StorageKeys[string], graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		return refused
	}
	err := executor.ApplyMutation(ctx, mutation)
	runtime.tarp.stage = original
	if !errors.Is(err, refused) || executor.LocalSeq(peer) != 0 {
		t.Fatalf("peer Add did not retain a graph fault: %v", err)
	}

	request := &pb.DeleteEdgeContributionsRequest{Contributions: []*pb.EdgeContributionKey{target, target}}
	op := &pb.MutationOp{Op: &pb.MutationOp_DeleteEdgeContributions{DeleteEdgeContributions: request}}
	keys, err := edgeContributionKeysFromWire(request.GetContributions())
	if err != nil {
		t.Fatal(err)
	}
	local := runtime.NodeID()
	before := executor.LocalSeq(local)
	stagedDelete := func() ([]bool, int32, error) {
		executor.replicationCutMu.Lock()
		defer executor.replicationCutMu.Unlock()
		if err := executor.prepareLocalMutationLocked(); err != nil {
			return nil, 0, err
		}
		owner := executor.provedPeerGraphOwner(peer)
		if owner == nil || executor.publicationFaultCount != 1 || !executor.canStageContributionDeleteLocked(keys, contributionDeleteAny) {
			t.Fatal("complete disjoint peer fault did not qualify the stage")
		}
		if executor.canStageContributionDeleteLocked([]graphcache.EdgeContributionKey[string]{{Tail: "other-tail", Head: target.GetHead()}}, contributionDeleteAny) {
			t.Fatal("shared endpoint qualified as disjoint")
		}
		delete(executor.pendingGraphOwners, peer)
		incomplete := executor.canStageContributionDeleteLocked(keys, contributionDeleteAny)
		executor.pendingGraphOwners[peer] = owner
		if incomplete {
			t.Fatal("missing exact fault owner fell back to the delivery queue")
		}
		if executor.storedContributionDeleteGraphLocked(keys) != nil {
			t.Fatal("legacy full-resident runtime unexpectedly entered the dirty staging route")
		}
		stamp, expiration, err := executor.sampleDeleteStamp()
		if err != nil {
			return nil, 0, err
		}
		if err := executor.preflightLocalGraphDeleteLocked(op, stamp, expiration); err != nil {
			return nil, 0, err
		}
		return executor.commitLocalStoredDelete(ctx, runtime.graph, op, stamp, expiration)
	}
	rejected := &tarp.OpError{Operation: "apply", Phase: "publish", Outcome: tarp.NotApplied, Err: errors.New("injected C2 WAL rejection")}
	restore := failStoredContributionDeleteStage(t, runtime, rejected)
	if _, _, err := stagedDelete(); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("definite rejection from disjoint C2 stage = %v", err)
	}
	restore()
	assertStoredContributionWeight(t, runtime, 5)
	if executor.LocalSeq(local) != before || executor.publicationFaultCount != 1 || executor.pendingLocalMutation != nil {
		t.Fatal("definite C2 refusal changed a publication frontier")
	}
	existed, deleted, err := stagedDelete()
	if err != nil || deleted != 1 || !slices.Equal(existed, []bool{true, false}) {
		t.Fatalf("disjoint stage = %v/%d/%v", existed, deleted, err)
	}
	if executor.LocalSeq(local) != before+1 || executor.LocalSeq(peer) != 0 || executor.publicationFaultCount != 1 {
		t.Fatal("selected C2 changed the unrelated owner's frontier")
	}
	assertStoredContributionWeight(t, runtime, 3)
	if err := executor.ApplyMutation(ctx, mutation); err != nil {
		t.Fatal(err)
	}
	if executor.LocalSeq(peer) != 1 || executor.publicationFaultCount != 0 {
		t.Fatal("original peer Add failed to repair")
	}
	if weight, found := runtime.graph.GetWeight("other-tail", "other-head"); !found || weight != 16 {
		t.Fatalf("repaired peer Add weight = %v/%t", weight, found)
	}
}

func TestGraphOnlyMissingContributionDeleteOverPendingVertexPut(t *testing.T) {
	for _, tc := range []struct {
		name           string
		peer, putFirst bool
	}{
		{name: "local Delete first"},
		{name: "local Put first", putFirst: true},
		{name: "peer Delete first", peer: true},
		{name: "peer Put first", peer: true, putFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, dir := t.Context(), t.TempDir()
			rt := openDurableD3SnapshotTestRuntime(t, dir, 1)
			s := rt.Executor().WithTombstoneTTL(time.Hour)
			const tail, head = "tail", "missing"
			pair := graphstore.EdgeKey[string]{Tail: keyspace.DataPrefix + tail, Head: keyspace.DataPrefix + head}
			id := graphcache.ContribID{4}
			now := time.Now()
			if _, err := s.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
				Key: tail, Value: &pb.Vertex_String_{String_: "selected"}, Expiration: timestamppb.New(now.Add(time.Hour)),
			}}); err != nil {
				t.Fatal(err)
			}
			if !s.hasCertifiedGraphOnlyVertexOwner(rt.graph) {
				t.Fatal("missing pair must be on the certified native cut")
			}
			rows, err := diskRows()
			if err != nil {
				t.Fatal(err)
			}
			floorKey := graphstore.FloorKey[string]{Kind: graphstore.ContributionTombstone, Tail: pair.Tail, Head: pair.Head, ContribID: id}
			check := func(view *graphstore.ReadView, value string, wantFloor graphstore.Floor) {
				t.Helper()
				row, found, err := rows.GetVertex(view.Snapshot, view.Generation, pair.Tail)
				if err != nil || !found || row.Value.GetString_() != value {
					t.Fatalf("selected Vertex = %+v/%t/%v, want %q", row, found, err, value)
				}
				if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, pair); err != nil {
					t.Fatal(err)
				}
				floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, floorKey)
				if err != nil || found != (wantFloor.HLC != (hlc.Timestamp{})) || floor.HLC != wantFloor.HLC || !floor.Expiration.Equal(wantFloor.Expiration) {
					t.Fatalf("selected C2 floor = %+v/%t/%v, want %+v", floor, found, err, wantFloor)
				}
			}
			current := func(r *ServingRuntime, value string, wantFloor graphstore.Floor) {
				t.Helper()
				if err := r.GraphStore().WithReadView(func(view *graphstore.ReadView) error { check(view, value, wantFloor); return nil }); err != nil {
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
			putOrigin, deleteOrigin := hlc.NodeID{2}, rt.NodeID()
			if tc.peer {
				deleteOrigin = hlc.NodeID{3}
			}
			accepted := &pb.Vertex{Key: pair.Tail, Value: &pb.Vertex_String_{String_: "earlier"}, Expiration: timestamppb.New(now.Add(2 * time.Hour))}
			put := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: putOrigin[:], Seq: 1, Hlc: newHLC(rt.clock.Now().WallNs, putOrigin), Op: &pb.MutationOp{
				Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: accepted}},
			}}
			deleteBefore := requireCommittedOriginSequence(t, s, deleteOrigin)
			request := &pb.DeleteEdgeContributionsRequest{
				Contributions: []*pb.EdgeContributionKey{{Tail: tail, Head: head, ContribId: id[:]}, {Tail: tail, Head: head, ContribId: id[:]}},
			}
			deleteStamp := time.Unix(0, put.GetHlc().GetWallNs()+1)
			del := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: deleteOrigin[:], Seq: deleteBefore + 1, Hlc: newHLC(deleteStamp.UnixNano(), deleteOrigin),
				TombstoneExpiration: timestamppb.New(deleteStamp.Add(time.Hour)),
				Op: &pb.MutationOp{Op: &pb.MutationOp_DeleteEdgeContributions{DeleteEdgeContributions: &pb.DeleteEdgeContributionsRequest{
					Contributions: []*pb.EdgeContributionKey{{Tail: pair.Tail, Head: pair.Head, ContribId: id[:]}, {Tail: pair.Tail, Head: pair.Head, ContribId: id[:]}},
				}}},
			}
			applyDelete := func() error {
				t.Helper()
				if tc.peer {
					return s.ApplyMutation(ctx, del)
				}
				resp, err := s.Public().DeleteEdgeContributions(ctx, request)
				if err == nil && (resp.GetDeleted() != 0 || !slices.Equal(resp.GetExisted(), []bool{false, false})) {
					t.Fatalf("missing C2 returned %v", resp)
				}
				return err
			}
			write := rt.tarp.stage
			refused := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse adjacent C2 WAL")}
			rt.tarp.stage = func(ctx context.Context, gen uint64, pin *tarp.Snapshot, batch graphstore.Writer,
				keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
			) error {
				if err := write(ctx, gen, pin, batch, keys, writer); err != nil {
					return err
				}
				return refused
			}
			if err := retainPeerGraphOriginalForTest(t, s, put); !errors.Is(err, refused) {
				t.Fatal(err)
			}
			held := s.provedPeerGraphOwner(putOrigin)
			if held == nil || s.publicationFaultCount != 1 {
				t.Fatal("Vertex Put did not own an applied Original")
			}
			heldFrame, err := encodeRelayRecord(held.walOp, 0)
			if err != nil {
				t.Fatal(err)
			}
			relayBefore, _ := rt.log.LastSeq()
			for range 2 {
				err := applyDelete()
				if pending := s.pendingMutations[deleteOrigin][del.GetSeq()]; pending != nil &&
					(pending.applied || pending.faulted || pending.walOp != nil || pending.originProof != nil) {
					t.Fatalf("refused peer C2 took an applied Original: %+v/%v", pending, err)
				}
				if !errors.Is(err, refused) || s.pendingLocalMutation != nil || s.provedPeerGraphOwner(putOrigin) != held ||
					s.publicationFaultCount != 1 || rt.GraphStore().CommittedRevision() != old.Revision ||
					requireCommittedOriginSequence(t, s, deleteOrigin) != deleteBefore {
					t.Fatalf("refused C2 changed Original or selected state: %v, faults=%d", err, s.publicationFaultCount)
				}
				if got, found, err := rt.graph.ReadVertex(pair.Tail); err != nil || !found || !proto.Equal(got, accepted) {
					t.Fatalf("C2 refusal touched the earlier applied Vertex: %v/%t/%v", got, found, err)
				}
				current(rt, "selected", graphstore.Floor{})
			}
			rt.tarp.stage = write
			publishPut := func() {
				t.Helper()
				if err := s.ApplyMutation(ctx, put); err != nil {
					t.Fatal(err)
				}
			}
			if tc.putFirst {
				publishPut()
				current(rt, "earlier", graphstore.Floor{})
			}
			if err := applyDelete(); err != nil {
				t.Fatal(err)
			}
			var floor graphstore.Floor
			if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				var found bool
				var err error
				floor, found, err = rows.GetFloor(view.Snapshot, view.Generation, floorKey)
				if err != nil || !found || floor.HLC.NodeID != deleteOrigin || !floor.Expiration.After(deleteStamp) {
					t.Fatalf("C2 did not select its own floor: %+v/%t/%v", floor, found, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if !tc.putFirst {
				current(rt, "selected", floor)
				if s.provedPeerGraphOwner(putOrigin) != held || requireCommittedOriginSequence(t, s, putOrigin) != 0 {
					t.Fatal("C2 selected the earlier uncommitted Vertex Put")
				}
				publishPut()
			}
			current(rt, "earlier", floor)
			check(old, "selected", graphstore.Floor{})
			if err := errors.Join(old.Close(), rt.Close()); err != nil {
				t.Fatal(err)
			}
			reopened := openDurableD3SnapshotTestRuntime(t, dir, 1)
			current(reopened, "earlier", floor)
			recovered := reopened.Executor()
			relayAfter, _ := reopened.log.LastSeq()
			if relayAfter != relayBefore+2 || requireCommittedOriginSequence(t, recovered, putOrigin) != 1 ||
				requireCommittedOriginSequence(t, recovered, deleteOrigin) != deleteBefore+1 {
				t.Fatal("reopen did not retain exactly the two Originals and frontiers")
			}
			var checkedPut, checkedDelete bool
			if err := reopened.log.VisitRetained(func(entry mutationlog.Entry) error {
				m, ok := graphMutationFromLog(entry.Op)
				if !ok {
					return nil
				}
				if hlc.NodeID(m.GetOrigin()) == putOrigin {
					frame, err := encodeRelayRecord(entry.Op, 0)
					if err != nil || !bytes.Equal(frame, heldFrame) {
						t.Fatalf("Vertex Put original bytes changed: %v", err)
					}
					checkedPut = true
				}
				if hlc.NodeID(m.GetOrigin()) == deleteOrigin && m.GetSeq() == deleteBefore+1 {
					effect, ok := entry.Op.(*graphDeleteEffectEnvelope)
					if !ok || !slices.Equal(effect.AcceptedIndexes, []uint32{0, 1}) ||
						!m.GetTombstoneExpiration().AsTime().Equal(floor.Expiration) || tc.peer && !proto.Equal(m, del) {
						t.Fatalf("C2 original and accepted indexes changed: %v", m)
					}
					checkedDelete = true
				}
				return nil
			}); err != nil || !checkedPut || !checkedDelete {
				t.Fatalf("reopened relay evidence = %t/%t/%v", checkedPut, checkedDelete, err)
			}
		})
	}
}

func TestGraphOnlyContributionDeleteBesideAppliedOriginal(t *testing.T) {
	for _, tc := range []struct {
		name                                                               string
		peer, priorFirst, hasEdge, survivor, addHeld, newHeader, resetHeld bool
	}{
		{name: "local floor only before prior"},
		{name: "peer floor only after prior", peer: true, priorFirst: true},
		{name: "local terminal after prior", priorFirst: true, hasEdge: true},
		{name: "peer terminal before prior", peer: true, hasEdge: true},
		{name: "local floor only before protected Source", addHeld: true},
		{name: "peer floor only after protected Source", peer: true, priorFirst: true, addHeld: true},
		{name: "local terminal after protected Source", priorFirst: true, hasEdge: true, addHeld: true},
		{name: "peer terminal before protected Source", peer: true, hasEdge: true, addHeld: true},
		{name: "local floor only before protected header", addHeld: true, newHeader: true},
		{name: "peer floor only after protected header", peer: true, priorFirst: true, addHeld: true, newHeader: true},
		{name: "local nonterminal before protected header", hasEdge: true, survivor: true, addHeld: true, newHeader: true},
		{name: "peer nonterminal after protected header", peer: true, priorFirst: true, hasEdge: true, survivor: true, addHeld: true, newHeader: true},
		{name: "local floor only before detached Reset", resetHeld: true},
		{name: "peer floor only after detached Reset", peer: true, priorFirst: true, resetHeld: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, dir := t.Context(), t.TempDir()
			rt := openDurableD3SnapshotTestRuntime(t, dir, 1)
			s := rt.Executor().WithTombstoneTTL(time.Hour)
			live := graphstore.EdgeKey[string]{Tail: "data:a", Head: "data:b"}
			absent := graphstore.EdgeKey[string]{Tail: live.Tail, Head: "data:prior"}
			target := graphstore.EdgeKey[string]{Tail: live.Tail, Head: "data:victim"}
			id := graphcache.ContribID{9}
			survivor := graphcache.ContribID{10}
			deadline := timestamppb.New(time.Now().Add(time.Hour))
			if _, err := s.Public().PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
				{Key: "a", Expiration: deadline}, {Key: "victim", Expiration: deadline},
			}}); err != nil {
				t.Fatal(err)
			}
			if tc.resetHeld {
				if _, err := s.Public().AddEdge(ctx, &pb.AddEdgeRequest{
					Edge: &pb.Edge{Tail: "a", Head: "b", Weight: 2, Expiration: deadline}, ContribId: id[:],
				}); err != nil {
					t.Fatal(err)
				}
			} else if !tc.newHeader {
				if _, err := s.Public().PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "a", Head: "b", Weight: 2}}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.hasEdge {
				if _, err := s.Public().AddEdge(ctx, &pb.AddEdgeRequest{
					Edge: &pb.Edge{Tail: "a", Head: "victim", Weight: 7}, ContribId: id[:],
				}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.survivor {
				if _, err := s.Public().AddEdge(ctx, &pb.AddEdgeRequest{
					Edge: &pb.Edge{Tail: "a", Head: "victim", Weight: -11}, ContribId: survivor[:],
				}); err != nil {
					t.Fatal(err)
				}
			}
			refused := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse adjacent C2 publication")}
			priorPair := absent
			var prior *pb.Mutation
			switch {
			case tc.resetHeld:
				priorPair = live
				origin := hlc.NodeID{3}
				prior = &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: origin[:], Seq: 1,
					Hlc: newHLC(rt.clock.Now().WallNs, origin),
					Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_ReplicatedPutEdges{
						ReplicatedPutEdges: &pb.ReplicatedPutEdges{Entries: []*pb.ReplicatedPutEdge{
							{Outcome: &pb.ReplicatedPutEdge_CausalBarrier{CausalBarrier: &pb.EdgeCausalBarrier{Tail: live.Tail, Head: live.Head}}},
						}},
					}},
				}
				restore := rejectGraphStageAfterRowsForTest(rt, refused)
				err := retainPeerGraphOriginalForTest(t, s, prior)
				restore()
				if !errors.Is(err, refused) || rt.graph.EdgeCount() != 0 {
					t.Fatalf("the earlier Reset did not detach its applied bucket: %v", err)
				}
			case tc.addHeld:
				priorPair = live
				prior = holdPeerProtectedAddForTest(t, rt, s, live, !tc.newHeader, refused)
			default:
				_, prior = holdPeerFloorOnlyContributionDeleteForTest(t, rt, s, live, absent, refused)
			}
			priorOrigin := hlc.NodeID(prior.GetOrigin())
			held := s.provedPeerGraphOwner(priorOrigin)
			if held == nil || s.publicationFaultCount != 1 {
				t.Fatal("expected one exact applied Original before C2")
			}
			priorFrame, err := encodeRelayRecord(held.walOp, 0)
			if err != nil {
				t.Fatal(err)
			}
			gate := s.lockPublicationGate("test_c2_scope", false)
			distinct := []graphcache.EdgeContributionKey[string]{{Tail: target.Tail, Head: target.Head, ContribID: id}}
			touching := []graphcache.EdgeContributionKey[string]{
				distinct[0],
				{Tail: priorPair.Tail, Head: priorPair.Head, ContribID: id},
			}
			full := s.canStageContributionDeleteLocked(distinct, contributionDeleteAny)
			keepTopology := s.canStageContributionDeleteLocked(distinct, contributionDeleteKeepTopology)
			floorOnly := s.canStageContributionDeleteLocked(distinct, contributionDeleteFloorsOnly)
			samePair := s.canStageContributionDeleteLocked(touching, contributionDeleteAny) ||
				s.canStageContributionDeleteLocked(touching, contributionDeleteKeepTopology) ||
				s.canStageContributionDeleteLocked(touching, contributionDeleteFloorsOnly)
			gate.Unlock()
			if samePair {
				t.Fatal("a Delete on the held pair cannot bypass its Original even with a different contribution ID")
			}
			wantFull, wantKeepTopology := !tc.newHeader && !tc.resetHeld, !tc.resetHeld
			if full != wantFull || keepTopology != wantKeepTopology || !tc.resetHeld && !floorOnly {
				t.Fatalf("distinct pair admission: full=%t, keep-topology=%t, floor-only=%t", full, keepTopology, floorOnly)
			}
			origin := rt.NodeID()
			if tc.peer {
				origin = hlc.NodeID{4}
			}
			seq := requireCommittedOriginSequence(t, s, origin)
			stamp := rt.clock.Now().WallNs
			request := func(tail, head string) *pb.DeleteEdgeContributionsRequest {
				key := &pb.EdgeContributionKey{Tail: tail, Head: head, ContribId: id[:]}
				return &pb.DeleteEdgeContributionsRequest{Contributions: []*pb.EdgeContributionKey{key, key}}
			}
			original := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: origin[:], Seq: seq + 1, Hlc: newHLC(stamp, origin),
				TombstoneExpiration: timestamppb.New(time.Unix(0, stamp).Add(time.Hour)),
				Op:                  &pb.MutationOp{Op: &pb.MutationOp_DeleteEdgeContributions{DeleteEdgeContributions: request(target.Tail, target.Head)}},
			}
			var wantDeleted int32
			if tc.hasEdge {
				wantDeleted = 1
			}
			apply := func() error {
				if tc.peer {
					return s.ApplyMutation(ctx, original)
				}
				resp, err := s.Public().DeleteEdgeContributions(ctx, request("a", "victim"))
				if err == nil && (!slices.Equal(resp.GetExisted(), []bool{tc.hasEdge, false}) || resp.GetDeleted() != wantDeleted) {
					t.Fatalf("local C2 outcomes = %v", resp)
				}
				return err
			}
			old, err := rt.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := old.Close(); err != nil {
					t.Error(err)
				}
			})
			rows, err := diskRows()
			if err != nil {
				t.Fatal(err)
			}
			var selectedC2Floor graphstore.Floor
			check := func(view *graphstore.ReadView, wantPrior, wantDelete bool) {
				t.Helper()
				snap, gen := view.Snapshot, view.Generation
				switch {
				case tc.resetHeld:
					var wantBarrier hlc.Timestamp
					var wantDegree graphstore.TopologyDegree
					if wantPrior {
						wantBarrier = hlcFromProto(prior.GetHlc())
					} else {
						wantDegree.In = 1
					}
					floors, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), live)
					if err != nil || floors != (graphstore.EdgeCausalFloors{Barrier: wantBarrier}) {
						t.Fatalf("selected Reset floors = %+v/%v, want barrier %+v", floors, err, wantBarrier)
					}
					source, found, err := rows.GetSource(snap, gen, live, graphstore.SourceID{ContribID: id})
					if err != nil || found == wantPrior || found && (source.Weight != 2 || !source.Expiration.Equal(deadline.AsTime())) {
						t.Fatalf("selected Reset Source = %+v/%t/%v, want present %t", source, found, err, !wantPrior)
					}
					if degree, err := rows.GetTopologyDegree(snap, gen, live.Head); err != nil || degree != wantDegree {
						t.Fatalf("selected Reset head degree = %+v/%v, want %+v", degree, err, wantDegree)
					}
				case tc.addHeld:
					addID := graphcache.ContribID(prior.GetOp().GetAddEdge().GetContribId())
					source, found, err := rows.GetSource(snap, gen, priorPair, graphstore.SourceID{ContribID: addID})
					if err != nil || found != wantPrior ||
						found && !source.Equal(graphstore.Source{Weight: 3, HLC: hlcFromProto(prior.GetHlc())}) {
						t.Fatalf("protected Source = %+v/%t/%v, want selected %t", source, found, err, wantPrior)
					}
				default:
					priorID := graphcache.ContribID(prior.GetOp().GetDeleteEdgeContribution().GetContribId())
					floor, found, err := rows.GetFloor(snap, gen, graphstore.FloorKey[string]{
						Kind: graphstore.ContributionTombstone, Tail: priorPair.Tail, Head: priorPair.Head, ContribID: priorID,
					})
					if err != nil || found != wantPrior || found &&
						(floor.HLC != hlcFromProto(prior.GetHlc()) || !floor.Expiration.Equal(prior.GetTombstoneExpiration().AsTime())) {
						t.Fatalf("prior C2 floor = %+v/%t/%v, want selected %t", floor, found, err, wantPrior)
					}
				}
				floor, found, err := rows.GetFloor(snap, gen, graphstore.FloorKey[string]{
					Kind: graphstore.ContributionTombstone, Tail: target.Tail, Head: target.Head, ContribID: id,
				})
				if err != nil || found != wantDelete || found && (floor.HLC.NodeID != origin || floor.Expiration.IsZero()) {
					t.Fatalf("selected C2 floor = %+v/%t/%v, want Origin %x, present %t", floor, found, err, origin, wantDelete)
				}
				if tc.resetHeld && wantDelete {
					if selectedC2Floor.HLC != (hlc.Timestamp{}) && (floor.HLC != selectedC2Floor.HLC || !floor.Expiration.Equal(selectedC2Floor.Expiration)) {
						t.Fatalf("C2 floor changed across Reset repair or reopen: %+v, want %+v", floor, selectedC2Floor)
					}
					selectedC2Floor = floor
				}
				targetPresent := tc.survivor || tc.hasEdge && !wantDelete
				if targetPresent {
					source, found, err := rows.GetSource(snap, gen, target, graphstore.SourceID{ContribID: id})
					if err != nil || found == wantDelete || found && source.Weight != 7 {
						t.Fatalf("selected C2 victim = %+v/%t/%v, want present %t", source, found, err, !wantDelete)
					}
					if err := rows.CheckIncomingEdge(snap, gen, target); err != nil {
						t.Fatal(err)
					}
					if tc.survivor {
						source, found, err := rows.GetSource(snap, gen, target, graphstore.SourceID{ContribID: survivor})
						if err != nil || !found || source.Weight != -11 {
							t.Fatalf("selected C2 changed the surviving Source: %+v/%t/%v", source, found, err)
						}
					}
				} else if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, target); err != nil {
					t.Fatal(err)
				}
				if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, absent); err != nil {
					t.Fatal(err)
				}
				var sharedDegree graphstore.TopologyDegree
				if (!tc.newHeader || wantPrior) && (!tc.resetHeld || !wantPrior) {
					sharedDegree.Out++
					if err := rows.CheckIncomingEdge(snap, gen, live); err != nil {
						t.Fatal(err)
					}
				} else if err := rows.VerifyNoEdgeRows(ctx, snap, gen, live); err != nil {
					t.Fatal(err)
				}
				degrees := [2]graphstore.TopologyDegree{sharedDegree, {}}
				if targetPresent {
					degrees[0].Out++
					degrees[1].In++
				}
				for i, key := range [...]string{live.Tail, target.Head} {
					degree, err := rows.GetTopologyDegree(snap, gen, key)
					if err != nil || degree != degrees[i] {
						t.Fatalf("selected degree %q = %+v/%v, want %+v", key, degree, err, degrees[i])
					}
					vertex, found, err := rows.GetVertexMetadata(snap, gen, key)
					if err != nil || !found || !vertex.Expiration.Equal(deadline.AsTime()) {
						t.Fatalf("terminal C2 changed the Vertex row %q: %+v/%t/%v", key, vertex, found, err)
					}
				}
			}
			current := func(wantPrior, wantDelete bool) {
				t.Helper()
				if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
					check(view, wantPrior, wantDelete)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			tip, _ := rt.log.LastSeq()
			resident := rt.GraphCache().ResidentEdgeCount()
			if tc.resetHeld && !tc.peer {
				resp, err := s.Public().DeleteEdgeContributions(ctx, request("a", "b"))
				if resp != nil || connect.CodeOf(err) != connect.CodeUnavailable || rt.GraphStore().CommittedRevision() != old.Revision ||
					s.provedPeerGraphOwner(priorOrigin) != held || s.publicationFaultCount != 1 {
					t.Fatalf("same-pair C2 changed the detached Reset's cut: %v/%v", resp, err)
				}
			}
			if tc.survivor && !tc.peer {
				terminal := request("a", "victim")
				terminal.Contributions[1] = &pb.EdgeContributionKey{Tail: "a", Head: "victim", ContribId: survivor[:]}
				if resp, err := s.Public().DeleteEdgeContributions(ctx, terminal); resp != nil ||
					connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, graphcache.ErrStoredContributionDeletePreimage) ||
					rt.GraphStore().CommittedRevision() != old.Revision || s.provedPeerGraphOwner(priorOrigin) != held {
					t.Fatalf("terminal C2 acquired the adjacent header's incidence: %v/%v", resp, err)
				}
				current(false, false)
			}
			restore := rejectGraphStageAfterRowsForTest(rt, refused)
			defer restore()
			var stagedRefusals int
			if tc.resetHeld {
				reject := rt.tarp.stage
				rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
					keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
				) error {
					if _, ok := writer.(*graphcache.EdgeContributionDeleteTransaction[string, *pb.Vertex]); ok {
						stagedRefusals++
					}
					return reject(ctx, gen, snap, batch, keys, writer)
				}
			}
			causalBefore := rt.graph.CausalMetadataStats()
			for range 2 {
				err = apply()
				pending := s.pendingMutations[origin][seq+1]
				last, _ := rt.log.LastSeq()
				if !errors.Is(err, refused) || s.pendingLocalMutation != nil || s.publicationFaultCount != 1 ||
					s.provedPeerGraphOwner(priorOrigin) != held || rt.GraphStore().CommittedRevision() != old.Revision ||
					requireCommittedOriginSequence(t, s, origin) != seq || requireCommittedOriginSequence(t, s, priorOrigin) != 0 ||
					last != tip || rt.GraphCache().ResidentEdgeCount() != resident ||
					tc.resetHeld && rt.graph.CausalMetadataStats() != causalBefore ||
					tc.peer && (pending == nil || pending.applied || pending.faulted ||
						pending.walOp != nil || pending.originProof != nil || !proto.Equal(pending.mutation, original)) {
					t.Fatalf("definitely refused C2 changed the cut or took a second owner: %v, faults=%d", err, s.publicationFaultCount)
				}
				current(false, false)
			}
			restore()
			if tc.resetHeld && stagedRefusals != 2 {
				t.Fatalf("definite refusals reached %d typed C2 writers, want 2", stagedRefusals)
			}
			if tc.priorFirst {
				if err := s.ApplyMutation(ctx, prior); err != nil {
					t.Fatal(err)
				}
				current(true, false)
			}
			if err := apply(); err != nil {
				t.Fatal(err)
			}
			if !tc.priorFirst {
				current(false, true)
				if err := s.ApplyMutation(ctx, prior); err != nil {
					t.Fatal(err)
				}
			}
			current(true, true)
			if got := rt.GraphCache().ResidentEdgeCount(); got != 0 {
				t.Fatalf("completed C2 and prior Original left %d temporary Edge buckets", got)
			}
			check(old, false, false)
			if err := errors.Join(old.Close(), rt.Close()); err != nil {
				t.Fatal(err)
			}
			rt = openDurableD3SnapshotTestRuntime(t, dir, 1)
			current(true, true)
			last, _ := rt.log.LastSeq()
			entries := mustRetainedPayloads(t, rt.log)
			first, second := entries[len(entries)-2], entries[len(entries)-1]
			if !tc.priorFirst {
				first, second = second, first
			}
			frame, err := encodeRelayRecord(first.Op, 0)
			retry, ok := second.Op.(*graphDeleteEffectEnvelope)
			if err != nil || !bytes.Equal(frame, priorFrame) || !ok || !slices.Equal(retry.AcceptedIndexes, []uint32{0, 1}) ||
				tc.peer && !proto.Equal(retry.GraphMutation(), original) || last != tip+2 ||
				requireCommittedOriginSequence(t, rt.Executor(), priorOrigin) != 1 ||
				requireCommittedOriginSequence(t, rt.Executor(), origin) != seq+1 {
				t.Fatalf("reopened exact C2 Originals/frontiers = %v/%v", err, retry)
			}
			if tc.resetHeld {
				mutation := retry.GraphMutation()
				if hlcFromProto(mutation.GetHlc()) != selectedC2Floor.HLC ||
					!mutation.GetTombstoneExpiration().AsTime().Equal(selectedC2Floor.Expiration) {
					t.Fatalf("reopened C2 floor differs from its Relay: %+v, %v", selectedC2Floor, mutation)
				}
				recovered := rt.Executor().WithTombstoneTTL(time.Hour)
				if err := recovered.ApplyMutation(ctx, prior); err != nil {
					t.Fatal(err)
				}
				if tc.peer {
					if err := recovered.ApplyMutation(ctx, original); err != nil {
						t.Fatal(err)
					}
				}
				if last, _ := rt.log.LastSeq(); last != tip+2 {
					t.Fatal("replaying an acknowledged Original added a Relay entry")
				}
			}
		})
	}
}

// These C2 contracts start with an already applied Original. Normal ingress
// now rolls back this fresh Add; only the fixture uses the graph-first handoff.
func holdBornExpiredAppendForC2Test(t *testing.T, rt *ServingRuntime, s *Executor, m *pb.Mutation, refusal error) *pendingMutation {
	t.Helper()
	ctx := t.Context()
	restore := rejectGraphStageAfterRowsForTest(rt, refusal)
	err := s.ApplyMutation(ctx, m)
	restore()
	var definite *mutationlog.DefiniteWALAbort
	if !errors.Is(err, refusal) || !errors.As(err, &definite) {
		t.Fatalf("fixture requires a definite Add refusal: %v", err)
	}
	origin, seq := hlc.NodeID(m.GetOrigin()), m.GetSeq()
	gate := s.lockPublicationGate("remote_apply", false)
	defer gate.Unlock()
	pending := s.pendingMutations[origin][seq]
	if pending == nil || pending.applied || pending.faulted || !proto.Equal(pending.mutation, m) {
		t.Fatalf("fixture requires the unapplied original delivery: %+v", pending)
	}
	if err := s.admitOriginWrite(ctx, origin, seq-1, true); err != nil {
		t.Fatal(err)
	}
	if err := s.applyQueuedGraphMutation(ctx, origin, seq, pending); err != nil {
		t.Fatal(err)
	}
	s.markGraphWALPublicationFault(pending, definite)
	return s.provedPeerGraphOwner(origin)
}

func TestGraphOnlyAbsentContributionDeleteBesideOrdinaryAppend(t *testing.T) {
	for _, ingress := range []string{"local", "peer"} {
		t.Run(ingress, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, dir := t.Context(), t.TempDir()
				rt := openDurableD3SnapshotTestRuntime(t, dir, 1)
				s := rt.Executor().WithTombstoneTTL(time.Hour)
				if err := rt.CertifyInstallation(s, rt.Replication()); err != nil {
					t.Fatal(err)
				}
				deadline := time.Now().Add(time.Minute)
				public := s.Public()
				if _, err := public.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
					Key: "tail", Expiration: timestamppb.New(deadline), Value: &pb.Vertex_String_{String_: "finite"},
				}}); err != nil {
					t.Fatal(err)
				}
				if _, err := public.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "tail", Head: "head", Weight: 2}}); err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Until(deadline))
				old, err := rt.GraphStore().Read()
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = old.Close() }()
				tip, _ := rt.log.LastSeq()
				priorPair := graphstore.EdgeKey[string]{Tail: "data:tail", Head: "data:head"}
				targetPair := graphstore.EdgeKey[string]{Tail: priorPair.Tail, Head: "data:missing"}
				priorOrigin, addID, deleteID := hlc.NodeID{2}, graphcache.ContribID{2}, graphcache.ContribID{3}
				prior := &pb.Mutation{
					NamespaceFormat: keyspace.Version, Origin: priorOrigin[:], Seq: 1,
					Hlc: newHLC(time.Now().UnixNano(), priorOrigin),
					Op: &pb.MutationOp{Op: &pb.MutationOp_AddEdges{AddEdges: &pb.AddEdgesRequest{
						Edges:      []*pb.Edge{{Tail: priorPair.Tail, Head: priorPair.Head, Weight: 7, Expiration: timestamppb.New(deadline)}},
						ContribIds: [][]byte{addID[:]},
					}}},
				}
				refused := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse the ordinary Add WAL")}
				held := holdBornExpiredAppendForC2Test(t, rt, s, prior, refused)
				if held == nil || s.publicationFaultCount != 1 ||
					rt.GraphStore().CommittedRevision() != old.Revision || requireCommittedOriginSequence(t, s, priorOrigin) != 0 {
					t.Fatal("C2 fixture did not retain an unpublished Append Original")
				}
				add, ok := held.walOp.(*graphAddEffectEnvelope)
				if !ok || add.ownedRows != nil || !add.addStorage.Floors.HasWriteScope() ||
					add.addStorage.Floors.ChangesEdgeMembership(graphcache.EdgeKey[string](priorPair)) ||
					!slices.Equal(add.AcceptedIndexes, []uint32{0}) || !proto.Equal(add.GraphMutation(), prior) {
					t.Fatal("held Original is not an ordinary Append on the existing bucket")
				}
				priorFrame, err := encodeRelayRecord(held.walOp, 0)
				if err != nil {
					t.Fatal(err)
				}

				request := &pb.DeleteEdgeContributionsRequest{Contributions: []*pb.EdgeContributionKey{
					{Tail: targetPair.Tail, Head: targetPair.Head, ContribId: deleteID[:]},
				}}
				deleteOrigin := rt.NodeID()
				var peerDelete *pb.Mutation
				if ingress == "peer" {
					deleteOrigin = hlc.NodeID{3}
					stamp := time.Now()
					peerDelete = &pb.Mutation{
						NamespaceFormat: keyspace.Version, Origin: deleteOrigin[:], Seq: 1, Hlc: newHLC(stamp.UnixNano(), deleteOrigin),
						TombstoneExpiration: timestamppb.New(stamp.Add(time.Hour)),
						Op:                  &pb.MutationOp{Op: &pb.MutationOp_DeleteEdgeContributions{DeleteEdgeContributions: request}},
					}
				}
				deleteSeq := requireCommittedOriginSequence(t, s, deleteOrigin) + 1
				write := rt.tarp.stage
				var c2Writer graphcache.StorageRowWriter[string, *pb.Vertex]
				rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
					keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
				) error {
					if len(keys.Contributions) != 0 {
						c2Writer = writer
					}
					return write(ctx, gen, snap, batch, keys, writer)
				}
				if peerDelete != nil {
					err = s.ApplyMutation(ctx, peerDelete)
				} else {
					resp, deleteErr := public.DeleteEdgeContributions(ctx, &pb.DeleteEdgeContributionsRequest{
						Contributions: []*pb.EdgeContributionKey{{Tail: "tail", Head: "missing", ContribId: deleteID[:]}},
					})
					err = deleteErr
					if err == nil && (!slices.Equal(resp.GetExisted(), []bool{false}) || resp.GetDeleted() != 0) {
						t.Fatalf("local absent C2 outcomes = %v", resp)
					}
				}
				rt.tarp.stage = write
				if _, ok := c2Writer.(*graphcache.EdgeContributionDeleteTransaction[string, *pb.Vertex]); err != nil || !ok {
					t.Fatalf("fresh absent C2 used %T, want the staged writer: %v", c2Writer, err)
				}
				last, _ := rt.log.LastSeq()
				if last != tip+1 || requireCommittedOriginSequence(t, s, deleteOrigin) != deleteSeq ||
					requireCommittedOriginSequence(t, s, priorOrigin) != 0 || s.provedPeerGraphOwner(priorOrigin) != held ||
					s.publicationFaultCount != 1 {
					t.Fatal("C2 changed the prior Original or selected more than its own Origin and Relay")
				}
				entries := mustRetainedPayloads(t, rt.log)
				deletion, ok := entries[len(entries)-1].Op.(*graphDeleteEffectEnvelope)
				if !ok || !slices.Equal(deletion.AcceptedIndexes, []uint32{0}) ||
					peerDelete != nil && !proto.Equal(deletion.GraphMutation(), peerDelete) {
					t.Fatalf("C2 Relay evidence = %v", entries[len(entries)-1].Op)
				}
				original := deletion.GraphMutation()
				rows, err := diskRows()
				if err != nil {
					t.Fatal(err)
				}
				predecessor, found, err := rows.GetSource(old.Snapshot, old.Generation, priorPair, graphstore.SourceID{})
				if err != nil || !found || predecessor.Weight != 2 || !predecessor.Expiration.IsZero() {
					t.Fatalf("old pin lacks the permanent Source: %+v/%t/%v", predecessor, found, err)
				}
				floorKey := graphstore.FloorKey[string]{
					Kind: graphstore.ContributionTombstone, Tail: targetPair.Tail, Head: targetPair.Head, ContribID: deleteID,
				}
				checkRows := func(view *graphstore.ReadView, selected, reopened bool) error {
					t.Helper()
					snap, gen := view.Snapshot, view.Generation
					if gen != old.Generation {
						t.Fatalf("C2 or reopen selected a different generation: %d, want %d", gen, old.Generation)
					}
					floor, found, err := rows.GetFloor(snap, gen, floorKey)
					if err != nil || found != selected || found && (floor.HLC != hlcFromProto(original.GetHlc()) ||
						!floor.Expiration.Equal(original.GetTombstoneExpiration().AsTime())) {
						t.Fatalf("C2 D4 = %+v/%t/%v, want selected %t", floor, found, err, selected)
					}
					source, found, err := rows.GetSource(snap, gen, priorPair, graphstore.SourceID{})
					if err != nil || !found || !source.Equal(predecessor) {
						t.Fatalf("permanent predecessor Source changed: %+v/%t/%v", source, found, err)
					}
					if _, found, err := rows.GetSource(snap, gen, priorPair, graphstore.SourceID{ContribID: addID}); err != nil || found {
						t.Fatalf("elapsed Append Source was selected: %t/%v", found, err)
					}
					if !reopened {
						vertex, found, err := rows.GetVertexMetadata(snap, gen, priorPair.Tail)
						if err != nil || !found || !vertex.Expiration.Equal(deadline) {
							t.Fatalf("shared endpoint changed: %+v/%t/%v", vertex, found, err)
						}
					}
					if degree, err := rows.GetTopologyDegree(snap, gen, priorPair.Tail); err != nil || degree != (graphstore.TopologyDegree{Out: 1}) {
						t.Fatalf("shared endpoint degree changed: %+v/%v", degree, err)
					}
					return rows.VerifyNoEdgeRows(ctx, snap, gen, targetPair)
				}
				checkSelected := func(rt *ServingRuntime, reopened bool) {
					t.Helper()
					if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
						return checkRows(view, true, reopened)
					}); err != nil {
						t.Fatal(err)
					}
				}
				checkSelected(rt, false)
				if err := s.ApplyMutation(ctx, prior); err != nil {
					t.Fatalf("exact previous Append repair: %v", err)
				}
				if last, _ := rt.log.LastSeq(); last != tip+2 || s.publicationFaultCount != 0 || rt.graph.ResidentEdgeCount() != 0 {
					t.Fatalf("Append repair left a pending effect or unexpected Relay: last=%d, faults=%d", last, s.publicationFaultCount)
				}
				if err := errors.Join(checkRows(old, false, false), old.Close(), rt.Close()); err != nil {
					t.Fatal(err)
				}
				rt = openDurableD3SnapshotTestRuntime(t, dir, 1)
				s = rt.Executor().WithTombstoneTTL(time.Hour)
				if err := rt.CertifyInstallation(s, rt.Replication()); err != nil {
					t.Fatal(err)
				}
				checkSelected(rt, true)
				entries = mustRetainedPayloads(t, rt.log)
				recovered, ok := entries[len(entries)-2].Op.(*graphDeleteEffectEnvelope)
				frame, err := encodeRelayRecord(entries[len(entries)-1].Op, 0)
				if !ok || !proto.Equal(recovered.GraphMutation(), original) || !slices.Equal(recovered.AcceptedIndexes, []uint32{0}) ||
					err != nil || !bytes.Equal(frame, priorFrame) ||
					requireCommittedOriginSequence(t, s, priorOrigin) != 1 || requireCommittedOriginSequence(t, s, deleteOrigin) != deleteSeq {
					t.Fatalf("reopened Originals or frontiers changed: %v", err)
				}
				revision := rt.GraphStore().CommittedRevision()
				if err := errors.Join(s.ApplyMutation(ctx, original), s.ApplyMutation(ctx, prior)); err != nil {
					t.Fatal(err)
				}
				if last, _ := rt.log.LastSeq(); last != tip+2 || rt.GraphStore().CommittedRevision() != revision {
					t.Fatal("retry of the recovered Originals republished Graph or Relay")
				}
			})
		})
	}
}

func TestGraphOnlyMixedContributionDeleteBesideOrdinaryAppend(t *testing.T) {
	for _, ingress := range []string{"local", "peer"} {
		t.Run(ingress, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, dir := t.Context(), t.TempDir()
				rt := openDurableD3SnapshotTestRuntime(t, dir, 1)
				s := rt.Executor().WithTombstoneTTL(time.Hour)
				if err := rt.CertifyInstallation(s, rt.Replication()); err != nil {
					t.Fatal(err)
				}
				deadline := time.Now().Add(time.Minute)
				if _, err := s.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
					Key: "tail", Expiration: timestamppb.New(deadline), Value: &pb.Vertex_String_{String_: "finite"},
				}}); err != nil {
					t.Fatal(err)
				}
				addID, missingID, victimID, survivorID := graphcache.ContribID{2}, graphcache.ContribID{3}, graphcache.ContribID{4}, graphcache.ContribID{5}
				if _, err := s.Public().AddEdges(ctx, &pb.AddEdgesRequest{
					Edges: []*pb.Edge{
						{Tail: "tail", Head: "head", Weight: 2},
						{Tail: "tail", Head: "head", Weight: 5},
						{Tail: "tail", Head: "other", Weight: 11},
					},
					ContribIds: [][]byte{survivorID[:], victimID[:], victimID[:]},
				}); err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Until(deadline))
				old, err := rt.GraphStore().Read()
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = old.Close() }()
				tip, _ := rt.log.LastSeq()
				owned := graphstore.EdgeKey[string]{Tail: "data:tail", Head: "data:head"}
				absent := graphstore.EdgeKey[string]{Tail: owned.Tail, Head: "data:missing"}
				priorOrigin := hlc.NodeID{2}
				prior := &pb.Mutation{
					NamespaceFormat: keyspace.Version, Origin: priorOrigin[:], Seq: 1, Hlc: newHLC(time.Now().UnixNano(), priorOrigin),
					Op: &pb.MutationOp{Op: &pb.MutationOp_AddEdges{AddEdges: &pb.AddEdgesRequest{
						Edges:      []*pb.Edge{{Tail: owned.Tail, Head: owned.Head, Weight: 7, Expiration: timestamppb.New(deadline)}},
						ContribIds: [][]byte{addID[:]},
					}}},
				}
				refused := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse the prior ordinary Append WAL")}
				held := holdBornExpiredAppendForC2Test(t, rt, s, prior, refused)
				if held == nil || s.publicationFaultCount != 1 ||
					rt.GraphStore().CommittedRevision() != old.Revision || requireCommittedOriginSequence(t, s, priorOrigin) != 0 {
					t.Fatal("C2 fixture did not retain an unpublished Append Original")
				}
				add, ok := held.walOp.(*graphAddEffectEnvelope)
				if !ok || add.ownedRows != nil || !add.addStorage.Floors.HasWriteScope() ||
					add.addStorage.Floors.ChangesEdgeMembership(graphcache.EdgeKey[string](owned)) ||
					!slices.Equal(add.AcceptedIndexes, []uint32{0}) || !proto.Equal(add.GraphMutation(), prior) {
					t.Fatal("held Original is not the ordinary existing-bucket Append")
				}
				priorFrame, err := encodeRelayRecord(add, 0)
				if err != nil {
					t.Fatal(err)
				}

				keys := []graphcache.EdgeContributionKey[string]{
					{Tail: absent.Tail, Head: absent.Head, ContribID: missingID},
					{Tail: owned.Tail, Head: owned.Head, ContribID: victimID},
				}
				stamp := time.Now()
				expires := stamp.Add(time.Hour)
				if ingress == "local" {
					for _, rejected := range [][]graphcache.EdgeContributionKey[string]{
						{keys[1], {Tail: owned.Tail, Head: "data:other", ContribID: victimID}},
						{keys[0], keys[1], {Tail: owned.Tail, Head: owned.Head, ContribID: survivorID}},
						{keys[0], {Tail: owned.Tail, Head: owned.Head, ContribID: addID}},
					} {
						stage, err := s.preparePendingContributionDelete(ctx, rejected, hlc.Timestamp{WallNs: stamp.UnixNano(), NodeID: rt.NodeID()}, expires, true)
						if stage != nil {
							stage.Abort()
						}
						if stage != nil || err != nil {
							t.Fatalf("unsupported mixed preimage admitted or faulted: %+v: %v", rejected, err)
						}
					}
				}
				deleteOrigin := rt.NodeID()
				if ingress == "peer" {
					deleteOrigin = hlc.NodeID{3}
				}
				deleteBefore := requireCommittedOriginSequence(t, s, deleteOrigin)
				original := &pb.Mutation{
					NamespaceFormat: keyspace.Version, Origin: deleteOrigin[:], Seq: deleteBefore + 1, Hlc: newHLC(stamp.UnixNano(), deleteOrigin),
					TombstoneExpiration: timestamppb.New(expires),
					Op: &pb.MutationOp{Op: &pb.MutationOp_DeleteEdgeContributions{DeleteEdgeContributions: &pb.DeleteEdgeContributionsRequest{
						Contributions: []*pb.EdgeContributionKey{
							{Tail: absent.Tail, Head: absent.Head, ContribId: missingID[:]},
							{Tail: owned.Tail, Head: owned.Head, ContribId: victimID[:]},
						},
					}}},
				}
				apply := func() (*pb.DeleteEdgeContributionsResponse, error) {
					if ingress == "peer" {
						return nil, s.ApplyMutation(ctx, original)
					}
					return s.Public().DeleteEdgeContributions(ctx, &pb.DeleteEdgeContributionsRequest{
						Contributions: []*pb.EdgeContributionKey{
							{Tail: "tail", Head: "missing", ContribId: missingID[:]},
							{Tail: "tail", Head: "head", ContribId: victimID[:]},
						},
					})
				}
				rows, err := diskRows()
				if err != nil {
					t.Fatal(err)
				}
				readSource := func(view *graphstore.ReadView, id graphcache.ContribID) (graphstore.Source, bool) {
					t.Helper()
					source, found, err := rows.GetSource(view.Snapshot, view.Generation, owned, graphstore.SourceID{ContribID: id})
					if err != nil {
						t.Fatal(err)
					}
					return source, found
				}
				survivor, survives := readSource(old, survivorID)
				victim, existed := readSource(old, victimID)
				if !survives || survivor.Weight != 2 || !existed || victim.Weight != 5 {
					t.Fatal("old pin lacks the committed target and survivor")
				}
				check := func(view *graphstore.ReadView, selected *pb.Mutation) error {
					t.Helper()
					snap, gen := view.Snapshot, view.Generation
					if got, found := readSource(view, survivorID); !found || !got.Equal(survivor) {
						t.Fatalf("selected survivor changed: %+v/%t", got, found)
					}
					if got, found := readSource(view, victimID); found != (selected == nil) || found && !got.Equal(victim) {
						t.Fatalf("exact target Source = %+v/%t, selected=%t", got, found, selected != nil)
					}
					if _, found := readSource(view, addID); found {
						t.Fatal("C2 selected the prior Append's elapsed Source")
					}
					for _, key := range keys {
						floor, found, err := rows.GetFloor(snap, gen, graphstore.FloorKey[string]{
							Kind: graphstore.ContributionTombstone, Tail: key.Tail, Head: key.Head, ContribID: key.ContribID,
						})
						if err != nil || found != (selected != nil) || found && (floor.HLC != hlcFromProto(selected.GetHlc()) ||
							!floor.Expiration.Equal(selected.GetTombstoneExpiration().AsTime())) {
							t.Fatalf("C2 floor = %+v/%t/%v, selected=%t", floor, found, err, selected != nil)
						}
					}
					if got, err := rows.GetTopologyDegree(snap, gen, owned.Tail); err != nil || got.Out != 2 || gen != old.Generation {
						t.Fatalf("C2 changed generation or shared incidence: %d/%+v/%v", gen, got, err)
					}
					return errors.Join(rows.CheckIncomingEdge(snap, gen, owned), rows.VerifyNoEdgeRows(ctx, snap, gen, absent))
				}
				checkSelected := func(original *pb.Mutation) {
					t.Helper()
					if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error { return check(view, original) }); err != nil {
						t.Fatal(err)
					}
				}
				write := rt.tarp.stage
				want := graphcache.DeleteOutcomes{{Accepted: true}, {Accepted: true, Existed: true}}
				refuseC2 := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse mixed C2 after rows")}
				calls := 0
				rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
					keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
				) error {
					if len(keys.Contributions) == 0 {
						return write(ctx, gen, snap, batch, keys, writer)
					}
					calls++
					tx, ok := writer.(*graphcache.EdgeContributionDeleteTransaction[string, *pb.Vertex])
					if !ok || !slices.Equal(tx.Result(), want) {
						t.Fatalf("mixed C2 used %T or changed request-index decisions; want %v", writer, want)
					}
					if err := write(ctx, gen, snap, batch, keys, writer); err != nil {
						return err
					}
					if calls == 1 {
						return refuseC2
					}
					return nil
				}
				causal := rt.graph.CausalMetadataStats()
				resp, err := apply()
				if last, _ := rt.log.LastSeq(); resp != nil || !errors.Is(err, refuseC2) || calls != 1 || last != tip ||
					rt.GraphStore().CommittedRevision() != old.Revision || rt.graph.CausalMetadataStats() != causal ||
					s.pendingLocalMutation != nil || requireCommittedOriginSequence(t, s, deleteOrigin) != deleteBefore ||
					s.provedPeerGraphOwner(priorOrigin) != held || requireCommittedOriginSequence(t, s, priorOrigin) != 0 || s.publicationFaultCount != 1 {
					t.Fatalf("definite refusal changed the C2 cut: %v/%v", resp, err)
				}
				if ingress == "peer" {
					pending := s.pendingMutations[deleteOrigin][original.GetSeq()]
					if pending == nil || pending.applied || pending.faulted || pending.walOp != nil || !proto.Equal(pending.mutation, original) {
						t.Fatal("definite refusal took Graph ownership of the fresh peer C2")
					}
				}
				checkSelected(nil)
				resp, err = apply()
				rt.tarp.stage = write
				if err != nil || calls != 2 || ingress == "local" && (resp.GetDeleted() != 1 || !slices.Equal(resp.GetExisted(), []bool{false, true})) {
					t.Fatalf("mixed C2 retry = %v/%v, WAL calls=%d", resp, err, calls)
				}
				if last, _ := rt.log.LastSeq(); last != tip+1 || rt.GraphStore().CommittedRevision() != old.Revision+1 ||
					requireCommittedOriginSequence(t, s, deleteOrigin) != deleteBefore+1 ||
					requireCommittedOriginSequence(t, s, priorOrigin) != 0 || s.provedPeerGraphOwner(priorOrigin) != held || s.publicationFaultCount != 1 {
					t.Fatal("mixed C2 changed the prior unpublished owner or frontier")
				}
				entries := mustRetainedPayloads(t, rt.log)
				deletion, ok := entries[len(entries)-1].Op.(*graphDeleteEffectEnvelope)
				if !ok || !slices.Equal(deletion.AcceptedIndexes, []uint32{0, 1}) ||
					ingress == "peer" && !proto.Equal(deletion.GraphMutation(), original) {
					t.Fatalf("mixed C2 Relay evidence = %v", entries[len(entries)-1].Op)
				}
				original = deletion.GraphMutation()
				checkSelected(original)
				if err := s.ApplyMutation(ctx, prior); err != nil || s.publicationFaultCount != 0 {
					t.Fatalf("exact prior Append repair: %v", err)
				}
				if err := errors.Join(check(old, nil), old.Close(), rt.Close()); err != nil {
					t.Fatal(err)
				}
				rt = openDurableD3SnapshotTestRuntime(t, dir, 1)
				s = rt.Executor().WithTombstoneTTL(time.Hour)
				if err := rt.CertifyInstallation(s, rt.Replication()); err != nil {
					t.Fatal(err)
				}
				checkSelected(original)
				entries = mustRetainedPayloads(t, rt.log)
				recovered, ok := entries[len(entries)-2].Op.(*graphDeleteEffectEnvelope)
				frame, err := encodeRelayRecord(entries[len(entries)-1].Op, 0)
				if !ok || !proto.Equal(recovered.GraphMutation(), original) || !slices.Equal(recovered.AcceptedIndexes, []uint32{0, 1}) ||
					err != nil || !bytes.Equal(frame, priorFrame) ||
					requireCommittedOriginSequence(t, s, priorOrigin) != 1 || requireCommittedOriginSequence(t, s, deleteOrigin) != deleteBefore+1 {
					t.Fatalf("reopened mixed C2 or prior Append evidence changed: %v", err)
				}
				revision := rt.GraphStore().CommittedRevision()
				if err := errors.Join(s.ApplyMutation(ctx, original), s.ApplyMutation(ctx, prior)); err != nil {
					t.Fatal(err)
				}
				if last, _ := rt.log.LastSeq(); last != tip+2 || rt.GraphStore().CommittedRevision() != revision {
					t.Fatal("retry of the recovered Originals republished Graph or Relay")
				}
			})
		})
	}
}

func TestGraphOnlyOrdinaryAddRepairsAfterContributionDelete(t *testing.T) {
	for _, test := range []struct {
		name            string
		kept            bool
		terminal        bool
		refuses         bool
		peerC2          bool
		rollsBack       bool
		appendFirst     bool
		rebased         bool
		retained        bool
		mixed           bool
		settledSurvives bool
		appendSucceeds  bool
	}{
		{name: "independent Add publishes without retaining an owner", appendSucceeds: true},
		{name: "physical header retired"},
		{name: "physical header kept", kept: true},
		{name: "refused local C2 retries before original Append", kept: true, refuses: true},
		{name: "refused peer C2 retries before original Append", kept: true, refuses: true, peerC2: true},
		{name: "terminal C2 retains the original accepted WAL", terminal: true},
		{name: "terminal local C2 retries before original Append", terminal: true, refuses: true},
		{name: "terminal peer C2 retries before original Append", terminal: true, refuses: true, peerC2: true},
		{name: "ordinary refusal leaves the original Append free to repair", terminal: true, refuses: true, appendFirst: true},
		{name: "terminal C2 capacity refusal restores original Append", terminal: true, rollsBack: true},
		{name: "terminal C2 selects over the acknowledged rebase", terminal: true, rebased: true},
		{name: "terminal C2 abort restores the acknowledged rebase", terminal: true, rebased: true, rollsBack: true},
		{name: "terminal local C2 retries with an elapsed physical Source", terminal: true, refuses: true, retained: true},
		{name: "terminal peer C2 retries with an elapsed physical Source", terminal: true, refuses: true, peerC2: true, retained: true},
		{name: "one C2 stages mixed pending and settled Sources", kept: true, mixed: true, settledSurvives: true},
		{name: "refused mixed C2 retries a settled retirement and pending Sources", kept: true, mixed: true, refuses: true},
	} {
		run := func(t *testing.T) {
			ctx, dir := t.Context(), t.TempDir()
			runtime, executor := openNamespacedStoredPrefixRuntime(t, dir)
			const tail, head = "tail", "head"
			const settledTail, settledHead = "settled-tail", "settled-head"
			target, other := graphcache.ContribID{1}, graphcache.ContribID{2}
			settledTarget, settledSurvivor, settledMissing := graphcache.ContribID{5}, graphcache.ContribID{6}, graphcache.ContribID{7}
			initial := func(id graphcache.ContribID, weight float32) {
				t.Helper()
				if _, err := executor.Public().AddEdge(ctx, &pb.AddEdgeRequest{
					Edge: &pb.Edge{Tail: tail, Head: head, Weight: weight}, ContribId: id[:],
				}); err != nil {
					t.Fatal(err)
				}
			}
			initial(target, 2)
			if test.kept {
				initial(other, 5)
			}
			var elapsedAt time.Time
			if test.retained {
				elapsedAt = time.Now().Add(time.Minute)
				if _, err := executor.Public().AddEdge(ctx, &pb.AddEdgeRequest{
					Edge: &pb.Edge{Tail: tail, Head: head, Weight: 5, Expiration: timestamppb.New(elapsedAt)}, ContribId: other[:],
				}); err != nil {
					t.Fatal(err)
				}
			}
			if test.mixed {
				seedSettled := func(id graphcache.ContribID, weight float32) {
					t.Helper()
					if _, err := executor.Public().AddEdge(ctx, &pb.AddEdgeRequest{
						Edge: &pb.Edge{Tail: settledTail, Head: settledHead, Weight: weight}, ContribId: id[:],
					}); err != nil {
						t.Fatal(err)
					}
				}
				seedSettled(settledTarget, 13)
				if test.settledSurvives {
					seedSettled(settledSurvivor, 29)
				}
			}
			if err := runtime.Close(); err != nil {
				t.Fatal(err)
			}
			runtime, executor = openNamespacedStoredPrefixRuntime(t, dir)
			executor.WithTombstoneTTL(time.Hour)
			peer, otherPeer := hlc.NodeID{14}, hlc.NodeID{15}
			added, masked := graphcache.ContribID{3}, graphcache.ContribID{4}
			stamp := runtime.clock.Now()
			// Hold a disjoint write so the fixture can establish an ordinary
			// applied Append on the reopened, unprojected Edge.
			otherMutation := &pb.Mutation{
				Origin: otherPeer[:], Seq: 1, Hlc: newHLC(stamp.WallNs+1, otherPeer), NamespaceFormat: keyspace.Version,
				Op: &pb.MutationOp{Op: &pb.MutationOp_PutEdge{PutEdge: &pb.PutEdgeRequest{
					Edge: &pb.Edge{Tail: "data:unrelated", Head: "data:unrelated", Weight: 9},
				}}},
			}
			add := &pb.Mutation{
				Origin: peer[:], Seq: 1, Hlc: newHLC(stamp.WallNs+2, peer), NamespaceFormat: keyspace.Version,
				Op: &pb.MutationOp{Op: &pb.MutationOp_AddEdges{AddEdges: &pb.AddEdgesRequest{
					Edges: []*pb.Edge{
						{Tail: "data:tail", Head: "data:head", Weight: 7},
						{Tail: "data:tail", Head: "data:head", Weight: 11},
					},
					ContribIds: [][]byte{added[:], masked[:]},
				}}},
			}
			old, err := runtime.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			refused := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject ordinary peer Add")}
			original := runtime.tarp.stage
			key := graphstore.EdgeKey[string]{Tail: "data:tail", Head: "data:head"}
			stagedAdd := false
			runtime.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, w graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
				isAdd := len(keys.Edges) != 0 && keys.Edges[0] == graphcache.EdgeKey[string](key)
				if isAdd {
					if _, ok := writer.(*graphcache.EdgeAddTransaction[string, *pb.Vertex]); !ok {
						t.Fatalf("initial ordinary Add did not stage on its selected Edge: %T", writer)
					}
					stagedAdd = true
				}
				if err := original(ctx, gen, snap, w, keys, writer); err != nil {
					return err
				}
				if isAdd && test.appendSucceeds {
					return nil
				}
				return refused
			}
			if err := retainPeerGraphOriginalForTest(t, executor, otherMutation); !errors.Is(err, refused) || requireCommittedOriginSequence(t, executor, otherPeer) != 0 {
				t.Fatalf("unrelated write did not retain a pending WAL: %v", err)
			}
			resident := runtime.graph.ResidentEdgeCount()
			if test.appendSucceeds {
				err = executor.ApplyMutation(ctx, add)
			} else {
				err = retainPeerGraphOriginalForTest(t, executor, add)
			}
			runtime.tarp.stage = original
			if !stagedAdd {
				t.Fatal("initial Add did not reach the prepared row writer")
			}
			if test.appendSucceeds {
				if err != nil || requireCommittedOriginSequence(t, executor, peer) != 1 ||
					requireCommittedOriginSequence(t, executor, otherPeer) != 0 || executor.provedPeerGraphOwner(peer) != nil ||
					runtime.graph.ResidentEdgeCount() != resident {
					t.Fatalf("independent Add did not publish cold with the other original intact: %v", err)
				}
				rows, err := diskRows()
				if err != nil {
					t.Fatal(err)
				}
				if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
					got, found, err := rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{ContribID: added})
					if err != nil || !found || !got.Equal(graphstore.Source{Weight: 7, HLC: hlcFromProto(add.GetHlc())}) {
						t.Fatalf("selected ordinary Add Source: %+v/%t/%v", got, found, err)
					}
					return view.Rows().VerifyGraphMetadata(ctx)
				}); err != nil {
					t.Fatal(err)
				}
				return
			}
			if !errors.Is(err, refused) || requireCommittedOriginSequence(t, executor, peer) != 0 {
				t.Fatalf("fixture did not keep the applied ordinary peer Add unselected: %v", err)
			}
			pending := executor.pendingMutations[peer][1]
			if pending == nil || !pending.applied {
				t.Fatal("ordinary Add has no accepted WAL owner")
			}
			owner, ok := pending.walOp.(*graphAddEffectEnvelope)
			if !ok || owner.ownedRows != nil || !owner.addStorage.Floors.HasWriteScope() || owner.addStorage.Floors.ChangesEdgeMembership(graphcache.EdgeKey[string](key)) {
				t.Fatal("test requires the ordinary Add owner of an existing Edge")
			}
			wantWAL, err := encodeReceiptWALUnion(owner)
			if err != nil {
				t.Fatal(err)
			}
			checkAppendWAL := func() {
				t.Helper()
				var matched bool
				if err := runtime.log.VisitRetained(func(entry mutationlog.Entry) error {
					mutation, ok := graphMutationFromLog(entry.Op)
					if !ok || !slices.Equal(mutation.GetOrigin(), peer[:]) || mutation.GetSeq() != 1 {
						return nil
					}
					raw, err := encodeReceiptWALUnion(entry.Op)
					matched = err == nil && slices.Equal(raw, wantWAL)
					return err
				}); err != nil || !matched {
					t.Fatalf("Append repair did not publish the original accepted WAL: %t/%v", matched, err)
				}
			}
			otherOwner := executor.pendingMutations[otherPeer][1]
			if !test.terminal {
				if err := executor.ApplyMutation(ctx, otherMutation); err != nil || requireCommittedOriginSequence(t, executor, otherPeer) != 1 {
					t.Fatalf("unrelated original WAL repair: %v", err)
				}
			}
			if test.retained {
				time.Sleep(time.Until(elapsedAt))
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				seq := requireCommittedOriginSequence(t, executor, runtime.NodeID())
				if _, err := executor.Public().DeleteEdgeContribution(canceled, &pb.DeleteEdgeContributionRequest{
					Tail: tail, Head: head, ContribId: target[:],
				}); connect.CodeOf(err) != connect.CodeCanceled || requireCommittedOriginSequence(t, executor, runtime.NodeID()) != seq {
					t.Fatalf("canceled C2 changed the committed Origin: %v", err)
				}
			}
			contributions := []*pb.EdgeContributionKey{
				{Tail: tail, Head: head, ContribId: target[:]},
				{Tail: tail, Head: head, ContribId: masked[:]},
			}
			if test.terminal {
				contributions = append(contributions, &pb.EdgeContributionKey{Tail: tail, Head: head, ContribId: added[:]})
			}
			if test.rebased {
				resp, err := executor.Public().DeleteEdgeContribution(ctx, &pb.DeleteEdgeContributionRequest{
					Tail: tail, Head: head, ContribId: target[:],
				})
				if err != nil || !resp.GetExisted() || requireCommittedOriginSequence(t, executor, peer) != 0 {
					t.Fatalf("first C2 did not publish independently of the Append: %v/%v", resp, err)
				}
				rows, err := diskRows()
				if err != nil {
					t.Fatal(err)
				}
				if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
					return rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, key)
				}); err != nil {
					t.Fatalf("first C2 did not select Edge absence: %v", err)
				}
				contributions = contributions[1:]
			}
			wanted := make([]bool, len(contributions))
			for i := range wanted {
				wanted[i] = true
			}
			if test.mixed {
				settled := &pb.EdgeContributionKey{Tail: settledTail, Head: settledHead, ContribId: settledTarget[:]}
				missing := &pb.EdgeContributionKey{Tail: settledTail, Head: settledHead, ContribId: settledMissing[:]}
				contributions = []*pb.EdgeContributionKey{settled, contributions[0], missing, settled, contributions[1]}
				wanted = []bool{true, true, false, false, true}
				if !test.refuses {
					local := runtime.NodeID()
					before := requireCommittedOriginSequence(t, executor, local)
					revision := runtime.GraphStore().CommittedRevision()
					current := runtime.graph.CausalMetadataStats().EdgeEntries
					runtime.graph.SetCausalMetadataLimits(graphcache.CausalMetadataLimits{MaxEdgeEntries: current + 3})
					_, err := executor.Public().DeleteEdgeContributions(ctx, &pb.DeleteEdgeContributionsRequest{Contributions: contributions})
					if connect.CodeOf(err) != connect.CodeResourceExhausted ||
						requireCommittedOriginSequence(t, executor, local) != before ||
						runtime.GraphStore().CommittedRevision() != revision || executor.pendingLocalMutation != nil {
						t.Fatalf("joint C2 capacity refused after accepting a partition: %v", err)
					}
					runtime.graph.SetCausalMetadataLimits(graphcache.CausalMetadataLimits{MaxEdgeEntries: current + 4})
				}
			}
			beforeEdgeCount := runtime.graph.EdgeCount()
			beforeResident := runtime.graph.ResidentEdgeCount()
			beforeCausal := runtime.graph.CausalMetadataStats()
			beforeFaults := executor.publicationFaultCount
			beforeRevision := runtime.GraphStore().CommittedRevision()
			beforeReadViews := runtime.GraphStore().StorageObservation().GraphReadViews
			beforeRelay, _ := runtime.log.LastSeq()
			var scoped bool
			runtime.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, w graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
				if tx, ok := writer.(*graphcache.EdgeContributionDeleteTransaction[string, *pb.Vertex]); ok {
					scoped = tx.UsesPendingContributionAppend()
				}
				if err := original(ctx, gen, snap, w, keys, writer); err != nil {
					return err
				}
				if scoped && test.refuses {
					return refused
				}
				if scoped && test.rollsBack {
					return &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: tarp.ErrTooLarge}
				}
				return nil
			}
			var resp *pb.DeleteEdgeContributionsResponse
			var point *pb.Mutation
			pointOrigin := runtime.NodeID()
			if test.peerC2 {
				pointOrigin = hlc.NodeID{16}
				var physical []*pb.EdgeContributionKey
				for _, contribution := range contributions {
					physical = append(physical, &pb.EdgeContributionKey{
						Tail: "data:" + contribution.GetTail(), Head: "data:" + contribution.GetHead(), ContribId: contribution.GetContribId(),
					})
				}
				pointAt := runtime.clock.Now().WallNs
				point = &pb.Mutation{
					Origin: pointOrigin[:], Seq: 1, Hlc: newHLC(pointAt, pointOrigin), NamespaceFormat: keyspace.Version,
					TombstoneExpiration: timestamppb.New(time.Unix(0, pointAt).Add(time.Hour)),
					Op:                  &pb.MutationOp{Op: &pb.MutationOp_DeleteEdgeContributions{DeleteEdgeContributions: &pb.DeleteEdgeContributionsRequest{Contributions: physical}}},
				}
			}
			pointBefore := requireCommittedOriginSequence(t, executor, pointOrigin)
			if test.peerC2 {
				err = executor.ApplyMutation(ctx, point)
			} else {
				resp, err = executor.Public().DeleteEdgeContributions(ctx, &pb.DeleteEdgeContributionsRequest{Contributions: contributions})
			}
			runtime.tarp.stage = original
			if !scoped {
				t.Fatalf("ordinary Append overlap did not stage a point writer (terminal %t): %v", test.terminal, err)
			}
			if test.refuses || test.rollsBack {
				wantRefusal := error(refused)
				if test.rollsBack {
					wantRefusal = tarp.ErrTooLarge
				}
				afterCausal := runtime.graph.CausalMetadataStats()
				relay, _ := runtime.log.LastSeq()
				if resp != nil || !errors.Is(err, wantRefusal) || executor.pendingLocalMutation != nil ||
					executor.provedPeerGraphOwner(peer) != pending || executor.publicationFaultCount != beforeFaults ||
					requireCommittedOriginSequence(t, executor, pointOrigin) != pointBefore || relay != beforeRelay ||
					runtime.GraphStore().CommittedRevision() != beforeRevision ||
					runtime.GraphStore().StorageObservation().GraphReadViews != beforeReadViews ||
					runtime.graph.EdgeCount() != beforeEdgeCount || runtime.graph.ResidentEdgeCount() != beforeResident ||
					afterCausal.EdgeEntries != beforeCausal.EdgeEntries ||
					!afterCausal.OldestEdgeRetentionDeadline.Equal(beforeCausal.OldestEdgeRetentionDeadline) {
					t.Fatalf("refused C2 altered the selected cut or applied Append: %v/%v; faults=%d", resp, err, executor.publicationFaultCount)
				}
				if test.peerC2 {
					queued := executor.pendingMutations[pointOrigin][1]
					if queued == nil || queued.applied || queued.faulted || queued.walOp != nil ||
						queued.originProof != nil || !proto.Equal(queued.mutation, point) {
						t.Fatalf("refused C2 did not keep only the unapplied peer Original: %+v", queued)
					}
				}
			}
			if test.rollsBack || test.appendFirst {
				if err := executor.ApplyMutation(ctx, add); err != nil || requireCommittedOriginSequence(t, executor, peer) != 1 {
					t.Fatalf("terminal C2 abort did not restore the original Append: %v", err)
				}
				checkAppendWAL()
				rows, err := diskRows()
				if err != nil {
					t.Fatal(err)
				}
				if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
					for id, weight := range map[graphcache.ContribID]float32{target: 2, added: 7, masked: 11} {
						source, found, err := rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{ContribID: id})
						want := id != target || !test.rebased
						if err != nil || found != want || found && source.Weight != weight {
							t.Fatalf("terminal rollback stored %x = %+v/%t/%v, wanted presence %t", id, source, found, err, want)
						}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if test.appendFirst {
					resp, err := executor.Public().DeleteEdgeContributions(ctx, &pb.DeleteEdgeContributionsRequest{Contributions: contributions})
					if err != nil || !slices.Equal(resp.GetExisted(), wanted) || resp.GetDeleted() != int32(countExisted(wanted)) ||
						requireCommittedOriginSequence(t, executor, pointOrigin) != pointBefore+1 ||
						executor.provedPeerGraphOwner(otherPeer) != otherOwner {
						t.Fatalf("fresh C2 did not select after original Append repair: %v/%v", resp, err)
					}
				}
				return
			}
			if test.refuses {
				if test.peerC2 {
					err = executor.ApplyMutation(ctx, point)
				} else {
					resp, err = executor.Public().DeleteEdgeContributions(ctx, &pb.DeleteEdgeContributionsRequest{Contributions: contributions})
				}
				relay, _ := runtime.log.LastSeq()
				if err != nil || requireCommittedOriginSequence(t, executor, pointOrigin) != pointBefore+1 || relay != beforeRelay+1 {
					t.Fatalf("fresh C2 did not select exactly once on retry: %v", err)
				}
				entries := mustRetainedPayloads(t, runtime.log)
				effect, ok := entries[len(entries)-1].Op.(*graphDeleteEffectEnvelope)
				if !ok || len(effect.AcceptedIndexes) != len(contributions) || test.peerC2 && !proto.Equal(effect.GraphMutation(), point) {
					t.Fatalf("fresh C2 lost its selected request slots or sender Original: %+v", effect)
				}
				for slot, accepted := range effect.AcceptedIndexes {
					if accepted != uint32(slot) {
						t.Fatalf("C2 retry changed accepted position %d to %d", slot, accepted)
					}
				}
			}
			if !test.peerC2 && (err != nil || !slices.Equal(resp.GetExisted(), wanted) || resp.GetDeleted() != int32(countExisted(wanted))) {
				t.Fatalf("independently selected contribution Delete = %v/%v, want %v", resp, err, wanted)
			}
			if requireCommittedOriginSequence(t, executor, peer) != 0 {
				t.Fatal("C2 selected the original Append's Origin")
			}
			if test.mixed {
				want := beforeEdgeCount
				if !test.settledSurvives {
					want--
				}
				if got := runtime.graph.EdgeCount(); got != want {
					t.Fatalf("mixed C2 occupancy = %d, want %d", got, want)
				}
			}
			rows, err := diskRows()
			if err != nil {
				t.Fatal(err)
			}
			checkTerminalPhysical := func(view *graphstore.ReadView) error {
				if !test.retained {
					return rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, key)
				}
				if _, found, err := rows.GetEdge(view.Snapshot, view.Generation, key); err != nil || !found {
					t.Fatalf("terminal C2 removed the retained physical Edge: %t/%v", found, err)
				}
				count := 0
				for row, err := range rows.Sources(ctx, view.Snapshot, view.Generation, key) {
					if err != nil {
						return err
					}
					count++
					if row.ID.ContribID != other || row.Source.Weight != 5 || !row.Source.Expiration.Equal(elapsedAt) {
						t.Fatalf("terminal C2 changed retained Sources: %+v", row)
					}
				}
				if count != 1 {
					t.Fatalf("terminal C2 left %d physical Sources, want 1", count)
				}
				return nil
			}
			if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				if test.mixed {
					settledKey := graphstore.EdgeKey[string]{Tail: "data:" + settledTail, Head: "data:" + settledHead}
					if _, exists, err := rows.GetEdge(view.Snapshot, view.Generation, settledKey); err != nil || exists != test.settledSurvives {
						t.Fatalf("mixed C2 settled header = %t/%v, want %t", exists, err, test.settledSurvives)
					}
					if _, exists, err := rows.GetSource(view.Snapshot, view.Generation, settledKey, graphstore.SourceID{ContribID: settledTarget}); err != nil || exists {
						t.Fatalf("mixed C2 left its settled victim: %t/%v", exists, err)
					}
					if test.settledSurvives {
						if source, exists, err := rows.GetSource(view.Snapshot, view.Generation, settledKey, graphstore.SourceID{ContribID: settledSurvivor}); err != nil || !exists || source.Weight != 29 {
							t.Fatalf("mixed C2 changed its settled survivor: %+v/%t/%v", source, exists, err)
						}
					}
					for _, id := range []graphcache.ContribID{settledTarget, settledMissing} {
						floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{
							Kind: graphstore.ContributionTombstone, Tail: settledKey.Tail, Head: settledKey.Head, ContribID: id,
						})
						if err != nil || !found || floor.Expiration.IsZero() {
							t.Fatalf("mixed C2 lost the settled target floor %x: %+v/%t/%v", id, floor, found, err)
						}
					}
				}
				if test.terminal {
					return checkTerminalPhysical(view)
				}
				if _, exists, err := rows.GetEdge(view.Snapshot, view.Generation, key); err != nil || exists != test.kept {
					t.Fatalf("selected header after C2 = %t/%v, want %t", exists, err, test.kept)
				}
				if _, exists, err := rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{ContribID: added}); err != nil || exists {
					t.Fatalf("C2 published the pending Source: %t/%v", exists, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := executor.ApplyMutation(ctx, add); err != nil || requireCommittedOriginSequence(t, executor, peer) != 1 {
				t.Fatalf("original ordinary Add repair = %v, frontier %d", err, requireCommittedOriginSequence(t, executor, peer))
			}
			checkAppendWAL()
			if test.terminal {
				if err := runtime.GraphStore().WithReadView(checkTerminalPhysical); err != nil {
					t.Fatal(err)
				}
				if requireCommittedOriginSequence(t, executor, otherPeer) != 0 || executor.pendingMutations[otherPeer][1] != otherOwner {
					t.Fatal("terminal original repair released another WAL owner")
				}
				if err := executor.ApplyMutation(ctx, otherMutation); err != nil || requireCommittedOriginSequence(t, executor, otherPeer) != 1 {
					t.Fatalf("unrelated original WAL repair: %v", err)
				}
				if got, err := executor.Public().GetEdge(ctx, &pb.GetEdgeRequest{Tail: tail, Head: head}); connect.CodeOf(err) != connect.CodeNotFound ||
					runtime.graph.StorageError() != nil {
					t.Fatalf("terminal original repair retained an Edge: %v/%v", got, err)
				}
			} else {
				got, err := executor.Public().GetEdge(ctx, &pb.GetEdgeRequest{Tail: tail, Head: head})
				var want float32 = 7
				if test.kept {
					want += 5
				}
				if err != nil || got.GetEdge().GetWeight() != want {
					t.Fatalf("repaired Edge = %v/%v, want weight %g", got, err, want)
				}
			}
			if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				_, found, err := rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{ContribID: masked})
				if err != nil || found {
					t.Fatalf("original WAL resurrected the masked pending Source: %t/%v", found, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if row, exists, err := rows.GetSource(old.Snapshot, old.Generation, key, graphstore.SourceID{ContribID: target}); err != nil || !exists || row.Weight != 2 {
				t.Fatalf("old pin lost original contribution: %+v/%t/%v", row, exists, err)
			}
			if test.mixed {
				settledKey := graphstore.EdgeKey[string]{Tail: "data:" + settledTail, Head: "data:" + settledHead}
				if row, exists, err := rows.GetSource(old.Snapshot, old.Generation, settledKey, graphstore.SourceID{ContribID: settledTarget}); err != nil || !exists || row.Weight != 13 {
					t.Fatalf("old pin lost settled victim: %+v/%t/%v", row, exists, err)
				}
			}
		}
		t.Run(test.name, func(t *testing.T) {
			if test.retained {
				synctest.Test(t, run)
				return
			}
			run(t)
		})
	}
}
