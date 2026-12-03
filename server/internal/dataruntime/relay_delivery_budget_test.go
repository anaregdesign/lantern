package dataruntime

import (
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/walwire"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/tarp"
	"golang.org/x/sync/semaphore"
)

func TestRelayDeliveryBudgetPreservesDenseGraphAndFallbackArms(t *testing.T) {
	budget := newRelayDeliveryBudget()
	if budget.decodedLimit < walwire.MaxRecordBytes {
		t.Fatalf("linked Graph schema has no regular decode budget: %d", budget.decodedLimit)
	}
	ordinary := &relayDelivery{budget: budget}
	defer ordinary.release()
	// A byte-heavy legal Graph still fits the regular decoder envelope. Node
	// credit is separate, so a small record with many slots costs more.
	if err := ordinary.reserveGraph(walwire.GraphDecodeShape{
		ProtobufBytes: walwire.MaxRecordBytes - walwire.GraphHeaderSize - walwire.RecordHeaderSize,
		Messages:      8, Fields: 14, RepeatedElements: 1,
	}, 0); err != nil || ordinary.decodedBytes < walwire.MaxRecordBytes || ordinary.fallback {
		t.Fatalf("maximum-size byte payload reservation: %+v / %v", ordinary, err)
	}
	dense := &relayDelivery{budget: budget}
	// Repeated empty messages can encode >1M message/field occurrences in a
	// small fraction of the record byte limit. The independent lane admits
	// the existing legal shape even if the weighted limit is smaller.
	if err := dense.reserveGraph(walwire.GraphDecodeShape{
		ProtobufBytes: 3 << 20, Messages: 1 << 20, Fields: 1 << 20, RepeatedElements: 1 << 20,
	}, 0); err != nil || !dense.fallback || dense.decodedBytes != 0 {
		t.Fatalf("dense Graph reservation: %+v / %v", dense, err)
	}
	rich := &relayDelivery{budget: budget}
	if err := rich.reserveFallback(); !errors.Is(err, errRelayDeliveryBudget) {
		t.Fatalf("competing rich record reservation: %v", err)
	}
	dense.release()
	if err := rich.reserveFallback(); err != nil {
		t.Fatalf("released dense Graph did not admit another WAL arm: %v", err)
	}
	rich.release()
}

func TestNativeRelayDeliveryReservesBeforeReadingRetainedRow(t *testing.T) {
	r, s := openTarpTestRuntime(t, t.TempDir(), 2)
	if _, err := s.PutVertex(t.Context(), &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "first"}}); err != nil {
		t.Fatal(err)
	}
	if err := r.GraphStore().Update(func(gen uint64, _ *tarp.Snapshot, batch *tarp.WriteBatch) error {
		batch.Delete(tarpEntryKey(gen, 1))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	lookup := func() error {
		t.Helper()
		sub, err := r.log.SubscribeStreamWithTickets(1, nil, r.tarp.ordinaryReplay, r.tarp.peerLiveQueues.Reserve)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = sub.Close() }()
		select {
		case ticket := <-sub.Entries():
			return r.withRelayDelivery(t.Context(), sub, ticket, func(err error) error { return err }, func(mutationlog.Entry) error {
				t.Fatal("missing retained row was delivered")
				return nil
			})
		case <-time.After(2 * time.Second):
			t.Fatal("no historical ticket")
			return nil
		}
	}
	budget := r.tarp.relayDeliveryBudget
	budget.raw = semaphore.NewWeighted(relayRawReadBytes)
	if !budget.raw.TryAcquire(relayRawReadBytes) {
		t.Fatal("test could not hold the raw workspace")
	}
	err := lookup()
	budget.raw.Release(relayRawReadBytes)
	if !errors.Is(err, errRelayDeliveryBudget) ||
		connect.CodeOf(replicationDeliveryReadError(err)) != connect.CodeResourceExhausted ||
		r.tarp.replayReadFault.Load() != nil {
		t.Fatalf("raw credit refusal read the row or fenced serving: %v / %v", err, r.tarp.replayReadFault.Load())
	}
	if views := r.GraphStore().StorageObservation().GraphReadViews; views != 0 {
		t.Fatalf("raw credit refusal retained %d old read pins", views)
	}
	if err := lookup(); !errors.Is(err, tarp.ErrNotFound) || r.tarp.replayReadFault.Load() == nil {
		t.Fatalf("missing retained row failed to fence after pressure clears: %v / %v", err, r.tarp.replayReadFault.Load())
	}
	if !budget.raw.TryAcquire(relayRawReadBytes) {
		t.Fatal("durable read fault did not return the raw workspace")
	}
	budget.raw.Release(relayRawReadBytes)
}

func TestNativeRelayDeliveryHoldsDecodedCreditThroughSendAndWatchRetry(t *testing.T) {
	r, s := openNamespacedStoredPrefixRuntime(t, t.TempDir())
	budget := r.tarp.relayDeliveryBudget
	// A single small Graph fits. A second one fits in isolation and must
	// report pressure while the first synchronous Send still owns its copy.
	budget.decodedLimit = (1 << 20) + (64 << 10)
	budget.decoded = semaphore.NewWeighted(budget.decodedLimit)
	changes, err := NewChangeService(s, ChangeServiceOptions{
		CursorKeys: []ChangeCursorKey{{Version: 1, Key: [32]byte{1}}}, CurrentKeyVersion: 1, Heartbeat: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const projection = pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY
	stop := errors.New("test send stopped")
	var cursor []byte
	err = changes.Watch(ctx, &pb.WatchChangesRequest{Projection: projection, Bootstrap: true},
		changeTestSender(func(frame *pb.WatchChangesResponse) error {
			if !frame.GetBootstrap() {
				t.Fatal("expected bootstrap")
			}
			cursor = frame.GetCursor()
			return stop
		}))
	if !errors.Is(err, stop) || len(cursor) == 0 {
		t.Fatalf("could not obtain opaque initial cursor: %v", err)
	}
	if _, err := s.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "live"}}); err != nil {
		t.Fatal(err)
	}
	peer, stopPeer := newSnapshotTailAdmissionFixture(t, 1).context(t, 0, 5*time.Second)
	defer stopPeer()
	active := make(chan *pb.Mutation, 1)
	unwind := make(chan struct{})
	defer func() {
		select {
		case <-unwind:
		default:
			close(unwind)
		}
	}()
	done := make(chan error, 1)
	go func() {
		done <- r.Replication().Subscribe(peer, &pb.SubscribeRequest{
			FromLocalSeq: 1, NamespaceFormat: keyspace.Version,
		}, subscribeTestSender(func(frame *pb.SubscribeResponse) error {
			active <- frame.GetMutation()
			<-unwind // Model transport still unwinding after cancellation.
			return stop
		}))
	}()
	select {
	case mutation := <-active:
		if mutation.GetSeq() != 1 || mutation.GetOp().GetReplicatedPutVertices() == nil {
			t.Fatalf("unexpected retained original: %v", mutation)
		}
	case err := <-done:
		t.Fatalf("full native Subscribe refused: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if views := r.GraphStore().StorageObservation().GraphReadViews; views != 0 {
		t.Fatalf("blocked native Send retained %d replay pins", views)
	}
	if budget.decoded.TryAcquire(budget.decodedLimit) {
		budget.decoded.Release(budget.decodedLimit)
		t.Fatal("plain Graph decoder was not charged through Send")
	}
	stopPeer()
	request := &pb.WatchChangesRequest{Projection: projection, Cursor: cursor}
	err = changes.Watch(ctx, request, changeTestSender(func(*pb.WatchChangesResponse) error {
		t.Fatal("public Watch delivered before the native sender released shared credit")
		return nil
	}))
	if connect.CodeOf(err) != connect.CodeResourceExhausted || r.tarp.replayReadFault.Load() != nil {
		t.Fatalf("public decoded pressure changed the cursor contract or poisoned storage: %v", err)
	}
	close(unwind)
	select {
	case err := <-done:
		if connect.CodeOf(err) != connect.CodeCanceled {
			t.Fatalf("native Send cancellation was lost: %v", err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	err = changes.Watch(ctx, request, changeTestSender(func(frame *pb.WatchChangesResponse) error {
		if items := frame.GetInvalidations(); len(items) != 1 || items[0].GetVertexKey() != "live" || len(frame.GetCursor()) == 0 {
			t.Fatalf("same opaque cursor did not deliver the original invalidation: %v", frame)
		}
		return stop
	}))
	if !errors.Is(err, stop) {
		t.Fatalf("same Watch could not retry after sender released decoded credit: %v", err)
	}
}
