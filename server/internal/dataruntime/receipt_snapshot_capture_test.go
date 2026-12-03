package dataruntime

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"math"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/prototime"
	"github.com/anaregdesign/tarp"
)

func receiptCapturePolicy(epoch mutationreceipt.Epoch) mutationreceipt.Config {
	return mutationreceipt.Config{Epoch: epoch, Retention: time.Hour, MaxEntries: 32, MaxBytes: 1 << 20}
}

func receiptCaptureGraphEdge(capture ReceiptWholeStateCapture, tail, head string) bool {
	for _, frame := range capture.Graph {
		if edge := frame.GetEdge(); edge != nil && edge.GetTail() == tail && edge.GetHead() == head {
			return true
		}
	}
	return false
}

func receiptCaptureEdgeTombstone(capture ReceiptWholeStateCapture, tail, head string) bool {
	for _, frame := range capture.Graph {
		if edge := frame.GetEdgeTombstone(); edge != nil && edge.GetTail() == tail && edge.GetHead() == head {
			return true
		}
	}
	return false
}

func assertReceiptCaptureCut(t *testing.T, capture ReceiptWholeStateCapture, receiptCount int, localSeq uint64, edgeLive, tombstone bool) {
	t.Helper()
	if len(capture.Graph) < 2 || capture.Graph[0].GetHeader() == nil || capture.Graph[len(capture.Graph)-1].GetFooter() == nil {
		t.Fatalf("capture has no complete graph frame stream: %+v", capture.Graph)
	}
	header := capture.Graph[0].GetHeader()
	footer := capture.Graph[len(capture.Graph)-1].GetFooter()
	var counts [6]uint64
	for _, frame := range capture.Graph[1 : len(capture.Graph)-1] {
		switch frame.GetEntry().(type) {
		case *pb.SnapshotResponse_VertexCausalBarrier:
			counts[0]++
		case *pb.SnapshotResponse_EdgeCausalBarrier:
			counts[1]++
		case *pb.SnapshotResponse_VertexTombstone:
			counts[2]++
		case *pb.SnapshotResponse_EdgeTombstone:
			counts[3]++
		case *pb.SnapshotResponse_Vertex:
			counts[4]++
		case *pb.SnapshotResponse_Edge:
			counts[5]++
		default:
			t.Fatalf("unexpected capture frame: %+v", frame)
		}
	}
	wantCounts := [6]uint64{footer.GetVertexCausalBarrierCount(), footer.GetEdgeCausalBarrierCount(),
		footer.GetVertexTombstoneCount(), footer.GetEdgeTombstoneCount(), footer.GetVertexCount(), footer.GetEdgeCount()}
	if counts != wantCounts {
		t.Fatalf("capture footer counts = %v, body = %v", wantCounts, counts)
	}
	if header.GetFormat() != pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT || header.GetCutoffLocalSeq() != localSeq ||
		header.GetCutoffHlc() == nil || len(capture.Receipts.Receipts) != receiptCount ||
		receiptCaptureGraphEdge(capture, "tail", "head") != edgeLive ||
		receiptCaptureEdgeTombstone(capture, "tail", "head") != tombstone ||
		capture.Policy.ClockHighWater.UnixMilli() != capture.Receipts.ClockHighWaterMillis ||
		capture.Retired.ClockHighWaterMillis != capture.Receipts.ClockHighWaterMillis {
		t.Fatalf("inconsistent graph/receipt/local/high-water cut: header=%+v receipts=%+v policy=%+v", header, capture.Receipts, capture.Policy)
	}
	if localSeq == 0 {
		if len(capture.Origins) != 0 || len(header.GetCutoffSeqPerOrigin()) != 0 {
			t.Fatalf("old cut has origin frontier: %+v, %+v", capture.Origins, header)
		}
	} else if len(capture.Origins) != 1 || capture.Origins[0].LastSeq != 1 || len(header.GetCutoffSeqPerOrigin()) != 1 ||
		header.GetCutoffSeqPerOrigin()[hex.EncodeToString(capture.Origins[0].Origin[:])] != 1 {
		t.Fatalf("new cut lost origin frontier: %+v, %+v", capture.Origins, header)
	}
}

func TestReceiptWholeStateCaptureBlocksHeldWALAndCopiesReceipts(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	f := newReceiptEdgeDeleteFixture(t, receiptEdgeDeleteWALFunc(func(mutationlog.Entry) error {
		close(entered)
		<-release
		return nil
	}))
	f.cache.AddEdgeWithExpiration("tail", "head", 1, time.Now().Add(time.Hour))
	policy := receiptCapturePolicy(f.epoch)
	source, err := f.service.ReceiptWholeStateSource()
	if err != nil {
		t.Fatal(err)
	}
	before, err := source.Capture(context.Background(), policy)
	if err != nil {
		t.Fatal(err)
	}
	assertReceiptCaptureCut(t, before, 0, 0, true, false)
	call := receiptDeleteCall(t, f.epoch, graphcache.EdgeKey[string]{Tail: "tail", Head: "head"})
	commitDone := make(chan error, 1)
	go func() {
		_, err := f.coordinator.commitEdgeDelete(context.Background(), call)
		commitDone <- err
	}()
	waitReceiptTest(t, "WAL stage", entered)
	type result struct {
		capture ReceiptWholeStateCapture
		err     error
	}
	captureStarted := make(chan struct{})
	captureDone := make(chan result, 1)
	go func() {
		close(captureStarted)
		got, err := source.Capture(context.Background(), policy)
		captureDone <- result{got, err}
	}()
	<-captureStarted
	select {
	case early := <-captureDone:
		t.Fatalf("capture crossed staged WAL: %+v", early)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := waitReceiptTest(t, "commit", commitDone); err != nil {
		t.Fatal(err)
	}
	after := waitReceiptTest(t, "post-publication capture", captureDone)
	if after.err != nil {
		t.Fatal(after.err)
	}
	assertReceiptCaptureCut(t, after.capture, 1, 1, false, true)
	if after.capture.Receipts.Receipts[0].Result[0] != 1 {
		t.Fatalf("original Delete result lost: %+v", after.capture.Receipts.Receipts[0])
	}
	// The returned receipt result is owned by the capture, not the Store.
	after.capture.Receipts.Receipts[0].Result[0] = 0
	again, err := source.Capture(context.Background(), policy)
	if err != nil || again.Receipts.Receipts[0].Result[0] != 1 {
		t.Fatalf("capture result aliased Store: %+v, %v", again.Receipts, err)
	}
}

func TestReceiptWholeStateCapturePreservesVertexReceiptKindsAndOpaqueResults(t *testing.T) {
	policy := receiptCapturePolicy(mutationreceipt.Epoch{0x61})
	store, err := mutationreceipt.New(policy)
	if err != nil {
		t.Fatal(err)
	}
	issued := time.Now().Add(-time.Minute).Truncate(time.Millisecond)
	type receiptCase struct {
		kind   mutationreceipt.Kind
		result []byte
		seed   byte
	}
	cases := []receiptCase{
		{kind: mutationreceipt.PutVertex, result: []byte{1, 0, 0xff, 7}, seed: 0x11},
		{kind: mutationreceipt.DeleteVertex, result: []byte{0, 0xfe, 9}, seed: 0x12},
	}
	for _, tc := range cases {
		id, err := mutationreceipt.NewID(policy.Epoch, issued, [24]byte{tc.seed})
		if err != nil {
			t.Fatal(err)
		}
		intent := mutationreceipt.Intent{
			ID: id, Group: mutationreceipt.GroupID{tc.seed}, Count: 1,
			Kind: tc.kind, Digest: mutationreceipt.IntentDigest([]byte{tc.seed}),
		}
		tx, err := store.Begin(issued)
		if err != nil {
			t.Fatal(err)
		}
		classification, _, err := tx.Classify([]mutationreceipt.Intent{intent})
		if err != nil || classification != mutationreceipt.Fresh {
			tx.Abort()
			t.Fatalf("classify %v = %v, %v", tc.kind, classification, err)
		}
		if err := tx.Reserve([][]byte{tc.result}); err != nil {
			tx.Abort()
			t.Fatal(err)
		}
		if err := tx.Stage(); err != nil {
			tx.Abort()
			t.Fatal(err)
		}
		tx.Commit()
	}
	cache := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](time.Hour)
	log := mutationlog.New(mutationlog.Options{Capacity: 4})
	t.Cleanup(func() { _ = log.Close() })
	service := NewExecutor(cache).
		WithReplication(log, hlc.New(hlc.NodeID{0x62}, hlc.Options{}), nil).
		WithTombstoneTTL(time.Hour)
	if err := service.BindReceiptStore(store); err != nil {
		t.Fatal(err)
	}
	source, err := service.ReceiptWholeStateSource()
	if err != nil {
		t.Fatal(err)
	}
	capture, err := source.Capture(context.Background(), policy)
	if err != nil {
		t.Fatal(err)
	}
	if len(capture.Receipts.Receipts) != len(cases) {
		t.Fatalf("captured receipt rows = %d, want %d", len(capture.Receipts.Receipts), len(cases))
	}
	byKind := make(map[mutationreceipt.Kind][]byte, len(cases))
	for _, receipt := range capture.Receipts.Receipts {
		byKind[receipt.Kind] = receipt.Result
	}
	for _, tc := range cases {
		if got := byKind[tc.kind]; !bytes.Equal(got, tc.result) {
			t.Fatalf("captured %v result = %x, want %x", tc.kind, got, tc.result)
		}
	}
	restored, err := mutationreceipt.NewFromSnapshot(capture.Policy, capture.Receipts)
	if err != nil {
		t.Fatal(err)
	}
	roundTrip, err := restored.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	for _, receipt := range roundTrip.Receipts {
		if want := byKind[receipt.Kind]; !bytes.Equal(receipt.Result, want) {
			t.Fatalf("restored %v result = %x, want %x", receipt.Kind, receipt.Result, want)
		}
	}
	capture.Receipts.Receipts[0].Result[0] ^= 0xff
	again, err := source.Capture(context.Background(), policy)
	if err != nil {
		t.Fatal(err)
	}
	for _, receipt := range again.Receipts.Receipts {
		for _, tc := range cases {
			if receipt.Kind == tc.kind && !bytes.Equal(receipt.Result, tc.result) {
				t.Fatalf("captured %v result aliases previous Snapshot: %x", tc.kind, receipt.Result)
			}
		}
	}
}

func TestReceiptWholeStateCaptureReconcilesStoreClockIntoGraphCutoff(t *testing.T) {
	const cutoffMillis int64 = 1_000
	policy := mutationreceipt.Config{
		Epoch:          mutationreceipt.Epoch{0x51},
		Retention:      time.Hour,
		MaxEntries:     32,
		MaxBytes:       1 << 20,
		ClockHighWater: time.UnixMilli(cutoffMillis + 1),
	}
	store, err := mutationreceipt.New(policy)
	if err != nil {
		t.Fatal(err)
	}
	cache := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](time.Hour)
	log := mutationlog.New(mutationlog.Options{Capacity: 32, SubscriberBuffer: 32})
	t.Cleanup(func() { _ = log.Close() })
	clock := hlc.New(hlc.NodeID{0x52}, hlc.Options{
		Now: func() int64 { return cutoffMillis * int64(time.Millisecond) },
	})
	svc := NewExecutor(cache).
		WithReplication(log, clock, nil).
		WithTombstoneTTL(time.Hour)
	if err := svc.BindReceiptStore(store); err != nil {
		t.Fatal(err)
	}
	source, err := svc.ReceiptWholeStateSource()
	if err != nil {
		t.Fatal(err)
	}
	capture, err := source.Capture(context.Background(), policy)
	if err != nil {
		t.Fatal(err)
	}
	cutoff := capture.Graph[0].GetHeader().GetCutoffHlc()
	if cutoff.GetWallNs()/int64(time.Millisecond) < capture.Receipts.ClockHighWaterMillis ||
		cutoff.GetLogical() == 0 {
		t.Fatalf("reconciled cutoff = %+v, high-water=%d", cutoff, capture.Receipts.ClockHighWaterMillis)
	}
}

func TestReceiptWholeStateCaptureIncludesRetiredCatalogAtActiveHighWater(t *testing.T) {
	f := newReceiptEdgeDeleteFixture(t, nil)
	policy := receiptCapturePolicy(f.epoch)
	source, err := f.service.ReceiptWholeStateSource()
	if err != nil {
		t.Fatal(err)
	}
	highWater := time.Now().UTC()
	tx, err := f.coordinator.store.Begin(highWater)
	if err != nil {
		t.Fatal(err)
	}
	tx.Abort()
	active, err := f.coordinator.store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	state := mutationreceipt.RetiredCatalogSnapshot{
		Version:              1,
		ClockHighWaterMillis: active.ClockHighWaterMillis,
		Epochs: []mutationreceipt.RetiredEpochSnapshot{
			receiptSnapshotTestRetiredMember(
				t,
				mutationreceipt.Epoch{0x21},
				active.ClockHighWater(),
				0x22,
			),
		},
	}
	if _, err := source.Capture(t.Context(), policy); err != nil {
		t.Fatal(err)
	}
	slot, err := newRetiredReceiptCatalogSlot(policy, active.ClockHighWaterMillis, state)
	if err != nil {
		t.Fatal(err)
	}
	f.service.ledger.retired = slot
	capture, err := source.Capture(t.Context(), policy)
	if err != nil {
		t.Fatal(err)
	}
	if capture.Receipts.ClockHighWaterMillis != capture.Retired.ClockHighWaterMillis ||
		!reflect.DeepEqual(capture.Retired, state) {
		t.Fatalf("active/retired capture = %+v / %+v", capture.Receipts, capture.Retired)
	}
	frames, err := PrepareReceiptSnapshotFrames(capture, policy)
	if err != nil {
		t.Fatal(err)
	}
	if got := frames[len(frames)-1].GetFooter(); got.GetRetiredEpochCount() != 1 ||
		got.GetRetiredReceiptCount() != 1 {
		t.Fatalf("retired capture footer = %+v", got)
	}
	capture.Retired.Epochs[0].State.Receipts[0].Result[0] ^= 1
	again, err := source.Capture(t.Context(), policy)
	if err != nil {
		t.Fatal(err)
	}
	if reflect.DeepEqual(again.Retired, capture.Retired) {
		t.Fatal("retired capture aliases the runtime catalog")
	}
}

func TestReceiptWholeStateCaptureRejectsRetiredClockAheadOfActiveStore(t *testing.T) {
	f := newReceiptEdgeDeleteFixture(t, nil)
	policy := receiptCapturePolicy(f.epoch)
	active, err := f.coordinator.store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	retired, err := newEmptyRetiredReceiptCatalogSlot(
		policy,
		active.ClockHighWaterMillis+1,
	)
	if err != nil {
		t.Fatal(err)
	}
	f.coordinator.retired = retired
	source, err := f.service.ReceiptWholeStateSource()
	if err != nil {
		t.Fatal(err)
	}
	if capture, err := source.Capture(t.Context(), policy); err == nil ||
		!reflect.DeepEqual(capture, ReceiptWholeStateCapture{}) {
		t.Fatalf("retired clock rollback returned (%+v, %v)", capture, err)
	}
}

func TestReceiptWholeStateCaptureRejectsUnrepresentableClockHighWater(t *testing.T) {
	policy := mutationreceipt.Config{
		Epoch:          mutationreceipt.Epoch{0x53},
		Retention:      time.Hour,
		MaxEntries:     32,
		MaxBytes:       1 << 20,
		ClockHighWater: time.UnixMilli(math.MaxInt64),
	}
	store, err := mutationreceipt.New(policy)
	if err != nil {
		t.Fatal(err)
	}
	cache := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](time.Hour)
	log := mutationlog.New(mutationlog.Options{Capacity: 32, SubscriberBuffer: 32})
	t.Cleanup(func() { _ = log.Close() })
	clock := hlc.New(hlc.NodeID{0x54}, hlc.Options{})
	svc := NewExecutor(cache).
		WithReplication(log, clock, nil).
		WithTombstoneTTL(time.Hour)
	if err := svc.BindReceiptStore(store); err != nil {
		t.Fatal(err)
	}
	source, err := svc.ReceiptWholeStateSource()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := source.Capture(context.Background(), policy); err == nil {
		t.Fatal("unrepresentable Store high-water produced a Snapshot cut")
	}
}

func TestReceiptWholeStateCaptureDefiniteAbortKeepsGraphAndCutoff(t *testing.T) {
	f := newReceiptEdgeDeleteFixture(t, receiptEdgeDeleteWALFunc(func(mutationlog.Entry) error {
		return &mutationlog.DefiniteWALAbort{Cause: errors.New("injected abort")}
	}))
	f.cache.AddEdgeWithExpiration("tail", "head", 1, time.Now().Add(time.Hour))
	policy := receiptCapturePolicy(f.epoch)
	before, err := receiptCaptureSource(t, f).Capture(context.Background(), policy)
	if err != nil {
		t.Fatal(err)
	}
	call := receiptDeleteCall(t, f.epoch, graphcache.EdgeKey[string]{Tail: "tail", Head: "head"})
	if _, err := f.coordinator.commitEdgeDelete(context.Background(), call); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("definite WAL abort = %v", err)
	}
	after, err := receiptCaptureSource(t, f).Capture(context.Background(), policy)
	if err != nil {
		t.Fatal(err)
	}
	assertReceiptCaptureCut(t, before, 0, 0, true, false)
	assertReceiptCaptureCut(t, after, 0, 0, true, false)
	if f.log.Len() != 0 {
		t.Fatalf("definite abort appended log entry: %d", f.log.Len())
	}
	if after.Receipts.ClockHighWaterMillis < before.Receipts.ClockHighWaterMillis {
		t.Fatalf("aborted attempt rolled back monotonic high-water: %d < %d", after.Receipts.ClockHighWaterMillis, before.Receipts.ClockHighWaterMillis)
	}
}

func TestReceiptWholeStateCaptureCopiesUncommittedClockAdvance(t *testing.T) {
	f := newReceiptEdgeDeleteFixture(t, nil)
	now := time.Now().Add(10 * time.Minute)
	tx, err := f.coordinator.store.Begin(now)
	if err != nil {
		t.Fatal(err)
	}
	tx.Abort()
	call := receiptDeleteCall(t, f.epoch, graphcache.EdgeKey[string]{Tail: "tail", Head: "head"})
	lookupAt := now.Add(10 * time.Minute)
	if status, _, err := f.coordinator.Lookup(call.Items[0].ID, lookupAt); err != nil || status != mutationreceipt.NotYetObserved {
		t.Fatalf("uncommitted receipt Lookup = %v, %v", status, err)
	}
	capture, err := receiptCaptureSource(t, f).Capture(context.Background(), receiptCapturePolicy(f.epoch))
	if err != nil {
		t.Fatal(err)
	}
	if capture.Receipts.ClockHighWaterMillis < lookupAt.UnixMilli() ||
		capture.Policy.ClockHighWater.UnixMilli() != capture.Receipts.ClockHighWaterMillis ||
		capture.Graph[0].GetHeader().GetCutoffHlc().GetWallNs()/int64(time.Millisecond) <
			capture.Receipts.ClockHighWaterMillis {
		t.Fatalf("uncommitted high-water missing from coherent capture: %+v", capture)
	}
}

func TestReceiptWholeStateSourceReadsOneSelectedTarpLedger(t *testing.T) {
	config := baselineRuntimeTestConfig(filepath.Join(t.TempDir(), "graph.db"))
	image := newReceiptBaselineTestImage(t, config)
	highWater := image.capture.Receipts.ClockHighWaterMillis
	retired, _ := mustRetiredCatalogSnapshot(t, config.Receipt, highWater, 0x6a)
	setReceiptBaselineTestRetired(&image, retired)
	config.BaselineCodec = image.codec
	runtime, primary, replication := newActivatedReceiptServiceWithConfig(t, config)
	if err := primary.InstallReceiptBaseline(t.Context(), image.capture); err != nil {
		t.Fatal(err)
	}
	source, policy, err := runtime.ReceiptWholeStateBackupSource(primary, replication)
	if err != nil {
		t.Fatal(err)
	}
	capture, err := source.Capture(t.Context(), policy)
	if err != nil || !reflect.DeepEqual(capture.Receipts, image.capture.Receipts) ||
		!reflect.DeepEqual(capture.Retired, retired) {
		t.Fatalf("captured Tarp ledger = %+v / %+v, %v", capture.Receipts, capture.Retired, err)
	}
	if resident, serving := runtime.receipt.store.Stats(), runtime.ReceiptStats(); resident.Entries != 0 ||
		serving.Entries != 1 || serving.Bytes != capture.Receipts.Receipts[0].LogicalBytes() ||
		serving.OldestDeadlineMillis != capture.Receipts.Receipts[0].DeadlineMillis {
		t.Fatalf("receipt usage = resident %+v, serving %+v", resident, serving)
	}
	capture.Receipts.Receipts[0].Result[0] ^= 1
	capture.Retired.Epochs[0].State.Receipts[0].Result[0] ^= 1
	after, err := source.Capture(t.Context(), policy)
	if err != nil || !reflect.DeepEqual(after.Receipts, image.capture.Receipts) || !reflect.DeepEqual(after.Retired, retired) {
		t.Fatalf("detached capture changed selected durable evidence: %+v, %v", after, err)
	}

	recorder := &replicationSnapshotRecorder{}
	err = replication.Snapshot(t.Context(), &pb.SnapshotRequest{
		RequiredFormat: pb.SnapshotFormat(99),
	}, recorder)
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("unknown durable receipt format = %v, want InvalidArgument", err)
	}
	if len(recorder.frames) != 0 {
		t.Fatalf("unknown durable receipt format sent %d partial frames", len(recorder.frames))
	}
}

func TestReceiptWholeStateCaptureProjectsCertifiedEdgeFloors(t *testing.T) {
	ctx := t.Context()
	cfg := durableRuntimeTestConfig("")
	cfg.BaselineCodec = &receiptBaselineTestCodec{}
	runtime, executor := openTarpReceiptTestRuntime(t, filepath.Join(t.TempDir(), "store"), cfg, true)
	source, policy, err := runtime.ReceiptWholeStateBackupSource(executor, runtime.Replication())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := executor.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
		{Key: "a", Value: &pb.Vertex_String_{String_: "tail"}},
		{Key: "b", Value: &pb.Vertex_String_{String_: "head"}},
		{Key: "c", Value: &pb.Vertex_String_{String_: "head"}},
		{Key: "d", Value: &pb.Vertex_String_{String_: "head"}},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := executor.PutEdges(ctx, &pb.PutEdgesRequest{Edges: []*pb.Edge{
		{Tail: "a", Head: "b", Weight: 2},
		{Tail: "a", Head: "c", Weight: 3},
		{Tail: "a", Head: "d", Weight: 4},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := executor.AddEdge(ctx, &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: "a", Head: "c", Weight: 1}}); err != nil {
		t.Fatal(err)
	}
	if _, err := executor.DeleteEdge(ctx, &pb.DeleteEdgeRequest{Tail: "a", Head: "d"}); err != nil {
		t.Fatal(err)
	}

	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	db := runtime.GraphStore()
	var resets [2]graphstore.Source
	var bornExpired, deleted graphstore.Floor
	deadline := time.Now().Add(-time.Hour)
	expired, err := executor.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{
		Tail: "a", Head: "born-expired", Weight: 5, Expiration: timestamppb.New(deadline),
	}})
	if err != nil || expired.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_EXPIRED {
		t.Fatalf("born-expired Edge Put = %v, %v", expired, err)
	}
	expiredKey := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: "a", Head: "born-expired"}
	deletedKey := graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: "a", Head: "d"}
	// Reproduce the physical cut after both reset Sources have elapsed
	// and before TTL GC, without waiting for a wall-clock deadline.
	err = db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, writer graphstore.Writer) error {
		for i, head := range [...]string{"b", "c"} {
			key := graphstore.EdgeKey[string]{Tail: "a", Head: head}
			before, found, err := rows.GetSource(snap, gen, key, graphstore.SourceID{})
			if err != nil || !found {
				t.Fatalf("reset %q = %+v, %t, %v", head, before, found, err)
			}
			after := before
			after.Expiration = deadline
			resets[i] = after
			if err := rows.ReplaceSource(writer, gen, key, graphstore.SourceID{}, &before, &after); err != nil {
				return err
			}
		}
		var found bool
		var err error
		bornExpired, found, err = rows.GetFloor(snap, gen, expiredKey)
		if err != nil || !found {
			t.Fatalf("born-expired Put floor = %+v, %t, %v", bornExpired, found, err)
		}
		deleted, found, err = rows.GetFloor(snap, gen, deletedKey)
		if err != nil || !found {
			t.Fatalf("Delete floor = %+v, %t, %v", deleted, found, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	capture, err := source.Capture(ctx, policy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareReceiptSnapshotFrames(capture, policy); err != nil {
		t.Fatalf("detached archive rejects its captured Graph: %v", err)
	}
	if len(capture.Origins) != 1 || capture.Origins[0].LastSeq != 5 {
		t.Fatalf("capture origin = %+v, want five mutations", capture.Origins)
	}
	barriers := make(map[string]*pb.HLCTimestamp, len(resets)+1)
	var surviving *pb.SnapshotEdge
	var tombstone *pb.SnapshotEdgeTombstone
	for _, frame := range capture.Graph {
		if floor := frame.GetEdgeCausalBarrier(); floor.GetTail() == "a" {
			barriers[floor.GetHead()] = floor.GetHlc()
		}
		if edge := frame.GetEdge(); edge.GetTail() == "a" {
			if surviving != nil {
				t.Fatalf("unexpected second Edge frame: %v", edge)
			}
			surviving = edge
		}
		if floor := frame.GetEdgeTombstone(); floor.GetTail() == "a" {
			tombstone = floor
		}
	}
	if len(barriers) != 3 || !proto.Equal(barriers["b"], prototime.EncodeHLC(resets[0].HLC)) ||
		!proto.Equal(barriers["c"], prototime.EncodeHLC(resets[1].HLC)) ||
		!proto.Equal(barriers["born-expired"], prototime.EncodeHLC(bornExpired.HLC)) {
		t.Fatalf("captured Put barriers = %v, want all three original clocks", barriers)
	}
	if surviving.GetHead() != "c" || surviving.GetSourcePart() != 0 ||
		len(surviving.GetContributions()) != 1 || surviving.GetContributions()[0].GetWeight() != 1 ||
		len(surviving.GetContributions()[0].GetContribId()) == 0 {
		t.Fatalf("surviving Edge = %v, want one unpartitioned Add-only Edge", surviving)
	}
	if tombstone.GetHead() != "d" || !proto.Equal(tombstone.GetHlc(), prototime.EncodeHLC(deleted.HLC)) ||
		!tombstone.GetExpiration().AsTime().Equal(deleted.Expiration) {
		t.Fatalf("retained Delete floor = %v, want %+v", tombstone, deleted)
	}
	if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		for i, head := range [...]string{"b", "c"} {
			got, found, err := rows.GetSource(snap, gen, graphstore.EdgeKey[string]{Tail: "a", Head: head}, graphstore.SourceID{})
			if err != nil || !found || !got.Equal(resets[i]) {
				t.Fatalf("capture changed physical reset %q = %+v, %t, %v", head, got, found, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	cancelled, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	partial, err := source.captureWithTail(cancelled, policy, func(_ uint64, _ map[string]uint64, _ <-chan struct{}) error {
		if pins := db.StorageObservation().GraphReadViews; pins != 1 {
			t.Fatalf("reserved cut owns %d Graph read pins, want one", pins)
		}
		cancel()
		return nil
	})
	if connect.CodeOf(err) != connect.CodeCanceled || !reflect.DeepEqual(partial, ReceiptWholeStateCapture{}) {
		t.Fatalf("cancelled capture = %+v, %v", partial, err)
	}
	if pins := db.StorageObservation().GraphReadViews; pins != 0 {
		t.Fatalf("cancelled capture retained %d Graph read pins", pins)
	}

	deleted.Expiration = deleted.Expiration.Add(time.Second)
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
		return rows.PutFloor(writer, gen, deletedKey, deleted)
	}); err != nil {
		t.Fatal(err)
	}
	refused, err := source.Capture(ctx, policy)
	if !errors.Is(err, graphstore.ErrInvalidRow) || !reflect.DeepEqual(refused, ReceiptWholeStateCapture{}) {
		t.Fatalf("capture of unacknowledged D4 = %+v, %v", refused, err)
	}
	if pins := db.StorageObservation().GraphReadViews; pins != 0 {
		t.Fatalf("refused capture retained %d Graph read pins", pins)
	}
}

func TestReceiptWholeStateCaptureFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		wal    mutationlog.WAL
		mutate func(*receiptEdgeDeleteFixture, *mutationreceipt.Config)
		want   error
	}{
		{"policy epoch", nil, func(_ *receiptEdgeDeleteFixture, policy *mutationreceipt.Config) {
			policy.Epoch = mutationreceipt.Epoch{0x43}
		}, mutationreceipt.ErrInvalidSnapshot},
		{"policy retention", nil, func(_ *receiptEdgeDeleteFixture, policy *mutationreceipt.Config) { policy.Retention = 2 * time.Hour }, mutationreceipt.ErrInvalidSnapshot},
		{"policy high-water", nil, func(_ *receiptEdgeDeleteFixture, policy *mutationreceipt.Config) {
			policy.ClockHighWater = time.Now().Add(time.Hour)
		}, mutationreceipt.ErrInvalidSnapshot},
		{"indeterminate WAL", receiptEdgeDeleteWALFunc(func(mutationlog.Entry) error { return errors.New("uncertain write") }), func(f *receiptEdgeDeleteFixture, _ *mutationreceipt.Config) {
			call := receiptDeleteCall(t, f.epoch, graphcache.EdgeKey[string]{Tail: "tail", Head: "head"})
			_, _ = f.coordinator.commitEdgeDelete(context.Background(), call)
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := receiptCapturePolicy(mutationreceipt.Epoch{0x42})
			f := newReceiptEdgeDeleteFixture(t, tc.wal)
			if tc.mutate != nil {
				tc.mutate(&f, &policy)
			}
			capture, err := receiptCaptureSource(t, f).Capture(context.Background(), policy)
			if err == nil || !reflect.DeepEqual(capture, ReceiptWholeStateCapture{}) {
				t.Fatalf("invalid capture returned partial state: %+v, %v", capture, err)
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("invalid capture error = %v, want %v", err, tc.want)
			}
			if tc.want == nil && connect.CodeOf(err) != connect.CodeFailedPrecondition {
				t.Fatalf("poisoned capture = %v, want FailedPrecondition", err)
			}
		})
	}
}

func TestReceiptWholeStateCaptureRequiresNativeTarpForSparseGraph(t *testing.T) {
	ctx := t.Context()
	cfg := durableRuntimeTestConfig("")
	cfg.ConfigureGraph = func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
		graphcache.EnableStorageKeyPrefixIndex(graph)
		return nil
	}
	runtime, executor := openTarpReceiptTestRuntimeWithStoragePolicy(t, filepath.Join(t.TempDir(), "store"), cfg, true, true)
	vertex := &pb.Vertex{Key: "isolated", Value: &pb.Vertex_String_{String_: "kept"}, Expiration: timestamppb.New(time.Now().UTC().Add(time.Hour))}
	if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: vertex}); err != nil {
		t.Fatal(err)
	}
	if graph := runtime.graph.SnapshotReplication().Graph; len(graph.Vertices) != 0 || runtime.graph.VertexCount() != 1 {
		t.Fatalf("fixture did not omit the finite isolated Vertex: %+v", graph.Vertices)
	}
	source, err := executor.ReceiptWholeStateSource()
	if err != nil {
		t.Fatal(err)
	}
	capture, err := source.Capture(ctx, runtime.receipt.policy)
	if err == nil || !reflect.DeepEqual(capture, ReceiptWholeStateCapture{}) {
		t.Fatalf("materialized capture returned a partial graph: %+v, %v", capture, err)
	}

	stream := &receiptSnapshotFrameCollector{}
	format := pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT
	if err := runtime.Replication().Snapshot(ctx, &pb.SnapshotRequest{RequiredFormat: format}, stream); err != nil {
		t.Fatal(err)
	}
	var got *pb.Vertex
	for _, frame := range stream.frames {
		if frame.GetVertex() != nil {
			got = frame.GetVertex().GetVertex()
		}
	}
	if !proto.Equal(got, vertex) || stream.frames[len(stream.frames)-1].GetFooter().GetVertexCount() != 1 {
		t.Fatalf("native Tarp Snapshot lost the isolated Vertex: %v", got)
	}
}

func TestReceiptWholeStateCaptureRejectsSnapshotInstall(t *testing.T) {
	f := newReceiptEdgeDeleteFixture(t, nil)
	finish, err := f.service.BeginSnapshotInstall()
	if err != nil {
		t.Fatal(err)
	}
	defer finish(false)
	capture, err := receiptCaptureSource(t, f).Capture(context.Background(), receiptCapturePolicy(f.epoch))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !reflect.DeepEqual(capture, ReceiptWholeStateCapture{}) {
		t.Fatalf("incomplete install capture = %+v, %v", capture, err)
	}
}

func TestReceiptWholeStateCaptureFrameValuesAreDetached(t *testing.T) {
	f := newReceiptEdgeDeleteFixture(t, nil)
	value := &pb.Vertex{Key: "value", Value: &pb.Vertex_String_{String_: "original"}}
	if err := f.cache.PutVertex("value", value); err != nil {
		t.Fatal(err)
	}
	capture, err := receiptCaptureSource(t, f).Capture(context.Background(), receiptCapturePolicy(f.epoch))
	if err != nil {
		t.Fatal(err)
	}
	var copied *pb.Vertex
	for _, frame := range capture.Graph {
		if vertex := frame.GetVertex().GetVertex(); vertex != nil && vertex.GetKey() == "value" {
			copied = vertex
		}
	}
	if copied == nil || !proto.Equal(copied, value) {
		t.Fatalf("missing captured Vertex: %+v", copied)
	}
	value.Value = &pb.Vertex_String_{String_: "changed"}
	if copied.GetString_() != "original" {
		t.Fatalf("captured Vertex changed with cache alias: %+v", copied)
	}
}

// receiptCaptureSource binds the same service-owned graph/Store/catalog cut as
// production Snapshot and backup, independently of an Edge Delete adapter.
func receiptCaptureSource(t *testing.T, f receiptEdgeDeleteFixture) *ReceiptWholeStateSource {
	t.Helper()
	source, err := f.service.ReceiptWholeStateSource()
	if err != nil {
		t.Fatal(err)
	}
	return source
}

func TestReceiptWholeStateCaptureWithTailReservesInsideExactCut(t *testing.T) {
	f := newReceiptEdgeDeleteFixture(t, nil)
	source := receiptCaptureSource(t, f)
	call := receiptDeleteCall(t, f.epoch, graphcache.EdgeKey[string]{Tail: "tail", Head: "head"})
	if _, err := f.coordinator.commitEdgeDelete(t.Context(), call); err != nil {
		t.Fatal(err)
	}
	nodeID := f.service.clock.NodeID()
	origin := hex.EncodeToString(nodeID[:])
	var subscription *mutationlog.Subscription
	defer func() {
		if subscription != nil {
			_ = subscription.Close()
		}
	}()
	called := false
	capture, err := source.captureWithTail(t.Context(), receiptCapturePolicy(f.epoch), func(local uint64, origins map[string]uint64, fault <-chan struct{}) error {
		called = true
		if local != 1 || origins[origin] != 1 || len(origins) != 1 || fault != f.service.publicationFaultCh {
			t.Fatalf("tail cut = %d, %v, %v", local, origins, fault)
		}
		if f.service.replicationCutMu.TryRLock() {
			f.service.replicationCutMu.RUnlock()
			t.Fatal("tail opened outside exclusive publication cut")
		}
		select {
		case <-fault:
			t.Fatal("tail reserved a faulted generation")
		default:
		}
		var err error
		subscription, err = f.log.SubscribeStream(local+1, nil)
		// Callback ownership must not let a reservation mutate Snapshot metadata.
		origins[origin] = 99
		return err
	})
	if err != nil || !called || subscription == nil {
		t.Fatalf("capture with tail = %+v, %v; callback=%v", capture, err, called)
	}
	if header := capture.Graph[0].GetHeader(); header.GetCutoffLocalSeq() != 1 || header.GetCutoffSeqPerOrigin()[origin] != 1 {
		t.Fatalf("callback changed captured metadata: %+v", header)
	}
	call.Group = mutationreceipt.GroupID{0x5a}
	call.Items[0].ID, err = mutationreceipt.NewID(f.epoch, time.Now().Add(-time.Second), [24]byte{0xfa})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.coordinator.commitEdgeDelete(t.Context(), call); err != nil {
		t.Fatal(err)
	}
	select {
	case entry := <-subscription.Entries():
		if entry.Seq != 2 {
			t.Fatalf("reserved tail started at local seq %d, want 2", entry.Seq)
		}
		frame, err := subscribeMutationFrame(entry.Op)
		if err != nil || frame.GetMutation().GetSeq() != 2 || frame.GetMutation().GetOp().GetReplicatedReceiptEdgeDelete() == nil {
			t.Fatalf("tail lost exact receipt envelope: %+v, %v", frame, err)
		}
	case <-time.After(time.Second):
		t.Fatal("capture tail missed the next receipt publication")
	}
}

func TestReceiptWholeStateCaptureWithTailFailsClosed(t *testing.T) {
	f := newReceiptEdgeDeleteFixture(t, nil)
	source := receiptCaptureSource(t, f)
	policy := receiptCapturePolicy(f.epoch)
	want := errors.New("tail reservation unavailable")
	called := false
	capture, err := source.captureWithTail(t.Context(), policy, func(uint64, map[string]uint64, <-chan struct{}) error {
		called = true
		return want
	})
	if !called || !errors.Is(err, want) || !reflect.DeepEqual(capture, ReceiptWholeStateCapture{}) {
		t.Fatalf("failed tail returned image: %+v, %v; callback=%v", capture, err, called)
	}
	policy.Epoch = mutationreceipt.Epoch{0x43}
	called = false
	capture, err = source.captureWithTail(t.Context(), policy, func(uint64, map[string]uint64, <-chan struct{}) error {
		called = true
		return nil
	})
	if called || !errors.Is(err, mutationreceipt.ErrInvalidSnapshot) || !reflect.DeepEqual(capture, ReceiptWholeStateCapture{}) {
		t.Fatalf("invalid epoch reserved tail: %+v, %v; callback=%v", capture, err, called)
	}
	finish, err := f.service.BeginSnapshotInstall()
	if err != nil {
		t.Fatal(err)
	}
	defer finish(false)
	called = false
	capture, err = source.captureWithTail(t.Context(), receiptCapturePolicy(f.epoch), func(uint64, map[string]uint64, <-chan struct{}) error {
		called = true
		return nil
	})
	if called || connect.CodeOf(err) != connect.CodeFailedPrecondition || !reflect.DeepEqual(capture, ReceiptWholeStateCapture{}) {
		t.Fatalf("faulted generation reserved tail: %+v, %v; callback=%v", capture, err, called)
	}
}
