package dataruntime

import (
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/lantern/server/replication"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type initialSnapshotTestStream struct {
	frames []*pb.SnapshotResponse
	next   int
}

func (s *initialSnapshotTestStream) Receive() bool {
	if s.next == len(s.frames) {
		return false
	}
	s.next++
	return true
}

func (s *initialSnapshotTestStream) Msg() *pb.SnapshotResponse { return s.frames[s.next-1] }
func (s *initialSnapshotTestStream) Err() error                { return nil }

type initialSnapshotTargetProbe struct {
	*Executor
	installed bool
}

func (p *initialSnapshotTargetProbe) InstallInitialGraphSnapshot(ctx context.Context, source *replication.InitialGraphSnapshotSource) (bool, error, error) {
	installed, searchErr, err := p.Executor.InstallInitialGraphSnapshot(ctx, source)
	p.installed = installed
	return installed, searchErr, err
}

func TestTarpInitialGraphSnapshotPublishesColdCutAndReopens(t *testing.T) {
	ctx := t.Context()
	const tail, head = "a", "z"
	const expired = "expired"
	sourceDir, targetDir := filepath.Join(t.TempDir(), "source"), filepath.Join(t.TempDir(), "target")
	sourceID, targetID := hlc.NodeID{1}, hlc.NodeID{2}
	source, writer := openTarpTestRuntime(t, sourceDir, 8)
	openTarget := func() (*ServingRuntime, *Executor) {
		return openTarpTestGraph(t, targetDir, 8, targetID, graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0))
	}
	target, receiver := openTarget()
	if _, err := writer.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: tail, Value: &pb.Vertex_String_{String_: "exact"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: tail, Head: head, Weight: 1}}); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.AddEdges(ctx, &pb.AddEdgesRequest{Edges: []*pb.Edge{{Tail: tail, Head: head, Weight: 2.5}, {Tail: tail, Head: head, Weight: 4.25}}}); err != nil {
		t.Fatal(err)
	}
	put, err := writer.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
		Key: expired, Expiration: timestamppb.New(time.Now().Add(-time.Hour)),
	}})
	if err != nil || put.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_EXPIRED {
		t.Fatalf("source expired Vertex = %v, %v", put, err)
	}
	sink := new(snapshotFrameSink)
	if err := source.Replication().Snapshot(ctx, &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}, sink); err != nil {
		t.Fatal(err)
	}
	old, err := target.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	probe := &initialSnapshotTargetProbe{Executor: receiver}
	scratch, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	spool := replication.GraphSnapshotSpoolConfig{Directory: scratch, MaxDiskBytes: 8 << 20, MaxFrameBytes: 1 << 20}
	installer := replication.NewStoredGraphOnlySnapshotInstaller(receiver, target.graph, probe, spool)
	result, err := installer.Install(ctx, &initialSnapshotTestStream{frames: sink.frames})
	if err != nil || !probe.installed || result.Graph.Vertices != 2 || result.Graph.Edges != 1 ||
		result.Graph.VertexCausalBarriers != 1 || result.Graph.EdgeCausalBarriers != 1 {
		t.Fatalf("initial Snapshot = %+v, direct=%t, err=%v", result, probe.installed, err)
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	if _, found, err := rows.GetVertex(old.Snapshot, old.Generation, tail); err != nil || found {
		t.Fatalf("old pinned generation = found %t, err %v", found, err)
	}
	floor := graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: expired}
	if _, found, err := rows.GetFloor(old.Snapshot, old.Generation, floor); err != nil || found {
		t.Fatalf("old pinned Vertex barrier = found %t, err %v", found, err)
	}
	sourcePin, err := source.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	wantFloor, found, floorErr := rows.GetFloor(sourcePin.Snapshot, sourcePin.Generation, floor)
	if err := errors.Join(floorErr, sourcePin.Close()); err != nil || !found {
		t.Fatalf("source Vertex barrier = %+v, found %t, err %v", wantFloor, found, err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		v, err := receiver.GetVertex(ctx, &pb.GetVertexRequest{Key: tail})
		if err != nil || v.GetVertex().GetString_() != "exact" {
			t.Fatalf("receiver Vertex = %v, %v", v, err)
		}
		edge, err := receiver.GetEdge(ctx, &pb.GetEdgeRequest{Tail: tail, Head: head})
		if err != nil || edge.GetEdge().GetWeight() != 7.75 || receiver.LocalSeq(sourceID) != 4 {
			t.Fatalf("receiver Edge = %v, %v, origin = %d", edge, err, receiver.LocalSeq(sourceID))
		}
		view, err := target.GraphStore().Read()
		if err != nil {
			t.Fatal(err)
		}
		got, found, floorErr := rows.GetFloor(view.Snapshot, view.Generation, floor)
		if err := errors.Join(floorErr, view.Close()); err != nil || !found || got != wantFloor {
			t.Fatalf("receiver Vertex barrier = %+v, found %t, err %v; want %+v", got, found, err, wantFloor)
		}
	}
	check()
	if err := target.Close(); err != nil {
		t.Fatal(err)
	}
	target, receiver = openTarget()
	check()
	// The same image on a nonempty cut uses the ordinary causal merge.
	probe = &initialSnapshotTargetProbe{Executor: receiver}
	installer = replication.NewStoredGraphOnlySnapshotInstaller(receiver, target.graph, probe, spool)
	if _, err := installer.Install(ctx, &initialSnapshotTestStream{frames: sink.frames}); err != nil || probe.installed {
		t.Fatalf("nonempty Snapshot = direct %t, err %v", probe.installed, err)
	}
	check()
}

func TestTarpInitialGraphSnapshotRetriesAfterRejectedSelection(t *testing.T) {
	ctx := t.Context()
	local, remote := hlc.NodeID{1}, hlc.NodeID{2}
	runtime, receiver := openTarpTestGraph(t, filepath.Join(t.TempDir(), "graph"), 8, local, graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0))
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	revoked := errors.New("test: rejected Snapshot selection")
	install := func(reject bool) error {
		t.Helper()
		initial := &initialTarpGraphSnapshot{rows: rows}
		checks := 0
		finish, err := receiver.beginSnapshotInstallChecked(ctx, func() error {
			checks++
			if reject && checks == 5 {
				return revoked
			}
			return nil
		}, initial)
		if err != nil {
			return err
		}
		defer initial.target.Abort()
		defer func() { _ = finish(false) }()
		stamp := hlc.Timestamp{WallNs: 1000, NodeID: remote}
		const key = "hidden"
		vertex := graphcache.SnapshotVertex[string, *pb.Vertex]{Key: key, Value: &pb.Vertex{Key: key}, HLC: stamp}
		if err := initial.stage.Vertex(vertex); err != nil {
			return err
		}
		if err := initial.stage.Finish(); err != nil {
			return err
		}
		initial.graph = runtime.graph.NewStorageSnapshotCandidate()
		if err := initial.graph.RestoreStagedStorage(ctx, rows, initial.target, initial.at); err != nil {
			return err
		}
		if err := receiver.ApplySnapshotWatermarks(map[string]uint64{hex.EncodeToString(remote[:]): 3}, stamp); err != nil {
			return err
		}
		return finish(true)
	}
	if err := install(true); !errors.Is(err, revoked) {
		t.Fatalf("install = %v, want rejected final selector", err)
	}
	if receiver.LocalSeq(remote) != 0 || !receiver.SnapshotRepairRequired() {
		t.Fatal("rejected selector exposed staged authority")
	}
	if _, found := runtime.graph.GetVertex("hidden"); found {
		t.Fatal("rejected selector exposed the staged graph")
	}
	if err := install(false); err != nil || receiver.LocalSeq(remote) != 3 || receiver.SnapshotRepairRequired() {
		t.Fatalf("retry = %v, origin = %d, fault = %t", err, receiver.LocalSeq(remote), receiver.SnapshotRepairRequired())
	}
}
