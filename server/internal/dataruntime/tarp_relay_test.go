package dataruntime

import (
	"context"
	"errors"
	"testing"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/prototime"
	"github.com/anaregdesign/tarp"
)

func TestTarpRelayManifestAdmitsIndexedWidth(t *testing.T) {
	ctx := t.Context()
	rt, s := openTarpTestRuntime(t, t.TempDir(), 16)
	if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "selected"}}); err != nil {
		t.Fatal(err)
	}
	prior, err := rt.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = prior.Close() })
	pinned := s.publishedOriginsOn(prior)
	want, err := pinned.manifest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	good := want.encode(rt.tarp.namespace)
	write := func(raw []byte) {
		t.Helper()
		if err := rt.GraphStore().UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, b graphstore.Writer) error {
			b.Put(tarpServiceKey(gen, tarpRelayManifest), raw)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	cacheReads := func() uint64 {
		cache := rt.GraphStore().StorageObservation().Engine.ValueCache
		return cache.Hits + cache.Misses
	}
	for _, malformed := range [][]byte{good[:len(good)-1], make([]byte, 1<<20)} {
		write(malformed)
		target, err := rt.GraphStore().BeginGeneration()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(target.Abort)
		view, err := rt.GraphStore().Read()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = view.Close() })
		start := cacheReads()
		if _, err := rt.tarp.readCut(view.Snapshot, view.Generation); !errors.Is(err, errInvalidTarpRelayManifestWidth) {
			t.Errorf("malformed %d-byte relay manifest: %v", len(malformed), err)
		}
		if _, err := s.publishedOriginsOn(view).manifest(ctx); connect.CodeOf(err) != connect.CodeDataLoss {
			t.Errorf("malformed %d-byte Origin cut: %v", len(malformed), err)
		}
		if got := cacheReads() - start; got != 0 {
			t.Errorf("relay and Origin borrowers performed %d value reads for a %d-byte manifest", got, len(malformed))
		}
		start = cacheReads()
		if _, err := rt.tarp.inspectSnapshotGraph(ctx, target, false, nil, nil); !errors.Is(err, errInvalidTarpRelayManifestWidth) {
			t.Errorf("Snapshot inspection of malformed %d-byte manifest: %v", len(malformed), err)
		}
		if got := cacheReads() - start; got != 1 { // ReadView reads the GraphStore manifest, not the relay manifest.
			t.Errorf("Snapshot inspection performed %d value reads for a %d-byte relay manifest", got, len(malformed))
		}
		target.Abort()
		if err := view.Close(); err != nil {
			t.Fatal(err)
		}
	}
	badBinding := append([]byte(nil), good...)
	badBinding[5] ^= 1
	write(badBinding)
	if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		start := cacheReads()
		if _, err := s.publishedOriginsOn(view).manifest(ctx); connect.CodeOf(err) != connect.CodeDataLoss ||
			cacheReads()-start != 1 {
			t.Fatalf("width-correct manifest skipped binding verification: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	write(good)
	if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		if got, err := s.publishedOriginsOn(view).manifest(ctx); err != nil || got != want {
			t.Fatalf("corrected relay cut = %+v/%v", got, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := pinned.manifest(ctx); err != nil || got != want {
		t.Fatalf("prior relay pin changed: %+v/%v", got, err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := pinned.manifest(canceled); connect.CodeOf(err) != connect.CodeCanceled {
		t.Fatalf("canceled pinned manifest read: %v", err)
	}
}

func TestGraphOnlyPeerVertexPutSettlesExactConnectedDescriptors(t *testing.T) {
	ctx := t.Context()
	rt := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 1)
	service := rt.Executor()
	api := service.Public()
	const anchor, normal, retried, stale = "anchor", "normal", "retried", "stale"
	targets := []string{normal, retried, stale}
	value := func(key, text string) *pb.Vertex {
		return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: text}}
	}
	if _, err := api.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
		value(anchor, anchor), value(normal, "old normal"), value(retried, "old retried"), value(stale, "old stale"),
	}}); err != nil {
		t.Fatal(err)
	}
	for i, target := range targets {
		id := graphcache.ContribID{byte(i + 1)}
		if _, err := api.AddEdge(ctx, &pb.AddEdgeRequest{
			Edge: &pb.Edge{Tail: anchor, Head: target, Weight: float32(i + 1)}, ContribId: id[:],
		}); err != nil {
			t.Fatal(err)
		}
	}
	stamp := rt.clock.Now()
	if _, err := api.PutVertex(ctx, &pb.PutVertexRequest{Vertex: value(stale, "newer local")}); err != nil {
		t.Fatal(err)
	}
	if !rt.graph.UsesSettledUnprojectedEdgeHeaders() || len(rt.graph.SnapshotVertices()) != 0 {
		t.Fatal("test requires the certified disk-only permanent descriptors")
	}
	old, err := rt.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	peer := hlc.NodeID{2}
	oldStamp := stamp
	oldStamp.NodeID = peer
	mutation := func(seq uint64, stamp hlc.Timestamp, vertices ...*pb.Vertex) *pb.Mutation {
		put := &pb.ReplicatedPutVertices{Entries: make([]*pb.ReplicatedPutVertex, 0, len(vertices))}
		for _, vertex := range vertices {
			put.Entries = append(put.Entries, &pb.ReplicatedPutVertex{Outcome: &pb.ReplicatedPutVertex_Live{Live: vertex}})
		}
		return &pb.Mutation{
			Origin: peer[:], Seq: seq, Hlc: prototime.EncodeHLC(stamp), NamespaceFormat: keyspace.Version,
			Op: &pb.MutationOp{Op: &pb.MutationOp_ReplicatedPutVertices{ReplicatedPutVertices: put}},
		}
	}
	if err := service.ApplyMutation(ctx, mutation(1, oldStamp,
		value(keyspace.DataPrefix+normal, "new normal"), value(keyspace.DataPrefix+stale, "stale peer"),
	)); err != nil {
		t.Fatal(err)
	}
	if got := len(rt.graph.SnapshotVertices()); got != 0 || rt.graph.StorageError() != nil {
		t.Fatalf("selected peer Put left %d permanent descriptors resident or faulted: %v", got, rt.graph.StorageError())
	}
	stamp = rt.clock.Now()
	stamp.NodeID = peer
	original := mutation(2, stamp, value(keyspace.DataPrefix+retried, "new retried"))
	revision, relayLength := rt.GraphStore().CommittedRevision(), rt.log.Len()
	writer := rt.tarp.stage
	fresh, repairing := 0, 0
	refuse := true
	refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse exact peer Put WAL")}
	rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
		keys graphcache.StorageKeys[string], staged graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		if err := writer(ctx, gen, snap, batch, keys, staged); err != nil {
			return err
		}
		switch staged.(type) {
		case *graphcache.VertexPutTransaction[string, *pb.Vertex]:
			fresh++
			if refuse {
				return refusal
			}
		case *storedVertexWALWrite:
			repairing++
		}
		return nil
	}
	err = service.ApplyMutation(ctx, original)
	refuse = false
	pending := service.pendingMutations[peer][2]
	if !errors.Is(err, refusal) || connect.CodeOf(err) != connect.CodeUnavailable ||
		service.publicationFaultCount != 0 || len(rt.graph.SnapshotVertices()) != 0 ||
		pending == nil || pending.applied || pending.faulted || pending.walOp != nil ||
		rt.GraphStore().CommittedRevision() != revision || rt.log.Len() != relayLength ||
		requireCommittedOriginSequence(t, service, peer) != 1 {
		t.Fatalf("definite WAL refusal changed the connected cut: %v", err)
	}
	if got, err := api.GetVertex(ctx, &pb.GetVertexRequest{Key: retried}); err != nil || got.GetVertex().GetString_() != "old retried" {
		t.Fatalf("definite refusal changed the readable Vertex: %v/%v", got, err)
	}
	if err := service.ApplyMutation(ctx, original); err != nil {
		t.Fatal(err)
	}
	rt.tarp.stage = writer
	if fresh != 2 || repairing != 0 || rt.GraphStore().CommittedRevision() != revision+1 || rt.log.Len() != relayLength+1 {
		t.Fatalf("peer Put prepared %d fresh stages and %d repairs without exactly one publication", fresh, repairing)
	}
	if got := len(rt.graph.SnapshotVertices()); got != 0 || rt.graph.VertexCount() != 4 || rt.graph.EdgeCount() != 3 {
		t.Fatalf("retried peer Put left %d resident descriptors or changed Graph counts", got)
	}
	if seq, err := service.CommittedOriginSequence(ctx, peer); err != nil || seq != 2 {
		t.Fatalf("retried Origin = %d/%v", seq, err)
	}
	for i, target := range targets {
		edge := graphstore.EdgeKey[string]{Tail: keyspace.DataPrefix + anchor, Head: keyspace.DataPrefix + target}
		id := graphstore.SourceID{ContribID: graphcache.ContribID{byte(i + 1)}}
		before, found, err := rows.GetSource(old.Snapshot, old.Generation, edge, id)
		if err != nil || !found {
			t.Fatalf("prior pin Source %v = %v/%t/%v", edge, before, found, err)
		}
		if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			after, found, err := rows.GetSource(view.Snapshot, view.Generation, edge, id)
			if err != nil || !found || !after.Equal(before) {
				t.Fatalf("selected peer Put changed Source %v = %v/%t/%v", edge, after, found, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	for key, want := range map[string]string{normal: "new normal", retried: "new retried", stale: "newer local"} {
		got, err := api.GetVertex(ctx, &pb.GetVertexRequest{Key: key})
		if err != nil || got.GetVertex().GetString_() != want {
			t.Fatalf("selected Vertex %q = %v/%v, want %q", key, got, err, want)
		}
	}
	for key, want := range map[string]string{normal: "old normal", retried: "old retried", stale: "newer local"} {
		row, found, err := rows.GetVertex(old.Snapshot, old.Generation, keyspace.DataPrefix+key)
		if err != nil || !found || row.Value.GetString_() != want {
			t.Fatalf("prior pin Vertex %q = %v/%t/%v, want %q", key, row, found, err, want)
		}
	}
}

func TestTarpRelayPromotesPreparedSourcesAfterDefiniteInputLimit(t *testing.T) {
	ctx := t.Context()
	runtime, service := openNamespacedStoredPrefixRuntime(t, t.TempDir())
	public := service.Public()
	key := graphstore.EdgeKey[string]{Tail: keyspace.DataPrefix + "tail", Head: keyspace.DataPrefix + "head"}
	if _, err := public.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "tail", Head: "head", Weight: 2}}); err != nil {
		t.Fatal(err)
	}
	const older = 130
	masked := &pb.AddEdgesRequest{}
	for i := 1; i <= older; i++ {
		id := graphcache.ContribID{0x48, byte(i)}
		masked.Edges = append(masked.Edges, &pb.Edge{Tail: "tail", Head: "head", Weight: 1})
		masked.ContribIds = append(masked.ContribIds, id[:])
	}
	if _, err := public.AddEdges(ctx, masked); err != nil {
		t.Fatal(err)
	}
	peer := hlc.NodeID{0x46}
	stamp := runtime.clock.Now()
	stamp.NodeID = peer
	survivor := graphcache.ContribID{0x47}
	if _, err := public.AddEdge(ctx, &pb.AddEdgeRequest{
		Edge: &pb.Edge{Tail: "tail", Head: "head", Weight: 3}, ContribId: survivor[:],
	}); err != nil {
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
	if later, found, err := rows.GetSelectedSource(ctx, old, key, graphstore.SourceID{ContribID: survivor}); err != nil || !found || !stamp.Less(later.HLC) {
		t.Fatalf("fixture has no selected suffix after the cutoff: %+v/%t/%v", later, found, err)
	}
	before, _ := runtime.log.LastSeq()
	mutation := &pb.Mutation{
		Origin: peer[:], Seq: 1, Hlc: prototime.EncodeHLC(stamp), NamespaceFormat: keyspace.Version,
		Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_PutEdge{PutEdge: &pb.PutEdgeRequest{
			Edge: &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: 4},
		}}},
	}
	limit := sourceRetirementInputLimitForTest()
	stage := runtime.tarp.stage
	defer func() { runtime.tarp.stage = stage }()
	var stages int
	runtime.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
		keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		stages++
		if _, ok := writer.(*graphcache.EdgeResetTransaction[string, *pb.Vertex]); !ok {
			t.Fatalf("late Reset bypassed its scoped transaction: %T", writer)
		}
		if err := stage(ctx, gen, snap, batch, keys, writer); err != nil {
			return err
		}
		if stages == 1 {
			return limit
		}
		if reset, found, err := rows.GetSource(snap, gen, key, graphstore.SourceID{}); err != nil || !found || reset.Weight != 2 {
			t.Fatalf("provisional survivors changed the selected Reset: %+v/%t/%v", reset, found, err)
		}
		return nil
	}
	if err := service.ApplyMutation(ctx, mutation); err != nil || stages != 2 {
		t.Fatalf("promoted Reset = %v, graph writes prepared %d times", err, stages)
	}
	runtime.tarp.stage = stage
	for range 2 {
		if err := service.ApplyMutation(ctx, mutation); err != nil {
			t.Fatal(err)
		}
	}
	if after, _ := runtime.log.LastSeq(); after != before+1 || requireCommittedOriginSequence(t, service, peer) != 1 {
		t.Fatalf("promoted publication advanced relay to %d from %d", after, before)
	}
	if graph, err := public.GetEdge(ctx, &pb.GetEdgeRequest{Tail: "tail", Head: "head"}); err != nil || graph.GetEdge().GetWeight() != 7 {
		t.Fatalf("promoted Reset lost the selected survivor: %v/%v", graph, err)
	}
	if reset, found, err := rows.GetSelectedSource(ctx, old, key, graphstore.SourceID{}); err != nil || !found || reset.Weight != 2 {
		t.Fatalf("old pin lost original Reset: %+v/%t/%v", reset, found, err)
	}
	if got := runtime.GraphStore().StorageObservation().GraphSourceRetirementPendingPairs; got != older+2 {
		t.Fatalf("promoted scope left %d inactive pairs, want %d", got, older+2)
	}
}
