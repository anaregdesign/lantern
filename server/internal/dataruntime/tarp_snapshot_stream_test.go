package dataruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/receiptdeadline"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/snapshotorigin"
	"github.com/anaregdesign/lantern/server/internal/snapshotretirement"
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

func TestTarpReceiptSnapshotChecksCutBeforeFrameRefusal(t *testing.T) {
	for _, name := range []string{"valid cut", "invalid Graph", "invalid Receipt witness"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			cfg := durableRuntimeTestConfig(filepath.Join(t.TempDir(), "store"))
			cfg.NamespaceFormat = "namespaced-v1"
			runtime, executor, replica := newActivatedReceiptServiceWithConfig(t, cfg)
			key := "receipt/" + strings.Repeat("k", 800)
			if _, err := executor.Public().PutVertex(ctx, &pb.PutVertexRequest{
				Vertex: &pb.Vertex{Key: key}, ReceiptContext: publicReceiptContext(t, runtime, 0x57, 1),
			}); err != nil {
				t.Fatal(err)
			}
			req := &pb.SnapshotRequest{
				RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT, NamespaceFormat: cfg.NamespaceFormat,
				ReceiptOriginSection: true,
			}
			reference := &replicationSnapshotRecorder{}
			if err := replica.Snapshot(ctx, req, reference); err != nil {
				t.Fatal(err)
			}
			var receiptBytes, otherBytes int
			for _, frame := range reference.frames {
				if frame.GetReceipt() != nil {
					receiptBytes = proto.Size(frame)
				} else {
					otherBytes = max(otherBytes, proto.Size(frame))
				}
			}
			if receiptBytes <= otherBytes {
				t.Fatalf("fixture: Receipt frame=%d, other=%d", receiptBytes, otherBytes)
			}
			req.MaxFrameBytes = uint32(receiptBytes - 1)

			db := runtime.GraphStore()
			switch name {
			case "invalid Graph":
				rows, err := diskRows()
				if err != nil {
					t.Fatal(err)
				}
				physicalKey := "data:" + key
				if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
					v, found, err := rows.GetVertex(snap, gen, physicalKey)
					if err != nil {
						return err
					}
					if !found || v.HLC.NodeID != cfg.NodeID {
						return errors.New("missing Vertex from the committed Origin")
					}
					v.HLC.Logical++ // Later than the sole committed event from this Origin.
					return rows.PutVertex(w, gen, physicalKey, v)
				}); err != nil {
					t.Fatal(err)
				}
			case "invalid Receipt witness":
				if err := db.UpdateServiceRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
					w.Delete(receiptdeadline.Prefix{}.AppendKey(tarpServiceKey(gen, tarpReceiptDeadline)))
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			type witnesses struct {
				relay  tarpRelayCut
				ledger tarpReceiptCut
			}
			read := func() witnesses {
				t.Helper()
				var cut witnesses
				if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
					var relayErr, ledgerErr error
					cut.relay, relayErr = runtime.tarp.readCut(snap, gen)
					cut.ledger, ledgerErr = readTarpReceiptCut(snap, gen)
					return errors.Join(relayErr, ledgerErr)
				}); err != nil {
					t.Fatal(err)
				}
				return cut
			}
			before := read()
			if before.relay.floor == (hlc.Timestamp{}) || before.relay.last != 1 || before.ledger.count != 1 {
				t.Fatalf("expected a committed floor and one retained Original: floor=%v tip=%d receipts=%d",
					before.relay.floor, before.relay.last, before.ledger.count)
			}
			stream := &replicationSnapshotRecorder{}
			err := replica.Snapshot(ctx, req, stream)
			switch name {
			case "valid cut":
				if connect.CodeOf(err) != connect.CodeResourceExhausted {
					t.Fatalf("size refusal: %v", err)
				}
			case "invalid Graph":
				if err == nil || !strings.Contains(err.Error(), "invalid stored Snapshot Vertex HLC") {
					t.Fatalf("Graph fault masked by the size refusal: %v", err)
				}
			case "invalid Receipt witness":
				if !errors.Is(err, receiptdeadline.ErrProof) {
					t.Fatalf("Receipt proof fault masked by the size refusal: %v", err)
				}
			}
			_, active, reserved, _ := runtime.ExportWorkSample()
			if pins := db.StorageObservation().GraphReadViews; len(stream.frames) != 0 || pins != 0 || active != 0 || reserved != 0 {
				t.Fatalf("refused Snapshot: %d frames, %d pins, %d exports and %d bytes", len(stream.frames), pins, active, reserved)
			}
			if read() != before {
				t.Fatal("refused Snapshot changed the durable Receipt or Relay/Origin/HLC-floor witness")
			}
			t.Log("fault precedence, exact durable witnesses and release verified")
		})
	}
}

func TestTarpSnapshotStreamsAcknowledgedEdgeBarrier(t *testing.T) {
	ctx := t.Context()
	runtime, executor := openTarpTestRuntime(t, filepath.Join(t.TempDir(), "store"), 8)
	putExpired := func() error {
		_, err := executor.PutEdges(ctx, &pb.PutEdgesRequest{Edges: []*pb.Edge{{
			Tail: "a", Head: "b", Weight: 1, Expiration: timestamppb.New(time.Now().Add(-time.Hour)),
		}}})
		return err
	}
	if err := putExpired(); err != nil {
		t.Fatal(err)
	}
	if _, err := executor.AddEdges(ctx, &pb.AddEdgesRequest{Edges: []*pb.Edge{{Tail: "a", Head: "b", Weight: 2}}}); err != nil {
		t.Fatal(err)
	}
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	db := runtime.GraphStore()
	key := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: "a", Head: "b"}
	var original graphstore.Floor
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, key)
		if err != nil || !found {
			t.Fatalf("persisted D3 = %+v/%t/%v", floor, found, err)
		}
		original = floor
		edge, found, err := rows.GetEdge(view.Snapshot, view.Generation, graphstore.EdgeKey[string]{Tail: key.Tail, Head: key.Head})
		if err != nil || !found || !edge.HLC.Less(original.HLC) {
			t.Fatalf("expected the live Add bucket header below settled D3: %+v/%t/%v", edge, found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	recorder := &replicationSnapshotRecorder{onSend: func(frame *pb.SnapshotResponse) error {
		if frame.GetHeader() != nil {
			return putExpired()
		}
		return nil
	}}
	request := &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}
	if err := runtime.Replication().Snapshot(ctx, request, recorder); err != nil {
		t.Fatal(err)
	}
	var seen, live int
	for _, frame := range recorder.frames {
		if edge := frame.GetEdge(); edge != nil {
			live++
			if edge.GetTail() != key.Tail || edge.GetHead() != key.Head || hlcFromProto(edge.GetHlc()) != original.HLC ||
				len(edge.GetContributions()) != 1 || edge.GetContributions()[0].GetWeight() != 2 {
				t.Fatalf("effective Edge header or original Add differs from the pinned cut: %v", edge)
			}
		}
		if barrier := frame.GetEdgeCausalBarrier(); barrier != nil {
			seen++
			if barrier.GetTail() != key.Tail || barrier.GetHead() != key.Head || hlcFromProto(barrier.GetHlc()) != original.HLC {
				t.Fatalf("D3 changed after pin: %v", barrier)
			}
		}
	}
	if live != 1 || seen != 1 || recorder.frames[len(recorder.frames)-1].GetFooter().GetEdgeCausalBarrierCount() != 1 {
		t.Fatalf("certified D3 was not counted once: %v", recorder.frames)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		original.HLC.WallNs += int64(time.Hour)
		return rows.PutFloor(w, gen, key, original)
	}); err != nil {
		t.Fatal(err)
	}
	recorder = &replicationSnapshotRecorder{}
	if err := runtime.Replication().Snapshot(ctx, request, recorder); !errors.Is(err, graphstore.ErrInvalidRow) || len(recorder.frames) != 0 {
		t.Fatalf("unacknowledged same-count D3 cut emitted %d frames: %v", len(recorder.frames), err)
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
			if failed != 1 || runtime.exportWork.count(nativeSnapshotWork) != 0 {
				t.Fatalf("completion: failed=%d active=%d", failed, runtime.exportWork.count(nativeSnapshotWork))
			}
			next := &replicationSnapshotRecorder{}
			if err := replication.Snapshot(ctx, request, next); err != nil || len(next.frames) == 0 || next.frames[len(next.frames)-1].GetFooter() == nil {
				t.Fatalf("next Snapshot: %d frames, err=%v", len(next.frames), err)
			}
		})
	}
}

func TestNativeReceiptSnapshotStreamsCertifiedOriginHeader(t *testing.T) {
	cfg := durableRuntimeTestConfig(t.TempDir() + "/receiver")
	receiver, executor, replication := newActivatedReceiptServiceWithConfig(t, cfg)
	peerCfg := cfg
	peerCfg.NodeID = hlc.NodeID{0x21}
	peerCfg.Path = t.TempDir() + "/sender"
	peer, peerExecutor, _ := newActivatedReceiptServiceWithConfig(t, peerCfg)
	ctx := t.Context()

	put := func(runtime *ServingRuntime, owner *Executor, key string, seed byte) *pb.Mutation {
		t.Helper()
		input := &pb.PutVerticesRequest{
			Vertices:       []*pb.Vertex{{Key: key}},
			ReceiptContext: publicReceiptContext(t, runtime, seed, 1),
		}
		if _, err := owner.PutVertices(ctx, input); err != nil {
			t.Fatal(err)
		}
		logged := mustRetainedPayloads(t, runtime.log)
		wire, ok := graphMutationFromLog(logged[len(logged)-1].Op)
		if !ok {
			t.Fatal("missing committed mutation")
		}
		return wire
	}
	local := put(receiver, executor, "local", 0x41)
	first := put(peer, peerExecutor, "peer-before", 0x42)
	if err := executor.ApplyMutation(ctx, first); err != nil {
		t.Fatal(err)
	}
	next := put(peer, peerExecutor, "peer-after", 0x43)

	request := &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT}
	recorder := &replicationSnapshotRecorder{onSend: func(frame *pb.SnapshotResponse) error {
		if frame.GetHeader() != nil {
			return executor.ApplyMutation(ctx, next)
		}
		return nil
	}}
	if err := replication.Snapshot(ctx, request, recorder); err != nil {
		t.Fatal(err)
	}
	frames := recorder.frames
	header, footer := frames[0].GetHeader(), frames[len(frames)-1].GetFooter()
	metadata := header.GetReceiptMetadata()
	origins := metadata.GetOriginCutoffs()
	if header.GetCutoffLocalSeq() != 2 || len(origins) != 2 || footer.GetOriginCount() != 2 ||
		footer.GetActiveReceiptCount() != 2 || footer.GetVertexCount() != 2 {
		t.Fatalf("wrong Snapshot cut: header=%v footer=%v", header, footer)
	}
	for i, mutation := range []*pb.Mutation{first, local} {
		want := &pb.OriginState{Origin: mutation.GetOrigin(), LastSeq: mutation.GetSeq(), LastHlc: mutation.GetHlc()}
		if !proto.Equal(origins[i], want) ||
			header.GetCutoffSeqPerOrigin()[hex.EncodeToString(want.Origin)] != want.LastSeq {
			t.Fatalf("origin at %d: got %v, want %v", i, origins[i], want)
		}
	}
	retired, _, err := retiredCatalogConfig(receiver.receipt.policy, int64(metadata.GetClockHighWaterUnixMs()))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeReceiptSnapshotFrames(frames, receiver.receipt.policy, retired); err != nil {
		t.Fatalf("receiver refused streamed Origin evidence: %v", err)
	}

	// A same-count, same-sequence edit cannot impersonate the acknowledged
	// timestamp. The streaming builder must refuse before exposing its header.
	if err := receiver.GraphStore().Update(func(gen uint64, _ *tarp.Snapshot, batch *tarp.WriteBatch) error {
		stamp := hlcFromProto(next.GetHlc())
		stamp.Logical++
		batch.Put(tarpOriginKey(gen, peerCfg.NodeID), encodeTarpOrigin(next.GetSeq(), stamp))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	refused := &replicationSnapshotRecorder{}
	if err := replication.Snapshot(ctx, request, refused); connect.CodeOf(err) != connect.CodeDataLoss || len(refused.frames) != 0 {
		t.Fatalf("uncertified Origin changed the streamed header: frames=%d err=%v", len(refused.frames), err)
	}
}

func TestTarpGraphSnapshotStreamsCountedOriginsBelowInlineFrameSize(t *testing.T) {
	ctx := t.Context()
	runtime, origin := openTarpTestRuntime(t, t.TempDir(), 4)
	producer := runtime.Replication()
	const count, frameCap = 24, 320
	var expected []byte
	for i := range count {
		id := hlc.NodeID{0x20, byte(i)}
		if err := origin.ApplyMutation(ctx, &pb.Mutation{
			Seq: 1, Origin: id[:], Hlc: newHLC(int64(i+1), id),
			Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{
				Vertex: &pb.Vertex{Key: fmt.Sprintf("origin-%d", i)},
			}}},
		}); err != nil {
			t.Fatal(err)
		}
		expected = snapshotorigin.AppendRow(expected, snapshotorigin.Row{Origin: id, LastSeq: 1, LastHLC: hlc.Timestamp{WallNs: int64(i + 1), NodeID: id}})
	}
	const format = pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1
	inline := &replicationSnapshotRecorder{}
	if err := producer.streamTarpSnapshot(ctx, format, frameCap, false, nil, inline); connect.CodeOf(err) != connect.CodeResourceExhausted ||
		len(inline.frames) != 0 {
		t.Fatalf("inline frontier did not exceed negotiated frame: %v, frames=%d", err, len(inline.frames))
	}
	counted := &replicationSnapshotRecorder{}
	if err := producer.streamTarpSnapshot(ctx, format, frameCap, true, nil, counted); err != nil {
		t.Fatal(err)
	}
	header := counted.frames[0].GetHeader()
	digest := sha256.Sum256(expected)
	if section := header.GetGraphOriginSection(); len(header.GetCutoffSeqPerOrigin()) != 0 ||
		section.GetCount() != count || !bytes.Equal(section.GetSha256(), digest[:]) {
		t.Fatalf("wrong GraphOnly Origin section: %v", header)
	}
	var raw []byte
	chunks := 0
	for _, frame := range counted.frames[1:] {
		if proto.Size(frame) > frameCap {
			t.Fatalf("counted Snapshot exceeded frame size: %d", proto.Size(frame))
		}
		chunk := frame.GetOriginChunk()
		if chunk == nil {
			break
		}
		if chunk.GetStart() != uint64(len(raw)/snapshotorigin.RowBytes) {
			t.Fatalf("wrong Origin chunk position %d", chunk.GetStart())
		}
		chunks++
		raw = append(raw, chunk.GetRows()...)
	}
	if chunks < 2 || !bytes.Equal(raw, expected) {
		t.Fatalf("stream sent %d chunks carrying %d bytes", chunks, len(raw))
	}
	if footer := counted.frames[len(counted.frames)-1].GetFooter(); footer.GetVertexCount() != count || footer.GetOriginCount() != count {
		t.Fatalf("wrong GraphOnly footer after counted Origins: %v", footer)
	}
}

func TestNativeSnapshotRequestCreditIsSingleUseAndTransportOwned(t *testing.T) {
	ctx := t.Context()
	runtime, _ := openTarpTestRuntime(t, filepath.Join(t.TempDir(), "store"), 8)
	replication := runtime.Replication()
	borrowed, release, err := replication.ReserveSnapshotRequest(ctx)
	if err != nil || release == nil {
		t.Fatalf("first credit: %v", err)
	}
	defer release()
	_, otherRelease, err := replication.ReserveSnapshotRequest(ctx)
	if err != nil || otherRelease == nil {
		t.Fatalf("second credit: %v", err)
	}
	defer otherRelease()

	request := &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}
	first := &replicationSnapshotRecorder{}
	if err := replication.Snapshot(borrowed, request, first); err != nil || len(first.frames) < 2 ||
		first.frames[len(first.frames)-1].GetFooter() == nil {
		t.Fatalf("borrowed credit did not complete a Snapshot: frames=%d, err=%v", len(first.frames), err)
	}
	if active := runtime.exportWork.count(nativeSnapshotWork); active != 2 || runtime.GraphStore().StorageObservation().GraphReadViews != 0 {
		t.Fatalf("Snapshot released transport custody or retained a read pin: active=%d", active)
	}
	refused := &replicationSnapshotRecorder{}
	if err := replication.Snapshot(borrowed, request, refused); connect.CodeOf(err) != connect.CodeResourceExhausted || len(refused.frames) != 0 {
		t.Fatalf("already-claimed credit admitted a second export: frames=%d err=%v", len(refused.frames), err)
	}
	release()
	release()
	if active := runtime.exportWork.count(nativeSnapshotWork); active != 1 {
		t.Fatalf("returning one borrowed credit released %d credits", 2-active)
	}
	latest, latestRelease, err := replication.ReserveSnapshotRequest(ctx)
	if err != nil || latestRelease == nil {
		t.Fatalf("released slot could not be reused: %v", err)
	}
	defer latestRelease()
	if err := replication.Snapshot(borrowed, request, refused); connect.CodeOf(err) != connect.CodeResourceExhausted || len(refused.frames) != 0 {
		t.Fatalf("released credit admitted a stale export: frames=%d err=%v", len(refused.frames), err)
	}
	if err := replication.Snapshot(latest, request, &replicationSnapshotRecorder{}); err != nil {
		t.Fatalf("new credit could not be claimed: %v", err)
	}
}

func TestNativeGraphSnapshotStreamsRetiredAndNormalizedD4(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, path := t.Context(), t.TempDir()
		donor := openSparseTarpGraphOnlyTestRuntime(t, path, 1, keyspace.Version)
		primary := donor.Executor().WithTombstoneTTL(time.Minute)
		rows, err := diskRows()
		if err != nil {
			t.Fatal(err)
		}
		retiredKey := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: keyspace.DataPrefix + "removed"}
		elapsedKey := graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: keyspace.DataPrefix + "tail", Head: keyspace.DataPrefix + "head"}
		checkFloor := func(key graphstore.FloorKey[string], wantStored, wantRetired bool) hlc.Timestamp {
			t.Helper()
			var stamp hlc.Timestamp
			if err := donor.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				cut := view.Rows()
				floor, stored, err := rows.RetainedD4(ctx, cut, key)
				if err != nil {
					return err
				}
				retired, recorded, err := rows.RetiredD4(ctx, cut, key)
				if err != nil {
					return err
				}
				if stored != wantStored || recorded != wantRetired {
					t.Fatalf("donor D4 %+v = stored %t and retired %t, want %t/%t", key, stored, recorded, wantStored, wantRetired)
				}
				if wantStored {
					stamp = floor.HLC
				} else {
					stamp = retired
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			return stamp
		}
		if _, err := primary.Public().DeleteVertex(ctx, &pb.DeleteVertexRequest{Key: "removed"}); err != nil {
			t.Fatal(err)
		}
		originalVertexStamp := checkFloor(retiredKey, true, false)
		time.Sleep(2 * time.Minute)
		if err := donor.Close(); err != nil {
			t.Fatal(err)
		}
		donor = openSparseTarpGraphOnlyTestRuntime(t, path, 1, keyspace.Version)
		primary = donor.Executor().WithTombstoneTTL(time.Minute)
		if stamp := checkFloor(retiredKey, false, true); stamp != originalVertexStamp {
			t.Fatalf("physical retirement changed exact stamp: %v, want %v", stamp, originalVertexStamp)
		}
		if _, err := primary.Public().DeleteEdge(ctx, &pb.DeleteEdgeRequest{Tail: "tail", Head: "head"}); err != nil {
			t.Fatal(err)
		}
		edgeStamp := checkFloor(elapsedKey, true, false)
		if !originalVertexStamp.Less(edgeStamp) {
			t.Fatal("fixture did not produce distinct, ordered Original HLCs")
		}
		time.Sleep(2 * time.Minute)
		if _, err := primary.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "live"}}); err != nil {
			t.Fatal(err)
		}
		auth := newSnapshotTailAdmissionFixture(t, 1)
		admitted, _ := auth.context(t, 0, 5*time.Second)
		tail := make(http.Header)
		recorder := &replicationSnapshotRecorder{}
		if err := donor.Replication().Snapshot(WithReplicationTailMetadata(admitted, []string{"reserve"}, tail), &pb.SnapshotRequest{
			RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, NamespaceFormat: keyspace.Version, GraphOriginSection: true,
		}, recorder); err != nil {
			t.Fatal(err)
		}
		frames := recorder.frames
		if len(frames) != 5 || tail.Get(SnapshotTailHeader) == "" {
			t.Fatalf("want header, Origin, D4, Vertex and footer on a reserved tail, got %v", frames)
		}
		header, origin, retirement, vertex, footer := frames[0].GetHeader(), frames[1].GetOriginChunk(),
			frames[2].GetRetiredD4Chunk(), frames[3].GetVertex(), frames[4].GetFooter()
		expectedOrigin := snapshotorigin.AppendRow(nil, snapshotorigin.Row{Origin: donor.NodeID(), LastSeq: 3, LastHLC: hlcFromProto(vertex.GetHlc())})
		if header.GetGraphOriginSection().GetCount() != 1 || header.GetCutoffLocalSeq() != 3 || origin.GetStart() != 0 || origin == nil ||
			!bytes.Equal(origin.GetRows(), expectedOrigin) || vertex.GetVertex().GetKey() != keyspace.DataPrefix+"live" ||
			footer.GetVertexCount() != 1 || footer.GetOriginCount() != 1 || footer.GetVertexTombstoneCount() != 0 || footer.GetEdgeTombstoneCount() != 0 {
			t.Fatalf("Snapshot Graph or Origin cuts differ from actual published state: %v", frames)
		}
		var expected []byte
		families := []snapshotretirement.Family{snapshotretirement.VertexD4, snapshotretirement.EdgeD4}
		for i, key := range []graphstore.FloorKey[string]{retiredKey, elapsedKey} {
			cell, err := rows.D4RetirementCell(key, []hlc.Timestamp{originalVertexStamp, edgeStamp}[i])
			if err != nil {
				t.Fatal(err)
			}
			expected, err = (snapshotretirement.Cell{Family: families[i], Bucket: cell.Bucket, HLC: cell.HLC}).AppendBinary(expected)
			if err != nil {
				t.Fatal(err)
			}
		}
		digest := sha256.Sum256(expected)
		if section := header.GetRetiredD4Section(); section.GetCount() != 2 || !bytes.Equal(section.GetSha256(), digest[:]) ||
			retirement == nil || retirement.GetStart() != 0 || !bytes.Equal(retirement.GetRows(), expected) {
			t.Fatalf("D4 Snapshot section differs from exact family order and HLCs: %v/%v", section, retirement)
		}
		if stamp := checkFloor(elapsedKey, true, false); stamp != edgeStamp {
			t.Fatalf("Snapshot normalization changed the selected donor D4: %v", stamp)
		}
	})
}
