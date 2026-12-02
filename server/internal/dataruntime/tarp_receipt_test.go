package dataruntime

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/proto"
)

func openTarpReceiptTestRuntime(t *testing.T, dir string, cfg ReceiptDatabaseConfig, fresh bool) (*ServingRuntime, *Executor) {
	t.Helper()
	db, err := graphstore.Open(t.Context(), dir, cfg.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](cfg.DefaultTTL)
	if err = cfg.ConfigureGraph(graph); err != nil {
		t.Fatal(err)
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	if err = graph.RestoreStorage(t.Context(), rows, view); err != nil {
		t.Fatal(err)
	}
	_ = view.Close()
	stage := func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		if writer == nil {
			writer = graph
		}
		return writer.StoreRows(ctx, rows, snap, batch, gen, keys)
	}
	r, err := NewTarpReceiptServingRuntime(t.Context(), graph, db, stage, cfg, fresh)
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	s := r.Executor().WithTombstoneTTL(time.Hour)
	rep := r.Replication()
	if err = r.CertifyInstallation(s, rep); err != nil {
		t.Fatal(err)
	}
	if err = r.CertifyReceiptBackup(s, rep); err != nil {
		t.Fatal(err)
	}
	if err = r.ActivatePublicReceipts(s, rep); err != nil {
		t.Fatal(err)
	}
	return r, s
}

func TestTarpReceiptsSurviveRelayEvictionAndRestart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "store")
	config := durableRuntimeTestConfig("")
	config.BaselineCodec = &receiptBaselineTestCodec{}
	config.Log.Capacity = 1
	rt, s := openTarpReceiptTestRuntime(t, dir, config, true)
	gen := rt.receipt.generation
	req := &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: "original", Value: &pb.Vertex_String_{String_: "first"}}}, IfAbsent: true, ReceiptContext: publicReceiptContext(t, rt, 0x57, 1)}
	first, err := s.PutVertices(t.Context(), req)
	if err != nil || first.GetOutcomes()[0] != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		t.Fatalf("first put %v, %v", first, err)
	}
	_, err = s.PutVertex(t.Context(), &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "original", Value: &pb.Vertex_String_{String_: "overwritten"}}})
	if err != nil {
		t.Fatal(err)
	}
	// A trusted caller can fence the receiver, but a graph-only generation
	// must never replace the durable receipt catalog.
	finish, err := s.BeginSnapshotInstallChecked(t.Context(), func() error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if err := finish(true); err == nil {
		t.Fatal("graph-only Snapshot replaced the receipt database")
	}
	if err = rt.Close(); err != nil {
		t.Fatal(err)
	}
	rt, s = openTarpReceiptTestRuntime(t, dir, config, false)
	if rt.receipt.generation != gen {
		t.Fatal("receipt endpoint rotated on ordinary restart")
	}
	replay, err := s.PutVertices(t.Context(), req)
	if err != nil || !proto.Equal(first, replay) {
		t.Fatalf("replay %v, %v", replay, err)
	}
	record, err := s.GetReceiptStatuses(t.Context(), &pb.GetReceiptStatusesRequest{OperationIds: req.ReceiptContext.OperationIds})
	if err != nil || len(record.GetStatuses()) != 1 || record.GetStatuses()[0].GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED || record.GetStatuses()[0].GetReceipt().GetOriginalResult().GetPutVertexOutcome() != first.Outcomes[0] {
		t.Fatalf("status %v, %v", record, err)
	}
	vertex, err := s.GetVertex(t.Context(), &pb.GetVertexRequest{Key: "original"})
	if err != nil || vertex.GetVertex().GetString_() != "overwritten" || s.LocalSeq(config.NodeID) != 2 {
		t.Fatalf("receipt replay reapplied graph or relay: %v %v", vertex, err)
	}
}

func TestTarpReceiptSnapshotRestoresBoundMarkerAndRetiredCatalog(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "store")
	config := baselineRuntimeTestConfig("")
	image := newReceiptBaselineTestImage(t, config)
	highWater := image.capture.Receipts.ClockHighWaterMillis
	// Retired epochs sort on opposite sides of the active epoch (0x81).
	retired, _ := mustRetiredCatalogSnapshot(t, config.Receipt, highWater, 0x47)
	last, _ := mustRetiredCatalogSnapshot(t, config.Receipt, highWater, 0xc7)
	retired.Epochs = append(retired.Epochs, last.Epochs...)
	setReceiptBaselineTestRetired(&image, retired)
	config.BaselineCodec = image.codec
	rt, s := openTarpReceiptTestRuntime(t, dir, config, true)
	genesis := rt.receipt.generation
	if err := s.InstallReceiptBaseline(t.Context(), image.capture); err != nil {
		t.Fatal(err)
	}
	if rt.receipt.generation == genesis {
		t.Fatal("snapshot did not rotate receipt endpoint")
	}
	newGen := rt.receipt.generation
	ref := rt.receipt.committedBaseline
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	rt, s = openTarpReceiptTestRuntime(t, dir, config, false)
	if rt.receipt.generation != newGen || rt.receipt.committedBaseline != ref || s.LocalSeq(image.origin) != 1 {
		t.Fatal("snapshot marker/endpoint/origin mismatch")
	}
	view, err := rt.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer view.Close()
	w, err := rt.TarpBackupWitness(view.Snapshot, view.Generation)
	if err != nil || w.ReceiptRetiredCount != 4 || w.ReceiptCount != 1 || w.ReceiptBaselineDigest != ref {
		t.Fatalf("restored witness %+v, %v", w, err)
	}
	rep := rt.Replication()
	stream := &replicationSnapshotRecorder{}
	if err := rep.Snapshot(t.Context(), &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT}, stream); err != nil {
		t.Fatal(err)
	}
	// The receiving side verifies strict order of both policies and receipt IDs.
	decoded, err := DecodeReceiptSnapshotFrames(stream.frames, rt.receipt.policy, receiptSnapshotTestCatalogConfig(image.capture))
	if err != nil {
		t.Fatal(err)
	}
	if len(decoded.Receipts.Receipts) != 1 || len(decoded.Retired.Epochs) != 2 {
		t.Fatalf("streamed %d active receipts and %d retired epochs", len(decoded.Receipts.Receipts), len(decoded.Retired.Epochs))
	}
}

func TestTarpReceiptRestartPreservesAcceptedRemoteClockFloor(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "store")
	config := durableRuntimeTestConfig("")
	config.BaselineCodec = &receiptBaselineTestCodec{}
	rt, s := openTarpReceiptTestRuntime(t, dir, config, true)
	remote := hlc.NodeID{7}
	future := time.Now().Add(hlc.DefaultMaxSkew / 2).UnixNano()
	m := &pb.Mutation{Origin: remote[:], Seq: 1, Hlc: newHLC(future, remote), Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "remote", Value: &pb.Vertex_String_{String_: "accepted"}}}}}}
	if err := s.ApplyMutation(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	rt, _ = openTarpReceiptTestRuntime(t, dir, config, false)
	if now := rt.clock.Now(); now.WallNs < future || (now.WallNs == future && now.Logical == 0) {
		t.Fatalf("reopened clock %v below accepted remote floor", now)
	}
}

func TestTarpReceiptVertexAcknowledgesOnlyAppliedGraphSlots(t *testing.T) {
	ctx := t.Context()
	cfg := durableRuntimeTestConfig("")
	cfg.BaselineCodec = &receiptBaselineTestCodec{}
	rt, executor := openTarpReceiptTestRuntime(t, filepath.Join(t.TempDir(), "store"), cfg, true)
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	const retained, fresh = "retained", "fresh"
	vertex := func(key, value string) *pb.Vertex {
		return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}}
	}

	// Install a committed, still-resident graph value. The receipt can
	// certify that it skipped this key without owning the earlier effect.
	seed, err := rt.graph.BeginVertexPut([]graphcache.VertexItem[string, *pb.Vertex]{
		{Key: retained, Value: vertex(retained, "prior")},
	}, rt.clock.Now(), false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer seed.Abort()
	if err := rt.GraphStore().UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return seed.StoreRows(ctx, rows, snap, w, gen, graphcache.StorageKeys[string]{Vertices: []string{retained}})
	}); err != nil {
		t.Fatal(err)
	}
	seed.Commit()

	req := &pb.PutVerticesRequest{
		IfAbsent: true, ReceiptContext: publicReceiptContext(t, rt, 0x72, 3),
		Vertices: []*pb.Vertex{vertex(retained, "skip"), vertex(fresh, "accepted"), vertex(fresh, "skip duplicate")},
	}
	first, err := executor.PutVertices(ctx, req)
	outcomes := []pb.PutOutcome{
		pb.PutOutcome_PUT_OUTCOME_CONDITION_NOT_MET,
		pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE,
		pb.PutOutcome_PUT_OUTCOME_CONDITION_NOT_MET,
	}
	if err != nil || !slices.Equal(first.GetOutcomes(), outcomes) {
		t.Fatalf("receipt outcomes = %v/%v, want %v", first, err, outcomes)
	}
	if replay, err := executor.PutVertices(ctx, req); err != nil || !proto.Equal(replay, first) {
		t.Fatalf("receipt replay = %v/%v, want %v", replay, err, first)
	}
	if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		for key, want := range map[string]string{retained: "prior", fresh: "accepted"} {
			v, found, err := rows.GetVertex(snap, gen, key)
			if err != nil || !found || v.Value.GetString_() != want {
				t.Fatalf("committed %q = %+v/%t/%v, want %q", key, v, found, err, want)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Break row hydration after publication to distinguish the untouched warm
	// payload from the accepted cold payload without inspecting private slots.
	if err := rt.GraphStore().UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(rows.DeleteVertex(w, gen, retained), rows.DeleteVertex(w, gen, fresh))
	}); err != nil {
		t.Fatal(err)
	}
	if v, found, err := rt.graph.ReadVertex(retained); err != nil || !found || v.GetString_() != "prior" {
		t.Fatalf("no-effect receipt acknowledged another Vertex: %v/%t/%v", v, found, err)
	}
	if _, found, err := rt.graph.ReadVertex(fresh); found || !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("accepted payload failed to enter cold residency: %t/%v", found, err)
	}
}
