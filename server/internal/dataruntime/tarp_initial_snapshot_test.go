package dataruntime

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/search"
	storagescratch "github.com/anaregdesign/lantern/core/storage/scratch"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/snapshotgraph"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/prototime"
	"github.com/anaregdesign/lantern/server/internal/query"
	"github.com/anaregdesign/lantern/server/replication"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/proto"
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
	declineInitial bool
	installed      bool
	searchIndexErr error
}

func (p *initialSnapshotTargetProbe) InstallInitialGraphSnapshot(ctx context.Context, source *replication.InitialGraphSnapshotSource) (bool, error, error) {
	if p.declineInitial {
		return false, nil, nil
	}
	installed, searchErr, err := p.Executor.InstallInitialGraphSnapshot(ctx, source)
	p.installed = installed
	p.searchIndexErr = searchErr
	return installed, searchErr, err
}

func TestTarpGraphSnapshotReusesEquivalentOrReplacedVertexDescriptors(t *testing.T) {
	t.Run("Vertex only", func(t *testing.T) { testTarpGraphSnapshotReusesVertexDescriptors(t, false) })
	t.Run("Vertex and Edge", func(t *testing.T) { testTarpGraphSnapshotReusesVertexDescriptors(t, true) })
}

func testTarpGraphSnapshotReusesVertexDescriptors(t *testing.T, withEdge bool) {
	t.Helper()
	ctx := t.Context()
	sourceID, targetID, thirdID := hlc.NodeID{1}, hlc.NodeID{2}, hlc.NodeID{3}
	dir := t.TempDir()
	source, producer := openTarpTestRuntime(t, filepath.Join(dir, "source"), 8)
	openTarget := func(name string) (*ServingRuntime, *Executor) {
		return openTarpTestGraph(t, filepath.Join(dir, name), 8, targetID, graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0))
	}
	target, receiver := openTarget("target")
	oracle, oracleReceiver := openTarget("oracle")
	scratch, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	spool := replication.GraphSnapshotSpoolConfig{Directory: scratch, MaxDiskBytes: 8 << 20, MaxFrameBytes: 1 << 20}
	var events bytes.Buffer
	receiver.logger = slog.New(slog.NewTextHandler(&events, nil))
	probe := &initialSnapshotTargetProbe{Executor: receiver}
	native := replication.NewStoredGraphOnlySnapshotInstaller(receiver, target.graph, probe, spool)
	ordinary := replication.NewGraphOnlySnapshotInstaller(oracleReceiver, oracle.graph, spool)
	seedExpiration := timestamppb.New(time.Now().Add(30 * time.Minute))
	put := func(key, value string) *pb.PutVertexRequest {
		vertex := &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}}
		if key == "tail" {
			vertex.Expiration = seedExpiration
		}
		return &pb.PutVertexRequest{Vertex: vertex}
	}
	for _, request := range []*pb.PutVertexRequest{put("tail", "original"), put("head", "head")} {
		if _, err := producer.PutVertex(ctx, request); err != nil {
			t.Fatal(err)
		}
	}
	if withEdge {
		id := graphcache.ContribID{1}
		if _, err := producer.AddEdge(ctx, &pb.AddEdgeRequest{
			Edge: &pb.Edge{Tail: "tail", Head: "head", Weight: 3}, ContribId: id[:],
		}); err != nil {
			t.Fatal(err)
		}
	}
	capture := func() []*pb.SnapshotResponse {
		t.Helper()
		sink := new(snapshotFrameSink)
		if err := source.Replication().Snapshot(ctx, &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}, sink); err != nil {
			t.Fatal(err)
		}
		return sink.frames
	}
	install := func(frames []*pb.SnapshotResponse, wantReuse bool) {
		t.Helper()
		events.Reset()
		if _, err := native.Install(ctx, &initialSnapshotTestStream{frames: frames}); err != nil || !probe.installed {
			t.Fatalf("native direct install = %t/%v", probe.installed, err)
		}
		if !strings.Contains(events.String(), fmt.Sprintf("graph_descriptors_reused=%t", wantReuse)) {
			t.Fatalf("native reuse, want %t: %s", wantReuse, &events)
		}
		if _, err := ordinary.Install(ctx, &initialSnapshotTestStream{frames: frames}); err != nil {
			t.Fatalf("ordinary replay: %v", err)
		}
	}
	compare := func(left, right graphstore.GenerationRows, want bool) {
		t.Helper()
		equal, err := left.EqualGraph(ctx, right)
		if err != nil || equal != want {
			t.Fatalf("physical Graph equality = %t/%v, want %t", equal, err, want)
		}
	}
	compareOracle := func() {
		t.Helper()
		if err := target.GraphStore().WithReadView(func(active *graphstore.ReadView) error {
			return oracle.GraphStore().WithReadView(func(other *graphstore.ReadView) error {
				compare(active.Rows(), other.Rows(), true)
				return nil
			})
		}); err != nil {
			t.Fatal(err)
		}
	}
	install(capture(), false)
	compareOracle()
	if _, err := producer.PutVertex(ctx, put("tail", "older foreign value")); err != nil {
		t.Fatal(err)
	}
	frames := capture()
	sourceCut := producer.LocalSeq(sourceID)
	newer := hlcFromProto(frames[0].GetHeader().GetCutoffHlc())
	newer.NodeID = thirdID
	newer.Logical++
	mutation := &pb.Mutation{Origin: thirdID[:], Seq: 1, Hlc: prototime.EncodeHLC(newer), Op: &pb.MutationOp{
		Op: &pb.MutationOp_PutVertex{PutVertex: put("tail", "later receiver value")},
	}}
	for _, executor := range []*Executor{receiver, oracleReceiver} {
		if err := executor.ApplyMutation(ctx, mutation); err != nil {
			t.Fatal(err)
		}
	}
	// The existing replacement behavior starts a new Search source epoch.
	// Preserve that behavior even when every Graph row is identical.
	if err := target.tarp.ensureTarpSearchSource(ctx); err != nil {
		t.Fatal(err)
	}
	if err := target.GraphStore().WithReadView(func(old *graphstore.ReadView) error {
		oldRelay, err := target.tarp.readCut(old.Snapshot, old.Generation)
		if err != nil {
			return err
		}
		oldSearch, err := readTarpSearchCut(ctx, old.Snapshot, old.Generation)
		if err != nil {
			return err
		}
		install(frames, true)
		if got := receiver.LocalSeq(sourceID); got != sourceCut || oracleReceiver.LocalSeq(sourceID) != got || receiver.LocalSeq(thirdID) != 1 {
			t.Fatalf("selected origins = %d/%d, oracle = %d", got, receiver.LocalSeq(thirdID), oracleReceiver.LocalSeq(sourceID))
		}
		return target.GraphStore().WithReadView(func(active *graphstore.ReadView) error {
			next, err := target.tarp.readCut(active.Snapshot, active.Generation)
			if err != nil {
				return err
			}
			if active.Generation == old.Generation || next.last != oldRelay.last+1 || next.digest == oldRelay.digest || next.floor.Less(oldRelay.floor) {
				t.Fatalf("selected relay = %+v generation %d, old = %+v generation %d", next, active.Generation, oldRelay, old.Generation)
			}
			compare(old.Rows(), active.Rows(), true)
			if _, err := readTarpSearchCut(ctx, active.Snapshot, active.Generation); !errors.Is(err, tarp.ErrNotFound) {
				t.Fatalf("selected Snapshot reused the prior Search epoch: %v", err)
			}
			if got, err := readTarpSearchCut(ctx, old.Snapshot, old.Generation); err != nil || got != oldSearch {
				t.Fatalf("old pinned Search source = %+v/%v, want %+v", got, err, oldSearch)
			}
			return nil
		})
	}); err != nil {
		t.Fatal(err)
	}
	compareOracle()
	if value, found, err := target.graph.ReadVertex("tail"); err != nil || !found || value.GetString_() != "later receiver value" {
		t.Fatalf("reused cold Vertex reader = %v/%t/%v", value, found, err)
	}
	if weight, found := target.graph.GetWeight("tail", "head"); found != withEdge || withEdge && weight != 3 {
		t.Fatalf("reused cold Edge reader = %v/%t", weight, found)
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := producer.PutVertex(ctx, put("tail", "replacement value")); err != nil {
		t.Fatal(err)
	}
	if err := target.tarp.ensureTarpSearchSource(ctx); err != nil {
		t.Fatal(err)
	}
	if err := target.GraphStore().WithReadView(func(old *graphstore.ReadView) error {
		oldVertex, found, err := rows.GetVertex(old.Snapshot, old.Generation, "tail")
		if err != nil || !found || oldVertex.Value.GetString_() != "later receiver value" {
			t.Fatalf("old Vertex = %+v/%t/%v", oldVertex, found, err)
		}
		oldSearch, err := readTarpSearchCut(ctx, old.Snapshot, old.Generation)
		if err != nil {
			return err
		}
		install(capture(), true)
		pinned, found, err := rows.GetVertex(old.Snapshot, old.Generation, "tail")
		if err != nil || !found || pinned.HLC != oldVertex.HLC || !proto.Equal(pinned.Value, oldVertex.Value) {
			t.Fatalf("pinned Vertex after replacement = %+v/%t/%v", pinned, found, err)
		}
		if got, err := readTarpSearchCut(ctx, old.Snapshot, old.Generation); err != nil || got != oldSearch {
			t.Fatalf("pinned Search cut after replacement = %+v/%v, want %+v", got, err, oldSearch)
		}
		return target.GraphStore().WithReadView(func(active *graphstore.ReadView) error {
			compare(old.Rows(), active.Rows(), false)
			vertex, found, err := rows.GetVertex(active.Snapshot, active.Generation, "tail")
			if err != nil || !found || vertex.Value.GetString_() != "replacement value" ||
				!oldVertex.HLC.Less(vertex.HLC) || !vertex.Expiration.Equal(oldVertex.Expiration) {
				t.Fatalf("selected Vertex = %+v/%t/%v, old = %+v", vertex, found, err, oldVertex)
			}
			if _, err := readTarpSearchCut(ctx, active.Snapshot, active.Generation); !errors.Is(err, tarp.ErrNotFound) {
				t.Fatalf("replacement inherited the prior Search epoch: %v", err)
			}
			return nil
		})
	}); err != nil {
		t.Fatal(err)
	}
	compareOracle()
	if value, found, err := target.graph.ReadVertex("tail"); err != nil || !found || value.GetString_() != "replacement value" {
		t.Fatalf("reused reader after Vertex replacement = %v/%t/%v", value, found, err)
	}
	expiration := timestamppb.New(time.Now().Add(time.Hour))
	update := put("tail", "new expiration")
	update.Vertex.Expiration = expiration
	if _, err := producer.PutVertex(ctx, update); err != nil {
		t.Fatal(err)
	}
	if err := target.GraphStore().WithReadView(func(old *graphstore.ReadView) error {
		install(capture(), true)
		pinned, found, err := rows.GetVertex(old.Snapshot, old.Generation, "tail")
		if err != nil || !found || !pinned.Expiration.Equal(seedExpiration.AsTime()) || pinned.Value.GetString_() != "replacement value" {
			t.Fatalf("old pin after TTL renewal = %+v/%t/%v", pinned, found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := receiver.GetVertex(ctx, &pb.GetVertexRequest{Key: "tail"}); err != nil || !proto.Equal(got.GetVertex(), update.Vertex) {
		t.Fatalf("selected TTL renewal = %v/%v, want %v", got, err, update.Vertex)
	}
	compareOracle()
	addition := put("new", "new graph content")
	addition.Vertex.Expiration = expiration
	if _, err := producer.PutVertex(ctx, addition); err != nil {
		t.Fatal(err)
	}
	if err := target.GraphStore().WithReadView(func(old *graphstore.ReadView) error {
		install(capture(), true)
		if _, found, err := rows.GetVertex(old.Snapshot, old.Generation, "new"); err != nil || found {
			t.Fatalf("old pinned generation contained the isolated addition = %t/%v", found, err)
		}
		return target.GraphStore().WithReadView(func(active *graphstore.ReadView) error {
			compare(old.Rows(), active.Rows(), false)
			return nil
		})
	}); err != nil {
		t.Fatal(err)
	}
	compareOracle()
	verifyAddition := func() {
		t.Helper()
		if value, err := receiver.GetVertex(ctx, &pb.GetVertexRequest{Key: "new"}); err != nil || !proto.Equal(value.GetVertex(), addition.Vertex) {
			t.Fatalf("isolated GraphOnly Vertex = %v/%v", value, err)
		}
		if got := target.graph.CausalMetadataStats().VertexEntries; got != 3 || target.graph.VertexHLCCount() != 0 {
			t.Fatalf("isolated GraphOnly Vertex left causal count = %d, resident clocks = %d", got, target.graph.VertexHLCCount())
		}
	}
	verifyAddition()
	if err := target.Close(); err != nil {
		t.Fatal(err)
	}
	target, receiver = openTarget("target")
	if receiver.LocalSeq(sourceID) != sourceCut+3 || receiver.LocalSeq(thirdID) != 1 {
		t.Fatalf("reopened origins = %d/%d", receiver.LocalSeq(sourceID), receiver.LocalSeq(thirdID))
	}
	for key, expected := range map[string]string{"tail": "new expiration", "new": "new graph content"} {
		value, err := receiver.GetVertex(ctx, &pb.GetVertexRequest{Key: key})
		if err != nil || value.GetVertex().GetString_() != expected ||
			key == "tail" && !proto.Equal(value.GetVertex().GetExpiration(), expiration) {
			t.Fatalf("reopened Vertex %q = %v/%v, want %q", key, value, err, expected)
		}
	}
	if withEdge {
		edge, err := receiver.GetEdge(ctx, &pb.GetEdgeRequest{Tail: "tail", Head: "head"})
		if err != nil || edge.GetEdge().GetWeight() != 3 {
			t.Fatalf("reopened Edge = %v/%v", edge, err)
		}
	}
	verifyAddition()
	compareOracle()
}

func TestTarpElapsedAddSnapshotRetainsEmptyBucketAndReopens(t *testing.T) {
	ctx := t.Context()
	sourceID, targetID := hlc.NodeID{1}, hlc.NodeID{2}
	source, writer := openTarpTestRuntime(t, filepath.Join(t.TempDir(), "source"), 8)
	key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
	if _, err := writer.AddEdge(ctx, &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: 3}}); err != nil {
		t.Fatal(err)
	}
	sink := new(snapshotFrameSink)
	if err := source.Replication().Snapshot(ctx, &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}, sink); err != nil {
		t.Fatal(err)
	}
	elapsed := timestamppb.New(time.Now().Add(-time.Hour))
	for _, frame := range sink.frames {
		if vertex := frame.GetVertex().GetVertex(); vertex != nil {
			vertex.Expiration = elapsed
		}
		if edge := frame.GetEdge(); edge != nil {
			for _, row := range edge.GetContributions() {
				row.Expiration = elapsed
			}
		}
	}
	dir := filepath.Join(t.TempDir(), "target")
	openTarget := func() (*ServingRuntime, *Executor) {
		return openTarpTestGraph(t, dir, 8, targetID, graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0))
	}
	target, receiver := openTarget()
	scratch, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	spool := replication.GraphSnapshotSpoolConfig{Directory: scratch, MaxDiskBytes: 8 << 20, MaxFrameBytes: 1 << 20}
	probe := &initialSnapshotTargetProbe{Executor: receiver}
	installer := replication.NewStoredGraphOnlySnapshotInstaller(receiver, target.graph, probe, spool)
	if result, err := installer.Install(ctx, &initialSnapshotTestStream{frames: sink.frames}); err != nil ||
		!probe.installed || result.Graph.Vertices != 2 || result.Graph.Edges != 1 {
		t.Fatalf("elapsed Add Snapshot = %+v, direct=%t, err=%v", result, probe.installed, err)
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	check := func(wantHeader bool) {
		t.Helper()
		if edge, err := receiver.GetEdge(ctx, &pb.GetEdgeRequest{Tail: key.Tail, Head: key.Head}); connect.CodeOf(err) != connect.CodeNotFound ||
			edge != nil || receiver.LocalSeq(sourceID) != 1 {
			t.Fatalf("elapsed Add public cut = %v/%v, seq=%d", edge, err, receiver.LocalSeq(sourceID))
		}
		view, err := target.GraphStore().Read()
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := view.Close(); err != nil {
				t.Error(err)
			}
		}()
		matches, err := target.graph.MatchesCleanStorageGeneration(ctx, rows, view)
		if err != nil || !matches {
			t.Fatalf("live empty bucket descriptor differs from selected rows: %t/%v", matches, err)
		}
		header, found, err := rows.GetEdge(view.Snapshot, view.Generation, key)
		if err != nil || found != wantHeader || header != (graphstore.Edge{}) {
			t.Fatalf("physical empty bucket = %+v/%t/%v, want header %t", header, found, err, wantHeader)
		}
		recovery := rows.Recovery(view.Rows())
		for source, err := range recovery.Sources(ctx, key) {
			t.Fatalf("elapsed Add retained a Source row: %+v/%v", source, err)
		}
		for _, endpoint := range []string{key.Tail, key.Head} {
			if row, found, err := recovery.GetVertexMetadata(endpoint); err != nil || found {
				t.Fatalf("elapsed Add created endpoint %q: %+v/%t/%v", endpoint, row, found, err)
			}
		}
	}
	check(true)
	if err := target.Close(); err != nil {
		t.Fatal(err)
	}
	target, receiver = openTarget()
	check(false)
}

func TestTarpElapsedVertexWithLiveEdgeSnapshot(t *testing.T) {
	ctx := t.Context()
	sourceID, targetID := hlc.NodeID{1}, hlc.NodeID{2}
	source, writer := openTarpTestRuntime(t, filepath.Join(t.TempDir(), "source"), 8)
	var incoming []*pb.Vertex
	for _, key := range []string{"gone", "preserve", "reborn"} {
		incoming = append(incoming, &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: "source:" + key}})
	}
	if _, err := writer.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: incoming}); err != nil {
		t.Fatal(err)
	}
	edgeDeadline := time.Now().Add(time.Hour)
	if _, err := writer.AddEdge(ctx, &pb.AddEdgeRequest{Edge: &pb.Edge{
		Tail: "reborn", Head: "preserve", Weight: 5, Expiration: timestamppb.New(edgeDeadline),
	}}); err != nil {
		t.Fatal(err)
	}
	sink := new(snapshotFrameSink)
	if err := source.Replication().Snapshot(ctx, &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}, sink); err != nil {
		t.Fatal(err)
	}
	// Simulate these payloads expiring in transit while the Edge Source remains
	// live. Keep the actual producer's framing, HLCs, Add identity and cutoffs.
	elapsed := timestamppb.New(time.Now().Add(-time.Hour))
	stamps := make(map[string]hlc.Timestamp)
	for _, frame := range sink.frames {
		if vertex := frame.GetVertex(); vertex != nil {
			vertex.Vertex.Expiration = elapsed
			stamps[vertex.Vertex.GetKey()] = hlcFromProto(vertex.GetHlc())
		}
	}
	if len(stamps) != len(incoming) {
		t.Fatalf("producer emitted %d of %d expected Vertex payloads", len(stamps), len(incoming))
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	localDeadline := edgeDeadline.Add(time.Hour)
	for _, existing := range []bool{false, true} {
		name := "empty"
		if existing {
			name = "newer local Vertex"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			targetDir := filepath.Join(t.TempDir(), "target")
			openTarget := func() (*ServingRuntime, *Executor) {
				return openTarpTestGraph(t, targetDir, 8, targetID, graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0))
			}
			target, receiver := openTarget()
			if existing {
				if _, err := receiver.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
					Key: "preserve", Value: &pb.Vertex_String_{String_: "newer local"}, Expiration: timestamppb.New(localDeadline),
				}}); err != nil {
					t.Fatal(err)
				}
			}
			old, err := target.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := old.Close(); err != nil {
					t.Error(err)
				}
			}()
			scratch, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(scratch, 0700); err != nil {
				t.Fatal(err)
			}
			spool := replication.GraphSnapshotSpoolConfig{Directory: scratch, MaxDiskBytes: 8 << 20, MaxFrameBytes: 1 << 20}
			probe := &initialSnapshotTargetProbe{Executor: receiver}
			installer := replication.NewStoredGraphOnlySnapshotInstaller(receiver, target.graph, probe, spool)
			if result, err := installer.Install(ctx, &initialSnapshotTestStream{frames: sink.frames}); err != nil ||
				!probe.installed || result.Graph.Vertices != 3 || result.Graph.Edges != 1 {
				t.Fatalf("elapsed Vertex mixed image = %+v, direct=%t, err=%v", result, probe.installed, err)
			}
			if _, found, err := rows.GetVertex(old.Snapshot, old.Generation, "reborn"); err != nil || found {
				t.Fatalf("old cut observed the implicit endpoint: %t/%v", found, err)
			}
			prior, found, err := rows.GetVertex(old.Snapshot, old.Generation, "preserve")
			if err != nil || found != existing {
				t.Fatalf("original receiver Vertex = %+v/%t/%v", prior, found, err)
			}
			if err := old.Close(); err != nil {
				t.Fatal(err)
			}
			check := func() {
				t.Helper()
				edge, err := receiver.GetEdge(ctx, &pb.GetEdgeRequest{Tail: "reborn", Head: "preserve"})
				if err != nil || edge.GetEdge().GetWeight() != 5 || receiver.LocalSeq(sourceID) != 2 {
					t.Fatalf("live Edge or source origin changed: %v/%v, seq=%d", edge, err, receiver.LocalSeq(sourceID))
				}
				if err := target.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
					for _, key := range []string{"gone", "preserve", "reborn"} {
						vertex, found, err := rows.GetVertex(snap, gen, key)
						if err != nil {
							return err
						}
						switch {
						case key == "preserve" && existing:
							if !found || !proto.Equal(vertex.Value, prior.Value) || !vertex.Expiration.Equal(localDeadline) ||
								vertex.HLC != prior.HLC || !stamps[key].Less(vertex.HLC) {
								t.Fatalf("elapsed source changed newer local Vertex: %+v; prior %+v", vertex, prior)
							}
						case key == "gone":
							if found {
								t.Fatalf("elapsed Vertex survived without any incident Edge: %+v", vertex)
							}
						default:
							if !found || vertex.Value != nil || vertex.HLC != (hlc.Timestamp{}) || !vertex.Expiration.Equal(edgeDeadline) {
								t.Fatalf("recreated endpoint %q lost implicit Source TTL: %+v/%t", key, vertex, found)
							}
						}
						barrierKey := graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: key}
						floor, found, err := rows.GetFloor(snap, gen, barrierKey)
						wantFloor := key != "preserve" || !existing
						if err != nil || found != wantFloor || found && (floor.HLC != stamps[key] || !floor.Expiration.IsZero()) {
							t.Fatalf("Vertex barrier for %q = %+v/%t/%v", key, floor, found, err)
						}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			check()
			if err := target.Close(); err != nil {
				t.Fatal(err)
			}
			target, receiver = openTarget()
			check()
		})
	}
}

func TestTarpDerivedAggregateSnapshotRetainsExactWireAndRows(t *testing.T) {
	ctx := t.Context()
	sourceID, targetID, upstream := hlc.NodeID{1}, hlc.NodeID{2}, hlc.NodeID{3}
	source, producer := openTarpTestGraph(t, filepath.Join(t.TempDir(), "source"), 8, sourceID,
		graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0))
	targetDir := filepath.Join(t.TempDir(), "target")
	openTarget := func() (*ServingRuntime, *Executor) {
		return openTarpTestGraph(t, targetDir, 8, targetID, graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0))
	}
	deadline := time.Now().Add(time.Hour)
	format := pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1
	cut := snapshotgraph.DetachedCut{
		CutoffPerOrigin: map[string]uint64{hex.EncodeToString(upstream[:]): 1},
		CutoffHLC:       hlc.Timestamp{WallNs: time.Now().UnixNano(), NodeID: upstream},
		CutoffLocalSeq:  1,
	}
	weights := map[string]uint32{"plus": 0x7f800000, "minus": 0xff800000, "nan": 0x7fc12345}
	for _, tail := range []string{"minus", "nan", "plus"} {
		cut.Graph.Edges = append(cut.Graph.Edges, graphcache.SnapshotEdge[string]{Tail: tail, Head: "head",
			Contributions: []graphcache.SnapshotContribution{{
				Weight: math.Float32frombits(weights[tail]), Expiration: deadline, DerivedAggregate: true,
			}},
		})
	}
	scratch, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	spool := replication.GraphSnapshotSpoolConfig{Directory: scratch, MaxDiskBytes: 8 << 20, MaxFrameBytes: 1 << 20}
	seed := new(snapshotFrameSink)
	if err := snapshotgraph.SendDetached(ctx, cut, format, seed.Send); err != nil {
		t.Fatal(err)
	}
	live := replication.NewCertifiedGraphOnlySnapshotInstaller(producer, spool, nil)
	if _, err := live.Install(ctx, &initialSnapshotTestStream{frames: seed.frames}); err != nil {
		t.Fatal(err)
	}
	target, receiver := openTarget()
	sourceAdd, targetAdd := graphcache.ContribID{1}, graphcache.ContribID{2}
	for _, tail := range []string{"minus", "nan", "plus"} {
		if _, err := producer.AddEdge(ctx, &pb.AddEdgeRequest{
			Edge: &pb.Edge{Tail: tail, Head: "head", Weight: 4}, ContribId: sourceAdd[:],
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := receiver.AddEdge(ctx, &pb.AddEdgeRequest{
			Edge: &pb.Edge{Tail: tail, Head: "head", Weight: 7}, ContribId: targetAdd[:],
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := target.Close(); err != nil {
		t.Fatal(err)
	}
	target, receiver = openTarget()
	capture := func(runtime *ServingRuntime, addCount int) (*snapshotFrameSink, map[string][]byte) {
		t.Helper()
		sink := new(snapshotFrameSink)
		if err := runtime.Replication().Snapshot(ctx, &pb.SnapshotRequest{RequiredFormat: format}, sink); err != nil {
			t.Fatal(err)
		}
		encoded := make(map[string][]byte)
		for _, frame := range sink.frames {
			edge := frame.GetEdge()
			if edge == nil {
				continue
			}
			aggregate := edge.GetDerivedAggregate()
			if math.Float32bits(aggregate.GetWeight()) != weights[edge.GetTail()] || edge.GetHlc() != nil ||
				len(edge.GetContributions()) != 0 || !aggregate.GetExpiration().AsTime().Equal(deadline) || len(aggregate.GetAdds()) != addCount {
				t.Fatalf("native derived Edge changed provenance/float32 bits: %+v", edge)
			}
			wire := proto.CloneOf(edge)
			adds := wire.GetDerivedAggregate().GetAdds()
			if !bytes.Equal(adds[0].GetContribId(), sourceAdd[:]) || adds[0].GetWeight() != 4 ||
				addCount == 2 && (!bytes.Equal(adds[1].GetContribId(), targetAdd[:]) || adds[1].GetWeight() != 7) {
				t.Fatalf("native mixed Adds changed: %+v", adds)
			}
			wire.DerivedAggregate.Adds = adds[:1]
			data, err := proto.Marshal(wire)
			if err != nil {
				t.Fatal(err)
			}
			encoded[edge.GetTail()] = data
		}
		if len(encoded) != len(weights) {
			t.Fatalf("native derived Edge stream contained %d of %d expected Edges", len(encoded), len(weights))
		}
		return sink, encoded
	}
	native, expected := capture(source, 1)
	probe := &initialSnapshotTargetProbe{Executor: receiver}
	installer := replication.NewStoredGraphOnlySnapshotInstaller(receiver, target.graph, probe, spool)
	if result, err := installer.Install(ctx, &initialSnapshotTestStream{frames: native.frames}); err != nil ||
		!probe.installed || result.Graph.Edges != 3 {
		t.Fatalf("native derived Snapshot = %+v, direct=%t, err=%v", result, probe.installed, err)
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		if receiver.LocalSeq(sourceID) != 3 || receiver.LocalSeq(targetID) != 3 || receiver.LocalSeq(upstream) != 1 {
			t.Fatalf("derived origin cut = %d/%d/%d", receiver.LocalSeq(sourceID), receiver.LocalSeq(targetID), receiver.LocalSeq(upstream))
		}
		_, actual := capture(target, 2)
		if err := target.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
			for tail, bits := range weights {
				key := graphstore.EdgeKey[string]{Tail: tail, Head: "head"}
				row, found, err := rows.GetSource(snap, gen, key, graphstore.SourceID{})
				if err != nil || !found || !row.DerivedAggregate || row.HLC != (hlc.Timestamp{}) ||
					math.Float32bits(row.Weight) != bits || !row.Expiration.Equal(deadline) || !bytes.Equal(expected[tail], actual[tail]) {
					t.Fatalf("derived Edge %q changed raw reset or native wire: %+v/%t/%v", tail, row, found, err)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	check()
	if err := target.Close(); err != nil {
		t.Fatal(err)
	}
	target, receiver = openTarget()
	check()
}

func TestTarpContributionTombstoneSnapshotMergesAndReopens(t *testing.T) {
	ctx := t.Context()
	sourceID, targetID := hlc.NodeID{1}, hlc.NodeID{2}
	source, writer := openTarpTestRuntime(t, filepath.Join(t.TempDir(), "source"), 8)
	writer.WithTombstoneTTL(time.Hour)
	targetDir := filepath.Join(t.TempDir(), "target")
	openTarget := func() (*ServingRuntime, *Executor) {
		return openTarpTestGraph(t, targetDir, 8, targetID, graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0))
	}
	key := graphstore.EdgeKey[string]{Tail: "a", Head: "head"}
	ids := []graphcache.ContribID{{1}, {2}, {3}}
	target, receiver := openTarget()
	for i, id := range ids {
		if _, err := receiver.AddEdge(ctx, &pb.AddEdgeRequest{
			Edge: &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: float32(i + 1)}, ContribId: id[:],
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := writer.DeleteEdgeContributions(ctx, &pb.DeleteEdgeContributionsRequest{
		Contributions: []*pb.EdgeContributionKey{
			{Tail: key.Tail, Head: key.Head, ContribId: ids[0][:]},
			{Tail: key.Tail, Head: key.Head, ContribId: ids[1][:]},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := target.Close(); err != nil {
		t.Fatal(err)
	}
	target, receiver = openTarget()
	sink := new(snapshotFrameSink)
	if err := source.Replication().Snapshot(ctx, &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}, sink); err != nil {
		t.Fatal(err)
	}
	var markers []int
	for i, frame := range sink.frames {
		if frame.GetEdgeContributionTombstone() != nil {
			markers = append(markers, i)
		}
	}
	if len(markers) != 2 || !bytes.Equal(sink.frames[markers[0]].GetEdgeContributionTombstone().GetContribId(), ids[0][:]) ||
		!bytes.Equal(sink.frames[markers[1]].GetEdgeContributionTombstone().GetContribId(), ids[1][:]) {
		t.Fatalf("expected ordered Contribution D4 frames, got %+v", sink.frames)
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	old, err := target.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := old.Close(); err != nil {
			t.Error(err)
		}
	}()
	scratch, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	spool := replication.GraphSnapshotSpoolConfig{Directory: scratch, MaxDiskBytes: 8 << 20, MaxFrameBytes: 1 << 20}
	install := func() (replication.SnapshotInstallResult, bool, error) {
		probe := &initialSnapshotTargetProbe{Executor: receiver}
		installer := replication.NewCertifiedGraphOnlySnapshotInstaller(probe, spool, nil)
		result, err := installer.Install(ctx, &initialSnapshotTestStream{frames: sink.frames})
		return result, probe.installed, err
	}
	if result, installed, err := install(); err != nil || !installed || result.Graph.EdgeContributionTombstones != 2 {
		t.Fatalf("Contribution D4 Snapshot = %+v, direct=%t, err=%v", result, installed, err)
	}
	if _, found, err := rows.GetSource(old.Snapshot, old.Generation, key, graphstore.SourceID{ContribID: ids[0]}); err != nil || !found {
		t.Fatalf("old cut lost the original Source: %t/%v", found, err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		edge, err := receiver.GetEdge(ctx, &pb.GetEdgeRequest{Tail: key.Tail, Head: key.Head})
		if err != nil || edge.GetEdge().GetWeight() != 3 || receiver.LocalSeq(sourceID) != 1 || receiver.LocalSeq(targetID) != 3 {
			t.Fatalf("surviving Add = %v/%v, origins=%d/%d", edge, err, receiver.LocalSeq(sourceID), receiver.LocalSeq(targetID))
		}
		if err := target.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
			for _, i := range markers {
				marker := sink.frames[i].GetEdgeContributionTombstone()
				floorKey := graphstore.FloorKey[string]{Kind: graphstore.ContributionTombstone, Tail: key.Tail, Head: key.Head}
				copy(floorKey.ContribID[:], marker.GetContribId())
				got, found, err := rows.GetFloor(snap, gen, floorKey)
				if err != nil || !found || got.HLC != hlcFromProto(marker.GetHlc()) || !got.Expiration.Equal(marker.GetExpiration().AsTime()) {
					t.Fatalf("retained Contribution D4 = %+v/%t/%v, want %v", got, found, err, marker)
				}
				id := graphstore.SourceID{ContribID: floorKey.ContribID}
				if _, found, err := rows.GetSource(snap, gen, key, id); err != nil || found {
					t.Fatalf("targeted Source remains: %t/%v", found, err)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	check()
	if err := target.Close(); err != nil {
		t.Fatal(err)
	}
	target, receiver = openTarget()
	check()
	revision := target.GraphStore().CommittedRevision()
	sink.frames[markers[0]], sink.frames[markers[1]] = sink.frames[markers[1]], sink.frames[markers[0]]
	if result, installed, err := install(); connect.CodeOf(err) != connect.CodeFailedPrecondition ||
		installed || result.Header != nil || target.GraphStore().CommittedRevision() != revision {
		t.Fatalf("unordered Contribution D4 = %+v, direct=%t, err=%v", result, installed, err)
	}
	check()
	sink.frames[markers[0]] = sink.frames[markers[1]]
	if result, installed, err := install(); err == nil || !strings.Contains(err.Error(), "duplicate edge contribution tombstone") ||
		installed || result.Header != nil {
		t.Fatalf("duplicate Contribution D4 = %+v, direct=%t, err=%v", result, installed, err)
	}
}

func TestTarpEdgeTombstoneSnapshotMergesAndReopens(t *testing.T) {
	ctx := t.Context()
	sourceID, targetID := hlc.NodeID{1}, hlc.NodeID{2}
	source, writer := openTarpTestRuntime(t, filepath.Join(t.TempDir(), "source"), 8)
	writer.WithTombstoneTTL(time.Hour)
	targetDir := filepath.Join(t.TempDir(), "target")
	openTarget := func() (*ServingRuntime, *Executor) {
		return openTarpTestGraph(t, targetDir, 8, targetID, graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0))
	}
	target, receiver := openTarget()
	if _, err := receiver.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "a", Head: "head", Weight: 2}}); err != nil {
		t.Fatal(err)
	}
	for _, tail := range []string{"a", "z"} {
		if _, err := writer.DeleteEdge(ctx, &pb.DeleteEdgeRequest{Tail: tail, Head: "head"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := receiver.AddEdge(ctx, &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: "a", Head: "head", Weight: 7}}); err != nil {
		t.Fatal(err)
	}
	if err := target.Close(); err != nil {
		t.Fatal(err)
	}
	target, receiver = openTarget()
	sink := new(snapshotFrameSink)
	if err := source.Replication().Snapshot(ctx, &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}, sink); err != nil {
		t.Fatal(err)
	}
	var markers []int
	for i, frame := range sink.frames {
		if frame.GetEdgeTombstone() != nil {
			markers = append(markers, i)
		}
	}
	if len(markers) != 2 || sink.frames[markers[0]].GetEdgeTombstone().GetTail() != "a" ||
		sink.frames[markers[1]].GetEdgeTombstone().GetTail() != "z" {
		t.Fatalf("expected ordered Edge D4 frames, got %+v", sink.frames)
	}
	old, err := target.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := old.Close(); err != nil {
			t.Error(err)
		}
	}()
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	key := graphstore.EdgeKey[string]{Tail: "a", Head: "head"}
	edgeD4 := func(tail string) graphstore.FloorKey[string] {
		return graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: tail, Head: "head"}
	}
	scratch, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	spool := replication.GraphSnapshotSpoolConfig{Directory: scratch, MaxDiskBytes: 8 << 20, MaxFrameBytes: 1 << 20}
	install := func(wantDirect bool) {
		t.Helper()
		probe := &initialSnapshotTargetProbe{Executor: receiver}
		installer := replication.NewStoredGraphOnlySnapshotInstaller(receiver, target.graph, probe, spool)
		if result, err := installer.Install(ctx, &initialSnapshotTestStream{frames: sink.frames}); err != nil ||
			probe.installed != wantDirect || result.Graph.EdgeTombstones != 2 {
			t.Fatalf("Edge tombstone Snapshot = %+v, direct=%t, err=%v", result, probe.installed, err)
		}
	}
	install(true)
	if header, found, err := rows.GetEdge(old.Snapshot, old.Generation, key); err != nil || !found || header.HLC == (hlc.Timestamp{}) {
		t.Fatalf("old cut lost the reset header: %+v/%t/%v", header, found, err)
	}
	if _, found, err := rows.GetFloor(old.Snapshot, old.Generation, edgeD4(key.Tail)); err != nil || found {
		t.Fatalf("old cut contains published D4: %t/%v", found, err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		edge, err := receiver.GetEdge(ctx, &pb.GetEdgeRequest{Tail: key.Tail, Head: key.Head})
		if err != nil || edge.GetEdge().GetWeight() != 7 || receiver.LocalSeq(sourceID) != 2 || receiver.LocalSeq(targetID) != 2 {
			t.Fatalf("surviving Add = %v/%v, origins=%d/%d", edge, err, receiver.LocalSeq(sourceID), receiver.LocalSeq(targetID))
		}
		if err := target.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
			header, found, err := rows.GetEdge(snap, gen, key)
			if err != nil || !found || header.HLC != (hlc.Timestamp{}) {
				t.Fatalf("surviving header HLC = %+v/%t/%v", header, found, err)
			}
			for _, i := range markers {
				marker := sink.frames[i].GetEdgeTombstone()
				got, found, err := rows.GetFloor(snap, gen, edgeD4(marker.GetTail()))
				if err != nil || !found || got.HLC != hlcFromProto(marker.GetHlc()) || !got.Expiration.Equal(marker.GetExpiration().AsTime()) {
					t.Fatalf("retained Edge D4 = %+v/%t/%v, want %v", got, found, err, marker)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	check()
	if err := target.Close(); err != nil {
		t.Fatal(err)
	}
	target, receiver = openTarget()
	check()
	sink.frames[markers[0]], sink.frames[markers[1]] = sink.frames[markers[1]], sink.frames[markers[0]]
	install(false)
	check()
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
	resetDeadline := time.Now().Add(time.Hour)
	if _, err := writer.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{
		Tail: tail, Head: head, Weight: 1, Expiration: timestamppb.New(resetDeadline),
	}}); err != nil {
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
	// The sender's implicit zero-HLC Vertex cannot consume this newer
	// receiver D4. Its accepted ordinary Edge reset recreates the endpoint.
	receiver.WithTombstoneTTL(time.Hour)
	if _, err := receiver.DeleteVertex(ctx, &pb.DeleteVertexRequest{Key: head}); err != nil {
		t.Fatal(err)
	}
	d4 := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: head}
	var wantD4 graphstore.Floor
	if err := target.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		floor, found, err := rows.GetFloor(snap, gen, d4)
		if err != nil || !found {
			t.Fatalf("receiver endpoint D4 = %+v/%t/%v", floor, found, err)
		}
		wantD4 = floor
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	probe = &initialSnapshotTargetProbe{Executor: receiver}
	installer = replication.NewStoredGraphOnlySnapshotInstaller(receiver, target.graph, probe, spool)
	if _, err := installer.Install(ctx, &initialSnapshotTestStream{frames: sink.frames}); err != nil || !probe.installed {
		t.Fatalf("nonempty Snapshot = direct %t, err %v", probe.installed, err)
	}
	check()
	if err := target.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		endpoint, found, err := rows.GetVertex(view.Snapshot, view.Generation, head)
		if err != nil || !found || endpoint.Value != nil || endpoint.HLC != (hlc.Timestamp{}) || !endpoint.Expiration.Equal(resetDeadline) {
			t.Fatalf("implicit endpoint = %+v/%t/%v, want pointerless and deadline %v", endpoint, found, err, resetDeadline)
		}
		floor, certified, err := rows.CertifiedVertexTombstone(ctx, view.Rows(), d4.Key)
		if err != nil || !certified || floor != wantD4 {
			t.Fatalf("selected endpoint D4 = %+v/certified=%t/%v, want %+v", floor, certified, err, wantD4)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func openDurableD3SnapshotTestRuntime(t *testing.T, dir string, node byte) *ServingRuntime {
	t.Helper()
	ctx := t.Context()
	db, err := graphstore.Open(ctx, dir, hlc.NodeID{node})
	if err != nil {
		t.Fatal(err)
	}
	return restoreDurableD3SnapshotTestRuntime(t, db)
}

func restoreDurableD3SnapshotTestRuntime(t *testing.T, db *graphstore.DB) *ServingRuntime {
	t.Helper()
	ctx := t.Context()
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](time.Hour)
	graph.RetainDanglingEdgeHistory()
	graphcache.EnableStorageKeyPrefixIndex(graph)
	stage, err := RestoreNamespacedGraphOnlyStorage(ctx, graph, db)
	if err != nil {
		t.Fatal(errors.Join(err, db.Close()))
	}
	runtime, err := NewTarpGraphServingRuntime(ctx, graph, db, mutationlog.Options{Capacity: 16}, stage, keyspace.Version)
	if err != nil {
		t.Fatal(errors.Join(err, db.Close()))
	}
	t.Cleanup(func() { _ = runtime.Close() })
	return runtime
}

func TestTarpNamespacedSmallSnapshotsUseCertifiedPopulatedCut(t *testing.T) {
	ctx := t.Context()
	donor := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 1)
	path := t.TempDir()
	receiver := openDurableD3SnapshotTestRuntime(t, path, 2)
	public := receiver.Executor().Public()
	expiration := timestamppb.New(time.Now().Add(time.Hour))
	if _, err := public.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
		Key: "tail", Value: &pb.Vertex_String_{String_: "receiver"}, Expiration: expiration,
	}}); err != nil {
		t.Fatal(err)
	}
	wantEdge := &pb.Edge{Tail: "tail", Head: "head", Weight: 3}
	if _, err := public.PutEdge(ctx, &pb.PutEdgeRequest{Edge: wantEdge}); err != nil {
		t.Fatal(err)
	}
	if !receiver.graph.UsesSettledUnprojectedEdgeHeaders() {
		t.Fatal("receiver does not have certified durable topology")
	}
	old, err := receiver.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()

	sink := new(snapshotFrameSink)
	if err := donor.Replication().Snapshot(ctx, &pb.SnapshotRequest{
		NamespaceFormat: keyspace.Version, RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
	}, sink); err != nil {
		t.Fatal(err)
	}
	if len(sink.frames) != 2 || sink.frames[0].GetHeader() == nil || sink.frames[1].GetFooter() == nil {
		t.Fatalf("expected only a header and footer from empty donor, got %d frames", len(sink.frames))
	}
	origin := hlc.NodeID{3}
	stamp := hlc.Timestamp{WallNs: time.Now().UnixNano(), NodeID: origin}
	header := sink.frames[0].GetHeader()
	header.CutoffHlc = prototime.EncodeHLC(stamp)
	header.CutoffSeqPerOrigin = map[string]uint64{hex.EncodeToString(origin[:]): 7}
	sink.frames[1].GetFooter().OriginCount = 1
	scratch, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	probe := &initialSnapshotTargetProbe{Executor: receiver.Executor()}
	installer := replication.NewStoredGraphOnlySnapshotInstaller(receiver.Executor(), receiver.graph, probe,
		replication.GraphSnapshotSpoolConfig{Directory: scratch, MaxDiskBytes: 8 << 20, MaxFrameBytes: 1 << 20})
	result, err := installer.Install(ctx, &initialSnapshotTestStream{frames: sink.frames})
	if err != nil || !probe.installed || result.Graph != (replication.SnapshotGraphCounts{}) {
		t.Fatalf("empty donor over populated cut: installed=%t, graph=%+v, err=%v", probe.installed, result.Graph, err)
	}
	if err := receiver.GraphStore().WithReadView(func(selected *graphstore.ReadView) error {
		same, err := selected.Rows().EqualGraph(ctx, old.Rows())
		if err != nil || !same || selected.Generation == old.Generation {
			return fmt.Errorf("old and selected Graph rows: equal=%t generations=%d/%d error=%v", same, old.Generation, selected.Generation, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	compare := func(rt *ServingRuntime) {
		t.Helper()
		if !rt.graph.UsesSettledUnprojectedEdgeHeaders() || rt.graph.VertexCount() != 2 || rt.graph.EdgeCount() != 1 {
			t.Fatal("Snapshot changed the graph authority or counts")
		}
		if seq, err := rt.Executor().CommittedOriginSequence(ctx, origin); err != nil || seq != 7 {
			t.Fatalf("origin-only Snapshot advanced to %d/%v, want 7", seq, err)
		}
		vertex, err := rt.Executor().Public().GetVertex(ctx, &pb.GetVertexRequest{Key: "tail"})
		if err != nil || vertex.GetVertex().GetString_() != "receiver" || !proto.Equal(vertex.GetVertex().GetExpiration(), expiration) {
			t.Fatalf("origin-only Snapshot changed finite endpoint: %v/%v", vertex, err)
		}
		edge, err := rt.Executor().Public().GetEdge(ctx, &pb.GetEdgeRequest{Tail: "tail", Head: "head"})
		if err != nil || !proto.Equal(edge.GetEdge(), wantEdge) {
			t.Fatalf("origin-only Snapshot changed Edge: %v/%v", edge, err)
		}
	}
	compare(receiver)

	// A second sealed V1 body containing only Edge floors can use the same detached target.
	floorHeader := proto.CloneOf(header)
	barrier := &pb.SnapshotEdgeCausalBarrier{
		Tail: "data:other-tail", Head: "data:other-head", Hlc: prototime.EncodeHLC(stamp),
	}
	frames := []*pb.SnapshotResponse{
		{Entry: &pb.SnapshotResponse_Header{Header: floorHeader}},
		{Entry: &pb.SnapshotResponse_EdgeCausalBarrier{EdgeCausalBarrier: barrier}},
		{Entry: &pb.SnapshotResponse_Footer{Footer: &pb.SnapshotFooter{OriginCount: 1, EdgeCausalBarrierCount: 1}}},
	}
	probe.installed = false
	if _, err := installer.Install(ctx, &initialSnapshotTestStream{frames: frames}); !errors.Is(err, graphstore.ErrSnapshotReclaimPending) || probe.installed {
		t.Fatalf("replacement while the prior generation is pinned: installed=%t, err=%v", probe.installed, err)
	}
	compare(receiver)
	priorFloor, err := receiver.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = priorFloor.Close() }()
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	result, err = installer.Install(ctx, &initialSnapshotTestStream{frames: frames})
	if err != nil || !probe.installed || result.Graph != (replication.SnapshotGraphCounts{EdgeCausalBarriers: 1}) {
		t.Fatalf("Edge-floor Snapshot over populated cut: installed=%t, graph=%+v, err=%v", probe.installed, result.Graph, err)
	}
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	pair := graphstore.EdgeKey[string]{Tail: barrier.GetTail(), Head: barrier.GetHead()}
	if prior, err := rows.ReadEdgeCausalFloors(ctx, priorFloor.Rows(), pair); err != nil || prior != (graphstore.EdgeCausalFloors{}) {
		t.Fatalf("Edge-floor Snapshot changed old pin: %+v/%v", prior, err)
	}
	checkFloor := func(rt *ServingRuntime) {
		t.Helper()
		if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			floors, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), pair)
			if err != nil || floors.Barrier != stamp {
				return fmt.Errorf("selected Edge floor: %+v/%v", floors, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	compare(receiver)
	checkFloor(receiver)
	if err := priorFloor.Close(); err != nil {
		t.Fatal(err)
	}
	if err := receiver.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openDurableD3SnapshotTestRuntime(t, path, 2)
	compare(reopened)
	checkFloor(reopened)
}

func TestTarpNamespacedGraphOnlySnapshotPreservesSourceRetirementDebt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		path := t.TempDir()
		rows, err := diskRows()
		if err != nil {
			t.Fatal(err)
		}
		pair := graphstore.EdgeKey[string]{Tail: "data:retiring-tail", Head: "data:retiring-head"}
		if err := openDurableD3SnapshotTestRuntime(t, path, 2).Close(); err != nil {
			t.Fatal(err)
		}
		db, err := graphstore.OpenExisting(ctx, path, hlc.NodeID{2})
		if err != nil {
			t.Fatal(err)
		}
		// Seed canonical local ordinal Sources, which the native replication
		// writer no longer creates. They are still supported on reopen. A
		// finite offset keeps the alternating permanent Sources live as a group
		// until the real online expiry owner processes it.
		const permanent = 256
		now := time.Now()
		stamp := hlc.Timestamp{WallNs: now.Add(-time.Minute).UnixNano(), NodeID: hlc.NodeID{2}}
		seedErr := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
			if err := errors.Join(
				rows.PutVertex(writer, gen, pair.Tail, graphstore.Vertex[*pb.Vertex]{Value: &pb.Vertex{Key: pair.Tail}, HLC: stamp}),
				rows.PutVertex(writer, gen, pair.Head, graphstore.Vertex[*pb.Vertex]{Value: &pb.Vertex{Key: pair.Head}, HLC: stamp}),
				rows.PutEdge(writer, gen, pair, graphstore.Edge{LastOrdinal: permanent + 1, HLC: stamp}),
			); err != nil {
				return err
			}
			for ordinal := uint64(1); ordinal <= permanent; ordinal++ {
				weight := float32(1)
				if ordinal%2 == 0 {
					weight = -1
				}
				if err := rows.ReplaceSource(writer, gen, pair, graphstore.SourceID{Ordinal: ordinal}, nil, &graphstore.Source{
					Weight: weight, HLC: stamp,
				}); err != nil {
					return err
				}
			}
			return rows.ReplaceSource(writer, gen, pair, graphstore.SourceID{Ordinal: permanent + 1}, nil, &graphstore.Source{
				Weight: 3, HLC: stamp, Expiration: now.Add(time.Minute),
			})
		})
		if err := errors.Join(seedErr, db.Close()); err != nil {
			t.Fatal(err)
		}

		receiver := openDurableD3SnapshotTestRuntime(t, path, 2)
		executor := receiver.Executor()
		if !receiver.graph.UsesSettledUnprojectedEdgeHeaders() || receiver.graph.EdgeCount() != 1 {
			t.Fatal("fixture did not start with a certified stored Edge")
		}
		old, err := receiver.GraphStore().Read()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = old.Close() }()

		// Use the serving publication gate from Executor. Leave GraphStore's
		// separate physical reclamation worker stopped until after restart.
		watchCtx, cancel := context.WithCancel(ctx)
		finished := make(chan struct{}, 1)
		receiver.graph.SetGCHooks(nil, func(time.Duration) {
			select {
			case finished <- struct{}{}:
			default:
			}
		})
		watchDone := make(chan struct{})
		go func() {
			defer close(watchDone)
			receiver.graph.Watch(watchCtx, time.Minute)
		}()
		stopWatch := sync.OnceFunc(func() {
			cancel()
			<-watchDone
		})
		defer stopWatch()
		select {
		case <-finished:
		case <-time.After(2 * time.Minute):
			t.Fatal("online Source retirement did not complete")
		}
		stopWatch()

		var debtKey, debtValue []byte
		if err := receiver.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, pair); err != nil {
				return err
			}
			for row, err := range view.Rows().Records(ctx) {
				if err != nil {
					return err
				}
				// A Graph family-level row added by this retirement is the
				// debt descriptor. The fixture writes no other new family row.
				if len(row.Key) != 10 || row.Key[0] != 'G' {
					continue
				}
				if _, err := old.Snapshot.Get(row.Key); errors.Is(err, tarp.ErrNotFound) {
					if debtKey != nil {
						return fmt.Errorf("multiple Graph family records were added during retirement")
					}
					debtKey, debtValue = bytes.Clone(row.Key), bytes.Clone(row.Value)
				} else if err != nil {
					return err
				}
			}
			if len(debtValue) == 0 {
				return fmt.Errorf("online retirement did not produce durable Source debt")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		donor := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 1)
		putDonorVertex := func(key string) {
			t.Helper()
			if _, err := donor.Executor().Public().PutVertex(ctx, &pb.PutVertexRequest{
				Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: key}},
			}); err != nil {
				t.Fatal(err)
			}
		}
		putDonorVertex("selected")
		sink := new(snapshotFrameSink)
		if err := donor.Replication().Snapshot(ctx, &pb.SnapshotRequest{
			NamespaceFormat: keyspace.Version, RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
		}, sink); err != nil {
			t.Fatal(err)
		}
		scratch, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(scratch, 0700); err != nil {
			t.Fatal(err)
		}
		probe := &initialSnapshotTargetProbe{Executor: executor}
		installer := replication.NewStoredGraphOnlySnapshotInstaller(executor, receiver.graph, probe,
			replication.GraphSnapshotSpoolConfig{Directory: scratch, MaxDiskBytes: 8 << 20, MaxFrameBytes: 1 << 20})
		result, err := installer.Install(ctx, &initialSnapshotTestStream{frames: sink.frames})
		if err != nil || !probe.installed || result.Graph.Vertices != 1 {
			t.Fatalf("native Snapshot selection = %+v/%v, installed=%t", result, err, probe.installed)
		}
		if source, found, err := rows.GetSource(old.Snapshot, old.Generation, pair, graphstore.SourceID{Ordinal: 1}); err != nil || !found || source.Weight != 1 {
			t.Fatalf("old pin lost its original Source: %+v/%t/%v", source, found, err)
		}
		if _, found, err := rows.GetVertex(old.Snapshot, old.Generation, "data:selected"); err != nil || found {
			t.Fatalf("old pin picked up a Vertex from the new generation: %t/%v", found, err)
		}
		checkSelected := func(rt *ServingRuntime, retiredDebt bool) [32]byte {
			t.Helper()
			if !rt.graph.UsesSettledUnprojectedEdgeHeaders() || rt.graph.EdgeCount() != 0 {
				t.Fatal("selected runtime lost sparse graph certification or restored the retired Edge")
			}
			var digest [32]byte
			if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				if view.Generation == old.Generation {
					return fmt.Errorf("Snapshot did not replace generation %d", old.Generation)
				}
				if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, pair); err != nil {
					return err
				}
				got, err := view.Snapshot.Get(debtKey)
				if retiredDebt && (err != nil || !bytes.Equal(got, debtValue)) || !retiredDebt && !errors.Is(err, tarp.ErrNotFound) {
					return fmt.Errorf("old generation's Source retirement debt (want present %t): %x/%v", retiredDebt, got, err)
				}
				digest, err = graphstore.StateDigest(ctx, view.Generation, view.Snapshot)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			got, err := rt.Executor().Public().GetVertex(ctx, &pb.GetVertexRequest{Key: "selected"})
			if err != nil || got.GetVertex().GetString_() != "selected" {
				t.Fatalf("selected Vertex = %v/%v", got, err)
			}
			return digest
		}
		checkSelected(receiver, true)

		// Keep one exact relay original after the snapshot fence. Reopen must
		// distinguish its original bytes from the donor's cutoff-only entry.
		putDonorVertex("after-snapshot")
		donorLog := mustRetainedPayloads(t, donor.log)
		if len(donorLog) != 2 {
			t.Fatalf("donor relay has %d originals, want 2", len(donorLog))
		}
		original, ok := graphMutationFromLog(donorLog[1].Op)
		if !ok || original.GetSeq() != 2 {
			t.Fatalf("donor relay successor = %v/%t", original, ok)
		}
		if err := executor.ApplyMutation(ctx, original); err != nil {
			t.Fatal(err)
		}
		selectedTip, _ := receiver.log.LastSeq()
		beforeReopen := checkSelected(receiver, true)
		if err := errors.Join(old.Close(), receiver.Close()); err != nil {
			t.Fatal(err)
		}

		reopened := openDurableD3SnapshotTestRuntime(t, path, 2)
		if got := checkSelected(reopened, true); got != beforeReopen {
			t.Fatalf("reopen changed the exact selected image and retirement ownership: %x, want %x", got, beforeReopen)
		}
		checkRelay := func() {
			t.Helper()
			if seq := requireCommittedOriginSequence(t, reopened.Executor(), donor.NodeID()); seq != 2 {
				t.Fatalf("recovered donor Origin = %d, want 2", seq)
			}
			entries := mustRetainedPayloads(t, reopened.log)
			if len(entries) != 1 || entries[0].Seq != selectedTip {
				t.Fatalf("recovered relay at selected tip %d = %+v", selectedTip, entries)
			}
			got, ok := graphMutationFromLog(entries[0].Op)
			if !ok || !proto.Equal(got, original) {
				t.Fatalf("recovered relay changed the original: %v/%t", got, ok)
			}
			vertex, err := reopened.Executor().Public().GetVertex(ctx, &pb.GetVertexRequest{Key: "after-snapshot"})
			if err != nil || vertex.GetVertex().GetString_() != "after-snapshot" {
				t.Fatalf("recovered original's Vertex = %v/%v", vertex, err)
			}
		}
		checkRelay()
		if err := reopened.GraphStore().Reclaim(ctx); err != nil {
			t.Fatal(err)
		}
		// StateDigest includes inactive Source rows only while the manifest
		// owns their debt. Deleting an unowned old generation would leave it
		// unchanged.
		if got := checkSelected(reopened, false); got == beforeReopen {
			t.Fatal("reclaim did not clear manifest-owned retirement debt")
		}
		if err := reopened.Executor().ApplyMutation(ctx, original); err != nil {
			t.Fatal(err)
		}
		checkRelay()
	})
}

func TestTarpNamespacedGraphOnlySnapshotKeepsDurableEdgeD3(t *testing.T) {
	ctx := t.Context()
	donor, receiver := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 1), openDurableD3SnapshotTestRuntime(t, t.TempDir(), 2)
	sender := donor.Executor().WithTombstoneTTL(time.Hour)
	if _, err := sender.Public().PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
		{Key: "tail", Value: &pb.Vertex_String_{String_: "tail"}},
		{Key: "head", Value: &pb.Vertex_String_{String_: "head"}},
	}}); err != nil {
		t.Fatal(err)
	}
	pair := graphstore.EdgeKey[string]{Tail: "data:tail", Head: "data:head"}
	expired := &pb.Edge{Tail: "tail", Head: "head", Weight: 1, Expiration: timestamppb.New(time.Now().Add(-time.Minute))}
	if got, err := sender.Public().PutEdge(ctx, &pb.PutEdgeRequest{Edge: expired}); err != nil || got.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_EXPIRED {
		t.Fatalf("donor Edge D3 = %v/%v", got, err)
	}
	frames := new(snapshotFrameSink)
	if err := donor.Replication().Snapshot(ctx, &pb.SnapshotRequest{
		NamespaceFormat: keyspace.Version, RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
	}, frames); err != nil {
		t.Fatal(err)
	}
	scratch, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	old, err := receiver.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	probe := &initialSnapshotTargetProbe{Executor: receiver.Executor()}
	installer := replication.NewStoredGraphOnlySnapshotInstaller(receiver.Executor(), receiver.graph, probe,
		replication.GraphSnapshotSpoolConfig{Directory: scratch, MaxDiskBytes: 8 << 20, MaxFrameBytes: 1 << 20})
	result, err := installer.Install(ctx, &initialSnapshotTestStream{frames: frames.frames})
	if err != nil || !probe.installed || result.Graph.EdgeCausalBarriers != 1 {
		t.Fatalf("direct namespaced Snapshot = %+v/%v installed=%t", result, err, probe.installed)
	}
	if _, err := receiver.graph.SnapshotCausalBarriersContext(ctx); !errors.Is(err, graphcache.ErrSnapshotRequiresStoredRows) {
		t.Fatalf("selected Edge D3 lost durable ownership: %v", err)
	}
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	if floor, err := rows.ReadEdgeCausalFloors(ctx, old.Rows(), pair); err != nil || floor != (graphstore.EdgeCausalFloors{}) {
		t.Fatalf("old pinned cut changed its Edge floors: %+v/%v", floor, err)
	}
	first, err := receiver.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.Close() }()
	if floor, err := rows.ReadEdgeCausalFloors(ctx, first.Rows(), pair); err != nil || floor.Barrier.NodeID != donor.NodeID() {
		t.Fatalf("selected Edge floor = %+v/%v", floor, err)
	}

	expired.Tail, expired.Head = expired.Head, expired.Tail
	if got, err := sender.Public().PutEdge(ctx, &pb.PutEdgeRequest{Edge: expired}); err != nil || got.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_EXPIRED {
		t.Fatalf("second donor Edge D3 = %v/%v", got, err)
	}
	frames = new(snapshotFrameSink)
	if err := donor.Replication().Snapshot(ctx, &pb.SnapshotRequest{
		NamespaceFormat: keyspace.Version, RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
	}, frames); err != nil {
		t.Fatal(err)
	}
	var vertices []int
	for index, frame := range frames.frames {
		if frame.GetVertex() != nil {
			vertices = append(vertices, index)
		}
	}
	if len(vertices) != 2 {
		t.Fatalf("Snapshot should have two Vertex frames, found %d", len(vertices))
	}
	// The original wire order is replayed against the certified hidden cut.
	i, j := vertices[0], vertices[1]
	frames.frames[i], frames.frames[j] = frames.frames[j], frames.frames[i]
	probe.installed = false
	if _, err := installer.Install(ctx, &initialSnapshotTestStream{frames: frames.frames}); !errors.Is(err, graphstore.ErrSnapshotReclaimPending) || probe.installed {
		t.Fatalf("unordered replacement while the prior generation is pinned: installed=%t, err=%v", probe.installed, err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	result, err = installer.Install(ctx, &initialSnapshotTestStream{frames: frames.frames})
	if err != nil || !probe.installed || result.Graph.EdgeCausalBarriers != 2 {
		t.Fatalf("unordered Snapshot = %+v/%v installed=%t", result, err, probe.installed)
	}
	if _, err := receiver.graph.SnapshotCausalBarriersContext(ctx); !errors.Is(err, graphcache.ErrSnapshotRequiresStoredRows) {
		t.Fatalf("replayed Edge D3 lost durable ownership: %v", err)
	}
	reversed := graphstore.EdgeKey[string]{Tail: pair.Head, Head: pair.Tail}
	if floor, err := rows.ReadEdgeCausalFloors(ctx, first.Rows(), reversed); err != nil || floor != (graphstore.EdgeCausalFloors{}) {
		t.Fatalf("replay changed the first selector's pinned Edge floors: %+v/%v", floor, err)
	}
	if err := receiver.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		floor, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), reversed)
		if err != nil || floor.Barrier.NodeID != donor.NodeID() {
			t.Fatalf("replayed Edge floor = %+v/%v", floor, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestTarpNamespacedGraphOnlyReplaysUnorderedVerticesOverDurableEdges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		dir := t.TempDir()
		receiver := openDurableD3SnapshotTestRuntime(t, dir, 2)
		finite := timestamppb.New(time.Now().Add(time.Hour))
		putVertices := func(rt *ServingRuntime, value string) {
			t.Helper()
			if _, err := rt.Executor().Public().PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
				{Key: "head", Value: &pb.Vertex_String_{String_: value}},
				{Key: "tail", Value: &pb.Vertex_String_{String_: value}, Expiration: finite},
			}}); err != nil {
				t.Fatal(err)
			}
		}
		putVertices(receiver, "original")
		if _, err := receiver.Executor().Public().PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{
			Tail: "tail", Head: "head", Weight: 3,
		}}); err != nil {
			t.Fatal(err)
		}
		if err := receiver.Close(); err != nil {
			t.Fatal(err)
		}
		receiver = openDurableD3SnapshotTestRuntime(t, dir, 2)
		if !receiver.graph.UsesSettledUnprojectedEdgeHeaders() || receiver.graph.EdgeCount() != 1 || len(receiver.graph.SnapshotVertices()) != 0 {
			t.Fatal("receiver lacks a certified live durable Edge seed")
		}
		old, err := receiver.GraphStore().Read()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = old.Close() }()

		time.Sleep(time.Second)
		donor := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 1)
		putVertices(donor, "incoming")
		sink := new(snapshotFrameSink)
		if err := donor.Replication().Snapshot(ctx, &pb.SnapshotRequest{
			NamespaceFormat: keyspace.Version, RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
		}, sink); err != nil {
			t.Fatal(err)
		}
		frames := slices.Clone(sink.frames)
		if len(frames) != 4 || frames[1].GetVertex().GetVertex().GetKey() != "data:head" ||
			frames[2].GetVertex().GetVertex().GetKey() != "data:tail" || frames[3].GetFooter().GetEdgeCount() != 0 {
			t.Fatalf("expected a Vertex-only body, got %v", frames)
		}
		frames[1], frames[2] = frames[2], frames[1]
		last := proto.CloneOf(frames[1])
		last.GetVertex().GetVertex().Value = &pb.Vertex_String_{String_: "last at same HLC"}
		frames[3] = proto.CloneOf(frames[3])
		frames[3].GetFooter().VertexCount++
		frames = slices.Insert(frames, 3, last)

		scratch, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(scratch, 0700); err != nil {
			t.Fatal(err)
		}
		executor := receiver.Executor()
		raw := &sparseLegacySnapshotReceiver{Executor: executor, onBegin: func() {
			t.Fatal("certified Vertex-only image entered live replay")
		}}
		probe := &initialSnapshotTargetProbe{Executor: executor}
		installer := replication.NewStoredGraphOnlySnapshotInstaller(raw, receiver.graph, probe,
			replication.GraphSnapshotSpoolConfig{Directory: scratch, MaxDiskBytes: 8 << 20, MaxFrameBytes: 1 << 20})
		result, err := installer.Install(ctx, &initialSnapshotTestStream{frames: frames})
		if err != nil || !probe.installed || result.Graph != (replication.SnapshotGraphCounts{Vertices: 3}) {
			t.Fatalf("Vertex-only Snapshot = %+v/%v installed=%t", result, err, probe.installed)
		}
		rows, err := diskRows()
		if err != nil {
			t.Fatal(err)
		}
		pair := graphstore.EdgeKey[string]{Tail: "data:tail", Head: "data:head"}
		check := func(view *graphstore.ReadView, tail, head string) error {
			t.Helper()
			for _, want := range []struct{ key, value string }{{pair.Tail, tail}, {pair.Head, head}} {
				vertex, found, err := rows.GetVertex(view.Snapshot, view.Generation, want.key)
				if err != nil || !found || vertex.Value.GetString_() != want.value || want.key == pair.Tail && !vertex.Expiration.Equal(finite.AsTime()) {
					t.Fatalf("Vertex %q = %+v/%t/%v, want %q", want.key, vertex, found, err, want.value)
				}
			}
			edge, found, err := rows.GetEdge(view.Snapshot, view.Generation, pair)
			if err != nil || !found {
				t.Fatalf("receiver Edge = %+v/%t/%v", edge, found, err)
			}
			reset, found, err := rows.GetSource(view.Snapshot, view.Generation, pair, graphstore.SourceID{})
			if err != nil || !found || reset.Weight != 3 || reset.HLC != edge.HLC || edge.HLC.NodeID != receiver.NodeID() {
				t.Fatalf("receiver Edge reset = %+v/%t/%v, want unchanged weight and HLC", reset, found, err)
			}
			return rows.CheckIncomingEdge(view.Snapshot, view.Generation, pair)
		}
		if err := check(old, "original", "original"); err != nil {
			t.Fatal(err)
		}
		if err := receiver.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			if view.Generation == old.Generation || !receiver.graph.UsesSettledUnprojectedEdgeHeaders() || receiver.graph.EdgeCount() != 1 || len(receiver.graph.SnapshotVertices()) != 0 {
				t.Fatal("hidden replay did not select the certified replacement topology")
			}
			return check(view, "last at same HLC", "incoming")
		}); err != nil {
			t.Fatal(err)
		}
	})
}

func TestTarpNamespacedGraphOnlyReplaysUnorderedPayloadInHiddenGeneration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		donor := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 1)
		receiver := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 2)
		put := func(rt *ServingRuntime, value string, weight float32) {
			t.Helper()
			if _, err := rt.Executor().Public().PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
				{Key: "tail", Value: &pb.Vertex_String_{String_: value}},
				{Key: "head", Value: &pb.Vertex_String_{String_: value}},
				{Key: "other", Value: &pb.Vertex_String_{String_: "unchanged"}},
			}}); err != nil {
				t.Fatal(err)
			}
			if _, err := rt.Executor().Public().PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{
				Tail: "tail", Head: "head", Weight: weight,
			}}); err != nil {
				t.Fatal(err)
			}
		}
		put(receiver, "original", 3)
		time.Sleep(time.Second)
		put(donor, "incoming", 7)
		old, err := receiver.GraphStore().Read()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = old.Close() }()
		sink := new(snapshotFrameSink)
		if err := donor.Replication().Snapshot(ctx, &pb.SnapshotRequest{
			NamespaceFormat: keyspace.Version, RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
		}, sink); err != nil {
			t.Fatal(err)
		}
		frames := slices.Clone(sink.frames)
		head := slices.IndexFunc(frames, func(frame *pb.SnapshotResponse) bool {
			return frame.GetVertex().GetVertex().GetKey() == "data:head"
		})
		tail := slices.IndexFunc(frames, func(frame *pb.SnapshotResponse) bool {
			return frame.GetVertex().GetVertex().GetKey() == "data:tail"
		})
		if head < 0 || head >= tail || !frames[tail+1].GetEdge().GetNoEndpointCreation() {
			t.Fatalf("unexpected ordered Snapshot body: %v", frames)
		}
		stale := proto.CloneOf(frames[tail])
		stale.GetVertex().GetHlc().WallNs = 1
		stale.GetVertex().GetVertex().Value = &pb.Vertex_String_{String_: "superseded"}
		frames[head], frames[tail] = frames[tail], frames[head]
		frames = slices.Insert(frames, tail+1, stale)
		frames[len(frames)-1] = proto.CloneOf(frames[len(frames)-1])
		frames[len(frames)-1].GetFooter().VertexCount++

		scratch, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(scratch, 0700); err != nil {
			t.Fatal(err)
		}
		executor := receiver.Executor()
		raw := &sparseLegacySnapshotReceiver{Executor: executor, onBegin: func() {
			t.Fatal("qualified wire-order payload entered live replay")
		}}
		probe := &initialSnapshotTargetProbe{Executor: executor}
		installer := replication.NewStoredGraphOnlySnapshotInstaller(raw, receiver.graph, probe,
			replication.GraphSnapshotSpoolConfig{Directory: scratch, MaxDiskBytes: 8 << 20, MaxFrameBytes: 1 << 20})
		got, err := installer.Install(ctx, &initialSnapshotTestStream{frames: frames})
		if err != nil || !probe.installed || got.Graph.Edges != 1 || got.Graph.Vertices != 4 {
			t.Fatalf("wire-order Snapshot = %+v/%v detached=%t", got, err, probe.installed)
		}
		rows, err := diskRows()
		if err != nil {
			t.Fatal(err)
		}
		edge := graphstore.EdgeKey[string]{Tail: "data:tail", Head: "data:head"}
		if before, present, err := rows.GetSource(old.Snapshot, old.Generation, edge, graphstore.SourceID{}); err != nil || !present || before.Weight != 3 {
			t.Fatalf("old pin lost its reset = %+v/%t/%v", before, present, err)
		}
		if err := receiver.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			if view.Generation == old.Generation {
				t.Fatal("wire-order replay did not use a hidden generation")
			}
			row, present, err := rows.GetSource(view.Snapshot, view.Generation, edge, graphstore.SourceID{})
			if err != nil || !present || row.Weight != 7 || row.HLC.NodeID != donor.NodeID() {
				t.Fatalf("selected receiver reset = %+v/%t/%v", row, present, err)
			}
			vertex, present, err := rows.GetVertex(view.Snapshot, view.Generation, edge.Tail)
			if err != nil || !present || vertex.Value.GetString_() != "incoming" {
				t.Fatalf("stale wire frame replaced the winning Vertex = %+v/%t/%v", vertex, present, err)
			}
			return view.Rows().VerifyGraphMetadata(ctx)
		}); err != nil {
			t.Fatal(err)
		}
		if executor.SnapshotRepairRequired() || requireCommittedOriginSequence(t, executor, donor.NodeID()) != requireCommittedOriginSequence(t, donor.Executor(), donor.NodeID()) {
			t.Fatal("wire-order selection failed to publish its donor frontier")
		}
		frames = slices.Clone(sink.frames)
		frames[0] = proto.CloneOf(frames[0])
		frames[0].GetHeader().Format = pb.SnapshotFormat_SNAPSHOT_FORMAT_UNSPECIFIED
		probe.installed = false
		if _, err := installer.Install(ctx, &initialSnapshotTestStream{frames: frames}); connect.CodeOf(err) != connect.CodeFailedPrecondition || probe.installed {
			t.Fatalf("missing format reached selection: %v/%t", err, probe.installed)
		}
	})
}

func TestTarpNamespacedGraphOnlySnapshotRecertifiesNormalizedSeed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		runtime := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 2)
		receiver, db := runtime.Executor().WithTombstoneTTL(time.Hour), runtime.GraphStore()
		deadline := time.Now().Add(time.Minute)
		if _, err := receiver.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
			Key: "expires", Value: &pb.Vertex_String_{String_: "original"}, Expiration: timestamppb.New(deadline),
		}}); err != nil {
			t.Fatal(err)
		}
		rows, err := diskRows()
		if err != nil {
			t.Fatal(err)
		}
		sourceID := hlc.NodeID{1}
		cutoff := hlc.Timestamp{WallNs: time.Now().UnixNano(), NodeID: sourceID}
		header := &pb.SnapshotHeader{
			NamespaceFormat:    keyspace.Version,
			CutoffSeqPerOrigin: map[string]uint64{hex.EncodeToString(sourceID[:]): 1},
			CutoffHlc:          prototime.EncodeHLC(cutoff),
		}
		initial := &initialTarpGraphSnapshot{
			rows: rows, header: header, seededMerge: true, edgeSourceDeadline: deadline,
		}
		if err := initial.certifyColdBase(ctx, db, runtime.graph); err != nil || initial.coldBase == nil {
			t.Fatalf("preliminary cold certificate = %v/%v", initial.coldBase, err)
		}
		advanceSnapshotTestServiceRevision(t, db)
		old, err := db.Read()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = old.Close() }()
		if initial.coldBase.Matches(old) {
			t.Fatal("the preliminary certificate must be stale before the reservation")
		}
		key := "data:expires"
		original, found, err := rows.GetVertex(old.Snapshot, old.Generation, key)
		if err != nil || !found || !original.Expiration.Equal(deadline) {
			t.Fatalf("original finite Vertex = %+v/%t/%v", original, found, err)
		}

		time.Sleep(time.Until(deadline))
		finish, err := receiver.beginSnapshotInstallChecked(ctx, func() error { return nil }, initial)
		if err != nil || initial.vertexMerge == nil {
			t.Fatalf("reserve normalized seeded Snapshot: %v", err)
		}
		defer func() { _ = finish(false) }()
		defer initial.target.Abort()
		defer func() { _ = initial.vertexMerge.Close() }()
		if err := initial.vertexMerge.Seed(runtime.graph); err != nil {
			t.Fatal(err)
		}
		if err := initial.vertexMerge.Vertex(graphcache.SnapshotVertex[string, *pb.Vertex]{
			Key: "data:imported", Value: &pb.Vertex{Key: "data:imported"}, HLC: cutoff,
		}); err != nil {
			t.Fatal(err)
		}
		pair := graphcache.EdgeKey[string]{Tail: "data:expires", Head: "data:imported"}
		if err := initial.vertexMerge.Edge(pair, true, func(emit func(graphcache.SnapshotContribution) error) error {
			return emit(graphcache.SnapshotContribution{HLC: cutoff, Expiration: deadline, Weight: 1})
		}); err != nil {
			t.Fatal(err)
		}
		if err := initial.vertexMerge.Finish(); err != nil {
			t.Fatal(err)
		}
		if err := receiver.ApplySnapshotWatermarks(header.GetCutoffSeqPerOrigin(), cutoff); err != nil {
			t.Fatal(err)
		}
		if err := finish(true); err != nil {
			t.Fatal(err)
		}
		if initial.graph != nil || !initial.coldBase.Matches(old) ||
			requireCommittedOriginSequence(t, receiver, sourceID) != 1 || receiver.SnapshotRepairRequired() {
			t.Fatalf("normalized native seed did not use the selected cut: detached=%t seq=%d", initial.graph != nil, requireCommittedOriginSequence(t, receiver, sourceID))
		}
		if _, err := runtime.graph.SnapshotCausalBarriersContext(ctx); !errors.Is(err, graphcache.ErrSnapshotRequiresStoredRows) {
			t.Fatalf("normalized selected Edge D3 lost durable ownership: %v", err)
		}
		barrier := graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: key}
		edge := graphstore.EdgeKey[string](pair)
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			if _, found, err := rows.GetVertex(view.Snapshot, view.Generation, key); err != nil || found {
				t.Fatalf("expired seed Vertex survived selection: %t/%v", found, err)
			}
			if floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, barrier); err != nil || !found || floor.HLC != original.HLC {
				t.Fatalf("normalized Vertex barrier = %+v/%t/%v", floor, found, err)
			}
			if floor, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), edge); err != nil || floor.Barrier != cutoff {
				t.Fatalf("normalized Edge barrier = %+v/%v", floor, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if got, found, err := rows.GetVertex(old.Snapshot, old.Generation, key); err != nil || !found || !proto.Equal(got.Value, original.Value) || !got.Expiration.Equal(deadline) {
			t.Fatalf("old pin changed during normalization: %+v/%t/%v", got, found, err)
		}
		if prior, err := rows.ReadEdgeCausalFloors(ctx, old.Rows(), edge); err != nil || prior != (graphstore.EdgeCausalFloors{}) {
			t.Fatalf("old pinned Edge cut changed: %+v/%v", prior, err)
		}
	})
}

type snapshotSeedPinContext struct {
	context.Context
	onCheck func()
}

func (c snapshotSeedPinContext) Err() error {
	c.onCheck()
	return c.Context.Err()
}

func TestTarpNamespacedGraphOnlySnapshotRecertifiesAfterPublicationDrift(t *testing.T) {
	for _, tc := range []struct {
		name        string
		floor       bool
		missInitial bool
		drifts      int
	}{
		{name: "Edge floor recaptured", floor: true, drifts: 1},
		{name: "Edge floor refuses second drift", floor: true, drifts: 2},
		{name: "Edge floor recaptured after initial proof misses", floor: true, missInitial: true, drifts: 1},
		{name: "Edge floor refuses drift after initial proof misses", floor: true, missInitial: true, drifts: 2},
		{name: "finite Vertex recaptured", drifts: 1},
		{name: "finite Vertex refuses second drift", drifts: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			donor := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 1)
			target := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 2)
			receiver := target.Executor()
			if reply, err := receiver.Public().PutEdge(ctx, &pb.PutEdgeRequest{
				Edge: &pb.Edge{Tail: "keep", Head: "connected", Weight: 7},
			}); err != nil || reply.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
				t.Fatalf("populate receiver: %v/%v", reply, err)
			}
			if !target.graph.UsesSettledUnprojectedEdgeHeaders() || target.graph.ResidentEdgeCount() != 0 {
				t.Fatal("receiver lacks a certified durable Edge")
			}
			imported := &pb.Vertex{Key: "incoming", Value: &pb.Vertex_String_{String_: "sealed"}, Expiration: timestamppb.New(time.Now().Add(time.Hour))}
			if tc.floor {
				if reply, err := donor.Executor().Public().PutEdge(ctx, &pb.PutEdgeRequest{
					Edge: &pb.Edge{Tail: "floor", Head: "only", Weight: 1, Expiration: timestamppb.New(time.Now().Add(-time.Minute))},
				}); err != nil || reply.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_EXPIRED {
					t.Fatalf("populate donor floor: %v/%v", reply, err)
				}
			} else if reply, err := donor.Executor().Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: imported}); err != nil ||
				reply.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
				t.Fatalf("populate donor Vertex: %v/%v", reply, err)
			}
			sink := new(snapshotFrameSink)
			if err := donor.Replication().Snapshot(ctx, &pb.SnapshotRequest{
				NamespaceFormat: keyspace.Version, RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
			}, sink); err != nil {
				t.Fatal(err)
			}
			if len(sink.frames) != 3 {
				t.Fatalf("producer did not emit a single native effect: %v", sink.frames)
			}
			wireFloor := sink.frames[1].GetEdgeCausalBarrier()
			want := replication.SnapshotGraphCounts{Vertices: 1}
			if tc.floor {
				want = replication.SnapshotGraphCounts{EdgeCausalBarriers: 1}
			}
			if tc.floor != (wireFloor != nil) || !tc.floor && sink.frames[1].GetVertex() == nil {
				t.Fatalf("producer emitted the wrong Snapshot effect: %v", sink.frames[1])
			}
			db := target.GraphStore()
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = old.Close() }()
			// The request sample follows its cold census and precedes the
			// publication gate. A Service commit advances the healthy cut.
			receiver.WithHotPathMetrics(&testPublicationObserver{})
			drifts, samples := 0, 0
			receiver.publicationClock = func() time.Time {
				if receiver.publicationWaiting.count("snapshot") != 0 && drifts < tc.drifts {
					samples++
					if samples%2 == 1 && (!tc.missInitial || samples > 2) {
						advanceSnapshotTestServiceRevision(t, db)
						drifts++
					}
				}
				return time.Now()
			}
			scratch, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(scratch, 0700); err != nil {
				t.Fatal(err)
			}
			var rebuilds int
			if tc.missInitial {
				receiver.WithLogger(slog.New(selectedGraphOnlySnapshotTestHandler{
					Handler: slog.Default().Handler(), selected: func() { rebuilds++ },
				}))
			}
			probe := &initialSnapshotTargetProbe{Executor: receiver}
			installer := replication.NewStoredGraphOnlySnapshotInstaller(receiver, target.graph, probe,
				replication.GraphSnapshotSpoolConfig{Directory: scratch, MaxDiskBytes: 1 << 20, MaxFrameBytes: 64 << 10})
			installCtx := ctx
			if tc.missInitial {
				pins := db.StorageObservation().GraphReadViews
				installCtx = snapshotSeedPinContext{Context: ctx, onCheck: func() {
					// The first new pin belongs to the cold census. Advance the
					// active cut before it can certify that pinned revision.
					if drifts == 0 && db.StorageObservation().GraphReadViews > pins {
						advanceSnapshotTestServiceRevision(t, db)
						drifts++
					}
				}}
			}
			install := func() (replication.SnapshotInstallResult, error) {
				return installer.Install(installCtx, &initialSnapshotTestStream{frames: sink.frames})
			}
			outcome, err := install()
			if drifts != tc.drifts {
				t.Fatalf("advanced %d healthy cuts, want %d, install = %+v/%v", drifts, tc.drifts, outcome, err)
			}
			if tc.drifts == 2 {
				if connect.CodeOf(err) != connect.CodeOf(publicationGapError()) || probe.installed || rebuilds != 0 || receiver.SnapshotRepairRequired() ||
					db.CommittedRevision() != old.Revision+2 || requireCommittedOriginSequence(t, receiver, donor.NodeID()) != 0 {
					t.Fatalf("second stale reservation was not a temporary refusal: %+v/%v", outcome, err)
				}
				if entries, err := os.ReadDir(scratch); err != nil || len(entries) != 1 || entries[0].Name() != ".lantern-snapshot-owner" {
					t.Fatalf("refused Snapshot held scratch: %v/%v", entries, err)
				}
				outcome, err = install()
			}
			if err != nil || !probe.installed || outcome.Graph != want ||
				receiver.SnapshotRepairRequired() || requireCommittedOriginSequence(t, receiver, donor.NodeID()) != 1 {
				t.Fatalf("never selected the sealed body on its certified cut: direct=%t %+v/%v", probe.installed, outcome, err)
			}
			if tc.missInitial && rebuilds != 1 {
				t.Fatalf("expected exactly one selected storage rebuild after a missing certificate, got %d", rebuilds)
			}
			rows, err := diskRows()
			if err != nil {
				t.Fatal(err)
			}
			if tc.floor {
				pair := graphstore.EdgeKey[string]{Tail: wireFloor.GetTail(), Head: wireFloor.GetHead()}
				if prior, err := rows.ReadEdgeCausalFloors(ctx, old.Rows(), pair); err != nil || prior != (graphstore.EdgeCausalFloors{}) {
					t.Fatalf("old pin changed: %+v/%v", prior, err)
				}
				if err := db.WithReadView(func(view *graphstore.ReadView) error {
					got, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), pair)
					if err != nil || got.Barrier != hlcFromProto(wireFloor.GetHlc()) || view.Lineage() == old.Lineage() {
						t.Fatalf("selected floor/cut: %+v/%v", got, err)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, found, err := rows.GetVertex(old.Snapshot, old.Generation, "data:incoming"); err != nil || found {
					t.Fatalf("old pin changed: %t/%v", found, err)
				}
				if got, err := receiver.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: imported.GetKey()}); err != nil ||
					!proto.Equal(got.GetVertex(), imported) {
					t.Fatalf("selected finite Vertex: %v/%v", got, err)
				}
			}
			if edge, err := receiver.Public().GetEdge(ctx, &pb.GetEdgeRequest{Tail: "keep", Head: "connected"}); err != nil ||
				edge.GetEdge().GetWeight() != 7 || !target.graph.UsesSettledUnprojectedEdgeHeaders() ||
				target.graph.ResidentEdgeCount() != 0 || len(target.graph.SnapshotVertices()) != 0 {
				t.Fatalf("install changed receiver topology: %v/%v", edge, err)
			}
		})
	}
}

func leaveAbandonedManagedSnapshot(t *testing.T, db *graphstore.DB) {
	t.Helper()
	target, err := db.BeginSnapshotGenerationContext(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if err := target.Apply(func(gen uint64, w graphstore.Writer) error {
		for i := range 257 {
			key := fmt.Appendf(append(graphstore.ServicePrefix(gen), 1), "/abandoned/%03d", i)
			w.Put(key, []byte("unselected"))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestTarpNamespacedSnapshotRetriesUntouchedDetachedCutAfterCancellation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		touched bool
		search  bool
		debt    bool
	}{
		{name: "untouched active cut"},
		{name: "changed active cut", touched: true},
		{name: "Search waits for Snapshot publication", search: true},
		{name: "definite managed reservation refusal", debt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			donor := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 1)
			target := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 2)
			receiver, db := target.Executor(), target.GraphStore()
			const tail, head = "kept", "connected"
			if _, err := receiver.Public().PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: tail, Head: head, Weight: 7}}); err != nil {
				t.Fatal(err)
			}
			if !target.graph.UsesSettledUnprojectedEdgeHeaders() || target.graph.ResidentEdgeCount() != 0 {
				t.Fatal("receiver must have a populated durable topology and no resident Edge bucket")
			}
			if resp, err := donor.Executor().Public().PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{
				Tail: "floor", Head: "only", Weight: 3, Expiration: timestamppb.New(time.Now().Add(-time.Minute)),
			}}); err != nil || resp.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_EXPIRED {
				t.Fatalf("prepare donor Edge floor: %v/%v", resp, err)
			}
			sink := new(snapshotFrameSink)
			if err := donor.Replication().Snapshot(ctx, &pb.SnapshotRequest{
				NamespaceFormat: keyspace.Version, RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
			}, sink); err != nil {
				t.Fatal(err)
			}
			if len(sink.frames) != 3 || sink.frames[1].GetEdgeCausalBarrier() == nil {
				t.Fatalf("wanted a native floor-only Snapshot: %v", sink.frames)
			}
			incoming := sink.frames[1].GetEdgeCausalBarrier()
			var worker *tarpSearchRefresh
			var covered tarpSearchBaseRef
			if tc.search {
				derived, err := tarpstorage.OpenSearch(ctx, t.TempDir(), searchStorageOptions(t))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = derived.Close() })
				config := tarpSearchStartup{
					corpus: "vertices", fingerprint: "detached retry",
					project:  func(_ string, vertex *pb.Vertex) search.Document { return search.Text(vertex.GetString_()) },
					analyzer: search.NewScriptAwareAnalyzer(), scorer: search.DefaultLexicalScorer(),
					maxChangeBytes: searchJournalMaxBytes, maxChangeKeys: searchJournalMaxKeys,
				}
				if err := target.startOwnedDiskSearch(ctx, derived, config, time.Hour, 10*time.Second); err != nil {
					t.Fatal(err)
				}
				worker = target.tarp.searchRefresh
				put := func(key, value string) {
					t.Helper()
					if _, err := receiver.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
						Key: key, Value: &pb.Vertex_String_{String_: value},
					}}); err != nil {
						t.Fatal(err)
					}
				}
				put("covered", "coveredword")
				covered, _, err = target.tarp.diskSearch.advance(ctx, db, derived, worker.active, config.analyzer, config.scorer, search.Budget{})
				if err != nil || covered.ID == 0 || covered.Source.Sequence == 0 {
					t.Fatalf("prepare a covered journal awaiting reclaim: %+v/%v", covered, err)
				}
				put("pending", "pendingword")
			}
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = old.Close() }()
			beforeRelay, err := target.tarp.readCut(old.Snapshot, old.Generation)
			if err != nil {
				t.Fatal(err)
			}
			localSeq := requireCommittedOriginSequence(t, receiver, target.NodeID())
			scratch, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(scratch, 0700); err != nil {
				t.Fatal(err)
			}
			probe := &initialSnapshotTargetProbe{Executor: receiver}
			installer := replication.NewStoredGraphOnlySnapshotInstaller(receiver, target.graph, probe,
				replication.GraphSnapshotSpoolConfig{Directory: scratch, MaxDiskBytes: 1 << 20, MaxFrameBytes: 64 << 10})
			install := func(ctx context.Context) (replication.SnapshotInstallResult, error) {
				return installer.Install(ctx, &initialSnapshotTestStream{frames: sink.frames})
			}
			if tc.debt {
				leaveAbandonedManagedSnapshot(t, db)
				if _, err := install(ctx); !errors.Is(err, graphstore.ErrSnapshotReclaimPending) || probe.installed ||
					receiver.SnapshotRepairRequired() || receiver.activeSnapshotInstall.Load() != nil || db.CommittedRevision() != old.Revision {
					t.Fatalf("managed detached reservation refusal changed the active cut: %v", err)
				}
			} else {
				cancelCtx, cancel := context.WithCancel(ctx)
				defer cancel()
				interrupted := false
				_, err = install(snapshotSeedPinContext{Context: cancelCtx, onCheck: func() {
					if !interrupted && receiver.activeSnapshotInstall.Load() != nil {
						interrupted = true
						cancel()
					}
				}})
				if !errors.Is(err, context.Canceled) || !interrupted || probe.installed || !receiver.SnapshotRepairRequired() ||
					!receiver.snapshotDetachedStaging || receiver.snapshotGenerationAttempted || receiver.activeSnapshotInstall.Load() != nil {
					t.Fatalf("expected a cancelled detached attempt before the selector: %t/%t/%v", interrupted, probe.installed, err)
				}
			}
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				relay, err := target.tarp.readCut(view.Snapshot, view.Generation)
				if err != nil || relay != beforeRelay || view.Revision != old.Revision || view.Lineage() != old.Lineage() {
					t.Fatalf("refused attempt changed the active Graph/relay cut: %+v/%v", relay, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if requireCommittedOriginSequence(t, receiver, target.NodeID()) != localSeq || requireCommittedOriginSequence(t, receiver, donor.NodeID()) != 0 {
				t.Fatal("refused attempt changed the acknowledged Origin progress")
			}
			if worker != nil {
				reader := target.tarp.diskSearch
				if err := reader.reclaimChanges(ctx, db, covered); !errors.Is(err, errTarpSearchGraphCommitDeferred) || db.CommittedRevision() != old.Revision {
					t.Fatalf("covered journal reclaimed across a detached Snapshot fault: old=%d current=%d err=%v", old.Revision, db.CommittedRevision(), err)
				}
				published, retry, err := reader.advance(ctx, db, worker.derived.Load(), worker.active, worker.config.analyzer, worker.config.scorer, search.Budget{})
				if !errors.Is(err, errTarpSearchGraphCommitDeferred) || retry == nil || published.ID != 0 || db.CommittedRevision() != old.Revision {
					t.Fatalf("Search selector crossed the detached Snapshot fault: published=%+v retry=%t revision=%d err=%v", published, retry != nil, db.CommittedRevision(), err)
				}
				worker.advanceRetry = retry
			}
			if tc.touched {
				advanceSnapshotTestServiceRevision(t, db)
			}
			var selected int
			receiver.WithLogger(slog.New(selectedGraphOnlySnapshotTestHandler{
				Handler: slog.Default().Handler(), selected: func() { selected++ },
			}))
			result, err := install(ctx)
			if tc.touched {
				if connect.CodeOf(err) != connect.CodeOf(publicationGapError()) || probe.installed || selected != 0 ||
					!receiver.SnapshotRepairRequired() || db.CommittedRevision() != old.Revision+1 ||
					requireCommittedOriginSequence(t, receiver, donor.NodeID()) != 0 {
					t.Fatalf("changed active cut escaped the detached retry gate: %+v/%v", result, err)
				}
				return
			}
			if err != nil || !probe.installed || selected != 1 || receiver.SnapshotRepairRequired() ||
				result.Graph != (replication.SnapshotGraphCounts{EdgeCausalBarriers: 1}) ||
				requireCommittedOriginSequence(t, receiver, target.NodeID()) != localSeq ||
				requireCommittedOriginSequence(t, receiver, donor.NodeID()) != 1 {
				t.Fatalf("untouched cut did not retry with a selected durable rebuild: %+v selected=%d/%v", result, selected, err)
			}
			rows, err := diskRows()
			if err != nil {
				t.Fatal(err)
			}
			pair := graphstore.EdgeKey[string]{Tail: incoming.GetTail(), Head: incoming.GetHead()}
			if before, err := rows.ReadEdgeCausalFloors(ctx, old.Rows(), pair); err != nil || before != (graphstore.EdgeCausalFloors{}) {
				t.Fatalf("the retained old cut changed: %+v/%v", before, err)
			}
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				got, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), pair)
				if err != nil || got.Barrier != hlcFromProto(incoming.GetHlc()) || view.Lineage() == old.Lineage() {
					t.Fatalf("new cut did not keep the donor floor: %+v/%v", got, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if edge, err := receiver.Public().GetEdge(ctx, &pb.GetEdgeRequest{Tail: tail, Head: head}); err != nil || edge.GetEdge().GetWeight() != 7 ||
				!target.graph.UsesSettledUnprojectedEdgeHeaders() || target.graph.ResidentEdgeCount() != 0 {
				t.Fatalf("retry changed or materialized the receiver topology: %v/%v", edge, err)
			}
			if worker != nil {
				if err := worker.refreshWithin(ctx, ctx); err != nil || worker.advanceRetry != nil {
					t.Fatalf("Search did not rebuild after the new Graph was selected: %v", err)
				}
				result, err := (searchReader{service: receiver}).Capture(ctx, query.Spec{
					Query: "pendingword", Prefix: keyspace.DataPrefix + "pending", Limit: 3, FullVertex: true,
				})
				if err != nil || result.BackendError != nil || len(result.Hits) != 1 ||
					result.Hits[0].GetKey() != keyspace.DataPrefix+"pending" || result.Hits[0].GetVertex().GetString_() != "pendingword" {
					t.Fatalf("resumed Search did not read the selected Graph: %+v/%v", result, err)
				}
			}
		})
	}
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
		initial.graph, initial.searchIndexErr, err = runtime.graph.PrepareGraphOnlyStorageSnapshotCandidate(ctx, rows, initial.target, initial.at)
		if err != nil {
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

func TestTarpNativeSnapshotSupersedesOnlyCoveredWALOnlyAdds(t *testing.T) {
	t.Run("resident", func(t *testing.T) { testTarpNativeSnapshotSupersedesOnlyCoveredWALOnlyAdds(t, false) })
	t.Run("durable topology", func(t *testing.T) { testTarpNativeSnapshotSupersedesOnlyCoveredWALOnlyAdds(t, true) })
}

func testTarpNativeSnapshotSupersedesOnlyCoveredWALOnlyAdds(t *testing.T, durable bool) {
	ctx := t.Context()
	dir := t.TempDir()
	namespace, prefix := "", ""
	if durable {
		namespace, prefix = keyspace.Version, keyspace.DataPrefix
	}
	open := func() (*ServingRuntime, *Executor) {
		if !durable {
			return newStagedGraphFirstVertexRuntime(t, dir)
		}
		rt := openDurableD3SnapshotTestRuntime(t, dir, 1)
		if !rt.graph.UsesSettledUnprojectedEdgeHeaders() || rt.graph.ResidentEdgeCount() != 0 {
			t.Fatal("GraphOnly receiver lacks its certified durable Edge projection")
		}
		return rt, rt.Executor()
	}
	runtime, receiver := open()
	key := graphstore.EdgeKey[string]{Tail: prefix + "tail", Head: prefix + "head"}
	committedID := graphcache.ContribID{0xb1}
	if _, err := receiver.AddEdge(ctx, &pb.AddEdgeRequest{
		Edge: &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: 3}, ContribId: committedID[:],
	}); err != nil {
		t.Fatal(err)
	}
	owner, unrelated, source := hlc.NodeID{0xa1}, hlc.NodeID{0xa2}, hlc.NodeID{0xa3}
	stamp := runtime.clock.Now().WallNs
	add := func(origin hlc.NodeID, id graphcache.ContribID, weight float32) *pb.Mutation {
		return &pb.Mutation{NamespaceFormat: namespace, Origin: origin[:], Seq: 1, Hlc: newHLC(stamp+1, origin), Op: &pb.MutationOp{
			NoEndpointCreation: true,
			Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
				Edge: &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: weight}, ContribId: id[:],
			}},
		}}
	}
	put := func(origin hlc.NodeID, seq uint64, vertex string) *pb.Mutation {
		return &pb.Mutation{NamespaceFormat: namespace, Origin: origin[:], Seq: seq, Hlc: newHLC(stamp+int64(seq)+2, origin), Op: &pb.MutationOp{
			Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: prefix + vertex}}},
		}}
	}
	unrelatedFuture := put(unrelated, 2, "unrelated-tail")
	coveredOriginFuture := put(owner, 3, "covered-origin-tail")
	for _, m := range []*pb.Mutation{unrelatedFuture, coveredOriginFuture} {
		if err := receiver.ApplyMutation(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	original := add(owner, committedID, 99)
	rejectedWAL := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("test: definite Add WAL rejection")}
	restore := rejectStoredAddStage(t, runtime, []graphcache.EdgeAddOutcome{{Effective: 3}}, rejectedWAL)
	err := retainPeerGraphOriginalForTest(t, receiver, original)
	restore()
	if !errors.Is(err, rejectedWAL) {
		t.Fatalf("original Add = %v, want definite WAL rejection", err)
	}
	originalPending := receiver.pendingMutations[owner][1]
	if originalPending == nil || !originalPending.applied || !originalPending.faulted {
		t.Fatalf("original Add pending state = %+v", originalPending)
	}
	effect, ok := originalPending.walOp.(*graphAddEffectEnvelope)
	if !ok || !effect.ownedRows.WALOnly() {
		t.Fatalf("original Add kept no WAL-only proof: %T", originalPending.walOp)
	}
	unrelatedPending := receiver.pendingMutations[unrelated][2]
	coveredOriginPending := receiver.pendingMutations[owner][3]
	checkTail := func() {
		t.Helper()
		for _, expected := range []struct {
			wire *pb.Mutation
			slot *pendingMutation
		}{{unrelatedFuture, unrelatedPending}, {coveredOriginFuture, coveredOriginPending}} {
			got := receiver.pendingMutations[hlc.NodeID(expected.wire.GetOrigin())][expected.wire.GetSeq()]
			if got == nil || got != expected.slot || got.applied || got.faulted || !proto.Equal(got.mutation, expected.wire) {
				t.Fatalf("unapplied tail changed across Snapshot: %+v", got)
			}
		}
	}
	old, err := runtime.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := old.Close(); err != nil {
			t.Error(err)
		}
	}()
	last, _ := runtime.log.LastSeq()
	snapshotStamp := hlc.Timestamp{WallNs: stamp + 10, NodeID: source}
	imported := prefix + "from-peer"
	vertex := graphcache.SnapshotVertex[string, *pb.Vertex]{Key: imported, Value: &pb.Vertex{Key: imported}, HLC: snapshotStamp}
	rawSnapshot := func(origin hlc.NodeID, seq uint64, cutoff hlc.Timestamp) *snapshotFrameSink {
		t.Helper()
		sink := new(snapshotFrameSink)
		cut := snapshotgraph.DetachedCut{
			NamespaceFormat: namespace, CutoffPerOrigin: map[string]uint64{hex.EncodeToString(origin[:]): seq}, CutoffHLC: cutoff, CutoffLocalSeq: 1,
			Graph: graphcache.GraphSnapshot[string, *pb.Vertex]{Vertices: []graphcache.SnapshotVertex[string, *pb.Vertex]{vertex}},
		}
		if err := snapshotgraph.SendDetached(ctx, cut, pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, sink.Send); err != nil {
			t.Fatal(err)
		}
		return sink
	}
	scratch, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	spool := replication.GraphSnapshotSpoolConfig{Directory: scratch, MaxDiskBytes: 8 << 20, MaxFrameBytes: 1 << 20}
	probe := &initialSnapshotTargetProbe{Executor: receiver}
	installer := replication.NewStoredGraphOnlySnapshotInstaller(receiver, runtime.graph, probe, spool)
	for _, input := range []*snapshotFrameSink{rawSnapshot(owner, 0, snapshotStamp), rawSnapshot(owner, 1, hlc.Timestamp{WallNs: stamp, NodeID: source})} {
		if _, err := installer.Install(ctx, &initialSnapshotTestStream{frames: input.frames}); connect.CodeOf(err) != connect.CodeFailedPrecondition ||
			probe.installed || receiver.SnapshotRepairRequired() {
			t.Fatalf("uncovered WAL-only fault admitted: direct=%t err=%v repair=%t", probe.installed, err, receiver.SnapshotRepairRequired())
		}
	}

	// Refuse the exact final selector after the hidden image, origin rows
	// and relay boundary are staged. The existing repair row must survive.
	sink := rawSnapshot(owner, 1, snapshotStamp)
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	initial := &initialTarpGraphSnapshot{rows: rows, seededMerge: true, header: sink.frames[0].GetHeader()}
	if err := initial.certifyColdBase(ctx, runtime.GraphStore(), runtime.graph); err != nil {
		t.Fatal(err)
	}
	revoked := errors.New("test: Snapshot final authority revoked")
	finish, err := receiver.beginSnapshotInstallChecked(ctx, func() error {
		if receiver.snapshotGenerationAttempted {
			return revoked
		}
		return nil
	}, initial)
	if err != nil {
		t.Fatal(err)
	}
	defer initial.target.Abort()
	if initial.vertexMerge == nil {
		t.Fatal("expected a seeded detached merge")
	}
	defer func() {
		if err := initial.vertexMerge.Close(); err != nil {
			t.Error(err)
		}
	}()
	defer func() { _ = finish(false) }()
	if err := initial.vertexMerge.Seed(runtime.graph); err != nil {
		t.Fatal(err)
	}
	if err := initial.vertexMerge.Vertex(vertex); err != nil {
		t.Fatal(err)
	}
	if err := initial.vertexMerge.Finish(); err != nil {
		t.Fatal(err)
	}
	if err := receiver.ApplySnapshotWatermarks(initial.header.GetCutoffSeqPerOrigin(), snapshotStamp); err != nil {
		t.Fatal(err)
	}
	err = finish(true)
	if initial.graph != nil {
		t.Fatalf("covered WAL-only Add built a detached Graph before the marker: %d resident Edges, selection %v", initial.graph.ResidentEdgeCount(), err)
	}
	if !errors.Is(err, revoked) {
		t.Fatalf("first selection = %v, want authority rejection", err)
	}
	if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		if view.Generation != old.Generation || view.Revision != old.Revision {
			t.Fatalf("failed selection changed the physical cut from %d/%d to %d/%d", old.Generation, old.Revision, view.Generation, view.Revision)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got, _ := runtime.log.LastSeq(); got != last || requireCommittedOriginSequence(t, receiver, owner) != 0 ||
		receiver.pendingMutations[owner][1] != originalPending || receiver.publicationFaultCount != 2 {
		t.Fatalf("failed selection changed owner, relay, or fault: tip=%d owner=%d faults=%d", got, requireCommittedOriginSequence(t, receiver, owner), receiver.publicationFaultCount)
	}
	checkTail()

	var events bytes.Buffer
	receiver.WithLogger(slog.New(slog.NewTextHandler(&events, nil)))
	if !durable {
		receiver.origins.mu.Lock()
		receiver.origins.m[owner] = originRow{seq: ^uint64(0), hlc: snapshotStamp}
		receiver.origins.mu.Unlock()
	}
	if result, err := installer.Install(ctx, &initialSnapshotTestStream{frames: sink.frames}); err != nil ||
		!probe.installed || result.Graph.Vertices != 1 {
		t.Fatalf("same-runtime sealed retry = %+v/direct=%t/%v", result, probe.installed, err)
	}
	if !strings.Contains(events.String(), "graph_projection_rebuilt=true") {
		t.Fatalf("covered WAL-only retry did not rebuild the selected projection: %s", &events)
	}
	if got, _ := runtime.log.LastSeq(); got != last+1 || runtime.log.Len() != 0 ||
		requireCommittedOriginSequence(t, receiver, owner) != 1 || requireCommittedOriginSequence(t, receiver, unrelated) != 0 ||
		receiver.pendingMutations[owner][1] != nil || receiver.pendingGraphOwners[owner] != nil || receiver.pendingCount != 2 ||
		receiver.pendingBytes != unrelatedPending.size+coveredOriginPending.size || receiver.publicationFaultCount != 0 {
		t.Fatalf("Snapshot boundary did not dismiss exactly the covered owner: tip=%d owner=%d pending=%d faults=%d",
			got, requireCommittedOriginSequence(t, receiver, owner), receiver.pendingCount, receiver.publicationFaultCount)
	}
	if durable && (!runtime.graph.UsesSettledUnprojectedEdgeHeaders() || runtime.graph.EdgeCount() != 1 || runtime.graph.ResidentEdgeCount() != 0) {
		t.Fatal("covered WAL-only retry lost its certified durable topology")
	}
	checkTail()
	if _, found, err := rows.GetVertex(old.Snapshot, old.Generation, imported); err != nil || found {
		t.Fatalf("pinned old cut saw imported Vertex: %t/%v", found, err)
	}
	if source, found, err := rows.GetSource(old.Snapshot, old.Generation, key, graphstore.SourceID{ContribID: committedID}); err != nil || !found || source.Weight != 3 {
		t.Fatalf("pinned old cut lost the original Source: %+v/%t/%v", source, found, err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	err = receiver.ApplyMutation(ctx, original)
	if durable && (connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, errUnprovableOriginal)) ||
		!durable && err != nil {
		t.Fatalf("covered Add without a retained Original = %v", err)
	}
	if got, _ := runtime.log.LastSeq(); got != last+1 {
		t.Fatalf("covered Add retry appended a second relay record at %d", got)
	}
	for _, m := range []*pb.Mutation{put(owner, 2, "covered-origin-predecessor"), put(unrelated, 1, "unrelated-predecessor")} {
		if err := receiver.ApplyMutation(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	runtime, receiver = open()
	if requireCommittedOriginSequence(t, receiver, owner) != 3 || requireCommittedOriginSequence(t, receiver, unrelated) != 2 || receiver.pendingCount != 0 || receiver.SnapshotRepairRequired() {
		t.Fatalf("reopen did not recover both exact tails: %d/%d", requireCommittedOriginSequence(t, receiver, owner), requireCommittedOriginSequence(t, receiver, unrelated))
	}
	for _, key := range []string{imported, prefix + "covered-origin-tail", prefix + "unrelated-tail"} {
		if vertex, err := receiver.GetVertex(ctx, &pb.GetVertexRequest{Key: key}); err != nil || vertex.GetVertex().GetKey() != key {
			t.Fatalf("reopened Vertex %q = %v/%v", key, vertex, err)
		}
	}
	if edge, err := receiver.GetEdge(ctx, &pb.GetEdgeRequest{Tail: key.Tail, Head: key.Head}); err != nil || edge.GetEdge().GetWeight() != 3 {
		t.Fatalf("reopened Edge = %v/%v", edge, err)
	}
	rowOwner := hlc.NodeID{0xa4}
	rowAdd := add(rowOwner, graphcache.ContribID{0xb2}, 5)
	restore = rejectStoredAddStage(t, runtime, []graphcache.EdgeAddOutcome{{Effective: 8, Accepted: true}}, rejectedWAL)
	err = retainPeerGraphOriginalForTest(t, receiver, rowAdd)
	restore()
	if !errors.Is(err, rejectedWAL) {
		t.Fatalf("row-bearing Add = %v, want definite WAL rejection", err)
	}
	probe = &initialSnapshotTargetProbe{Executor: receiver}
	installer = replication.NewStoredGraphOnlySnapshotInstaller(receiver, runtime.graph, probe, spool)
	if _, err := installer.Install(ctx, &initialSnapshotTestStream{frames: rawSnapshot(rowOwner, 1, snapshotStamp).frames}); connect.CodeOf(err) != connect.CodeFailedPrecondition ||
		probe.installed || requireCommittedOriginSequence(t, receiver, rowOwner) != 0 {
		t.Fatalf("row-bearing Add lost its publication fence: direct=%t err=%v origin=%d", probe.installed, err, requireCommittedOriginSequence(t, receiver, rowOwner))
	}
}

func TestTarpNativeSnapshotReconcilesCoveredNewProtectedEdge(t *testing.T) {
	for _, tc := range []struct {
		name           string
		durable        bool
		finiteEndpoint bool
		finiteSource   bool
		sharedPending  bool
	}{
		{name: "Permanent"},
		{name: "DurablePermanent", durable: true},
		{name: "FiniteEndpoint", finiteEndpoint: true},
		{name: "FiniteSource", finiteSource: true},
		{name: "SharedPendingBucket", sharedPending: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			targetID, senderID, oracleID := hlc.NodeID{1}, hlc.NodeID{2}, hlc.NodeID{3}
			seedID, ownerID, otherID := hlc.NodeID{4}, hlc.NodeID{5}, hlc.NodeID{6}
			targetDir := t.TempDir()
			open := func(dir string, id hlc.NodeID) (*ServingRuntime, *Executor) {
				t.Helper()
				if tc.durable && id != oracleID {
					runtime := openDurableD3SnapshotTestRuntime(t, dir, id[0])
					return runtime, runtime.Executor()
				}
				graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0)
				runtime, err := OpenGraphDatabase(ctx, dir, id, graph, mutationlog.Options{Capacity: 8}, keyspace.Version)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = runtime.Close() })
				return runtime, runtime.Executor()
			}
			target, receiver := open(targetDir, targetID)
			sender, producer := open(t.TempDir(), senderID)
			oracle, ordinaryReceiver := open(t.TempDir(), oracleID)
			key := graphstore.EdgeKey[string]{Tail: "data:tail", Head: "data:head"}
			deadline := timestamppb.New(time.Now().Add(time.Hour))
			tail := &pb.Vertex{Key: key.Tail}
			if tc.finiteEndpoint {
				tail.Expiration = deadline
			}
			stamp := target.clock.Now().WallNs
			seed := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: seedID[:], Seq: 1, Hlc: newHLC(stamp, seedID),
				Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertices{PutVertices: &pb.PutVerticesRequest{
					Vertices: []*pb.Vertex{tail, {Key: key.Head}},
				}}}}
			add := func(origin hlc.NodeID, seqStamp int64, id graphcache.ContribID, weight float32) *pb.Mutation {
				edge := &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: weight}
				if tc.finiteSource {
					edge.Expiration = deadline
				}
				return &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: origin[:], Seq: 1, Hlc: newHLC(seqStamp, origin),
					Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{Edge: edge, ContribId: id[:]}}}}
			}
			for _, e := range []*Executor{receiver, producer, ordinaryReceiver} {
				if err := e.ApplyMutation(ctx, seed); err != nil {
					t.Fatal(err)
				}
			}
			old, err := target.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			defer old.Close()
			rows, err := graphstorage.Rows()
			if err != nil {
				t.Fatal(err)
			}
			before, _ := target.log.LastSeq()
			rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("test: rejected protected Add")}
			pending := make(map[hlc.NodeID]*pendingMutation)
			failAdd := func(m *pb.Mutation, weight float32) {
				t.Helper()
				restore := rejectStoredAddStage(t, target, graphcache.EdgeAddOutcomes{{Accepted: true, Effective: weight}}, rejected)
				err := retainPeerGraphOriginalForTest(t, receiver, m)
				restore()
				if !errors.Is(err, rejected) {
					t.Fatalf("protected Add = %v", err)
				}
				origin := hlc.NodeID(m.GetOrigin())
				owner := receiver.pendingMutations[origin][1]
				if owner == nil || !owner.applied || !owner.faulted {
					t.Fatal("rejected Add lost its applied owner")
				}
				effect, ok := owner.walOp.(*graphAddEffectEnvelope)
				if !ok || effect.ownedRows == nil || !proto.Equal(effect.GraphMutation(), m) ||
					!slices.Equal(effect.AcceptedIndexes, []uint32{0}) {
					t.Fatal("retained Add changed the original wire effect")
				}
				pending[origin] = owner
				for _, e := range []*Executor{producer, ordinaryReceiver} {
					if err := e.ApplyMutation(ctx, m); err != nil {
						t.Fatal(err)
					}
				}
			}
			const wantWeight = 7
			id := graphcache.ContribID{0xa1}
			failAdd(add(ownerID, stamp+1, id, wantWeight), wantWeight)
			if tc.sharedPending {
				failAdd(add(otherID, stamp+2, graphcache.ContribID{0xb1}, 2), wantWeight+2)
			}
			checkUnselected := func() {
				t.Helper()
				if tip, _ := target.log.LastSeq(); tip != before || receiver.publicationFaultCount != len(pending) {
					t.Fatalf("rejected Snapshot changed relay or faults: tip=%d, faults=%d", tip, receiver.publicationFaultCount)
				}
				for origin, owner := range pending {
					if requireCommittedOriginSequence(t, receiver, origin) != 0 || receiver.pendingMutations[origin][1] != owner {
						t.Fatal("rejected Snapshot released an original Add")
					}
				}
				if err := target.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
					if view.Generation != old.Generation || view.Revision != old.Revision {
						t.Fatal("rejected Snapshot selected a generation")
					}
					return rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, key)
				}); err != nil {
					t.Fatal(err)
				}
			}
			sink := new(snapshotFrameSink)
			if err := sender.Replication().Snapshot(ctx, &pb.SnapshotRequest{
				RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, NamespaceFormat: keyspace.Version,
			}, sink); err != nil {
				t.Fatal(err)
			}
			scratch, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(scratch, 0700); err != nil {
				t.Fatal(err)
			}
			probe := &initialSnapshotTargetProbe{Executor: receiver}
			spool := replication.GraphSnapshotSpoolConfig{Directory: scratch, MaxDiskBytes: 8 << 20, MaxFrameBytes: 1 << 20}
			native := replication.NewStoredGraphOnlySnapshotInstaller(receiver, target.graph, probe, spool)
			refuses := func(frames []*pb.SnapshotResponse) {
				t.Helper()
				_, err := native.Install(ctx, &initialSnapshotTestStream{frames: frames})
				if connect.CodeOf(err) != connect.CodeFailedPrecondition || probe.installed ||
					!strings.Contains(err.Error(), "mutation publication or Snapshot install requires repair") {
					t.Fatalf("unproven new Edge Snapshot = %t/%v", probe.installed, err)
				}
				checkUnselected()
			}
			if tc.finiteEndpoint || tc.finiteSource || tc.sharedPending {
				refuses(sink.frames)
				return
			}
			wrong := make([]*pb.SnapshotResponse, 0, len(sink.frames))
			for _, frame := range sink.frames {
				copy := proto.CloneOf(frame)
				for _, row := range copy.GetEdge().GetContributions() {
					if bytes.Equal(row.GetContribId(), id[:]) {
						row.Weight++
					}
				}
				wrong = append(wrong, copy)
			}
			refuses(wrong)
			if _, err := native.Install(ctx, &initialSnapshotTestStream{frames: sink.frames}); err != nil || !probe.installed {
				t.Fatalf("exact new Edge Snapshot = %t/%v", probe.installed, err)
			}
			if err := rows.VerifyNoEdgeRows(ctx, old.Snapshot, old.Generation, key); err != nil {
				t.Fatalf("old pin changed during selection: %v", err)
			}
			if err := old.Close(); err != nil {
				t.Fatal(err)
			}
			ordinary := replication.NewGraphOnlySnapshotInstaller(ordinaryReceiver, oracle.graph, spool)
			if _, err := ordinary.Install(ctx, &initialSnapshotTestStream{frames: sink.frames}); err != nil {
				t.Fatal(err)
			}
			checkSelected := func(rt *ServingRuntime, e *Executor) {
				t.Helper()
				if tc.durable && (!rt.graph.UsesSettledUnprojectedEdgeHeaders() || rt.graph.ResidentEdgeCount() != 0) {
					t.Fatal("covered new Edge selection lost durable topology")
				}
				if requireCommittedOriginSequence(t, e, ownerID) != 1 || e.publicationFaultCount != 0 || e.pendingCount != 0 {
					t.Fatal("selection did not acknowledge exactly the covered Add")
				}
				if weight, found := rt.graph.GetWeight(key.Tail, key.Head); !found || weight != wantWeight {
					t.Fatalf("selected Edge weight = %g/%t", weight, found)
				}
				if err := rt.GraphStore().WithReadView(func(actual *graphstore.ReadView) error {
					return oracle.GraphStore().WithReadView(func(expected *graphstore.ReadView) error {
						equal, err := actual.Rows().EqualGraph(ctx, expected.Rows())
						if err == nil && !equal {
							t.Fatal("native Graph and topology differ from ordinary protected Add replay")
						}
						return err
					})
				}); err != nil {
					t.Fatal(err)
				}
			}
			checkSelected(target, receiver)
			if err := target.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, reopenedExecutor := open(targetDir, targetID)
			checkSelected(reopened, reopenedExecutor)
		})
	}
}

func TestTarpNativeSnapshotReconcilesCoveredSourceOnlyAdds(t *testing.T) {
	t.Run("DistinctBuckets", func(t *testing.T) {
		checkTarpNativeSnapshotReconcilesCoveredSourceOnlyAdds(t, false, false, "")
	})
	t.Run("SameBucket", func(t *testing.T) {
		checkTarpNativeSnapshotReconcilesCoveredSourceOnlyAdds(t, true, false, "")
	})
	t.Run("PermanentDisjointOwnersReuseDescriptors", func(t *testing.T) {
		checkTarpNativeSnapshotReconcilesCoveredSourceOnlyAdds(t, false, false, "permanent")
	})
	t.Run("PermanentOverlappingOwnersUseDetachedRestore", func(t *testing.T) {
		checkTarpNativeSnapshotReconcilesCoveredSourceOnlyAdds(t, true, false, "permanent")
	})
	t.Run("ExtraWALOnlyOwnerUsesDetachedRestore", func(t *testing.T) {
		checkTarpNativeSnapshotReconcilesCoveredSourceOnlyAdds(t, false, false, "permanent-plus-wal-only")
	})
	t.Run("FiniteLiveReusesAndLaterExpires", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			checkTarpNativeSnapshotReconcilesCoveredSourceOnlyAdds(t, false, false, "finite-live")
		})
	})
	t.Run("FiniteEqualityUsesDetachedRestore", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			checkTarpNativeSnapshotReconcilesCoveredSourceOnlyAdds(t, false, true, "")
		})
	})
	t.Run("ElapsedOwnerKeepsDurableEdgeD3", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			checkTarpNativeSnapshotReconcilesCoveredSourceOnlyAdds(t, false, true, "durable-d3")
		})
	})
	t.Run("ElapsedOwnerWithDisjointFiniteConnectedVertex", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			checkTarpNativeSnapshotReconcilesCoveredSourceOnlyAdds(t, false, true, "disjoint-finite")
		})
	})
	t.Run("ElapsedOwnerWithOverlappingFiniteConnectedVertex", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			checkTarpNativeSnapshotReconcilesCoveredSourceOnlyAdds(t, false, true, "overlapping-finite")
		})
	})
	t.Run("LiveOwnersKeepDurableEdgeD3", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			checkTarpNativeSnapshotReconcilesCoveredSourceOnlyAdds(t, false, false, "durable-d3")
		})
	})
	t.Run("MixedWALAndSourceOwnersUseSelectedRebuild", func(t *testing.T) {
		checkTarpNativeSnapshotReconcilesCoveredSourceOnlyAdds(t, false, false, "durable-d3-plus-wal-only")
	})
	t.Run("FiniteEndpointUsesDetachedRestore", func(t *testing.T) {
		checkTarpNativeSnapshotReconcilesCoveredSourceOnlyAdds(t, false, false, "finite-endpoint")
	})
	t.Run("ElapsedSameBucket", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			checkTarpNativeSnapshotReconcilesCoveredSourceOnlyAdds(t, true, true, "")
		})
	})
	t.Run("BatchSameBucket", func(t *testing.T) {
		checkTarpNativeSnapshotReconcilesCoveredSourceOnlyAdds(t, true, false, "complete")
	})
	t.Run("ElapsedBatchSameBucket", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			checkTarpNativeSnapshotReconcilesCoveredSourceOnlyAdds(t, true, true, "complete")
		})
	})
	t.Run("BatchDistinctBuckets", func(t *testing.T) {
		checkTarpNativeSnapshotReconcilesCoveredSourceOnlyAdds(t, false, false, "multi-bucket")
	})
	t.Run("ElapsedBatchDistinctBuckets", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			checkTarpNativeSnapshotReconcilesCoveredSourceOnlyAdds(t, false, true, "multi-bucket")
		})
	})
	for _, elision := range []string{"born-expired", "duplicate"} {
		t.Run("RefusesBatchWith/"+elision, func(t *testing.T) {
			checkTarpNativeSnapshotReconcilesCoveredSourceOnlyAdds(t, true, false, elision)
		})
	}
}

func checkTarpNativeSnapshotReconcilesCoveredSourceOnlyAdds(t *testing.T, sameBucket, elapsed bool, batch string) {
	t.Helper()
	ctx := t.Context()
	multiBucket := batch == "multi-bucket"
	mixedDurable := batch == "durable-d3-plus-wal-only"
	walOnly := batch == "permanent-plus-wal-only" || mixedDurable
	permanent := batch == "permanent" || walOnly
	liveThenExpire := batch == "finite-live"
	disjointFinite := batch == "disjoint-finite"
	overlappingFinite := batch == "overlapping-finite"
	finiteEndpoint := batch == "finite-endpoint" || overlappingFinite
	durableD3 := batch == "durable-d3" || mixedDurable || disjointFinite || overlappingFinite
	wantReuse := !sameBucket && !multiBucket && !walOnly && !elapsed && !finiteEndpoint && !durableD3
	receiverNode, sourceNode, seedOrigin := hlc.NodeID{1}, hlc.NodeID{2}, hlc.NodeID{3}
	ownerOrigin, otherOrigin := hlc.NodeID{4}, hlc.NodeID{5}
	open := func(dir string, node hlc.NodeID, serving bool) *ServingRuntime {
		t.Helper()
		if durableD3 && serving {
			return openDurableD3SnapshotTestRuntime(t, dir, node[0])
		}
		g := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0)
		rt, err := OpenGraphDatabase(ctx, dir, node, g, mutationlog.Options{Capacity: 16}, keyspace.Version)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := rt.Close(); err != nil {
				t.Error(err)
			}
		})
		return rt
	}
	dir := t.TempDir()
	target, source := open(dir, receiverNode, true), open(t.TempDir(), sourceNode, true)
	receiver := target.Executor()
	targets := []*Executor{receiver, source.Executor()}
	var replay *ServingRuntime
	if elapsed || multiBucket {
		// The raw installer below is the materialized reference image.
		replay = open(t.TempDir(), hlc.NodeID{6}, false)
		targets = append(targets, replay.Executor())
	}
	key := graphstore.EdgeKey[string]{Tail: "data:tail", Head: "data:head"}
	otherKey := graphstore.EdgeKey[string]{Tail: "data:other-tail", Head: "data:other-head"}
	finiteEdge := graphstore.EdgeKey[string]{Tail: "data:finite", Head: "data:finite-anchor"}
	if overlappingFinite {
		finiteEdge = otherKey
	}
	finiteVertexDeadline := time.Now().UTC().Add(2 * time.Hour)
	finiteSourceID := graphcache.ContribID{0xc1}
	walKey := graphstore.EdgeKey[string]{Tail: key.Tail, Head: otherKey.Head}
	if mixedDurable {
		walKey = graphstore.EdgeKey[string]{Tail: "data:wal-tail", Head: "data:wal-head"}
	}
	walOrigin, walContribution := hlc.NodeID{7}, graphcache.ContribID{0xd1}
	stamp := target.clock.Now().WallNs
	baseWeight, addWeight, otherWeight := float32(3), float32(7), float32(2)
	addStamp, otherStamp := stamp+3, stamp+4
	wantKeyWeight, wantOtherWeight := float32(10), float32(7)
	if sameBucket {
		otherKey = key
		// The second arrival sorts before the first. Folding in arrival
		// order would return 71, instead of the canonical retained 64.
		const large = 1 << 30
		baseWeight, addWeight, otherWeight = large, -large+64, 7
		addStamp, otherStamp = stamp+4, stamp+3
		wantKeyWeight, wantOtherWeight = 64, 64
	}
	put := func(origin hlc.NodeID, seq uint64, keys ...string) *pb.Mutation {
		vertices := make([]*pb.Vertex, 0, len(keys))
		for _, key := range keys {
			vertex := &pb.Vertex{Key: key}
			if finiteEndpoint && key == otherKey.Tail || disjointFinite && key == finiteEdge.Tail {
				vertex.Expiration = timestamppb.New(finiteVertexDeadline)
			}
			vertices = append(vertices, vertex)
		}
		return &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: origin[:], Seq: seq, Hlc: newHLC(stamp+int64(seq), origin),
			Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertices{PutVertices: &pb.PutVerticesRequest{Vertices: vertices}}},
		}
	}
	add := func(key graphstore.EdgeKey[string], origin hlc.NodeID, seq uint64, wall int64, id graphcache.ContribID, weight float32) *pb.Mutation {
		return &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: origin[:], Seq: seq, Hlc: newHLC(wall, origin),
			Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
				Edge: &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: weight}, ContribId: id[:],
			}}},
		}
	}
	endpointKeys := []string{key.Tail, key.Head, otherKey.Tail, otherKey.Head}
	if mixedDurable {
		endpointKeys = append(endpointKeys, walKey.Tail, walKey.Head)
	}
	if disjointFinite {
		endpointKeys = append(endpointKeys, finiteEdge.Tail, finiteEdge.Head)
	}
	seeds := []*pb.Mutation{
		put(seedOrigin, 1, endpointKeys...),
		add(key, seedOrigin, 2, stamp+2, graphcache.ContribID{0xa1}, baseWeight),
	}
	if !sameBucket {
		seeds = append(seeds, add(otherKey, seedOrigin, 3, stamp+3, graphcache.ContribID{0xb1}, 5))
	}
	if walOnly {
		seeds = append(seeds, add(walKey, seedOrigin, 4, stamp+4, walContribution, 5))
	}
	if disjointFinite {
		seeds = append(seeds, add(finiteEdge, seedOrigin, 4, stamp+4, finiteSourceID, 9))
	}
	floorKey := graphstore.EdgeKey[string]{Tail: otherKey.Head, Head: key.Tail}
	floorOrigin := hlc.NodeID{8}
	if durableD3 {
		seeds = append(seeds, &pb.Mutation{
			NamespaceFormat: keyspace.Version, Origin: floorOrigin[:], Seq: 1, Hlc: newHLC(stamp+2, floorOrigin),
			Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_PutEdge{PutEdge: &pb.PutEdgeRequest{Edge: &pb.Edge{
				Tail: floorKey.Tail, Head: floorKey.Head, Weight: 1, Expiration: timestamppb.New(time.Now().Add(-time.Minute)),
			}}}},
		})
	}
	for _, s := range targets {
		for _, m := range seeds {
			if err := s.ApplyMutation(ctx, m); err != nil {
				t.Fatal(err)
			}
		}
	}
	assertFiniteVertexOmitted := func(runtime *ServingRuntime) {
		t.Helper()
		for _, vertex := range runtime.graph.SnapshotVertices() {
			if vertex.Key == finiteEdge.Tail {
				t.Fatalf("finite connected Vertex retained a descriptor: %v", vertex.Key)
			}
		}
	}
	if disjointFinite || overlappingFinite {
		assertFiniteVertexOmitted(target)
	}
	const deferredKey = "data:tail-entry"
	tail := put(ownerOrigin, 2, deferredKey)
	tail.Hlc = newHLC(stamp+5, ownerOrigin)
	if err := receiver.ApplyMutation(ctx, tail); err != nil {
		t.Fatal(err)
	}
	pendingTail := receiver.pendingMutations[ownerOrigin][2]
	id, otherID := graphcache.ContribID{0xa2}, graphcache.ContribID{0xb2}
	original := add(key, ownerOrigin, 1, addStamp, id, addWeight)
	other := add(otherKey, otherOrigin, 1, otherStamp, otherID, otherWeight)
	finiteDeadline := time.Now().UTC().Add(time.Hour)
	if !permanent {
		other.GetOp().GetAddEdge().GetEdge().Expiration = timestamppb.New(finiteDeadline)
	}
	originalRowCount := 1
	extraID := graphcache.ContribID{0xa0}
	originalIDs := [][]byte{id[:]}
	originalOutcomes := graphcache.EdgeAddOutcomes{{Accepted: true, Effective: wantKeyWeight}}
	otherAppliedWeight := wantOtherWeight
	if elapsed && !sameBucket {
		wantOtherWeight = 5
	}
	if multiBucket {
		// Bucket order visits the wire positions 0, 2, 1. Both buckets
		// keep their original permanent Source through the receiver cut.
		lastID := graphcache.ContribID{0xa3}
		originalIDs = append(originalIDs, extraID[:], lastID[:])
		originalRowCount = len(originalIDs)
		originalOutcomes = append(originalOutcomes,
			graphcache.EdgeAddOutcome{Accepted: true, Effective: 105},
			graphcache.EdgeAddOutcome{Accepted: true, Effective: 14},
		)
		otherAppliedWeight = 107
		wantKeyWeight, wantOtherWeight = 14, otherAppliedWeight
		if elapsed {
			wantOtherWeight = 5
		}
		original.Op.Op = &pb.MutationOp_AddEdges{AddEdges: &pb.AddEdgesRequest{
			Edges: []*pb.Edge{
				original.GetOp().GetAddEdge().GetEdge(),
				{Tail: otherKey.Tail, Head: otherKey.Head, Weight: 100, Expiration: timestamppb.New(finiteDeadline)},
				{Tail: key.Tail, Head: key.Head, Weight: 4},
			},
			ContribIds: originalIDs,
		}}
	} else if batch == "complete" || batch == "born-expired" || batch == "duplicate" {
		// The second input sorts before the first within this HLC. The
		// first request returns 64. In the second prefix, adding 100
		// to 2^30 rounds to an increment of 128 before subtraction.
		extra := &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: 100, Expiration: timestamppb.New(finiteDeadline)}
		secondEffective := wantKeyWeight
		switch batch {
		case "born-expired":
			extra.Expiration = timestamppb.New(time.Now().Add(-time.Second))
		case "duplicate":
			extraID = id
		case "complete":
			originalRowCount++
			secondEffective += 128
			otherAppliedWeight = secondEffective
			if !elapsed {
				wantKeyWeight, wantOtherWeight = secondEffective, secondEffective
			}
		}
		originalIDs = append(originalIDs, extraID[:])
		originalOutcomes = append(originalOutcomes, graphcache.EdgeAddOutcome{
			Accepted: batch != "duplicate", Effective: secondEffective,
		})
		original.Op.Op = &pb.MutationOp_AddEdges{AddEdges: &pb.AddEdgesRequest{
			Edges:      []*pb.Edge{original.GetOp().GetAddEdge().GetEdge(), extra},
			ContribIds: originalIDs,
		}}
	}
	rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("test: original Add rejected")}
	owners := make(snapshotAddOwners)
	pending := make(map[hlc.NodeID]*pendingMutation)
	for _, fixture := range []struct {
		mutation *pb.Mutation
		ids      [][]byte
		outcomes graphcache.EdgeAddOutcomes
		count    int
	}{
		{original, originalIDs, originalOutcomes, originalRowCount},
		{other, [][]byte{otherID[:]}, graphcache.EdgeAddOutcomes{{Accepted: true, Effective: otherAppliedWeight}}, 1},
	} {
		restore := rejectStoredAddStage(t, target, fixture.outcomes, rejected)
		err := retainPeerGraphOriginalForTest(t, receiver, fixture.mutation)
		restore()
		if !errors.Is(err, rejected) {
			t.Fatalf("pending Source Add = %v", err)
		}
		origin := hlc.NodeID(fixture.mutation.GetOrigin())
		owned := receiver.pendingMutations[origin][1]
		if owned == nil || !owned.applied || !owned.faulted {
			t.Fatal("original Source owner was not retained")
		}
		effect := owned.walOp.(*graphAddEffectEnvelope)
		var accepted []uint32
		for index, outcome := range fixture.outcomes {
			if outcome.Accepted {
				accepted = append(accepted, uint32(index))
			}
		}
		if !proto.Equal(effect.GraphMutation(), fixture.mutation) || !slices.Equal(effect.AcceptedIndexes, accepted) {
			t.Fatal("retained peer WAL changed the original request or accepted slot order")
		}
		op := fixture.mutation.GetOp()
		edges := op.GetAddEdges().GetEdges()
		if op.GetAddEdge() != nil {
			edges = []*pb.Edge{op.GetAddEdge().GetEdge()}
		}
		var visited []int
		if !effect.ownedRows.WalkSnapshotSources(func(proof snapshotAddSource) bool {
			actualKey, exact, index := proof.Source()
			if index < 0 || index >= len(fixture.ids) || actualKey.Tail != edges[index].GetTail() ||
				actualKey.Head != edges[index].GetHead() || !bytes.Equal(exact.ID.ContribID[:], fixture.ids[index]) {
				t.Fatalf("Source owner = %+v at index %d", exact, index)
			}
			visited = append(visited, index)
			identity := graphcache.EdgeContributionKey[string]{Tail: actualKey.Tail, Head: actualKey.Head, ContribID: exact.ID.ContribID}
			owners[identity] = proof
			return true
		}) || len(visited) != fixture.count {
			t.Fatalf("physical owner visited %v, want %d rows", visited, fixture.count)
		}
		if multiBucket && fixture.mutation == original && !slices.Equal(visited, []int{0, 2, 1}) {
			t.Fatalf("physical owner visited %v, want interleaved wire slots", visited)
		}
		pending[origin] = owned
		if err := source.Executor().ApplyMutation(ctx, fixture.mutation); err != nil {
			t.Fatal(err)
		}
		if replay != nil {
			if err := replay.Executor().ApplyMutation(ctx, fixture.mutation); err != nil {
				t.Fatal(err)
			}
		}
	}
	var walPending *pendingMutation
	if walOnly {
		wire := add(walKey, walOrigin, 1, stamp+6, walContribution, 99)
		restore := rejectStoredAddStage(t, target, []graphcache.EdgeAddOutcome{{Effective: 5}}, rejected)
		err := retainPeerGraphOriginalForTest(t, receiver, wire)
		restore()
		if !errors.Is(err, rejected) {
			t.Fatalf("extra WAL-only owner = %v", err)
		}
		walPending = receiver.pendingMutations[walOrigin][1]
		if walPending == nil || !walPending.walOp.(*graphAddEffectEnvelope).ownedRows.WALOnly() {
			t.Fatal("extra fault did not retain an exact WAL-only owner")
		}
		if err := source.Executor().ApplyMutation(ctx, wire); err != nil {
			t.Fatal(err)
		}
	}
	sink := new(snapshotFrameSink)
	if err := source.Replication().Snapshot(ctx, &pb.SnapshotRequest{
		RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, NamespaceFormat: keyspace.Version,
	}, sink); err != nil {
		t.Fatal(err)
	}
	old, err := target.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err = old.Close(); err != nil {
			t.Error(err)
		}
	}()
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	checkFiniteCut := func(view *graphstore.ReadView) {
		t.Helper()
		vertex, found, err := rows.GetVertex(view.Snapshot, view.Generation, finiteEdge.Tail)
		if err != nil || !found || !vertex.Expiration.Equal(finiteVertexDeadline) {
			t.Fatalf("connected Vertex no longer has its original deadline: %+v/%t/%v", vertex, found, err)
		}
		degree, err := rows.GetTopologyDegree(view.Snapshot, view.Generation, finiteEdge.Tail)
		if err != nil || degree != (graphstore.TopologyDegree{Out: 1}) {
			t.Fatalf("finite Vertex degree changed: %+v/%v", degree, err)
		}
		if disjointFinite {
			source, found, err := rows.GetSource(view.Snapshot, view.Generation, finiteEdge, graphstore.SourceID{ContribID: finiteSourceID})
			if err != nil || !found || source.Weight != 9 || source.HLC != hlcFromProto(seeds[3].GetHlc()) {
				t.Fatalf("independent Source changed: %+v/%t/%v", source, found, err)
			}
		}
	}
	if disjointFinite || overlappingFinite {
		checkFiniteCut(old)
	}
	before, _ := target.log.LastSeq()
	checkOld := func(wantSnapshotFault bool) {
		t.Helper()
		tip, _ := target.log.LastSeq()
		if walOnly && (receiver.pendingMutations[walOrigin][1] != walPending || requireCommittedOriginSequence(t, receiver, walOrigin) != 0) {
			t.Fatal("rejected Snapshot changed the additional WAL-only owner")
		}
		if tip != before || requireCommittedOriginSequence(t, receiver, ownerOrigin) != 0 || requireCommittedOriginSequence(t, receiver, otherOrigin) != 0 ||
			receiver.pendingMutations[ownerOrigin][1] != pending[ownerOrigin] || receiver.pendingMutations[otherOrigin][1] != pending[otherOrigin] ||
			receiver.pendingMutations[ownerOrigin][2] != pendingTail || pendingTail.applied || !proto.Equal(pendingTail.mutation, tail) ||
			receiver.SnapshotRepairRequired() != wantSnapshotFault {
			t.Fatalf("rejected Snapshot changed origin, pending state, or relay: tip=%d owner=%d", tip, requireCommittedOriginSequence(t, receiver, ownerOrigin))
		}
		if err := target.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			if view.Generation != old.Generation || view.Revision != old.Revision {
				t.Fatal("rejected Snapshot selected another cut")
			}
			for _, owner := range owners {
				key, exact, _ := owner.Source()
				if _, found, err := rows.GetSource(view.Snapshot, view.Generation, key, exact.ID); err != nil || found {
					t.Fatalf("rejected Snapshot published pending Source: %t/%v", found, err)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	scratch, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	probe := &initialSnapshotTargetProbe{Executor: receiver}
	spool := replication.GraphSnapshotSpoolConfig{Directory: scratch, MaxDiskBytes: 8 << 20, MaxFrameBytes: 1 << 20}
	installer := replication.NewStoredGraphOnlySnapshotInstaller(receiver, target.graph, probe, spool)
	var volumeBudget *storagescratch.VolumeBudget
	const competingScratchBytes = 8 << 20
	if mixedDurable || disjointFinite {
		// The received spool and a cooperating holder consume the full
		// volume limit. The covering selector must still settle its Originals.
		volumeBudget = storagescratch.NewVolumeBudget(spool.MaxDiskBytes + competingScratchBytes)
		if err := target.GraphStore().SetVolumeBudget(volumeBudget); err != nil {
			t.Fatal(err)
		}
		directory, err := os.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = directory.Close() }()
		connection, err := directory.SyscallConn()
		if err != nil {
			t.Fatal(err)
		}
		holder, err := volumeBudget.ReserveConnection(ctx, connection, competingScratchBytes, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer holder.Release()
		installer = replication.NewStoredGraphOnlySnapshotInstallerWithVolumeBudget(receiver, target.graph, probe, spool, volumeBudget)
	}
	if batch == "born-expired" || batch == "duplicate" {
		if _, err := installer.Install(ctx, &initialSnapshotTestStream{frames: sink.frames}); connect.CodeOf(err) != connect.CodeFailedPrecondition || probe.installed {
			t.Fatalf("Snapshot took an operation with an elided row = %t/%v", probe.installed, err)
		}
		checkOld(false)
		return
	}
	if durableD3 {
		unordered := slices.Clone(sink.frames)
		first := slices.IndexFunc(unordered, func(frame *pb.SnapshotResponse) bool { return frame.GetVertex() != nil })
		if first < 0 || first+1 == len(unordered) || unordered[first+1].GetVertex() == nil {
			t.Fatal("fixture requires two consecutive Vertex frames")
		}
		unordered[first], unordered[first+1] = unordered[first+1], unordered[first]
		if _, err := installer.Install(ctx, &initialSnapshotTestStream{frames: unordered}); connect.CodeOf(err) != connect.CodeFailedPrecondition || probe.installed {
			t.Fatalf("unordered Snapshot took dirty Source ownership: %t/%v", probe.installed, err)
		}
		checkOld(false)
	}
	proofID := otherID
	if batch == "complete" || multiBucket {
		proofID = extraID
		effect := pending[ownerOrigin].walOp.(*graphAddEffectEnvelope)
		if multiBucket {
			identity := graphcache.EdgeContributionKey[string]{Tail: otherKey.Tail, Head: otherKey.Head, ContribID: proofID}
			duplicate := snapshotAddOwners{identity: owners[identity]}
			if effect.collectSnapshotSources(duplicate) {
				t.Fatal("collected a duplicate Source identity in a later bucket")
			}
			checkOld(false)
		}
		indexes := effect.AcceptedIndexes
		effect.AcceptedIndexes = indexes[:1]
		_, err := installer.Install(ctx, &initialSnapshotTestStream{frames: sink.frames})
		effect.AcceptedIndexes = indexes
		if connect.CodeOf(err) != connect.CodeFailedPrecondition || probe.installed {
			t.Fatalf("Snapshot took an incomplete retained acceptance vector = %t/%v", probe.installed, err)
		}
		checkOld(false)

		omitted := make([]*pb.SnapshotResponse, len(sink.frames))
		for index, frame := range sink.frames {
			copy := proto.CloneOf(frame)
			if edge := copy.GetEdge(); edge != nil {
				edge.Contributions = slices.DeleteFunc(edge.Contributions, func(row *pb.SnapshotEdgeContribution) bool {
					return bytes.Equal(row.GetContribId(), proofID[:])
				})
			}
			omitted[index] = copy
		}
		if _, err := installer.Install(ctx, &initialSnapshotTestStream{frames: omitted}); connect.CodeOf(err) != connect.CodeFailedPrecondition || probe.installed {
			t.Fatalf("Snapshot took only part of one peer operation = %t/%v", probe.installed, err)
		}
		checkOld(false)
	}
	wrong := make([]*pb.SnapshotResponse, 0, len(sink.frames))
	for _, frame := range sink.frames {
		copy := proto.CloneOf(frame)
		for _, row := range copy.GetEdge().GetContributions() {
			if bytes.Equal(row.GetContribId(), proofID[:]) {
				row.Weight = math.Float32frombits(math.Float32bits(row.GetWeight()) ^ 1)
			}
		}
		wrong = append(wrong, copy)
	}
	if _, err := installer.Install(ctx, &initialSnapshotTestStream{frames: wrong}); connect.CodeOf(err) != connect.CodeFailedPrecondition || probe.installed {
		t.Fatalf("Snapshot with a mismatched wire Source = %t/%v", probe.installed, err)
	}
	checkOld(false)

	onlyOne := make(snapshotAddOwners, 1)
	identity := graphcache.EdgeContributionKey[string]{Tail: key.Tail, Head: key.Head, ContribID: id}
	onlyOne[identity] = owners[identity]
	incomplete := &initialTarpGraphSnapshot{rows: rows, seededMerge: true, header: sink.frames[0].GetHeader(), pendingAdds: onlyOne}
	if err := incomplete.certifyColdBase(ctx, target.GraphStore(), target.graph); err != nil || incomplete.coldBase != nil {
		t.Fatalf("partial pending owner set = %v/%v", incomplete.coldBase, err)
	}

	if elapsed {
		time.Sleep(time.Until(finiteDeadline))
		if !time.Now().Equal(finiteDeadline) {
			t.Fatal("test did not reach the exact receiver expiry boundary")
		}
		omitted := new(snapshotFrameSink)
		if err := source.Replication().Snapshot(ctx, &pb.SnapshotRequest{
			RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, NamespaceFormat: keyspace.Version,
		}, omitted); err != nil {
			t.Fatal(err)
		}
		for _, frame := range omitted.frames {
			for _, row := range frame.GetEdge().GetContributions() {
				if bytes.Equal(row.GetContribId(), otherID[:]) {
					t.Fatal("sender retained an elapsed Source in its new Snapshot")
				}
			}
		}
		if _, err := installer.Install(ctx, &initialSnapshotTestStream{frames: omitted.frames}); connect.CodeOf(err) != connect.CodeFailedPrecondition || probe.installed {
			t.Fatalf("covering Snapshot after the sender omitted the original Source = %t/%v", probe.installed, err)
		}
		checkOld(false)
	}
	if replay != nil {
		ordinary := replication.NewGraphOnlySnapshotInstaller(replay.Executor(), replay.graph, spool)
		if _, err := ordinary.Install(ctx, &initialSnapshotTestStream{frames: sink.frames}); err != nil {
			t.Fatalf("materialized reference Snapshot: %v", err)
		}
		if err := replay.Executor().ApplyMutation(ctx, tail); err != nil {
			t.Fatalf("materialized reference tail: %v", err)
		}
	}
	if overlappingFinite || disjointFinite {
		base, err := target.graph.CertifyColdVertexSnapshotBaseOverAdds(ctx, rows, old, owners)
		if err != nil || base.CanRebuildCoveredAddProjection(old) != disjointFinite {
			t.Fatalf("covered Add finite Vertex preimage: certified=%t, err=%v", base.CanRebuildCoveredAddProjection(old), err)
		}
	}
	if overlappingFinite {
		if _, err := installer.Install(ctx, &initialSnapshotTestStream{frames: sink.frames}); connect.CodeOf(err) != connect.CodeFailedPrecondition || probe.installed {
			t.Fatalf("covering Snapshot accepted an overlapping finite endpoint: %t/%v", probe.installed, err)
		}
		checkOld(false)
		checkFiniteCut(old)
		return
	}
	stageAt := time.Now()

	// Exercise the final authority check on the reuse path and reject
	// changed Source postimages before selection.
	otherIdentity := graphcache.EdgeContributionKey[string]{Tail: otherKey.Tail, Head: otherKey.Head, ContribID: proofID}
	_, exact, _ := owners[otherIdentity].Source()
	rejectStaged := func(edit func(uint64, graphstore.Writer) error) {
		t.Helper()
		initial := &initialTarpGraphSnapshot{rows: rows, seededMerge: true, header: sink.frames[0].GetHeader(), pendingAdds: owners}
		if err := initial.certifyColdBase(ctx, target.GraphStore(), target.graph); err != nil {
			t.Fatalf("certify Snapshot predecessor: %v", err)
		}
		revoked := errors.New("test: final authority withdrawn with multiple pending owners")
		finish, err := receiver.beginSnapshotInstallChecked(ctx, func() error {
			if edit == nil && receiver.snapshotGenerationAttempted {
				return revoked
			}
			return nil
		}, initial)
		if err != nil {
			t.Fatalf("reserve Snapshot predecessor (certified=%t): %v", initial.coldBase != nil, err)
		}
		defer func() { _ = finish(false) }()
		defer initial.target.Abort()
		defer func() {
			if err := initial.vertexMerge.Close(); err != nil {
				t.Error(err)
			}
		}()
		if err := initial.vertexMerge.Seed(target.graph); err != nil {
			t.Fatalf("seed Snapshot predecessor: %v", err)
		}
		if err := initial.vertexMerge.Finish(); err != nil {
			t.Fatalf("seal Snapshot predecessor: %v", err)
		}
		if edit == nil {
			eligible, reuse, rebuild, err := initial.projectionEvidence(ctx)
			wantOwners := 0
			if wantReuse {
				wantOwners = 2
			}
			if err != nil || eligible != wantReuse || reuse.OwnerCount() != wantOwners || rebuild != durableD3 {
				t.Fatalf("final authority fixture did not stage both owners: compare=%t owners=%d rebuild=%t err=%v", eligible, reuse.OwnerCount(), rebuild, err)
			}
		} else {
			if !durableD3 {
				candidate, indexErr, err := target.graph.PrepareGraphOnlyStorageSnapshotCandidate(ctx, rows, initial.target, initial.at)
				if indexErr != nil || err != nil {
					t.Fatalf("restore detached test image: %v/%v", indexErr, err)
				}
				initial.graph = candidate
			}
			// The selected rebuild certifies and freezes its own hidden
			// rows. Inject changes before that proof can run.
			if err := initial.target.Apply(edit); err != nil {
				t.Fatal(err)
			}
		}
		if err := receiver.ApplySnapshotWatermarks(initial.header.GetCutoffSeqPerOrigin(), hlcFromProto(initial.header.GetCutoffHlc())); err != nil {
			t.Fatalf("stage Snapshot watermarks: %v", err)
		}
		err = finish(true)
		if edit == nil {
			if !errors.Is(err, revoked) {
				t.Fatalf("multi-owner final authority refusal = %v", err)
			}
			if durableD3 && (initial.graph != nil || initial.sealedDetached != nil) {
				t.Fatal("the rejected selector built a detached Graph")
			}
		} else {
			if connect.CodeOf(err) != connect.CodeFailedPrecondition && !(durableD3 && errors.Is(err, graphstore.ErrInvalidRow)) {
				t.Fatalf("changed staged Source proof selected = %v", err)
			}
			if durableD3 && (initial.graph != nil || initial.sealedDetached != nil) {
				t.Fatal("the rejected selected rebuild built a detached Graph")
			}
		}
		checkOld(true)
	}
	if wantReuse || durableD3 {
		rejectStaged(nil)
	}
	if elapsed {
		rejectStaged(func(gen uint64, w graphstore.Writer) error {
			return rows.PutSource(w, gen, otherKey, exact.ID, exact.Source)
		})
		rejectStaged(func(gen uint64, w graphstore.Writer) error {
			if err := rows.ReplaceSource(w, gen, otherKey, exact.ID, nil, &exact.Source); err != nil {
				return err
			}
			// Delete only the primary and an unrelated order key. The known
			// original order key must independently prevent selection.
			different := exact.Source
			different.HLC.Logical++
			return rows.ReplaceSource(w, gen, otherKey, exact.ID, &different, nil)
		})
		rejectStaged(func(gen uint64, w graphstore.Writer) error {
			return rows.UpdateEdge(w, gen, otherKey, graphstore.Edge{LastOrdinal: 1})
		})
	} else {
		rejectStaged(func(gen uint64, w graphstore.Writer) error {
			return rows.ReplaceSource(w, gen, otherKey, exact.ID, &exact.Source, nil)
		})
	}

	var events bytes.Buffer
	receiver.logger = slog.New(slog.NewTextHandler(&events, nil))
	assertDurableD3 := func(runtime *ServingRuntime) {
		t.Helper()
		if !runtime.graph.UsesSettledUnprojectedEdgeHeaders() || runtime.graph.ResidentEdgeCount() != 0 {
			t.Fatal("covered Snapshot lost durable topology ownership")
		}
		if _, err := runtime.graph.SnapshotCausalBarriersContext(ctx); !errors.Is(err, graphcache.ErrSnapshotRequiresStoredRows) {
			t.Fatalf("Edge D3 lost durable ownership: %v", err)
		}
		if _, count := runtime.graph.CausalBarrierCounts(); count != 1 {
			t.Fatalf("Edge D3 census = %d", count)
		}
	}
	if _, err := installer.Install(ctx, &initialSnapshotTestStream{frames: sink.frames}); err != nil || !probe.installed {
		t.Fatalf("exact same-runtime Snapshot retry = %t/%v", probe.installed, err)
	}
	if volumeBudget != nil && volumeBudget.Observe() != (storagescratch.VolumeObservation{AccountedBytes: competingScratchBytes}) {
		t.Fatal("covering accepted-owner Snapshot left a reservation or refused under pressure")
	}
	if volumeBudget != nil {
		ack, recovery := target.tarp.acknowledgedOrigins.Load(), &target.tarp.recoveryOrigins
		if recovery.base.file != nil || uint64(len(recovery.delta)) != ack.count || ack.count == 0 || target.OriginRecoveryScratchBytes() != 0 {
			t.Fatal("covering accepted-owner Snapshot did not publish the resident Origin cut")
		}
	}
	if !strings.Contains(events.String(), fmt.Sprintf("graph_descriptors_reused=%t", wantReuse)) {
		t.Fatalf("descriptor reuse = %t wanted, events: %s", wantReuse, &events)
	}
	if durableD3 {
		assertDurableD3(target)
		beforeFloor, err := rows.ReadEdgeCausalFloors(ctx, old.Rows(), floorKey)
		if err != nil || beforeFloor.Barrier.NodeID != floorOrigin {
			t.Fatalf("old pinned Edge floor = %+v/%v", beforeFloor, err)
		}
		if err := target.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			floor, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), floorKey)
			if err != nil || floor != beforeFloor {
				t.Fatalf("selected Edge floor = %+v/%v, old = %+v", floor, err, beforeFloor)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if walOnly && requireCommittedOriginSequence(t, receiver, walOrigin) != 1 {
		t.Fatal("detached selection did not acknowledge the additional WAL-only owner")
	}
	for _, owner := range owners {
		key, exact, _ := owner.Source()
		if _, found, err := rows.GetSource(old.Snapshot, old.Generation, key, exact.ID); err != nil || found {
			t.Fatalf("old pin saw the new Source = %t/%v", found, err)
		}
	}
	sourceProofAt := stageAt
	if liveThenExpire {
		if weight, found := target.graph.GetWeight(otherKey.Tail, otherKey.Head); !found || weight != 7 {
			t.Fatalf("selected finite Source fold before expiry = %g/%t", weight, found)
		}
		proof := owners[graphcache.EdgeContributionKey[string]{Tail: otherKey.Tail, Head: otherKey.Head, ContribID: otherID}]
		if err := target.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			return verifySnapshotPendingSource(ctx, view.Snapshot, view.Generation, proof, stageAt)
		}); err != nil {
			t.Fatalf("selector changed original expiration bytes: %v", err)
		}
		time.Sleep(time.Until(finiteDeadline))
		sourceProofAt = time.Now()
		if !sourceProofAt.Equal(finiteDeadline) {
			t.Fatal("test did not reach the exact later TTL")
		}
		const originalFold = 5
		if weight, found := target.graph.GetWeight(otherKey.Tail, otherKey.Head); !found || weight != originalFold {
			t.Fatalf("reused descriptor fold at owned Source expiry = %g/%t", weight, found)
		}
		header, found, err := rows.GetEdge(old.Snapshot, old.Generation, otherKey)
		if err != nil || !found {
			t.Fatalf("old pinned Edge header = %+v/%t/%v", header, found, err)
		}
		prior, err := rows.LiveSourceSummary(ctx, old.Rows(), graphstore.EdgeEntry[string]{Key: otherKey, Edge: header}, sourceProofAt, true)
		if err != nil || prior.Weight != originalFold || prior.Count != 1 {
			t.Fatalf("old pinned fold = %+v/%v", prior, err)
		}
		wantOtherWeight = originalFold
	}
	if disjointFinite {
		assertFiniteVertexOmitted(target)
		checkFiniteCut(old)
		if err := target.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			checkFiniteCut(view)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	tip, _ := target.log.LastSeq()
	// The existing contiguous catch-up drains the retained future slot only
	// after selecting the covering Snapshot boundary.
	if tip != before+2 || requireCommittedOriginSequence(t, receiver, ownerOrigin) != 2 || requireCommittedOriginSequence(t, receiver, otherOrigin) != 1 || receiver.pendingCount != 0 || receiver.publicationFaultCount != 0 {
		t.Fatalf("selected cut has tip=%d origin=%d pending=%d faults=%d", tip, requireCommittedOriginSequence(t, receiver, ownerOrigin), receiver.pendingCount, receiver.publicationFaultCount)
	}
	if replay != nil {
		graphRows := func(runtime *ServingRuntime) map[string][]byte {
			t.Helper()
			result := make(map[string][]byte)
			if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				for row, err := range view.Rows().Records(ctx) {
					if err != nil {
						return err
					}
					if row.Key[0] == 'G' {
						result[string(row.Key[9:])] = bytes.Clone(row.Value)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			return result
		}
		if got, want := graphRows(target), graphRows(replay); !maps.EqualFunc(got, want, bytes.Equal) {
			t.Fatalf("covered Source changed ordinary GraphOnly durable replay: got %x, want %x", got, want)
		}
	}
	if err := target.Close(); err != nil {
		t.Fatal(err)
	}
	target = open(dir, receiverNode, true)
	if durableD3 {
		assertDurableD3(target)
	}
	if disjointFinite {
		assertFiniteVertexOmitted(target)
		if err := target.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			checkFiniteCut(view)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if walOnly && requireCommittedOriginSequence(t, target.Executor(), walOrigin) != 1 {
		t.Fatal("reopen lost the additional WAL-only owner cutoff")
	}
	if requireCommittedOriginSequence(t, target.Executor(), ownerOrigin) != 2 || requireCommittedOriginSequence(t, target.Executor(), otherOrigin) != 1 {
		t.Fatal("reopen lost covered owner or tail cutoff")
	}
	if weight, found := target.graph.GetWeight(key.Tail, key.Head); !found || weight != wantKeyWeight {
		t.Fatalf("reopened Edge = %g/%t, want weight %g", weight, found, wantKeyWeight)
	}
	if weight, found := target.graph.GetWeight(otherKey.Tail, otherKey.Head); !found || weight != wantOtherWeight {
		t.Fatalf("reopened other Edge = %g/%t, want weight %g", weight, found, wantOtherWeight)
	}
	if _, found := target.graph.GetVertex(deferredKey); !found {
		t.Fatal("reopen lost the original queued tail")
	}
	entries := mustRetainedPayloads(t, target.log)
	if len(entries) != 1 || entries[0].Seq != tip {
		t.Fatalf("reopened relay after Snapshot and catch-up = %+v", entries)
	}
	if mutation, ok := graphMutationFromLog(entries[0].Op); !ok || !proto.Equal(mutation, tail) {
		t.Fatalf("reopened relay changed original queued tail: %v", mutation)
	}
	if err := target.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		for _, owner := range owners {
			if err := verifySnapshotPendingSource(ctx, view.Snapshot, view.Generation, owner, sourceProofAt); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("reopened Source bytes = %v", err)
	}
}

func TestTarpVertexSnapshotMergesSeededCutAndReopens(t *testing.T) {
	ctx := t.Context()
	sourceID, targetID := hlc.NodeID{1}, hlc.NodeID{2}
	source, writer := openTarpTestRuntime(t, filepath.Join(t.TempDir(), "source"), 8)
	value := func(key, payload string) *pb.Vertex {
		return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: payload}}
	}
	if _, err := writer.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
		value("imported", "remoteneedle"), value("overlap", "stalevalue"),
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
		Key: "source-expired", Expiration: timestamppb.New(time.Now().Add(-time.Hour)),
	}}); err != nil {
		t.Fatal(err)
	}
	targetDir := filepath.Join(t.TempDir(), "target")
	var abortInstall context.CancelFunc
	openTarget := func() (*ServingRuntime, *Executor) {
		graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0)
		graph.EnableSearchIndex(func(key string, v *pb.Vertex) search.Document {
			if key == "imported" && abortInstall != nil {
				abortInstall()
			}
			return search.Text(v.GetString_())
		}, strings.Compare)
		return openTarpTestGraph(t, targetDir, 8, targetID, graph)
	}
	target, receiver := openTarget()
	receiver.WithTombstoneTTL(time.Hour)
	if _, err := receiver.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
		value("overlap", "newerlocal"), value("resident", "localneedle"), value("d4-victim", "gonepayload"),
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := receiver.DeleteVertex(ctx, &pb.DeleteVertexRequest{Key: "deleted"}); err != nil {
		t.Fatal(err)
	}
	receiver.WithTombstoneTTL(time.Nanosecond)
	if _, err := receiver.DeleteVertex(ctx, &pb.DeleteVertexRequest{Key: "seeded-expired-d4"}); err != nil {
		t.Fatal(err)
	}
	receiver.WithTombstoneTTL(time.Hour)
	writer.WithTombstoneTTL(time.Hour)
	if _, err := writer.DeleteVertex(ctx, &pb.DeleteVertexRequest{Key: "d4-victim"}); err != nil {
		t.Fatal(err)
	}
	sink := new(snapshotFrameSink)
	if err := source.Replication().Snapshot(ctx, &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}, sink); err != nil {
		t.Fatal(err)
	}
	old, err := target.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := old.Close(); err != nil {
			t.Error(err)
		}
	}()
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	floor := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: "deleted"}
	elapsedFloor := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: "seeded-expired-d4"}
	importedFloor := graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: "source-expired"}
	importedD4 := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: "d4-victim"}
	var wireD4 *pb.SnapshotVertexTombstone
	for _, frame := range sink.frames {
		if marker := frame.GetVertexTombstone(); marker.GetKey() == importedD4.Key {
			wireD4 = marker
		}
	}
	if wireD4 == nil {
		t.Fatal("producer emitted no Vertex D4")
	}
	priorFloor, found, err := rows.GetFloor(old.Snapshot, old.Generation, floor)
	if err != nil || !found {
		t.Fatalf("seeded D4 = %+v/%t/%v", priorFloor, found, err)
	}
	if got, found, err := rows.GetFloor(old.Snapshot, old.Generation, elapsedFloor); err != nil || !found || got.Expiration.After(time.Now()) {
		t.Fatalf("old generation lacks its physically retained elapsed D4: %+v/%t/%v", got, found, err)
	}
	scratch, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	spool := replication.GraphSnapshotSpoolConfig{Directory: scratch, MaxDiskBytes: 8 << 20, MaxFrameBytes: 1 << 20}
	probe := &initialSnapshotTargetProbe{Executor: receiver}
	installer := replication.NewStoredGraphOnlySnapshotInstaller(receiver, target.graph, probe, spool)
	empty, emptyReceiver := openTarpTestGraph(t, filepath.Join(t.TempDir(), "empty-target"), 8, hlc.NodeID{3},
		graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0))
	emptyProbe := &initialSnapshotTargetProbe{Executor: emptyReceiver}
	emptyInstaller := replication.NewStoredGraphOnlySnapshotInstaller(emptyReceiver, empty.graph, emptyProbe, spool)
	if result, err := emptyInstaller.Install(ctx, &initialSnapshotTestStream{frames: sink.frames}); err != nil ||
		!emptyProbe.installed || result.Graph.VertexTombstones != 1 {
		t.Fatalf("Vertex D4 on empty target = %+v, direct=%t, err=%v", result, emptyProbe.installed, err)
	}
	if err := empty.Close(); err != nil {
		t.Fatal(err)
	}
	rejectedCtx, reject := context.WithCancel(ctx)
	defer reject()
	abortInstall = reject
	rejected, err := installer.Install(rejectedCtx, &initialSnapshotTestStream{frames: sink.frames})
	abortInstall = nil
	if !errors.Is(err, context.Canceled) || rejected.Header != nil || probe.installed || !receiver.SnapshotRepairRequired() {
		t.Fatalf("canceled seeded stage = %+v, direct=%t, err=%v", rejected, probe.installed, err)
	}
	view, err := target.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	activeGeneration, activeRevision := view.Generation, view.Revision
	if err := view.Close(); err != nil || activeGeneration != old.Generation || activeRevision != old.Revision ||
		receiver.LocalSeq(sourceID) != 0 || receiver.LocalSeq(targetID) != 3 {
		t.Fatalf("canceled stage changed active generation/revision or origins: %d/%d, %v", activeGeneration, activeRevision, err)
	}
	result, err := installer.Install(ctx, &initialSnapshotTestStream{frames: sink.frames})
	if err != nil || !probe.installed || result.Graph != (replication.SnapshotGraphCounts{Vertices: 2, VertexCausalBarriers: 1, VertexTombstones: 1}) {
		t.Fatalf("seeded Snapshot = %+v, direct=%t, err=%v", result, probe.installed, err)
	}
	if _, found, err := rows.GetVertex(old.Snapshot, old.Generation, "imported"); err != nil || found {
		t.Fatalf("old pinned cut contains incoming Vertex: %t/%v", found, err)
	}
	if _, found, err := rows.GetFloor(old.Snapshot, old.Generation, elapsedFloor); err != nil || !found {
		t.Fatalf("selected Snapshot changed the old D4 pin: %t/%v", found, err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		for key, want := range map[string]string{"imported": "remoteneedle", "resident": "localneedle", "overlap": "newerlocal"} {
			got, err := receiver.GetVertex(ctx, &pb.GetVertexRequest{Key: key})
			if err != nil || got.GetVertex().GetString_() != want {
				t.Fatalf("Vertex %q = %v, %v want %q", key, got, err, want)
			}
		}
		if receiver.LocalSeq(sourceID) != 3 || receiver.LocalSeq(targetID) != 3 {
			t.Fatalf("seeded snapshot origins = %d/%d", receiver.LocalSeq(sourceID), receiver.LocalSeq(targetID))
		}
		opts := search.MatchOptions{Mode: search.MatchAll}
		for query, key := range map[string]string{"remoteneedle": "imported", "localneedle": "resident", "newerlocal": "overlap"} {
			if got := target.graph.SearchVerticesMatch(query, 3, "", opts, false); len(got) != 1 || got[0].ID != key {
				t.Fatalf("Search %q = %+v, want %q", query, got, key)
			}
		}
		if got := target.graph.SearchVerticesMatch("stalevalue", 3, "", opts, false); len(got) != 0 {
			t.Fatalf("Search indexed suppressed Vertex: %+v", got)
		}
		if got, err := receiver.GetVertex(ctx, &pb.GetVertexRequest{Key: "d4-victim"}); connect.CodeOf(err) != connect.CodeNotFound || got != nil {
			t.Fatalf("received Delete left a Vertex: %v/%v", got, err)
		}
		if err := target.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
			if _, found, err := rows.GetFloor(snap, gen, elapsedFloor); err != nil || found {
				t.Fatalf("normalized selected graph preserved elapsed D4: %t/%v", found, err)
			}
			got, found, err := rows.GetFloor(snap, gen, floor)
			if err != nil || !found || got != priorFloor {
				t.Fatalf("inherited D4 = %+v/%t/%v, want %+v", got, found, err, priorFloor)
			}
			got, found, err = rows.GetFloor(snap, gen, importedFloor)
			if err != nil || !found || got.HLC.NodeID != sourceID || !got.Expiration.IsZero() {
				t.Fatalf("imported VertexBarrier = %+v/%t/%v", got, found, err)
			}
			got, found, err = rows.GetFloor(snap, gen, importedD4)
			if err != nil || !found || got.HLC != hlcFromProto(wireD4.GetHlc()) || !got.Expiration.Equal(wireD4.GetExpiration().AsTime()) {
				t.Fatalf("imported VertexD4 = %+v/%t/%v", got, found, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	check()
	if err := target.Close(); err != nil {
		t.Fatal(err)
	}
	target, receiver = openTarget()
	check()
	// A clean cold mixed receiver still accepts a Vertex-only source.
	if _, err := receiver.AddEdge(ctx, &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: "resident", Head: "overlap", Weight: 3}}); err != nil {
		t.Fatal(err)
	}
	if err := target.Close(); err != nil {
		t.Fatal(err)
	}
	target, receiver = openTarget()
	probe = &initialSnapshotTargetProbe{Executor: receiver}
	installer = replication.NewStoredGraphOnlySnapshotInstaller(receiver, target.graph, probe, spool)
	if _, err := installer.Install(ctx, &initialSnapshotTestStream{frames: sink.frames}); err != nil || !probe.installed {
		t.Fatalf("clean Edge-containing base = direct %t, err %v", probe.installed, err)
	}
	edge, err := receiver.GetEdge(ctx, &pb.GetEdgeRequest{Tail: "resident", Head: "overlap"})
	if err != nil || edge.GetEdge().GetWeight() != 3 {
		t.Fatalf("retained Edge after cold copy = %v, %v", edge, err)
	}
	// An incoming Edge requires causal Edge replay on a seeded receiver.
	if _, err := writer.AddEdge(ctx, &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: "imported", Head: "overlap", Weight: 2}}); err != nil {
		t.Fatal(err)
	}
	mixed := new(snapshotFrameSink)
	if err := source.Replication().Snapshot(ctx, &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}, mixed); err != nil {
		t.Fatal(err)
	}
	probe.installed = false
	if _, err := installer.Install(ctx, &initialSnapshotTestStream{frames: mixed.frames}); err != nil || !probe.installed {
		t.Fatalf("incoming ordinary Edge = direct %t, err %v", probe.installed, err)
	}
	edge, err = receiver.GetEdge(ctx, &pb.GetEdgeRequest{Tail: "imported", Head: "overlap"})
	if err != nil || edge.GetEdge().GetWeight() != 2 {
		t.Fatalf("incoming ordinary Edge = %v, %v", edge, err)
	}
	if err := target.Close(); err != nil {
		t.Fatal(err)
	}
	target, receiver = openTarget()
	if _, err := writer.AddEdge(ctx, &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: "imported", Head: "overlap", Weight: 3}}); err != nil {
		t.Fatal(err)
	}
	protected := new(snapshotFrameSink)
	if err := source.Replication().Snapshot(ctx, &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}, protected); err != nil {
		t.Fatal(err)
	}
	for _, frame := range protected.frames {
		if edge := frame.GetEdge(); edge != nil {
			edge.NoEndpointCreation = true
		}
	}
	probe = &initialSnapshotTargetProbe{Executor: receiver}
	installer = replication.NewStoredGraphOnlySnapshotInstaller(receiver, target.graph, probe, spool)
	if _, err := installer.Install(ctx, &initialSnapshotTestStream{frames: protected.frames}); err != nil || !probe.installed {
		t.Fatalf("incoming protected Adds = direct %t, err %v", probe.installed, err)
	}
	edge, err = receiver.GetEdge(ctx, &pb.GetEdgeRequest{Tail: "imported", Head: "overlap"})
	if err != nil || edge.GetEdge().GetWeight() != 5 || receiver.LocalSeq(sourceID) != 5 {
		t.Fatalf("protected Add overlap = %v, %v, source seq %d", edge, err, receiver.LocalSeq(sourceID))
	}

	if _, err := writer.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "imported", Head: "overlap", Weight: 11}}); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.AddEdge(ctx, &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: "imported", Head: "overlap", Weight: 4}}); err != nil {
		t.Fatal(err)
	}
	if _, err := receiver.AddEdge(ctx, &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: "imported", Head: "overlap", Weight: 7}}); err != nil {
		t.Fatal(err)
	}
	if err := target.Close(); err != nil {
		t.Fatal(err)
	}
	target, receiver = openTarget()
	reset := new(snapshotFrameSink)
	if err := source.Replication().Snapshot(ctx, &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}, reset); err != nil {
		t.Fatal(err)
	}
	var wireBarrier *pb.SnapshotEdgeCausalBarrier
	var wireEdge *pb.SnapshotEdge
	for _, frame := range reset.frames {
		if barrier := frame.GetEdgeCausalBarrier(); barrier.GetTail() == "imported" && barrier.GetHead() == "overlap" {
			wireBarrier = barrier
		}
		if captured := frame.GetEdge(); captured.GetTail() == "imported" && captured.GetHead() == "overlap" {
			wireEdge = captured
			wireEdge.NoEndpointCreation = true
		}
	}
	if wireBarrier == nil || wireEdge == nil || len(wireEdge.GetContributions()) != 2 ||
		len(wireEdge.GetContributions()[0].GetContribId()) != 0 || len(wireEdge.GetContributions()[1].GetContribId()) == 0 {
		t.Fatalf("source did not send a reset-first Edge and its barrier: %+v, %+v", wireEdge, wireBarrier)
	}
	probe = &initialSnapshotTargetProbe{Executor: receiver}
	installer = replication.NewStoredGraphOnlySnapshotInstaller(receiver, target.graph, probe, spool)
	if result, err := installer.Install(ctx, &initialSnapshotTestStream{frames: reset.frames}); err != nil ||
		!probe.installed || result.Graph.EdgeCausalBarriers != 1 || result.Graph.Edges != 1 {
		t.Fatalf("protected reset Snapshot = %+v, direct=%t, err=%v", result, probe.installed, err)
	}
	checkReset := func() {
		t.Helper()
		got, err := receiver.GetEdge(ctx, &pb.GetEdgeRequest{Tail: "imported", Head: "overlap"})
		if err != nil || got.GetEdge().GetWeight() != 22 || receiver.LocalSeq(sourceID) != 7 || receiver.LocalSeq(targetID) != 5 {
			t.Fatalf("protected reset = %v/%v, origins=%d/%d", got, err, receiver.LocalSeq(sourceID), receiver.LocalSeq(targetID))
		}
		key := graphstore.EdgeKey[string]{Tail: "imported", Head: "overlap"}
		if err := target.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
			floor := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: key.Tail, Head: key.Head}
			if _, found, err := rows.GetFloor(snap, gen, floor); err != nil || found {
				t.Fatalf("same-stamp reset left its causal barrier: found=%t, err=%v", found, err)
			}
			header, found, err := rows.GetEdge(snap, gen, key)
			if err != nil || !found || header.HLC != hlcFromProto(wireBarrier.GetHlc()) {
				t.Fatalf("retained reset header = %+v, found=%t, err=%v", header, found, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	checkReset()
	if err := target.Close(); err != nil {
		t.Fatal(err)
	}
	target, receiver = openTarget()
	checkReset()
	wireEdge.Contributions[0], wireEdge.Contributions[1] = wireEdge.Contributions[1], wireEdge.Contributions[0]
	probe = &initialSnapshotTargetProbe{Executor: receiver}
	installer = replication.NewStoredGraphOnlySnapshotInstaller(receiver, target.graph, probe, spool)
	if _, err := installer.Install(ctx, &initialSnapshotTestStream{frames: reset.frames}); err != nil || !probe.installed {
		t.Fatalf("reset after Add = direct %t, err %v", probe.installed, err)
	}
	checkReset()
	wireEdge.Contributions[0].Expiration = timestamppb.New(time.Now().Add(-time.Hour))
	probe.installed = false
	if _, err := installer.Install(ctx, &initialSnapshotTestStream{frames: reset.frames}); err != nil || !probe.installed {
		t.Fatalf("elapsed Add before reset = direct %t, err %v", probe.installed, err)
	}
	checkReset()
	wireEdge.Contributions[0].Expiration = nil
	wireEdge.Contributions[1].Expiration = timestamppb.New(time.Now().Add(-time.Hour))
	probe.installed = false
	if _, err := installer.Install(ctx, &initialSnapshotTestStream{frames: reset.frames}); err != nil || !probe.installed {
		t.Fatalf("elapsed reset with live Adds = direct %t, err %v", probe.installed, err)
	}
	edge, err = receiver.GetEdge(ctx, &pb.GetEdgeRequest{Tail: "imported", Head: "overlap"})
	if err != nil || edge.GetEdge().GetWeight() != 11 || receiver.LocalSeq(sourceID) != 7 {
		t.Fatalf("elapsed reset did not retain both newer Adds: %v/%v, origin=%d", edge, err, receiver.LocalSeq(sourceID))
	}
	if err := target.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		floorKey := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: "imported", Head: "overlap"}
		floor, found, err := rows.GetFloor(snap, gen, floorKey)
		if err != nil || !found || floor.HLC != hlcFromProto(wireBarrier.GetHlc()) || !floor.Expiration.IsZero() {
			t.Fatalf("elapsed reset lost permanent EdgeBarrier: %+v/%t/%v", floor, found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestTarpGraphSnapshotPreservesReclaimedVertexExpiryWatermark(t *testing.T) {
	ctx := t.Context()
	sourceID, targetID := hlc.NodeID{1}, hlc.NodeID{2}
	source, writer := openTarpTestRuntime(t, filepath.Join(t.TempDir(), "source"), 8)
	value := func(key string) *pb.Vertex {
		return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: key}}
	}
	if _, err := writer.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
		value("imported"), value("other"),
	}}); err != nil {
		t.Fatal(err)
	}
	sink := new(snapshotFrameSink)
	if err := source.Replication().Snapshot(ctx, &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}, sink); err != nil {
		t.Fatal(err)
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	// Evaluate physical expiry at this exact future boundary, then run
	// selection with the real, earlier wall clock.
	deadline := time.Now().Add(time.Hour).Round(0)
	floor := graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: "elapsed"}
	for _, direct := range []bool{true, false} {
		name := "unordered fallback"
		if direct {
			name = "ordered stage"
		}
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "target")
			var cancelSearch context.CancelFunc
			open := func() (*ServingRuntime, *Executor) {
				graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0)
				graph.EnableSearchIndex(func(key string, v *pb.Vertex) search.Document {
					if key == "imported" && cancelSearch != nil {
						cancelSearch()
					}
					return search.Text(v.GetString_())
				}, strings.Compare)
				return openTarpTestGraph(t, dir, 8, targetID, graph)
			}
			target, receiver := open()
			expiring := value("elapsed")
			expiring.Expiration = timestamppb.New(deadline)
			if _, err := receiver.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{value("head"), value("tail"), expiring}}); err != nil {
				t.Fatal(err)
			}
			if _, err := receiver.AddEdge(ctx, &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: "tail", Head: "head", Weight: 3}}); err != nil {
				t.Fatal(err)
			}
			if err := rows.ReclaimExpired(ctx, target.GraphStore(), deadline); err != nil {
				t.Fatal(err)
			}
			if err := target.Close(); err != nil {
				t.Fatal(err)
			}
			target, receiver = open()
			old, err := target.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := old.Close(); err != nil {
					t.Error(err)
				}
			}()
			oldFloor, found, err := rows.GetFloor(old.Snapshot, old.Generation, floor)
			if err != nil || !found || oldFloor.HLC.NodeID != targetID {
				t.Fatalf("physically expired floor = %+v/%t/%v", oldFloor, found, err)
			}
			check := func(view *graphstore.ReadView, imported bool) {
				t.Helper()
				got, err := graphstore.VertexExpiryWatermark(ctx, view.Snapshot, view.Generation)
				if err != nil || !got.Equal(deadline) {
					t.Fatalf("generation %d expiry watermark = %v/%v, want %v", view.Generation, got, err, deadline)
				}
				if err := checkTarpSearchTime(ctx, view.Snapshot, view.Generation, deadline.Add(-time.Nanosecond)); !errors.Is(err, search.ErrIndexIncomplete) {
					t.Fatalf("generation %d Search answered below reclaimed deadline: %v", view.Generation, err)
				}
				if err := checkTarpSearchTime(ctx, view.Snapshot, view.Generation, deadline); err != nil {
					t.Fatalf("generation %d Search refused exact reclaimed deadline: %v", view.Generation, err)
				}
				if _, present, err := rows.GetVertex(view.Snapshot, view.Generation, "elapsed"); err != nil || present {
					t.Fatalf("generation %d resurrected expired Vertex: present=%t err=%v", view.Generation, present, err)
				}
				if retained, present, err := rows.GetFloor(view.Snapshot, view.Generation, floor); err != nil || !present || retained != oldFloor {
					t.Fatalf("generation %d expired Vertex floor = %+v/%t/%v, want %+v", view.Generation, retained, present, err, oldFloor)
				}
				if _, found, err := rows.GetVertex(view.Snapshot, view.Generation, "imported"); err != nil || found != imported {
					t.Fatalf("generation %d imported Vertex exists=%t/%v, want %t", view.Generation, found, err, imported)
				}
			}
			check(old, false)
			scratch, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(scratch, 0700); err != nil {
				t.Fatal(err)
			}
			spool := replication.GraphSnapshotSpoolConfig{Directory: scratch, MaxDiskBytes: 8 << 20, MaxFrameBytes: 1 << 20}
			probe := &initialSnapshotTargetProbe{Executor: receiver}
			installer := replication.NewStoredGraphOnlySnapshotInstaller(receiver, target.graph, probe, spool)
			frames := append([]*pb.SnapshotResponse(nil), sink.frames...)
			if direct {
				cancelCtx, cancel := context.WithCancel(ctx)
				defer cancel()
				cancelSearch = cancel
				_, err := installer.Install(cancelCtx, &initialSnapshotTestStream{frames: frames})
				cancelSearch = nil
				if !errors.Is(err, context.Canceled) || probe.installed || receiver.LocalSeq(sourceID) != 0 {
					t.Fatalf("canceled hidden stage = %v, direct=%t, origin=%d", err, probe.installed, receiver.LocalSeq(sourceID))
				}
				if err := target.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
					check(view, false)
					if view.Generation != old.Generation || view.Revision != old.Revision {
						t.Fatal("canceled stage selected a new cut")
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			} else {
				if len(frames) != 4 || frames[1].GetVertex() == nil || frames[2].GetVertex() == nil {
					t.Fatal("expected two ordered Vertex frames")
				}
				frames[1], frames[2] = frames[2], frames[1]
			}
			result, err := installer.Install(ctx, &initialSnapshotTestStream{frames: frames})
			if err != nil || result.Graph.Vertices != 2 || probe.installed != direct || receiver.LocalSeq(sourceID) != 1 || receiver.LocalSeq(targetID) != 2 {
				t.Fatalf("Snapshot = %+v, direct=%t/%t, origin=%d/%d, err=%v",
					result, probe.installed, direct, receiver.LocalSeq(sourceID), receiver.LocalSeq(targetID), err)
			}
			check(old, false)
			checkSelected := func() {
				t.Helper()
				if err := target.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
					check(view, true)
					if view.Generation == old.Generation {
						t.Fatal("Snapshot did not select a new generation")
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				got, err := receiver.GetEdge(ctx, &pb.GetEdgeRequest{Tail: "tail", Head: "head"})
				if err != nil || got.GetEdge().GetWeight() != 3 {
					t.Fatalf("selected cut lost local Edge: %v/%v", got, err)
				}
				if got := target.graph.SearchVerticesMatch("imported", 3, "", search.MatchOptions{Mode: search.MatchAll}, false); len(got) != 1 || got[0].ID != "imported" {
					t.Fatalf("selected cut Search lost imported Vertex: %+v", got)
				}
			}
			checkSelected()
			if err := old.Close(); err != nil {
				t.Fatal(err)
			}
			if err := target.Close(); err != nil {
				t.Fatal(err)
			}
			target, receiver = open()
			checkSelected()
		})
	}
}

func TestTarpNativeSnapshotReusesCoveredPermanentAddDescriptors(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		multiple, changedGraph bool
	}{
		{name: "one existing bucket"},
		{name: "two existing buckets", multiple: true},
		{name: "changed Graph falls back", multiple: true, changedGraph: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			sourceID, targetID, seedID, ownerID := hlc.NodeID{1}, hlc.NodeID{2}, hlc.NodeID{3}, hlc.NodeID{4}
			open := func(dir string, id hlc.NodeID) *ServingRuntime {
				t.Helper()
				g := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0)
				rt, err := OpenGraphDatabase(ctx, dir, id, g, mutationlog.Options{Capacity: 16}, keyspace.Version)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = rt.Close() })
				return rt
			}
			dir := t.TempDir()
			target, source := open(dir, targetID), open(t.TempDir(), sourceID)
			receiver := target.Executor()
			key := graphstore.EdgeKey[string]{Tail: "data:tail", Head: "data:head"}
			other := graphstore.EdgeKey[string]{Tail: key.Head, Head: key.Tail}
			now := target.clock.Now().WallNs
			peer := func(id hlc.NodeID, seq uint64, wall int64, op *pb.MutationOp) *pb.Mutation {
				return &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: id[:], Seq: seq, Hlc: newHLC(wall, id), Op: op}
			}
			put := func(keys ...string) *pb.MutationOp {
				vertices := make([]*pb.Vertex, 0, len(keys))
				for _, k := range keys {
					vertices = append(vertices, &pb.Vertex{Key: k})
				}
				return &pb.MutationOp{Op: &pb.MutationOp_PutVertices{PutVertices: &pb.PutVerticesRequest{Vertices: vertices}}}
			}
			const large = 1 << 30
			baseID, otherBase := graphcache.ContribID{0xb1}, graphcache.ContribID{0xb2}
			later, earlier := graphcache.ContribID{0xa2}, graphcache.ContribID{0xa0}
			otherLater, otherEarlier := graphcache.ContribID{0x92}, graphcache.ContribID{0x90}
			edge := func(key graphstore.EdgeKey[string], weight float32) *pb.Edge {
				return &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: weight}
			}
			seedRows := &pb.AddEdgesRequest{Edges: []*pb.Edge{edge(key, large)}, ContribIds: [][]byte{baseID[:]}}
			if tc.multiple {
				// This bucket owns the lower dictionary ID, while the pending
				// batch below first names the opposite endpoint pair.
				seedRows.Edges = append([]*pb.Edge{edge(other, 5)}, seedRows.Edges...)
				seedRows.ContribIds = append([][]byte{otherBase[:]}, seedRows.ContribIds...)
			}
			seed := peer(seedID, 2, now+2, &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdges{AddEdges: seedRows}})
			for _, executor := range []*Executor{receiver, source.Executor()} {
				if err := executor.ApplyMutation(ctx, peer(seedID, 1, now+1, put(key.Tail, key.Head))); err != nil {
					t.Fatal(err)
				}
				if err := executor.ApplyMutation(ctx, seed); err != nil {
					t.Fatal(err)
				}
			}
			pendingRequest := &pb.AddEdgesRequest{
				Edges: []*pb.Edge{edge(key, -large+64), edge(key, 100)}, ContribIds: [][]byte{later[:], earlier[:]},
			}
			wantResults := graphcache.EdgeAddOutcomes{{Accepted: true, Effective: 64}, {Accepted: true, Effective: 192}}
			wantWeights := map[graphstore.EdgeKey[string]]float32{key: 192}
			if tc.multiple {
				pendingRequest.Edges = []*pb.Edge{edge(key, -large+64), edge(other, 7), edge(key, 100), edge(other, 11)}
				pendingRequest.ContribIds = [][]byte{later[:], otherLater[:], earlier[:], otherEarlier[:]}
				wantResults = graphcache.EdgeAddOutcomes{
					{Accepted: true, Effective: 64}, {Accepted: true, Effective: 12},
					{Accepted: true, Effective: 192}, {Accepted: true, Effective: 23},
				}
				wantWeights[other] = 23
			}
			batch := peer(ownerID, 1, now+3, &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdges{AddEdges: pendingRequest}})
			if err := source.Executor().ApplyMutation(ctx, batch); err != nil {
				t.Fatal(err)
			}
			if err := target.tarp.ensureTarpSearchSource(ctx); err != nil {
				t.Fatal(err)
			}
			rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("test: Add not durable")}
			restore := rejectStoredAddStage(t, target, wantResults, rejected)
			err := retainPeerGraphOriginalForTest(t, receiver, batch)
			restore()
			if !errors.Is(err, rejected) || requireCommittedOriginSequence(t, receiver, ownerID) != 0 || receiver.publicationFaultCount != 1 {
				t.Fatalf("failed Add = %v, origin=%d faults=%d", err, requireCommittedOriginSequence(t, receiver, ownerID), receiver.publicationFaultCount)
			}
			pending := receiver.pendingMutations[ownerID][1]
			if pending == nil || !pending.applied || !pending.faulted {
				t.Fatal("definite rejection lost the applied Add owner")
			}
			wantApplied := func(rt *ServingRuntime) {
				t.Helper()
				graph := rt.graph.SnapshotReplication().Graph
				if len(graph.Edges) != len(wantWeights) || rt.graph.StorageError() != nil {
					t.Fatalf("live reader could not stream selected Sources: %+v, %v", graph.Edges, rt.graph.StorageError())
				}
				for _, edge := range graph.Edges {
					key := graphstore.EdgeKey[string]{Tail: edge.Tail, Head: edge.Head}
					expected, known := wantWeights[key]
					if !known || len(edge.Contributions) != 3 {
						t.Fatalf("unexpected selected Edge: %+v", edge)
					}
					if weight, live := rt.graph.GetWeight(key.Tail, key.Head); !live || math.Float32bits(weight) != math.Float32bits(expected) {
						t.Fatalf("live fold for %+v = %g/%t, want %g", key, weight, live, expected)
					}
				}
			}
			wantApplied(target)
			rows, err := graphstorage.Rows()
			if err != nil {
				t.Fatal(err)
			}
			old, err := target.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = old.Close() }()
			last, _ := target.log.LastSeq()
			oldSearch, err := readTarpSearchCut(ctx, old.Snapshot, old.Generation)
			if err != nil {
				t.Fatal(err)
			}
			assertNoAdds := func(view *graphstore.ReadView) {
				t.Helper()
				for i, edge := range pendingRequest.GetEdges() {
					key := graphstore.EdgeKey[string]{Tail: edge.GetTail(), Head: edge.GetHead()}
					id := graphstore.SourceID{ContribID: [24]byte(pendingRequest.GetContribIds()[i])}
					absent, err := rows.SourceAbsentAtOrder(ctx, view.Snapshot, view.Generation, key, id, hlcFromProto(batch.GetHlc()))
					if err != nil || !absent {
						t.Fatalf("predecessor contains owner Source %v at %+v: %t/%v", id, key, !absent, err)
					}
				}
			}
			assertNoAdds(old)
			if tc.changedGraph {
				if err := source.Executor().ApplyMutation(ctx, peer(ownerID, 2, now+4, put("data:changed"))); err != nil {
					t.Fatal(err)
				}
			}
			sink := new(snapshotFrameSink)
			if err := source.Replication().Snapshot(ctx, &pb.SnapshotRequest{
				RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, NamespaceFormat: keyspace.Version,
			}, sink); err != nil {
				t.Fatal(err)
			}

			if !tc.changedGraph {
				func() {
					header := sink.frames[0].GetHeader()
					initial := &initialTarpGraphSnapshot{rows: rows, seededMerge: true, header: header}
					owners, covered, err := receiver.coveredSnapshotAddRepairs(ctx, initial.coversPendingAdd)
					if err != nil || !covered || len(owners) != len(pendingRequest.GetEdges()) {
						t.Fatalf("complete owner proof = %t/%d, %v", covered, len(owners), err)
					}
					initial.pendingAdds = owners
					if err := initial.certifyColdBase(ctx, target.GraphStore(), target.graph); err != nil {
						t.Fatal(err)
					}
					revoked := errors.New("test: final selector authority revoked")
					finish, err := receiver.beginSnapshotInstallChecked(ctx, func() error {
						if receiver.snapshotGenerationAttempted {
							return revoked
						}
						return nil
					}, initial)
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = finish(false) }()
					defer initial.target.Abort()
					defer func() {
						if err := initial.vertexMerge.Close(); err != nil {
							t.Error(err)
						}
					}()
					if err := initial.vertexMerge.Seed(target.graph); err != nil {
						t.Fatal(err)
					}
					if err := initial.vertexMerge.Finish(); err != nil {
						t.Fatal(err)
					}
					if eligible, begin, rebuild, err := initial.projectionEvidence(ctx); err != nil || !eligible || begin == nil || rebuild {
						t.Fatalf("refusal fixture did not reach covered reuse: compare=%t rebuild=%t err=%v", eligible, rebuild, err)
					}
					if err := receiver.ApplySnapshotWatermarks(header.GetCutoffSeqPerOrigin(), hlcFromProto(header.GetCutoffHlc())); err != nil {
						t.Fatal(err)
					}
					if err := finish(true); !errors.Is(err, revoked) {
						t.Fatalf("selector refusal = %v", err)
					}
				}()
				if requireCommittedOriginSequence(t, receiver, ownerID) != 0 || receiver.pendingMutations[ownerID][1] != pending ||
					receiver.publicationFaultCount != 2 || !receiver.SnapshotRepairRequired() {
					t.Fatal("selector refusal released the owner or advanced its frontier")
				}
				if err := target.GraphStore().WithReadView(func(current *graphstore.ReadView) error {
					if current.Generation != old.Generation || current.Revision != old.Revision {
						t.Fatal("selector refusal published the staged graph")
					}
					assertNoAdds(current)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				wantApplied(target)
			}
			scratch, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(scratch, 0700); err != nil {
				t.Fatal(err)
			}
			var events bytes.Buffer
			receiver.logger = slog.New(slog.NewTextHandler(&events, nil))
			probe := &initialSnapshotTargetProbe{Executor: receiver}
			installer := replication.NewStoredGraphOnlySnapshotInstaller(receiver, target.graph, probe,
				replication.GraphSnapshotSpoolConfig{Directory: scratch, MaxDiskBytes: 8 << 20, MaxFrameBytes: 1 << 20})
			if _, err := installer.Install(ctx, &initialSnapshotTestStream{frames: sink.frames}); err != nil || !probe.installed {
				t.Fatalf("covered wire install = %t/%v; %s", probe.installed, err, &events)
			}
			if !strings.Contains(events.String(), fmt.Sprintf("graph_descriptors_reused=%t", !tc.changedGraph)) {
				t.Fatalf("wrong descriptor route: %s", &events)
			}
			wantSeq := uint64(1)
			if tc.changedGraph {
				wantSeq = 2
			}
			checkSelected := func(rt *ServingRuntime) {
				t.Helper()
				wantApplied(rt)
				executor := rt.Executor()
				if requireCommittedOriginSequence(t, executor, ownerID) != wantSeq || executor.publicationFaultCount != 0 || executor.pendingMutations[ownerID] != nil {
					t.Fatal("selection did not acknowledge exactly the covered operation")
				}
				if tip, _ := rt.log.LastSeq(); tip != last+1 {
					t.Fatalf("selected relay = %d, want %d", tip, last+1)
				}
				if err := rt.GraphStore().WithReadView(func(active *graphstore.ReadView) error {
					if active.Generation == old.Generation {
						t.Fatal("selector did not advance")
					}
					if _, err := readTarpSearchCut(ctx, active.Snapshot, active.Generation); !errors.Is(err, tarp.ErrNotFound) {
						t.Fatalf("selected generation inherited Search epoch: %v", err)
					}
					return source.GraphStore().WithReadView(func(expected *graphstore.ReadView) error {
						equal, err := active.Rows().EqualGraph(ctx, expected.Rows())
						if err != nil || !equal {
							t.Fatalf("selected physical Graph differs from sender: %t/%v", equal, err)
						}
						return nil
					})
				}); err != nil {
					t.Fatal(err)
				}
			}
			checkSelected(target)
			assertNoAdds(old)
			if got, err := readTarpSearchCut(ctx, old.Snapshot, old.Generation); err != nil || got != oldSearch {
				t.Fatalf("pinned predecessor Search cut = %+v/%v, want %+v", got, err, oldSearch)
			}
			if err := receiver.ApplyMutation(ctx, batch); connect.CodeOf(err) != connect.CodeUnavailable ||
				!errors.Is(err, errUnprovableOriginal) {
				t.Fatalf("covered Add without a retained Original = %v", err)
			}
			if tip, _ := target.log.LastSeq(); tip != last+1 {
				t.Fatal("covered Add retry advanced the relay")
			}
			if err := old.Close(); err != nil {
				t.Fatal(err)
			}
			if err := target.Close(); err != nil {
				t.Fatal(err)
			}
			checkSelected(open(dir, targetID))
		})
	}
}

func TestTarpNativeSnapshotReusesDescriptorsForNewProtectedSource(t *testing.T) {
	for _, tc := range []struct {
		name                                    string
		multiple, changedVertex, revoke, finite bool
	}{
		{name: "exact Source insertion"},
		{name: "finite Source goes cold with its exact deadline", finite: true},
		{name: "two Sources in one existing bucket", multiple: true},
		{name: "final selector authority revoked with two Sources", multiple: true, revoke: true},
		{name: "mixed Graph change falls back", multiple: true, changedVertex: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			sourceID, targetID, seedID, winnerID := hlc.NodeID{1}, hlc.NodeID{2}, hlc.NodeID{3}, hlc.NodeID{4}
			open := func(dir string, id hlc.NodeID) *ServingRuntime {
				t.Helper()
				graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0)
				rt, err := OpenGraphDatabase(ctx, dir, id, graph, mutationlog.Options{Capacity: 16}, keyspace.Version)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = rt.Close() })
				return rt
			}
			dir := t.TempDir()
			source, target := open(t.TempDir(), sourceID), open(dir, targetID)
			receiver := target.Executor()
			key := graphstore.EdgeKey[string]{Tail: "data:tail", Head: "data:head"}
			now := target.clock.Now().WallNs
			peer := func(origin hlc.NodeID, seq uint64, offset int64, op *pb.MutationOp) *pb.Mutation {
				return &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: origin[:], Seq: seq, Hlc: newHLC(now+offset, origin), Op: op}
			}
			put := func(keys ...string) *pb.MutationOp {
				vertices := make([]*pb.Vertex, 0, len(keys))
				for _, k := range keys {
					vertices = append(vertices, &pb.Vertex{Key: k})
				}
				return &pb.MutationOp{Op: &pb.MutationOp_PutVertices{PutVertices: &pb.PutVerticesRequest{Vertices: vertices}}}
			}
			add := func(id graphcache.ContribID, weight float32) *pb.MutationOp {
				return &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdges{AddEdges: &pb.AddEdgesRequest{
					Edges:      []*pb.Edge{{Tail: key.Tail, Head: key.Head, Weight: weight}},
					ContribIds: [][]byte{id[:]},
				}}}
			}
			const large = 1 << 30
			seed := []*pb.Mutation{
				peer(seedID, 1, 10, put(key.Tail, key.Head)),
				peer(seedID, 2, 20, add(graphcache.ContribID{1}, large)),
				peer(seedID, 3, 40, add(graphcache.ContribID{2}, -large)),
				peer(seedID, 4, 50, add(graphcache.ContribID{3}, 3)),
			}
			for _, executor := range []*Executor{source.Executor(), receiver} {
				for _, mutation := range seed {
					if err := executor.ApplyMutation(ctx, mutation); err != nil {
						t.Fatal(err)
					}
				}
			}
			// The larger ID has the earlier HLC. Both new Sources belong
			// between the old cancelling pair in the durable fold.
			added := []graphcache.SnapshotContribution{
				{ContribID: graphcache.ContribID{5}, HLC: hlc.Timestamp{WallNs: now + 30, NodeID: winnerID}, Weight: 100},
			}
			if tc.finite {
				added[0].Expiration = time.Unix(0, now).Add(time.Hour)
			}
			wantFold := float32(131)
			if tc.multiple {
				added = append(added, graphcache.SnapshotContribution{
					ContribID: graphcache.ContribID{4}, HLC: hlc.Timestamp{WallNs: now + 35, NodeID: winnerID}, Weight: 64,
				})
				wantFold = 259
			}
			for i, row := range added {
				op := add(row.ContribID, row.Weight)
				if !row.Expiration.IsZero() {
					op.GetAddEdges().GetEdges()[0].Expiration = timestamppb.New(row.Expiration)
				}
				mutation := peer(winnerID, uint64(i+1), row.HLC.WallNs-now, op)
				if err := source.Executor().ApplyMutation(ctx, mutation); err != nil {
					t.Fatal(err)
				}
			}
			wantSeq := uint64(len(added))
			if tc.changedVertex {
				wantSeq++
				if err := source.Executor().ApplyMutation(ctx, peer(winnerID, wantSeq, 60, put("data:new"))); err != nil {
					t.Fatal(err)
				}
			}
			if err := target.tarp.ensureTarpSearchSource(ctx); err != nil {
				t.Fatal(err)
			}
			last, _ := target.log.LastSeq()
			rows, err := graphstorage.Rows()
			if err != nil {
				t.Fatal(err)
			}
			old, err := target.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			oldOpen := true
			defer func() {
				if oldOpen {
					if err := old.Close(); err != nil {
						t.Error(err)
					}
				}
			}()
			oldSearch, err := readTarpSearchCut(ctx, old.Snapshot, old.Generation)
			if err != nil {
				t.Fatal(err)
			}
			assertOld := func() {
				t.Helper()
				for _, row := range added {
					rawID := graphstore.SourceID{ContribID: [24]byte(row.ContribID)}
					absent, err := rows.SourceAbsentAtOrder(ctx, old.Snapshot, old.Generation, key, rawID, row.HLC)
					if err != nil || !absent {
						t.Fatalf("pinned predecessor Source %v absent = %t/%v", rawID, absent, err)
					}
				}
				recovery := rows.Recovery(old.Rows())
				header, found, err := recovery.GetEdge(key)
				if err != nil || !found {
					t.Fatalf("pinned predecessor Edge = %t/%v", found, err)
				}
				fold, err := recovery.SummarizeEdgeSources(ctx, key, header, time.Now())
				if err != nil || fold.Count != 3 || fold.Weight != 3 {
					t.Fatalf("pinned predecessor fold = %+v/%v", fold.EdgeSummary, err)
				}
				if got, err := readTarpSearchCut(ctx, old.Snapshot, old.Generation); err != nil || got != oldSearch {
					t.Fatalf("pinned predecessor Search cut = %+v/%v, want %+v", got, err, oldSearch)
				}
			}
			assertFold := func(rt *ServingRuntime, want float32) {
				t.Helper()
				if fold, live := rt.graph.GetWeight(key.Tail, key.Head); !live || math.Float32bits(fold) != math.Float32bits(want) {
					t.Fatalf("live fold = %g/%t, want %g", fold, live, want)
				}
			}
			assertOld()
			assertFold(target, 3)
			// The 64 rounds up after the earlier 100 rounds to 128.
			// Reversing those two Sources would leave the fold at 131.
			assertFold(source, wantFold)
			sink := new(snapshotFrameSink)
			if err := source.Replication().Snapshot(ctx, &pb.SnapshotRequest{
				RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, NamespaceFormat: keyspace.Version,
			}, sink); err != nil {
				t.Fatal(err)
			}
			if tc.multiple {
				var wireOrder []graphcache.ContribID
				for _, frame := range sink.frames {
					for _, source := range frame.GetEdge().GetContributions() {
						for _, row := range added {
							if bytes.Equal(source.GetContribId(), row.ContribID[:]) {
								wireOrder = append(wireOrder, row.ContribID)
							}
						}
					}
				}
				if !slices.Equal(wireOrder, []graphcache.ContribID{added[1].ContribID, added[0].ContribID}) {
					t.Fatalf("wire must exercise reverse order of the two added HLCs, got %v", wireOrder)
				}
			}
			if tc.revoke {
				func() {
					header := sink.frames[0].GetHeader()
					initial := &initialTarpGraphSnapshot{rows: rows, header: header, seededMerge: true}
					if err := initial.certifyColdBase(ctx, target.GraphStore(), target.graph); err != nil {
						t.Fatal(err)
					}
					revoked := errors.New("test: withdraw final selection authority")
					reachedSelector := false
					finish, err := receiver.beginSnapshotInstallChecked(ctx, func() error {
						if receiver.snapshotGenerationAttempted {
							reachedSelector = true
							return revoked
						}
						return nil
					}, initial)
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = finish(false) }()
					defer initial.target.Abort()
					defer func() {
						if err := initial.vertexMerge.Close(); err != nil {
							t.Error(err)
						}
					}()
					if err := initial.vertexMerge.Seed(target.graph); err != nil {
						t.Fatal(err)
					}
					if err := initial.vertexMerge.Edge(key, true, func(yield func(graphcache.SnapshotContribution) error) error {
						for _, row := range slices.Backward(added) {
							if err := yield(row); err != nil {
								return err
							}
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					if err := initial.vertexMerge.Finish(); err != nil {
						t.Fatal(err)
					}
					if err := receiver.ApplySnapshotWatermarks(header.GetCutoffSeqPerOrigin(), hlcFromProto(header.GetCutoffHlc())); err != nil {
						t.Fatal(err)
					}
					if err := finish(true); !reachedSelector || !errors.Is(err, revoked) {
						t.Fatalf("final selector refusal = %t/%v", reachedSelector, err)
					}
					if initial.graph != nil {
						t.Fatal("selector refusal allocated a detached Graph")
					}
				}()
				if requireCommittedOriginSequence(t, receiver, winnerID) != 0 || receiver.publicationFaultCount != 1 {
					t.Fatal("selector refusal advanced the winner or cleared the fence")
				}
				if tip, _ := target.log.LastSeq(); tip != last {
					t.Fatal("selector refusal advanced the relay")
				}
				if err := target.GraphStore().WithReadView(func(active *graphstore.ReadView) error {
					if active.Generation != old.Generation || active.Revision != old.Revision {
						t.Fatal("selector refusal published the hidden generation")
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				assertFold(target, 3)
				assertOld()
				if err := old.Close(); err != nil {
					t.Fatal(err)
				}
				oldOpen = false
				if err := target.Close(); err != nil {
					t.Fatal(err)
				}
				reopened := open(dir, targetID)
				assertFold(reopened, 3)
				if requireCommittedOriginSequence(t, reopened.Executor(), winnerID) != 0 {
					t.Fatal("reopen advanced the rejected winner")
				}
				if tip, _ := reopened.log.LastSeq(); tip != last {
					t.Fatal("reopen advanced the rejected relay")
				}
				return
			}
			var events bytes.Buffer
			receiver.logger = slog.New(slog.NewTextHandler(&events, nil))
			scratch, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(scratch, 0700); err != nil {
				t.Fatal(err)
			}
			probe := &initialSnapshotTargetProbe{Executor: receiver}
			installer := replication.NewStoredGraphOnlySnapshotInstaller(receiver, target.graph, probe,
				replication.GraphSnapshotSpoolConfig{Directory: scratch, MaxDiskBytes: 8 << 20, MaxFrameBytes: 1 << 20})
			if _, err := installer.Install(ctx, &initialSnapshotTestStream{frames: sink.frames}); err != nil || !probe.installed {
				t.Fatalf("native install = %t/%v; %s", probe.installed, err, &events)
			}
			if !strings.Contains(events.String(), fmt.Sprintf("graph_descriptors_reused=%t", !tc.changedVertex)) {
				t.Fatalf("wrong descriptor route: %s", &events)
			}
			checkSelected := func(rt *ServingRuntime) {
				t.Helper()
				assertFold(rt, wantFold)
				graph := rt.graph.SnapshotReplication().Graph
				if len(graph.Edges) != 1 || len(graph.Edges[0].Contributions) != 3+len(added) || rt.graph.StorageError() != nil {
					t.Fatalf("active cold reader did not see all selected Sources: %+v/%v", graph.Edges, rt.graph.StorageError())
				}
				for _, row := range added {
					if !slices.ContainsFunc(graph.Edges[0].Contributions, func(c graphcache.SnapshotContribution) bool {
						return c.ContribID == row.ContribID && c.HLC == row.HLC && c.Weight == row.Weight && c.Expiration.Equal(row.Expiration)
					}) {
						t.Fatalf("active cold reader lost exact Source %+v", row)
					}
				}
				if seq := requireCommittedOriginSequence(t, rt.Executor(), winnerID); seq != wantSeq {
					t.Fatalf("selected origin frontier = %d, want %d", seq, wantSeq)
				}
				if tip, _ := rt.log.LastSeq(); tip != last+1 {
					t.Fatalf("selected relay = %d, want %d", tip, last+1)
				}
				if err := rt.GraphStore().WithReadView(func(active *graphstore.ReadView) error {
					if active.Generation == old.Generation {
						t.Fatal("selector did not advance")
					}
					if _, err := readTarpSearchCut(ctx, active.Snapshot, active.Generation); !errors.Is(err, tarp.ErrNotFound) {
						t.Fatalf("selected generation inherited Search epoch: %v", err)
					}
					if tc.finite {
						at := added[0].Expiration
						before, err := rows.EdgeAt(ctx, active.Rows(), key, at.Add(-time.Nanosecond))
						if err != nil || !before.Found || before.Weight != wantFold {
							t.Fatalf("fold before Source expiry = %+v/%v", before, err)
						}
						after, err := rows.EdgeAt(ctx, active.Rows(), key, at)
						if err != nil || !after.Found || after.Weight != 3 {
							t.Fatalf("fold at Source expiry = %+v/%v", after, err)
						}
					}
					return source.GraphStore().WithReadView(func(expected *graphstore.ReadView) error {
						equal, err := active.Rows().EqualGraph(ctx, expected.Rows())
						if err != nil || !equal {
							t.Fatalf("selected physical Graph differs from sender: %t/%v", equal, err)
						}
						return nil
					})
				}); err != nil {
					t.Fatal(err)
				}
			}
			checkSelected(target)
			assertOld()
			if err := old.Close(); err != nil {
				t.Fatal(err)
			}
			oldOpen = false
			if err := target.Close(); err != nil {
				t.Fatal(err)
			}
			checkSelected(open(dir, targetID))
		})
	}
}

func TestTarpNativeGraphOnlyReusesNewProtectedEdge(t *testing.T) {
	for _, tc := range []struct {
		name                                     string
		protected, mixed, revoke, sparse, finite bool
	}{
		{name: "protected", protected: true},
		{name: "new buckets and existing Source append", protected: true, mixed: true},
		{name: "mixed selector refusal", protected: true, mixed: true, revoke: true},
		{name: "ordinary Edge falls back"},
		{name: "selector refusal", protected: true, revoke: true},
		{name: "sparse first protected bucket", protected: true, sparse: true},
		{name: "sparse first protected bucket with finite endpoint detaches", protected: true, sparse: true, finite: true},
		{name: "sparse first protected bucket selector refusal", protected: true, sparse: true, revoke: true},
		{name: "sparse mixed edge fallback", protected: true, sparse: true, mixed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			sourceID, targetID, seedID, winnerID := hlc.NodeID{1}, hlc.NodeID{2}, hlc.NodeID{3}, hlc.NodeID{4}
			namespace := ""
			if tc.protected {
				namespace = keyspace.Version
			}
			open := func(dir string, id hlc.NodeID) *ServingRuntime {
				t.Helper()
				if tc.sparse {
					return openSparseTarpGraphOnlyTestRuntime(t, dir, id[0], namespace)
				}
				graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0)
				rt, err := OpenGraphDatabase(ctx, dir, id, graph, mutationlog.Options{Capacity: 16}, namespace)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = rt.Close() })
				return rt
			}
			sourceDir, dir := t.TempDir(), t.TempDir()
			sender, target := open(sourceDir, sourceID), open(dir, targetID)
			receiver := target.Executor()
			key := graphstore.EdgeKey[string]{Tail: "data:tail", Head: "data:head"}
			const isolated = "data:isolated"
			deadline := timestamppb.New(time.Now().UTC().Add(time.Hour))
			existing := graphstore.EdgeKey[string]{Tail: key.Head, Head: "data:other"}
			second := graphstore.EdgeKey[string]{Tail: key.Tail, Head: existing.Head}
			seed := &pb.Mutation{
				NamespaceFormat: namespace, Origin: seedID[:], Seq: 1, Hlc: newHLC(time.Now().UnixNano(), seedID),
				Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertices{PutVertices: &pb.PutVerticesRequest{
					Vertices: []*pb.Vertex{
						{Key: key.Tail, Value: &pb.Vertex_String_{String_: "tail"}},
						{Key: key.Head, Value: &pb.Vertex_String_{String_: "head"}},
					},
				}}},
			}
			if tc.mixed {
				put := seed.GetOp().GetPutVertices()
				put.Vertices = append(put.Vertices, &pb.Vertex{Key: existing.Head, Value: &pb.Vertex_String_{String_: "other"}})
			}
			if tc.finite {
				put := seed.GetOp().GetPutVertices()
				put.Vertices[0].Expiration = deadline
				put.Vertices = append(put.Vertices, &pb.Vertex{Key: isolated, Value: &pb.Vertex_String_{String_: "isolated"}, Expiration: deadline})
			}
			add := func(executor *Executor, edge graphstore.EdgeKey[string], seq uint64, source graphcache.SnapshotContribution) {
				t.Helper()
				node := source.HLC.NodeID
				mutation := &pb.Mutation{
					NamespaceFormat: namespace, Origin: node[:], Seq: seq, Hlc: prototime.EncodeHLC(source.HLC),
					Op: &pb.MutationOp{NoEndpointCreation: tc.protected, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
						Edge: &pb.Edge{Tail: edge.Tail, Head: edge.Head, Weight: source.Weight}, ContribId: source.ContribID[:],
					}}},
				}
				if err := executor.ApplyMutation(ctx, mutation); err != nil {
					t.Fatal(err)
				}
			}
			wall := seed.GetHlc().GetWallNs()
			previous := graphcache.SnapshotContribution{
				ContribID: graphcache.ContribID{6}, HLC: hlc.Timestamp{WallNs: wall + 1, NodeID: seedID}, Weight: 3,
			}
			for _, executor := range []*Executor{sender.Executor(), receiver} {
				if err := executor.ApplyMutation(ctx, seed); err != nil {
					t.Fatal(err)
				}
				if tc.mixed {
					add(executor, existing, 2, previous)
				}
			}
			if tc.finite {
				// Restore both graphs through GraphOnly startup so the native cut
				// must resolve the isolated finite rows without cache descriptors.
				if err := errors.Join(sender.Close(), target.Close()); err != nil {
					t.Fatal(err)
				}
				sender, target = open(sourceDir, sourceID), open(dir, targetID)
				receiver = target.Executor()
			}
			sources := []graphcache.SnapshotContribution{
				{ContribID: graphcache.ContribID{2}, HLC: hlc.Timestamp{WallNs: wall + 1, NodeID: winnerID}, Weight: 1 << 30},
				{ContribID: graphcache.ContribID{3}, HLC: hlc.Timestamp{WallNs: wall + 2, NodeID: winnerID}, Weight: -(1 << 30)},
				{ContribID: graphcache.ContribID{1}, HLC: hlc.Timestamp{WallNs: wall + 3, NodeID: winnerID}, Weight: 1},
			}
			for i, source := range sources {
				add(sender.Executor(), key, uint64(i+1), source)
			}
			appended := graphcache.SnapshotContribution{
				ContribID: graphcache.ContribID{7}, HLC: hlc.Timestamp{WallNs: wall + 4, NodeID: winnerID}, Weight: 5,
			}
			created := graphcache.SnapshotContribution{
				ContribID: graphcache.ContribID{8}, HLC: hlc.Timestamp{WallNs: wall + 5, NodeID: winnerID}, Weight: 8,
			}
			if tc.mixed {
				add(sender.Executor(), existing, 4, appended)
				add(sender.Executor(), second, 5, created)
			}
			if err := target.tarp.ensureTarpSearchSource(ctx); err != nil {
				t.Fatal(err)
			}
			old, err := target.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			oldOpen := true
			defer func() {
				if oldOpen {
					if err := old.Close(); err != nil {
						t.Error(err)
					}
				}
			}()
			oldRelay, err := target.tarp.readCut(old.Snapshot, old.Generation)
			if err != nil {
				t.Fatal(err)
			}
			oldSearch, err := readTarpSearchCut(ctx, old.Snapshot, old.Generation)
			if err != nil {
				t.Fatal(err)
			}
			rows, err := graphstorage.Rows()
			if err != nil {
				t.Fatal(err)
			}
			assertOld := func() {
				t.Helper()
				if err := rows.VerifyNoEdgeRows(ctx, old.Snapshot, old.Generation, key); err != nil {
					t.Fatal(err)
				}
				if tc.mixed {
					if err := rows.VerifyNoEdgeRows(ctx, old.Snapshot, old.Generation, second); err != nil {
						t.Fatal(err)
					}
					prior, found, err := rows.GetSource(old.Snapshot, old.Generation, existing, graphstore.SourceID{ContribID: [24]byte(previous.ContribID)})
					if err != nil || !found || prior.Weight != previous.Weight || prior.HLC != previous.HLC {
						t.Fatalf("old pin lost established Source: %+v/%t/%v", prior, found, err)
					}
					if _, found, err := rows.GetSource(old.Snapshot, old.Generation, existing, graphstore.SourceID{ContribID: [24]byte(appended.ContribID)}); err != nil || found {
						t.Fatalf("old pin contains appended Source: %t/%v", found, err)
					}
				}
				if got, err := readTarpSearchCut(ctx, old.Snapshot, old.Generation); err != nil || got != oldSearch {
					t.Fatalf("pinned predecessor Search = %+v/%v, want %+v", got, err, oldSearch)
				}
			}
			sink := new(snapshotFrameSink)
			if err := sender.Replication().Snapshot(ctx, &pb.SnapshotRequest{
				RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, NamespaceFormat: namespace,
			}, sink); err != nil {
				t.Fatal(err)
			}
			var edge *pb.SnapshotEdge
			for _, frame := range sink.frames {
				if candidate := frame.GetEdge(); candidate != nil && candidate.GetTail() == key.Tail && candidate.GetHead() == key.Head {
					edge = candidate
				}
			}
			if tc.finite {
				finiteFrames := make(map[string]*pb.SnapshotVertex)
				for _, frame := range sink.frames {
					if v := frame.GetVertex(); v.GetVertex().GetExpiration() != nil {
						finiteFrames[v.GetVertex().GetKey()] = v
					}
				}
				if len(finiteFrames) != 2 {
					t.Fatalf("native stream emitted %d finite Vertices, want 2", len(finiteFrames))
				}
				for _, name := range []string{key.Tail, isolated} {
					row := finiteFrames[name]
					if got := row.GetVertex(); got.GetString_() != strings.TrimPrefix(name, "data:") ||
						!got.GetExpiration().AsTime().Equal(deadline.AsTime()) ||
						hlcFromProto(row.GetHlc()) != hlcFromProto(seed.GetHlc()) {
						t.Fatalf("native finite Vertex %q = %v", name, row)
					}
				}
			}
			wireSources := []graphcache.SnapshotContribution{sources[2], sources[0], sources[1]}
			if edge == nil || edge.GetNoEndpointCreation() != tc.protected || len(edge.GetContributions()) != len(wireSources) {
				t.Fatalf("unexpected native Source provenance: %+v", edge)
			}
			for i, source := range wireSources {
				row := edge.GetContributions()[i]
				if !bytes.Equal(row.GetContribId(), source.ContribID[:]) || hlcFromProto(row.GetHlc()) != source.HLC ||
					math.Float32bits(row.GetWeight()) != math.Float32bits(source.Weight) {
					t.Fatalf("native contribution %d lost its Source identity: %+v", i, row)
				}
			}
			if tc.revoke {
				func() {
					header := sink.frames[0].GetHeader()
					initial := &initialTarpGraphSnapshot{rows: rows, header: header, seededMerge: true}
					if err := initial.certifyColdBase(ctx, target.GraphStore(), target.graph); err != nil {
						t.Fatal(err)
					}
					denied := errors.New("test: revoke initial Edge selector authority")
					selector := false
					finish, err := receiver.beginSnapshotInstallChecked(ctx, func() error {
						if receiver.snapshotGenerationAttempted {
							selector = true
							return denied
						}
						return nil
					}, initial)
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = finish(false) }()
					defer initial.target.Abort()
					defer func() {
						if err := initial.vertexMerge.Close(); err != nil {
							t.Error(err)
						}
					}()
					if err := initial.vertexMerge.Seed(target.graph); err != nil {
						t.Fatal(err)
					}
					replayEdge := func(key graphstore.EdgeKey[string], sources []graphcache.SnapshotContribution) {
						t.Helper()
						if err := initial.vertexMerge.Edge(key, edge.GetNoEndpointCreation(), func(yield func(graphcache.SnapshotContribution) error) error {
							for _, source := range sources {
								if err := yield(source); err != nil {
									return err
								}
							}
							return nil
						}); err != nil {
							t.Fatal(err)
						}
					}
					replayEdge(key, wireSources)
					if tc.mixed {
						replayEdge(existing, []graphcache.SnapshotContribution{previous, appended})
						replayEdge(second, []graphcache.SnapshotContribution{created})
					}
					if err := initial.vertexMerge.Finish(); err != nil {
						t.Fatal(err)
					}
					if err := receiver.ApplySnapshotWatermarks(header.GetCutoffSeqPerOrigin(), hlcFromProto(header.GetCutoffHlc())); err != nil {
						t.Fatal(err)
					}
					if err := finish(true); !selector || !errors.Is(err, denied) {
						t.Fatalf("final selector refusal = %t/%v", selector, err)
					}
					if initial.graph != nil {
						t.Fatal("selector refusal allocated a detached Graph")
					}
				}()
				if receiver.publicationFaultCount != 1 || !receiver.SnapshotRepairRequired() {
					t.Fatal("selector refusal released the Snapshot fence")
				}
			} else {
				var events bytes.Buffer
				receiver.logger = slog.New(slog.NewTextHandler(&events, nil))
				scratch, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(scratch, 0700); err != nil {
					t.Fatal(err)
				}
				probe := &initialSnapshotTargetProbe{Executor: receiver}
				installer := replication.NewStoredGraphOnlySnapshotInstaller(receiver, target.graph, probe,
					replication.GraphSnapshotSpoolConfig{Directory: scratch, MaxDiskBytes: 8 << 20, MaxFrameBytes: 1 << 20})
				if _, err := installer.Install(ctx, &initialSnapshotTestStream{frames: sink.frames}); err != nil || !probe.installed {
					t.Fatalf("native insertion = %t/%v; %s", probe.installed, err, &events)
				}
				wantReuse := tc.protected && (!tc.sparse || !tc.mixed && !tc.finite)
				if !strings.Contains(events.String(), fmt.Sprintf("graph_descriptors_reused=%t", wantReuse)) {
					t.Fatalf("unexpected native topology route: %s", &events)
				}
			}
			check := func(rt *ServingRuntime) {
				t.Helper()
				wantSeq := uint64(len(sources))
				wantVertices := 2
				if tc.mixed {
					wantSeq += 2
					wantVertices++
				}
				if tc.finite {
					wantVertices++
					if value, found, err := rt.graph.ReadVertex(isolated); err != nil || !found || value.GetString_() != "isolated" {
						t.Fatalf("selected isolated finite Vertex = %v/%t/%v", value, found, err)
					}
				}
				if got := rt.graph.VertexCount(); got != wantVertices {
					t.Fatalf("selected Vertex census = %d, want %d", got, wantVertices)
				}
				if tc.revoke {
					wantSeq = 0
				}
				if got := requireCommittedOriginSequence(t, rt.Executor(), winnerID); got != wantSeq {
					t.Fatalf("selected origin = %d, want %d", got, wantSeq)
				}
				if got, found := rt.graph.GetWeight(key.Tail, key.Head); found == tc.revoke || found && got != 1 {
					t.Fatalf("selected Edge = %v/%t", got, found)
				}
				if tc.mixed {
					want := previous.Weight
					if !tc.revoke {
						want += appended.Weight
					}
					if weight, found := rt.graph.GetWeight(existing.Tail, existing.Head); !found || weight != want {
						t.Fatalf("established Edge = %v/%t, want %v", weight, found, want)
					}
					if weight, found := rt.graph.GetWeight(second.Tail, second.Head); found == tc.revoke || found && weight != created.Weight {
						t.Fatalf("second new Edge = %v/%t", weight, found)
					}
				}
				if err := rt.GraphStore().WithReadView(func(active *graphstore.ReadView) error {
					cut, err := rt.tarp.readCut(active.Snapshot, active.Generation)
					if err != nil {
						return err
					}
					if tc.revoke {
						if cut != oldRelay || active.Generation != old.Generation || active.Revision != old.Revision {
							t.Fatal("selector refusal changed the active cut")
						}
						return rows.VerifyNoEdgeRows(ctx, active.Snapshot, active.Generation, key)
					}
					if active.Generation == old.Generation || cut.last != oldRelay.last+1 ||
						cut.digest == oldRelay.digest || cut.floor.Less(oldRelay.floor) {
						t.Fatalf("selected GraphOnly relay cut = %+v, previous %+v", cut, oldRelay)
					}
					if _, err := readTarpSearchCut(ctx, active.Snapshot, active.Generation); !errors.Is(err, tarp.ErrNotFound) {
						t.Fatalf("new GraphOnly cut inherited predecessor Search state: %v", err)
					}
					return sender.GraphStore().WithReadView(func(expected *graphstore.ReadView) error {
						equal, err := active.Rows().EqualGraph(ctx, expected.Rows())
						if err != nil || !equal {
							t.Fatalf("selected physical Graph differs from sender: %t/%v", equal, err)
						}
						return nil
					})
				}); err != nil {
					t.Fatal(err)
				}
			}
			check(target)
			assertOld()
			if err := old.Close(); err != nil {
				t.Fatal(err)
			}
			oldOpen = false
			if err := target.Close(); err != nil {
				t.Fatal(err)
			}
			check(open(dir, targetID))
		})
	}
}

func TestTarpNativeGraphOnlyReusesSingleProtectedReset(t *testing.T) {
	for _, mode := range []string{
		"permanent", "finite selected rebuild", "selector refusal", "finite selector refusal",
		"finite retry on refused cut", "finite retry after intervening revision",
		"postselector peer cancellation", "postselector later Service revision", "finite selected rebuild with disk Search",
	} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			sourceID, targetID, seedID := hlc.NodeID{1}, hlc.NodeID{2}, hlc.NodeID{3}
			namespace := keyspace.Version
			open := func(dir string, id hlc.NodeID) *ServingRuntime {
				t.Helper()
				graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0)
				runtime, err := OpenGraphDatabase(ctx, dir, id, graph, mutationlog.Options{Capacity: 16}, namespace)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = runtime.Close() })
				return runtime
			}
			dir := t.TempDir()
			sender, target := open(t.TempDir(), sourceID), open(dir, targetID)
			receiver := target.Executor()
			key := graphstore.EdgeKey[string]{Tail: "data:tail", Head: "data:head"}
			now := time.Now().UTC()
			seed := &pb.Mutation{
				NamespaceFormat: namespace, Origin: seedID[:], Seq: 1, Hlc: newHLC(now.UnixNano(), seedID),
				Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertices{PutVertices: &pb.PutVerticesRequest{
					Vertices: []*pb.Vertex{
						{Key: key.Tail, Value: &pb.Vertex_String_{String_: "tail"}},
						{Key: key.Head, Value: &pb.Vertex_String_{String_: "head"}},
					},
				}}},
			}
			put := func(executor *Executor, origin hlc.NodeID, seq uint64, source graphstore.Source) {
				t.Helper()
				edge := &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: source.Weight}
				if !source.Expiration.IsZero() {
					edge.Expiration = timestamppb.New(source.Expiration)
				}
				mutation := &pb.Mutation{
					NamespaceFormat: namespace, Origin: origin[:], Seq: seq, Hlc: prototime.EncodeHLC(source.HLC),
					Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_PutEdge{PutEdge: &pb.PutEdgeRequest{Edge: edge}}},
				}
				if err := executor.ApplyMutation(ctx, mutation); err != nil {
					t.Fatal(err)
				}
			}
			before := graphstore.Source{HLC: hlc.Timestamp{WallNs: now.UnixNano() + 1, NodeID: seedID}, Weight: 7}
			after := graphstore.Source{HLC: hlc.Timestamp{WallNs: now.UnixNano() + 2, NodeID: sourceID}, Weight: -13}
			for _, executor := range []*Executor{sender.Executor(), receiver} {
				if err := executor.ApplyMutation(ctx, seed); err != nil {
					t.Fatal(err)
				}
				put(executor, seedID, 2, before)
			}
			withDiskSearch := mode == "finite selected rebuild with disk Search"
			searchConfig := tarpSearchStartup{
				corpus: "test", fingerprint: "search/v1", maxChangeBytes: 1 << 20, maxChangeKeys: 64,
				project:  func(_ string, value *pb.Vertex) search.Document { return search.Text(value.GetString_()) },
				analyzer: search.NewAnalyzer(nil, search.WhitespaceTokenizer{}, nil),
			}
			var indexDirectory string
			if withDiskSearch {
				indexDirectory = filepath.Join(t.TempDir(), "search")
			}
			startSearch := func(runtime *ServingRuntime) {
				t.Helper()
				derived, err := tarpstorage.OpenSearch(ctx, indexDirectory, tarp.Options{})
				if err != nil {
					t.Fatal(err)
				}
				if err := runtime.startOwnedDiskSearch(ctx, derived, searchConfig, 10*time.Millisecond, 4*time.Second); err != nil {
					t.Fatal(errors.Join(err, derived.Close()))
				}
			}
			interveningRevision := mode == "finite retry after intervening revision"
			retry := mode == "finite retry on refused cut" || interveningRevision
			refused := strings.HasSuffix(mode, "selector refusal") || retry
			if strings.HasPrefix(mode, "finite ") || strings.HasPrefix(mode, "postselector ") {
				after.Expiration = now.Add(time.Hour)
			}
			put(sender.Executor(), sourceID, 1, after)
			if withDiskSearch {
				startSearch(target)
				if err := sender.Executor().ApplyMutation(ctx, &pb.Mutation{
					NamespaceFormat: namespace, Origin: sourceID[:], Seq: 2, Hlc: newHLC(now.UnixNano()+3, sourceID),
					Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{
						Vertex: &pb.Vertex{Key: key.Head, Value: &pb.Vertex_String_{String_: "selected"}},
					}}},
				}); err != nil {
					t.Fatal(err)
				}
			}
			baseCausal := target.graph.CausalMetadataStats()
			old, err := target.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = old.Close() }()
			rows, err := graphstorage.Rows()
			if err != nil {
				t.Fatal(err)
			}
			sink := new(snapshotFrameSink)
			if err := sender.Replication().Snapshot(ctx, &pb.SnapshotRequest{
				RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, NamespaceFormat: namespace,
			}, sink); err != nil {
				t.Fatal(err)
			}
			var edge *pb.SnapshotEdge
			var barrier *pb.SnapshotEdgeCausalBarrier
			for _, frame := range sink.frames {
				if row := frame.GetEdge(); row != nil {
					edge = row
				}
				if floor := frame.GetEdgeCausalBarrier(); floor != nil {
					barrier = floor
				}
			}
			if edge == nil || !edge.GetNoEndpointCreation() || len(edge.GetContributions()) != 1 {
				t.Fatalf("sender did not seal one protected Reset: %v", edge)
			}
			if barrier == nil || barrier.GetTail() != key.Tail || barrier.GetHead() != key.Head || hlcFromProto(barrier.GetHlc()) != after.HLC {
				t.Fatalf("sender did not seal the Reset's implicit causal barrier: %v", barrier)
			}
			wire := edge.GetContributions()[0]
			if !graphcache.ContribIDFromBytes(wire.GetContribId()).IsZero() || hlcFromProto(wire.GetHlc()) != after.HLC ||
				math.Float32bits(wire.GetWeight()) != math.Float32bits(after.Weight) {
				t.Fatalf("wrong protected Reset wire identity: %v", wire)
			}

			var finishOldBackup func()
			if retry {
				finishOldBackup = pinGraphOnlyResetBackup(t, ctx, receiver)
			}
			if refused {
				header := sink.frames[0].GetHeader()
				initial := &initialTarpGraphSnapshot{rows: rows, header: header, seededMerge: true}
				if err := initial.certifyColdBase(ctx, target.GraphStore(), target.graph); err != nil {
					t.Fatal(err)
				}
				denied := errors.New("test: deny Reset selector")
				selector := false
				finish, err := receiver.beginSnapshotInstallChecked(ctx, func() error {
					if receiver.snapshotGenerationAttempted {
						selector = true
						return denied
					}
					return nil
				}, initial)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = finish(false) }()
				defer initial.target.Abort()
				defer func() { _ = initial.vertexMerge.Close() }()
				if err := initial.vertexMerge.Seed(target.graph); err != nil {
					t.Fatal(err)
				}
				if err := initial.vertexMerge.EdgeCausalBarrier(graphcache.SnapshotEdgeCausalBarrier[string]{
					Tail: barrier.GetTail(), Head: barrier.GetHead(), HLC: hlcFromProto(barrier.GetHlc()),
				}); err != nil {
					t.Fatal(err)
				}
				if retry {
					const discarded = "data:rejected-attempt-only"
					if err := initial.vertexMerge.Vertex(graphcache.SnapshotVertex[string, *pb.Vertex]{
						Key: discarded, Value: &pb.Vertex{Key: discarded}, HLC: after.HLC,
					}); err != nil {
						t.Fatal(err)
					}
				}
				if err := initial.vertexMerge.Edge(graphcache.EdgeKey[string](key), true, func(visit func(graphcache.SnapshotContribution) error) error {
					return visit(graphcache.SnapshotContribution{HLC: after.HLC, Weight: after.Weight, Expiration: after.Expiration})
				}); err != nil {
					t.Fatal(err)
				}
				if err := initial.vertexMerge.Finish(); err != nil {
					t.Fatal(err)
				}
				if err := receiver.ApplySnapshotWatermarks(header.GetCutoffSeqPerOrigin(), hlcFromProto(header.GetCutoffHlc())); err != nil {
					t.Fatal(err)
				}
				if err := finish(true); !selector || !errors.Is(err, denied) || !receiver.SnapshotRepairRequired() {
					t.Fatalf("Reset selector = %t/%v", selector, err)
				}
				if initial.graph != nil {
					t.Fatal("Reset allocated a detached Graph before the refused selector")
				}
				if retry {
					db := target.GraphStore()
					if err := db.WithReadView(func(current *graphstore.ReadView) error {
						if current.Generation != old.Generation || current.Revision != old.Revision {
							return errors.New("rejected Snapshot advanced the active cut")
						}
						equal, err := current.Rows().EqualGraph(ctx, old.Rows())
						if err == nil && !equal {
							return errors.New("rejected Snapshot changed the old Graph")
						}
						return err
					}); err != nil {
						t.Fatal(err)
					}
					if requireCommittedOriginSequence(t, receiver, sourceID) != 0 || receiver.snapshotGenerationAttempted {
						t.Fatal("rejected Snapshot exposed the sender cutoff or an uncertain selector")
					}
					if _, err := receiver.GetVertex(ctx, &pb.GetVertexRequest{Key: key.Head}); connect.CodeOf(err) != connect.CodeOf(publicationGapError()) {
						t.Fatalf("rejected Snapshot cleared the serving fence: %v", err)
					}
					if interveningRevision {
						advanceSnapshotTestServiceRevision(t, db)
					}
				}
			}
			if !refused || retry {
				var events bytes.Buffer
				receiver.logger = slog.New(slog.NewTextHandler(&events, nil))
				scratch, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(scratch, 0700); err != nil {
					t.Fatal(err)
				}
				probe := &initialSnapshotTargetProbe{Executor: receiver}
				installer := replication.NewStoredGraphOnlySnapshotInstaller(receiver, target.graph, probe,
					replication.GraphSnapshotSpoolConfig{Directory: scratch, MaxDiskBytes: 8 << 20, MaxFrameBytes: 1 << 20})
				if retry {
					if _, err := installer.Install(ctx, &initialSnapshotTestStream{frames: sink.frames}); err != nil || !probe.installed || receiver.SnapshotRepairRequired() {
						t.Fatalf("refused-cut retry = direct %t fault %t error %v; %s", probe.installed, receiver.SnapshotRepairRequired(), err, &events)
					}
					want := fmt.Sprintf("graph_projection_rebuilt=%t", !interveningRevision)
					if !strings.Contains(events.String(), want) {
						t.Fatalf("refused-cut retry projection did not match its active revision: %s", &events)
					}
					refused = false
					finishOldBackup()
				} else if mode == "permanent" {
					if _, err := installer.Install(ctx, &initialSnapshotTestStream{frames: sink.frames}); err != nil || !probe.installed {
						t.Fatalf("native Reset = %t/%v; %s", probe.installed, err, &events)
					}
					if !strings.Contains(events.String(), "graph_descriptors_reused=true") {
						t.Fatalf("wrong Reset projection: %s", &events)
					}
				} else {
					testSelectedGraphOnlyProjectionWindow(t, receiver, installer, sink.frames, old, mode)
					if !probe.installed || !strings.Contains(events.String(), "graph_projection_rebuilt=true") {
						t.Fatalf("wrong selected Graph rebuild: %t; %s", probe.installed, &events)
					}
				}
			}

			checkRows := func(view *graphstore.ReadView, want graphstore.Source) {
				t.Helper()
				header, found, err := rows.GetEdge(view.Snapshot, view.Generation, key)
				if err != nil || !found || header != (graphstore.Edge{HLC: want.HLC}) {
					t.Fatalf("Reset header = %+v/%t/%v", header, found, err)
				}
				got, found, err := rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{})
				if err != nil || !found || !got.Equal(want) {
					t.Fatalf("Reset Source = %+v/%t/%v, want %+v", got, found, err, want)
				}
			}
			checkRows(old, before)
			checkSelected := func(runtime *ServingRuntime) {
				t.Helper()
				want, seq := after, uint64(1)
				if withDiskSearch {
					seq = 2
					hits, err := (searchReader{service: runtime.Executor()}).Capture(ctx, query.Spec{
						Query: "selected", Limit: 5, FullVertex: true,
					})
					if err != nil || hits.BackendError != nil || len(hits.Hits) != 1 || hits.Hits[0].GetKey() != key.Head ||
						hits.Hits[0].GetVertex().GetString_() != "selected" {
						t.Fatalf("Search did not select the rebuilt Graph: %+v/%v", hits, err)
					}
				}
				if refused {
					want, seq = before, 0
				}
				if got := requireCommittedOriginSequence(t, runtime.Executor(), sourceID); got != seq {
					t.Fatalf("Reset origin = %d, want %d", got, seq)
				}
				if got, found := runtime.graph.GetWeight(key.Tail, key.Head); !found || math.Float32bits(got) != math.Float32bits(want.Weight) {
					t.Fatalf("Reset fold = %g/%t, want %g", got, found, want.Weight)
				}
				if got := runtime.graph.CausalMetadataStats(); got.EdgeEntries != baseCausal.EdgeEntries {
					t.Fatalf("Reset changed causal identities: before=%+v after=%+v", baseCausal, got)
				}
				if err := runtime.GraphStore().WithReadView(func(active *graphstore.ReadView) error {
					checkRows(active, want)
					if refused {
						if active.Generation != old.Generation || active.Revision != old.Revision {
							t.Fatal("refused Reset selected another cut")
						}
						return nil
					}
					return sender.GraphStore().WithReadView(func(expected *graphstore.ReadView) error {
						equal, err := active.Rows().EqualGraph(ctx, expected.Rows())
						if err != nil || !equal {
							t.Fatalf("selected Reset rows differ from sender: %t/%v", equal, err)
						}
						return nil
					})
				}); err != nil {
					t.Fatal(err)
				}
			}
			checkSelected(target)
			checkRows(old, before)
			if err := errors.Join(old.Close(), target.Close()); err != nil {
				t.Fatal(err)
			}
			reopened := open(dir, targetID)
			if withDiskSearch {
				startSearch(reopened)
			}
			checkSelected(reopened)
		})
	}
}

type selectedGraphOnlySnapshotTestHandler struct {
	slog.Handler
	began    func()
	selected func()
}

func (h selectedGraphOnlySnapshotTestHandler) Handle(ctx context.Context, record slog.Record) error {
	record.Attrs(func(attr slog.Attr) bool {
		if attr.Key == "event" {
			switch attr.Value.String() {
			case "snapshot_install_begin":
				if h.began != nil {
					h.began()
				}
			case "snapshot_selected_projection_rebuild_start":
				if h.selected != nil {
					h.selected()
				}
			}
			return false
		}
		return true
	})
	return h.Handler.Handle(ctx, record)
}

func testSelectedGraphOnlyProjectionWindow(
	t *testing.T, receiver *Executor, installer replication.SnapshotInstaller,
	frames []*pb.SnapshotResponse, old *graphstore.ReadView, mode string,
) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	disk := receiver.runtime.tarp.diskSearch
	var oldSearch *search.DiskIndex
	if disk != nil {
		oldSearch = disk.base.Load()
		if oldSearch == nil || oldSearch.Source().Epoch != old.Generation {
			t.Fatal("initial disk Search generation is unverified")
		}
	}
	selected, releaseRebuild := make(chan struct{}), make(chan struct{})
	resumeRebuild := sync.OnceFunc(func() { close(releaseRebuild) })
	defer resumeRebuild()
	receiver.logger = slog.New(selectedGraphOnlySnapshotTestHandler{
		Handler: receiver.logger.Handler(),
		selected: func() {
			close(selected)
			<-releaseRebuild
		},
	})
	finishOldBackup := pinGraphOnlyResetBackup(t, ctx, receiver)
	installCtx, cancelInstall := context.WithCancel(ctx)
	defer cancelInstall()
	installed := make(chan error, 1)
	go func() {
		_, err := installer.Install(installCtx, &initialSnapshotTestStream{frames: frames})
		installed <- err
	}()
	select {
	case <-selected:
	case err := <-installed:
		t.Fatalf("native install never entered selected rebuild: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	origins := &receiver.runtime.tarp.snapshotOrigins
	origins.mu.RLock()
	originSelected, priorReleased := origins.selected, origins.prior.view == nil
	origins.mu.RUnlock()
	if !originSelected || !priorReleased {
		t.Fatal("confirmed marker did not retire the prior Origin cut before the Graph rebuild")
	}
	cursor, err := receiver.SubscribeResumeCursorContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for id, cutoff := range frames[0].GetHeader().GetCutoffSeqPerOrigin() {
		if cursor[id] < cutoff+1 {
			t.Fatalf("recovery cursor did not expose the selected cutoff for %s during rebuild: %v", id, cursor)
		}
	}
	db := receiver.runtime.GraphStore()
	wantRevision := old.Revision + 1
	if disk != nil {
		awaitSearchRefresh(t, func() bool {
			active := disk.base.Load()
			return active != nil && active.BaseID() != oldSearch.BaseID() && active.Source().Epoch != oldSearch.Source().Epoch
		})
		if err := db.WithReadView(func(active *graphstore.ReadView) error {
			if active.Generation == old.Generation || active.Revision <= old.Revision+1 {
				return fmt.Errorf("Search did not advance the active revision during rebuild: %d/%d → %d/%d",
					old.Generation, old.Revision, active.Generation, active.Revision)
			}
			ref, err := readTarpSearchBaseRef(ctx, active)
			if selected := disk.base.Load(); err != nil || selected == nil || ref.ID != selected.BaseID() || ref.Source.Epoch != active.Generation {
				return fmt.Errorf("worker selected wrong Search authority during rebuild: %+v/%v", ref, err)
			}
			wantRevision = active.Revision
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		oldRef, err := readTarpSearchBaseRef(ctx, old)
		if err != nil || oldRef.ID != oldSearch.BaseID() || oldRef.Source.Epoch != old.Generation {
			t.Fatalf("new Search selection crossed old pinned Graph: %+v/%v", oldRef, err)
		}
		_, err = (searchReader{service: receiver}).Capture(ctx, query.Spec{Query: "selected", Limit: 2})
		if connect.CodeOf(err) != connect.CodeOf(publicationGapError()) {
			t.Fatalf("Search served during selected Graph rebuild: %v", err)
		}
	} else if revision := db.CommittedRevision(); revision != wantRevision {
		t.Fatalf("rebuild started at revision %d, want %d", revision, wantRevision)
	}

	committedRead := make(chan error, 1)
	go func() {
		// The public unary facade can wait for the current attempt. These
		// direct requests observe the same final committed-cut admission.
		_, err := receiver.GetVertex(ctx, &pb.GetVertexRequest{Key: "data:head"})
		committedRead <- err
	}()
	select {
	case err := <-committedRead:
		if connect.CodeOf(err) != connect.CodeOf(publicationGapError()) {
			t.Fatalf("committed read admitted during selected rebuild: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("committed read did not observe the active Snapshot fence")
	}
	finishOldBackup()
	switch mode {
	case "postselector peer cancellation":
		cancelInstall()
	case "postselector later Service revision":
		advanceSnapshotTestServiceRevision(t, db)
		wantRevision++
	}
	resumeRebuild()
	if err := <-installed; err != nil || receiver.SnapshotRepairRequired() {
		t.Fatalf("owned rebuild failed to resume service: %v", err)
	}
	if _, err := receiver.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: "head"}); err != nil {
		t.Fatalf("public read after owned rebuild: %v", err)
	}
	if revision := db.CommittedRevision(); revision != wantRevision {
		t.Fatalf("postselector work advanced revision to %d, want %d", revision, wantRevision)
	}
}

func pinGraphOnlyResetBackup(t *testing.T, ctx context.Context, receiver *Executor) func() {
	t.Helper()
	pinned, releaseBackup := make(chan struct{}), make(chan struct{})
	resumeBackup := sync.OnceFunc(func() { close(releaseBackup) })
	t.Cleanup(resumeBackup)
	backup := new(recordingSender)
	backup.onSend = func(*pb.BackupSnapshotResponse) error {
		backup.onSend = nil
		close(pinned)
		<-releaseBackup
		return nil
	}
	backupDone := make(chan error, 1)
	go func() {
		backupDone <- receiver.Public().BackupSnapshot(ctx, &pb.BackupSnapshotRequest{}, backup)
	}()
	select {
	case <-pinned:
	case err := <-backupDone:
		t.Fatalf("old Backup failed to pin: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	return func() {
		t.Helper()
		resumeBackup()
		if err := <-backupDone; err != nil {
			t.Fatal(err)
		}
		_, edges := splitBackupSnapshotResponses(backup.records)
		if len(edges) != 1 || edges["tail->head"].GetWeight() != 7 {
			t.Fatalf("old Backup streamed selected Edge during publication: %v", edges)
		}
	}
}

func advanceSnapshotTestServiceRevision(t *testing.T, db *graphstore.DB) {
	t.Helper()
	// Change the active revision without changing relay or Graph bytes.
	if err := db.Update(func(gen uint64, snapshot *tarp.Snapshot, batch *tarp.WriteBatch) error {
		key := tarpServiceKey(gen, tarpRelayManifest)
		value, err := snapshot.Get(key)
		if err != nil {
			return err
		}
		batch.Put(key, value)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestTarpFallbackSnapshotRejectsMissingCommittedVertexPreimage(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	sourceID, targetID := hlc.NodeID{1}, hlc.NodeID{2}
	target, receiver := openTarpTestGraph(t, filepath.Join(dir, "target"), 8, targetID, graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0))
	source, producer := openTarpTestGraph(t, filepath.Join(dir, "source"), 8, sourceID, graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0))
	const key = "preimage"
	for _, item := range []struct {
		exec  *Executor
		value string
	}{{receiver, "original"}, {producer, "would overwrite"}} {
		if _, err := item.exec.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: item.value}}}); err != nil {
			t.Fatal(err)
		}
	}
	sink := new(snapshotFrameSink)
	if err := source.Replication().Snapshot(ctx, &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}, sink); err != nil {
		t.Fatal(err)
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	if err := target.GraphStore().UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return rows.DeleteVertex(w, gen, key)
	}); err != nil {
		t.Fatal(err)
	}
	cut, err := target.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cut.Close() }()
	scratch, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	spool := replication.GraphSnapshotSpoolConfig{Directory: scratch, MaxDiskBytes: 8 << 20, MaxFrameBytes: 1 << 20}
	// Exercise the explicitly embedded replay against an invalid preimage.
	probe := &initialSnapshotTargetProbe{Executor: receiver, declineInitial: true}
	installer := replication.NewStoredGraphOnlySnapshotInstaller(receiver, target.graph, probe, spool)
	if _, err := installer.Install(ctx, &initialSnapshotTestStream{frames: sink.frames}); !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("fallback install error = %v, want unreadable cold preimage", err)
	}
	if receiver.LocalSeq(sourceID) != 0 || !receiver.SnapshotRepairRequired() || receiver.SnapshotInstallActive() ||
		!errors.Is(target.graph.StorageError(), graphstore.ErrInvalidRow) {
		t.Fatalf("failed fallback changed progress or custody: source=%d active=%t repair=%t storage=%v",
			receiver.LocalSeq(sourceID), receiver.SnapshotInstallActive(), receiver.SnapshotRepairRequired(), target.graph.StorageError())
	}
	if err := target.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		if view.Generation != cut.Generation || view.Revision != cut.Revision {
			t.Fatalf("failed fallback selected a new cut: was %d/%d, now %d/%d", cut.Generation, cut.Revision, view.Generation, view.Revision)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestTarpHiddenGraphSnapshotSeparatesSearchRebuildFailure(t *testing.T) {
	ctx := t.Context()
	donorID, targetID := hlc.NodeID{1}, hlc.NodeID{2}
	donor, producer := openTarpTestRuntime(t, t.TempDir(), 8)
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0)
	graph.EnableSearchIndex(func(_ string, v *pb.Vertex) search.Document { return search.Text(v.GetString_()) },
		strings.Compare, graphcache.WithSearchAnalysisLimits(search.SearchAnalysisLimits{MaxDocumentBytes: 4}))
	target, receiver := openTarpTestGraph(t, t.TempDir(), 8, targetID, graph)
	v := &pb.Vertex{Key: "imported", Value: &pb.Vertex_String_{String_: "oversized"}}
	if _, err := producer.PutVertex(ctx, &pb.PutVertexRequest{Vertex: v}); err != nil {
		t.Fatal(err)
	}
	sink := new(snapshotFrameSink)
	if err := donor.Replication().Snapshot(ctx, &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}, sink); err != nil {
		t.Fatal(err)
	}
	scratch, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	probe := &initialSnapshotTargetProbe{Executor: receiver}
	installer := replication.NewCertifiedGraphOnlySnapshotInstaller(probe, replication.GraphSnapshotSpoolConfig{
		Directory: scratch, MaxDiskBytes: 8 << 20, MaxFrameBytes: 1 << 20,
	}, nil)
	before := target.GraphStore().CommittedRevision()
	if _, err := installer.Install(ctx, &initialSnapshotTestStream{frames: sink.frames}); err != nil {
		t.Fatalf("Search failure prevented hidden GraphOnly selection: %v", err)
	}
	var limit *search.AnalysisLimitError
	if !errors.As(probe.searchIndexErr, &limit) || limit.Kind != search.LimitDocumentBytes ||
		target.GraphStore().CommittedRevision() != before+1 || receiver.LocalSeq(donorID) != 1 || receiver.SnapshotRepairRequired() {
		t.Fatalf("selected cut did not preserve separate Search failure: warning=%v revision=%d donor=%d repair=%t",
			probe.searchIndexErr, target.GraphStore().CommittedRevision(), receiver.LocalSeq(donorID), receiver.SnapshotRepairRequired())
	}
	if result, err := receiver.GetVertex(ctx, &pb.GetVertexRequest{Key: v.Key}); err != nil || !proto.Equal(result.GetVertex(), v) {
		t.Fatalf("hidden replay did not preserve imported Graph payload: %v/%v", result, err)
	}
}

type sparseLegacySnapshotReceiver struct {
	*Executor
	onBegin func()
}

func (r *sparseLegacySnapshotReceiver) BeginSnapshotInstallChecked(ctx context.Context, check func() error) (func(bool) error, error) {
	finish, err := r.Executor.BeginSnapshotInstallChecked(ctx, check)
	if err == nil && r.onBegin != nil {
		r.onBegin()
	}
	return finish, err
}

func openSparseTarpGraphOnlyTestRuntime(t *testing.T, path string, node byte, namespace string) *ServingRuntime {
	ctx := t.Context()
	t.Helper()
	db, err := graphstore.Open(ctx, path, hlc.NodeID{node})
	if err != nil {
		t.Fatal(err)
	}
	g := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0)
	graphcache.EnableStorageKeyPrefixIndex(g)
	if namespace != "" {
		g.RetainDanglingEdgeHistory()
	}
	stage, err := RestoreGraphOnlyStorage(ctx, g, db)
	if err != nil {
		t.Fatal(errors.Join(err, db.Close()))
	}
	rt, err := NewTarpGraphServingRuntime(ctx, g, db, mutationlog.Options{Capacity: 16}, stage, namespace)
	if err != nil {
		t.Fatal(errors.Join(err, db.Close()))
	}
	t.Cleanup(func() { _ = rt.Close() })
	if !rt.graph.OmitsPermanentIsolatedVertices() {
		t.Fatal("activation is not sparse")
	}
	return rt
}

func TestTarpSparseGraphOnlyLegacySnapshotRetriesBeforeReplay(t *testing.T) {
	t.Run("explicit compatibility", func(t *testing.T) { testTarpSparseGraphOnlyLegacySnapshotRetriesBeforeReplay(t, false) })
	t.Run("certified owner rejects unordered embedded image", func(t *testing.T) { testTarpSparseGraphOnlyLegacySnapshotRetriesBeforeReplay(t, true) })
}

func testTarpSparseGraphOnlyLegacySnapshotRetriesBeforeReplay(t *testing.T, certified bool) {
	t.Helper()
	ctx := t.Context()
	open := func(path string, node byte) *ServingRuntime {
		return openSparseTarpGraphOnlyTestRuntime(t, path, node, "")
	}
	source := open(t.TempDir(), 1)
	targetPath := t.TempDir()
	target := open(targetPath, 2)
	at := time.Now().Add(-time.Minute).UnixNano()
	vertex := func(key, value string) *pb.Vertex {
		return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}}
	}
	apply := func(rt *ServingRuntime, node byte, offset int64, vertices ...*pb.Vertex) {
		t.Helper()
		id := hlc.NodeID{node}
		mutation := &pb.Mutation{
			Origin: id[:], Seq: 1, Hlc: &pb.HLCTimestamp{WallNs: at + offset, NodeId: id[:]},
			Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertices{PutVertices: &pb.PutVerticesRequest{Vertices: vertices}}},
		}
		if err := rt.Executor().ApplyMutation(ctx, mutation); err != nil {
			t.Fatal(err)
		}
	}
	expired := func(key string) *pb.Vertex {
		return &pb.Vertex{Key: key, Expiration: timestamppb.New(time.Unix(0, at).Add(-time.Minute))}
	}
	apply(source, 3, 1, vertex("keep", "older donor"), vertex("new", "imported"), expired("donor-d3"))
	apply(target, 4, 2, vertex("keep", "newer resident"), vertex("receiver-only", "retained"), expired("receiver-d3"))
	source.Executor().WithTombstoneTTL(time.Hour)
	if _, err := source.Executor().DeleteVertex(ctx, &pb.DeleteVertexRequest{Key: "donor-d4"}); err != nil {
		t.Fatal(err)
	}
	target.Executor().WithTombstoneTTL(time.Hour)
	if _, err := target.Executor().DeleteVertex(ctx, &pb.DeleteVertexRequest{Key: "receiver-d4"}); err != nil {
		t.Fatal(err)
	}
	old, err := target.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	sink := new(snapshotFrameSink)
	if err := source.Replication().Snapshot(ctx, &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}, sink); err != nil {
		t.Fatal(err)
	}
	if len(sink.frames) != 6 || sink.frames[1].GetVertexCausalBarrier().GetKey() != "donor-d3" ||
		sink.frames[2].GetVertexTombstone().GetKey() != "donor-d4" ||
		sink.frames[3].GetVertex() == nil || sink.frames[4].GetVertex() == nil {
		t.Fatal("expected ordered baseline body")
	}
	donorD4 := sink.frames[2].GetVertexTombstone()
	// A valid body with unordered Vertices must use the legacy replay.
	sink.frames[3], sink.frames[4] = sink.frames[4], sink.frames[3]
	scratch, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	applier := &sparseLegacySnapshotReceiver{Executor: target.Executor()}
	probe := &initialSnapshotTargetProbe{Executor: target.Executor()}
	spool := replication.GraphSnapshotSpoolConfig{Directory: scratch, MaxDiskBytes: 8 << 20, MaxFrameBytes: 1 << 20}
	if certified {
		installer := replication.NewCertifiedGraphOnlySnapshotInstaller(probe, spool, nil)
		if _, err := installer.Install(ctx, &initialSnapshotTestStream{frames: sink.frames}); connect.CodeOf(err) != connect.CodeFailedPrecondition ||
			probe.installed || target.Executor().SnapshotRepairRequired() || target.GraphStore().CommittedRevision() != old.Revision {
			t.Fatalf("unordered embedded image entered certified publication: %v", err)
		}
		return
	}
	installer := replication.NewStoredGraphOnlySnapshotInstaller(applier, target.graph, probe, spool)
	leaveAbandonedManagedSnapshot(t, target.GraphStore())
	if _, err := installer.Install(ctx, &initialSnapshotTestStream{frames: sink.frames}); !errors.Is(err, graphstore.ErrSnapshotReclaimPending) ||
		probe.installed || target.Executor().SnapshotRepairRequired() || target.GraphStore().CommittedRevision() != old.Revision {
		t.Fatalf("managed replay reservation refusal changed the active cut: %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	defer cancel()
	applier.onBegin = cancel
	if _, err := installer.Install(canceled, &initialSnapshotTestStream{frames: sink.frames}); !errors.Is(err, context.Canceled) || !target.Executor().SnapshotRepairRequired() {
		t.Fatalf("pre-replay cancellation = %v repair=%t", err, target.Executor().SnapshotRepairRequired())
	}
	if err := target.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		if view.Generation != old.Generation || view.Revision != old.Revision || target.Executor().LocalSeq(hlc.NodeID{3}) != 0 {
			t.Fatal("pre-replay cancellation changed the selected cut or donor frontier")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	applier.onBegin = nil
	installCtx, cancelInstall := context.WithCancel(ctx)
	defer cancelInstall()
	var selectedRevision uint64
	target.Executor().WithLogger(slog.New(selectedGraphOnlySnapshotTestHandler{
		Handler: slog.Default().Handler(),
		selected: func() {
			selectedRevision = target.GraphStore().CommittedRevision()
			advanceSnapshotTestServiceRevision(t, target.GraphStore())
			cancelInstall()
		},
	}))
	result, err := installer.Install(installCtx, &initialSnapshotTestStream{frames: sink.frames})
	if err != nil || probe.installed || result.Graph != (replication.SnapshotGraphCounts{Vertices: 2, VertexCausalBarriers: 1, VertexTombstones: 1}) ||
		target.Executor().SnapshotRepairRequired() {
		t.Fatalf("unordered replay failed: result=%+v direct=%t error=%v", result, probe.installed, err)
	}
	if current := target.GraphStore().CommittedRevision(); selectedRevision != old.Revision+1 || current != selectedRevision+1 {
		t.Fatalf("legacy rebuild did not use its retained selector pin: old=%d selected=%d current=%d", old.Revision, selectedRevision, current)
	}
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	check := func(rt *ServingRuntime) {
		t.Helper()
		if !rt.graph.OmitsPermanentIsolatedVertices() || rt.graph.VertexCount() != 3 ||
			rt.Executor().LocalSeq(hlc.NodeID{3}) != 1 || rt.Executor().LocalSeq(hlc.NodeID{4}) != 1 {
			t.Fatalf("wrong selected sparse policy, census or frontier: %d", rt.graph.VertexCount())
		}
		if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			for _, want := range []struct {
				key   string
				stamp hlc.Timestamp
			}{
				{"donor-d3", hlc.Timestamp{WallNs: at + 1, NodeID: hlc.NodeID{3}}},
				{"receiver-d3", hlc.Timestamp{WallNs: at + 2, NodeID: hlc.NodeID{4}}},
			} {
				key := graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: want.key}
				floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, key)
				if err != nil || !found || floor != (graphstore.Floor{HLC: want.stamp}) {
					t.Fatalf("selected fallback D3 %q = %+v/%t/%v", want.key, floor, found, err)
				}
			}
			for _, want := range []struct {
				key    string
				origin hlc.NodeID
			}{{"donor-d4", hlc.NodeID{1}}, {"receiver-d4", hlc.NodeID{2}}} {
				key := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: want.key}
				floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, key)
				if err != nil || !found || floor.HLC.NodeID != want.origin {
					t.Fatalf("selected fallback D4 %q = %+v/%t/%v", want.key, floor, found, err)
				}
				if want.key == "donor-d4" && !floor.Expiration.Equal(donorD4.GetExpiration().AsTime()) {
					t.Fatal("unordered fallback changed the signed donor D4 deadline")
				}
			}
			for _, want := range []struct {
				key, value string
				stamp      hlc.Timestamp
			}{
				{"keep", "newer resident", hlc.Timestamp{WallNs: at + 2, NodeID: hlc.NodeID{4}}},
				{"receiver-only", "retained", hlc.Timestamp{WallNs: at + 2, NodeID: hlc.NodeID{4}}},
				{"new", "imported", hlc.Timestamp{WallNs: at + 1, NodeID: hlc.NodeID{3}}},
			} {
				got, found, err := rt.graph.ReadVertex(want.key)
				if err != nil || !found || got.GetString_() != want.value {
					t.Fatalf("selected %q = %v/%t/%v", want.key, got, found, err)
				}
				meta, found, err := rows.GetVertexMetadata(view.Snapshot, view.Generation, want.key)
				if err != nil || !found || meta.HLC != want.stamp {
					t.Fatalf("selected %q metadata = %+v/%t/%v", want.key, meta, found, err)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	check(target)
	if _, found, err := rows.GetVertex(old.Snapshot, old.Generation, "new"); err != nil || found {
		t.Fatalf("old pin changed: %t/%v", found, err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := target.Close(); err != nil {
		t.Fatal(err)
	}
	check(open(targetPath, 2))
}

func TestTarpSparseGraphOnlySnapshotReusesPermanentPayloads(t *testing.T) {
	for _, tc := range []struct {
		name, key, value string
		wantReuse        bool
		refuse           bool
	}{
		{name: "permanent payload", key: "permanent", value: "new payload", wantReuse: true},
		{name: "permanent clock only", key: "permanent", value: "old payload", wantReuse: true},
		{name: "finite payload with same deadline detaches", key: "finite", value: "new payload"},
		{name: "isolated insertion detaches", key: "extra", value: "new payload"},
		{name: "selector refusal retries detached", key: "permanent", value: "new payload", refuse: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			donor := openSparseTarpGraphOnlyTestRuntime(t, t.TempDir(), 1, "")
			target := openSparseTarpGraphOnlyTestRuntime(t, dir, 2, "")
			receiver := target.Executor()
			origin := hlc.NodeID{3}
			at := time.Now().Add(-time.Minute)
			deadline := timestamppb.New(at.Add(time.Hour))
			vertex := func(key, value string) *pb.Vertex {
				v := &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}}
				if key == "finite" {
					v.Expiration = deadline
				}
				return v
			}
			apply := func(runtime *ServingRuntime, seq uint64, vertices ...*pb.Vertex) {
				t.Helper()
				stamp := hlc.Timestamp{WallNs: at.UnixNano() + int64(seq), NodeID: origin}
				mutation := &pb.Mutation{Origin: origin[:], Seq: seq, Hlc: prototime.EncodeHLC(stamp),
					Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertices{PutVertices: &pb.PutVerticesRequest{Vertices: vertices}}}}
				if err := runtime.Executor().ApplyMutation(ctx, mutation); err != nil {
					t.Fatal(err)
				}
			}
			for _, runtime := range []*ServingRuntime{donor, target} {
				apply(runtime, 1, vertex("permanent", "old payload"), vertex("finite", "old payload"))
			}
			apply(donor, 2, vertex(tc.key, tc.value))
			rows, err := diskRows()
			if err != nil {
				t.Fatal(err)
			}
			old, err := target.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = old.Close() }()
			sink := new(snapshotFrameSink)
			if err := donor.Replication().Snapshot(ctx, &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}, sink); err != nil {
				t.Fatal(err)
			}
			if tc.refuse {
				func() {
					header := sink.frames[0].GetHeader()
					initial := &initialTarpGraphSnapshot{rows: rows, header: header, seededMerge: true}
					if err := initial.certifyColdBase(ctx, target.GraphStore(), target.graph); err != nil {
						t.Fatal(err)
					}
					denied := errors.New("test: refuse sparse selector")
					finish, err := receiver.beginSnapshotInstallChecked(ctx, func() error {
						if receiver.snapshotGenerationAttempted {
							return denied
						}
						return nil
					}, initial)
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = finish(false) }()
					defer initial.target.Abort()
					defer func() { _ = initial.vertexMerge.Close() }()
					if err := initial.vertexMerge.Seed(target.graph); err != nil {
						t.Fatal(err)
					}
					for _, frame := range sink.frames {
						if vertex := frame.GetVertex(); vertex != nil {
							value := vertex.GetVertex()
							row := graphcache.SnapshotVertex[string, *pb.Vertex]{Key: value.GetKey(), Value: value, HLC: hlcFromProto(vertex.GetHlc())}
							if deadline := value.GetExpiration(); deadline != nil {
								row.Expiration = deadline.AsTime()
							}
							if err := initial.vertexMerge.Vertex(row); err != nil {
								t.Fatal(err)
							}
						}
					}
					if err := initial.vertexMerge.Finish(); err != nil {
						t.Fatal(err)
					}
					if err := receiver.ApplySnapshotWatermarks(header.GetCutoffSeqPerOrigin(), hlcFromProto(header.GetCutoffHlc())); err != nil {
						t.Fatal(err)
					}
					if err := finish(true); !errors.Is(err, denied) {
						t.Fatalf("selector refusal = %v", err)
					}
					if initial.graph != nil {
						t.Fatal("selector refusal allocated a detached Graph")
					}
				}()
				if err := target.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
					if view.Generation != old.Generation || view.Revision != old.Revision || receiver.LocalSeq(origin) != 1 {
						t.Fatal("refused selector changed the committed cut or frontier")
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			scratch, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(scratch, 0700); err != nil {
				t.Fatal(err)
			}
			var events bytes.Buffer
			receiver.WithLogger(slog.New(slog.NewTextHandler(&events, nil)))
			probe := &initialSnapshotTargetProbe{Executor: receiver}
			installer := replication.NewStoredGraphOnlySnapshotInstaller(receiver, target.graph, probe,
				replication.GraphSnapshotSpoolConfig{Directory: scratch, MaxDiskBytes: 8 << 20, MaxFrameBytes: 1 << 20})
			if _, err := installer.Install(ctx, &initialSnapshotTestStream{frames: sink.frames}); err != nil || !probe.installed {
				t.Fatalf("ordered sparse install = %t/%v", probe.installed, err)
			}
			if !strings.Contains(events.String(), fmt.Sprintf("graph_descriptors_reused=%t", tc.wantReuse)) {
				t.Fatalf("wanted descriptor reuse=%t: %s", tc.wantReuse, &events)
			}
			checkSelected := func(runtime *ServingRuntime) {
				t.Helper()
				value, found, err := runtime.graph.ReadVertex(tc.key)
				if err != nil || !found || value.GetString_() != tc.value || runtime.Executor().LocalSeq(origin) != 2 {
					t.Fatalf("selected %q = %v/%t/%v, origin=%d", tc.key, value, found, err, runtime.Executor().LocalSeq(origin))
				}
				if err := runtime.GraphStore().WithReadView(func(active *graphstore.ReadView) error {
					return donor.GraphStore().WithReadView(func(expected *graphstore.ReadView) error {
						equal, err := active.Rows().EqualGraph(ctx, expected.Rows())
						if err != nil || !equal || active.Generation == old.Generation {
							t.Fatalf("selected Graph differs from the donor: %t/%v", equal, err)
						}
						return nil
					})
				}); err != nil {
					t.Fatal(err)
				}
			}
			checkSelected(target)
			before, found, err := rows.GetVertex(old.Snapshot, old.Generation, tc.key)
			if err != nil || found != (tc.key != "extra") || found && (before.Value.GetString_() != "old payload" || before.HLC.WallNs != at.UnixNano()+1) {
				t.Fatalf("old pinned %q changed: %+v/%t/%v", tc.key, before, found, err)
			}
			if err := old.Close(); err != nil {
				t.Fatal(err)
			}
			if err := target.Close(); err != nil {
				t.Fatal(err)
			}
			checkSelected(openSparseTarpGraphOnlyTestRuntime(t, dir, 2, ""))
		})
	}
}

func TestTarpCertifiedSnapshotRejectsMissingCommittedVertexPreimage(t *testing.T) {
	ctx := t.Context()
	donor := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 1)
	target := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 2)
	target.RequireManagedGraphProjection()
	for _, node := range []*ServingRuntime{donor, target} {
		if _, err := node.Executor().Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
			Key: "prior", Value: &pb.Vertex_String_{String_: "should stay certified"},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	db := target.GraphStore()
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return rows.DeleteVertex(w, gen, "data:prior")
	}); err != nil {
		t.Fatal(err)
	}
	cut, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cut.Close() }()
	digest, err := graphstore.StateDigest(ctx, cut.Generation, cut.Snapshot)
	if err != nil {
		t.Fatal(err)
	}
	sink := new(snapshotFrameSink)
	if err := donor.Replication().Snapshot(ctx, &pb.SnapshotRequest{
		RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, NamespaceFormat: keyspace.Version,
	}, sink); err != nil {
		t.Fatal(err)
	}
	scratch, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	receiver := target.Executor()
	installer := replication.NewCertifiedGraphOnlySnapshotInstaller(receiver, replication.GraphSnapshotSpoolConfig{
		Directory: scratch, MaxDiskBytes: 8 << 20, MaxFrameBytes: 1 << 20,
	}, nil)
	result, err := installer.Install(ctx, &initialSnapshotTestStream{frames: sink.frames})
	if err == nil || result.Header != nil || receiver.SnapshotInstallActive() || receiver.SnapshotRepairRequired() ||
		receiver.LocalSeq(donor.NodeID()) != 0 || db.StorageObservation().GraphSnapshotGenerationReservations != 0 {
		t.Fatalf("uncertified base entered managed publication: result=%+v err=%v", result, err)
	}
	if err := db.WithReadView(func(active *graphstore.ReadView) error {
		got, err := graphstore.StateDigest(ctx, active.Generation, active.Snapshot)
		if err != nil || got != digest || active.Generation != cut.Generation || active.Revision != cut.Revision {
			return fmt.Errorf("uncertified base changed after refusal: generation=%d revision=%d digest=%x err=%v",
				active.Generation, active.Revision, got, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
