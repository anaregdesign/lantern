package dataruntime

import (
	"context"
	"errors"
	"sync"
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

func TestRelayDeliverySignedProofChargeSurvivesGraphReservation(t *testing.T) {
	budget := newRelayDeliveryBudget()
	delivery := &relayDelivery{budget: budget}
	if err := delivery.reserveOriginalProof(); err != nil {
		t.Fatal(err)
	}
	if err := delivery.reserveGraph(walwire.GraphDecodeShape{ProtobufBytes: 1024, Messages: 3, Fields: 4}, 0); err != nil ||
		delivery.decodedBytes <= relayOriginalProofWorkspaceBytes || delivery.fallback {
		t.Fatalf("Graph reservation did not retain the proof charge: %+v / %v", delivery, err)
	}
	if budget.decoded.TryAcquire(budget.decodedLimit - delivery.decodedBytes + 1) {
		t.Fatal("signed Graph did not hold both decoder charges")
	}
	delivery.release()
	if !budget.decoded.TryAcquire(budget.decodedLimit) {
		t.Fatal("closing the signed delivery did not release its full decoder charge")
	}
	budget.decoded.Release(budget.decodedLimit)
}

type relayRawWaitContext struct {
	context.Context
	started chan struct{}
	once    sync.Once
}

func (c *relayRawWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.started) })
	return c.Context.Done()
}

func TestNativeRelayDeliveryWaitsBeforePinningRetainedRow(t *testing.T) {
	r, s := openTarpTestRuntime(t, t.TempDir(), 2)
	sub, err := r.log.SubscribeStreamWithTickets(1, nil, r.tarp.ordinaryReplay, r.tarp.peerLiveQueues.Reserve)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Close() }()
	if _, err := s.PutVertex(t.Context(), &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "first"}}); err != nil {
		t.Fatal(err)
	}
	var ticket mutationlog.Entry
	select {
	case ticket = <-sub.Entries():
	case <-time.After(2 * time.Second):
		t.Fatal("no live delivery ticket")
	}
	if err := r.GraphStore().Update(func(gen uint64, _ *tarp.Snapshot, batch *tarp.WriteBatch) error {
		batch.Delete(tarpEntryKey(gen, ticket.Seq))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	lookup := func(ctx context.Context) error {
		return r.withRelayTicket(ctx, sub, ticket, func(err error) error { return err }, func(mutationlog.Entry) error {
			return errors.New("missing retained row was delivered")
		})
	}
	budget := r.tarp.relayDeliveryBudget
	budget.raw = semaphore.NewWeighted(relayRawReadBytes)
	if !budget.raw.TryAcquire(relayRawReadBytes) {
		t.Fatal("test could not hold the raw workspace")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	waiter := &relayRawWaitContext{Context: ctx, started: make(chan struct{})}
	result := make(chan error, 1)
	go func() { result <- lookup(waiter) }()
	select {
	case <-waiter.started:
	case err := <-result:
		t.Fatalf("live ticket did not wait for raw capacity: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("live ticket did not reach workspace admission")
	}
	if views := r.GraphStore().StorageObservation().GraphReadViews; views != 0 {
		t.Fatalf("raw credit wait held %d read pins", views)
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) || r.tarp.replayReadFault.Load() != nil {
			t.Fatalf("raw credit wait ignored cancellation or fenced serving: %v / %v", err, r.tarp.replayReadFault.Load())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("workspace wait failed to cancel")
	}
	budget.raw.Release(relayRawReadBytes)
	if err := lookup(t.Context()); !errors.Is(err, tarp.ErrNotFound) || r.tarp.replayReadFault.Load() == nil {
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

func TestNativeRelayDeleteHasCreditForTwoSynchronousSenders(t *testing.T) {
	r, s := openNamespacedStoredPrefixRuntime(t, t.TempDir())
	if _, err := s.Public().PutVertex(t.Context(), &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "ordered/victim"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Public().DeleteVerticesByPrefix(t.Context(), &pb.DeleteVerticesByPrefixRequest{Prefix: "ordered/"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := newSnapshotTailAdmissionFixture(t, 1).context(t, 0, 5*time.Second)
	defer cancel()
	request := &pb.SubscribeRequest{FromLocalSeq: 2, NamespaceFormat: keyspace.Version}
	check := func(frame *pb.SubscribeResponse) {
		t.Helper()
		mutation := frame.GetMutation()
		keys := mutation.GetOp().GetDeleteVertices().GetKeys()
		if mutation.GetSeq() != 2 || len(keys) != 1 || keys[0] != keyspace.DataPrefix+"ordered/victim" {
			t.Fatalf("ordinary Delete lost exact prefix victim evidence: %v", mutation)
		}
	}
	first := errors.New("first Delete delivered")
	second := errors.New("second Delete delivered")
	replication := r.Replication()
	err := replication.Subscribe(ctx, request, subscribeTestSender(func(frame *pb.SubscribeResponse) error {
		check(frame)
		budget := r.tarp.relayDeliveryBudget
		if !budget.fallback.TryAcquire(1) {
			t.Fatal("ordinary Delete used the complex relay slot")
		}
		defer budget.fallback.Release(1)
		if err := replication.Subscribe(ctx, request, subscribeTestSender(func(frame *pb.SubscribeResponse) error {
			check(frame)
			return second
		})); !errors.Is(err, second) {
			t.Fatalf("second exact Delete could not send while the first owned its decoder: %v", err)
		}
		return first
	}))
	if !errors.Is(err, first) {
		t.Fatalf("ordinary Delete delivery = %v", err)
	}
}
