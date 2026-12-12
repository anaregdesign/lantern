package dataruntime

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/tarp"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func openTarpReceiptTestRuntime(t *testing.T, dir string, cfg ReceiptDatabaseConfig, fresh bool) (*ServingRuntime, *Executor) {
	t.Helper()
	return openTarpReceiptTestRuntimeWithStoragePolicy(t, dir, cfg, fresh, false)
}

func openTarpReceiptTestRuntimeWithStoragePolicy(t *testing.T, dir string, cfg ReceiptDatabaseConfig, fresh, sparse bool) (*ServingRuntime, *Executor) {
	t.Helper()
	db, err := graphstore.Open(t.Context(), dir, cfg.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](cfg.DefaultTTL)
	if err = cfg.ConfigureGraph(graph); err != nil {
		t.Fatal(err)
	}
	restore := graph.RestoreStorage
	if sparse {
		restore = graph.RestoreGraphOnlyStorageForServing
	}
	stage, err := restoreGraphStorage(t.Context(), graph, db, restore)
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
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

func TestTarpReceiptReopenTrimsRelayAfterTopologyRecovery(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	cfg := durableRuntimeTestConfig(dir)
	cfg.NamespaceFormat, cfg.DefaultTTL = keyspace.Version, 0
	cfg.ConfigureGraph = func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
		graph.RetainDanglingEdgeHistory()
		graphcache.EnableStorageKeyPrefixIndex(graph)
		return nil
	}
	seed, s := openTarpReceiptTestRuntime(t, dir, cfg, true)
	request := &pb.PutVerticesRequest{ReceiptContext: publicReceiptContext(t, seed, 0x52, 2), Vertices: []*pb.Vertex{
		{Key: "tail", Value: &pb.Vertex_String_{String_: "original"}},
		{Key: "head"},
	}}
	result, err := s.Public().PutVertices(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	id := graphcache.ContribID{1}
	if _, err := s.Public().AddEdge(ctx, &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: "tail", Head: "head", Weight: 7}, ContribId: id[:]}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "third"}}); err != nil {
		t.Fatal(err)
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	const elapsed = keyspace.DataPrefix + "elapsed"
	if err := seed.GraphStore().UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		// Model a finite primary that elapsed while nobody was serving.
		expiration := time.Unix(1, 0)
		return rows.PutVertex(w, gen, elapsed, graphstore.Vertex[*pb.Vertex]{
			Value:      &pb.Vertex{Key: elapsed, Expiration: timestamppb.New(expiration)},
			Expiration: expiration, HLC: hlc.Timestamp{WallNs: 1, NodeID: cfg.NodeID},
		})
	}); err != nil {
		t.Fatal(err)
	}
	origins := requireTarpPeerOriginFrontier(t, seed)
	if len(origins) != 1 || origins[0].GetLastSeq() != 3 {
		t.Fatalf("seeded Origin = %v", origins)
	}
	seedBytes := assertPublishedRelayStorageBytes(t, seed)
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}

	cfg.Log.Capacity = 2
	db, err := graphstore.OpenExisting(ctx, dir, cfg.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	before, err := seed.tarp.readCut(old.Snapshot, old.Generation)
	if err != nil || before.first != 1 || before.last != 3 {
		t.Fatalf("seeded relay = %+v/%v", before, err)
	}
	firstKey := tarpEntryKey(old.Generation, before.first)
	firstRow, err := old.Snapshot.Get(firstKey)
	if err != nil {
		t.Fatal(err)
	}
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](cfg.DefaultTTL)
	if err := cfg.ConfigureGraph(graph); err != nil {
		t.Fatal(err)
	}
	stage, err := RestoreNamespacedGraphOnlyStorage(ctx, graph, db)
	if err != nil {
		t.Fatal(err)
	}
	if graph.UsesSettledUnprojectedEdgeHeaders() {
		t.Fatal("private recovery already exposed its topology")
	}
	rt, err := NewTarpReceiptServingRuntime(ctx, graph, db, stage, cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	if got, want := assertPublishedRelayStorageBytes(t, rt), seedBytes-seed.tarp.retainedRelayBytes(firstKey, firstRow); got != want {
		t.Fatalf("trimmed Receipt relay charged %d bytes, want %d", got, want)
	}
	if !graph.UsesSettledUnprojectedEdgeHeaders() || graph.EdgeCount() != 1 || len(graph.SnapshotVertices()) != 0 {
		t.Fatal("lower capacity lost normalized durable topology")
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		after, err := rt.tarp.readCut(view.Snapshot, view.Generation)
		if err != nil || after.first != 2 || after.last != before.last || after.digest != before.digest ||
			after.originWitness() != before.originWitness() || !rt.tarp.acknowledgesOrigins(after) {
			t.Fatalf("trimmed relay = %+v/%v", after, err)
		}
		physicalFirst, err := readRelayPhysicalFirst(ctx, view.Snapshot, view.Generation, after.first)
		if err != nil || physicalFirst != 1 {
			t.Fatalf("reopen did physical cleanup before readiness: %d/%v", physicalFirst, err)
		}
		for seq := after.first; seq <= after.last; seq++ {
			prior, err := old.Snapshot.Get(tarpEntryKey(old.Generation, seq))
			if err != nil {
				t.Fatal(err)
			}
			current, err := view.Snapshot.Get(tarpEntryKey(view.Generation, seq))
			if err != nil || !bytes.Equal(current, prior) {
				t.Fatalf("retained relay record %d changed: %v", seq, err)
			}
		}
		if _, found, err := rows.GetVertexMetadata(view.Snapshot, view.Generation, elapsed); err != nil || found {
			t.Fatalf("selected expired primary after readiness: %t/%v", found, err)
		}
		if _, found, err := rows.GetVertexMetadata(old.Snapshot, old.Generation, elapsed); err != nil || !found {
			t.Fatalf("old pin lost its expired primary: %t/%v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s, replication := rt.Executor().WithTombstoneTTL(time.Hour), rt.Replication()
	if err := rt.CertifyInstallation(s, replication); err != nil {
		t.Fatal(err)
	}
	if err := rt.CertifyReceiptBackup(s, replication); err != nil {
		t.Fatal(err)
	}
	if err := rt.ActivatePublicReceipts(s, replication); err != nil {
		t.Fatal(err)
	}
	if err := s.reclaimRelayMaintenanceTurn(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		if _, err := view.Snapshot.Get(tarpEntryKey(view.Generation, 1)); !errors.Is(err, tarp.ErrNotFound) {
			t.Fatalf("scheduled maintenance did not reclaim the obsolete row: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := requireTarpPeerOriginFrontier(t, rt); !slices.EqualFunc(got, origins, func(a, b *pb.OriginState) bool { return proto.Equal(a, b) }) {
		t.Fatalf("admitted Origin changed across trim: %v", got)
	}
	if replay, err := s.Public().PutVertices(ctx, request); err != nil || !proto.Equal(replay, result) || s.LocalSeq(cfg.NodeID) != 3 {
		t.Fatalf("original Receipt after lower-capacity reopen = %v/%v", replay, err)
	}
	if edge, err := s.Public().GetEdge(ctx, &pb.GetEdgeRequest{Tail: "tail", Head: "head"}); err != nil || edge.GetEdge().GetWeight() != 7 {
		t.Fatalf("admitted settled Edge after recovery = %v/%v", edge, err)
	}
}

func TestTarpReceiptStatusUsesOnlyDurableEvidence(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*testing.T, *tarp.WriteBatch, []byte, []byte) []byte
		code   connect.Code
		state  pb.MutationReceiptState
	}{
		{
			name: "durable absence",
			mutate: func(_ *testing.T, batch *tarp.WriteBatch, key, _ []byte) []byte {
				batch.Delete(key)
				return nil
			},
			state: pb.MutationReceiptState_MUTATION_RECEIPT_STATE_NOT_YET_OBSERVED,
		},
		{
			name: "invalid durable deadline",
			mutate: func(t *testing.T, batch *tarp.WriteBatch, key, raw []byte) []byte {
				row := new(pb.SnapshotReceipt)
				if err := proto.Unmarshal(raw, row); err != nil {
					t.Fatal(err)
				}
				row.DeadlineUnixMs++
				replacement, err := proto.MarshalOptions{Deterministic: true}.Marshal(row)
				if err != nil {
					t.Fatal(err)
				}
				batch.Put(key, replacement)
				return replacement
			},
			code: connect.CodeInternal,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runtime, svc, _ := newActivatedReceiptService(t, 8)
			receiptContext := publicReceiptContext(t, runtime, 0x73, 1)
			if _, err := svc.PutVertices(t.Context(), &pb.PutVerticesRequest{
				Vertices: []*pb.Vertex{{Key: "durable", Value: &pb.Vertex_Nil{Nil: true}}},
				IfAbsent: true, ReceiptContext: receiptContext,
			}); err != nil {
				t.Fatal(err)
			}
			id := receiptContext.GetOperationIds()[0]
			err := runtime.GraphStore().Update(func(gen uint64, snap *tarp.Snapshot, batch *tarp.WriteBatch) error {
				cut, err := readTarpReceiptCut(snap, gen)
				if err != nil {
					return err
				}
				key := append(tarpServiceKey(gen, tarpReceiptRow), id...)
				raw, err := snap.Get(key)
				if err != nil {
					return err
				}
				cut.toggleRow(raw)
				if replacement := tc.mutate(t, batch, key, raw); replacement != nil {
					cut.toggleRow(replacement)
				} else {
					cut.count--
				}
				batch.Put(tarpServiceKey(gen, tarpReceiptManifest), cut.encode())
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			response, err := svc.GetReceiptStatus(t.Context(), &pb.GetReceiptStatusRequest{OperationId: id})
			if tc.code != 0 {
				if connect.CodeOf(err) != tc.code || response != nil {
					t.Fatalf("status = %v, %v, want %v", response, err, tc.code)
				}
				return
			}
			if err != nil || response.GetStatus().GetState() != tc.state || response.GetStatus().GetReceipt() != nil {
				t.Fatalf("status = %v, %v, want %v without receipt", response, err, tc.state)
			}
		})
	}
}

func TestTarpReceiptSnapshotRestoresBoundMarkerAndRetiredCatalog(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "store")
	config := baselineRuntimeTestConfig("")
	image := newReceiptBaselineTestImage(t, config)
	highWater := image.capture.Receipts.ClockHighWaterMillis
	// Retired epochs sort on opposite sides of the active epoch (0x81).
	retired, firstID := mustRetiredCatalogSnapshot(t, config.Receipt, highWater-time.Hour.Milliseconds(), 0x47)
	retired.ClockHighWaterMillis = highWater
	retired.Epochs[0].State.ClockHighWaterMillis = highWater
	last, lastID := mustRetiredCatalogSnapshot(t, config.Receipt, highWater, 0xc7)
	retired.Epochs = append(retired.Epochs, last.Epochs...)
	setReceiptBaselineTestRetired(&image, retired)
	config.BaselineCodec = image.codec
	rt, s := openTarpReceiptTestRuntime(t, dir, config, true)
	genesis := rt.receipt.generation
	beforeD4 := requireCertifiedVertexDeadlines(t, rt)
	if err := s.InstallReceiptBaseline(t.Context(), image.capture); err != nil {
		t.Fatal(err)
	}
	if afterD4 := requireCertifiedVertexDeadlines(t, rt); beforeD4 == afterD4 {
		t.Fatal("receipt baseline selection retained the old D4 image witness")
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
	requireCertifiedVertexDeadlines(t, rt)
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
	cut, err := readTarpReceiptCut(view.Snapshot, view.Generation)
	if err != nil {
		t.Fatal(err)
	}
	want := image.capture.Receipts.Receipts[0]
	reader := tarpReceiptAdmission{gen: view.Generation, snap: view.Snapshot, policy: rt.receipt.policy, highWater: cut.highWater}
	row, found, err := reader.Receipt(want.ID)
	if err != nil || !found || !bytes.Equal(row.Result, want.Result) || cut.bytes != want.LogicalBytes() {
		t.Fatalf("selected baseline active proof = %+v, %t, %v, bytes %d", row, found, err, cut.bytes)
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
	old, err := openTarpReceiptTable(t.Context(), view.Generation, view.Snapshot, rt.receipt.policy, false)
	if err != nil || old.retiredPolicyCount != 2 {
		t.Fatalf("older pinned policy census = %v, %v", old, err)
	}
	firstDeadline := retired.Epochs[0].State.Receipts[0].DeadlineMillis
	if _, _, err := rt.receipt.store.ObserveMany(nil, time.UnixMilli(firstDeadline)); err != nil {
		t.Fatal(err)
	}
	stream = &replicationSnapshotRecorder{}
	if err := rep.Snapshot(t.Context(), &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT}, stream); err != nil {
		t.Fatal(err)
	}
	metadata := stream.frames[0].GetHeader().GetReceiptMetadata()
	policies := metadata.GetRetiredPolicies()
	footer := stream.frames[len(stream.frames)-1].GetFooter()
	if metadata.GetClockHighWaterUnixMs() != uint64(firstDeadline) || len(policies) != 1 ||
		!bytes.Equal(policies[0].GetDeploymentEpoch(), last.Epochs[0].Policy.Epoch[:]) ||
		footer.GetRetiredEpochCount() != 1 || footer.GetRetiredReceiptCount() != 1 {
		t.Fatalf("expired policy or row reached native frames: %+v / %+v", metadata, footer)
	}
	var emittedLast bool
	for _, frame := range stream.frames {
		id := frame.GetReceipt().GetOperationId()
		if bytes.Equal(id, firstID[:]) {
			t.Fatal("expired original reached native frames")
		}
		if bytes.Equal(id, lastID[:]) {
			emittedLast = true
			late, err := receiptFromSnapshotRow(frame.GetReceipt())
			if err != nil || !sameReceiptWALDecision(late, last.Epochs[0].State.Receipts[0]) {
				t.Fatalf("live retired original changed: %+v, %v", late, err)
			}
		}
	}

	if !emittedLast {
		t.Fatal("native frames omitted the live retired original")
	}

	// Reopen the old table's first policy after the new high-water was
	// committed. A borrowed policy must come from the same pin as its row.
	var seen []mutationreceipt.ID
	ctx, cancel := context.WithCancel(t.Context())
	_, err = old.scanAt(ctx, highWater, nil, func(_ tarpReceiptPolicy, row mutationreceipt.Receipt) error {
		seen = append(seen, row.ID)
		cancel()
		return ctx.Err()
	})
	cancel()
	if !errors.Is(err, context.Canceled) || !slices.Equal(seen, []mutationreceipt.ID{firstID}) {
		t.Fatalf("canceled old-pin scan saw %v, %v", seen, err)
	}
	seen = nil
	if _, err := old.scanAt(t.Context(), highWater, nil, func(_ tarpReceiptPolicy, row mutationreceipt.Receipt) error {
		seen = append(seen, row.ID)
		return nil
	}); err != nil || !slices.Equal(seen, []mutationreceipt.ID{firstID, want.ID, lastID}) {
		t.Fatalf("old pin no longer has the original complete ordered cut: %v, %v", seen, err)
	}
}

func TestTarpReceiptRetiredWitnessCorruptionRejectsCaptureAndRestart(t *testing.T) {
	config := baselineRuntimeTestConfig(filepath.Join(t.TempDir(), "graph.db"))
	image := newReceiptBaselineTestImage(t, config)
	retired, id := mustRetiredCatalogSnapshot(t, config.Receipt, image.capture.Receipts.ClockHighWaterMillis, 0x47)
	setReceiptBaselineTestRetired(&image, retired)
	config.BaselineCodec = image.codec
	runtime, primary, replication := newActivatedReceiptServiceWithConfig(t, config)
	if err := primary.InstallReceiptBaseline(t.Context(), image.capture); err != nil {
		t.Fatal(err)
	}
	epoch := retired.Epochs[0].Policy.Epoch
	err := runtime.GraphStore().Update(func(gen uint64, _ *tarp.Snapshot, batch *tarp.WriteBatch) error {
		key := append(tarpServiceKey(gen, tarpRetiredRow), epoch[:]...)
		batch.Delete(append(key, id[:]...))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	source, policy, err := runtime.ReceiptWholeStateBackupSource(primary, replication)
	if err != nil {
		t.Fatal(err)
	}
	capture, err := source.Capture(t.Context(), policy)
	if err == nil || len(capture.Graph) != 0 || len(capture.Retired.Epochs) != 0 {
		t.Fatalf("corrupt retired evidence was captured: %+v, %v", capture, err)
	}
	stream := &replicationSnapshotRecorder{}
	if err := replication.Snapshot(t.Context(), &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT}, stream); err == nil || len(stream.frames) != 0 {
		t.Fatalf("corrupt retired evidence was streamed: %d frames, %v", len(stream.frames), err)
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := OpenReceiptDatabase(t.Context(), config, false)
	if restarted != nil {
		_ = restarted.Close()
	}
	if err == nil || restarted != nil {
		t.Fatalf("corrupt retired evidence enabled restart: %v, %v", restarted, err)
	}
}

func TestTarpReceiptStartupNeedsNoRetiredProofWorkspace(t *testing.T) {
	testTarpReceiptStartupWithoutRetiredWorkspace(t, filepath.Join(t.TempDir(), "graph.db"), nil)
}

func TestTarpReceiptRetiredRelationshipPhysicalENOSPC(t *testing.T) {
	volume := requirePhysicalENOSPCVolume(t)
	volume.requireEmpty(t)
	workspace := volume.workspace(t)
	testTarpReceiptStartupWithoutRetiredWorkspace(t, filepath.Join(workspace, "graph.db"), func() func() {
		release := volume.exhaust(t, workspace)
		var free unix.Statfs_t
		if err := unix.Statfs(workspace, &free); err != nil || free.Bavail != 0 {
			t.Fatalf("accepted retired proof requires a verified full filesystem: blocks=%d, %v", free.Bavail, err)
		}
		return release
	})
}

func testTarpReceiptStartupWithoutRetiredWorkspace(t *testing.T, path string, exhaust func() func()) {
	t.Helper()
	ctx := t.Context()
	config := baselineRuntimeTestConfig(path)
	config.Receipt.MaxEntries = 2049
	image := newReceiptBaselineTestImage(t, config)
	issued := image.capture.Receipts.ClockHighWater()
	retired, _ := mustRetiredCatalogSnapshot(t, config.Receipt, issued.UnixMilli(), 0x53)
	member := &retired.Epochs[0]
	seed := member.State.Receipts[0]
	// 4,097 postings exceeded the previous restart sorter's in-memory run.
	const count = 2049
	member.State.Receipts = make([]mutationreceipt.Receipt, count)
	for i := range member.State.Receipts {
		var nonce [24]byte
		binary.BigEndian.PutUint64(nonce[:], uint64(i+1))
		row := seed
		id, err := mutationreceipt.NewID(member.Policy.Epoch, issued, nonce)
		if err != nil {
			t.Fatal(err)
		}
		row.ID = id
		copy(row.Group[:], nonce[:])
		if i < 2048 {
			row.Kind, row.HasContrib, row.ContribID = mutationreceipt.AddEdge, true, nonce
			row.Result = []byte{0x3f, 0x80, 0, 0}
		}
		member.State.Receipts[i] = row
	}
	setReceiptBaselineTestRetired(&image, retired)
	config.BaselineCodec = image.codec
	runtime, primary, _ := newActivatedReceiptServiceWithConfig(t, config)
	if err := primary.InstallReceiptBaseline(ctx, image.capture); err != nil {
		t.Fatal(err)
	}
	var before TarpBackupWitness
	db := runtime.GraphStore()
	budget := scratch.NewVolumeBudget(0)
	if err := db.SetVolumeBudget(budget); err != nil {
		t.Fatal(err)
	}
	revision := db.CommittedRevision()
	scratchDir := runtime.receipt.retiredSpoolPath
	if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		var err error
		before, err = runtime.TarpBackupWitness(snap, gen)
		if err != nil {
			return err
		}
		cut, err := readTarpReceiptStartupState(ctx, snap, gen, runtime.receipt.policy, false)
		if err != nil || cut.endpoint != before.ReceiptGeneration || cut.retiredDigest != before.ReceiptRetiredDigest {
			t.Fatalf("accepted proof at zero fresh capacity changed or rejected the cut: %v", err)
		}
		if got := budget.Observe(); got != (scratch.VolumeObservation{}) {
			t.Fatalf("accepted Receipt proof refused or retained scratch: %+v", got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := graphstore.OpenExisting(ctx, config.Path, config.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.SetVolumeBudget(budget); err != nil {
		t.Fatal(err)
	}
	var release func()
	if exhaust != nil {
		// Tarp must be opened before testing Lantern's proof. Generic Tarp
		// open creates its own work directory on this same filesystem.
		release = exhaust()
	}
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](config.DefaultTTL)
	if err := durableRuntimeGraphPolicy(config)(graph); err != nil {
		t.Fatal(err)
	}
	stage, err := RestoreGraphStorage(ctx, graph, db)
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := NewTarpReceiptServingRuntime(ctx, graph, db, stage, config, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	primary, replication := reopened.Executor().WithTombstoneTTL(time.Hour), reopened.Replication()
	if err := reopened.CertifyInstallation(primary, replication); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(scratchDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Full reopen left a retired proof workspace: %v", err)
	}
	if got := budget.Observe(); got.AccountedBytes != 0 {
		t.Fatalf("Full reopen retained proof scratch: %+v", got)
	}
	if reopened.GraphStore().CommittedRevision() != revision || primary.LocalSeq(image.origin) != 1 {
		t.Fatal("Full reopen changed the accepted revision or origin")
	}
	if err := reopened.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		after, err := reopened.TarpBackupWitness(snap, gen)
		if err != nil {
			return err
		}
		if after != before || after.ReceiptCount != 1 || after.ReceiptRetiredCount != uint64(count+1) {
			t.Fatal("Full reopen changed the accepted witness")
		}
		table, err := openTarpReceiptTable(ctx, gen, snap, reopened.receipt.policy, false)
		if err != nil {
			return err
		}
		active, actual, err := table.capture(ctx)
		if err != nil {
			return err
		}
		if !slices.EqualFunc(active.Receipts, image.capture.Receipts.Receipts, sameReceiptWALDecision) ||
			len(actual.Epochs) != 1 || actual.Epochs[0].Policy != member.Policy ||
			!slices.EqualFunc(actual.Epochs[0].State.Receipts, member.State.Receipts, sameReceiptWALDecision) {
			t.Fatal("Full reopen changed an active or retired Original")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if release != nil {
		t.Logf("Lantern startup over the reopened Tarp owner verified %d exact retired Originals without a workspace on the exhausted filesystem", count)
		release()
	}
}

func TestTarpReceiptStartupChecksRetiredRelationships(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		conflictCount        bool
		conflictContribution bool
		orphanPosting        bool
		missingPosting       bool
	}{
		{name: "group position"},
		{name: "group count", conflictCount: true},
		{name: "contribution owner", conflictContribution: true},
		{name: "orphan posting", orphanPosting: true},
		{name: "missing posting", missingPosting: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := baselineRuntimeTestConfig(filepath.Join(t.TempDir(), "graph.db"))
			config.Receipt.MaxEntries = 512
			image := newReceiptBaselineTestImage(t, config)
			highWater := image.capture.Receipts.ClockHighWaterMillis
			retired, _ := mustRetiredCatalogSnapshot(t, config.Receipt, highWater, 0x53)
			member := &retired.Epochs[0]
			row := &member.State.Receipts[0]
			if tc.conflictContribution {
				row.Kind, row.HasContrib, row.ContribID = mutationreceipt.AddEdge, true, mutationreceipt.ContribID{0x53}
				row.Result = []byte{0x3f, 0x80, 0, 0}
			}
			setReceiptBaselineTestRetired(&image, retired)
			config.BaselineCodec = image.codec
			runtime, primary, _ := newActivatedReceiptServiceWithConfig(t, config)
			if err := primary.InstallReceiptBaseline(t.Context(), image.capture); err != nil {
				t.Fatal(err)
			}
			duplicate := *row
			duplicate.ID = receiptOperationID(t, member.Policy.Epoch, time.UnixMilli(highWater), 0x54)
			if tc.conflictCount {
				duplicate.Index, duplicate.Count = 1, 2
			}
			if tc.conflictContribution {
				duplicate.Group = mutationreceipt.GroupID{0x54}
			}
			err := runtime.GraphStore().Update(func(gen uint64, view *tarp.Snapshot, batch *tarp.WriteBatch) error {
				if tc.missingPosting {
					batch.Delete(tarpRetiredPositionKey(gen, member.Policy.Epoch, *row))
					return nil
				}
				if tc.orphanPosting {
					duplicate.Group = mutationreceipt.GroupID{0x54}
					putTarpRetiredReceiptRelationships(batch, gen, member.Policy.Epoch, duplicate)
					return nil
				}
				cut, err := readTarpReceiptCut(view, gen)
				if err != nil {
					return err
				}
				raw, err := encodeTarpReceipt(duplicate)
				if err != nil {
					return err
				}
				// The row and witness are internally consistent. Only the
				// relationship with a different committed ID is invalid.
				identity := append(append([]byte(nil), member.Policy.Epoch[:]...), duplicate.ID[:]...)
				cut.addRetired(tarpRetiredRow, identity, raw)
				batch.Put(append(tarpServiceKey(gen, tarpRetiredRow), identity...), raw)
				putTarpRetiredReceiptRelationships(batch, gen, member.Policy.Epoch, duplicate)
				batch.Put(tarpServiceKey(gen, tarpReceiptManifest), cut.encode())
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			scratch := runtime.receipt.retiredSpoolPath
			if err := runtime.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := OpenReceiptDatabase(t.Context(), config, false)
			if reopened != nil {
				_ = reopened.Close()
			}
			if reopened != nil || !errors.Is(err, errTarpRetiredReceiptRelationship) || !errors.Is(err, mutationreceipt.ErrInvalidSnapshot) {
				t.Fatalf("restart with conflicting retired evidence = %v, %v", reopened, err)
			}
			if _, err := os.Lstat(scratch); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("rejected restart retained the receipt verification workspace: %v", err)
			}
		})
	}
}

func TestTarpFreshReceiptPersistsClockInGenesis(t *testing.T) {
	var genesisRevision, genesisSequence uint64
	for _, test := range []struct {
		name  string
		clock time.Time
	}{
		{"epoch", time.UnixMilli(0)},
		{"advancing", time.UnixMilli(2000)},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := certifiedReceiptOrdinaryAddConfig(t.TempDir())
			cfg.Now = time.UnixMilli(0)
			cfg.Receipt.ClockHighWater = test.clock
			r, _ := openCertifiedReceiptOrdinaryAddDatabase(t, cfg, true, 0)
			if err := r.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				cut, err := readTarpReceiptCut(view.Snapshot, view.Generation)
				if err != nil {
					return err
				}
				if cut.highWater != test.clock.UnixMilli() || !cut.matchesPublished(r.receipt) || cut.count != 0 {
					t.Fatalf("fresh Receipt cut: %+v", cut)
				}
				if test.clock.Equal(cfg.Now) {
					genesisRevision, genesisSequence = view.Revision, view.Snapshot.Sequence()
				} else if view.Revision != genesisRevision || view.Snapshot.Sequence() != genesisSequence {
					t.Fatalf("fresh clock added a commit: revision/sequence = %d/%d, want %d/%d",
						view.Revision, view.Snapshot.Sequence(), genesisRevision, genesisSequence)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
	t.Run("unrepresentable", func(t *testing.T) {
		cfg := certifiedReceiptOrdinaryAddConfig(t.TempDir())
		cfg.Now = time.UnixMilli(maxTarpReceiptClockMillis + 1)
		rt, err := OpenReceiptDatabase(t.Context(), cfg, true)
		if rt != nil {
			t.Cleanup(func() { _ = rt.Close() })
		}
		if rt != nil || !errors.Is(err, mutationreceipt.ErrInvalidClock) {
			t.Fatalf("unrepresentable Fresh clock: %v/%v", rt, err)
		}
		db, err := graphstore.OpenExisting(t.Context(), cfg.Path, cfg.NodeID)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		if got := db.CommittedRevision(); got != 0 {
			t.Fatalf("unrepresentable clock selected Graph revision %d", got)
		}
	})
}

func TestTarpReceiptRestartPersistsClockBeforeReadOnlySnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		now := time.Now().Truncate(time.Millisecond)
		cfg := certifiedReceiptOrdinaryAddConfig(t.TempDir())
		r, s := openCertifiedReceiptOrdinaryAddDatabase(t, cfg, true, 0)
		expiry := timestamppb.New(now.Add(time.Hour))
		seed := func(key string, tag byte, issued time.Time) (*pb.PutVerticesRequest, []byte) {
			t.Helper()
			req := &pb.PutVerticesRequest{
				Vertices: []*pb.Vertex{{
					Key: key, Expiration: expiry, Value: &pb.Vertex_String_{String_: key},
				}},
				IfAbsent: true, ReceiptContext: publicReceiptContext(t, r, tag, 1),
			}
			req.ReceiptContext.OperationIds[0] = receiptOperationID(t, cfg.Receipt.Epoch, issued, tag).Bytes()
			resp, err := s.Public().PutVertices(ctx, req)
			if got := resp.GetOutcomes(); err != nil || len(got) != 1 || got[0] != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
				t.Fatalf("seed %s receipt: %v/%v", key, resp, err)
			}
			data, err := proto.MarshalOptions{Deterministic: true}.Marshal(resp)
			if err != nil {
				t.Fatal(err)
			}
			return req, data
		}
		oldIssued := now.Add(-time.Minute)
		old, _ := seed("expired-receipt", 0x31, oldIssued)
		live, result := seed("live-receipt", 0x32, now)
		statusReq := &pb.GetReceiptStatusesRequest{OperationIds: [][]byte{
			old.GetReceiptContext().GetOperationIds()[0], live.GetReceiptContext().GetOperationIds()[0],
		}}
		advanced := oldIssued.Add(cfg.Receipt.Retention)
		type selected struct {
			cut                            tarpReceiptCut
			generation, revision, sequence uint64
			originals, relay               [2]string
			origin                         string
		}
		read := func() (cut selected) {
			t.Helper()
			if err := r.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				cut.generation, cut.revision, cut.sequence = view.Generation, view.Revision, view.Snapshot.Sequence()
				var err error
				cut.cut, err = readTarpReceiptCut(view.Snapshot, view.Generation)
				if err != nil {
					return err
				}
				for i, id := range statusReq.OperationIds {
					row, err := view.Snapshot.Get(append(tarpServiceKey(view.Generation, tarpReceiptRow), id...))
					if err != nil {
						return err
					}
					cut.originals[i] = string(row)
					row, err = view.Snapshot.Get(tarpEntryKey(view.Generation, uint64(i+1)))
					if err != nil {
						return err
					}
					cut.relay[i] = string(row)
				}
				row, err := view.Snapshot.Get(tarpOriginKey(view.Generation, cfg.NodeID))
				cut.origin = string(row)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			return cut
		}
		closeRuntime := func() {
			t.Helper()
			if err := r.Close(); err != nil {
				t.Fatal(err)
			}
		}

		want := read()
		closeRuntime()
		cfg.Now = advanced
		r, _ = openCertifiedReceiptOrdinaryAddDatabase(t, cfg, false, 0)
		stream := &snapshotFrameSink{}
		if err := r.Replication().Snapshot(ctx, &pb.SnapshotRequest{
			RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT, NamespaceFormat: cfg.NamespaceFormat,
		}, stream); err != nil || len(stream.frames) == 0 {
			t.Fatalf("first read-only Snapshot: %d frames/%v", len(stream.frames), err)
		}
		header := stream.frames[0].GetHeader()
		if header.GetReceiptMetadata().GetClockHighWaterUnixMs() != uint64(advanced.UnixMilli()) ||
			hlcFromProto(header.GetCutoffHlc()).WallNs < advanced.UnixNano() || header.GetCutoffLocalSeq() != 2 {
			t.Errorf("first Snapshot did not expose the certified startup floor and Relay frontier: %v", header)
		}
		var receiptIDs [][]byte
		for _, frame := range stream.frames {
			if row := frame.GetReceipt(); row != nil {
				receiptIDs = append(receiptIDs, row.GetOperationId())
			}
		}
		if len(receiptIDs) != 1 || !bytes.Equal(receiptIDs[0], statusReq.OperationIds[1]) {
			t.Errorf("first Snapshot included the elapsed original: %x", receiptIDs)
		}
		want.cut.highWater = advanced.UnixMilli()
		want.revision++
		want.sequence += 2
		if got := read(); got != want {
			t.Errorf("startup did not select only Receipt clock and Graph H: revision/seq/clock = %d/%d/%d, want %d/%d/%d",
				got.revision, got.sequence, got.cut.highWater, want.revision, want.sequence, want.cut.highWater)
		}
		closeRuntime() // Still no client mutation or clock-advancing status read after the first restart.

		cfg.Now = now
		r, s = openCertifiedReceiptOrdinaryAddDatabase(t, cfg, false, 0)
		if got := read(); got != want {
			t.Errorf("rolled-back restart did not preserve the selected cut: revision/seq/clock = %d/%d/%d",
				got.revision, got.sequence, got.cut.highWater)
		}
		capability, err := s.GetReceiptCapability(ctx, nil)
		if err != nil || !capability.GetEnabled() || capability.GetServerNowUnixMs() != uint64(advanced.UnixMilli()) ||
			!proto.Equal(capability.GetEndpoint(), live.GetReceiptContext().GetEndpoint()) ||
			!bytes.Equal(capability.GetPolicy().GetFingerprint(), want.cut.policy[:]) {
			t.Errorf("rolled-back capability changed the clock or binding: %v/%v", capability, err)
		}
		status, err := s.GetReceiptStatuses(ctx, statusReq)
		if got := status.GetStatuses(); err != nil || len(got) != 2 ||
			got[0].GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_NO_LONGER_PROVABLE || got[0].GetReceipt() != nil ||
			got[1].GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED {
			t.Errorf("rolled-back status exposed an elapsed Original or lost a live one: %v/%v", status, err)
		}
		beforeReplay := read()
		if reply, err := s.Public().PutVertices(ctx, old); reply != nil || !errors.Is(err, mutationreceipt.ErrNoLongerProvable) {
			t.Errorf("elapsed Original became replayable after rollback: %v/%v", reply, err)
		}
		replay, err := s.Public().PutVertices(ctx, live)
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(replay)
		if err != nil || !bytes.Equal(result, encoded) || read() != beforeReplay {
			t.Errorf("live duplicate changed its result or selected Graph/Receipt/Origin/Relay cut: %x/%v", encoded, err)
		}
		for _, req := range []*pb.PutVerticesRequest{old, live} {
			expected := req.GetVertices()[0]
			got, err := s.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: expected.GetKey()})
			if err != nil || !proto.Equal(got.GetVertex(), expected) {
				t.Errorf("Receipt retention changed Vertex or its absolute TTL: %v/%v", got, err)
			}
		}
		closeRuntime()
	})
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

func TestTarpReceiptPeerExactVertexPublication(t *testing.T) {
	for _, receiver := range []struct {
		name   string
		sparse bool
	}{{"dense", false}, {"sparse", true}} {
		t.Run(receiver.name, func(t *testing.T) {
			ctx := t.Context()
			cfg := durableRuntimeTestConfig("")
			cfg.ConfigureGraph = func(g *graphcache.GraphCache[string, *pb.Vertex]) error {
				graphcache.EnableStorageKeyPrefixIndex(g)
				return nil
			}
			originCfg := cfg
			originCfg.NodeID = hlc.NodeID{0x32}
			origin, source := openTarpReceiptTestRuntimeWithStoragePolicy(t, filepath.Join(t.TempDir(), "origin"), originCfg, true, true)
			dir := filepath.Join(t.TempDir(), "receiver")
			rt, target := openTarpReceiptTestRuntimeWithStoragePolicy(t, dir, cfg, true, receiver.sparse)

			const finite, permanent, terminal, receiverOnly, fresh = "finite", "permanent", "terminal", "receiver-only", "fresh"
			expiry := time.Now().Add(time.Hour)
			vertex := func(key, value string, expiry *timestamppb.Timestamp) *pb.Vertex {
				return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}, Expiration: expiry}
			}
			put := func(rt *ServingRuntime, exec *Executor, id byte, ifAbsent bool, items ...*pb.Vertex) {
				t.Helper()
				req := &pb.PutVerticesRequest{Vertices: items, IfAbsent: ifAbsent, ReceiptContext: publicReceiptContext(t, rt, id, len(items))}
				if _, err := exec.PutVertices(ctx, req); err != nil {
					t.Fatal(err)
				}
			}
			readRelay := func(runtime *ServingRuntime, index int, want []byte) any {
				t.Helper()
				ref := runtime.log.RetainedEntries()[index]
				view, err := runtime.tarp.Pin()
				if err != nil {
					t.Fatal(err)
				}
				entry, err := view.Read(ref)
				if err := errors.Join(err, view.Close()); err != nil {
					t.Fatal(err)
				}
				if want != nil {
					got, err := encodeRelayRecord(entry.Op, 0)
					if err != nil || !bytes.Equal(got, want) {
						t.Fatalf("relay %d changed after retry or reopen: %v", index, err)
					}
				}
				return entry.Op
			}
			read := func(expected map[string]string) {
				t.Helper()
				for _, key := range []string{finite, permanent, terminal, receiverOnly, fresh} {
					got, err := target.GetVertex(ctx, &pb.GetVertexRequest{Key: key})
					want, live := expected[key]
					if live {
						if err != nil || got.GetVertex().GetString_() != want {
							t.Fatalf("Vertex %q = %v/%v, want %q", key, got, err, want)
						}
						deadline := got.GetVertex().GetExpiration()
						if key == finite || key == terminal {
							if deadline == nil || !deadline.AsTime().Equal(expiry) {
								t.Fatalf("Vertex %q expiration = %v, want %v", key, deadline, expiry)
							}
						} else if deadline != nil {
							t.Fatalf("permanent Vertex %q has expiration %v", key, deadline)
						}
						continue
					}
					if connect.CodeOf(err) != connect.CodeNotFound {
						t.Fatalf("Vertex %q = %v/%v, want absent", key, got, err)
					}
				}
				if got := rt.graph.VertexCount(); got != len(expected) {
					t.Fatalf("physical Vertex count = %d, want %d", got, len(expected))
				}
				if receiver.sparse && (!rt.graph.OmitsPermanentIsolatedVertices() || len(rt.graph.SnapshotVertices()) != 0) {
					t.Fatal("sparse receiver retained an isolated descriptor")
				}
			}

			put(rt, target, 0x61, false, vertex(finite, "before", timestamppb.New(expiry)),
				vertex(terminal, "before", timestamppb.New(expiry)), vertex(receiverOnly, "before", nil))
			if err := origin.clock.RestoreFloor(rt.log.RetainedEntries()[0].HLC); err != nil {
				t.Fatal(err)
			}
			put(origin, source, 0x71, true, vertex(finite, "from origin", timestamppb.New(expiry)),
				vertex(permanent, "superseded", nil), vertex(terminal, "born expired", timestamppb.New(time.Now().Add(-time.Minute))),
				vertex(fresh, "new identity", nil))
			originPut := readRelay(origin, 0, nil).(*vertexPutReceiptEnvelope)
			if err := rt.clock.RestoreFloor(originPut.HLC); err != nil {
				t.Fatal(err)
			}
			put(rt, target, 0x65, false, vertex(permanent, "newer", nil))
			beforePut := map[string]string{finite: "before", permanent: "newer", terminal: "before", receiverOnly: "before"}
			read(beforePut)
			// A certified peer decision can add a new causal identity even
			// when the receiver's local-origin capacity is exhausted.
			rt.graph.SetCausalMetadataLimits(graphcache.CausalMetadataLimits{MaxVertexEntries: 1})

			checkReceipts := func(original, relayed []mutationreceipt.Receipt) {
				t.Helper()
				if len(original) != len(relayed) {
					t.Fatalf("receipt count = %d, want %d", len(relayed), len(original))
				}
				for i, want := range original {
					status, got, err := lookupTestActiveReceipt(rt, want.ID, time.Now())
					if err != nil || status != mutationreceipt.Confirmed || got.Intent != want.Intent ||
						!sameReceiptWALDecision(got, want) || relayed[i].Intent != want.Intent || !sameReceiptWALDecision(relayed[i], want) {
						t.Fatalf("receipt %d changed: stored=%+v status=%v relayed=%+v original=%+v err=%v", i, got, status, relayed[i], want, err)
					}
				}
			}
			retry := func(wire *pb.Mutation, unchanged map[string]string) []byte {
				t.Helper()
				previousEntries := rt.ReceiptStats().Entries
				previousLog := rt.log.Len()
				previousCausal := rt.graph.CausalMetadataStats()
				originID, seq := originCfg.NodeID, wire.GetSeq()
				stage := rt.tarp.stage
				rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject staged Receipt Vertex WAL")}
				rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, out graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
					if err := stage(ctx, gen, snap, out, keys, writer); err != nil {
						return err
					}
					return rejected
				}
				err := target.ApplyMutation(ctx, wire)
				rt.tarp.stage = stage
				if !errors.Is(err, rejected) || connect.CodeOf(err) != connect.CodeUnavailable {
					t.Fatalf("definite Vertex receipt rejection = %v", err)
				}
				if rt.ReceiptStats().Entries != previousEntries || rt.log.Len() != previousLog || rt.graph.CausalMetadataStats() != previousCausal ||
					target.LocalSeq(originID) != seq-1 || target.receiptCommitFaulted {
					t.Fatal("definite rejection changed receipt entries, relay, origin, or fault state")
				}
				read(unchanged)
				pending := target.pendingMutations[originID][seq]
				if pending == nil || pending.localReceipt == nil || pending.applied {
					t.Fatalf("missing unpublished receipt decision after rejection: %+v", pending)
				}
				if local, ok := pending.localReceipt.(*vertexPutReceiptEnvelope); ok {
					origin := pending.receipt.(*vertexPutReceiptEnvelope)
					if &local.Original[0] != &origin.Original[0] || &local.Receipts[0] != &origin.Receipts[0] {
						t.Fatal("pending peer Vertex Put retains a duplicate origin request or receipt array")
					}
					for _, effect := range local.Accepted {
						if effect.Outcome == graphcache.PutOutcomeAppliedAndLive && effect.Item.Value != origin.Original[effect.Index] {
							t.Fatalf("pending live decision %d retains another Vertex value", effect.Index)
						}
					}
				}
				want, err := encodeRelayRecord(pending.localReceipt, 0)
				if err != nil {
					t.Fatal(err)
				}
				if err := target.ApplyMutation(ctx, wire); err != nil {
					t.Fatalf("retry peer receipt %d: %v", seq, err)
				}
				if target.LocalSeq(originID) != seq || rt.log.Len() != previousLog+1 {
					t.Fatal("retry did not publish exactly one origin decision")
				}
				return want
			}
			putWire, err := originPut.ReplicationMutation()
			if err != nil {
				t.Fatal(err)
			}
			putRelay := retry(putWire, beforePut)
			peerPut := readRelay(rt, 2, putRelay).(*vertexPutReceiptEnvelope)
			if len(peerPut.Accepted) != 3 || peerPut.Accepted[0].Index != 0 || peerPut.Accepted[1].Index != 2 ||
				peerPut.Accepted[1].Outcome != graphcache.PutOutcomeExpired || peerPut.Accepted[2].Index != 3 {
				t.Fatalf("receiver Put decisions = %+v", peerPut.Accepted)
			}
			checkReceipts(originPut.Receipts, peerPut.Receipts)
			afterPut := map[string]string{finite: "from origin", permanent: "newer", receiverOnly: "before", fresh: "new identity"}
			read(afterPut)

			if err := origin.clock.RestoreFloor(rt.log.RetainedEntries()[1].HLC); err != nil {
				t.Fatal(err)
			}
			deleteResponse, err := source.DeleteVertices(ctx, &pb.DeleteVerticesRequest{
				Keys: []string{finite, finite, receiverOnly}, ReceiptContext: publicReceiptContext(t, origin, 0x76, 3),
			})
			if err != nil || !slices.Equal(deleteResponse.GetExisted(), []bool{true, false, false}) {
				t.Fatalf("origin Delete result = %v/%v", deleteResponse, err)
			}
			originDelete := readRelay(origin, 1, nil).(*vertexDeleteReceiptEnvelope)
			deleteWire, err := originDelete.ReplicationMutation()
			if err != nil {
				t.Fatal(err)
			}
			deleteRelay := retry(deleteWire, afterPut)
			peerDelete := readRelay(rt, 3, deleteRelay).(*vertexDeleteReceiptEnvelope)
			checkReceipts(originDelete.Receipts, peerDelete.Receipts)
			afterDelete := map[string]string{permanent: "newer", fresh: "new identity"}
			read(afterDelete)

			if err := rt.Close(); err != nil {
				t.Fatal(err)
			}
			rt, target = openTarpReceiptTestRuntimeWithStoragePolicy(t, dir, cfg, false, receiver.sparse)
			if target.LocalSeq(originCfg.NodeID) != 2 {
				t.Fatal("reopened receiver lost the origin frontier")
			}
			checkReceipts(originPut.Receipts, readRelay(rt, 2, putRelay).(*vertexPutReceiptEnvelope).Receipts)
			checkReceipts(originDelete.Receipts, readRelay(rt, 3, deleteRelay).(*vertexDeleteReceiptEnvelope).Receipts)
			read(afterDelete)
			rows, err := graphstorage.Rows()
			if err != nil {
				t.Fatal(err)
			}
			if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
				for key, kind := range map[string]graphstore.FloorKind{
					terminal: graphstore.VertexBarrier, finite: graphstore.VertexTombstone, receiverOnly: graphstore.VertexTombstone,
				} {
					floor, found, err := rows.GetFloor(snap, gen, graphstore.FloorKey[string]{Kind: kind, Key: key})
					want := originDelete.HLC
					if kind == graphstore.VertexBarrier {
						want = originPut.HLC
					}
					if err != nil || !found || floor.HLC != want {
						t.Fatalf("reopened Vertex floor %q = %v/%t/%v, want %v", key, floor, found, err, want)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestTarpReceiptVertexPublicationUsesCertifiedConnectedTopology(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	cfg := durableRuntimeTestConfig(dir)
	cfg.NamespaceFormat, cfg.DefaultTTL = keyspace.Version, 0
	cfg.ConfigureGraph = func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
		graph.RetainDanglingEdgeHistory()
		graphcache.EnableStorageKeyPrefixIndex(graph)
		return nil
	}
	const updated, peerDeleted, localDeleted, anchor, independent = "updated", "peer-deleted", "local-deleted", "anchor", "independent"
	value := func(key, payload string) *pb.Vertex {
		return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: payload}}
	}
	seed, seedExecutor := openTarpReceiptTestRuntime(t, dir, cfg, true)
	large := &pb.Vertex{Key: updated, Value: &pb.Vertex_Bytes{Bytes: bytes.Repeat([]byte{0x56}, graphcache.GraphMutationMaxScratchBytes+1)}}
	for _, vertex := range []*pb.Vertex{large, value(peerDeleted, "old peer"), value(localDeleted, "old local"),
		value(anchor, "anchor"), value(independent, "untouched")} {
		if _, err := seedExecutor.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: vertex}); err != nil {
			t.Fatal(err)
		}
	}
	edges := []*pb.Edge{
		{Tail: updated, Head: anchor, Weight: 3},
		{Tail: anchor, Head: peerDeleted, Weight: 5},
		{Tail: localDeleted, Head: anchor, Weight: 7},
		{Tail: anchor, Head: independent, Weight: 11},
	}
	for i, edge := range edges {
		id := graphcache.ContribID{byte(i + 1)}
		if _, err := seedExecutor.Public().AddEdge(ctx, &pb.AddEdgeRequest{Edge: edge, ContribId: id[:]}); err != nil {
			t.Fatal(err)
		}
	}
	seedEntries := seed.log.RetainedEntries()
	baseStamp := seedEntries[len(seedEntries)-1].HLC
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := graphstore.OpenExisting(ctx, dir, cfg.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](cfg.DefaultTTL)
	if err := cfg.ConfigureGraph(graph); err != nil {
		t.Fatal(err)
	}
	stage, err := restoreGraphStorage(ctx, graph, db, graph.RestoreReceiptStorageWithConnectedOmission)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := NewTarpReceiptServingRuntime(ctx, graph, db, stage, cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	target, replication := rt.Executor().WithTombstoneTTL(time.Hour), rt.Replication()
	if err := rt.CertifyInstallation(target, replication); err != nil {
		t.Fatal(err)
	}
	if err := rt.CertifyReceiptBackup(target, replication); err != nil {
		t.Fatal(err)
	}
	if err := rt.ActivatePublicReceipts(target, replication); err != nil {
		t.Fatal(err)
	}
	if !graph.UsesSettledUnprojectedEdgeHeaders() || len(graph.SnapshotVertices()) != 0 || graph.EdgeCount() != len(edges) {
		t.Fatal("target did not reopen with omitted connected descriptors")
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })

	originCfg := cfg
	originCfg.NodeID = hlc.NodeID{0x32}
	origin, source := openTarpReceiptTestRuntime(t, t.TempDir(), originCfg, true)
	if err := origin.clock.RestoreFloor(baseStamp); err != nil {
		t.Fatal(err)
	}
	type wireReceipt interface {
		ReplicationMutation() (*pb.Mutation, error)
	}
	readLast := func(runtime *ServingRuntime) wireReceipt {
		t.Helper()
		entries := runtime.log.RetainedEntries()
		view, err := runtime.tarp.Pin()
		if err != nil {
			t.Fatal(err)
		}
		entry, err := view.Read(entries[len(entries)-1])
		if err := errors.Join(err, view.Close()); err != nil {
			t.Fatal(err)
		}
		return entry.Op.(wireReceipt)
	}
	reject := func(call func() error) {
		t.Helper()
		before := rt.log.Len()
		write := rt.tarp.stage
		refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse connected Vertex Receipt WAL")}
		rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, w graphstore.Writer, keys graphcache.StorageKeys[string],
			writer graphcache.StorageRowWriter[string, *pb.Vertex],
		) error {
			if err := write(ctx, gen, snap, w, keys, writer); err != nil {
				return err
			}
			return refusal
		}
		err := call()
		rt.tarp.stage = write
		if !errors.Is(err, refusal) || connect.CodeOf(err) != connect.CodeUnavailable || rt.log.Len() != before ||
			rt.graph.StorageError() != nil || target.receiptCommitFaulted || len(graph.SnapshotVertices()) != 0 {
			t.Fatalf("definite connected Vertex refusal altered the published cut: %v", err)
		}
	}
	apply := func(operation wireReceipt) {
		t.Helper()
		wire, err := operation.ReplicationMutation()
		if err != nil {
			t.Fatal(err)
		}
		reject(func() error { return target.ApplyMutation(ctx, wire) })
		seq := wire.GetSeq()
		if before, err := target.CommittedOriginSequence(ctx, originCfg.NodeID); err != nil || before != seq-1 {
			t.Fatalf("refused peer WAL Origin = %d/%v", before, err)
		}
		pending := target.pendingMutations[originCfg.NodeID][seq]
		if pending == nil || pending.localReceipt == nil || pending.applied {
			t.Fatal("peer rejection lost its original unpublished receipt")
		}
		want, err := encodeRelayRecord(pending.localReceipt, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := target.ApplyMutation(ctx, wire); err != nil {
			t.Fatal(err)
		}
		got, err := encodeRelayRecord(readLast(rt), 0)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("peer retry changed its persisted evidence: %v", err)
		}
		if after, err := target.CommittedOriginSequence(ctx, originCfg.NodeID); err != nil || after != seq {
			t.Fatalf("peer retry Origin = %d/%v, want %d", after, err, seq)
		}
		var receipts []mutationreceipt.Receipt
		switch operation := operation.(type) {
		case *vertexPutReceiptEnvelope:
			receipts = operation.Receipts
		case *vertexDeleteReceiptEnvelope:
			receipts = operation.Receipts
		}
		for _, original := range receipts {
			status, stored, err := lookupTestActiveReceipt(rt, original.ID, time.Now())
			if err != nil || status != mutationreceipt.Confirmed || stored.Intent != original.Intent || !sameReceiptWALDecision(stored, original) {
				t.Fatalf("original peer receipt changed: %+v/%v/%v", stored, status, err)
			}
		}
	}
	if _, err := source.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: value(updated, "replacement"),
		ReceiptContext: publicReceiptContext(t, origin, 0x61, 1)}); err != nil {
		t.Fatal(err)
	}
	apply(readLast(origin))
	if _, err := source.Public().DeleteVertices(ctx, &pb.DeleteVerticesRequest{Keys: []string{peerDeleted, peerDeleted},
		ReceiptContext: publicReceiptContext(t, origin, 0x62, 2)}); err != nil {
		t.Fatal(err)
	}
	apply(readLast(origin))
	request := &pb.DeleteVerticesRequest{Keys: []string{localDeleted, localDeleted}, ReceiptContext: publicReceiptContext(t, rt, 0x63, 2)}
	localSeq := target.LocalSeq(cfg.NodeID)
	reject(func() error {
		_, err := target.Public().DeleteVertices(ctx, request)
		return err
	})
	result, err := target.Public().DeleteVertices(ctx, request)
	if err != nil || !slices.Equal(result.GetExisted(), []bool{true, false}) || target.LocalSeq(cfg.NodeID) != localSeq+1 {
		t.Fatalf("local connected Delete = %v/%v", result, err)
	}
	duplicate, err := target.Public().DeleteVertices(ctx, request)
	if err != nil || !proto.Equal(result, duplicate) || target.LocalSeq(cfg.NodeID) != localSeq+1 {
		t.Fatalf("local connected Delete receipt replay = %v/%v", duplicate, err)
	}
	for key, want := range map[string]string{updated: "replacement", anchor: "anchor", independent: "untouched"} {
		reply, err := target.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: key})
		if err != nil || reply.GetVertex().GetString_() != want {
			t.Fatalf("selected Vertex %q = %v/%v", key, reply, err)
		}
	}
	for _, key := range []string{peerDeleted, localDeleted} {
		if _, err := target.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: key}); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("selected Vertex %q is still visible: %v", key, err)
		}
	}
	if reply, err := target.Public().GetEdge(ctx, &pb.GetEdgeRequest{Tail: anchor, Head: independent}); err != nil || reply.GetEdge().GetWeight() != 11 {
		t.Fatalf("independent retained Edge = %v/%v", reply, err)
	}
	if graph.EdgeCount() != len(edges) || graph.VertexCount() != 3 || len(graph.SnapshotVertices()) != 0 {
		t.Fatal("accepted Receipt effects drifted topology or left eligible descriptors")
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	if prior, found, err := rows.GetVertex(old.Snapshot, old.Generation, keyspace.DataPrefix+updated); err != nil || !found ||
		!bytes.Equal(prior.Value.GetBytes(), large.GetBytes()) {
		t.Fatalf("old pin lost the large connected Vertex: %t/%v", found, err)
	}
	for _, key := range []string{peerDeleted, localDeleted} {
		if _, found, err := rows.GetVertexHeader(ctx, old.Snapshot, old.Generation, keyspace.DataPrefix+key); err != nil || !found {
			t.Fatalf("old pin lost a deleted Vertex %q: %t/%v", key, found, err)
		}
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		for i, edge := range edges {
			key := graphstore.EdgeKey[string]{Tail: keyspace.DataPrefix + edge.Tail, Head: keyspace.DataPrefix + edge.Head}
			row, found, err := rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{ContribID: graphcache.ContribID{byte(i + 1)}})
			if err != nil || !found || row.Weight != edge.Weight {
				t.Fatalf("selected Source %v changed: %+v/%t/%v", key, row, found, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Keep a protected header under its original unpublished Add owner.
	// The clean Receipt planner must decline its incident endpoint even
	// when the Core owner has yet to trigger a Server publication fault.
	dirtyKey := graphcache.EdgeKey[string]{Tail: keyspace.DataPrefix + independent, Head: keyspace.DataPrefix + anchor}
	pending, err := graph.TryStoredEdgeAppend(ctx, []graphcache.EdgeItem[string]{{
		Tail: dirtyKey.Tail, Head: dirtyKey.Head, Weight: 13, NoEndpointCreation: true, ContribID: graphcache.ContribID{10},
	}}, rt.clock.Now(), &graphcache.WriteAdmission{RequireLiveEndpoints: true})
	if err != nil || pending == nil {
		t.Fatalf("protected Add stage = %v/%v", pending, err)
	}
	t.Cleanup(pending.Abort)
	refused := errors.New("retain protected Add's original WAL")
	if err := db.UpdateRows(ctx, func(gen uint64, snapshot *tarp.Snapshot, w graphstore.Writer) error {
		keys := graphcache.StorageKeys[string]{Edges: []graphcache.EdgeKey[string]{dirtyKey}, SkipImplicitVertices: true}
		if err := pending.StoreRows(ctx, rows, snapshot, w, gen, keys); err != nil {
			return err
		}
		return refused
	}); !errors.Is(err, refused) {
		t.Fatalf("protected Add refusal = %v", err)
	}
	if err := pending.RetainStoredEdgeAppend(true); err != nil {
		t.Fatal(err)
	}
	owner := pending.StoredEdgeAddOwner()
	if owner == nil || !owner.RequiresIsolatedStorage() {
		t.Fatal("test did not retain an exact protected header owner")
	}
	pending.Commit()
	seq, retained := target.LocalSeq(cfg.NodeID), rt.log.Len()
	if _, err := target.Public().DeleteVertex(ctx, &pb.DeleteVertexRequest{Key: independent, ReceiptContext: publicReceiptContext(t, rt, 0x64, 1)}); connect.CodeOf(err) != connect.CodeUnavailable ||
		!errors.Is(err, graphcache.ErrStoredVertexPutPreimage) || graph.StorageError() != nil || target.LocalSeq(cfg.NodeID) != seq || rt.log.Len() != retained {
		t.Fatalf("incident Receipt Delete did not defer before WAL: %v", err)
	}
}
