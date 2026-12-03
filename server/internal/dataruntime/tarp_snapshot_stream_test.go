package dataruntime

import (
	"context"
	"encoding/hex"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

func TestTarpSnapshotStreamsPinnedGraphAndExactReceiptCut(t *testing.T) {
	for _, format := range []pb.SnapshotFormat{pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT} {
		t.Run(format.String(), func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "store")
			var r *ServingRuntime
			var s *Executor
			cfg := durableRuntimeTestConfig("")
			switch format {
			case pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT:
				cfg.BaselineCodec = &receiptBaselineTestCodec{}
				r, s = openTarpReceiptTestRuntime(t, dir, cfg, true)
			default:
				r, s = openTarpTestRuntime(t, dir, 8)
			}
			rep := r.Replication()
			request := &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: "a", Value: &pb.Vertex_String_{String_: "before"}}, {Key: "b", Value: &pb.Vertex_Int64{Int64: 7}}}}
			if r.receipt != nil {
				request.ReceiptContext = publicReceiptContext(t, r, 0x31, 2)
			}
			if _, err := s.PutVertices(t.Context(), request); err != nil {
				t.Fatal(err)
			}
			if _, err := s.PutEdges(t.Context(), &pb.PutEdgesRequest{Edges: []*pb.Edge{{Tail: "a", Head: "b", Weight: 2}}}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.AddEdges(t.Context(), &pb.AddEdgesRequest{Edges: []*pb.Edge{{Tail: "a", Head: "b", Weight: 3}}}); err != nil {
				t.Fatal(err)
			}
			rec := &replicationSnapshotRecorder{onSend: func(f *pb.SnapshotResponse) error {
				if f.GetHeader() != nil {
					_, e := s.PutVertex(t.Context(), &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "a", Value: &pb.Vertex_String_{String_: "after"}}})
					return e
				}
				return nil
			}}
			if err := rep.Snapshot(t.Context(), &pb.SnapshotRequest{RequiredFormat: format}, rec); err != nil {
				t.Fatal(err)
			}
			footer := rec.frames[len(rec.frames)-1].GetFooter()
			if footer.GetVertexCount() != 2 || footer.GetEdgeCount() != 1 || footer.GetEdgeCausalBarrierCount() != 1 {
				t.Fatalf("footer %v", footer)
			}
			var vertex *pb.Vertex
			for _, f := range rec.frames {
				if v := f.GetVertex().GetVertex(); v.GetKey() == "a" {
					vertex = v
				}
			}
			if vertex.GetString_() != "before" || rec.frames[0].GetHeader().GetCutoffLocalSeq() != 3 {
				t.Fatalf("mixed-cut snapshot %v", rec.frames)
			}
			if r.receipt != nil {
				metadata := rec.frames[0].GetHeader().GetReceiptMetadata()
				retired, _, err := retiredCatalogConfig(cfg.Receipt, int64(metadata.ClockHighWaterUnixMs))
				if err != nil {
					t.Fatal(err)
				}
				capture, err := DecodeReceiptSnapshotFrames(rec.frames, r.receipt.policy, retired)
				if err != nil || len(capture.Receipts.Receipts) != 2 {
					t.Fatalf("invalid receipt Snapshot: %v", err)
				}
			}

		})
	}
}

func TestTarpReceiptSnapshotEmitsInheritedVertexHLC(t *testing.T) {
	ctx := t.Context()
	cfg := durableRuntimeTestConfig("")
	cfg.BaselineCodec = &receiptBaselineTestCodec{}
	r, s := openTarpReceiptTestRuntime(t, filepath.Join(t.TempDir(), "store"), cfg, true)
	const key = "implicit"
	put, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
		Key: key, Value: &pb.Vertex_String_{String_: "expired"}, Expiration: timestamppb.New(time.Now().Add(-time.Hour)),
	}})
	if err != nil || put.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_EXPIRED {
		t.Fatalf("expired Put = %v, %v", put, err)
	}
	if _, err := s.AddEdge(ctx, &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: key, Head: "other", Weight: 1}}); err != nil {
		t.Fatal(err)
	}
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	var want hlc.Timestamp
	err = r.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		v, found, err := rows.GetVertex(snap, gen, key)
		if err != nil || !found || v.HLC != (hlc.Timestamp{}) {
			t.Fatalf("implicit durable Vertex = %v, %t, %v", v, found, err)
		}
		floor, found, err := rows.GetFloor(snap, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: key})
		if err != nil || !found {
			t.Fatalf("durable barrier = %v, %t, %v", floor, found, err)
		}
		want = floor.HLC
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := &replicationSnapshotRecorder{}
	if err := r.Replication().Snapshot(ctx, &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT}, rec); err != nil {
		t.Fatal(err)
	}
	var vertex, floor *pb.HLCTimestamp
	for _, frame := range rec.frames {
		if v := frame.GetVertex(); v.GetVertex().GetKey() == key {
			vertex = v.GetHlc()
		}
		if v := frame.GetVertexCausalBarrier(); v.GetKey() == key {
			floor = v.GetHlc()
		}
	}
	if vertex == nil || !proto.Equal(vertex, floor) || want != hlcFromProto(vertex) {
		t.Fatalf("sent Vertex %v + barrier %v, want %v", vertex, floor, want)
	}
	metadata := rec.frames[0].GetHeader().GetReceiptMetadata()
	retired, _, err := retiredCatalogConfig(cfg.Receipt, int64(metadata.ClockHighWaterUnixMs))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeOwnedReceiptSnapshotFrames(ctx, rec.frames, r.receipt.policy, retired); err != nil {
		t.Fatalf("native receiving peer rejected pinned sender: %v", err)
	}
	// An explicit Put would clear the barrier. A contradictory durable row
	// must fail the sender's preflight before the header is sent.
	err = r.GraphStore().UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		v, _, err := rows.GetVertex(snap, gen, key)
		if err != nil {
			return err
		}
		v.HLC = want
		v.HLC.Logical++
		return rows.PutVertex(w, gen, key, v)
	})
	if err != nil {
		t.Fatal(err)
	}
	rec = &replicationSnapshotRecorder{}
	err = r.Replication().Snapshot(ctx, &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT}, rec)
	if err == nil || !strings.Contains(err.Error(), "exceeds its causal barrier") || len(rec.frames) != 0 {
		t.Fatalf("invalid sender emitted %d frames, error %v", len(rec.frames), err)
	}
}

func TestNativeSnapshotOriginHeaderUsesThePinnedPublishedRows(t *testing.T) {
	runtime, executor := openTarpTestRuntime(t, t.TempDir(), 8)
	ctx := t.Context()
	if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "item"}}); err != nil {
		t.Fatal(err)
	}
	id := runtime.clock.NodeID()
	origin := hex.EncodeToString(id[:])

	// This diagnostic removes only the derived in-process mirror. Production
	// open and publication keep it intact for original-repair custody.
	runtime.origins.mu.Lock()
	delete(runtime.origins.m, id)
	runtime.origins.mu.Unlock()
	producer := runtime.Replication()
	request := &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}
	sender := &replicationSnapshotRecorder{}
	if err := producer.Snapshot(ctx, request, sender); err != nil {
		t.Fatal(err)
	}
	if len(sender.frames) < 2 || sender.frames[0].GetHeader().GetCutoffSeqPerOrigin()[origin] != 1 {
		t.Fatalf("Snapshot emitted the wrong durable origin: %v", sender.frames)
	}

	tiny := &replicationSnapshotRecorder{}
	if err := producer.Snapshot(ctx, &pb.SnapshotRequest{RequiredFormat: request.RequiredFormat, MaxFrameBytes: 16}, tiny); connect.CodeOf(err) != connect.CodeResourceExhausted || len(tiny.frames) != 0 {
		t.Fatalf("oversized origin header emitted %d frames, err=%v", len(tiny.frames), err)
	}

	relay := runtime.tarp
	if err := relay.db.UpdateRows(ctx, func(gen uint64, view *tarp.Snapshot, batch graphstore.Writer) error {
		cut, err := relay.readCut(view, gen)
		if err != nil {
			return err
		}
		cut.origins++
		batch.Put(tarpServiceKey(gen, tarpRelayManifest), cut.encode(relay.namespace))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	refused := &replicationSnapshotRecorder{}
	if err := producer.Snapshot(ctx, request, refused); connect.CodeOf(err) != connect.CodeDataLoss || len(refused.frames) != 0 {
		t.Fatalf("uncertified origin table emitted %d frames, err=%v", len(refused.frames), err)
	}
}

func TestTarpSnapshotBoundsNativeCutsBeforeSending(t *testing.T) {
	for _, format := range []pb.SnapshotFormat{pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT} {
		t.Run(format.String(), func(t *testing.T) {
			var runtime *ServingRuntime
			var executor *Executor
			if format == pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT {
				cfg := durableRuntimeTestConfig("")
				cfg.BaselineCodec = &receiptBaselineTestCodec{}
				runtime, executor = openTarpReceiptTestRuntime(t, t.TempDir(), cfg, true)
			} else {
				runtime, executor = openTarpTestRuntime(t, t.TempDir(), 8)
			}
			replication := runtime.Replication()
			request := &pb.SnapshotRequest{RequiredFormat: format}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			entered := make(chan struct{}, 2)
			finish := make(chan struct{})
			sendErr := errors.New("delivery failed")
			done := make(chan error, 2)
			for _, end := range []error{nil, sendErr} {
				go func() {
					sender := &replicationSnapshotRecorder{onSend: func(frame *pb.SnapshotResponse) error {
						if frame.GetHeader() == nil {
							return nil
						}
						entered <- struct{}{}
						select {
						case <-finish:
							return end
						case <-ctx.Done():
							return ctx.Err()
						}
					}}
					done <- replication.Snapshot(ctx, request, sender)
				}()
			}
			for range 2 {
				select {
				case <-entered:
				case <-ctx.Done():
					t.Fatal("Snapshot did not reach the first send")
				}
			}
			rejected := &replicationSnapshotRecorder{}
			if err := replication.Snapshot(ctx, request, rejected); connect.CodeOf(err) != connect.CodeResourceExhausted || len(rejected.frames) != 0 {
				t.Errorf("saturated Snapshot sent %d frames, err=%v", len(rejected.frames), err)
			}
			if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "new-vertex"}}); err != nil {
				t.Errorf("foreground write blocked by pinned Snapshot: %v", err)
			}
			close(finish)
			var failed int
			for range 2 {
				if err := <-done; errors.Is(err, sendErr) {
					failed++
				} else if err != nil {
					t.Errorf("Snapshot ended with %v", err)
				}
			}
			if failed != 1 || runtime.activeSnapshots.Load() != 0 {
				t.Fatalf("completion: failed=%d active=%d", failed, runtime.activeSnapshots.Load())
			}
			next := &replicationSnapshotRecorder{}
			if err := replication.Snapshot(ctx, request, next); err != nil || len(next.frames) == 0 || next.frames[len(next.frames)-1].GetFooter() == nil {
				t.Fatalf("next Snapshot: %d frames, err=%v", len(next.frames), err)
			}
		})
	}
}
