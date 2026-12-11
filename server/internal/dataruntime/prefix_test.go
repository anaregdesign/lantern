package dataruntime

import (
	"bytes"
	"context"
	"errors"
	"iter"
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
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/walwire"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/prototime"
	"github.com/anaregdesign/lantern/server/internal/requestbudget"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestNativePrefixDeleteWorkRefusalPreservesSelectedGraph(t *testing.T) {
	runtime := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 1)
	executor := runtime.Executor()
	public := executor.Public()
	ctx := t.Context()
	if _, err := public.PutVertices(ctx, &pb.PutVerticesRequest{
		Vertices: []*pb.Vertex{{Key: "prefix:a"}, {Key: "prefix:b"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := public.PutEdges(ctx, &pb.PutEdgesRequest{
		Edges: []*pb.Edge{
			{Tail: "prefix:a", Head: "prefix:a", Weight: 1},
			{Tail: "prefix:a", Head: "prefix:b", Weight: 1},
		},
	}); err != nil {
		t.Fatal(err)
	}
	executor.WithGraphReadWorkLimit(2)
	revision, retained := runtime.GraphStore().CommittedRevision(), runtime.log.Len()
	if got, err := public.DeleteVerticesByPrefix(ctx, &pb.DeleteVerticesByPrefixRequest{Prefix: "prefix:", Limit: 2}); got != nil || connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("Vertex prefix Delete at the work boundary = %v / %v", got, err)
	}
	if got, err := public.DeleteEdgesByPrefix(ctx, &pb.DeleteEdgesByPrefixRequest{TailPrefix: "prefix:", Limit: 2}); got != nil || connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("Edge prefix Delete at the work boundary = %v / %v", got, err)
	}
	if runtime.GraphStore().CommittedRevision() != revision || runtime.log.Len() != retained ||
		executor.storageFault() != nil || executor.publicationFaultCount != 0 {
		t.Fatal("prefix work refusal changed or fenced the previously selected cut")
	}
	executor.WithGraphReadWorkLimit(defaultGraphReadWorkLimit)
	if got, err := public.DeleteEdgesByPrefix(ctx, &pb.DeleteEdgesByPrefixRequest{TailPrefix: "prefix:", Limit: 2}); err != nil || got.GetDeleted() != 2 {
		t.Fatalf("Edge prefix Delete retry = %v / %v", got, err)
	}
	if got, err := public.DeleteVerticesByPrefix(ctx, &pb.DeleteVerticesByPrefixRequest{Prefix: "prefix:", Limit: 2}); err != nil || got.GetDeleted() != 2 {
		t.Fatalf("Vertex prefix Delete retry = %v / %v", got, err)
	}
}

func openStoredPrefixRuntime(t *testing.T, dir string) (*ServingRuntime, *Executor) {
	t.Helper()
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](time.Hour)
	graphcache.EnableStorageKeyPrefixIndex(graph)
	runtime, err := OpenGraphDatabase(t.Context(), dir, hlc.NodeID{1}, graph, mutationlog.Options{Capacity: 16}, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	return runtime, runtime.Executor()
}

func TestDeleteVerticesByPrefix_StoredCutFiltersAndPublishesExactOrderedVictims(t *testing.T) {
	ctx := t.Context()
	runtime, svc := openStoredPrefixRuntime(t, t.TempDir())
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	// Populate the committed cut without installing in-memory descriptors.
	// The mutation's admitted view excludes p:0 and p:c before the cap.
	if err := runtime.GraphStore().UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, b graphstore.Writer) error {
		for _, key := range []string{"p:0", "p:a", "p:a\x00", "p:b", "p:c", "p:東"} {
			vertex := graphstore.Vertex[*pb.Vertex]{Value: &pb.Vertex{Key: key}}
			if key == "p:a" {
				vertex.Expiration = time.Now().Add(-time.Minute)
				vertex.Value.Expiration = timestamppb.New(vertex.Expiration)
			}
			if err := rows.PutVertex(b, gen, key, vertex); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	old, err := runtime.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	svc.WithScanLimits(ScanLimits{DeleteByPrefixDefaultLimit: 1, DeleteByPrefixMaxLimit: 2})
	admitted, err := graphcache.NewQueryView([]graphcache.KeyRange{
		{Lower: "p:a", Upper: "p:c"},
		{Lower: "p:東", Upper: "p:東\x00"},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	scoped := graphcache.WithQueryView(ctx, admitted)
	count, err := svc.CountVerticesByPrefix(scoped, &pb.CountVerticesByPrefixRequest{Prefix: "p:"})
	if err != nil || count.GetCount() != 3 {
		t.Fatalf("prefix Count = %v, %v", count, err)
	}
	dryRun, err := svc.DeleteVerticesByPrefix(scoped, &pb.DeleteVerticesByPrefixRequest{Prefix: "p:", Limit: 20, DryRun: true})
	if err != nil || dryRun.GetDeleted() != 2 || runtime.GraphStore().CommittedRevision() != old.Revision {
		t.Fatalf("prefix Delete dry run changed the cut or returned the wrong count: %v, %v", dryRun, err)
	}
	reply, err := svc.DeleteVerticesByPrefix(scoped, &pb.DeleteVerticesByPrefixRequest{Prefix: "p:", Limit: 20})
	if err != nil || reply.GetDeleted() != 2 {
		t.Fatalf("prefix Delete = %v, %v", reply, err)
	}
	want := []string{"p:a\x00", "p:b"}
	mutation := latestPrefixMutation(t, runtime.log)
	if got := mutation.GetOp().GetDeleteVertices().GetKeys(); !slices.Equal(got, want) {
		t.Fatalf("exact WAL victims = %q, want %q", got, want)
	}
	for _, key := range want {
		if _, found, err := rows.GetVertexMetadata(old.Snapshot, old.Generation, key); err != nil || !found {
			t.Fatalf("pinned old cut lost %q: found=%t err=%v", key, found, err)
		}
	}
	if err := runtime.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		for _, key := range []string{"p:0", "p:a", "p:a\x00", "p:b", "p:c", "p:東"} {
			_, found, err := rows.GetVertexMetadata(snap, gen, key)
			if err != nil || found == slices.Contains(want, key) {
				t.Fatalf("postimage %q: found=%t err=%v", key, found, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteVerticesByPrefix_PreservesAppliedPendingRemoteDelete(t *testing.T) {
	ctx := t.Context()
	runtime, svc := openStoredPrefixRuntime(t, t.TempDir())
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: "p:a"}, {Key: "p:b"}}}); err != nil {
		t.Fatal(err)
	}
	old, err := runtime.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	stage := runtime.tarp.stage
	reject := true
	runtime.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, w graphstore.Writer,
		keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		if slices.Equal(keys.Vertices, []string{"p:b"}) && reject {
			local, ok := writer.(*localVertexWALWriter)
			if !ok || !local.dirtyCut {
				t.Fatalf("dirty prefix Delete used writer %T", writer)
			}
			if _, ok := local.StorageRowWriter.(*graphcache.VertexDeleteTransaction[string, *pb.Vertex]); !ok {
				t.Fatalf("dirty prefix Delete was unstaged: %T", local.StorageRowWriter)
			}
		}
		if err := stage(ctx, gen, snap, w, keys, writer); err != nil {
			return err
		}
		if reject {
			return &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("injected write rejection")}
		}
		return nil
	}
	peer := hlc.NodeID{7}
	remote := &pb.Mutation{
		Origin: peer[:], Seq: 1, Hlc: newHLC(time.Now().UnixNano(), peer),
		Op: &pb.MutationOp{Op: &pb.MutationOp_DeleteVertex{DeleteVertex: &pb.DeleteVertexRequest{Key: "p:a"}}},
	}
	if err := svc.ApplyMutation(ctx, remote); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("rejected peer append = %v", err)
	}
	if pending := svc.pendingMutations[peer][1]; pending == nil || !pending.applied || svc.publicationFaultCount != 1 {
		t.Fatalf("unexpected pending peer Delete = %+v faults=%d", pending, svc.publicationFaultCount)
	}
	if page, err := svc.ScanVertexKeys(ctx, &pb.ScanVertexKeysRequest{Prefix: "p:"}); page != nil ||
		connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("public read exposed an unpublished graph: %v/%v", page, err)
	}
	req := &pb.DeleteVerticesByPrefixRequest{Prefix: "p:", Limit: 1}
	if reply, err := svc.DeleteVerticesByPrefix(ctx, req); reply != nil || connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("rejected prefix Delete during pending publication = %v/%v", reply, err)
	}
	// The generic writer must not publish the second applied absence.
	if err := runtime.GraphStore().UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return runtime.graph.StoreRows(ctx, rows, snap, w, gen, graphcache.StorageKeys[string]{Vertices: []string{"p:b"}})
	}); !errors.Is(err, graphcache.ErrStoredVertexAbsencePending) {
		t.Fatalf("generic WAL selected the disjoint pending prefix victim: %v", err)
	}
	pending := svc.pendingLocalMutation
	if pending == nil || !pending.applied || !slices.Equal(pending.mutation.GetOp().GetDeleteVertices().GetKeys(), []string{"p:b"}) {
		t.Fatalf("dirty prefix changed its exact admitted victims: %+v", pending)
	}
	checkSelected := func(view *graphstore.ReadView, first, second bool) {
		t.Helper()
		for _, item := range []struct {
			key   string
			found bool
		}{{"p:a", first}, {"p:b", second}} {
			if _, found, err := rows.GetVertexMetadata(view.Snapshot, view.Generation, item.key); err != nil || found != item.found {
				t.Fatalf("physical Vertex %s = %t/%v, want presence %t", item.key, found, err, item.found)
			}
		}
	}
	checkActive := func(first, second bool) {
		t.Helper()
		if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			checkSelected(view, first, second)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	checkActive(true, true)
	reject = false
	// The public retry selects its original WAL, then finds no new victim.
	if reply, err := svc.DeleteVerticesByPrefix(ctx, req); err != nil || reply.GetDeleted() != 0 {
		t.Fatalf("prefix repair reselected a victim: %v/%v", reply, err)
	}
	checkActive(true, false)
	mutation := latestPrefixMutation(t, runtime.log)
	if got := mutation.GetOp().GetDeleteVertices().GetKeys(); !slices.Equal(got, []string{"p:b"}) {
		t.Fatalf("dirty-cut prefix Delete victims = %q, want p:b", got)
	}
	if err := svc.ApplyMutation(ctx, remote); err != nil {
		t.Fatal(err)
	}
	if svc.LocalSeq(peer) != 1 || svc.publicationFaultCount != 0 {
		t.Fatalf("repair cutoff=%d faults=%d", svc.LocalSeq(peer), svc.publicationFaultCount)
	}
	checkActive(false, false)
	checkSelected(old, true, true)
	for _, key := range []string{"p:a", "p:b"} {
		if _, err := svc.GetVertex(ctx, &pb.GetVertexRequest{Key: key}); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("removed key %q after repair = %v", key, err)
		}
	}
}

func TestFloorFreePrefixDeleteOwnsExactVictimsUntilWALRepair(t *testing.T) {
	checkPrefixDeleteOwnsExactVictimsUntilWALRepair(t, false)
}

func TestD4PrefixDeleteOwnsExactVictimsUntilWALRepair(t *testing.T) {
	checkPrefixDeleteOwnsExactVictimsUntilWALRepair(t, true)
}

func checkPrefixDeleteOwnsExactVictimsUntilWALRepair(t *testing.T, causal bool) {
	t.Helper()
	ctx, dir := t.Context(), t.TempDir()
	runtime, svc := openStoredPrefixRuntime(t, dir)
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	victims := []string{"p:a", "p:b"}
	seed := func(key string) *pb.Vertex {
		return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: key}}
	}
	if _, err := svc.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{seed(victims[0]), seed(victims[1]), seed("p:keep")}}); err != nil {
		t.Fatal(err)
	}
	if causal {
		svc.WithTombstoneTTL(time.Hour)
		for i, kind := range []graphstore.FloorKind{graphstore.VertexBarrier, graphstore.VertexTombstone} {
			mutation, _ := peerTerminalVertexMutation(hlc.NodeID{byte(5 + i)}, runtime.clock.Now().WallNs, victims[i], kind)
			if err := svc.ApplyMutation(ctx, mutation); err != nil {
				t.Fatal(err)
			}
		}
		// Implicit Edge endpoint creation restores the physical Vertex
		// slots while preserving their independently retained D3 and D4.
		if _, err := svc.AddEdge(ctx, &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: victims[0], Head: victims[1], Weight: 1}}); err != nil {
			t.Fatal(err)
		}
	}
	originalSeq := svc.LocalSeq(runtime.clock.NodeID())
	old, err := runtime.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	preimages := make(map[string]graphstore.Vertex[[]byte], len(victims))
	oldBarriers := make(map[string]graphstore.Floor, len(victims))
	oldTombstones := make(map[string]graphstore.Floor, len(victims))
	for _, key := range victims {
		row, present, err := rows.GetVertexBytes(old.Snapshot, old.Generation, key)
		if err != nil || !present {
			t.Fatalf("original victim %q: %t/%v", key, present, err)
		}
		preimages[key] = row
		barrier, _, err := rows.GetFloor(old.Snapshot, old.Generation, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: key})
		if err != nil {
			t.Fatal(err)
		}
		tombstone, _, err := rows.GetFloor(old.Snapshot, old.Generation, graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: key})
		if err != nil {
			t.Fatal(err)
		}
		oldBarriers[key], oldTombstones[key] = barrier, tombstone
	}
	if causal && (oldBarriers[victims[0]].HLC == (hlc.Timestamp{}) || oldTombstones[victims[1]].HLC == (hlc.Timestamp{})) {
		t.Fatal("implicit endpoints did not retain the original crossed floors")
	}
	stage := runtime.tarp.stage
	var rejectedCalls int
	runtime.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, b graphstore.Writer,
		keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		if err := stage(ctx, gen, snap, b, keys, writer); err != nil {
			return err
		}
		rejectedCalls++
		return &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject exact prefix Delete")}
	}
	request := &pb.DeleteVerticesByPrefixRequest{Prefix: "p:", Limit: 2}
	if _, err := svc.DeleteVerticesByPrefix(ctx, request); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("rejected prefix Delete = %v", err)
	}
	pending := svc.pendingLocalMutation
	if pending == nil || !pending.applied || !slices.Equal(pending.mutation.GetOp().GetDeleteVertices().GetKeys(), victims) {
		t.Fatalf("retained prefix effect = %+v", pending)
	}
	if count := runtime.graph.VertexCount(); count != 1 {
		t.Fatalf("applied Vertex count after the rejected append = %d", count)
	}
	original, err := encodeRelayRecord(pending.walOp, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PutVertex(ctx, &pb.PutVertexRequest{Vertex: seed("blocked-retry")}); connect.CodeOf(err) != connect.CodeUnavailable ||
		svc.pendingLocalMutation != pending || svc.LocalSeq(runtime.clock.NodeID()) != originalSeq || rejectedCalls != 2 {
		t.Fatalf("second WAL refusal changed its owner: %v, calls %d", err, rejectedCalls)
	}
	runtime.tarp.stage = stage
	if err := runtime.GraphStore().UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, b graphstore.Writer) error {
		return runtime.graph.StoreRows(ctx, rows, snap, b, gen, graphcache.StorageKeys[string]{Vertices: victims})
	}); !errors.Is(err, graphcache.ErrStoredVertexAbsencePending) {
		t.Fatalf("a generic writer could publish pending prefix victims: %v", err)
	}
	stamp := pending.mutation.GetHlc().GetWallNs() + 1
	edgePeer := hlc.NodeID{2}
	contribution := graphcache.ContribID{1}
	implicit := &pb.Mutation{
		Origin: edgePeer[:], Seq: 1, Hlc: newHLC(stamp, edgePeer),
		Op: &pb.MutationOp{Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
			Edge: &pb.Edge{Tail: victims[0], Head: "implicit-endpoint", Weight: 2}, ContribId: contribution[:],
		}}},
	}
	put := func(peer hlc.NodeID, key string) *pb.Mutation {
		return &pb.Mutation{Origin: peer[:], Seq: 1, Hlc: newHLC(stamp, peer),
			Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: seed(key)}}},
		}
	}
	for _, peer := range []*pb.Mutation{implicit, put(hlc.NodeID{3}, victims[1])} {
		id := hlc.NodeID(peer.GetOrigin())
		if err := svc.ApplyMutation(ctx, peer); connect.CodeOf(err) != connect.CodeUnavailable {
			t.Fatalf("peer %x crossed an unrepaired prefix victim: %v", id, err)
		}
		if queued := svc.pendingMutations[id][1]; queued == nil || queued.applied || svc.LocalSeq(id) != 0 {
			t.Fatalf("intersecting peer %x changed its applied/durable state: %+v", id, queued)
		}
	}
	if err := svc.ApplyMutation(ctx, put(hlc.NodeID{4}, "outside")); err != nil || svc.LocalSeq(hlc.NodeID{4}) != 1 || svc.pendingLocalMutation != pending {
		t.Fatalf("disjoint peer did not publish independently: %v", err)
	}
	checkRows := func(view *graphstore.ReadView, present bool) {
		t.Helper()
		for _, key := range victims {
			vertex, found, err := rows.GetVertexBytes(view.Snapshot, view.Generation, key)
			before := preimages[key]
			if err != nil || found != present || found && (vertex.HLC != before.HLC ||
				!vertex.Expiration.Equal(before.Expiration) || !bytes.Equal(vertex.Value, before.Value)) {
				t.Fatalf("victim %q row: %v/%t/%v, want presence %t", key, vertex, found, err, present)
			}
			for _, kind := range []graphstore.FloorKind{graphstore.VertexBarrier, graphstore.VertexTombstone} {
				want := graphstore.Floor{}
				switch {
				case kind == graphstore.VertexBarrier && present:
					want = oldBarriers[key]
				case kind == graphstore.VertexTombstone && present:
					want = oldTombstones[key]
				case kind == graphstore.VertexTombstone && causal:
					want = graphstore.Floor{HLC: hlcFromProto(pending.mutation.GetHlc()),
						Expiration: prototime.Expiration(pending.mutation.GetTombstoneExpiration())}
				}
				floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{Kind: kind, Key: key})
				if err != nil || found != (want.HLC != (hlc.Timestamp{})) || floor.HLC != want.HLC || !floor.Expiration.Equal(want.Expiration) {
					t.Fatalf("victim %q floor %d: %+v/%t/%v, want %+v", key, kind, floor, found, err, want)
				}
			}
		}
	}
	if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		checkRows(view, true)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PutVertex(ctx, &pb.PutVertexRequest{Vertex: seed("repair-trigger")}); err != nil || svc.pendingLocalMutation != nil {
		t.Fatalf("original Delete did not repair: %v", err)
	}
	checkRows(old, true)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, serving := openStoredPrefixRuntime(t, dir)
	if err := reopened.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		checkRows(view, false)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"p:keep", "outside", "repair-trigger"} {
		if got, err := serving.GetVertex(ctx, &pb.GetVertexRequest{Key: key}); err != nil || got.GetVertex().GetString_() != key {
			t.Fatalf("unrelated reopened Vertex %q = %v/%v", key, got, err)
		}
	}
	var matched bool
	if err := reopened.log.VisitRetained(func(entry mutationlog.Entry) error {
		m, ok := graphMutationFromLog(entry.Op)
		if ok && hlc.NodeID(m.GetOrigin()) == runtime.clock.NodeID() && m.GetSeq() == pending.mutation.GetSeq() {
			actual, err := encodeRelayRecord(entry.Op, 0)
			if err != nil || !bytes.Equal(actual, original) {
				t.Fatalf("repaired prefix relay changed the original frame: %v", err)
			}
			matched = true
		}
		return nil
	}); err != nil || !matched {
		t.Fatalf("exact repaired prefix frame missing after reopen: %t/%v", matched, err)
	}
	if causal {
		serving.WithTombstoneTTL(time.Hour)
		peer := hlc.NodeID{3}
		if err := serving.ApplyMutation(ctx, put(peer, victims[1])); err != nil || serving.LocalSeq(peer) != 1 {
			t.Fatalf("overlapping peer could not publish after original prefix repair: %v", err)
		}
	}
}

func TestOwnedFloorFreePrefixDeletePublishesDiskSearchRemoval(t *testing.T) {
	checkOwnedPrefixDeletePublishesDiskSearchRemoval(t, false)
}

func TestOwnedD4PrefixDeletePublishesDiskSearchRemoval(t *testing.T) {
	checkOwnedPrefixDeletePublishesDiskSearchRemoval(t, true)
}

func TestStagedGraphOnlyPrefixDeletePublishesWhileSearchSidecarIsUnavailable(t *testing.T) {
	ctx := t.Context()
	runtime, executor := openNamespacedStoredPrefixRuntime(t, t.TempDir())
	executor.WithTombstoneTTL(time.Hour)
	public := executor.Public()
	derived, err := tarpstorage.OpenSearch(ctx, t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = derived.Close() })
	config := tarpSearchStartup{
		corpus: "test", fingerprint: "prefix/v1",
		project:        func(_ string, v *pb.Vertex) search.Document { return search.Text(v.GetString_()) },
		analyzer:       search.NewAnalyzer(nil, search.WhitespaceTokenizer{}, nil),
		maxChangeBytes: 1 << 20, maxChangeKeys: 64,
	}
	if _, err := runtime.tarp.openDiskSearch(ctx, derived, config); err != nil {
		t.Fatal(err)
	}
	runtime.tarp.diskAdmission = true
	if _, err := public.PutVertex(ctx, &pb.PutVertexRequest{
		Vertex: &pb.Vertex{Key: "p:a", Value: &pb.Vertex_String_{String_: "alpha"}},
	}); err != nil {
		t.Fatal(err)
	}
	old, err := runtime.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	before, err := readTarpSearchCut(ctx, old.Snapshot, old.Generation)
	if err != nil {
		t.Fatal(err)
	}
	if err := derived.Close(); err != nil {
		t.Fatal(err)
	}
	if response, err := public.DeleteVerticesByPrefix(ctx, &pb.DeleteVerticesByPrefixRequest{Prefix: "p:", Limit: 1}); err != nil || response.GetDeleted() != 1 {
		t.Fatalf("prefix Delete could not publish during Search outage: %v, %v", response, err)
	}
	if got, err := public.GetVertex(ctx, &pb.GetVertexRequest{Key: "p:a"}); got != nil || connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("deleted Vertex remained visible: %v, %v", got, err)
	}
	if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		cut, err := readTarpSearchCut(ctx, view.Snapshot, view.Generation)
		if err != nil {
			return err
		}
		witness, err := runtime.TarpBackupWitness(view.Snapshot, view.Generation)
		if err != nil || witness.LocalSeq != 2 {
			t.Fatalf("prefix Delete relay = %+v, %v", witness, err)
		}
		checkSearchJournalPublications(t, view, before, cut, searchJournalPublication{digest: witness.Digest, keys: []string{"data:p:a"}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if cut, err := readTarpSearchCut(ctx, old.Snapshot, old.Generation); err != nil || cut != before {
		t.Fatalf("old pin changed its Search journal: %+v, %v", cut, err)
	}
}

func TestStagedGraphOnlyPrefixDeleteDoesNotRetainClosedWALAttempt(t *testing.T) {
	ctx := t.Context()
	runtime, executor := openNamespacedStoredPrefixRuntime(t, t.TempDir())
	executor.WithTombstoneTTL(time.Hour)
	public := executor.Public()
	if _, err := public.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "p:a"}}); err != nil {
		t.Fatal(err)
	}
	revision := runtime.GraphStore().CommittedRevision()
	if err := runtime.log.Close(); err != nil {
		t.Fatal(err)
	}
	if response, err := public.DeleteVerticesByPrefix(ctx, &pb.DeleteVerticesByPrefixRequest{Prefix: "p:", Limit: 1}); response != nil || connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, mutationlog.ErrClosed) {
		t.Fatalf("prefix Delete after WAL close = %v, %v", response, err)
	}
	if executor.pendingLocalMutation != nil || runtime.graph.VertexCount() != 1 || runtime.GraphStore().CommittedRevision() != revision {
		t.Fatal("a write that did not reach the WAL retained or published its prefix victims")
	}
}

func TestStagedGraphOnlyPrefixDeleteRollsBackWithoutExactRepairCut(t *testing.T) {
	ctx := t.Context()
	runtime, executor := openNamespacedStoredPrefixRuntime(t, t.TempDir())
	executor.WithTombstoneTTL(time.Hour)
	public := executor.Public()
	if _, err := public.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "p:a"}}); err != nil {
		t.Fatal(err)
	}
	before := runtime.GraphStore().CommittedRevision()
	refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse prefix Delete WAL")}
	write := runtime.tarp.stage
	runtime.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
		keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		if err := write(ctx, gen, snap, batch, keys, writer); err != nil {
			return err
		}
		return refusal
	}
	func() {
		gate := executor.lockPublicationGate("test_prefix_repair_cut", false)
		defer gate.Unlock()
		if err := executor.prepareLocalMutationLocked(); err != nil {
			t.Fatal(err)
		}
		stamp, expiration, err := executor.sampleDeleteStamp()
		if err != nil {
			t.Fatal(err)
		}
		var op *pb.MutationOp
		keys, stage, err := runtime.graph.BeginGraphOnlyVertexPrefixDelete(ctx, "data:p:", 1, stamp, expiration, nil, nil, func(keys []string) error {
			op = vertexPrefixDeleteOp(keys)
			return executor.preflightLocalGraphDeleteLocked(op, stamp, expiration)
		})
		if err != nil || stage == nil || !slices.Equal(keys, []string{"data:p:a"}) {
			t.Fatalf("staged prefix scope = %v, %v", keys, err)
		}
		publication := stagedPublication{service: executor, graph: stage, requireExactVertexRepair: true}
		defer publication.leave()
		effect, err := executor.newLocalGraphDeleteEffectLocked(op, stamp, expiration, stage.Result().AcceptedIndexes())
		if err != nil {
			t.Fatal(err)
		}
		// Service-only maintenance may advance the revision independently of the
		// staged Vertex. The original cut is then unavailable for repair transfer.
		if err := runtime.GraphStore().Update(func(gen uint64, _ *tarp.Snapshot, batch *tarp.WriteBatch) error {
			batch.Put(append(tarpServiceKey(gen, 0xf0), 'x'), []byte("unrelated service row"))
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		var definite *mutationlog.DefiniteWALAbort
		if err := executor.publishStagedLocalVertexWALLocked(ctx, effect, false, &publication); !errors.Is(err, refusal) || !errors.As(err, &definite) {
			t.Fatalf("staged publication against changed repair cut = %v", err)
		}
	}()
	if executor.pendingLocalMutation != nil || runtime.GraphStore().CommittedRevision() != before+1 || runtime.graph.VertexCount() != 1 {
		t.Fatal("prefix effects outlived rejection without their original repair cut")
	}
	if got, err := public.GetVertex(ctx, &pb.GetVertexRequest{Key: "p:a"}); err != nil || got.GetVertex().GetKey() != "p:a" {
		t.Fatalf("rolled-back prefix victim = %v, %v", got, err)
	}
}

func checkOwnedPrefixDeletePublishesDiskSearchRemoval(t *testing.T, causal bool) {
	t.Helper()
	ctx := t.Context()
	runtime, svc := openStoredPrefixRuntime(t, t.TempDir())
	derived, err := tarpstorage.OpenSearch(ctx, t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = derived.Close() }()
	config := tarpSearchStartup{
		corpus: "test", fingerprint: "prefix/v1",
		project:        func(_ string, v *pb.Vertex) search.Document { return search.Text(v.GetString_()) },
		analyzer:       search.NewAnalyzer(nil, search.WhitespaceTokenizer{}, nil),
		maxChangeBytes: 1 << 20, maxChangeKeys: 64,
		options: []search.IndexOption{search.WithAnalysisLimits(search.SearchAnalysisLimits{MaxLiveTerms: 1})},
	}
	if _, err := runtime.tarp.openDiskSearch(ctx, derived, config); err != nil {
		t.Fatal(err)
	}
	runtime.tarp.diskAdmission = true
	if causal {
		svc.WithTombstoneTTL(time.Hour)
	}
	const key = "p:a"
	if _, err := svc.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: "alpha"}}}); err != nil {
		t.Fatal(err)
	}
	var before tarpSearchCut
	if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) (err error) {
		before, err = readTarpSearchCut(ctx, view.Snapshot, view.Generation)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	stage := runtime.tarp.stage
	runtime.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, b graphstore.Writer,
		keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		if causal {
			w, owned := writer.(*storedVertexWALWrite)
			if !owned || w.owner.absence == nil {
				t.Fatalf("causal prefix Delete used %T, want an exact terminal writer", writer)
			}
		} else if _, owned := writer.(*graphcache.StoredVertexAbsence[string, *pb.Vertex]); !owned {
			t.Fatalf("floor-free prefix Delete used %T, want an exact absence writer", writer)
		}
		return stage(ctx, gen, snap, b, keys, writer)
	}
	if result, err := svc.DeleteVerticesByPrefix(ctx, &pb.DeleteVerticesByPrefixRequest{Prefix: "p:", Limit: 1}); err != nil || result.GetDeleted() != 1 {
		t.Fatalf("owned prefix Delete with Search admission = %v/%v", result, err)
	}
	if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		cut, err := readTarpSearchCut(ctx, view.Snapshot, view.Generation)
		if err != nil || cut.last != before.last+1 {
			t.Fatalf("Search cut = %+v/%v, prior %+v", cut, err, before)
		}
		var changed []string
		err = visitTarpSearchChanges(ctx, view.Snapshot, view.Generation, cut, before.last, before.digest,
			config.maxChangeBytes, config.maxChangeKeys, func(_ uint64, key string) error {
				changed = append(changed, key)
				return nil
			})
		if err != nil || !slices.Equal(changed, []string{key}) {
			t.Fatalf("Search journal after exact prefix Delete = %v/%v", changed, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestStoredEdgePrefixDeleteRollbackScopeAndReopen(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	rt, svc := openStoredPrefixRuntime(t, dir)
	svc.WithTombstoneTTL(time.Hour)
	keys := []string{"p:0", "p:a", "p:a\x00", "p:b"}
	var edges []*pb.Edge
	for _, head := range keys {
		edges = append(edges, &pb.Edge{Tail: "tail", Head: head, Weight: 1})
	}
	if _, err := svc.PutEdges(ctx, &pb.PutEdgesRequest{Edges: edges}); err != nil {
		t.Fatal(err)
	}
	rangeSet := []graphcache.KeyRange{{Lower: "p:a", Upper: "p:c"}, {Lower: "tail", Upper: "tail\x00"}}
	scope, err := graphcache.NewQueryView(rangeSet, rangeSet)
	if err != nil {
		t.Fatal(err)
	}
	scoped := graphcache.WithQueryView(ctx, scope)
	req := &pb.DeleteEdgesByPrefixRequest{TailPrefix: "tail", HeadPrefix: "p:", Limit: 2}
	origin := rt.clock.NodeID()
	seq := svc.LocalSeq(origin)
	write := rt.tarp.stage
	rt.tarp.stage = func(ctx context.Context, g uint64, snap *tarp.Snapshot, b graphstore.Writer, changed graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		if _, ok := writer.(*graphcache.EdgeDeleteTransaction[string, *pb.Vertex]); !ok {
			t.Fatalf("prefix Delete used WAL writer %T", writer)
		}
		if err := write(ctx, g, snap, b, changed, writer); err != nil {
			return err
		}
		return &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject prefix Delete")}
	}
	if resp, err := svc.DeleteEdgesByPrefix(scoped, req); resp != nil || connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("rejected prefix Delete = %v, %v", resp, err)
	}
	rt.tarp.stage = write
	if got := svc.LocalSeq(origin); got != seq {
		t.Fatalf("rejected prefix Delete advanced origin to %d", got)
	}
	for _, head := range keys {
		if _, err := svc.GetEdge(ctx, &pb.GetEdgeRequest{Tail: "tail", Head: head}); err != nil {
			t.Fatalf("lost tail->%s after rejected WAL: %v", head, err)
		}
	}
	if resp, err := svc.DeleteEdgesByPrefix(scoped, req); err != nil || resp.GetDeleted() != 2 {
		t.Fatalf("retried prefix Delete = %v, %v", resp, err)
	}
	victims := latestPrefixMutation(t, rt.log).GetOp().GetDeleteEdges().GetEdges()
	if len(victims) != 2 || victims[0].Tail != "tail" || victims[1].Tail != "tail" || victims[0].Head != "p:a" || victims[1].Head != "p:a\x00" {
		t.Fatalf("wrong ordered WAL victims %v", victims)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	_, reopened := openStoredPrefixRuntime(t, dir)
	if got := reopened.LocalSeq(origin); got != seq+1 {
		t.Fatalf("reopened origin=%d, want %d", got, seq+1)
	}
	for _, head := range keys {
		_, err := reopened.GetEdge(ctx, &pb.GetEdgeRequest{Tail: "tail", Head: head})
		if head == "p:a" || head == "p:a\x00" {
			if connect.CodeOf(err) != connect.CodeNotFound {
				t.Fatalf("reopened victim %q returned %v", head, err)
			}
		} else if err != nil {
			t.Fatalf("reopened survivor %q returned %v", head, err)
		}
	}
}

func openNamespacedStoredPrefixRuntime(t *testing.T, dir string) (*ServingRuntime, *Executor) {
	t.Helper()
	ctx := t.Context()
	db, err := graphstore.Open(ctx, dir, hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](time.Hour)
	graph.RetainDanglingEdgeHistory()
	graphcache.EnableStorageKeyPrefixIndex(graph)
	stage, err := RestoreNamespacedGraphOnlyStorage(ctx, graph, db)
	if err != nil {
		t.Fatal(errors.Join(err, db.Close()))
	}
	rt, err := NewTarpGraphServingRuntime(ctx, graph, db, mutationlog.Options{Capacity: 16}, stage, keyspace.Version)
	if err != nil {
		t.Fatal(errors.Join(err, db.Close()))
	}
	t.Cleanup(func() { _ = rt.Close() })
	return rt, rt.Executor()
}

func openNamespacedReceiptPrefixRuntime(t *testing.T, dir string) (*ServingRuntime, *Executor) {
	t.Helper()
	ctx := t.Context()
	cfg := certifiedReceiptOrdinaryAddConfig(dir)
	db, err := graphstore.Open(ctx, cfg.Path, cfg.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](cfg.DefaultTTL)
	if err := cfg.ConfigureGraph(graph); err != nil {
		t.Fatal(errors.Join(err, db.Close()))
	}
	stage, err := RestoreNamespacedReceiptStorage(ctx, graph, db)
	if err != nil {
		t.Fatal(errors.Join(err, db.Close()))
	}
	rt, err := NewTarpReceiptServingRuntime(ctx, graph, db, stage, cfg, true)
	if err != nil {
		t.Fatal(errors.Join(err, db.Close()))
	}
	t.Cleanup(func() { _ = rt.Close() })
	return rt, rt.Executor()
}

func TestStoredProjectedPagesReserveResultsAndCursor(t *testing.T) {
	ctx := t.Context()
	runtime, executor := openNamespacedStoredPrefixRuntime(t, t.TempDir())
	public := executor.Public()
	second := "scan:b" + strings.Repeat("b", 4<<10)
	if _, err := public.PutEdges(ctx, &pb.PutEdgesRequest{Edges: []*pb.Edge{
		{Tail: "tail", Head: "scan:a", Weight: 1},
		{Tail: "tail", Head: second, Weight: 1},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := public.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
		Key: "scan:a", Value: &pb.Vertex_Bytes{Bytes: make([]byte, 32<<10)},
	}}); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name            string
		firstPageCalls  int
		lastPageCalls   int
		firstRetainCall int
		edge            bool
		scan            func(*testing.T, context.Context, uint32, []byte) ([]string, []byte, error)
	}{
		{"vertex keys", 4, 2, 1, false, func(_ *testing.T, ctx context.Context, limit uint32, cursor []byte) ([]string, []byte, error) {
			page, err := public.ScanVertexKeys(ctx, &pb.ScanVertexKeysRequest{Prefix: "scan:", Limit: limit, Cursor: cursor})
			return page.GetKeys(), page.GetNextCursor(), err
		}},
		{"edge keys", 13, 7, 6, true, func(t *testing.T, ctx context.Context, limit uint32, cursor []byte) ([]string, []byte, error) {
			t.Helper()
			page, err := public.ScanEdges(ctx, &pb.ScanEdgesRequest{TailPrefix: "tail", HeadPrefix: "scan:", Limit: limit, Cursor: cursor})
			var heads []string
			for _, edge := range page.GetEdges() {
				if edge.GetTail() != "tail" || edge.GetWeight() != 1 {
					t.Fatalf("invalid detached Edge %q/%v", edge.GetTail(), edge.GetWeight())
				}
				heads = append(heads, edge.GetHead())
			}
			return heads, page.GetNextCursor(), err
		}},
	}
	refused := connect.NewError(connect.CodeResourceExhausted, errors.New("test response reservation"))
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, limit := range []uint32{1, 2} {
				var calls int
				limited := requestbudget.WithResponseMaterialization(ctx, func(uint64) error {
					calls++
					if calls == 2 {
						return refused
					}
					return nil
				})
				keys, cursor, err := tc.scan(t, limited, limit, nil)
				if len(keys) != 0 || len(cursor) != 0 || calls != 2 || !errors.Is(err, refused) {
					t.Fatalf("limit %d published past the reservation (%d keys, %d cursor bytes, %d charges): %v", limit, len(keys), len(cursor), calls, err)
				}
				if pins := runtime.GraphStore().StorageObservation().GraphReadViews; pins != 0 {
					t.Fatalf("refusal kept %d GraphStore pins", pins)
				}
			}
			var charges []uint64
			admitted := requestbudget.WithResponseMaterialization(ctx, func(bytes uint64) error {
				charges = append(charges, bytes)
				return nil
			})
			keys, cursor, err := tc.scan(t, admitted, 1, nil)
			if err != nil || !slices.Equal(keys, []string{"scan:a"}) || len(cursor) == 0 || len(charges) != tc.firstPageCalls {
				t.Fatalf("first page = %v/%d/%v: %v", keys, len(cursor), charges, err)
			}
			if tc.edge {
				if charges[0] <= 2*vertexPositionBytes || charges[0] >= 32<<10 ||
					charges[len(charges)-1] >= 32<<10 || charges[tc.firstRetainCall] <= charges[len(charges)-1] {
					t.Fatalf("Edge read did not separate its raw row allowance from the detached response: %v", charges)
				}
			} else if charges[tc.firstRetainCall] >= charges[len(charges)-1] || slices.Max(charges) >= 32<<10 {
				t.Fatalf("Vertex key page retained more than its key and cursor: %v", charges)
			}
			charges = nil
			keys, cursor, err = tc.scan(t, admitted, 1, cursor)
			if err != nil || !slices.Equal(keys, []string{second}) || len(cursor) != 0 ||
				len(charges) != tc.lastPageCalls || charges[len(charges)-1] <= uint64(len(second)) {
				t.Fatalf("final page returned %d keys, %d cursor bytes, charges %v: %v", len(keys), len(cursor), charges, err)
			}
		})
	}
}

func TestStoredEdgePageWorkspaceHidesDeniedPairWidth(t *testing.T) {
	ctx := t.Context()
	rt, executor := openStoredPrefixRuntime(t, t.TempDir())
	const tail, permitted = "tail", "public:a"
	if _, err := executor.PutEdges(ctx, &pb.PutEdgesRequest{Edges: []*pb.Edge{
		{Tail: tail, Head: permitted, Weight: 1},
		{Tail: tail, Head: "hidden:a", Weight: 1},
	}}); err != nil {
		t.Fatal(err)
	}
	all := []graphcache.KeyRange{{}}
	scope, err := graphcache.NewQueryViewWithEdgeFilters(all, all, []graphcache.EdgeRangeFilter{
		{Included: []graphcache.KeyPairRange{{Tail: graphcache.KeyRange{}, Head: graphcache.KeyRange{Lower: "public:", Upper: "public;"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	scoped := graphcache.WithQueryView(ctx, scope)
	quota := 2*edgeTailPivotWork + 24<<10
	read := func(limit uint64, prefix string) ([]uint64, []uint64, *pb.ScanEdgesResponse, error) {
		t.Helper()
		var requested, settled []uint64
		input := requestbudget.WithResponseWorkspace(scoped, func(uint64) error {
			t.Fatal("Edge page fell back to the request-lifetime reservation")
			return nil
		}, requestbudget.ResponseWorkspace{
			Reserve: func(current uint64) error {
				requested = append(requested, current)
				if current > limit {
					return connect.NewError(connect.CodeResourceExhausted, errors.New("Edge read budget consumed"))
				}
				return nil
			},
			Finish: func(retained uint64) error {
				if pins := rt.GraphStore().StorageObservation().GraphReadViews; pins != 0 {
					t.Fatalf("page released workspace with %d retained read pins", pins)
				}
				settled = append(settled, retained)
				return nil
			},
		})
		resp, err := executor.ScanEdges(input, &pb.ScanEdgesRequest{TailPrefix: tail, HeadPrefix: prefix, Limit: 1})
		return requested, settled, resp, err
	}
	before, retained, response, err := read(quota, "")
	if err != nil || len(response.GetEdges()) != 1 || response.GetEdges()[0].GetHead() != permitted ||
		len(retained) != 1 || retained[0] == 0 || retained[0] >= 24<<10 {
		t.Fatalf("admitted Edge page = %v, %v; retained = %v", response, err, retained)
	}
	if _, err := executor.PutEdges(ctx, &pb.PutEdgesRequest{Edges: []*pb.Edge{
		{Tail: tail, Head: "hidden:b" + strings.Repeat("x", 16<<10), Weight: 1},
	}}); err != nil {
		t.Fatal(err)
	}
	after, settled, response, err := read(quota, "")
	if err != nil || len(response.GetEdges()) != 1 || response.GetEdges()[0].GetHead() != permitted ||
		!slices.Equal(after, before) || !slices.Equal(settled, retained) {
		t.Fatalf("denied pair influenced admitted page or capacity: %v/%v/%v/%v", response, err, after, settled)
	}
	_, settled, response, err = read(2*edgeTailPivotWork, "")
	if response != nil || connect.CodeOf(err) != connect.CodeResourceExhausted || !slices.Equal(settled, []uint64{0}) {
		t.Fatalf("refused fixed workspace yielded a page or owned bytes: %v/%v/%v", response, err, settled)
	}
	_, settled, response, err = read(quota, "nonmatching:")
	if err != nil || len(response.GetEdges()) != 0 || !slices.Equal(settled, []uint64{vertexPositionBytes}) {
		t.Fatalf("empty page kept transient workspace: %v/%v/%v", response, err, settled)
	}
}

func countWorkspace(t *testing.T, ctx context.Context, db *graphstore.DB, reserve func(uint64) error) context.Context {
	t.Helper()
	settled := false
	t.Cleanup(func() {
		if !settled {
			t.Error("count did not settle its read workspace")
		}
	})
	return requestbudget.WithResponseWorkspace(ctx, func(uint64) error {
		t.Fatal("count fell back to a request-lifetime reservation")
		return nil
	}, requestbudget.ResponseWorkspace{
		Reserve: reserve,
		Finish: func(retained uint64) error {
			if pins := db.StorageObservation().GraphReadViews; settled || retained != 0 || pins != 0 {
				t.Fatalf("count settlement: previously settled=%t retained=%d pins=%d", settled, retained, pins)
			}
			settled = true
			return nil
		},
	})
}

func TestStoredVertexCountAdmitsElapsedKeyAcrossCertifiedRetry(t *testing.T) {
	ctx := t.Context()
	rt, executor := openStoredPrefixRuntime(t, t.TempDir())
	db := rt.GraphStore()
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	expires := time.Now().Add(-time.Minute)
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		if err := rows.PutVertex(w, gen, "count:a", graphstore.Vertex[*pb.Vertex]{}); err != nil {
			return err
		}
		return rows.PutVertex(w, gen, "count:b"+strings.Repeat("x", 32<<10), graphstore.Vertex[*pb.Vertex]{Expiration: expires})
	}); err != nil {
		t.Fatal(err)
	}
	var widths []int
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		for _, err := range rows.LiveVertexKeyRangeWithReadAdmission(ctx, view.Rows(), "count:", "count;", nil, false, time.Now(), func(width int) error {
			widths = append(widths, width)
			return nil
		}) {
			if err != nil {
				return err
			}
		}
		return nil
	}); err != nil || len(widths) != 2 || widths[1] < 32<<10 {
		t.Fatalf("expected a visited wide elapsed key: widths=%v err=%v", widths, err)
	}
	exact := 2*vertexPositionBytes + 4*uint64(widths[1])
	t.Logf("elapsed key width=%d, read workspace=%d", widths[1], exact)
	request := &pb.CountVerticesByPrefixRequest{Prefix: "count:"}
	refused := connect.NewError(connect.CodeResourceExhausted, errors.New("test count workspace"))
	limited := countWorkspace(t, ctx, db, func(bytes uint64) error {
		if bytes > exact-1 {
			return refused
		}
		return nil
	})
	if resp, err := executor.CountVerticesByPrefix(limited, request); resp != nil || !errors.Is(err, refused) {
		t.Fatalf("elapsed key bypassed admission or produced a partial count: %v/%v", resp, err)
	}
	attempts := 0
	admitted := countWorkspace(t, ctx, db, func(bytes uint64) error {
		if bytes > exact {
			return refused
		}
		if bytes == exact {
			attempts++
			if attempts == 1 {
				completeTestPublicationInterval(t, executor)
			}
		}
		return nil
	})
	if resp, err := executor.CountVerticesByPrefix(admitted, request); err != nil || resp.GetCount() != 1 || attempts != 2 {
		t.Fatalf("certified retry count=%v err=%v attempts=%d", resp, err, attempts)
	}
	canceled, cancel := context.WithCancel(ctx)
	defer cancel()
	canceled = countWorkspace(t, canceled, db, func(bytes uint64) error {
		if bytes == exact {
			cancel()
		}
		return canceled.Err()
	})
	if resp, err := executor.CountVerticesByPrefix(canceled, request); resp != nil || connect.CodeOf(err) != connect.CodeCanceled || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled row yielded a count or lost its context error: %v/%v", resp, err)
	}
}

func TestStoredEdgeDryRunUsesScopedFoldWorkspace(t *testing.T) {
	ctx := t.Context()
	rt, executor := openStoredPrefixRuntime(t, t.TempDir())
	const tail = "tail"
	wide := "public:b" + strings.Repeat("x", 16<<10)
	if _, err := executor.PutEdges(ctx, &pb.PutEdgesRequest{Edges: []*pb.Edge{
		{Tail: tail, Head: "public:a", Weight: 1},
		{Tail: tail, Head: wide, Weight: 2},
	}}); err != nil {
		t.Fatal(err)
	}
	db := rt.GraphStore()
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	var widths []int
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		_, err := rows.OrderedEdgeAtWithReadCharge(ctx, view.Rows(), graphstore.EdgeKey[string]{Tail: tail, Head: wide}, time.Now(), func(width int) error {
			widths = append(widths, width)
			return nil
		})
		return err
	}); err != nil || len(widths) < 4 || widths[len(widths)-1] <= slices.Max(widths[:len(widths)-1]) {
		t.Fatalf("expected a wider canonical Source read after endpoint and header probes: widths=%v err=%v", widths, err)
	}
	sourceWidth := widths[len(widths)-1]
	exact := 2*edgeTailPivotWork + 2*vertexPositionBytes + vertexFetchFactor*uint64(sourceWidth)
	t.Logf("Source read width=%d, scoped read workspace=%d", sourceWidth, exact)
	all := []graphcache.KeyRange{{}}
	scope, err := graphcache.NewQueryViewWithEdgeFilters(all, all, []graphcache.EdgeRangeFilter{
		{Included: []graphcache.KeyPairRange{{Tail: graphcache.KeyRange{}, Head: graphcache.KeyRange{Lower: "public:", Upper: "public;"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	refused := connect.NewError(connect.CodeResourceExhausted, errors.New("test Source fold workspace"))
	read := func(quota uint64, limit uint32) (*pb.DeleteEdgesByPrefixResponse, []uint64, error) {
		t.Helper()
		revision := db.CommittedRevision()
		var quotes []uint64
		input := countWorkspace(t, graphcache.WithQueryView(ctx, scope), db, func(bytes uint64) error {
			quotes = append(quotes, bytes)
			if bytes > quota {
				return refused
			}
			return nil
		})
		resp, err := executor.DeleteEdgesByPrefix(input, &pb.DeleteEdgesByPrefixRequest{TailPrefix: tail, Limit: limit, DryRun: true})
		if db.CommittedRevision() != revision {
			t.Fatal("dry run changed the committed graph")
		}
		return resp, quotes, err
	}
	resp, quotes, err := read(exact-1, 2)
	if resp != nil || !errors.Is(err, refused) || len(quotes) == 0 || quotes[len(quotes)-1] != exact {
		t.Fatalf("Source fold refusal leaked a count or missed the exact quote: %v/%v/%v", resp, quotes, err)
	}
	if resp, _, err := read(exact-1, 1); err != nil || resp.GetDeleted() != 1 {
		t.Fatalf("smaller victim limit visited the wide second pair: %v/%v", resp, err)
	}
	resp, before, err := read(exact, 2)
	if err != nil || resp.GetDeleted() != 2 || len(before) == 0 || slices.Max(before) != exact {
		t.Fatalf("exact Source budget did not admit both pairs: %v/%v/%v", resp, before, err)
	}
	if _, err := executor.PutEdges(ctx, &pb.PutEdgesRequest{Edges: []*pb.Edge{
		{Tail: tail, Head: "hidden:a" + strings.Repeat("x", 48<<10), Weight: 1},
	}}); err != nil {
		t.Fatal(err)
	}
	resp, after, err := read(exact, 2)
	if err != nil || resp.GetDeleted() != 2 || !slices.Equal(after, before) {
		t.Fatalf("earlier excluded pair changed the scoped count or its workspace: %v/%v != %v, err=%v", resp, after, before, err)
	}
}

func TestStoredEdgePrefixDeleteWithoutTombstoneRetention(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	rt, svc := openNamespacedStoredPrefixRuntime(t, dir)
	svc.WithTombstoneTTL(time.Hour)
	public := svc.Public()
	edge := func(head string) *pb.Edge { return &pb.Edge{Tail: "tail", Head: head, Weight: 1} }
	if _, err := public.PutEdges(ctx, &pb.PutEdgesRequest{Edges: []*pb.Edge{edge("p:a"), edge("p:b"), edge("p:c"), edge("outside")}}); err != nil {
		t.Fatal(err)
	}
	if _, err := public.DeleteEdges(ctx, &pb.DeleteEdgesRequest{Edges: []*pb.EdgeKey{{Tail: "tail", Head: "p:a"}}}); err != nil {
		t.Fatal(err)
	}
	expired := edge("p:b")
	expired.Expiration = timestamppb.New(time.Now().Add(-time.Minute))
	if _, err := public.PutEdges(ctx, &pb.PutEdgesRequest{Edges: []*pb.Edge{expired}}); err != nil {
		t.Fatal(err)
	}
	if _, err := public.AddEdges(ctx, &pb.AddEdgesRequest{Edges: []*pb.Edge{edge("p:a"), edge("p:b")}}); err != nil {
		t.Fatal(err)
	}
	svc.WithTombstoneTTL(0)
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	old, err := rt.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	pair := graphstore.EdgeKey[string]{Tail: "data:tail", Head: "data:p:a"}
	barrierPair := graphstore.EdgeKey[string]{Tail: pair.Tail, Head: "data:p:b"}
	d4, err := rows.ReadEdgeCausalFloors(ctx, old.Rows(), pair)
	if err != nil || d4.Tombstone.HLC == (hlc.Timestamp{}) {
		t.Fatalf("fixture lacks original D4: %+v/%v", d4, err)
	}
	d3, err := rows.ReadEdgeCausalFloors(ctx, old.Rows(), barrierPair)
	if err != nil || d3.Barrier == (hlc.Timestamp{}) {
		t.Fatalf("fixture lacks original D3: %+v/%v", d3, err)
	}
	check := func(view *graphstore.ReadView, present bool) {
		t.Helper()
		for candidate, want := range map[graphstore.EdgeKey[string]]graphstore.EdgeCausalFloors{pair: d4, barrierPair: d3} {
			got, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), candidate)
			if !present {
				want.Barrier = hlc.Timestamp{}
			}
			if err != nil || want.Barrier != got.Barrier || want.Tombstone.HLC != got.Tombstone.HLC ||
				!want.Tombstone.Expiration.Equal(got.Tombstone.Expiration) {
				t.Fatalf("floor-free Delete floors for %v = %+v/%v, want %+v", candidate, got, err, want)
			}
			if present {
				if _, found, err := rows.GetEdge(view.Snapshot, view.Generation, candidate); err != nil || !found {
					t.Fatalf("expected original bucket %v: %t/%v", candidate, found, err)
				}
			} else if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, candidate); err != nil {
				t.Fatalf("floor-free Delete retained a bucket or Source: %v", err)
			}
		}
	}
	origin := rt.NodeID()
	seq := svc.LocalSeq(origin)
	write := rt.tarp.stage
	rejected := errors.New("reject floor-free prefix Delete")
	rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		if _, ok := writer.(*graphcache.EdgeDeleteTransaction[string, *pb.Vertex]); !ok {
			t.Fatalf("floor-free prefix Delete used writer %T", writer)
		}
		if err := write(ctx, gen, snap, batch, keys, writer); err != nil {
			return err
		}
		return &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: rejected}
	}
	req := &pb.DeleteEdgesByPrefixRequest{TailPrefix: "tail", HeadPrefix: "p:", Limit: 2}
	if res, err := public.DeleteEdgesByPrefix(ctx, req); res != nil || !errors.Is(err, rejected) || svc.LocalSeq(origin) != seq {
		t.Fatalf("rejected floor-free Delete changed publication: %+v/%v", res, err)
	}
	rt.tarp.stage = write
	if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error { check(view, true); return nil }); err != nil {
		t.Fatal(err)
	}
	if res, err := public.DeleteEdgesByPrefix(ctx, req); err != nil || res.GetDeleted() != 2 || svc.LocalSeq(origin) != seq+1 {
		t.Fatalf("floor-free Delete = %+v/%v", res, err)
	}
	logged := latestPrefixMutation(t, rt.log)
	victims := logged.GetOp().GetDeleteEdges().GetEdges()
	if logged.GetTombstoneExpiration() != nil || len(victims) != 2 || victims[0].GetTail() != pair.Tail || victims[1].GetTail() != pair.Tail ||
		victims[0].GetHead() != pair.Head || victims[1].GetHead() != barrierPair.Head {
		t.Fatalf("floor-free WAL did not retain the exact ordered scope: %v", logged)
	}
	check(old, true)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, next := openNamespacedStoredPrefixRuntime(t, dir)
	if err := reopened.GraphStore().WithReadView(func(view *graphstore.ReadView) error { check(view, false); return nil }); err != nil {
		t.Fatal(err)
	}
	for _, survivor := range []string{"p:c", "outside"} {
		if _, err := next.Public().GetEdge(ctx, &pb.GetEdgeRequest{Tail: "tail", Head: survivor}); err != nil {
			t.Fatalf("floor-free Delete widened into %q: %v", survivor, err)
		}
	}
}

func TestReceiptEdgePrefixDeleteOnCertifiedTopologyWithoutTombstoneRetention(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	cfg := durableRuntimeTestConfig(dir)
	cfg.NamespaceFormat = keyspace.Version
	cfg.ConfigureGraph = func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
		graph.RetainDanglingEdgeHistory()
		graphcache.EnableStorageKeyPrefixIndex(graph)
		return nil
	}
	seed, service := openTarpReceiptTestRuntime(t, dir, cfg, true)
	for _, head := range []string{"p:a", "p:b", "p:c", "outside"} {
		_, err := service.Public().PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "tail", Head: head, Weight: 2}})
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}

	// Exercise the Receipt relay on the certified partition before electing
	// this storage policy in the Receipt provider.
	reopen := func() *ServingRuntime {
		t.Helper()
		db, err := graphstore.OpenExisting(ctx, dir, cfg.NodeID)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](cfg.DefaultTTL)
		if err := cfg.ConfigureGraph(graph); err != nil {
			t.Fatal(err)
		}
		stage, err := RestoreNamespacedGraphOnlyStorage(ctx, graph, db)
		if err != nil {
			t.Fatal(err)
		}
		rt, err := NewTarpReceiptServingRuntime(ctx, graph, db, stage, cfg, false)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rt.Close() })
		rt.Executor().WithTombstoneTTL(0)
		if !rt.ReceiptsEnabled() || !graph.UsesSettledUnprojectedEdgeHeaders() {
			t.Fatal("fixture lacks certified Receipt topology")
		}
		return rt
	}
	rt := reopen()
	s := rt.Executor()
	public := s.Public()
	tail := keyspace.DataPrefix + "tail"
	first := graphcache.EdgeKey[string]{Tail: tail, Head: keyspace.DataPrefix + "p:a"}
	second := graphcache.EdgeKey[string]{Tail: tail, Head: keyspace.DataPrefix + "p:b"}
	candidates := []graphcache.EdgeKey[string]{first, second}
	for _, key := range candidates {
		if !rt.graph.UsesUnprojectedEdgePrefixCandidates([]graphcache.EdgeKey[string]{key}) {
			t.Fatalf("fixture retained an Edge descriptor for %v", key)
		}
	}
	seq := s.LocalSeq(cfg.NodeID)
	noMatch := &pb.DeleteEdgesByPrefixRequest{TailPrefix: "tail", HeadPrefix: "unrelated:", Limit: 2}
	if got, err := public.DeleteEdgesByPrefix(ctx, noMatch); err != nil || got.GetDeleted() != 0 || s.LocalSeq(cfg.NodeID) != seq {
		t.Fatalf("unrelated prefix = %v/%v, Origin %d", got, err, s.LocalSeq(cfg.NodeID))
	}
	dryRun := &pb.DeleteEdgesByPrefixRequest{TailPrefix: "tail", HeadPrefix: "p:", Limit: 2, DryRun: true}
	if got, err := public.DeleteEdgesByPrefix(ctx, dryRun); err != nil || got.GetDeleted() != 2 || s.LocalSeq(cfg.NodeID) != seq {
		t.Fatalf("dry run = %v/%v, Origin %d", got, err, s.LocalSeq(cfg.NodeID))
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
	check := func(view *graphstore.ReadView, deleted bool) {
		t.Helper()
		for _, candidate := range candidates {
			key := graphstore.EdgeKey[string](candidate)
			if deleted {
				if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, key); err != nil {
					t.Fatalf("deleted Edge %v retained rows: %v", key, err)
				}
			} else {
				if _, found, err := rows.GetEdge(view.Snapshot, view.Generation, key); err != nil || !found {
					t.Fatalf("original Edge %v = %t/%v", key, found, err)
				}
			}
			floors, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), key)
			if err != nil || floors != (graphstore.EdgeCausalFloors{}) {
				t.Fatalf("floor-free prefix changed floors for %v: %+v/%v", key, floors, err)
			}
		}
	}
	write := rt.tarp.stage
	rejected := errors.New("definite Receipt prefix WAL refusal")
	rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		if _, ok := writer.(*graphcache.EdgeDeleteTransaction[string, *pb.Vertex]); !ok || !slices.Equal(keys.Edges, candidates) {
			t.Fatalf("Receipt prefix writer/scope = %T/%v", writer, keys.Edges)
		}
		if err := write(ctx, gen, snap, batch, keys, writer); err != nil {
			return err
		}
		return &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: rejected}
	}
	req := &pb.DeleteEdgesByPrefixRequest{TailPrefix: "tail", HeadPrefix: "p:", Limit: 2}
	got, err := public.DeleteEdgesByPrefix(ctx, req)
	rt.tarp.stage = write
	if got != nil || !errors.Is(err, rejected) || s.LocalSeq(cfg.NodeID) != seq || rt.graph.EdgeCount() != 4 {
		t.Fatalf("refused prefix = %v/%v, Origin %d, Edges %d", got, err, s.LocalSeq(cfg.NodeID), rt.graph.EdgeCount())
	}
	if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error { check(view, false); return nil }); err != nil {
		t.Fatal(err)
	}
	if got, err := public.DeleteEdgesByPrefix(ctx, req); err != nil || got.GetDeleted() != 2 || s.LocalSeq(cfg.NodeID) != seq+1 || rt.graph.EdgeCount() != 2 {
		t.Fatalf("retried prefix = %v/%v, Origin %d, Edges %d", got, err, s.LocalSeq(cfg.NodeID), rt.graph.EdgeCount())
	}
	logged := latestPrefixMutation(t, rt.log)
	victims := logged.GetOp().GetDeleteEdges().GetEdges()
	if logged.GetTombstoneExpiration() != nil || len(victims) != 2 || victims[0].GetTail() != tail || victims[1].GetTail() != tail ||
		victims[0].GetHead() != first.Head || victims[1].GetHead() != second.Head {
		t.Fatalf("floor-free Receipt WAL did not retain the exact ordered scope: %v", logged)
	}
	check(old, false)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := reopen()
	if err := reopened.GraphStore().WithReadView(func(view *graphstore.ReadView) error { check(view, true); return nil }); err != nil {
		t.Fatal(err)
	}
	for _, survivor := range []string{"p:c", "outside"} {
		if _, err := reopened.Executor().Public().GetEdge(ctx, &pb.GetEdgeRequest{Tail: "tail", Head: survivor}); err != nil {
			t.Fatalf("floor-free Receipt prefix widened into %q: %v", survivor, err)
		}
	}
}

func TestStoredEdgePrefixDeleteMasksOwnedVertexAbsence(t *testing.T) {
	for _, tc := range []struct {
		name string
		ttl  time.Duration
	}{{"floor-free", 0}, {"causal", time.Hour}} {
		t.Run(tc.name, func(t *testing.T) {
			for _, endpoint := range []string{"tail", "head"} {
				t.Run(endpoint, func(t *testing.T) { checkStoredEdgePrefixDeleteMasksOwnedVertexAbsence(t, endpoint, tc.ttl) })
			}
		})
	}
}

func checkStoredEdgePrefixDeleteMasksOwnedVertexAbsence(t *testing.T, endpoint string, ttl time.Duration) {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	seed, svc := openNamespacedStoredPrefixRuntime(t, dir)
	svc.WithTombstoneTTL(ttl)
	vertices := make([]*pb.Vertex, 0, 4)
	for _, key := range []string{"common", "p:a", "p:b", "p:c"} {
		vertices = append(vertices, &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: key}})
	}
	if _, err := svc.Public().PutVertices(ctx, &pb.PutVerticesRequest{Vertices: vertices}); err != nil {
		t.Fatal(err)
	}
	var edges []*pb.Edge
	request := &pb.DeleteEdgesByPrefixRequest{TailPrefix: "p:", Limit: 1}
	for _, key := range []string{"p:a", "p:b", "p:c"} {
		edge := &pb.Edge{Tail: key, Head: "common", Weight: 1}
		if endpoint == "head" {
			edge.Tail, edge.Head = edge.Head, edge.Tail
			request.TailPrefix, request.HeadPrefix = "", "p:"
		}
		edges = append(edges, edge)
	}
	if _, err := svc.Public().PutEdges(ctx, &pb.PutEdgesRequest{Edges: edges}); err != nil {
		t.Fatal(err)
	}
	victim := graphstore.EdgeKey[string]{Tail: "data:" + edges[1].Tail, Head: "data:" + edges[1].Head}
	if ttl > 0 {
		if _, err := svc.Public().DeleteEdges(ctx, &pb.DeleteEdgesRequest{Edges: []*pb.EdgeKey{{Tail: edges[1].Tail, Head: edges[1].Head}}}); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.Public().AddEdges(ctx, &pb.AddEdgesRequest{Edges: edges[1:2]}); err != nil {
			t.Fatal(err)
		}
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	rt, svc := openNamespacedStoredPrefixRuntime(t, dir)
	svc.WithTombstoneTTL(ttl)
	if resident := rt.GraphCache().SnapshotVertices(); len(resident) != 0 || rt.graph.VertexCount() != 4 {
		t.Fatalf("startup did not omit all permanent connected descriptors: %v", resident)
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
	originalFloors, err := rows.ReadEdgeCausalFloors(ctx, old.Rows(), victim)
	if err != nil || ttl > 0 && originalFloors.Tombstone.HLC == (hlc.Timestamp{}) {
		t.Fatalf("fixture did not reopen with selected D4: %+v/%v", originalFloors, err)
	}
	checkEdges := func(view *graphstore.ReadView, middlePresent bool) {
		t.Helper()
		for i, edge := range edges {
			key := graphstore.EdgeKey[string]{Tail: "data:" + edge.Tail, Head: "data:" + edge.Head}
			_, found, err := rows.GetEdge(view.Snapshot, view.Generation, key)
			if err != nil || found != (i != 1 || middlePresent) {
				t.Fatalf("physical Edge %v present=%t, middle=%t, err=%v", key, found, middlePresent, err)
			}
		}
	}
	peer := hlc.NodeID{8}
	remove := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: peer[:], Seq: 1, Hlc: newHLC(rt.clock.Now().WallNs, peer),
		Op: &pb.MutationOp{Op: &pb.MutationOp_DeleteVertex{DeleteVertex: &pb.DeleteVertexRequest{Key: "data:p:a"}}}}
	if ttl > 0 {
		remove.TombstoneExpiration = timestamppb.New(time.Unix(0, remove.GetHlc().GetWallNs()).Add(ttl))
	}
	write := rt.tarp.stage
	vertexRejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject Vertex Delete")}
	rt.tarp.stage = func(context.Context, uint64, *tarp.Snapshot, graphstore.Writer, graphcache.StorageKeys[string], graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		return vertexRejected
	}
	err = retainPeerGraphOriginalForTest(t, svc, remove)
	rt.tarp.stage = write
	if !errors.Is(err, vertexRejected) {
		t.Fatalf("pending Vertex Delete = %v", err)
	}
	pending := svc.provedPeerGraphOwner(peer)
	if pending == nil || !pending.applied || !edgePrefixOwnsVertexAbsences(pending.walOp) || svc.publicationFaultCount != 1 {
		t.Fatal("missing original applied endpoint absence")
	}
	rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject Edge prefix Delete")}
	stagedDelete := ttl == 0 || rt.graph.UsesSettledUnprojectedEdgeHeaders()
	rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, w graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		if stagedDelete {
			if _, ok := writer.(*graphcache.EdgeDeleteTransaction[string, *pb.Vertex]); !ok {
				t.Fatalf("dirty prefix writer = %T", writer)
			}
		} else if _, ok := writer.(*graphcache.EdgeResetTransaction[string, *pb.Vertex]); !ok ||
			!slices.Equal(keys.Edges, []graphcache.EdgeKey[string]{graphcache.EdgeKey[string](victim)}) {
			t.Fatalf("causal prefix lost its staged exact physical owner: %T %+v", writer, keys)
		}
		if err := write(ctx, gen, snap, w, keys, writer); err != nil {
			return err
		}
		return rejected
	}
	local := rt.NodeID()
	seq := requireCommittedOriginSequence(t, svc, local)
	if res, err := svc.Public().DeleteEdgesByPrefix(ctx, request); res != nil || !errors.Is(err, rejected) || requireCommittedOriginSequence(t, svc, local) != seq {
		t.Fatalf("rejected exact prefix Delete = %v/%v at %d", res, err, requireCommittedOriginSequence(t, svc, local))
	}
	if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error { checkEdges(view, true); return nil }); err != nil {
		t.Fatal(err)
	}
	rt.tarp.stage = write
	if stagedDelete {
		if svc.pendingLocalMutation != nil {
			t.Fatal("definitely refused staged Delete retained a graph effect")
		}
		if res, err := svc.Public().DeleteEdgesByPrefix(ctx, request); err != nil || res.GetDeleted() != 1 {
			t.Fatalf("prefix Delete treated the masked endpoint as a candidate: %v/%v", res, err)
		}
	} else {
		local := svc.pendingLocalMutation
		if local == nil || !local.applied {
			t.Fatal("missing original applied causal prefix owner")
		}
		effect, ok := local.walOp.(*graphDeleteEffectEnvelope)
		if !ok || len(effect.ownedReset) != 1 || !slices.Equal(effect.AcceptedIndexes, []uint32{0}) {
			t.Fatalf("wrong retained causal prefix acceptance: %T", local.walOp)
		}
		gate := svc.lockPublicationGate("test_prefix_repair", false)
		err := svc.prepareLocalMutationLocked()
		gate.Unlock()
		if err != nil || svc.LocalSeq(rt.NodeID()) != seq+1 {
			t.Fatalf("causal prefix did not publish its original owner: %v", err)
		}
	}
	wal := latestPrefixMutation(t, rt.log)
	victims := wal.GetOp().GetDeleteEdges().GetEdges()
	if len(victims) != 1 || victims[0].GetTail() != victim.Tail || victims[0].GetHead() != victim.Head || (wal.GetTombstoneExpiration() != nil) != (ttl > 0) {
		t.Fatalf("masked prefix selected the wrong accepted slot: %v", wal)
	}
	if svc.pendingMutations[peer][1] != pending || requireCommittedOriginSequence(t, svc, peer) != 0 {
		t.Fatal("prefix Delete released another origin's absence")
	}
	if err := svc.ApplyMutation(ctx, remove); err != nil || requireCommittedOriginSequence(t, svc, peer) != 1 {
		t.Fatalf("original Vertex Delete could not repair: %v", err)
	}
	checkEdges(old, true)
	if ttl > 0 {
		got, err := rows.ReadEdgeCausalFloors(ctx, old.Rows(), victim)
		if err != nil || got != originalFloors {
			t.Fatalf("old pin changed original D4: %+v/%v", got, err)
		}
	}
	if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		checkEdges(view, false)
		if ttl > 0 {
			got, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), victim)
			stamp := hlcFromProto(wal.GetHlc())
			if err != nil || got.Barrier != (hlc.Timestamp{}) || got.Tombstone.HLC != stamp ||
				!got.Tombstone.Expiration.Equal(wal.GetTombstoneExpiration().AsTime()) || !originalFloors.Tombstone.HLC.Less(got.Tombstone.HLC) {
				t.Fatalf("causal prefix repair lost exact D4: %+v/%v, WAL %v", got, err, wal)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if ttl > 0 {
		checkCausalEdgePrefixDeleteDefersUnprovedOmittedScope(t, rt, svc, request, edges[2], peer)
	}
}

func checkCausalEdgePrefixDeleteDefersUnprovedOmittedScope(t *testing.T, rt *ServingRuntime, svc *Executor, request *pb.DeleteEdgesByPrefixRequest, edge *pb.Edge, peer hlc.NodeID) {
	t.Helper()
	ctx := t.Context()
	id := graphcache.ContribID{11}
	add := &pb.Mutation{
		NamespaceFormat: keyspace.Version, Origin: peer[:], Seq: 2, Hlc: newHLC(rt.clock.Now().WallNs, peer),
		Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
			Edge: &pb.Edge{Tail: "data:" + edge.Tail, Head: "data:" + edge.Head, Weight: 3}, ContribId: id[:],
		}}},
	}
	rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject overlapping protected Add")}
	err := withStoredEdgePrefixPeerOnDirtyCut(t, rt, svc, func() error {
		restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Accepted: true, Effective: 4}}, rejected)
		defer restore()
		return retainPeerGraphOriginalForTest(t, svc, add)
	})
	if !errors.Is(err, rejected) || svc.provedPeerGraphOwner(peer) == nil || svc.publicationFaultCount != 1 {
		t.Fatalf("pending overlapping protected Add = %v", err)
	}
	seq := svc.LocalSeq(rt.NodeID())
	if res, err := svc.Public().DeleteEdgesByPrefix(ctx, request); res != nil || connect.CodeOf(err) != connect.CodeUnavailable ||
		!errors.Is(err, graphcache.ErrStoredEdgePrefixOrder) || svc.LocalSeq(rt.NodeID()) != seq ||
		requireCommittedOriginSequence(t, svc, peer) != 1 || svc.pendingLocalMutation != nil || rt.graph.StorageError() != nil {
		t.Fatalf("uncertified candidate order applied a prefix Delete: %v/%v", res, err)
	}
	if err := svc.ApplyMutation(ctx, add); err != nil || requireCommittedOriginSequence(t, svc, peer) != 2 {
		t.Fatalf("original protected Add repair = %v", err)
	}
	if res, err := svc.Public().GetEdge(ctx, &pb.GetEdgeRequest{Tail: edge.Tail, Head: edge.Head}); err != nil || res.GetEdge().GetWeight() != 4 {
		t.Fatalf("deferred prefix changed the survivor: %v/%v", res, err)
	}
}

// Run the peer attempt with an independent applied Original. Then repair that
// Original so only the peer's exact owner can affect the prefix ordering proof.
func withStoredEdgePrefixPeerOnDirtyCut(t *testing.T, rt *ServingRuntime, svc *Executor, apply func() error) error {
	t.Helper()
	write := rt.tarp.stage
	defer func() { rt.tarp.stage = write }()
	refused := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("hold independent Vertex Put")}
	rt.tarp.stage = func(context.Context, uint64, *tarp.Snapshot, graphstore.Writer, graphcache.StorageKeys[string], graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		return refused
	}
	if err := retainLocalVertexOriginalForTest(t, svc, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "independent"}}); !errors.Is(err, refused) || svc.pendingLocalMutation == nil {
		t.Fatalf("independent Original = %v", err)
	}
	rt.tarp.stage = write
	peerErr := apply()
	rt.tarp.stage = write
	gate := svc.lockPublicationGate("test_prefix_seed_repair", false)
	err := svc.repairLocalOriginWrite(t.Context(), svc.pendingLocalMutation)
	gate.Unlock()
	if err != nil || svc.pendingLocalMutation != nil {
		t.Fatalf("could not isolate the peer Original: %v", err)
	}
	return peerErr
}

func TestStoredAppliedEdgePrefixDeleteRetainsExactRejectedOwner(t *testing.T) {
	t.Run("floor-free", func(t *testing.T) { checkStoredAppliedEdgePrefixDeleteRetainsExactRejectedOwner(t, 0) })
	t.Run("causal", func(t *testing.T) { checkStoredAppliedEdgePrefixDeleteRetainsExactRejectedOwner(t, time.Hour) })
}

func checkStoredAppliedEdgePrefixDeleteRetainsExactRejectedOwner(t *testing.T, ttl time.Duration) {
	t.Helper()
	ctx := t.Context()
	rt, svc := openStoredPrefixRuntime(t, t.TempDir())
	svc.WithTombstoneTTL(ttl)
	key := graphstore.EdgeKey[string]{Tail: "tail", Head: "p:a"}
	base := &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: 1}
	other := &pb.Edge{Tail: "tail", Head: "p:b", Weight: 2}
	if _, err := svc.PutEdges(ctx, &pb.PutEdgesRequest{Edges: []*pb.Edge{base, other}}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PutEdges(ctx, &pb.PutEdgesRequest{Edges: []*pb.Edge{{Tail: key.Tail, Head: key.Head, Weight: 1,
		Expiration: timestamppb.New(time.Now().Add(-time.Minute))}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AddEdges(ctx, &pb.AddEdgesRequest{Edges: []*pb.Edge{base}}); err != nil {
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
	floors, err := rows.ReadEdgeCausalFloors(ctx, old.Rows(), key)
	if err != nil || floors.Barrier == (hlc.Timestamp{}) {
		t.Fatalf("fixture lacks D3: %+v/%v", floors, err)
	}
	peer := hlc.NodeID{7}
	contribution := graphcache.ContribID{1}
	remote := &pb.Mutation{Origin: peer[:], Seq: 1, Hlc: newHLC(rt.clock.Now().WallNs, peer),
		Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
			Edge: &pb.Edge{Tail: other.Tail, Head: other.Head, Weight: 3}, ContribId: contribution[:],
		}}}}
	rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject scoped WAL")}
	restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Accepted: true, Effective: 5}}, rejected)
	err = retainPeerGraphOriginalForTest(t, svc, remote)
	restore()
	if !errors.Is(err, rejected) {
		t.Fatalf("pending peer Add: %v", err)
	}
	if res, err := svc.DeleteEdgesByPrefix(ctx, &pb.DeleteEdgesByPrefixRequest{TailPrefix: "tail", HeadPrefix: "p:b", Limit: 1}); res != nil || connect.CodeOf(err) != connect.CodeUnavailable || svc.pendingLocalMutation != nil {
		t.Fatalf("overlapping prefix Delete crossed the original Add owner: %v/%v", res, err)
	}
	write := rt.tarp.stage
	rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, b graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		if _, staged := writer.(*graphcache.EdgeResetTransaction[string, *pb.Vertex]); !staged ||
			!slices.Equal(keys.Edges, []graphcache.EdgeKey[string]{graphcache.EdgeKey[string](key)}) {
			t.Fatalf("applied prefix Delete lost its bounded writer scope: %T, %+v", writer, keys)
		}
		if err := write(ctx, gen, snap, b, keys, writer); err != nil {
			return err
		}
		return rejected
	}
	seq := svc.LocalSeq(rt.NodeID())
	request := &pb.DeleteEdgesByPrefixRequest{TailPrefix: "tail", HeadPrefix: "p:", Limit: 1}
	if res, err := svc.DeleteEdgesByPrefix(ctx, request); res != nil || !errors.Is(err, rejected) || svc.LocalSeq(rt.NodeID()) != seq {
		t.Fatalf("applied prefix definite rejection: %v/%v", res, err)
	}
	local := svc.pendingLocalMutation
	if local == nil || !local.applied {
		t.Fatal("missing original applied local prefix owner")
	}
	effect, ok := local.walOp.(*graphDeleteEffectEnvelope)
	if !ok || len(effect.ownedReset) != 1 || !slices.Equal(effect.AcceptedIndexes, []uint32{0}) {
		t.Fatalf("wrong retained accepted effect: %T", local.walOp)
	}
	rt.tarp.stage = write
	gate := svc.lockPublicationGate("test_prefix_repair", false)
	err = svc.prepareLocalMutationLocked()
	gate.Unlock()
	if err != nil || svc.LocalSeq(rt.NodeID()) != seq+1 || svc.LocalSeq(peer) != 0 {
		t.Fatalf("repair did not preserve related origin cuts: %v", err)
	}
	if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, key); err != nil {
			return err
		}
		got, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), key)
		if err != nil || got.Barrier != (hlc.Timestamp{}) {
			t.Fatalf("repaired Delete left its original D3: %+v/%v", got, err)
		}
		wal := effect.GraphMutation()
		if ttl > 0 {
			if got.Tombstone.HLC != hlcFromProto(wal.GetHlc()) || !got.Tombstone.Expiration.Equal(wal.GetTombstoneExpiration().AsTime()) {
				t.Fatalf("repaired Delete lost its accepted D4: %+v; WAL %v", got, wal)
			}
		} else if got.Tombstone != (graphstore.Floor{}) {
			t.Fatalf("floor-free Delete introduced D4: %+v", got)
		}
		otherKey := graphstore.EdgeKey[string]{Tail: other.Tail, Head: other.Head}
		if _, found, err := rows.GetSource(view.Snapshot, view.Generation, otherKey, graphstore.SourceID{ContribID: contribution}); err != nil || found {
			t.Fatalf("prefix repair published an unrelated pending Source: %t/%v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := rows.ReadEdgeCausalFloors(ctx, old.Rows(), key); err != nil || got.Barrier != floors.Barrier {
		t.Fatalf("original pin changed after exact repair: %+v/%v", got, err)
	}
	if err := svc.ApplyMutation(ctx, remote); err != nil || svc.LocalSeq(peer) != 1 {
		t.Fatalf("unrelated peer owner could not repair: %v", err)
	}
}

func TestStoredEdgePrefixDeleteStagesOutsidePendingProtectedAdd(t *testing.T) {
	t.Run("causal", func(t *testing.T) { checkStoredEdgePrefixDeleteOutsidePendingProtectedAdd(t, time.Hour) })
	t.Run("floor-free", func(t *testing.T) { checkStoredEdgePrefixDeleteOutsidePendingProtectedAdd(t, 0) })
}

func TestGraphOnlyEdgePrefixDeleteChecksPendingCandidateOrder(t *testing.T) {
	for _, policy := range []struct {
		name string
		ttl  time.Duration
	}{{name: "floor-free"}, {name: "causal", ttl: time.Hour}} {
		t.Run(policy.name, func(t *testing.T) {
			for _, tc := range []struct {
				name, pendingHead string
				limit             uint32
				bounded           bool
			}{
				{name: "pending key precedes full window", pendingHead: "p:0", limit: 1},
				{name: "pending key follows full window", pendingHead: "p:z", limit: 1, bounded: true},
				{name: "pending key may fill short window", pendingHead: "p:z", limit: 2},
			} {
				t.Run(tc.name, func(t *testing.T) {
					ctx := t.Context()
					rt, svc := openStoredPrefixRuntime(t, t.TempDir())
					svc.WithTombstoneTTL(policy.ttl)
					const tail, committedHead = "tail", "p:a"
					if _, err := svc.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: tail, Head: committedHead, Weight: 2}}); err != nil {
						t.Fatal(err)
					}
					if _, err := svc.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: tc.pendingHead, Value: &pb.Vertex_String_{String_: "head"}}}); err != nil {
						t.Fatal(err)
					}
					peer, contribution := hlc.NodeID{7}, graphcache.ContribID{1}
					remote := &pb.Mutation{Origin: peer[:], Seq: 1, Hlc: newHLC(rt.clock.Now().WallNs, peer),
						Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
							Edge: &pb.Edge{Tail: tail, Head: tc.pendingHead, Weight: 3}, ContribId: contribution[:],
						}}}}
					rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject pending prefix candidate")}
					restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Accepted: true, Effective: 3}}, rejected)
					err := retainPeerGraphOriginalForTest(t, svc, remote)
					restore()
					owner := svc.pendingMutations[peer][remote.Seq]
					if !errors.Is(err, rejected) || owner == nil || !owner.applied || rt.graph.EdgeCount() != 2 {
						t.Fatalf("pending new candidate did not acquire its original applied owner: %v", err)
					}
					local := rt.NodeID()
					seq, revision := svc.LocalSeq(local), rt.GraphStore().CommittedRevision()
					write := rt.tarp.stage
					var attempts int
					rt.tarp.stage = func(ctx context.Context, gen uint64, view *tarp.Snapshot, b graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
						attempts++
						_, staged := writer.(*graphcache.EdgeResetTransaction[string, *pb.Vertex])
						if tc.bounded && (!staged ||
							!slices.Equal(keys.Edges, []graphcache.EdgeKey[string]{{Tail: tail, Head: committedHead}})) {
							t.Fatalf("proved window lost its exact staged writer: %T %+v", writer, keys)
						}
						return write(ctx, gen, view, b, keys, writer)
					}
					request := &pb.DeleteEdgesByPrefixRequest{TailPrefix: tail, HeadPrefix: "p:", Limit: tc.limit}
					result, err := svc.DeleteEdgesByPrefix(ctx, request)
					rt.tarp.stage = write
					if tc.bounded {
						if err != nil || result.GetDeleted() != 1 || attempts != 1 || svc.LocalSeq(local) != seq+1 {
							t.Fatalf("bounded prefix Delete = %v/%v with %d WAL attempts", result, err, attempts)
						}
						victims := latestPrefixMutation(t, rt.log).GetOp().GetDeleteEdges().GetEdges()
						if len(victims) != 1 || victims[0].GetTail() != tail || victims[0].GetHead() != committedHead {
							t.Fatalf("proved window published unexpected victims: %v", victims)
						}
					} else if result != nil || connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, graphcache.ErrStoredEdgePrefixOrder) ||
						attempts != 0 || svc.LocalSeq(local) != seq || rt.GraphStore().CommittedRevision() != revision || rt.graph.EdgeCount() != 2 {
						t.Fatalf("unproved prefix attempted to mutate graph or WAL: %v/%v, attempts=%d", result, err, attempts)
					}
					if svc.pendingMutations[peer][remote.Seq] != owner || svc.pendingLocalMutation != nil || svc.LocalSeq(peer) != 0 {
						t.Fatal("prefix Delete consumed an unrelated pending owner")
					}
					if err := svc.ApplyMutation(ctx, remote); err != nil || svc.LocalSeq(peer) != 1 {
						t.Fatalf("original Add could not repair: %v", err)
					}
					if !tc.bounded {
						if result, err := svc.DeleteEdgesByPrefix(ctx, request); err != nil || result.GetDeleted() != uint64(tc.limit) {
							t.Fatalf("prefix retry after candidate publication = %v/%v", result, err)
						}
						victims := latestPrefixMutation(t, rt.log).GetOp().GetDeleteEdges().GetEdges()
						first := committedHead
						if tc.pendingHead < first {
							first = tc.pendingHead
						}
						if len(victims) != int(tc.limit) || victims[0].GetHead() != first {
							t.Fatalf("prefix retry published the wrong order: %v", victims)
						}
					}
				})
			}
		})
	}
}

func checkStoredEdgePrefixDeleteOutsidePendingProtectedAdd(t *testing.T, ttl time.Duration) {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	rt, svc := openStoredPrefixRuntime(t, dir)
	svc.WithTombstoneTTL(ttl)
	if _, err := svc.PutEdges(ctx, &pb.PutEdgesRequest{Edges: []*pb.Edge{
		{Tail: "tail", Head: "p:a", Weight: 3}, {Tail: "tail", Head: "p:b", Weight: 4},
		{Tail: "tail", Head: "other", Weight: 5},
	}}); err != nil {
		t.Fatal(err)
	}
	peer := hlc.NodeID{7}
	id := graphcache.ContribID{1}
	remote := &pb.Mutation{
		Origin: peer[:], Seq: 1, Hlc: newHLC(rt.clock.Now().WallNs, peer),
		Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
			Edge: &pb.Edge{Tail: "tail", Head: "other", Weight: 7}, ContribId: id[:],
		}}},
	}
	rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject peer Add")}
	restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Accepted: true, Effective: 12}}, rejected)
	err := retainPeerGraphOriginalForTest(t, svc, remote)
	restore()
	if !errors.Is(err, rejected) {
		t.Fatalf("peer Add WAL rejection = %v", err)
	}
	owner := svc.pendingMutations[peer][1]
	if owner == nil || !owner.applied || !owner.faulted {
		t.Fatal("pending peer owner is missing")
	}
	write := rt.tarp.stage
	var staged int
	rt.tarp.stage = func(ctx context.Context, g uint64, snap *tarp.Snapshot, w graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		if _, ok := writer.(*graphcache.EdgeDeleteTransaction[string, *pb.Vertex]); !ok {
			t.Fatalf("prefix Delete used WAL writer %T", writer)
		}
		staged++
		return write(ctx, g, snap, w, keys, writer)
	}
	reply, err := svc.DeleteEdgesByPrefix(ctx, &pb.DeleteEdgesByPrefixRequest{TailPrefix: "tail", HeadPrefix: "p:", Limit: 1})
	rt.tarp.stage = write
	if err != nil || reply.GetDeleted() != 1 || staged != 1 {
		t.Fatalf("disjoint prefix Delete = %v/%v, staged %d", reply, err, staged)
	}
	if svc.pendingMutations[peer][1] != owner || svc.LocalSeq(peer) != 0 || svc.publicationFaultCount != 1 {
		t.Fatal("prefix Delete released an unrelated owner")
	}
	mutation := latestPrefixMutation(t, rt.log)
	if (mutation.GetTombstoneExpiration() == nil) != (ttl == 0) {
		t.Fatalf("disjoint prefix Delete logged deadline %v with TTL %s", mutation.GetTombstoneExpiration(), ttl)
	}
	victims := mutation.GetOp().GetDeleteEdges().GetEdges()
	if len(victims) != 1 || victims[0].GetTail() != "tail" || victims[0].GetHead() != "p:a" {
		t.Fatalf("disjoint prefix Delete victims = %v", victims)
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	key := graphstore.EdgeKey[string]{Tail: "tail", Head: "other"}
	if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		if _, found, err := rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{ContribID: id}); err != nil || found {
			t.Fatalf("disjoint prefix Delete selected pending Source = %t/%v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := svc.ApplyMutation(ctx, remote); err != nil || svc.LocalSeq(peer) != 1 {
		t.Fatalf("owner repair = %v, seq %d", err, svc.LocalSeq(peer))
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	_, reopened := openStoredPrefixRuntime(t, dir)
	if _, err := reopened.GetEdge(ctx, &pb.GetEdgeRequest{Tail: "tail", Head: "p:a"}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("reopened prefix victim = %v", err)
	}
	for head, want := range map[string]float32{"p:b": 4, "other": 12} {
		response, err := reopened.GetEdge(ctx, &pb.GetEdgeRequest{Tail: "tail", Head: head})
		if err != nil || response.GetEdge().GetWeight() != want {
			t.Fatalf("reopened Edge %q = %v/%v, want %g", head, response, err, want)
		}
	}
}

func TestEdgePrefixDeleteUsesAppliedViewWhilePeerDeleteAwaitsWAL(t *testing.T) {
	for _, deletedEndpoint := range []string{"tail", "head"} {
		t.Run(deletedEndpoint, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			rt, svc := openStoredPrefixRuntime(t, dir)
			svc.WithTombstoneTTL(time.Hour)
			edges := []*pb.Edge{{Tail: "p:a", Head: "common", Weight: 1}, {Tail: "p:b", Head: "common", Weight: 2}}
			request := &pb.DeleteEdgesByPrefixRequest{TailPrefix: "p:", Limit: 1}
			if deletedEndpoint == "head" {
				for _, edge := range edges {
					edge.Tail, edge.Head = edge.Head, edge.Tail
				}
				request.TailPrefix, request.HeadPrefix = "", request.TailPrefix
			}
			if _, err := svc.PutEdges(ctx, &pb.PutEdgesRequest{Edges: edges}); err != nil {
				t.Fatal(err)
			}
			peer := hlc.NodeID{7}
			now := time.Now()
			remote := &pb.Mutation{
				Origin: peer[:], Seq: 1, Hlc: newHLC(now.UnixNano(), peer), TombstoneExpiration: timestamppb.New(now.Add(time.Hour)),
				Op: &pb.MutationOp{Op: &pb.MutationOp_DeleteVertex{DeleteVertex: &pb.DeleteVertexRequest{Key: "p:a"}}},
			}
			write := rt.tarp.stage
			rt.tarp.stage = func(context.Context, uint64, *tarp.Snapshot, graphstore.Writer, graphcache.StorageKeys[string], graphcache.StorageRowWriter[string, *pb.Vertex]) error {
				return &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject peer WAL")}
			}
			if err := svc.ApplyMutation(ctx, remote); connect.CodeOf(err) != connect.CodeUnavailable {
				t.Fatalf("peer WAL rejection = %v", err)
			}
			rt.tarp.stage = write
			if pending := svc.pendingMutations[peer][1]; pending == nil || !pending.applied {
				t.Fatal("no applied peer Delete awaiting WAL repair")
			}
			preview := &pb.DeleteEdgesByPrefixRequest{
				TailPrefix: request.GetTailPrefix(), HeadPrefix: request.GetHeadPrefix(), Limit: request.GetLimit(), DryRun: true,
			}
			if got, err := svc.Public().DeleteEdgesByPrefix(ctx, preview); got != nil || connect.CodeOf(err) != connect.CodeFailedPrecondition {
				t.Fatalf("durable dry run disclosed a count during pending WAL repair: %v, %v", got, err)
			}
			resp, err := svc.DeleteEdgesByPrefix(ctx, request)
			if err != nil || resp.GetDeleted() != 1 {
				t.Fatalf("prefix Delete during pending WAL = %v, %v", resp, err)
			}
			victims := latestPrefixMutation(t, rt.log).GetOp().GetDeleteEdges().GetEdges()
			if len(victims) != 1 || victims[0].Tail != edges[1].Tail || victims[0].Head != edges[1].Head {
				t.Fatalf("pending peer WAL changed prefix victims: %v", victims)
			}
			if err := svc.ApplyMutation(ctx, remote); err != nil || svc.LocalSeq(peer) != 1 || svc.publicationFaultCount != 0 {
				t.Fatalf("peer repair = %v, seq=%d faults=%d", err, svc.LocalSeq(peer), svc.publicationFaultCount)
			}
			if err := rt.Close(); err != nil {
				t.Fatal(err)
			}
			_, reopened := openStoredPrefixRuntime(t, dir)
			if got := reopened.LocalSeq(peer); got != 1 {
				t.Fatalf("reopened owner sequence = %d", got)
			}
			for _, edge := range edges {
				if _, err := reopened.GetEdge(ctx, &pb.GetEdgeRequest{Tail: edge.Tail, Head: edge.Head}); connect.CodeOf(err) != connect.CodeNotFound {
					t.Fatalf("reopened Edge %s -> %s = %v", edge.Tail, edge.Head, err)
				}
			}
		})
	}
}

func TestStoredEdgePrefixDeleteCapsCandidatesBeforeCausalFiltering(t *testing.T) {
	for _, tc := range []struct {
		name      string
		open      func(*testing.T, string) (*ServingRuntime, *Executor)
		namespace string
	}{
		{"embedded", openStoredPrefixRuntime, ""},
		{"GraphOnly", openNamespacedStoredPrefixRuntime, keyspace.Version},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testStoredEdgePrefixDeleteCausalLimit(t, tc.open, tc.namespace)
		})
	}
}

func testStoredEdgePrefixDeleteCausalLimit(t *testing.T, open func(*testing.T, string) (*ServingRuntime, *Executor), namespace string) {
	t.Helper()
	ctx := t.Context()
	rt, svc := open(t, t.TempDir())
	svc.WithTombstoneTTL(time.Hour)
	const frameLimit = 512
	if err := rt.CertifyInstallationWithReplicationSendLimit(svc, rt.Replication(), frameLimit); err != nil {
		t.Fatal(err)
	}
	prefix := ""
	if namespace == keyspace.Version {
		prefix = keyspace.DataPrefix
		if !rt.graph.UsesSettledUnprojectedEdgeHeaders() {
			t.Fatal("fixture did not select native GraphOnly staging")
		}
	}
	newer, head := "a"+strings.Repeat("w", 360), "head"+strings.Repeat("h", 120)
	for _, edge := range []*pb.Edge{
		{Tail: "tail", Head: "0", Weight: 5},
		{Tail: "tail", Head: head, Weight: 2},
		{Tail: "tail", Head: "z", Weight: 4},
	} {
		if _, err := svc.Public().PutEdge(ctx, &pb.PutEdgeRequest{Edge: edge}); err != nil {
			t.Fatal(err)
		}
	}
	cut, expiration, err := svc.sampleDeleteStamp()
	if err != nil {
		t.Fatal(err)
	}
	tail := prefix + "tail"
	// The newer writes come from a peer so the reserved Delete stamp stays
	// above the acknowledged local origin frontier.
	peer := hlc.NodeID{7}
	put := &pb.Mutation{
		Origin: peer[:], Seq: 1, Hlc: newHLC(cut.WallNs+1, peer), NamespaceFormat: namespace,
		Op: &pb.MutationOp{Op: &pb.MutationOp_PutEdge{PutEdge: &pb.PutEdgeRequest{
			Edge: &pb.Edge{Tail: tail, Head: prefix + newer, Weight: 1},
		}}},
	}
	if err := svc.ApplyMutation(ctx, put); err != nil {
		t.Fatalf("newer peer Put = %v", err)
	}
	id := graphcache.ContribID{1}
	add := &pb.Mutation{
		Origin: peer[:], Seq: 2, Hlc: newHLC(cut.WallNs+2, peer), NamespaceFormat: namespace,
		Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
			Edge: &pb.Edge{Tail: tail, Head: prefix + head, Weight: 3}, ContribId: id[:],
		}}},
	}
	if err := svc.ApplyMutation(ctx, add); err != nil {
		t.Fatalf("newer peer Add = %v", err)
	}
	if got := requireCommittedOriginSequence(t, svc, peer); got != add.Seq {
		t.Fatalf("newer peer Add committed at seq %d, want %d", got, add.Seq)
	}
	both := []graphcache.EdgeKey[string]{{Tail: tail, Head: prefix + newer}, {Tail: tail, Head: prefix + head}}
	size := func(keys []graphcache.EdgeKey[string]) int {
		m := svc.newLocalDeleteMutationLocked(edgePrefixDeleteOp(keys), cut, expiration)
		return proto.Size(&pb.SubscribeResponse{Event: &pb.SubscribeResponse_Mutation{Mutation: m}})
	}
	if size(both[:1]) > frameLimit || size(both[1:]) > frameLimit || size(both) <= frameLimit {
		t.Fatal("fixture requires each key to fit alone but not together")
	}
	request := &pb.DeleteEdgesByPrefixRequest{TailPrefix: tail}
	allow := []graphcache.KeyRange{{Lower: prefix + "a", Upper: prefix + "{"}}
	scope, err := graphcache.NewQueryView(allow, allow)
	if err != nil {
		t.Fatal(err)
	}
	scoped := graphcache.WithQueryView(ctx, scope)
	if namespace == keyspace.Version {
		request.Limit = 1
		if visited, err := probeStoredEdgePrefixSelection(t, scoped, rt, svc, request, cut, expiration); visited != 1 || err != nil {
			t.Fatalf("capped skip visited %d candidates: %v", visited, err)
		}
	}
	apply := func(limit uint32) (int, error) {
		svc.replicationCutMu.Lock()
		defer svc.replicationCutMu.Unlock()
		if err := svc.prepareLocalMutationLocked(); err != nil {
			return 0, err
		}
		return svc.commitStoredEdgePrefixDelete(scoped, rt.graph, request, limit, cut, expiration, edgePrefixPendingOrder{})
	}
	origin := rt.clock.NodeID()
	seq := svc.LocalSeq(origin)
	walSeq, _ := rt.log.LastSeq()
	revision := rt.GraphStore().CommittedRevision()
	// The first live key was put after the delete stamp. Do not skip it to
	// fill the limit, allocate an origin sequence or publish an empty WAL.
	if deleted, err := apply(1); err != nil || deleted != 0 || svc.LocalSeq(origin) != seq {
		t.Fatalf("superseded candidate: deleted=%d seq=%d err=%v", deleted, svc.LocalSeq(origin), err)
	}
	if got, _ := rt.log.LastSeq(); got != walSeq || rt.GraphStore().CommittedRevision() != revision {
		t.Fatalf("superseded candidate changed the selected cut or WAL: seq=%d, want %d", got, walSeq)
	}
	if deleted, err := apply(2); err != nil || deleted != 1 {
		t.Fatalf("staged prefix Delete = %d, %v", deleted, err)
	}
	mutation := latestPrefixMutation(t, rt.log)
	if got := hlcFromProto(mutation.GetHlc()); !got.Equal(cut) || mutation.GetSeq() != seq+1 {
		t.Fatalf("prefix Delete WAL stamp=%v seq=%d, want %v and %d", got, mutation.GetSeq(), cut, seq+1)
	}
	victims := mutation.GetOp().GetDeleteEdges().GetEdges()
	if len(victims) != 1 || victims[0].Tail != tail || victims[0].Head != prefix+head {
		t.Fatalf("accepted WAL victims = %v", victims)
	}
	// The reset was old enough to delete. The identified Add is newer and
	// must survive here just as it does on peers replaying the exact WAL.
	for _, edge := range []*pb.Edge{
		{Tail: "tail", Head: "0", Weight: 5}, {Tail: "tail", Head: newer, Weight: 1},
		{Tail: "tail", Head: head, Weight: 3}, {Tail: "tail", Head: "z", Weight: 4},
	} {
		if got, err := svc.Public().GetEdge(ctx, &pb.GetEdgeRequest{Tail: edge.Tail, Head: edge.Head}); err != nil || got.GetEdge().GetWeight() != edge.Weight {
			t.Fatalf("surviving Edge to %q = %v/%v, want weight %v", edge.Head, got, err, edge.Weight)
		}
	}
}

func probeStoredEdgePrefixSelection(t *testing.T, ctx context.Context, rt *ServingRuntime, svc *Executor, request *pb.DeleteEdgesByPrefixRequest, stamp hlc.Timestamp, expiration time.Time) (int, error) {
	t.Helper()
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	visited := 0
	scan := func(view *graphstore.ReadView, now time.Time) iter.Seq2[graphstore.FoldedEdge[string], error] {
		read := graphRead{cut: view, rows: rows, now: now, scope: graphcache.AdmittedQueryView(ctx)}
		return func(yield func(graphstore.FoldedEdge[string], error) bool) {
			for edge, err := range read.scopedEdges(ctx, request.GetTailPrefix(), request.GetHeadPrefix(), "", "") {
				visited++
				if !yield(edge, err) {
					return
				}
			}
		}
	}
	svc.replicationCutMu.Lock()
	defer svc.replicationCutMu.Unlock()
	svc.receiptOriginCutMu.Lock()
	defer svc.receiptOriginCutMu.Unlock()
	_, stage, err := rt.graph.PrepareAdmittedStoredEdgePrefixDelete(ctx, request.GetLimit(), stamp, expiration, scan, svc.storedEdgePrefixDeleteAdmission(stamp, expiration))
	if stage != nil {
		stage.Abort()
		t.Fatal("refused or skipped selection constructed a stage")
	}
	return visited, err
}

func latestPrefixMutation(t *testing.T, log *mutationlog.Log) *pb.Mutation {
	t.Helper()
	seq, ok := log.LastSeq()
	if !ok {
		t.Fatal("mutation log is empty")
	}
	ch, cancel, err := log.Subscribe(seq)
	if err != nil {
		t.Fatalf("Subscribe(%d): %v", seq, err)
	}
	defer func(closeOwned func() error) {
		if err := closeOwned(); err != nil {
			t.Errorf("close owned cancel: %v", err)
		}
	}(cancel)
	select {
	case entry := <-ch:
		if entry.Seq != seq {
			t.Fatalf("latest log entry seq = %d, want %d", entry.Seq, seq)
		}
		effect, ok := entry.Op.(*graphDeleteEffectEnvelope)
		if !ok {
			t.Fatalf("latest prefix WAL entry = %T, want graph Delete effect", entry.Op)
		}
		count, ok := graphDeleteRequestCount(effect.Mutation)
		if !ok || len(effect.AcceptedIndexes) != count {
			t.Fatalf("prefix Delete evidence = %+v, want every exact victim accepted", effect)
		}
		for i, index := range effect.AcceptedIndexes {
			if index != uint32(i) {
				t.Fatalf("prefix Delete accepted indexes = %v, want complete ordered set", effect.AcceptedIndexes)
			}
		}
		return mustGraphMutation(t, entry.Op)
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out reading mutation %d", seq)
		return nil
	}
}

type prefixScanReapBackend struct {
	*graphcache.GraphCache[string, *pb.Vertex]
	vertexScans int
	edgeScans   int
}

type prefixCancelBackend struct {
	Backend
	cancel context.CancelFunc
}

func (b *prefixCancelBackend) DeleteByPrefixKeysWithPreflight(ctx context.Context, prefix string, limit int, preflight func([]string) error) ([]string, error) {
	b.cancel()
	return b.Backend.DeleteByPrefixKeysWithPreflight(ctx, prefix, limit, preflight)
}

func (b *prefixCancelBackend) DeleteByPrefixHLCCheckedKeysWithPreflight(ctx context.Context, prefix string, limit uint32, ts hlc.Timestamp, expiration time.Time, preflight func([]string) error) ([]string, error) {
	b.cancel()
	return b.Backend.DeleteByPrefixHLCCheckedKeysWithPreflight(ctx, prefix, limit, ts, expiration, preflight)
}

func (b *prefixCancelBackend) DeleteEdgesByPrefixKeysWithPreflight(ctx context.Context, tailPrefix, headPrefix string, limit int, preflight func([]graphcache.EdgeKey[string]) error) ([]graphcache.EdgeKey[string], error) {
	b.cancel()
	return b.Backend.DeleteEdgesByPrefixKeysWithPreflight(ctx, tailPrefix, headPrefix, limit, preflight)
}

func (b *prefixCancelBackend) DeleteEdgesByPrefixHLCCheckedKeysWithPreflight(ctx context.Context, tailPrefix, headPrefix string, limit int, ts hlc.Timestamp, expiration time.Time, preflight func([]graphcache.EdgeKey[string]) error) ([]graphcache.EdgeKey[string], error) {
	b.cancel()
	return b.Backend.DeleteEdgesByPrefixHLCCheckedKeysWithPreflight(ctx, tailPrefix, headPrefix, limit, ts, expiration, preflight)
}

func (b *prefixScanReapBackend) ScanByPrefixPage(
	ctx context.Context, prefix, after string, limit int, desc bool,
	fn func(string, string, *pb.Vertex) bool,
) (graphcache.PrefixScanResult, error) {
	var first string
	result, err := b.GraphCache.ScanByPrefixPage(ctx, prefix, after, limit, desc, func(projected, key string, value *pb.Vertex) bool {
		if first == "" {
			first = key
		}
		return fn(projected, key, value)
	})
	b.vertexScans++
	if first != "" {
		b.DeleteVertex(first)
	}
	return result, err
}

func (b *prefixScanReapBackend) ScanEdgesByPrefixPage(
	ctx context.Context, tailPrefix, headPrefix, afterTail, afterHead string, limit int,
	fn func(string, string, string, string, float32, time.Time) bool,
) (bool, bool) {
	var first graphcache.EdgeKey[string]
	more, ok := b.GraphCache.ScanEdgesByPrefixPage(ctx, tailPrefix, headPrefix, afterTail, afterHead, limit,
		func(tailProjected, tail, headProjected, head string, weight float32, expiration time.Time) bool {
			if first == (graphcache.EdgeKey[string]{}) {
				first = graphcache.EdgeKey[string]{Tail: tail, Head: head}
			}
			return fn(tailProjected, tail, headProjected, head, weight, expiration)
		})
	b.edgeScans++
	if first != (graphcache.EdgeKey[string]{}) {
		b.DeleteEdge(first.Tail, first.Head)
	}
	return more, ok
}

func TestVertexScanRequiresPrefixIndex(t *testing.T) {
	graph := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
	if err := graph.PutVertex("users/1", &pb.Vertex{Key: "users/1"}); err != nil {
		t.Fatal(err)
	}
	svc := NewExecutor(graph)
	for _, order := range []pb.ScanOrder{pb.ScanOrder_SCAN_ORDER_ASC, pb.ScanOrder_SCAN_ORDER_DESC} {
		if resp, err := svc.ScanVertices(t.Context(), &pb.ScanVerticesRequest{Prefix: "users/", Order: order}); resp != nil || connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("ScanVertices(%v) with disabled index = %v, %v", order, resp, err)
		}
		if resp, err := svc.ScanVertexKeys(t.Context(), &pb.ScanVertexKeysRequest{Prefix: "users/", Order: order}); resp != nil || connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("ScanVertexKeys(%v) with disabled index = %v, %v", order, resp, err)
		}
	}
}

func TestScanVertices_BasicAndCursor(t *testing.T) {
	fb := newFakeBackend()
	for _, k := range []string{"users/1", "users/2", "users/3", "orders/1"} {
		fb.vertices[k] = &pb.Vertex{Key: k, Value: &pb.Vertex_String_{String_: k}}
	}
	svc := NewExecutor(fb)
	ctx := context.Background()

	// First page of 2.
	r1, err := svc.ScanVertices(ctx, &pb.ScanVerticesRequest{Prefix: "users/", Limit: 2})
	if err != nil {
		t.Fatalf("ScanVertices: %v", err)
	}
	if len(r1.Vertices) != 2 {
		t.Fatalf("page1 size = %d, want 2", len(r1.Vertices))
	}
	if r1.Vertices[0].Key != "users/1" || r1.Vertices[1].Key != "users/2" {
		t.Errorf("page1 keys = %v", []string{r1.Vertices[0].Key, r1.Vertices[1].Key})
	}
	if len(r1.NextCursor) == 0 {
		t.Fatalf("expected non-empty next_cursor when limit hit")
	}

	// Second page.
	r2, err := svc.ScanVertices(ctx, &pb.ScanVerticesRequest{Prefix: "users/", Limit: 2, Cursor: r1.NextCursor})
	if err != nil {
		t.Fatalf("ScanVertices page2: %v", err)
	}
	if len(r2.Vertices) != 1 || r2.Vertices[0].Key != "users/3" {
		t.Errorf("page2 = %v", r2.Vertices)
	}
	if len(r2.NextCursor) != 0 {
		t.Errorf("expected empty next_cursor on final page, got %q", r2.NextCursor)
	}
	fb.vertices["users/1"].Value = &pb.Vertex_String_{String_: "changed during replay"}
	if got := r1.Vertices[0].GetString_(); got != "users/1" {
		t.Fatalf("scan response retained a mutable cache vertex: %q", got)
	}
}

func TestPrefixGraphReadsFailClosedUntilVerifiedSnapshot(t *testing.T) {
	fb := newFakeBackend()
	fb.vertices["user:1"] = &pb.Vertex{Key: "user:1"}
	fb.edges["user:1"] = map[string]float32{"post:1": 2}
	svc := NewExecutor(fb)
	ctx := context.Background()
	reads := []struct {
		name string
		run  func() error
	}{
		{"ScanVertices", func() error {
			_, err := svc.ScanVertices(ctx, &pb.ScanVerticesRequest{Prefix: "user:"})
			return err
		}},
		{"ScanVertexKeys", func() error {
			_, err := svc.ScanVertexKeys(ctx, &pb.ScanVertexKeysRequest{Prefix: "user:"})
			return err
		}},
		{"CountVerticesByPrefix", func() error {
			_, err := svc.CountVerticesByPrefix(ctx, &pb.CountVerticesByPrefixRequest{Prefix: "user:"})
			return err
		}},
		{"ScanEdges", func() error {
			_, err := svc.ScanEdges(ctx, &pb.ScanEdgesRequest{TailPrefix: "user:"})
			return err
		}},
		{"DeleteVerticesByPrefix dry run", func() error {
			_, err := svc.DeleteVerticesByPrefix(ctx, &pb.DeleteVerticesByPrefixRequest{Prefix: "user:", DryRun: true})
			return err
		}},
		{"DeleteEdgesByPrefix dry run", func() error {
			_, err := svc.DeleteEdgesByPrefix(ctx, &pb.DeleteEdgesByPrefixRequest{TailPrefix: "user:", DryRun: true})
			return err
		}},
	}
	assertFaulted := func(stage string) {
		t.Helper()
		for _, read := range reads {
			t.Run(stage+"/"+read.name, func(t *testing.T) {
				if err := read.run(); connect.CodeOf(err) != connect.CodeFailedPrecondition {
					t.Fatalf("read during %s = %v, want FailedPrecondition", stage, err)
				}
			})
		}
	}
	finish, err := svc.BeginSnapshotInstall()
	if err != nil {
		t.Fatal(err)
	}
	assertFaulted("active install")
	finish(false)
	assertFaulted("failed install")
	retry, err := svc.BeginSnapshotInstall()
	if err != nil {
		t.Fatal(err)
	}
	retry(true)
	for _, read := range reads {
		t.Run("verified retry/"+read.name, func(t *testing.T) {
			if err := read.run(); err != nil {
				t.Fatalf("read after verified retry: %v", err)
			}
		})
	}
	if len(fb.vertices) != 1 || len(fb.edges["user:1"]) != 1 {
		t.Fatal("dry-run reads mutated the graph")
	}
}

func TestScanVertices_ClampsLimit(t *testing.T) {
	fb := newFakeBackend()
	svc := NewExecutor(fb).WithScanLimits(ScanLimits{
		ScanDefaultLimit: 5, ScanMaxLimit: 7,
		DeleteByPrefixDefaultLimit: 3, DeleteByPrefixMaxLimit: 10,
	})
	for i := 0; i < 20; i++ {
		k := string(rune('a'+i)) + "x"
		fb.vertices[k] = &pb.Vertex{Key: k}
	}
	// limit = 0 -> default 5
	r, err := svc.ScanVertices(context.Background(), &pb.ScanVerticesRequest{Limit: 0})
	if err != nil {
		t.Fatalf("ScanVertices: %v", err)
	}
	if len(r.Vertices) != 5 {
		t.Errorf("default limit page size = %d, want 5", len(r.Vertices))
	}
	// limit = 9999 -> capped at 7
	r2, err := svc.ScanVertices(context.Background(), &pb.ScanVerticesRequest{Limit: 9999})
	if err != nil {
		t.Fatalf("ScanVertices: %v", err)
	}
	if len(r2.Vertices) != 7 {
		t.Errorf("capped limit page size = %d, want 7", len(r2.Vertices))
	}
}

func TestScanVertices_RejectsBadCursor(t *testing.T) {
	svc := NewExecutor(newFakeBackend())
	_, err := svc.ScanVertices(context.Background(), &pb.ScanVerticesRequest{Cursor: []byte("not-base64!@#$")})
	if err == nil {
		t.Errorf("expected error for malformed cursor")
	}
}

func TestScanVertices_RejectsUnknownDirection(t *testing.T) {
	svc := NewExecutor(newFakeBackend())
	ctx := context.Background()
	order := pb.ScanOrder(99)

	if _, err := svc.ScanVertices(ctx, &pb.ScanVerticesRequest{Order: order}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("ScanVertices error = %v, want invalid argument", err)
	}
	if _, err := svc.ScanVertexKeys(ctx, &pb.ScanVertexKeysRequest{Prefix: "users/", Order: order}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("ScanVertexKeys error = %v, want invalid argument", err)
	}
}

// TestScanVertices_DescendingOrder pins descending scans (#898): results come
// back high-to-low and pagination walks the range from the top, with the
// concatenated pages equal to the ascending set reversed.
func TestScanVertices_DescendingOrder(t *testing.T) {
	fb := newFakeBackend()
	for _, k := range []string{"users/1", "users/2", "users/3", "orders/1"} {
		fb.vertices[k] = &pb.Vertex{Key: k, Value: &pb.Vertex_String_{String_: k}}
	}
	svc := NewExecutor(fb)
	ctx := context.Background()

	r1, err := svc.ScanVertices(ctx, &pb.ScanVerticesRequest{Prefix: "users/", Limit: 2, Order: pb.ScanOrder_SCAN_ORDER_DESC})
	if err != nil {
		t.Fatalf("ScanVertices desc: %v", err)
	}
	if got := []string{r1.Vertices[0].Key, r1.Vertices[1].Key}; got[0] != "users/3" || got[1] != "users/2" {
		t.Fatalf("desc page1 = %v, want [users/3 users/2]", got)
	}
	if len(r1.NextCursor) == 0 {
		t.Fatalf("expected next_cursor on descending page1")
	}
	r2, err := svc.ScanVertices(ctx, &pb.ScanVerticesRequest{Prefix: "users/", Limit: 2, Order: pb.ScanOrder_SCAN_ORDER_DESC, Cursor: r1.NextCursor})
	if err != nil {
		t.Fatalf("ScanVertices desc page2: %v", err)
	}
	if len(r2.Vertices) != 1 || r2.Vertices[0].Key != "users/1" {
		t.Fatalf("desc page2 = %v, want [users/1]", r2.Vertices)
	}
	if len(r2.NextCursor) != 0 {
		t.Errorf("expected empty next_cursor on final descending page, got %q", r2.NextCursor)
	}
}

// TestScanVertices_OrderBoundCursor pins the order-binding rule (#898): a
// cursor minted by an ascending scan is rejected when replayed under a
// descending scan and vice versa, since its resume key means opposite things
// in the two directions.
func TestScanVertices_OrderBoundCursor(t *testing.T) {
	fb := newFakeBackend()
	for _, k := range []string{"users/1", "users/2", "users/3", "users/4"} {
		fb.vertices[k] = &pb.Vertex{Key: k, Value: &pb.Vertex_String_{String_: k}}
	}
	svc := NewExecutor(fb)
	ctx := context.Background()

	asc, err := svc.ScanVertices(ctx, &pb.ScanVerticesRequest{Prefix: "users/", Limit: 2})
	if err != nil || len(asc.NextCursor) == 0 {
		t.Fatalf("setup asc scan: err=%v cursor=%d", err, len(asc.NextCursor))
	}
	if _, err := svc.ScanVertices(ctx, &pb.ScanVerticesRequest{Prefix: "users/", Limit: 2, Order: pb.ScanOrder_SCAN_ORDER_DESC, Cursor: asc.NextCursor}); err == nil {
		t.Errorf("descending scan accepted an ascending cursor; want InvalidArgument")
	} else if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("order mismatch code = %v, want InvalidArgument", connect.CodeOf(err))
	}

	desc, err := svc.ScanVertices(ctx, &pb.ScanVerticesRequest{Prefix: "users/", Limit: 2, Order: pb.ScanOrder_SCAN_ORDER_DESC})
	if err != nil || len(desc.NextCursor) == 0 {
		t.Fatalf("setup desc scan: err=%v cursor=%d", err, len(desc.NextCursor))
	}
	if _, err := svc.ScanVertices(ctx, &pb.ScanVerticesRequest{Prefix: "users/", Limit: 2, Cursor: desc.NextCursor}); err == nil {
		t.Errorf("ascending scan accepted a descending cursor; want InvalidArgument")
	} else if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("order mismatch code = %v, want InvalidArgument", connect.CodeOf(err))
	}

	// An explicit SCAN_ORDER_ASC request must still accept a default
	// (unspecified-order) cursor — both normalise to ascending.
	if _, err := svc.ScanVertices(ctx, &pb.ScanVerticesRequest{Prefix: "users/", Limit: 2, Order: pb.ScanOrder_SCAN_ORDER_ASC, Cursor: asc.NextCursor}); err != nil {
		t.Errorf("explicit-ASC scan rejected a default-order cursor: %v", err)
	}
}

// TestScanVertexKeys pins the keys-only prefix scan (#674): keys-only
// pagination, the mandatory non-empty prefix, and the independent cursor
// kind that must NOT interchange with ScanVertices in either direction.
func TestScanVertexKeys(t *testing.T) {
	fb := newFakeBackend()
	for _, k := range []string{"users/1", "users/2", "users/3", "orders/1"} {
		fb.vertices[k] = &pb.Vertex{Key: k, Value: &pb.Vertex_String_{String_: k}}
	}
	svc := NewExecutor(fb)
	ctx := context.Background()

	t.Run("BasicAndCursor", func(t *testing.T) {
		r1, err := svc.ScanVertexKeys(ctx, &pb.ScanVertexKeysRequest{Prefix: "users/", Limit: 2})
		if err != nil {
			t.Fatalf("ScanVertexKeys: %v", err)
		}
		if want := []string{"users/1", "users/2"}; !slices.Equal(r1.Keys, want) {
			t.Fatalf("page1 = %v, want %v", r1.Keys, want)
		}
		if len(r1.NextCursor) == 0 {
			t.Fatalf("expected non-empty next_cursor when limit hit")
		}
		r2, err := svc.ScanVertexKeys(ctx, &pb.ScanVertexKeysRequest{Prefix: "users/", Limit: 2, Cursor: r1.NextCursor})
		if err != nil {
			t.Fatalf("ScanVertexKeys page2: %v", err)
		}
		if want := []string{"users/3"}; !slices.Equal(r2.Keys, want) {
			t.Errorf("page2 = %v, want %v", r2.Keys, want)
		}
		if len(r2.NextCursor) != 0 {
			t.Errorf("expected empty next_cursor on final page, got %q", r2.NextCursor)
		}
	})

	t.Run("EmptyPrefixRejected", func(t *testing.T) {
		_, err := svc.ScanVertexKeys(ctx, &pb.ScanVertexKeysRequest{Prefix: ""})
		if err == nil {
			t.Fatalf("expected InvalidArgument for empty prefix")
		}
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("empty-prefix error code = %v, want InvalidArgument", connect.CodeOf(err))
		}
	})

	t.Run("CursorIndependentFromScanVertices", func(t *testing.T) {
		// A ScanVertices cursor must be rejected by ScanVertexKeys...
		rv, err := svc.ScanVertices(ctx, &pb.ScanVerticesRequest{Prefix: "users/", Limit: 1})
		if err != nil || len(rv.NextCursor) == 0 {
			t.Fatalf("setup ScanVertices: err=%v cursor=%d", err, len(rv.NextCursor))
		}
		if _, err := svc.ScanVertexKeys(ctx, &pb.ScanVertexKeysRequest{Prefix: "users/", Limit: 1, Cursor: rv.NextCursor}); err == nil {
			t.Errorf("ScanVertexKeys accepted a ScanVertices cursor; want rejection")
		}
		// ...and a ScanVertexKeys cursor must be rejected by ScanVertices.
		rk, err := svc.ScanVertexKeys(ctx, &pb.ScanVertexKeysRequest{Prefix: "users/", Limit: 1})
		if err != nil || len(rk.NextCursor) == 0 {
			t.Fatalf("setup ScanVertexKeys: err=%v cursor=%d", err, len(rk.NextCursor))
		}
		if _, err := svc.ScanVertices(ctx, &pb.ScanVerticesRequest{Prefix: "users/", Limit: 1, Cursor: rk.NextCursor}); err == nil {
			t.Errorf("ScanVertices accepted a ScanVertexKeys cursor; want rejection")
		}
	})

	t.Run("DescendingOrder", func(t *testing.T) {
		r1, err := svc.ScanVertexKeys(ctx, &pb.ScanVertexKeysRequest{Prefix: "users/", Limit: 2, Order: pb.ScanOrder_SCAN_ORDER_DESC})
		if err != nil {
			t.Fatalf("ScanVertexKeys desc: %v", err)
		}
		if want := []string{"users/3", "users/2"}; !slices.Equal(r1.Keys, want) {
			t.Fatalf("desc page1 = %v, want %v", r1.Keys, want)
		}
		if len(r1.NextCursor) == 0 {
			t.Fatalf("expected next_cursor on descending page1")
		}
		r2, err := svc.ScanVertexKeys(ctx, &pb.ScanVertexKeysRequest{Prefix: "users/", Limit: 2, Order: pb.ScanOrder_SCAN_ORDER_DESC, Cursor: r1.NextCursor})
		if err != nil {
			t.Fatalf("ScanVertexKeys desc page2: %v", err)
		}
		if want := []string{"users/1"}; !slices.Equal(r2.Keys, want) {
			t.Errorf("desc page2 = %v, want %v", r2.Keys, want)
		}
	})

	t.Run("OrderBoundCursor", func(t *testing.T) {
		asc, err := svc.ScanVertexKeys(ctx, &pb.ScanVertexKeysRequest{Prefix: "users/", Limit: 1})
		if err != nil || len(asc.NextCursor) == 0 {
			t.Fatalf("setup asc: err=%v cursor=%d", err, len(asc.NextCursor))
		}
		if _, err := svc.ScanVertexKeys(ctx, &pb.ScanVertexKeysRequest{Prefix: "users/", Limit: 1, Order: pb.ScanOrder_SCAN_ORDER_DESC, Cursor: asc.NextCursor}); err == nil {
			t.Errorf("descending keys scan accepted an ascending cursor; want InvalidArgument")
		} else if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("order mismatch code = %v, want InvalidArgument", connect.CodeOf(err))
		}
	})
}

func TestCountVerticesByPrefix(t *testing.T) {
	fb := newFakeBackend()
	for _, k := range []string{"users/1", "users/2", "orders/1"} {
		fb.vertices[k] = &pb.Vertex{Key: k}
	}
	svc := NewExecutor(fb)
	r, err := svc.CountVerticesByPrefix(context.Background(), &pb.CountVerticesByPrefixRequest{Prefix: "users/"})
	if err != nil {
		t.Fatalf("CountVerticesByPrefix: %v", err)
	}
	if r.Count != 2 {
		t.Errorf("count = %d, want 2", r.Count)
	}
}

func TestDeleteVerticesByPrefix_DryRunAndReal(t *testing.T) {
	fb := newFakeBackend()
	for _, k := range []string{"users/1", "users/2", "users/3"} {
		fb.vertices[k] = &pb.Vertex{Key: k}
	}
	svc := NewExecutor(fb).WithScanLimits(ScanLimits{
		DeleteByPrefixDefaultLimit: 100, DeleteByPrefixMaxLimit: 1000,
		ScanDefaultLimit: 100, ScanMaxLimit: 100,
	})

	// Dry run should not mutate.
	dr, err := svc.DeleteVerticesByPrefix(context.Background(), &pb.DeleteVerticesByPrefixRequest{Prefix: "users/", DryRun: true})
	if err != nil {
		t.Fatalf("DeleteVerticesByPrefix dry: %v", err)
	}
	if dr.Deleted != 3 {
		t.Errorf("dry deleted = %d, want 3", dr.Deleted)
	}
	if len(fb.vertices) != 3 {
		t.Errorf("dry run mutated cache: %d remain", len(fb.vertices))
	}

	// Dry run is capped by limit.
	dr2, err := svc.DeleteVerticesByPrefix(context.Background(), &pb.DeleteVerticesByPrefixRequest{Prefix: "users/", DryRun: true, Limit: 2})
	if err != nil {
		t.Fatalf("DeleteVerticesByPrefix dry capped: %v", err)
	}
	if dr2.Deleted != 2 {
		t.Errorf("dry capped deleted = %d, want 2", dr2.Deleted)
	}

	// Real delete.
	r, err := svc.DeleteVerticesByPrefix(context.Background(), &pb.DeleteVerticesByPrefixRequest{Prefix: "users/"})
	if err != nil {
		t.Fatalf("DeleteVerticesByPrefix: %v", err)
	}
	if r.Deleted != 3 {
		t.Errorf("deleted = %d, want 3", r.Deleted)
	}
	if len(fb.vertices) != 0 {
		t.Errorf("cache still has %d entries after delete", len(fb.vertices))
	}
}

func TestDeleteVerticesByPrefix_ReplicationFrameRejectedBeforeDelete(t *testing.T) {
	cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
	graphcache.EnablePrefixIndex(cache)
	keys := []string{
		"users/a" + strings.Repeat("a", 96),
		"users/b" + strings.Repeat("b", 96),
	}
	for _, key := range keys {
		if err := cache.PutVertex(key, &pb.Vertex{Key: key}); err != nil {
			t.Fatal(err)
		}
	}
	log := mutationlog.New(mutationlog.Options{Capacity: 8, SubscriberBuffer: 8})
	runtime, err := newGraphRuntime(cache, log, hlc.New(hlc.NodeID{0xC0}, hlc.Options{}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	svc := runtime.Executor().WithScanLimits(ScanLimits{
		DeleteByPrefixDefaultLimit: 100,
		DeleteByPrefixMaxLimit:     100,
	})
	replication := runtime.Replication()
	if err := runtime.CertifyInstallationWithReplicationSendLimit(svc, replication, 128); err != nil {
		t.Fatal(err)
	}

	_, err = svc.DeleteVerticesByPrefix(
		context.Background(),
		&pb.DeleteVerticesByPrefixRequest{Prefix: "users/"},
	)
	if connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("oversized prefix delete = %v, want ResourceExhausted", err)
	}
	for _, key := range keys {
		if _, ok := cache.GetVertex(key); !ok {
			t.Fatalf("oversized prefix delete removed %q", key)
		}
	}
	if length, _, _ := runtime.MutationLogStats(); length != 0 {
		t.Fatalf("oversized prefix delete retained %d log entries", length)
	}
	if seq := svc.LocalSeq(hlc.NodeID{0xC0}); seq != 0 {
		t.Fatalf("oversized prefix delete advanced origin seq to %d", seq)
	}
}

func TestStoredVertexPrefixDeleteStopsAtFirstOversizedVictim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, dir := t.Context(), t.TempDir()
		rt, svc := openNamespacedStoredPrefixRuntime(t, dir)
		svc.WithTombstoneTTL(0)
		const frameLimit = 512
		if err := rt.CertifyInstallationWithReplicationSendLimit(svc, rt.Replication(), frameLimit); err != nil {
			t.Fatal(err)
		}
		if !rt.graph.UsesSettledUnprojectedEdgeHeaders() {
			t.Fatal("fixture did not select native GraphOnly staging")
		}
		keys := []string{
			"bounded:a" + strings.Repeat("x", 118),
			"bounded:b" + strings.Repeat("y", 163),
			"bounded:c" + strings.Repeat("z", 175),
			"bounded:d" + strings.Repeat("w", 185),
		}
		public := svc.Public()
		physical := make([]string, len(keys))
		for i, key := range keys {
			physical[i] = keyspace.DataPrefix + key
			if _, err := public.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: key}}); err != nil {
				t.Fatal(err)
			}
		}
		stamp := rt.clock.Now()
		size := func(n int) int {
			m := svc.newLocalMutationLocked(vertexPrefixDeleteOp(physical[:n]), stamp)
			return proto.Size(&pb.SubscribeResponse{Event: &pb.SubscribeResponse_Mutation{Mutation: m}})
		}
		if size(2) > frameLimit || size(3) <= frameLimit {
			t.Fatalf("fixture needs its third key to exceed %d: sizes are %d and %d", frameLimit, size(2), size(3))
		}
		seq, length := requireCommittedOriginSequence(t, svc, rt.NodeID()), rt.log.Len()
		revision := rt.GraphStore().CommittedRevision()
		old, err := rt.GraphStore().Read()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = old.Close() }()

		request := &pb.DeleteVerticesByPrefixRequest{Prefix: "bounded:", Limit: uint32(len(keys))}
		reply, err := public.DeleteVerticesByPrefix(ctx, request)
		var overflow *replicationFrameSizeError
		if reply != nil || connect.CodeOf(err) != connect.CodeResourceExhausted || !errors.As(err, &overflow) {
			t.Fatalf("oversized stored prefix = %v/%v", reply, err)
		}
		if overflow.size != size(3) {
			t.Fatalf("first over-limit frame = %d, want %d (all candidates: %d)", overflow.size, size(3), size(4))
		}
		if requireCommittedOriginSequence(t, svc, rt.NodeID()) != seq || rt.log.Len() != length ||
			rt.GraphStore().CommittedRevision() != revision || rt.graph.StorageError() != nil ||
			svc.pendingLocalMutation != nil || svc.publicationFaultCount != 0 {
			t.Fatal("size refusal changed the selected cut, origin, relay, or repair state")
		}

		request.Limit = 2
		if reply, err := public.DeleteVerticesByPrefix(ctx, request); err != nil || reply.GetDeleted() != 2 {
			t.Fatalf("bounded retry = %v/%v", reply, err)
		}
		m := latestPrefixMutation(t, rt.log)
		if !slices.Equal(m.GetOp().GetDeleteVertices().GetKeys(), physical[:2]) || m.GetSeq() != seq+1 || rt.log.Len() != length+1 {
			t.Fatalf("bounded retry published the wrong relay: %v", m)
		}
		rows, err := graphstorage.Rows()
		if err != nil {
			t.Fatal(err)
		}
		for _, key := range physical[:2] {
			if _, found, err := rows.GetVertex(old.Snapshot, old.Generation, key); !found || err != nil {
				t.Fatalf("old cut lost %q: %t/%v", key, found, err)
			}
		}
		if err := old.Close(); err != nil {
			t.Fatal(err)
		}
		if err := rt.Close(); err != nil {
			t.Fatal(err)
		}
		reopened, next := openNamespacedStoredPrefixRuntime(t, dir)
		if requireCommittedOriginSequence(t, next, reopened.NodeID()) != seq+1 ||
			!proto.Equal(latestPrefixMutation(t, reopened.log), m) {
			t.Fatal("Full reopen did not recover the single exact publication")
		}
		remaining, err := next.Public().ScanVertexKeys(ctx, &pb.ScanVertexKeysRequest{Prefix: request.GetPrefix()})
		if err != nil || !slices.Equal(remaining.GetKeys(), keys[2:]) {
			t.Fatalf("Full reopen survivors = %v/%v", remaining, err)
		}
	})
}

func TestStoredVertexPrefixDeleteAdmissionWithoutSendLimit(t *testing.T) {
	rt, svc := openNamespacedStoredPrefixRuntime(t, t.TempDir())
	if err := rt.CertifyInstallationWithReplicationSendLimit(svc, rt.Replication(), 0); err != nil {
		t.Fatal(err)
	}
	stamp := rt.clock.Now()
	const width = 1 << 20
	key := keyspace.DataPrefix + strings.Repeat("x", width-len(keyspace.DataPrefix))
	keys := slices.Repeat([]string{key}, walwire.MaxRecordBytes/width)
	m := svc.newLocalDeleteMutationLocked(vertexPrefixDeleteOp(keys), stamp, time.Time{})
	// Shrink only the last key, without changing any varint widths.
	fixed := walwire.RecordHeaderSize + walwire.GraphHeaderSize + graphDeleteEffectWALHeaderSize + graphEffectIndexBytes*len(keys)
	last := width - (proto.Size(m) + fixed - walwire.MaxRecordBytes)
	for _, extra := range []int{0, 1} {
		keys[len(keys)-1] = key[:last+extra]
		admit := svc.storedVertexPrefixDeleteAdmission(stamp, time.Time{})
		for _, key := range keys[:len(keys)-1] {
			if err := admit(key); err != nil {
				t.Fatalf("admissible WAL prefix: %v", err)
			}
		}
		got := admit(keys[len(keys)-1])
		effect, err := checkGraphEffectPublicationShape(m)
		if extra == 0 {
			size, sizeErr := ordinaryGraphEffectRecordSize(effect)
			if got != nil || err != nil || sizeErr != nil || size != walwire.MaxRecordBytes {
				t.Fatalf("exact WAL limit: admission=%v, ordinary preflight=%v, size=%d/%v", got, err, size, sizeErr)
			}
		} else if !errors.Is(got, walwire.ErrInvalidRecord) || connect.CodeOf(got) != connect.CodeInvalidArgument ||
			!errors.Is(err, walwire.ErrInvalidRecord) {
			t.Fatalf("over-limit WAL with unlimited send: admission=%v, ordinary preflight=%v", got, err)
		}
	}
}

func TestStoredEdgePrefixDeleteAdmissionWithoutSendLimit(t *testing.T) {
	rt, svc := openNamespacedStoredPrefixRuntime(t, t.TempDir())
	if err := rt.CertifyInstallationWithReplicationSendLimit(svc, rt.Replication(), 0); err != nil {
		t.Fatal(err)
	}
	stamp := rt.clock.Now()
	const width = 1 << 20
	head := keyspace.DataPrefix + strings.Repeat("x", width-len(keyspace.DataPrefix))
	key := graphcache.EdgeKey[string]{Tail: keyspace.DataPrefix + "tail", Head: head}
	keys := slices.Repeat([]graphcache.EdgeKey[string]{key}, walwire.MaxRecordBytes/width)
	m := svc.newLocalDeleteMutationLocked(edgePrefixDeleteOp(keys), stamp, time.Time{})
	// Shrink only the last endpoint, without changing any varint widths.
	fixed := walwire.RecordHeaderSize + walwire.GraphHeaderSize + graphDeleteEffectWALHeaderSize + graphEffectIndexBytes*len(keys)
	last := width - (proto.Size(m) + fixed - walwire.MaxRecordBytes)
	for _, extra := range []int{0, 1} {
		keys[len(keys)-1].Head = head[:last+extra]
		admit := svc.storedEdgePrefixDeleteAdmission(stamp, time.Time{})
		for _, key := range keys[:len(keys)-1] {
			if err := admit(key); err != nil {
				t.Fatalf("admissible WAL prefix: %v", err)
			}
		}
		got := admit(keys[len(keys)-1])
		effect, err := checkGraphEffectPublicationShape(svc.newLocalDeleteMutationLocked(edgePrefixDeleteOp(keys), stamp, time.Time{}))
		if extra == 0 {
			size, sizeErr := ordinaryGraphEffectRecordSize(effect)
			if got != nil || err != nil || sizeErr != nil || size != walwire.MaxRecordBytes {
				t.Fatalf("exact WAL limit: admission=%v, ordinary preflight=%v, size=%d/%v", got, err, size, sizeErr)
			}
		} else if !errors.Is(got, walwire.ErrInvalidRecord) || connect.CodeOf(got) != connect.CodeInvalidArgument ||
			!errors.Is(err, walwire.ErrInvalidRecord) {
			t.Fatalf("over-limit WAL with unlimited send: admission=%v, ordinary preflight=%v", got, err)
		}
	}
}

func TestDeleteVerticesByPrefix_AtomicVictimSelection(t *testing.T) {
	for _, tombstone := range []struct {
		name string
		ttl  time.Duration
	}{
		{name: "no tombstones"},
		{name: "tombstones", ttl: time.Hour},
	} {
		t.Run(tombstone.name, func(t *testing.T) {
			cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
			graphcache.EnablePrefixIndex(cache)
			for _, key := range []string{"users/a", "users/b"} {
				if err := cache.PutVertex(key, &pb.Vertex{Key: key}); err != nil {
					t.Fatal(err)
				}
			}
			backend := &prefixScanReapBackend{GraphCache: cache}
			log := mutationlog.New(mutationlog.Options{Capacity: 8, SubscriberBuffer: 8})
			t.Cleanup(func() { _ = log.Close() })
			svc := NewExecutor(backend).
				WithReplication(log, hlc.New(hlc.NodeID{0xF1}, hlc.Options{}), nil).
				WithTombstoneTTL(tombstone.ttl)

			resp, err := svc.DeleteVerticesByPrefix(context.Background(), &pb.DeleteVerticesByPrefixRequest{
				Prefix: "users/", Limit: 1,
			})
			if err != nil {
				t.Fatal(err)
			}
			if resp.GetDeleted() != 1 {
				t.Fatalf("deleted = %d with %d live matches remaining; want 1", resp.GetDeleted(), cache.CountByPrefix("users/"))
			}
			if backend.vertexScans != 0 {
				t.Fatalf("replicated delete ran %d unlocked scans", backend.vertexScans)
			}
			if _, ok := cache.GetVertex("users/a"); ok {
				t.Fatal("first victim remains")
			}
			if _, ok := cache.GetVertex("users/b"); !ok {
				t.Fatal("bounded delete removed the second victim")
			}
			if mutation := latestPrefixMutation(t, log); !slices.Equal(mutation.GetOp().GetDeleteVertices().GetKeys(), []string{"users/a"}) {
				t.Fatalf("logged mutation = %v, want exact first victim", mutation)
			}
		})
	}
}

func TestDeletePrefix_CancelledBeforeEmptyCacheLock(t *testing.T) {
	for _, tc := range []struct {
		name string
		edge bool
		ttl  time.Duration
	}{
		{name: "vertex without tombstones"},
		{name: "vertex with tombstones", ttl: time.Hour},
		{name: "edge without tombstones", edge: true},
		{name: "edge with tombstones", edge: true, ttl: time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			backend := &prefixCancelBackend{Backend: cache, cancel: cancel}
			log := mutationlog.New(mutationlog.Options{Capacity: 8})
			t.Cleanup(func() { _ = log.Close() })
			node := hlc.NodeID{0xE0}
			svc := NewExecutor(backend).
				WithReplication(log, hlc.New(node, hlc.Options{}), nil).
				WithTombstoneTTL(tc.ttl)

			var err error
			if tc.edge {
				_, err = svc.DeleteEdgesByPrefix(ctx, &pb.DeleteEdgesByPrefixRequest{TailPrefix: "users/"})
			} else {
				_, err = svc.DeleteVerticesByPrefix(ctx, &pb.DeleteVerticesByPrefixRequest{Prefix: "users/"})
			}
			if connect.CodeOf(err) != connect.CodeCanceled {
				t.Fatalf("canceled prefix delete = %v, want Canceled", err)
			}
			if log.Len() != 0 || svc.LocalSeq(node) != 0 {
				t.Fatal("canceled prefix delete published a mutation")
			}
		})
	}
}

// TestDeleteVerticesByPrefix_CausalLimitReplicatesExactVictim verifies that a
// bounded local prefix delete is represented on the HA log by the exact key
// that committed. Replaying the broad prefix on a peer would delete both
// matches and violate both the request limit and the causal admission result.
// A second call needs a new causal identity, so it must reject atomically and
// leave both graph state and the mutation log unchanged.
func TestDeleteVerticesByPrefix_CausalLimitReplicatesExactVictim(t *testing.T) {
	ctx := context.Background()
	newCache := func() *graphcache.GraphCache[string, *pb.Vertex] {
		cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
		graphcache.EnablePrefixIndex(cache)
		cache.SetCausalMetadataLimits(graphcache.CausalMetadataLimits{MaxVertexEntries: 1})
		for _, key := range []string{"users/a", "users/b"} {
			if err := cache.PutVertex(key, &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: key}}); err != nil {
				t.Fatalf("seed %q: %v", key, err)
			}
		}
		return cache
	}
	originCache := newCache()
	peerCache := newCache()
	log := mutationlog.New(mutationlog.Options{Capacity: 8, SubscriberBuffer: 8})
	t.Cleanup(func() { _ = log.Close() })
	origin := NewExecutor(originCache).
		WithTombstoneTTL(time.Hour).
		WithReplication(log, hlc.New(hlc.NodeID{0xC1}, hlc.Options{}), nil)
	peer := NewExecutor(peerCache).WithTombstoneTTL(time.Hour)

	resp, err := origin.DeleteVerticesByPrefix(ctx, &pb.DeleteVerticesByPrefixRequest{Prefix: "users/", Limit: 1})
	if err != nil {
		t.Fatalf("first bounded delete: %v", err)
	}
	if resp.GetDeleted() != 1 {
		t.Fatalf("first bounded delete count = %d, want 1", resp.GetDeleted())
	}
	mutation := latestPrefixMutation(t, log)
	exact := mutation.GetOp().GetDeleteVertices()
	if exact == nil || len(exact.GetKeys()) != 1 {
		t.Fatalf("logged op = %v, want exact single-key DeleteVertices", mutation.GetOp())
	}
	committed := exact.GetKeys()[0]
	remaining := "users/a"
	if committed == remaining {
		remaining = "users/b"
	}
	if _, ok := originCache.GetVertex(committed); ok {
		t.Fatalf("origin retained committed victim %q", committed)
	}
	if _, ok := originCache.GetVertex(remaining); !ok {
		t.Fatalf("origin widened bounded delete to %q", remaining)
	}

	if err := peer.ApplyMutation(ctx, mutation); err != nil {
		t.Fatalf("peer apply exact delete: %v", err)
	}
	if _, ok := peerCache.GetVertex(committed); ok {
		t.Fatalf("peer retained committed victim %q", committed)
	}
	if _, ok := peerCache.GetVertex(remaining); !ok {
		t.Fatalf("peer replay widened exact delete to %q", remaining)
	}

	beforeSeq, _ := log.LastSeq()
	beforeEntries := originCache.CausalMetadataStats().VertexEntries
	_, err = origin.DeleteVerticesByPrefix(ctx, &pb.DeleteVerticesByPrefixRequest{Prefix: "users/", Limit: 1})
	if connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("second identity error = %v (%v), want ResourceExhausted", err, connect.CodeOf(err))
	}
	if afterSeq, _ := log.LastSeq(); afterSeq != beforeSeq {
		t.Fatalf("rejected prefix delete appended log seq %d -> %d", beforeSeq, afterSeq)
	}
	if _, ok := originCache.GetVertex(remaining); !ok {
		t.Fatalf("rejected prefix delete removed %q", remaining)
	}
	if got := originCache.CausalMetadataStats().VertexEntries; got != beforeEntries {
		t.Fatalf("rejected prefix delete changed causal entries %d -> %d", beforeEntries, got)
	}
}

func TestDeleteVerticesByPrefix_ZeroTombstoneTTLReplicatesExactVictim(t *testing.T) {
	ctx := context.Background()
	newCache := func() *graphcache.GraphCache[string, *pb.Vertex] {
		cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
		graphcache.EnablePrefixIndex(cache)
		for _, key := range []string{"users/a", "users/b"} {
			if err := cache.PutVertex(key, &pb.Vertex{Key: key}); err != nil {
				t.Fatalf("seed %q: %v", key, err)
			}
		}
		return cache
	}
	originCache, peerCache := newCache(), newCache()
	log := mutationlog.New(mutationlog.Options{Capacity: 8, SubscriberBuffer: 8})
	t.Cleanup(func() { _ = log.Close() })
	origin := NewExecutor(originCache).
		WithReplication(log, hlc.New(hlc.NodeID{0xD1}, hlc.Options{}), nil)
	peer := NewExecutor(peerCache)

	resp, err := origin.DeleteVerticesByPrefix(ctx, &pb.DeleteVerticesByPrefixRequest{
		Prefix: "users/", Limit: 1,
	})
	if err != nil || resp.GetDeleted() != 1 {
		t.Fatalf("bounded zero-TTL delete = (%v, %v), want deleted=1", resp, err)
	}
	mutation := latestPrefixMutation(t, log)
	exact := mutation.GetOp().GetDeleteVertices()
	if exact == nil || len(exact.GetKeys()) != 1 || mutation.GetOp().GetDeleteVerticesByPrefix() != nil {
		t.Fatalf("logged op = %v, want exact single-key DeleteVertices", mutation.GetOp())
	}
	committed := exact.GetKeys()[0]
	remaining := "users/a"
	if committed == remaining {
		remaining = "users/b"
	}
	if err := peer.ApplyMutation(ctx, mutation); err != nil {
		t.Fatalf("peer apply exact zero-TTL delete: %v", err)
	}
	for name, cache := range map[string]*graphcache.GraphCache[string, *pb.Vertex]{
		"origin": originCache, "peer": peerCache,
	} {
		if _, ok := cache.GetVertex(committed); ok {
			t.Fatalf("%s retained committed victim %q", name, committed)
		}
		if _, ok := cache.GetVertex(remaining); !ok {
			t.Fatalf("%s widened bounded delete to %q", name, remaining)
		}
	}
}

// TestDeleteEdgesByPrefix_ValidationDryRunAndReal covers the #899 handler:
// the whole-graph-wipe guard (both prefixes empty -> InvalidArgument + reject
// hook), the non-mutating dry run (count only, capped by limit), and the real
// delete (mutates and reports the count).
func TestDeleteEdgesByPrefix_ValidationDryRunAndReal(t *testing.T) {
	seed := func() *fakeBackend {
		fb := newFakeBackend()
		fb.edges = map[string]map[string]float32{
			"user:1":  {"post:10": 1, "post:11": 1, "session:a": 1},
			"user:2":  {"post:20": 1, "session:b": 1},
			"admin:1": {"post:99": 1},
		}
		return fb
	}
	limits := ScanLimits{
		DeleteByPrefixDefaultLimit: 100, DeleteByPrefixMaxLimit: 1000,
		ScanDefaultLimit: 100, ScanMaxLimit: 100,
	}
	ctx := context.Background()

	// Both prefixes empty is rejected and fires the validation hook.
	{
		var reasons []string
		svc := NewExecutor(seed()).
			WithScanLimits(limits).
			WithValidationRejectHook(func(r string) { reasons = append(reasons, r) })
		_, err := svc.DeleteEdgesByPrefix(ctx, &pb.DeleteEdgesByPrefixRequest{})
		if err == nil {
			t.Fatal("both-empty prefix: expected error")
		}
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("both-empty prefix: code = %v, want InvalidArgument", connect.CodeOf(err))
		}
		if len(reasons) != 1 || reasons[0] != "empty_edge_prefix" {
			t.Fatalf("reject hook = %v, want [empty_edge_prefix]", reasons)
		}
	}

	// Dry run counts the tail-scoped matches without mutating.
	{
		fb := seed()
		svc := NewExecutor(fb).WithScanLimits(limits)
		dr, err := svc.DeleteEdgesByPrefix(ctx, &pb.DeleteEdgesByPrefixRequest{TailPrefix: "user:", DryRun: true})
		if err != nil {
			t.Fatalf("dry run: %v", err)
		}
		if dr.Deleted != 5 {
			t.Errorf("dry deleted = %d, want 5", dr.Deleted)
		}
		total := 0
		for _, hs := range fb.edges {
			total += len(hs)
		}
		if total != 6 {
			t.Errorf("dry run mutated edges: %d remain, want 6", total)
		}
	}

	// Dry run is capped by limit.
	{
		svc := NewExecutor(seed()).WithScanLimits(limits)
		dr, err := svc.DeleteEdgesByPrefix(ctx, &pb.DeleteEdgesByPrefixRequest{TailPrefix: "user:", DryRun: true, Limit: 2})
		if err != nil {
			t.Fatalf("dry run capped: %v", err)
		}
		if dr.Deleted != 2 {
			t.Errorf("dry capped deleted = %d, want 2", dr.Deleted)
		}
	}

	// Real delete with tail+head intersection removes exactly the matches.
	{
		fb := seed()
		svc := NewExecutor(fb).WithScanLimits(limits)
		r, err := svc.DeleteEdgesByPrefix(ctx, &pb.DeleteEdgesByPrefixRequest{TailPrefix: "user:", HeadPrefix: "post:"})
		if err != nil {
			t.Fatalf("real delete: %v", err)
		}
		if r.Deleted != 3 {
			t.Errorf("deleted = %d, want 3", r.Deleted)
		}
		total := 0
		for _, hs := range fb.edges {
			total += len(hs)
		}
		if total != 3 {
			t.Errorf("after delete: %d edges remain, want 3", total)
		}
	}
}

func TestDeleteEdgesByPrefix_ReplicationFrameRejectedBeforeDelete(t *testing.T) {
	cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
	graphcache.EnablePrefixIndex(cache)
	edges := []graphcache.EdgeKey[string]{
		{Tail: "users/a" + strings.Repeat("a", 96), Head: "posts/a" + strings.Repeat("a", 96)},
		{Tail: "users/b" + strings.Repeat("b", 96), Head: "posts/b" + strings.Repeat("b", 96)},
	}
	for _, key := range edges {
		cache.PutEdgeWithExpiration(key.Tail, key.Head, 1, time.Now().Add(time.Hour))
	}
	log := mutationlog.New(mutationlog.Options{Capacity: 8, SubscriberBuffer: 8})
	runtime, err := newGraphRuntime(cache, log, hlc.New(hlc.NodeID{0xC4}, hlc.Options{}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	svc := runtime.Executor().WithScanLimits(ScanLimits{
		DeleteByPrefixDefaultLimit: 100,
		DeleteByPrefixMaxLimit:     100,
	})
	replication := runtime.Replication()
	if err := runtime.CertifyInstallationWithReplicationSendLimit(svc, replication, 128); err != nil {
		t.Fatal(err)
	}

	_, err = svc.DeleteEdgesByPrefix(context.Background(), &pb.DeleteEdgesByPrefixRequest{
		TailPrefix: "users/", HeadPrefix: "posts/",
	})
	if connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("oversized edge prefix delete = %v, want ResourceExhausted", err)
	}
	for _, key := range edges {
		if _, ok := cache.GetWeight(key.Tail, key.Head); !ok {
			t.Fatalf("oversized edge prefix delete removed %q -> %q", key.Tail, key.Head)
		}
	}
	if length, _, _ := runtime.MutationLogStats(); length != 0 {
		t.Fatalf("oversized edge prefix delete retained %d log entries", length)
	}
	if seq := svc.LocalSeq(hlc.NodeID{0xC4}); seq != 0 {
		t.Fatalf("oversized edge prefix delete advanced origin seq to %d", seq)
	}
}

func TestStoredEdgePrefixDeleteFrameRefusalPreservesPinnedBackup(t *testing.T) {
	for _, tc := range []struct {
		name     string
		open     func(*testing.T, string) (*ServingRuntime, *Executor)
		receipts bool
	}{
		{"GraphOnly", openNamespacedStoredPrefixRuntime, false},
		{"Receipt", openNamespacedReceiptPrefixRuntime, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				rt, svc := tc.open(t, t.TempDir())
				svc.WithTombstoneTTL(time.Hour)
				const frameLimit = 512
				replica := rt.Replication()
				if err := rt.CertifyInstallationWithReplicationSendLimit(svc, replica, frameLimit); err != nil {
					t.Fatal(err)
				}
				if tc.receipts {
					if err := rt.CertifyReceiptBackup(svc, replica); err != nil {
						t.Fatal(err)
					}
					if err := rt.ActivatePublicReceipts(svc, replica); err != nil {
						t.Fatal(err)
					}
				}
				if !rt.graph.UsesSettledUnprojectedEdgeHeaders() || rt.ReceiptsEnabled() != tc.receipts {
					t.Fatal("fixture did not select the intended native staging profile")
				}
				public := svc.Public()
				const tail = "tail"
				heads := []string{"p:a", "p:b", "p:c"}
				var physical []graphcache.EdgeKey[string]
				for i := range heads {
					heads[i] += strings.Repeat("x", 220)
					if _, err := public.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: tail, Head: heads[i], Weight: 1}}); err != nil {
						t.Fatal(err)
					}
					physical = append(physical, graphcache.EdgeKey[string]{Tail: keyspace.DataPrefix + tail, Head: keyspace.DataPrefix + heads[i]})
				}
				db := rt.GraphStore()
				seq, rev, length := requireCommittedOriginSequence(t, svc, rt.NodeID()), db.CommittedRevision(), rt.log.Len()
				stamp, expiration, err := svc.sampleDeleteStamp()
				if err != nil {
					t.Fatal(err)
				}
				size := func(n int) int {
					m := svc.newLocalDeleteMutationLocked(edgePrefixDeleteOp(physical[:n]), stamp, expiration)
					return proto.Size(&pb.SubscribeResponse{Event: &pb.SubscribeResponse_Mutation{Mutation: m}})
				}
				if size(1) > frameLimit || size(2) <= frameLimit || size(3) <= size(2) {
					t.Fatalf("fixture needs only its first victim to fit: sizes %d, %d, %d for limit %d", size(1), size(2), size(3), frameLimit)
				}

				sender := &recordingSender{}
				sender.onSend = func(*pb.BackupSnapshotResponse) error {
					sender.onSend = nil // The Backup has not reached its Edge scan yet.
					if pins := db.StorageObservation().GraphReadViews; pins != 1 {
						t.Fatalf("Backup holds %d pins, want one", pins)
					}
					request := &pb.DeleteEdgesByPrefixRequest{TailPrefix: tail, HeadPrefix: "p:", Limit: uint32(len(heads))}
					reply, err := public.DeleteEdgesByPrefix(ctx, request)
					var overflow *replicationFrameSizeError
					if reply != nil || connect.CodeOf(err) != connect.CodeResourceExhausted || !errors.As(err, &overflow) {
						t.Fatalf("oversized stored Edge prefix = %v/%v", reply, err)
					}
					if overflow.size != size(2) {
						t.Fatalf("first over-limit frame = %d, want %d (all candidates: %d)", overflow.size, size(2), size(3))
					}
					physicalRequest := &pb.DeleteEdgesByPrefixRequest{
						TailPrefix: keyspace.DataPrefix + request.GetTailPrefix(),
						HeadPrefix: keyspace.DataPrefix + request.GetHeadPrefix(),
						Limit:      request.GetLimit(),
					}
					if visited, err := probeStoredEdgePrefixSelection(t, ctx, rt, svc, physicalRequest, stamp, expiration); visited != 2 ||
						!errors.As(err, &overflow) || overflow.size != size(2) {
						t.Fatalf("first frame refusal visited %d candidates: %v", visited, err)
					}
					if requireCommittedOriginSequence(t, svc, rt.NodeID()) != seq || db.CommittedRevision() != rev ||
						rt.log.Len() != length || rt.graph.StorageError() != nil || svc.pendingLocalMutation != nil ||
						svc.publicationFaultCount != 0 || svc.receiptCommitFaulted {
						t.Fatal("frame refusal changed the selected cut, Origin, relay, or repair state")
					}
					if pins := db.StorageObservation().GraphReadViews; pins != 1 {
						t.Fatalf("frame refusal left %d pins, want only the Backup", pins)
					}

					request.Limit = 1
					if reply, err := public.DeleteEdgesByPrefix(ctx, request); err != nil || reply.GetDeleted() != 1 {
						t.Fatalf("bounded retry = %v/%v", reply, err)
					}
					return nil
				}
				if err := public.BackupSnapshot(ctx, &pb.BackupSnapshotRequest{}, sender); err != nil {
					t.Fatal(err)
				}
				_, snapshotEdges := splitBackupSnapshotResponses(sender.records)
				for _, head := range heads {
					if edge := snapshotEdges[tail+"->"+head]; edge.GetWeight() != 1 {
						t.Fatalf("original Backup lost Edge to %q: %v", head, edge)
					}
				}
				m := latestPrefixMutation(t, rt.log)
				if m.GetSeq() != seq+1 || !proto.Equal(m.GetOp(), edgePrefixDeleteOp(physical[:1])) || rt.log.Len() != length+1 {
					t.Fatalf("retry did not publish one exact victim: %v", m)
				}
				for i, head := range heads {
					_, err := public.GetEdge(ctx, &pb.GetEdgeRequest{Tail: tail, Head: head})
					if i == 0 && connect.CodeOf(err) != connect.CodeNotFound || i != 0 && err != nil {
						t.Fatalf("selected Edge to %q: %v", head, err)
					}
				}
				if pins := db.StorageObservation().GraphReadViews; pins != 0 {
					t.Fatalf("Backup completion left %d graph pins", pins)
				}
			})
		})
	}
}

// TestDeleteEdgesByPrefix_CausalLimitReplicatesExactVictim is the edge sibling
// of TestDeleteVerticesByPrefix_CausalLimitReplicatesExactVictim.
func TestDeleteEdgesByPrefix_CausalLimitReplicatesExactVictim(t *testing.T) {
	ctx := context.Background()
	type edgeID struct{ tail, head string }
	edges := []edgeID{{tail: "users/a", head: "posts/a"}, {tail: "users/b", head: "posts/b"}}
	newCache := func() *graphcache.GraphCache[string, *pb.Vertex] {
		cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
		graphcache.EnablePrefixIndex(cache)
		cache.SetCausalMetadataLimits(graphcache.CausalMetadataLimits{MaxEdgeEntries: 1})
		for _, edge := range edges {
			cache.PutEdgeWithExpiration(edge.tail, edge.head, 1, time.Now().Add(time.Hour))
		}
		return cache
	}
	originCache := newCache()
	peerCache := newCache()
	log := mutationlog.New(mutationlog.Options{Capacity: 8, SubscriberBuffer: 8})
	t.Cleanup(func() { _ = log.Close() })
	origin := NewExecutor(originCache).
		WithTombstoneTTL(time.Hour).
		WithReplication(log, hlc.New(hlc.NodeID{0xC2}, hlc.Options{}), nil)
	peer := NewExecutor(peerCache).WithTombstoneTTL(time.Hour)

	resp, err := origin.DeleteEdgesByPrefix(ctx, &pb.DeleteEdgesByPrefixRequest{
		TailPrefix: "users/", HeadPrefix: "posts/", Limit: 1,
	})
	if err != nil {
		t.Fatalf("first bounded edge delete: %v", err)
	}
	if resp.GetDeleted() != 1 {
		t.Fatalf("first bounded edge delete count = %d, want 1", resp.GetDeleted())
	}
	mutation := latestPrefixMutation(t, log)
	exact := mutation.GetOp().GetDeleteEdges()
	if exact == nil || len(exact.GetEdges()) != 1 {
		t.Fatalf("logged op = %v, want exact single-key DeleteEdges", mutation.GetOp())
	}
	committed := edgeID{tail: exact.GetEdges()[0].GetTail(), head: exact.GetEdges()[0].GetHead()}
	remaining := edges[0]
	if committed == remaining {
		remaining = edges[1]
	}
	if _, ok := originCache.GetWeight(committed.tail, committed.head); ok {
		t.Fatalf("origin retained committed edge %q -> %q", committed.tail, committed.head)
	}
	if _, ok := originCache.GetWeight(remaining.tail, remaining.head); !ok {
		t.Fatalf("origin widened bounded edge delete to %q -> %q", remaining.tail, remaining.head)
	}

	if err := peer.ApplyMutation(ctx, mutation); err != nil {
		t.Fatalf("peer apply exact edge delete: %v", err)
	}
	if _, ok := peerCache.GetWeight(committed.tail, committed.head); ok {
		t.Fatalf("peer retained committed edge %q -> %q", committed.tail, committed.head)
	}
	if _, ok := peerCache.GetWeight(remaining.tail, remaining.head); !ok {
		t.Fatalf("peer replay widened exact edge delete to %q -> %q", remaining.tail, remaining.head)
	}

	beforeSeq, _ := log.LastSeq()
	beforeEntries := originCache.CausalMetadataStats().EdgeEntries
	_, err = origin.DeleteEdgesByPrefix(ctx, &pb.DeleteEdgesByPrefixRequest{
		TailPrefix: "users/", HeadPrefix: "posts/", Limit: 1,
	})
	if connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("second edge identity error = %v (%v), want ResourceExhausted", err, connect.CodeOf(err))
	}
	if afterSeq, _ := log.LastSeq(); afterSeq != beforeSeq {
		t.Fatalf("rejected edge prefix delete appended log seq %d -> %d", beforeSeq, afterSeq)
	}
	if _, ok := originCache.GetWeight(remaining.tail, remaining.head); !ok {
		t.Fatalf("rejected edge prefix delete removed %q -> %q", remaining.tail, remaining.head)
	}
	if got := originCache.CausalMetadataStats().EdgeEntries; got != beforeEntries {
		t.Fatalf("rejected edge prefix delete changed causal entries %d -> %d", beforeEntries, got)
	}
}

func TestDeleteEdgesByPrefix_ZeroTombstoneTTLReplicatesExactVictim(t *testing.T) {
	ctx := context.Background()
	type edgeID struct{ tail, head string }
	edges := []edgeID{{tail: "users/a", head: "posts/a"}, {tail: "users/b", head: "posts/b"}}
	newCache := func() *graphcache.GraphCache[string, *pb.Vertex] {
		cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
		graphcache.EnablePrefixIndex(cache)
		for _, edge := range edges {
			cache.PutEdgeWithExpiration(edge.tail, edge.head, 1, time.Now().Add(time.Hour))
		}
		return cache
	}
	originCache, peerCache := newCache(), newCache()
	log := mutationlog.New(mutationlog.Options{Capacity: 8, SubscriberBuffer: 8})
	t.Cleanup(func() { _ = log.Close() })
	origin := NewExecutor(originCache).
		WithReplication(log, hlc.New(hlc.NodeID{0xD2}, hlc.Options{}), nil)
	peer := NewExecutor(peerCache)

	resp, err := origin.DeleteEdgesByPrefix(ctx, &pb.DeleteEdgesByPrefixRequest{
		TailPrefix: "users/", HeadPrefix: "posts/", Limit: 1,
	})
	if err != nil || resp.GetDeleted() != 1 {
		t.Fatalf("bounded zero-TTL edge delete = (%v, %v), want deleted=1", resp, err)
	}
	mutation := latestPrefixMutation(t, log)
	exact := mutation.GetOp().GetDeleteEdges()
	if exact == nil || len(exact.GetEdges()) != 1 || mutation.GetOp().GetDeleteEdgesByPrefix() != nil {
		t.Fatalf("logged op = %v, want exact single-edge DeleteEdges", mutation.GetOp())
	}
	committed := edgeID{tail: exact.GetEdges()[0].GetTail(), head: exact.GetEdges()[0].GetHead()}
	remaining := edges[0]
	if committed == remaining {
		remaining = edges[1]
	}
	if err := peer.ApplyMutation(ctx, mutation); err != nil {
		t.Fatalf("peer apply exact zero-TTL edge delete: %v", err)
	}
	for name, cache := range map[string]*graphcache.GraphCache[string, *pb.Vertex]{
		"origin": originCache, "peer": peerCache,
	} {
		if _, ok := cache.GetWeight(committed.tail, committed.head); ok {
			t.Fatalf("%s retained committed edge %q -> %q", name, committed.tail, committed.head)
		}
		if _, ok := cache.GetWeight(remaining.tail, remaining.head); !ok {
			t.Fatalf("%s widened bounded edge delete to %q -> %q", name, remaining.tail, remaining.head)
		}
	}
}

func TestDeleteEdgesByPrefix_AtomicVictimSelection(t *testing.T) {
	for _, tombstone := range []struct {
		name string
		ttl  time.Duration
	}{
		{name: "no tombstones"},
		{name: "tombstones", ttl: time.Hour},
	} {
		t.Run(tombstone.name, func(t *testing.T) {
			cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
			graphcache.EnablePrefixIndex(cache)
			for _, head := range []string{"posts/a", "posts/b"} {
				cache.PutEdgeWithExpiration("users/a", head, 1, time.Now().Add(time.Hour))
			}
			backend := &prefixScanReapBackend{GraphCache: cache}
			log := mutationlog.New(mutationlog.Options{Capacity: 8, SubscriberBuffer: 8})
			t.Cleanup(func() { _ = log.Close() })
			svc := NewExecutor(backend).
				WithReplication(log, hlc.New(hlc.NodeID{0xF2}, hlc.Options{}), nil).
				WithTombstoneTTL(tombstone.ttl)

			resp, err := svc.DeleteEdgesByPrefix(context.Background(), &pb.DeleteEdgesByPrefixRequest{
				TailPrefix: "users/", HeadPrefix: "posts/", Limit: 1,
			})
			if err != nil {
				t.Fatal(err)
			}
			if resp.GetDeleted() != 1 {
				t.Fatalf("deleted = %d with later edge still live; want 1", resp.GetDeleted())
			}
			if backend.edgeScans != 0 {
				t.Fatalf("replicated edge delete ran %d unlocked scans", backend.edgeScans)
			}
			if _, ok := cache.GetWeight("users/a", "posts/a"); ok {
				t.Fatal("first edge remains")
			}
			if _, ok := cache.GetWeight("users/a", "posts/b"); !ok {
				t.Fatal("bounded delete removed the second edge")
			}
			mutation := latestPrefixMutation(t, log)
			edges := mutation.GetOp().GetDeleteEdges().GetEdges()
			if len(edges) != 1 || edges[0].GetTail() != "users/a" || edges[0].GetHead() != "posts/a" {
				t.Fatalf("logged mutation = %v, want exact first edge", mutation)
			}
		})
	}
}

// TestScan_BadCursorFiresValidationRejectHook covers the #222
func TestScan_BadCursorFiresValidationRejectHook(t *testing.T) {
	fb := newFakeBackend()
	var got []string
	svc := NewExecutor(fb).
		WithValidationRejectHook(func(reason string) { got = append(got, reason) })
	ctx := context.Background()

	if _, err := svc.ScanVertices(ctx, &pb.ScanVerticesRequest{Prefix: "x", Cursor: []byte("not-base64-or-anything-valid!!!")}); err == nil {
		t.Fatal("ScanVertices with bad cursor: expected error")
	}
	if _, err := svc.ScanEdges(ctx, &pb.ScanEdgesRequest{TailPrefix: "x", Cursor: []byte("not-base64-or-anything-valid!!!")}); err == nil {
		t.Fatal("ScanEdges with bad cursor: expected error")
	}
	if len(got) != 2 || got[0] != "bad_cursor" || got[1] != "bad_cursor" {
		t.Fatalf("reject hook calls = %v, want [bad_cursor bad_cursor]", got)
	}
}

func TestSparseReceiptRuntimePublishesBoundedVertexPrefixDelete(t *testing.T) {
	for _, profile := range []struct {
		name      string
		ttl       time.Duration
		connected bool
		corrupt   bool
	}{
		{name: "causal", ttl: time.Hour},
		{name: "floor-free"},
		{name: "connected causal", ttl: time.Hour, connected: true},
		{name: "connected floor-free", connected: true},
		{name: "reject inconsistent connected incidence", ttl: time.Hour, connected: true, corrupt: true},
	} {
		t.Run(profile.name, func(t *testing.T) {
			ctx, dir := t.Context(), t.TempDir()
			cfg := durableRuntimeTestConfig(dir)
			if profile.connected {
				cfg.DefaultTTL = 0
				cfg.NamespaceFormat = keyspace.Version
			}
			cfg.ConfigureGraph = func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
				if profile.connected {
					graph.RetainDanglingEdgeHistory()
				}
				graphcache.EnableStorageKeyPrefixIndex(graph)
				return nil
			}
			rt, s := openTarpReceiptTestRuntimeWithStoragePolicy(t, dir, cfg, true, true)
			rows, err := graphstorage.Rows()
			if err != nil {
				t.Fatal(err)
			}
			prefix := "p:"
			if profile.connected {
				prefix = keyspace.DataPrefix + prefix
			}
			excluded, victim, beyond := prefix+"0", prefix+"a", prefix+"b"
			items := []*pb.Vertex{{Key: excluded}, {Key: victim}, {Key: beyond}}
			var expires time.Time
			if !profile.connected || !profile.corrupt {
				expires = time.Now().Add(30 * time.Minute)
				items[1].Expiration = timestamppb.New(expires)
			}
			if _, err := s.PutVertices(ctx, &pb.PutVerticesRequest{
				Vertices: items, ReceiptContext: publicReceiptContext(t, rt, 0x6a, len(items)),
			}); err != nil {
				t.Fatal(err)
			}
			if profile.connected {
				if _, err := s.Public().PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "p:a", Head: "p:b", Weight: 2}}); err != nil {
					t.Fatal(err)
				}
				if err := rt.Close(); err != nil {
					t.Fatal(err)
				}
				rt, s = openCertifiedReceiptGraph(t, cfg)
				if !rt.graph.UsesSettledUnprojectedEdgeHeaders() || rt.graph.EdgeCount() != 1 || rt.graph.ResidentEdgeCount() != 0 {
					t.Fatal("fixture lacks a durable-only Edge")
				}
			}
			s.WithTombstoneTTL(profile.ttl)
			s.WithScanLimits(ScanLimits{DeleteByPrefixDefaultLimit: 1, DeleteByPrefixMaxLimit: 1})
			if len(rt.graph.SnapshotVertices()) != 0 {
				t.Fatal("fixture retained Vertex descriptors")
			}
			view, err := graphcache.NewQueryView([]graphcache.KeyRange{{Lower: victim, Upper: prefix + "c"}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			scoped := graphcache.WithQueryView(ctx, view)
			req := &pb.DeleteVerticesByPrefixRequest{Prefix: prefix, Limit: 2}
			origin := rt.clock.NodeID()
			seq := s.LocalSeq(origin)
			beforeLog := rt.log.Len()
			check := func(deleted bool) {
				t.Helper()
				for _, item := range items {
					got, err := s.GetVertex(ctx, &pb.GetVertexRequest{Key: item.GetKey()})
					if deleted && item.GetKey() == victim {
						if connect.CodeOf(err) != connect.CodeNotFound {
							t.Fatalf("prefix victim %q = %v/%v, want absent", victim, got, err)
						}
					} else if err != nil || !prototime.Expiration(got.GetVertex().GetExpiration()).Equal(prototime.Expiration(item.GetExpiration())) ||
						got.GetVertex().GetKey() != item.GetKey() {
						t.Fatalf("prefix preimage %q = %v/%v, want %v", item.GetKey(), got, err, item)
					}
				}
			}
			check(false)
			old, err := rt.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := old.Close(); err != nil {
					t.Error(err)
				}
			}()
			if profile.corrupt {
				// Bypass the owned topology writer to remove only the outgoing
				// degree. Headers, Sources, Vertex rows and floor witnesses stay.
				var degreeKey []byte
				outgoing := make([]byte, 16)
				outgoing[15] = 1
				for row, err := range old.Rows().Records(ctx) {
					if err != nil {
						t.Fatal(err)
					}
					if row.Key[0] == 'G' && bytes.Equal(row.Value, outgoing) {
						if degreeKey != nil {
							t.Fatal("ambiguous outgoing degree fixture")
						}
						degreeKey = bytes.Clone(row.Key)
					}
				}
				if degreeKey == nil {
					t.Fatal("missing outgoing degree fixture")
				}
				if err := rt.GraphStore().Update(func(_ uint64, _ *tarp.Snapshot, writer *tarp.WriteBatch) error {
					writer.Delete(degreeKey)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				revision := rt.GraphStore().CommittedRevision()
				if got, err := s.DeleteVerticesByPrefix(scoped, req); got != nil || !errors.Is(err, graphstore.ErrInvalidRow) ||
					rt.GraphStore().CommittedRevision() != revision || rt.log.Len() != beforeLog {
					t.Fatalf("inconsistent connected preimage: result=%v, error=%v, revision=%d, relay length=%d", got, err, rt.GraphStore().CommittedRevision(), rt.log.Len())
				}
				return
			}
			write := rt.tarp.stage
			rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject exact prefix victims")}
			rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
				if _, ok := writer.(*graphcache.VertexDeleteTransaction[string, *pb.Vertex]); !ok || !slices.Equal(keys.Vertices, []string{victim}) {
					t.Fatalf("prefix Delete writer/scope = %T/%v", writer, keys.Vertices)
				}
				if err := write(ctx, gen, snap, batch, keys, writer); err != nil {
					return err
				}
				return rejected
			}
			resp, err := s.DeleteVerticesByPrefix(scoped, req)
			rt.tarp.stage = write
			if resp != nil || !errors.Is(err, rejected) || connect.CodeOf(err) != connect.CodeUnavailable {
				t.Fatalf("definitely rejected prefix Delete = %v/%v", resp, err)
			}
			check(false)
			if s.LocalSeq(origin) != seq || rt.graph.VertexCount() != 3 || rt.log.Len() != beforeLog ||
				rt.ReceiptStats().Entries != 3 || s.pendingLocalMutation != nil || s.receiptCommitFaulted {
				t.Fatal("definite prefix rejection changed graph, receipt, relay, origin, or fault state")
			}
			if resp, err := s.DeleteVerticesByPrefix(scoped, req); err != nil || resp.GetDeleted() != 1 {
				t.Fatalf("retried prefix Delete = %v/%v", resp, err)
			}
			mutation := latestPrefixMutation(t, rt.log)
			if !slices.Equal(mutation.GetOp().GetDeleteVertices().GetKeys(), []string{victim}) {
				t.Fatalf("prefix relay victims = %v", mutation)
			}
			check(true)
			row, found, err := rows.GetVertex(old.Snapshot, old.Generation, victim)
			if err != nil || !found || !row.Expiration.Equal(expires) {
				t.Fatalf("old reader lost prefix victim %q: %v/%t/%v", victim, row, found, err)
			}
			if err := old.Close(); err != nil {
				t.Fatal(err)
			}
			if resp, err := s.DeleteVerticesByPrefix(scoped, &pb.DeleteVerticesByPrefixRequest{Prefix: prefix + "z"}); err != nil ||
				resp.GetDeleted() != 0 || s.LocalSeq(origin) != seq+1 {
				t.Fatalf("empty prefix selection published an effect: %v/%v", resp, err)
			}
			if err := rt.Close(); err != nil {
				t.Fatal(err)
			}
			if profile.connected {
				rt, s = openCertifiedReceiptGraph(t, cfg)
				if !rt.graph.UsesSettledUnprojectedEdgeHeaders() || rt.graph.EdgeCount() != 1 || rt.graph.ResidentEdgeCount() != 0 {
					t.Fatal("prefix Delete changed retained dangling Edge residency")
				}
			} else {
				rt, s = openTarpReceiptTestRuntimeWithStoragePolicy(t, dir, cfg, false, true)
			}
			check(true)
			if s.LocalSeq(origin) != seq+1 || rt.log.Len() != beforeLog+1 || rt.graph.VertexCount() != 2 || rt.ReceiptStats().Entries != 3 {
				t.Fatal("reopened prefix Delete changed graph, Receipt, relay, or origin")
			}
			if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
				floor, found, err := rows.GetFloor(snap, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: victim})
				if err != nil || found != (profile.ttl > 0) ||
					found && (!floor.Expiration.Equal(mutation.GetTombstoneExpiration().AsTime()) || floor.HLC != hlcFromProto(mutation.GetHlc())) {
					t.Fatalf("prefix D4 after reopen = %v/%t/%v", floor, found, err)
				}
				if profile.connected {
					edge := graphstore.EdgeKey[string]{Tail: victim, Head: beyond}
					source, found, err := rows.GetSource(snap, gen, edge, graphstore.SourceID{})
					if err != nil || !found || source.Weight != 2 {
						t.Fatalf("prefix Delete changed retained dangling Source: %v/%t/%v", source, found, err)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestGraphOnlyPrefixDeleteOfRepairedFiniteEndpoint(t *testing.T) {
	for _, trial := range []struct {
		name    string
		ttl     time.Duration
		corrupt bool
		pending bool
	}{
		{name: "causal", ttl: time.Hour},
		{name: "floor-free"},
		{name: "uncertified degree", ttl: time.Hour, corrupt: true},
		{name: "unqualified dirty scope", ttl: time.Hour, pending: true},
	} {
		t.Run(trial.name, func(t *testing.T) {
			ctx := t.Context()
			runtime, executor := openNamespacedStoredPrefixRuntime(t, t.TempDir())
			executor.WithTombstoneTTL(trial.ttl)
			seed := ownedBarrierTestVertex("p:a", "finite")
			seed.Expiration = timestamppb.New(time.Now().Add(time.Hour))
			edge, id, stamp := repairProtectedAddsConnectingFiniteTestVertex(t, runtime, executor, seed)
			if _, err := executor.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: ownedBarrierTestVertex("p:b", "keep")}); err != nil {
				t.Fatal(err)
			}
			rows, err := graphstorage.Rows()
			if err != nil {
				t.Fatal(err)
			}
			old, err := runtime.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			origin := runtime.NodeID()
			seq, logLen, vertexCount := requireCommittedOriginSequence(t, executor, origin), runtime.log.Len(), runtime.graph.VertexCount()
			public := executor.Public()
			req := &pb.DeleteVerticesByPrefixRequest{Prefix: "p:", Limit: 1}
			if trial.pending {
				// A pending protected Source can change incidence in the admitted
				// interval without introducing a Vertex there. The publisher
				// can select isolated victims in this cut, but has no connected
				// scope proof for the prefix operation.
				peer, cid := hlc.NodeID{0xa3}, graphcache.ContribID{5}
				appendSource := &pb.Mutation{Origin: peer[:], Seq: 1, NamespaceFormat: keyspace.Version, Hlc: newHLC(stamp.WallNs+1, peer),
					Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
						Edge: &pb.Edge{Tail: "data:p:b", Head: edge.Head, Weight: 3}, ContribId: cid[:],
					}}},
				}
				refused := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject protected prefix interval Add")}
				restore := rejectStoredAddStage(t, runtime, []graphcache.EdgeAddOutcome{{Accepted: true, Effective: 3}}, refused)
				err := retainPeerGraphOriginalForTest(t, executor, appendSource)
				restore()
				owner := executor.pendingMutations[peer][1]
				if !errors.Is(err, refused) || owner == nil || !owner.applied {
					t.Fatalf("fixture did not retain the protected Add: %v", err)
				}
				revision := runtime.GraphStore().CommittedRevision()
				if got, err := public.DeleteVerticesByPrefix(ctx, req); got != nil || connect.CodeOf(err) != connect.CodeUnavailable ||
					!errors.Is(err, graphcache.ErrStoredVertexPutPreimage) || runtime.GraphStore().CommittedRevision() != revision ||
					runtime.graph.VertexCount() != vertexCount || executor.pendingLocalMutation != nil || runtime.graph.StorageError() != nil ||
					executor.pendingMutations[peer][1] != owner || requireCommittedOriginSequence(t, executor, origin) != seq {
					t.Fatalf("unqualified prefix changed connected acceptance: %v/%v", got, err)
				}
				if err := executor.ApplyMutation(ctx, appendSource); err != nil {
					t.Fatalf("original interval Add repair: %v", err)
				}
				if got, err := public.DeleteVerticesByPrefix(ctx, req); err != nil || got.GetDeleted() != 1 ||
					!slices.Equal(latestPrefixMutation(t, runtime.log).GetOp().GetDeleteVertices().GetKeys(), []string{edge.Tail}) {
					t.Fatalf("prefix remained unavailable on the proved cut: %v/%v", got, err)
				}
				return
			}
			if trial.corrupt {
				// The finite tail's primary, outgoing Edge and retained Source
				// remain exact. Remove only its derived incidence evidence.
				outgoing := make([]byte, 16)
				outgoing[15] = 1
				var key []byte
				for row, err := range old.Rows().Records(ctx) {
					if err != nil {
						t.Fatal(err)
					}
					if len(row.Key) > 0 && row.Key[0] == 'G' && bytes.Equal(row.Value, outgoing) {
						if key != nil {
							t.Fatal("ambiguous outgoing degree fixture")
						}
						key = bytes.Clone(row.Key)
					}
				}
				if key == nil {
					t.Fatal("missing finite outgoing degree fixture")
				}
				if err := runtime.GraphStore().Update(func(_ uint64, _ *tarp.Snapshot, b *tarp.WriteBatch) error {
					b.Delete(key)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			revision := runtime.GraphStore().CommittedRevision()
			write := runtime.tarp.stage
			refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject exact finite prefix Delete")}
			var writes int
			if !trial.corrupt {
				runtime.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, b graphstore.Writer,
					keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
				) error {
					local, ok := writer.(*localVertexWALWriter)
					if !slices.Equal(keys.Vertices, []string{edge.Tail}) || !ok || local.repairing() || local.requiresSearchAdmission() {
						t.Fatalf("finite prefix writer scope = %T %v", writer, keys.Vertices)
					}
					if _, ok := local.StorageRowWriter.(*graphcache.VertexDeleteTransaction[string, *pb.Vertex]); !ok {
						t.Fatalf("finite prefix Delete did not stage its exact rows: %T", local.StorageRowWriter)
					}
					if err := write(ctx, gen, snap, b, keys, writer); err != nil {
						return err
					}
					writes++
					return refusal
				}
			}
			reply, err := public.DeleteVerticesByPrefix(ctx, req)
			runtime.tarp.stage = write
			if trial.corrupt {
				if reply != nil || !errors.Is(err, graphstore.ErrInvalidRow) || runtime.graph.VertexCount() != vertexCount || executor.pendingLocalMutation != nil ||
					runtime.GraphStore().CommittedRevision() != revision || runtime.log.Len() != logLen {
					t.Fatalf("prefix used an uncertified finite victim: %v/%v", reply, err)
				}
				return
			}
			if reply != nil || !errors.Is(err, refusal) || connect.CodeOf(err) != connect.CodeUnavailable || writes == 0 ||
				executor.pendingLocalMutation != nil || executor.publicationFaultCount != 0 || runtime.graph.VertexCount() != vertexCount {
				t.Fatalf("refused prefix changed the connected cut: %v/%v", reply, err)
			}
			if runtime.GraphStore().CommittedRevision() != revision || runtime.log.Len() != logLen || requireCommittedOriginSequence(t, executor, origin) != seq {
				t.Fatal("refusal partially published prefix rows, relay or Origin")
			}
			var selected *pb.Mutation
			check := func(view *graphstore.ReadView, deleted bool) {
				t.Helper()
				v, found, err := rows.GetVertex(view.Snapshot, view.Generation, edge.Tail)
				if err != nil || found == deleted || found && (v.Value.GetString_() != "finite" || !v.Expiration.Equal(seed.GetExpiration().AsTime())) {
					t.Fatalf("prefix target: %v/%t/%v", v, found, err)
				}
				floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: edge.Tail})
				if err != nil || found != (deleted && trial.ttl > 0) || found &&
					(floor.HLC != hlcFromProto(selected.GetHlc()) || !floor.Expiration.Equal(selected.GetTombstoneExpiration().AsTime())) {
					t.Fatalf("prefix D4: %+v/%t/%v", floor, found, err)
				}
				source, found, err := rows.GetSource(view.Snapshot, view.Generation, edge, id)
				if err != nil || !found || !source.Equal(graphstore.Source{Weight: 3, HLC: stamp}) {
					t.Fatalf("retained protected Source: %+v/%t/%v", source, found, err)
				}
			}
			if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error { check(view, false); return nil }); err != nil {
				t.Fatal(err)
			}
			if reply, err := public.DeleteVerticesByPrefix(ctx, &pb.DeleteVerticesByPrefixRequest{Prefix: "no match"}); err != nil || reply.GetDeleted() != 0 || executor.pendingLocalMutation != nil {
				t.Fatalf("unrelated empty prefix = %v/%v", reply, err)
			}
			if runtime.log.Len() != logLen || requireCommittedOriginSequence(t, executor, origin) != seq {
				t.Fatal("an unrelated prefix published the refused effect")
			}
			if reply, err := public.DeleteVerticesByPrefix(ctx, req); err != nil || reply.GetDeleted() != 1 {
				t.Fatalf("fresh retry of bounded prefix = %v/%v", reply, err)
			}
			selected = latestPrefixMutation(t, runtime.log)
			if !slices.Equal(selected.GetOp().GetDeleteVertices().GetKeys(), []string{edge.Tail}) ||
				requireCommittedOriginSequence(t, executor, origin) != seq+1 || runtime.log.Len() != logLen+1 {
				t.Fatal("retry did not publish the bounded prefix once")
			}
			check(old, false)
			if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error { check(view, true); return nil }); err != nil {
				t.Fatal(err)
			}
			if v, err := public.GetVertex(ctx, &pb.GetVertexRequest{Key: "p:b"}); err != nil || v.GetVertex().GetString_() != "keep" {
				t.Fatalf("prefix cap changed its next candidate: %v/%v", v, err)
			}
			if v, err := public.GetEdge(ctx, &pb.GetEdgeRequest{Tail: "p:a", Head: "head"}); v != nil || connect.CodeOf(err) != connect.CodeNotFound {
				t.Fatalf("prefix Delete exposed a dangling protected Source: %v/%v", v, err)
			}
		})
	}
}

func TestGraphOnlyFinitePrefixDeleteKeepsDisjointDetachedReset(t *testing.T) {
	for _, trial := range []struct {
		name       string
		resetFirst bool
		retention  time.Duration
	}{
		{name: "floor-free/prefix retries first"},
		{name: "floor-free/Reset repairs first", resetFirst: true},
		{name: "causal/prefix retries first", retention: time.Hour},
		{name: "causal/Reset repairs first", resetFirst: true, retention: time.Hour},
	} {
		t.Run(trial.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, dir := t.Context(), t.TempDir()
				rt := openDurableD3SnapshotTestRuntime(t, dir, 2)
				service := rt.Executor()
				service.WithTombstoneTTL(trial.retention)
				public := service.Public()
				deadline := timestamppb.New(time.Now().Add(time.Hour))
				for _, key := range []string{"reset-tail", "prefix-a", "prefix-b"} {
					vertex := &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: key}, Expiration: deadline}
					if _, err := public.PutVertex(ctx, &pb.PutVertexRequest{Vertex: vertex}); err != nil {
						t.Fatal(err)
					}
				}
				resetKey := graphstore.EdgeKey[string]{Tail: "data:reset-tail", Head: "data:reset-head"}
				if _, err := public.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "reset-tail", Head: "reset-head", Weight: 1}}); err != nil {
					t.Fatal(err)
				}
				victimEdge := graphstore.EdgeKey[string]{Tail: "data:prefix-a", Head: "data:kept-head"}
				id := graphcache.ContribID{9}
				if _, err := public.AddEdge(ctx, &pb.AddEdgeRequest{
					Edge: &pb.Edge{Tail: "prefix-a", Head: "kept-head", Weight: 3, Expiration: deadline}, ContribId: id[:],
				}); err != nil {
					t.Fatal(err)
				}
				for _, slot := range rt.graph.SnapshotVertices() {
					if slot.Key == victimEdge.Tail || slot.Key == resetKey.Tail {
						t.Fatalf("fixture requires omitted finite endpoints: %+v", slot)
					}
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
				origin := hlc.NodeID{3}
				reset := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: origin[:], Seq: 1, Hlc: newHLC(rt.clock.Now().WallNs+1, origin),
					Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_ReplicatedPutEdges{ReplicatedPutEdges: &pb.ReplicatedPutEdges{
						Entries: []*pb.ReplicatedPutEdge{{Outcome: &pb.ReplicatedPutEdge_CausalBarrier{
							CausalBarrier: &pb.EdgeCausalBarrier{Tail: resetKey.Tail, Head: resetKey.Head},
						}}},
					}}},
				}
				refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("hold original WAL")}
				refuse := func(operation func() error) error {
					t.Helper()
					stage := rt.tarp.stage
					defer func() { rt.tarp.stage = stage }()
					rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, w graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
						if err := stage(ctx, gen, snap, w, keys, writer); err != nil {
							return err
						}
						return refusal
					}
					return operation()
				}
				if err := refuse(func() error { return retainPeerGraphOriginalForTest(t, service, reset) }); !errors.Is(err, refusal) {
					t.Fatalf("protected Reset refusal = %v", err)
				}
				pending := service.provedPeerGraphOwner(origin)
				if pending == nil || len(pending.walOp.(*graphPutEffectEnvelope).ownedReset) != 1 || requireCommittedOriginSequence(t, service, origin) != 0 {
					t.Fatal("Reset did not retain its detached original owner")
				}
				resetRecord := pendingEdgeRelayRecord(t, service, origin)
				local := service.LocalSeq(rt.NodeID())
				tip, _ := rt.log.LastSeq()
				count := rt.graph.VertexCount()
				if _, err := public.DeleteVerticesByPrefix(ctx, &pb.DeleteVerticesByPrefixRequest{Prefix: "reset-tail", Limit: 1}); connect.CodeOf(err) != connect.CodeUnavailable || service.pendingLocalMutation != nil || service.LocalSeq(rt.NodeID()) != local {
					t.Fatalf("overlapping finite prefix escaped its Reset owner: %v", err)
				}
				request := &pb.DeleteVerticesByPrefixRequest{Prefix: "prefix-", Limit: 1}
				var reply *pb.DeleteVerticesByPrefixResponse
				if err := refuse(func() error {
					var err error
					reply, err = public.DeleteVerticesByPrefix(ctx, request)
					return err
				}); reply != nil || !errors.Is(err, refusal) {
					t.Fatalf("disjoint prefix refusal = %v/%v", reply, err)
				}
				if last, _ := rt.log.LastSeq(); last != tip || rt.GraphStore().CommittedRevision() != old.Revision ||
					service.LocalSeq(rt.NodeID()) != local || requireCommittedOriginSequence(t, service, origin) != 0 ||
					service.pendingLocalMutation != nil || service.provedPeerGraphOwner(origin) != pending ||
					service.publicationFaultCount != 1 || rt.graph.VertexCount() != count || rt.graph.StorageError() != nil {
					t.Fatal("refused prefix changed the selected cut or acquired an applied owner")
				}
				if err := rt.graph.VisitVertices(ctx, []string{victimEdge.Tail}, func(_ string, vertex *pb.Vertex, present bool) {
					if !present || vertex.GetString_() != "prefix-a" || !vertex.GetExpiration().AsTime().Equal(deadline.AsTime()) {
						t.Fatalf("refusal changed the applied victim: %v/%t", vertex, present)
					}
				}); err != nil {
					t.Fatal(err)
				}
				repairReset := func() {
					t.Helper()
					if err := service.ApplyMutation(ctx, reset); err != nil || requireCommittedOriginSequence(t, service, origin) != 1 {
						t.Fatalf("repair original Reset = %v", err)
					}
				}
				var retryRecord []byte
				var retryFloor graphstore.Floor
				retryDelete := func() {
					t.Helper()
					retryDeadline := time.Now().Add(trial.retention)
					if reply, err := public.DeleteVerticesByPrefix(ctx, request); err != nil || reply.GetDeleted() != 1 ||
						service.pendingLocalMutation != nil || service.LocalSeq(rt.NodeID()) != local+1 {
						t.Fatalf("fresh prefix retry = %v/%v", reply, err)
					}
					last, _ := rt.log.LastSeq()
					if err := rt.log.VisitRetained(func(entry mutationlog.Entry) error {
						if entry.Seq != last {
							return nil
						}
						effect, ok := entry.Op.(*graphDeleteEffectEnvelope)
						if !ok || !slices.Equal(effect.GraphMutation().GetOp().GetDeleteVertices().GetKeys(), []string{victimEdge.Tail}) ||
							!slices.Equal(effect.AcceptedIndexes, []uint32{0}) {
							t.Fatalf("prefix retry did not select exactly its first victim: %v", entry.Op)
						}
						m := effect.GraphMutation()
						if trial.retention != 0 {
							retryFloor = graphstore.Floor{HLC: hlcFromProto(m.GetHlc()), Expiration: m.GetTombstoneExpiration().AsTime()}
							if !retryFloor.Expiration.Equal(retryDeadline) {
								t.Fatalf("prefix retry did not keep its accepted D4 deadline: %+v", retryFloor)
							}
						}
						var err error
						retryRecord, err = encodeRelayRecord(entry.Op, 0)
						return err
					}); err != nil || len(retryRecord) == 0 {
						t.Fatalf("prefix retry relay = %v", err)
					}
				}
				resetSeq, retrySeq := tip+2, tip+1
				if trial.resetFirst {
					repairReset()
					if service.pendingLocalMutation != nil || service.LocalSeq(rt.NodeID()) != local {
						t.Fatal("repairing Reset changed the refused prefix")
					}
					retryDelete()
					resetSeq, retrySeq = retrySeq, resetSeq
				} else {
					retryDelete()
					if service.provedPeerGraphOwner(origin) != pending || requireCommittedOriginSequence(t, service, origin) != 0 {
						t.Fatal("prefix retry acknowledged the unrelated Reset")
					}
					repairReset()
				}
				if last, _ := rt.log.LastSeq(); last != tip+2 || service.publicationFaultCount != 0 {
					t.Fatal("prefix retry and Reset did not each release once")
				}
				oldVertex, found, err := rows.GetVertex(old.Snapshot, old.Generation, victimEdge.Tail)
				if err != nil || !found || oldVertex.Value.GetString_() != "prefix-a" || !oldVertex.Expiration.Equal(deadline.AsTime()) {
					t.Fatalf("old pinned victim = %+v/%t/%v", oldVertex, found, err)
				}
				oldSource, found, err := rows.GetSource(old.Snapshot, old.Generation, victimEdge, graphstore.SourceID{ContribID: id})
				if err != nil || !found || oldSource.Weight != 3 {
					t.Fatalf("old pinned Source = %+v/%t/%v", oldSource, found, err)
				}
				if err := old.Close(); err != nil {
					t.Fatal(err)
				}
				if err := rt.Close(); err != nil {
					t.Fatal(err)
				}
				reopened := openDurableD3SnapshotTestRuntime(t, dir, 2)
				if err := reopened.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
					assertSelectedEdgeRelayRecord(t, view.Snapshot, view.Generation, resetSeq, resetRecord)
					assertSelectedEdgeRelayRecord(t, view.Snapshot, view.Generation, retrySeq, retryRecord)
					if _, found, err := rows.GetVertex(view.Snapshot, view.Generation, victimEdge.Tail); err != nil || found {
						t.Fatalf("prefix victim selected after Delete = %t/%v", found, err)
					}
					floorKey := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: victimEdge.Tail}
					floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, floorKey)
					if err != nil || found != (trial.retention != 0) || floor.HLC != retryFloor.HLC || !floor.Expiration.Equal(retryFloor.Expiration) {
						t.Fatalf("selected prefix D4 = %+v/%t/%v, want %+v", floor, found, err, retryFloor)
					}
					if _, found, err := rows.GetEdge(view.Snapshot, view.Generation, resetKey); err != nil || found {
						t.Fatalf("terminal Reset header selected = %t/%v", found, err)
					}
					if next, found, err := rows.GetVertex(view.Snapshot, view.Generation, "data:prefix-b"); err != nil ||
						!found || next.Value.GetString_() != "prefix-b" || !next.Expiration.Equal(deadline.AsTime()) {
						t.Fatalf("prefix retry consumed the next candidate: %+v/%t/%v", next, found, err)
					}
					got, found, err := rows.GetSource(view.Snapshot, view.Generation, victimEdge, graphstore.SourceID{ContribID: id})
					if err != nil || !found || !got.Equal(oldSource) {
						t.Fatalf("unchanged dangling Source = %+v/%t/%v", got, found, err)
					}
					return view.Rows().VerifyGraphMetadata(ctx)
				}); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

func TestStoredPrefixReadWorkBoundsExpiredRowsAndRetries(t *testing.T) {
	ctx := t.Context()
	runtime, executor := openStoredPrefixRuntime(t, t.TempDir())
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.GraphStore().UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		expired := time.Now().Add(-time.Minute)
		for _, row := range []graphstore.VertexEntry[string, *pb.Vertex]{
			{Key: "limit:expired", Vertex: graphstore.Vertex[*pb.Vertex]{
				Expiration: expired, Value: &pb.Vertex{Key: "limit:expired", Expiration: timestamppb.New(expired)},
			}},
			{Key: "limit:live", Vertex: graphstore.Vertex[*pb.Vertex]{Value: &pb.Vertex{Key: "limit:live"}}},
		} {
			if err := rows.PutVertex(w, gen, row.Key, row.Vertex); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	t.Run("ElapsedRowsStillSpendWork", func(t *testing.T) {
		// Consume the range seek. The expired row has no visible result,
		// but its first physical visit must still refuse under this limit.
		executor.WithGraphReadWorkLimit(1)
		const prefix = "limit:expired"
		if got, err := executor.CountVerticesByPrefix(ctx, &pb.CountVerticesByPrefixRequest{Prefix: prefix}); got != nil || connect.CodeOf(err) != connect.CodeResourceExhausted {
			t.Fatalf("elapsed Count returned %v, %v", got, err)
		}
		if got, err := executor.ScanVertexKeys(ctx, &pb.ScanVertexKeysRequest{Prefix: prefix}); got != nil || connect.CodeOf(err) != connect.CodeResourceExhausted {
			t.Fatalf("elapsed keys-only Scan returned %v, %v", got, err)
		}
		if got, err := executor.ScanVertices(ctx, &pb.ScanVerticesRequest{Prefix: prefix}); got != nil || connect.CodeOf(err) != connect.CodeResourceExhausted {
			t.Fatalf("elapsed full Scan returned %v, %v", got, err)
		}
		if pins := runtime.GraphStore().StorageObservation().GraphReadViews; pins != 0 {
			t.Fatalf("refused read left %d pins", pins)
		}
		executor.WithGraphReadWorkLimit(16)
		got, err := executor.CountVerticesByPrefix(ctx, &pb.CountVerticesByPrefixRequest{Prefix: "limit:"})
		if err != nil || got.GetCount() != 1 {
			t.Fatalf("Count with sufficient work = %v, %v", got, err)
		}
	})

	t.Run("PublicationRetryDoesNotRefundVisitedWork", func(t *testing.T) {
		// The control establishes that the configured amount is enough for
		// the whole selected read when it needs only one attempt.
		executor.WithGraphReadWorkLimit(2)
		request := &pb.CountVerticesByPrefixRequest{Prefix: "limit:live"}
		control, err := executor.CountVerticesByPrefix(ctx, request)
		if err != nil || control.GetCount() != 1 {
			t.Fatalf("single-attempt Count = %v, %v", control, err)
		}
		calls := 0
		underPublication := requestbudget.WithResponseMaterialization(ctx, func(uint64) error {
			calls++
			if calls == 1 {
				completeTestPublicationInterval(t, executor)
			}
			return nil
		})
		got, err := executor.CountVerticesByPrefix(underPublication, request)
		if got != nil || connect.CodeOf(err) != connect.CodeResourceExhausted || calls != 1 {
			t.Fatalf("retried Count = %v, %v, %d visits", got, err, calls)
		}
	})
}
