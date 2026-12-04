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

func TestGraphOnlyPeerVertexPutSettlesExactConnectedDescriptors(t *testing.T) {
	ctx := t.Context()
	rt := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 1)
	service := rt.Executor()
	api := service.Public()
	const anchor, normal, repaired, stale = "anchor", "normal", "repaired", "stale"
	targets := []string{normal, repaired, stale}
	value := func(key, text string) *pb.Vertex {
		return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: text}}
	}
	if _, err := api.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
		value(anchor, anchor), value(normal, "old normal"), value(repaired, "old repaired"), value(stale, "old stale"),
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
	original := mutation(2, stamp, value(keyspace.DataPrefix+repaired, "new repaired"))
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
	if !errors.Is(err, refusal) || connect.CodeOf(err) != connect.CodeUnavailable ||
		service.publicationFaultCount != 1 || len(rt.graph.SnapshotVertices()) != 1 {
		t.Fatalf("definite WAL refusal did not retain the exact applied owner: %v", err)
	}
	if err := service.ApplyMutation(ctx, original); err != nil {
		t.Fatal(err)
	}
	rt.tarp.stage = writer
	if fresh != 1 || repairing != 1 {
		t.Fatalf("peer Put prepared %d fresh stages and %d repairs, want one of each", fresh, repairing)
	}
	if got := len(rt.graph.SnapshotVertices()); got != 0 || rt.graph.VertexCount() != 4 || rt.graph.EdgeCount() != 3 {
		t.Fatalf("repaired peer Put left %d resident descriptors or changed Graph counts", got)
	}
	if seq, err := service.CommittedOriginSequence(ctx, peer); err != nil || seq != 2 {
		t.Fatalf("repaired Origin = %d/%v", seq, err)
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
	for key, want := range map[string]string{normal: "new normal", repaired: "new repaired", stale: "newer local"} {
		got, err := api.GetVertex(ctx, &pb.GetVertexRequest{Key: key})
		if err != nil || got.GetVertex().GetString_() != want {
			t.Fatalf("selected Vertex %q = %v/%v, want %q", key, got, err, want)
		}
	}
	for key, want := range map[string]string{normal: "old normal", repaired: "old repaired", stale: "newer local"} {
		row, found, err := rows.GetVertex(old.Snapshot, old.Generation, keyspace.DataPrefix+key)
		if err != nil || !found || row.Value.GetString_() != want {
			t.Fatalf("prior pin Vertex %q = %v/%t/%v, want %q", key, row, found, err, want)
		}
	}
}
