//go:build lantern_bench_heap && (linux || darwin)

package dataruntime

import (
	"context"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/benchheap"
	"github.com/anaregdesign/tarp"
)

func TestBenchHeapWholeHandlerReturn(t *testing.T) {
	o := &BenchHeapObserver{}
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	h := o.WrapPublic(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { defer func() { <-release }(); close(started) }))
	go func() { h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/data", nil)); close(done) }()
	<-started
	if benchheap.CounterIdle(o.public.snapshot()) {
		t.Fatal("handler cleanup was not counted")
	}
	close(release)
	<-done
	if !benchheap.CounterIdle(o.public.snapshot()) {
		t.Fatal("completed handler remained active")
	}
}
func TestBenchHeapNativeCutAndApply(t *testing.T) {
	s := NewExecutor(&fakeBackend{})
	o, err := NewBenchHeapObserver(s)
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	leave := benchHeapApply(s)
	n, err := o.Snapshot(context.Background())
	if err != nil || benchheap.NativeIdle(n) {
		t.Fatal("in-flight Apply was not observed", err)
	}
	leave()
	n, err = o.Snapshot(context.Background())
	if err != nil || !benchheap.NativeIdle(n) {
		t.Fatal("completed Apply was not drained", err)
	}
	s.snapshotReadCutMu.Lock()
	_, err = o.Snapshot(context.Background())
	s.snapshotReadCutMu.Unlock()
	if err != benchheap.ErrBusy {
		t.Fatal("snapshot cut failed to respect busy state")
	}
}

func TestBenchHeapNativeOriginsUseTheCapturedDurableCut(t *testing.T) {
	ctx := t.Context()
	rt, svc := openTarpTestRuntime(t, t.TempDir(), 16)
	o := &BenchHeapObserver{service: svc}
	if _, err := svc.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "prior"}}); err != nil {
		t.Fatal(err)
	}
	local := rt.NodeID()
	svc.origins.mu.Lock()
	svc.origins.m[local] = originRow{seq: 7, hlc: hlc.Timestamp{WallNs: 1, NodeID: local}}
	svc.origins.mu.Unlock()
	n, err := o.Snapshot(ctx)
	if err != nil || n.LogSequence != 1 || len(n.Origins) != 1 ||
		n.Origins[0].ID != hex.EncodeToString(local[:]) || n.Origins[0].Sequence != 1 {
		t.Fatalf("native sample did not use the certified Origin cut: %+v, %v", n, err)
	}
	n, durable, err := o.snapshotCut(ctx)
	if err != nil || len(n.Origins) != 0 {
		t.Fatalf("lock-held capture unexpectedly read Origin rows: %+v, %v", n.Origins, err)
	}
	if _, err := svc.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "after-capture"}}); err != nil {
		t.Fatal(err)
	}
	if err := durable.read(ctx, &n); !errors.Is(err, benchheap.ErrBusy) || len(n.Origins) != 0 {
		t.Fatalf("drifted read = %+v, %v", n.Origins, err)
	}
	if err := rt.tarp.db.Update(func(gen uint64, _ *tarp.Snapshot, batch *tarp.WriteBatch) error {
		batch.Put(tarpOriginKey(gen, local), encodeTarpOrigin(2, hlc.Timestamp{WallNs: 1, NodeID: local}))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if n, err := o.Snapshot(ctx); connect.CodeOf(err) != connect.CodeDataLoss || len(n.Origins) != 0 {
		t.Fatalf("unproved benchmark sample = %+v, %v", n.Origins, err)
	}
}

func TestBenchHeapNativeReceiptsUseTheSameDurableView(t *testing.T) {
	ctx := t.Context()
	config := baselineRuntimeTestConfig(filepath.Join(t.TempDir(), "graph.db"))
	rt, svc, _ := newActivatedReceiptServiceWithConfig(t, config)
	receipt := publicReceiptContext(t, rt, 0x71, 1)
	if _, err := svc.PutVertices(ctx, &pb.PutVerticesRequest{
		Vertices: []*pb.Vertex{{Key: "bench-receipt", Value: &pb.Vertex_Nil{Nil: true}}},
		IfAbsent: true, ReceiptContext: receipt,
	}); err != nil {
		t.Fatal(err)
	}
	o := &BenchHeapObserver{service: svc}
	n, err := o.Snapshot(ctx)
	want := rt.ReceiptStats()
	if err != nil || want.Entries != 1 || n.ReceiptEntries != want.Entries || n.ReceiptBytes != want.Bytes ||
		n.ReceiptHighWaterMS != want.HighWaterMillis || n.ReceiptOldestDeadlineMS != want.OldestDeadlineMillis ||
		n.LogSequence != 1 || len(n.Origins) != 1 || n.Origins[0].Sequence != 1 {
		t.Fatalf("native Receipt sample = %+v, %v, want %+v", n, err, want)
	}
}

func TestBenchHeapCounterConcurrentCutIsCoherent(t *testing.T) {
	var counter benchHeapCounter
	var workers sync.WaitGroup
	start := make(chan struct{})
	for range 8 {
		workers.Go(func() {
			<-start
			for range 1000 {
				leave := counter.enter()
				leave()
			}
		})
	}
	close(start)
	for range 10000 {
		cut := counter.snapshot()
		if cut.Active < 0 || cut.Begun != cut.Completed+uint64(cut.Active) {
			t.Fatalf("torn activity cut: %+v", cut)
		}
	}
	workers.Wait()
	if cut := counter.snapshot(); cut.Begun != 8000 || !benchheap.CounterIdle(cut) {
		t.Fatalf("incomplete handler activity: %+v", cut)
	}
}

func TestBenchHeapFaultedNamespacedOriginsUseTheAcknowledgedImage(t *testing.T) {
	rt, svc := openNamespacedStoredPrefixRuntime(t, t.TempDir())
	ctx := t.Context()
	if _, err := svc.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "prior"}}); err != nil {
		t.Fatal(err)
	}
	svc.replicationCutMu.Lock()
	svc.publicationFaultCount++
	svc.replicationCutMu.Unlock()
	if err := rt.GraphStore().Close(); err != nil {
		t.Fatal(err)
	}
	o := &BenchHeapObserver{service: svc}
	got, err := o.Snapshot(ctx)
	id := rt.NodeID()
	if err != nil || !got.Faulted || len(got.Origins) != 1 ||
		got.Origins[0].ID != hex.EncodeToString(id[:]) || got.Origins[0].Sequence != 1 {
		t.Fatalf("faulted native heap cut = %+v, %v", got, err)
	}
}
