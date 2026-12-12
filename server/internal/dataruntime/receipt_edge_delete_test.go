package dataruntime

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"reflect"
	"strings"
	"sync/atomic"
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
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/prototime"
	"github.com/anaregdesign/tarp"
)

type receiptEdgeDeleteWALFunc func(mutationlog.Entry) error

func (f receiptEdgeDeleteWALFunc) Write(entry mutationlog.Entry) error { return f(entry) }

type receiptEdgeDeleteFixture struct {
	coordinator *receiptCoordinator
	service     *Executor
	cache       *graphcache.GraphCache[string, *pb.Vertex]
	log         *mutationlog.Log
	replication *Replication
	epoch       mutationreceipt.Epoch
}

func newReceiptEdgeDeleteFixture(t *testing.T, wal mutationlog.WAL) receiptEdgeDeleteFixture {
	t.Helper()
	return newReceiptEdgeDeleteFixtureWithLimits(t, wal, hlc.NodeID{0x41}, 32, 1<<20)
}

func newReceiptEdgeDeleteFixtureWithLimits(
	t *testing.T,
	wal mutationlog.WAL,
	localNode hlc.NodeID,
	maxEntries int,
	maxBytes uint64,
) receiptEdgeDeleteFixture {
	t.Helper()
	return newReceiptEdgeDeleteFixtureWithStoreConfig(t, wal, localNode, mutationreceipt.Config{
		Epoch: mutationreceipt.Epoch{0x42}, Retention: time.Hour, MaxEntries: maxEntries, MaxBytes: maxBytes,
	})
}

func newReceiptEdgeDeleteFixtureWithStoreConfig(
	t *testing.T,
	wal mutationlog.WAL,
	localNode hlc.NodeID,
	config mutationreceipt.Config,
) receiptEdgeDeleteFixture {
	t.Helper()
	return newReceiptEdgeDeleteFixtureWithStoreConfigAndClock(t, wal, localNode, config, hlc.Options{})
}

func newReceiptEdgeDeleteFixtureWithStoreConfigAndClock(
	t *testing.T,
	wal mutationlog.WAL,
	localNode hlc.NodeID,
	config mutationreceipt.Config,
	clockOptions hlc.Options,
) receiptEdgeDeleteFixture {
	t.Helper()
	return newReceiptFixtureWithLog(t, localNode, config, clockOptions, mutationlog.Options{Capacity: 32, SubscriberBuffer: 32, WAL: wal})
}

func newReceiptFixtureWithLog(t *testing.T, localNode hlc.NodeID, config mutationreceipt.Config, clockOptions hlc.Options, options mutationlog.Options) receiptEdgeDeleteFixture {
	t.Helper()
	store, err := mutationreceipt.New(config)
	if err != nil {
		t.Fatal(err)
	}
	cache := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](time.Hour)
	log := mutationlog.New(options)
	t.Cleanup(func() { _ = log.Close() })
	clock := hlc.New(localNode, clockOptions)
	svc := NewExecutor(cache).WithReplication(log, clock, nil).WithTombstoneTTL(time.Hour)
	coordinator, err := svc.bindReceiptStore(store)
	if err != nil {
		t.Fatal(err)
	}
	rep := NewReplication(log, cache, clock).WithOriginStates(svc)
	return receiptEdgeDeleteFixture{coordinator, svc, cache, log, rep, config.Epoch}
}

func replicatedReceiptDelete(
	t *testing.T,
	f receiptEdgeDeleteFixture,
	origin hlc.NodeID,
	seq uint64,
	groupSeed byte,
	keys []graphcache.EdgeKey[string],
	issued []time.Time,
	original, senderAccepted []bool,
	stamp, tombstoneExpiration time.Time,
) *pb.Mutation {
	t.Helper()
	if len(keys) == 0 || len(issued) != len(keys) || len(original) != len(keys) || len(senderAccepted) != len(keys) {
		t.Fatal("invalid replicated receipt test fixture alignment")
	}
	group := mutationreceipt.GroupID{groupSeed}
	receipts := make([]mutationreceipt.Receipt, len(keys))
	accepted := make([]graphcache.IndexedEdgeDelete[string], 0, len(keys))
	for i, key := range keys {
		id, err := mutationreceipt.NewID(f.epoch, issued[i], [24]byte{groupSeed, byte(seq), byte(i + 1)})
		if err != nil {
			t.Fatal(err)
		}
		receipts[i] = mutationreceipt.Receipt{
			Intent: mutationreceipt.Intent{
				ID: id, Group: group, Index: uint32(i), Count: uint32(len(keys)),
				Kind: mutationreceipt.DeleteEdge, Digest: edgeDeleteDigest(key.Tail, key.Head),
			},
			Result:         []byte{boolByte(original[i])},
			DeadlineMillis: issued[i].Add(time.Hour).UnixMilli(),
		}
		if senderAccepted[i] {
			accepted = append(accepted, graphcache.IndexedEdgeDelete[string]{Index: i, Key: key})
		}
	}
	envelope := &edgeDeleteReceiptEnvelope{
		Origin: origin, OriginSeq: seq,
		HLC:                 hlc.Timestamp{WallNs: stamp.UnixNano(), Logical: uint32(seq), NodeID: origin},
		Epoch:               f.epoch,
		PolicyFingerprint:   f.coordinator.store.PolicyFingerprint(),
		TombstoneExpiration: tombstoneExpiration,
		OriginalKeys:        append([]graphcache.EdgeKey[string](nil), keys...),
		Accepted:            accepted,
		Receipts:            receipts,
	}

	wire, err := envelope.ReplicationMutation()
	if err != nil {
		t.Fatal(err)
	}
	return wire
}

func receiptIDFromWire(t *testing.T, m *pb.Mutation, index int) mutationreceipt.ID {
	t.Helper()
	id, err := mutationreceipt.DecodeID(
		m.GetOp().GetReplicatedReceiptEdgeDelete().GetItems()[index].GetReceipt().GetOperationId(),
	)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func receiptDeleteCall(t *testing.T, epoch mutationreceipt.Epoch, keys ...graphcache.EdgeKey[string]) receiptEdgeDeleteCall {
	t.Helper()
	call := receiptEdgeDeleteCall{Group: mutationreceipt.GroupID{0x7f}, Items: make([]receiptEdgeDeleteItem, len(keys))}
	issued := time.Now().Add(-time.Second)
	for i, key := range keys {
		id, err := mutationreceipt.NewID(epoch, issued, [24]byte{byte(i + 1)})
		if err != nil {
			t.Fatal(err)
		}
		call.Items[i] = receiptEdgeDeleteItem{ID: id, Tail: key.Tail, Head: key.Head}
	}
	return call
}

func bindPublicReceiptFixtureForConcurrencyTest(
	t *testing.T,
	f receiptEdgeDeleteFixture,
) *ServingRuntime {
	t.Helper()
	policy := mutationreceipt.Config{
		Epoch: f.epoch, Retention: time.Hour, MaxEntries: 32, MaxBytes: 1 << 20,
		ClockHighWater: time.UnixMilli(f.coordinator.store.Stats().HighWaterMillis),
	}
	retired, err := newEmptyRetiredReceiptCatalogSlot(
		policy,
		policy.ClockHighWater.UnixMilli(),
	)
	if err != nil {
		t.Fatal(err)
	}
	f.coordinator.retired = retired
	receiptRuntime := &receiptServingRuntime{
		receiptLedger: f.service.ledger, policy: policy,
		epoch: f.epoch, generation: [16]byte{0x7e},
		operationAdmission: newReceiptOperationAdmission(),
	}
	receiptRuntime.publicExecutor.Store(f.service)
	runtime := &ServingRuntime{
		graph: f.cache, log: f.log, clock: f.service.clock,
		origins: f.service.origins, receipt: receiptRuntime,
	}
	f.service.runtime = runtime
	return runtime
}

func publicReceiptContext(
	t testing.TB,
	runtime *ServingRuntime,
	seed byte,
	count int,
) *pb.MutationReceiptContext {
	t.Helper()
	ids := make([][]byte, count)
	issued := time.Now().Add(-time.Second)
	for i := range ids {
		id := receiptOperationID(t, runtime.receipt.epoch, issued, seed+byte(i))
		ids[i] = id.Bytes()
	}

	nodeID := runtime.clock.NodeID()
	return &pb.MutationReceiptContext{
		OperationIds:  ids,
		LogicalCallId: append([]byte(nil), seed, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15),
		Endpoint: &pb.ReceiptEndpoint{
			NodeId:     append([]byte(nil), nodeID[:]...),
			Generation: append([]byte(nil), runtime.receipt.generation[:]...),
		},
	}
}

func BenchmarkPublicReceiptEdgeDeleteAdmission(b *testing.B) {
	for _, withReceipt := range []bool{false, true} {
		name := "no_receipt"
		if withReceipt {
			name = "admitted_receipt"
		}
		b.Run(name, func(b *testing.B) {
			maxEntries := 32
			if withReceipt {
				maxEntries = b.N + 1
			}
			maxBytes := uint64(maxEntries) * 2048
			if maxBytes < 1<<20 {
				maxBytes = 1 << 20
			}
			runtime, svc, _ := newActivatedReceiptServiceWithLimits(b, maxEntries, maxBytes)
			requests := make([]*pb.DeleteEdgeRequest, b.N)
			issued := time.Now().Add(-time.Second)
			for i := range requests {
				requests[i] = &pb.DeleteEdgeRequest{
					Tail: "benchmark-tail",
					Head: "benchmark-head",
				}
				if !withReceipt {
					continue
				}
				requests[i].ReceiptContext = receiptBenchmarkContext(b, runtime, issued, uint64(i))
			}
			ctx := context.Background()

			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				response, err := svc.DeleteEdge(ctx, requests[i])
				if err != nil || response.GetExisted() {
					b.Fatalf("DeleteEdge() = %+v, %v", response, err)
				}
			}
		})
	}
}

func TestPublicReceiptDeleteEdgesReplaysAlignedOriginalResults(t *testing.T) {
	runtime, svc, _ := newActivatedReceiptService(t, 8)
	ctx := context.Background()
	if _, err := svc.PutEdges(ctx, &pb.PutEdgesRequest{Edges: []*pb.Edge{
		{Tail: "present", Head: "edge", Weight: 1, Expiration: timestamppb.New(time.Now().Add(time.Hour))},
		{Tail: "protected", Head: "edge", Weight: 1, Expiration: timestamppb.New(time.Now().Add(time.Hour))},
	}}); err != nil {
		t.Fatal(err)
	}
	request := &pb.DeleteEdgesRequest{
		Edges: []*pb.EdgeKey{
			{Tail: "present", Head: "edge"},
			{Tail: "absent", Head: "edge"},
		},
		ReceiptContext: publicReceiptContext(t, runtime, 0x61, 2),
	}
	first, err := svc.DeleteEdges(ctx, proto.Clone(request).(*pb.DeleteEdgesRequest))
	if err != nil || first.GetDeleted() != 1 ||
		!reflect.DeepEqual(first.GetExisted(), []bool{true, false}) {
		t.Fatalf("first public receipt delete = %+v, %v", first, err)
	}
	replay, err := svc.DeleteEdges(ctx, proto.Clone(request).(*pb.DeleteEdgesRequest))
	if err != nil || !proto.Equal(first, replay) {
		t.Fatalf("duplicate public receipt delete = %+v, %v, want %+v", replay, err, first)
	}

	statuses, err := svc.GetReceiptStatuses(ctx, &pb.GetReceiptStatusesRequest{
		OperationIds: request.GetReceiptContext().GetOperationIds(),
	})
	if err != nil || len(statuses.GetStatuses()) != 2 ||
		!statuses.GetStatuses()[0].GetReceipt().GetOriginalResult().GetDeleteEdgeExisted() ||
		statuses.GetStatuses()[1].GetReceipt().GetOriginalResult().GetDeleteEdgeExisted() {
		t.Fatalf("committed receipt statuses = %+v, %v", statuses, err)
	}

	mismatch := proto.Clone(request).(*pb.DeleteEdgesRequest)
	mismatch.Edges[1] = &pb.EdgeKey{Tail: "protected", Head: "edge"}
	if _, err := svc.DeleteEdges(ctx, mismatch); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("semantic mismatch = %v, want InvalidArgument", err)
	}
	if _, _, ok := runtime.graph.GetEdgeDetail("protected", "edge"); !ok {
		t.Fatal("semantic mismatch mutated a protected edge")
	}
}

func TestPublicReceiptDeleteEdgesValidatesBeforeMutationAndCapacity(t *testing.T) {
	runtime, svc, _ := newActivatedReceiptService(t, 1)
	ctx := context.Background()
	if _, err := svc.PutEdges(ctx, &pb.PutEdgesRequest{Edges: []*pb.Edge{
		{Tail: "first", Head: "edge", Weight: 1, Expiration: timestamppb.New(time.Now().Add(time.Hour))},
		{Tail: "second", Head: "edge", Weight: 1, Expiration: timestamppb.New(time.Now().Add(time.Hour))},
	}}); err != nil {
		t.Fatal(err)
	}

	duplicate := publicReceiptContext(t, runtime, 0x71, 2)
	duplicate.OperationIds[1] = append([]byte(nil), duplicate.OperationIds[0]...)
	if _, err := svc.DeleteEdges(ctx, &pb.DeleteEdgesRequest{
		Edges: []*pb.EdgeKey{
			{Tail: "first", Head: "edge"},
			{Tail: "second", Head: "edge"},
		},
		ReceiptContext: duplicate,
	}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("duplicate operation IDs = %v, want InvalidArgument", err)
	}
	if _, _, ok := runtime.graph.GetEdgeDetail("first", "edge"); !ok {
		t.Fatal("invalid receipt context mutated first edge")
	}

	firstContext := publicReceiptContext(t, runtime, 0x72, 1)
	if _, err := svc.DeleteEdge(ctx, &pb.DeleteEdgeRequest{
		Tail: "first", Head: "edge", ReceiptContext: firstContext,
	}); err != nil {
		t.Fatal(err)
	}
	secondContext := publicReceiptContext(t, runtime, 0x73, 1)
	if _, err := svc.DeleteEdge(ctx, &pb.DeleteEdgeRequest{
		Tail: "second", Head: "edge", ReceiptContext: secondContext,
	}); connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("capacity rejection = %v, want ResourceExhausted", err)
	}
	if _, _, ok := runtime.graph.GetEdgeDetail("second", "edge"); !ok {
		t.Fatal("capacity rejection happened after graph mutation")
	}

	stale := proto.Clone(secondContext).(*pb.MutationReceiptContext)
	stale.Endpoint.Generation[0] ^= 0xff
	if _, err := svc.DeleteEdge(ctx, &pb.DeleteEdgeRequest{
		Tail: "second", Head: "edge", ReceiptContext: stale,
	}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("stale endpoint = %v, want FailedPrecondition", err)
	}
	if _, _, ok := runtime.graph.GetEdgeDetail("second", "edge"); !ok {
		t.Fatal("stale endpoint mutated the edge")
	}
}

func TestPublicReceiptDeleteEdgesRejectsUnrepresentableWALBeforeState(t *testing.T) {
	runtime, svc, _ := newActivatedReceiptService(t, 8)
	ctx := context.Background()
	tail := strings.Repeat("t", 500)
	const head = "edge"
	if _, err := svc.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{
		Tail: tail, Head: head, Weight: 1,
		Expiration: timestamppb.New(time.Now().Add(time.Hour)),
	}}); err != nil {
		t.Fatal(err)
	}

	const count = 10_000
	edges := make([]*pb.EdgeKey, count)
	nodeID := runtime.clock.NodeID()
	receiptContext := &pb.MutationReceiptContext{
		OperationIds:  make([][]byte, count),
		LogicalCallId: []byte{0x79, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15},
		Endpoint: &pb.ReceiptEndpoint{
			NodeId:     append([]byte(nil), nodeID[:]...),
			Generation: append([]byte(nil), runtime.receipt.generation[:]...),
		},
	}
	issued := time.Now().Add(-time.Second)
	for i := range edges {
		edges[i] = &pb.EdgeKey{Tail: tail, Head: head}
		var random [24]byte
		binary.BigEndian.PutUint64(random[:8], uint64(i+1))
		id, err := mutationreceipt.NewID(runtime.receipt.epoch, issued, random)
		if err != nil {
			t.Fatal(err)
		}
		receiptContext.OperationIds[i] = id.Bytes()
	}
	request := &pb.DeleteEdgesRequest{
		Edges: edges, ReceiptContext: receiptContext,
	}
	beforeGraph := runtime.graph.SnapshotReplication()
	canonicalizeReceiptReplicationSnapshot(&beforeGraph)
	beforeReceipts := runtime.ReceiptStats()
	beforeSeq := svc.LocalSeq(runtime.clock.NodeID())
	beforeLog := runtime.log.Len()

	var firstError string
	for attempt := 0; attempt < 2; attempt++ {
		_, err := svc.DeleteEdges(ctx, request)
		if connect.CodeOf(err) != connect.CodeResourceExhausted ||
			!errors.Is(err, errReceiptEdgeDeleteWALCapacity) {
			t.Fatalf("oversize attempt %d = %v, want stable ResourceExhausted", attempt+1, err)
		}
		if attempt == 0 {
			firstError = err.Error()
		} else if err.Error() != firstError {
			t.Fatalf("oversize retry error changed: %q -> %q", firstError, err)
		}
	}

	afterGraph := runtime.graph.SnapshotReplication()
	canonicalizeReceiptReplicationSnapshot(&afterGraph)
	if !reflect.DeepEqual(afterGraph, beforeGraph) {
		t.Fatal("oversize receipt request changed graph, index, or causal state")
	}
	if got := runtime.ReceiptStats(); got != beforeReceipts {
		t.Fatalf("oversize receipt request changed Store state: before=%+v after=%+v", beforeReceipts, got)
	}
	if got := svc.LocalSeq(runtime.clock.NodeID()); got != beforeSeq {
		t.Fatalf("oversize receipt request changed origin sequence: %d -> %d", beforeSeq, got)
	}
	if got := runtime.log.Len(); got != beforeLog {
		t.Fatalf("oversize receipt request changed WAL/log state: %d -> %d", beforeLog, got)
	}
	if _, _, ok := runtime.graph.GetEdgeDetail(tail, head); !ok {
		t.Fatal("oversize receipt request deleted the seed edge")
	}
}

func TestPublicReceiptOperationsShareAdmissionDuringCommit(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	var writes atomic.Int32
	f := newReceiptEdgeDeleteFixture(t, receiptEdgeDeleteWALFunc(func(mutationlog.Entry) error {
		if writes.Add(1) == 1 {
			close(entered)
			<-release
		}
		return nil
	}))
	runtime := bindPublicReceiptFixtureForConcurrencyTest(t, f)
	f.cache.AddEdgeWithExpiration("tail", "head", 1, time.Now().Add(time.Hour))
	request := &pb.DeleteEdgesRequest{
		Edges:          []*pb.EdgeKey{{Tail: "tail", Head: "head"}},
		ReceiptContext: publicReceiptContext(t, runtime, 0x7a, 1),
	}
	type deleteResult struct {
		response *pb.DeleteEdgesResponse
		err      error
	}
	firstDone := make(chan deleteResult, 1)
	go func() {
		response, err := f.service.DeleteEdges(
			context.Background(),
			proto.Clone(request).(*pb.DeleteEdgesRequest),
		)
		firstDone <- deleteResult{response: response, err: err}
	}()
	waitReceiptTest(t, "public receipt WAL write", entered)

	capabilityDone := make(chan struct {
		response *pb.GetReceiptCapabilityResponse
		err      error
	}, 1)
	go func() {
		response, err := f.service.GetReceiptCapability(
			context.Background(),
			&pb.GetReceiptCapabilityRequest{},
		)
		capabilityDone <- struct {
			response *pb.GetReceiptCapabilityResponse
			err      error
		}{response: response, err: err}
	}()
	statusDone := make(chan struct {
		response *pb.GetReceiptStatusesResponse
		err      error
	}, 1)
	go func() {
		response, err := f.service.GetReceiptStatuses(
			context.Background(),
			&pb.GetReceiptStatusesRequest{
				OperationIds: request.GetReceiptContext().GetOperationIds(),
			},
		)
		statusDone <- struct {
			response *pb.GetReceiptStatusesResponse
			err      error
		}{response: response, err: err}
	}()
	retryDone := make(chan deleteResult, 1)
	go func() {
		response, err := f.service.DeleteEdges(
			context.Background(),
			proto.Clone(request).(*pb.DeleteEdgesRequest),
		)
		retryDone <- deleteResult{response: response, err: err}
	}()

	select {
	case result := <-capabilityDone:
		t.Fatalf("capability misclassified healthy mutation overlap: %+v", result)
	case result := <-statusDone:
		t.Fatalf("status misclassified healthy mutation overlap: %+v", result)
	case result := <-retryDone:
		t.Fatalf("duplicate retry misclassified healthy mutation overlap: %+v", result)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)

	first := waitReceiptTest(t, "first public receipt response", firstDone)
	retry := waitReceiptTest(t, "duplicate public receipt response", retryDone)
	capability := waitReceiptTest(t, "overlapping capability", capabilityDone)
	status := waitReceiptTest(t, "overlapping status", statusDone)
	if first.err != nil || retry.err != nil || !proto.Equal(first.response, retry.response) ||
		first.response.GetDeleted() != 1 || writes.Load() != 1 {
		t.Fatalf("response-loss retry = first(%+v, %v) retry(%+v, %v) writes=%d",
			first.response, first.err, retry.response, retry.err, writes.Load())
	}
	if capability.err != nil || !capability.response.GetEnabled() {
		t.Fatalf("capability during healthy overlap = %+v, %v", capability.response, capability.err)
	}
	if status.err != nil || len(status.response.GetStatuses()) != 1 ||
		status.response.GetStatuses()[0].GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED {
		t.Fatalf("status during healthy overlap = %+v, %v", status.response, status.err)
	}
}

type receiptDeleteSubscribeSender struct{ frames chan *pb.SubscribeResponse }

func (s *receiptDeleteSubscribeSender) Send(frame *pb.SubscribeResponse) error {
	s.frames <- frame
	return nil
}

func TestEdgeDeleteReceiptCoordinatorAlignedResultsAndDuplicate(t *testing.T) {
	f := newReceiptEdgeDeleteFixture(t, nil)
	expiration := time.Now().Add(time.Hour)
	f.cache.AddEdgeWithExpiration("tail", "present", 1, expiration)
	rejected := graphcache.EdgeKey[string]{Tail: "tail", Head: "rejected"}
	if _, err := f.cache.DeleteEdgesHLCChecked([]graphcache.EdgeKey[string]{rejected}, hlc.Timestamp{WallNs: time.Now().Add(time.Hour).UnixNano()}, expiration); err != nil {
		t.Fatal(err)
	}
	present := graphcache.EdgeKey[string]{Tail: "tail", Head: "present"}
	absent := graphcache.EdgeKey[string]{Tail: "tail", Head: "absent"}
	call := receiptDeleteCall(t, f.epoch, present, absent, present, rejected)
	response, err := f.coordinator.commitEdgeDelete(context.Background(), call)
	if err != nil {
		t.Fatal(err)
	}
	want := []bool{true, false, false, false}
	if response.GetDeleted() != 1 || !reflect.DeepEqual(response.GetExisted(), want) {
		t.Fatalf("aligned response = %+v, want %v", response, want)
	}
	if _, live := f.cache.GetWeight("tail", "present"); live {
		t.Fatal("committed Delete left present edge live")
	}
	if got := f.service.LocalSeq(f.service.clock.NodeID()); got != 1 || f.log.Len() != 1 {
		t.Fatalf("published origin/log = %d/%d, want 1/1", got, f.log.Len())
	}
	entry := f.log.RetainedEntries()[0]
	envelope, ok := entry.Op.(*edgeDeleteReceiptEnvelope)
	if !ok || len(envelope.Receipts) != len(want) || len(envelope.OriginalKeys) != len(want) {
		t.Fatalf("WAL envelope = %T, %+v", entry.Op, envelope)
	}
	if envelope.OriginSeq != 1 || envelope.Epoch != f.epoch || envelope.PolicyFingerprint != f.coordinator.store.PolicyFingerprint() || envelope.HLC != entry.HLC {
		t.Fatalf("WAL envelope metadata = %+v", envelope)
	}
	accepted := envelope.Accepted
	if len(accepted) != 3 || accepted[0].Index != 0 || accepted[1].Index != 1 || accepted[2].Index != 2 {
		t.Fatalf("accepted indexed transitions = %+v", accepted)
	}
	projected := envelope.GraphMutation().GetOp().GetDeleteEdges().GetEdges()
	if len(projected) != 3 || projected[0].GetHead() != "present" || projected[1].GetHead() != "absent" || projected[2].GetHead() != "present" {
		t.Fatalf("graph-only private projection = %+v", projected)
	}
	for i, item := range call.Items {
		status, receipt, err := f.coordinator.Lookup(item.ID, time.Now())
		if err != nil || status != mutationreceipt.Confirmed || receipt.Index != uint32(i) || receipt.Result[0] != boolByte(want[i]) {
			t.Fatalf("receipt[%d] = %v, %+v, %v", i, status, receipt, err)
		}
	}
	duplicate, err := f.coordinator.commitEdgeDelete(context.Background(), call)
	if err != nil || !reflect.DeepEqual(duplicate.GetExisted(), want) || f.log.Len() != 1 {
		t.Fatalf("duplicate = %+v, %v; log=%d", duplicate, err, f.log.Len())
	}
	changed := call
	changed.Items = append([]receiptEdgeDeleteItem(nil), call.Items...)
	changed.Items[0].Head = "different"
	if _, err := f.coordinator.commitEdgeDelete(context.Background(), changed); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("changed intent = %v, want InvalidArgument", err)
	}
}

func TestEdgeDeleteReceiptCoordinatorAlignsStoreClockBeforeReplication(t *testing.T) {
	base := time.Now()
	highWater := base.Add(hlc.DefaultMaxSkew).Truncate(time.Millisecond)
	config := mutationreceipt.Config{
		Epoch: mutationreceipt.Epoch{0x42}, Retention: time.Hour,
		MaxEntries: 32, MaxBytes: 1 << 20, ClockHighWater: highWater,
	}
	local := newReceiptEdgeDeleteFixtureWithStoreConfig(t, nil, hlc.NodeID{0x49}, config)
	key := graphcache.EdgeKey[string]{Tail: "tail", Head: "clock-floor"}
	local.cache.AddEdgeWithExpiration(key.Tail, key.Head, 1, base.Add(time.Hour))
	id, err := mutationreceipt.NewID(local.epoch, highWater.Add(5*time.Minute), [24]byte{0x49})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := local.coordinator.commitEdgeDelete(context.Background(), receiptEdgeDeleteCall{
		Group: mutationreceipt.GroupID{0x49},
		Items: []receiptEdgeDeleteItem{{ID: id, Tail: key.Tail, Head: key.Head}},
	}); err != nil {
		t.Fatalf("local commit after wall rollback = %v", err)
	}
	envelope, ok := local.log.RetainedEntries()[0].Op.(*edgeDeleteReceiptEnvelope)
	if !ok || envelope.HLC.WallNs < highWater.UnixNano() {
		t.Fatalf("local envelope did not honor Store clock floor: %T %+v", local.log.RetainedEntries()[0].Op, envelope)
	}
	wire, err := envelope.ReplicationMutation()
	if err != nil {
		t.Fatal(err)
	}

	remoteConfig := config
	remoteConfig.ClockHighWater = time.Time{}
	remote := newReceiptEdgeDeleteFixtureWithStoreConfigAndClock(
		t, nil, hlc.NodeID{0x4a}, remoteConfig,
		hlc.Options{Now: func() int64 { return base.UnixNano() }},
	)
	remote.cache.AddEdgeWithExpiration(key.Tail, key.Head, 1, base.Add(time.Hour))
	if err := remote.service.ApplyMutation(context.Background(), wire); err != nil {
		t.Fatalf("follower rejected rollback-safe local envelope = %v", err)
	}
	if status, _, err := remote.coordinator.Lookup(id, base); err != nil || status != mutationreceipt.Confirmed {
		t.Fatalf("follower receipt after rollback-safe publication = %v, %v", status, err)
	}

	source, err := remote.service.ReceiptWholeStateSource()
	if err != nil {
		t.Fatal(err)
	}
	capture, err := source.Capture(context.Background(), remoteConfig)
	if err != nil {
		t.Fatalf("receipt snapshot after remote publication = %v", err)
	}
	if len(capture.Graph) == 0 || capture.Graph[0].GetHeader() == nil {
		t.Fatalf("receipt snapshot has no header: %+v", capture.Graph)
	}
	cutoff := hlcFromProto(capture.Graph[0].GetHeader().GetCutoffHlc())
	if !envelope.HLC.Less(cutoff) {
		t.Fatalf("snapshot cutoff %v did not advance beyond remote origin %v", cutoff, envelope.HLC)
	}
}

func boolByte(value bool) byte {
	if value {
		return 1
	}
	return 0
}

func TestEdgeDeleteReceiptCoordinatorReceiptOnlyPositionProjectsZeroKeys(t *testing.T) {
	f := newReceiptEdgeDeleteFixture(t, nil)
	key := graphcache.EdgeKey[string]{Tail: "tail", Head: "already-fenced"}
	if _, err := f.cache.DeleteEdgesHLCChecked([]graphcache.EdgeKey[string]{key}, hlc.Timestamp{WallNs: time.Now().Add(time.Hour).UnixNano()}, time.Now().Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	call := receiptDeleteCall(t, f.epoch, key)
	response, err := f.coordinator.commitEdgeDelete(context.Background(), call)
	if err != nil || response.GetDeleted() != 0 || len(response.GetExisted()) != 1 || response.GetExisted()[0] {
		t.Fatalf("receipt-only response = %+v, %v", response, err)
	}
	envelope := f.log.RetainedEntries()[0].Op.(*edgeDeleteReceiptEnvelope)
	if len(envelope.Accepted) != 0 || len(envelope.GraphMutation().GetOp().GetDeleteEdges().GetEdges()) != 0 || len(envelope.Receipts) != 1 {
		t.Fatalf("receipt-only WAL envelope = %+v", envelope)
	}
	oldSender := &receiptDeleteSubscribeSender{frames: make(chan *pb.SubscribeResponse, 1)}
	if err := f.replication.Subscribe(context.Background(), &pb.SubscribeRequest{FromLocalSeq: 1}, oldSender); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("old full Subscribe consumer = %v, want InvalidArgument", err)
	}
	select {
	case frame := <-oldSender.frames:
		t.Fatalf("old full Subscribe received receipt frame: %+v", frame)
	default:
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sender := &receiptDeleteSubscribeSender{frames: make(chan *pb.SubscribeResponse, 1)}
	done := make(chan error, 1)
	go func() {
		done <- f.replication.Subscribe(ctx, &pb.SubscribeRequest{AcceptReceiptEnvelopes: true}, sender)
	}()
	frame := waitReceiptTest(t, "receipt-only Subscribe", sender.frames)
	mutation := frame.GetMutation()
	if mutation.GetSeq() != 1 || len(mutation.GetOp().GetReplicatedReceiptEdgeDelete().GetItems()) != 1 {
		t.Fatalf("native receipt-only mutation = %+v", frame)
	}
	var projected []*pb.SubscribeResponse
	if err := projectMutationIdentities(mutation, func(frame *pb.SubscribeResponse) error {
		projected = append(projected, frame)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(projected) != 1 {
		t.Fatalf("receipt-only mutation projected %d frames, want 1", len(projected))
	}
	chunk := projected[0].GetIdentityChunk()
	if chunk.GetSeq() != 1 || !chunk.GetIsLast() || len(chunk.GetEdgeKeys()) != 0 ||
		chunk.GetOperation() != pb.IdentityOperation_IDENTITY_OPERATION_RECEIPT_ONLY {
		t.Fatalf("receipt-only identity projection = %+v", chunk)
	}
	cancel()
	if err := waitReceiptTest(t, "Subscribe cancellation", done); connect.CodeOf(err) != connect.CodeCanceled {
		t.Fatalf("Subscribe cancellation = %v, want canceled", err)
	}
	peerLog := mutationlog.New(mutationlog.Options{Capacity: 8})
	t.Cleanup(func() { _ = peerLog.Close() })
	peerClock := hlc.New(hlc.NodeID{0x55}, hlc.Options{})
	peer := NewExecutor(graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)).WithReplication(peerLog, peerClock, nil).WithTombstoneTTL(time.Hour)
	wire, err := envelope.ReplicationMutation()
	if err != nil {
		t.Fatal(err)
	}
	if err := peer.ApplyMutation(context.Background(), wire); connect.CodeOf(err) != connect.CodeUnimplemented || peer.LocalSeq(f.service.clock.NodeID()) != 0 {
		t.Fatalf("unwired downstream receipt replay = %v, seq=%d", err, peer.LocalSeq(f.service.clock.NodeID()))
	}
	malformed := proto.Clone(wire).(*pb.Mutation)
	malformed.Seq = 2
	malformed.Op.Op = &pb.MutationOp_ReplicatedReceiptEdgeDelete{}
	if _, err := f.log.Append(malformed, hlcFromProto(malformed.Hlc)); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		optIn bool
		want  connect.Code
	}{
		{name: "legacy", want: connect.CodeInvalidArgument},
		{name: "opt-in", optIn: true, want: connect.CodeInternal},
	} {
		t.Run(tc.name+" rejects typed nil arm", func(t *testing.T) {
			sender := &receiptDeleteSubscribeSender{frames: make(chan *pb.SubscribeResponse, 1)}
			err := f.replication.Subscribe(context.Background(), &pb.SubscribeRequest{
				FromLocalSeq: 2, AcceptReceiptEnvelopes: tc.optIn,
			}, sender)
			if connect.CodeOf(err) != tc.want {
				t.Fatalf("typed nil receipt arm = %v, want %v", err, tc.want)
			}
			select {
			case frame := <-sender.frames:
				t.Fatalf("typed nil receipt arm produced frame: %+v", frame)
			default:
			}
		})
	}
}

func TestEdgeDeleteReceiptCoordinatorDefiniteWALAbortRollsBack(t *testing.T) {
	var writes atomic.Int32
	wal := receiptEdgeDeleteWALFunc(func(mutationlog.Entry) error {
		if writes.Add(1) == 1 {
			return &mutationlog.DefiniteWALAbort{Cause: errors.New("injected definite abort")}
		}
		return nil
	})
	f := newReceiptEdgeDeleteFixture(t, wal)
	f.cache.AddEdgeWithExpiration("tail", "head", 1, time.Now().Add(time.Hour))
	call := receiptDeleteCall(t, f.epoch, graphcache.EdgeKey[string]{Tail: "tail", Head: "head"})
	if _, err := f.coordinator.commitEdgeDelete(context.Background(), call); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("definite WAL abort = %v, want Unavailable", err)
	}
	if _, live := f.cache.GetWeight("tail", "head"); !live || f.service.LocalSeq(f.service.clock.NodeID()) != 0 || f.log.Len() != 0 {
		t.Fatalf("definite rollback graph/origin/log = live %v, seq %d, log %d", live, f.service.LocalSeq(f.service.clock.NodeID()), f.log.Len())
	}
	status, _, err := f.coordinator.Lookup(call.Items[0].ID, time.Now())
	if err != nil || status != mutationreceipt.NotYetObserved {
		t.Fatalf("receipt after definite abort = %v, %v", status, err)
	}
	snapshot := &replicationSnapshotRecorder{}
	if err := f.replication.Snapshot(context.Background(), &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}, snapshot); err != nil {
		t.Fatalf("Snapshot after definite abort: %v", err)
	}
	response, err := f.coordinator.commitEdgeDelete(context.Background(), call)
	if err != nil || response.GetDeleted() != 1 || f.service.LocalSeq(f.service.clock.NodeID()) != 1 {
		t.Fatalf("retry after definite abort = %+v, %v", response, err)
	}
}

func TestEdgeDeleteReceiptCoordinatorIndeterminateWALFailStops(t *testing.T) {
	f := newReceiptEdgeDeleteFixture(t, receiptEdgeDeleteWALFunc(func(mutationlog.Entry) error { return errors.New("lost WAL acknowledgement") }))
	f.cache.AddEdgeWithExpiration("tail", "head", 1, time.Now().Add(time.Hour))
	call := receiptDeleteCall(t, f.epoch, graphcache.EdgeKey[string]{Tail: "tail", Head: "head"})
	if _, err := f.coordinator.commitEdgeDelete(context.Background(), call); connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, mutationlog.ErrWALIndeterminate) {
		t.Fatalf("indeterminate WAL = %v", err)
	}
	if _, live := f.cache.GetWeight("tail", "head"); !live || f.service.LocalSeq(f.service.clock.NodeID()) != 0 || f.log.Len() != 0 {
		t.Fatalf("local cleanup graph/origin/log = live %v, seq %d, log %d", live, f.service.LocalSeq(f.service.clock.NodeID()), f.log.Len())
	}
	if _, _, err := f.coordinator.Lookup(call.Items[0].ID, time.Now()); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("receipt status after indeterminate WAL = %v", err)
	}
	if _, err := f.coordinator.commitEdgeDelete(context.Background(), call); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("new receipt commit after indeterminate WAL = %v", err)
	}
	if _, err := f.service.DeleteEdges(context.Background(), &pb.DeleteEdgesRequest{Edges: []*pb.EdgeKey{{Tail: "tail", Head: "head"}}}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("legacy write after indeterminate WAL = %v", err)
	}
	remote := hlc.NodeID{0x55}
	deadline := time.Now().Add(time.Hour)
	if err := f.service.ApplyMutation(context.Background(), &pb.Mutation{
		Origin: remote[:], Seq: 1,
		Hlc:                 prototime.EncodeHLC(hlc.Timestamp{WallNs: time.Now().UnixNano(), NodeID: remote}),
		Op:                  &pb.MutationOp{Op: &pb.MutationOp_DeleteEdges{DeleteEdges: &pb.DeleteEdgesRequest{Edges: []*pb.EdgeKey{{Tail: "remote", Head: "blocked"}}}}},
		TombstoneExpiration: timestamppb.New(deadline),
	}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("remote write after indeterminate WAL = %v", err)
	}
	if _, err := f.service.Public().GetEdge(context.Background(), &pb.GetEdgeRequest{Tail: "tail", Head: "head"}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("graph read after indeterminate WAL = %v", err)
	}
	if _, err := f.service.Public().GetServerStatus(context.Background(), &pb.GetServerStatusRequest{}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("GetServerStatus after indeterminate WAL = %v", err)
	}
	if _, err := f.service.Public().GetReplicationStatus(context.Background(), &pb.GetReplicationStatusRequest{}); err != nil {
		t.Fatalf("diagnostic GetReplicationStatus after indeterminate WAL = %v", err)
	}
	if _, err := f.replication.PeerStatus(context.Background(), &pb.PeerStatusRequest{}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("PeerStatus after indeterminate WAL = %v", err)
	}
	if err := f.replication.Snapshot(context.Background(), &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}, &replicationSnapshotRecorder{}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("Snapshot after indeterminate WAL = %v", err)
	}
	if err := f.replication.Subscribe(context.Background(), &pb.SubscribeRequest{}, &receiptDeleteSubscribeSender{frames: make(chan *pb.SubscribeResponse, 1)}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("Subscribe after indeterminate WAL = %v", err)
	}
}

func TestEdgeDeleteReceiptCoordinatorHeldWALBlocksStagedReaders(t *testing.T) {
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
	call := receiptDeleteCall(t, f.epoch, graphcache.EdgeKey[string]{Tail: "tail", Head: "head"})
	commitDone := make(chan error, 1)
	go func() {
		_, err := f.coordinator.commitEdgeDelete(context.Background(), call)
		commitDone <- err
	}()
	waitReceiptTest(t, "WAL stage", entered)
	observerStarted := make(chan struct{}, 8)
	statusDone := make(chan error, 1)
	go func() {
		observerStarted <- struct{}{}
		status, _, err := f.coordinator.Lookup(call.Items[0].ID, time.Now())
		if err == nil && status != mutationreceipt.Confirmed {
			err = errors.New("staged receipt was not confirmed after commit")
		}
		statusDone <- err
	}()
	storeDone := make(chan mutationreceipt.Status, 1)
	go func() {
		observerStarted <- struct{}{}
		status, _, _ := f.coordinator.store.Lookup(call.Items[0].ID, time.Now())
		storeDone <- status
	}()
	graphDone := make(chan bool, 1)
	go func() {
		observerStarted <- struct{}{}
		_, live := f.cache.GetWeight("tail", "head")
		graphDone <- live
	}()
	originDone := make(chan uint64, 1)
	go func() {
		observerStarted <- struct{}{}
		originDone <- f.service.LocalSeq(f.service.clock.NodeID())
	}()
	peerDone := make(chan error, 1)
	go func() {
		observerStarted <- struct{}{}
		_, err := f.replication.PeerStatus(context.Background(), &pb.PeerStatusRequest{})
		peerDone <- err
	}()
	serverStatusDone := make(chan error, 1)
	go func() {
		observerStarted <- struct{}{}
		_, err := f.service.Public().GetServerStatus(context.Background(), &pb.GetServerStatusRequest{})
		serverStatusDone <- err
	}()
	snapshotDone := make(chan error, 1)
	go func() {
		observerStarted <- struct{}{}
		snapshotDone <- f.replication.Snapshot(context.Background(), &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}, &replicationSnapshotRecorder{})
	}()
	streamCtx, streamCancel := context.WithCancel(context.Background())
	defer streamCancel()
	frames := &receiptDeleteSubscribeSender{frames: make(chan *pb.SubscribeResponse, 1)}
	streamDone := make(chan error, 1)
	go func() {
		observerStarted <- struct{}{}
		streamDone <- f.replication.Subscribe(streamCtx, &pb.SubscribeRequest{FromLocalSeq: 1, AcceptReceiptEnvelopes: true}, frames)
	}()
	for range 8 {
		waitReceiptTest(t, "observer start", observerStarted)
	}
	select {
	case err := <-statusDone:
		t.Fatalf("receipt status crossed staged WAL: %v", err)
	case status := <-storeDone:
		t.Fatalf("Store lookup crossed staged WAL: %v", status)
	case live := <-graphDone:
		t.Fatalf("graph read crossed staged WAL: live=%v", live)
	case seq := <-originDone:
		t.Fatalf("origin frontier crossed staged WAL: seq=%d", seq)
	case err := <-peerDone:
		t.Fatalf("PeerStatus crossed staged WAL: %v", err)
	case err := <-serverStatusDone:
		t.Fatalf("GetServerStatus crossed staged WAL: %v", err)
	case err := <-snapshotDone:
		t.Fatalf("Snapshot crossed staged WAL: %v", err)
	case frame := <-frames.frames:
		t.Fatalf("Subscribe crossed staged WAL: %+v", frame)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	if err := waitReceiptTest(t, "commit", commitDone); err != nil {
		t.Fatal(err)
	}
	if err := waitReceiptTest(t, "receipt status", statusDone); err != nil {
		t.Fatal(err)
	}
	if status := waitReceiptTest(t, "Store lookup", storeDone); status != mutationreceipt.Confirmed {
		t.Fatalf("Store lookup after commit = %v", status)
	}
	if live := waitReceiptTest(t, "graph observer", graphDone); live {
		t.Fatal("graph observer saw edge after committed Delete")
	}
	if seq := waitReceiptTest(t, "origin frontier", originDone); seq != 1 {
		t.Fatalf("origin frontier after commit = %d", seq)
	}
	if err := waitReceiptTest(t, "PeerStatus", peerDone); err != nil {
		t.Fatal(err)
	}
	if err := waitReceiptTest(t, "GetServerStatus", serverStatusDone); err != nil {
		t.Fatal(err)
	}
	if err := waitReceiptTest(t, "Snapshot", snapshotDone); err != nil {
		t.Fatal(err)
	}
	frame := waitReceiptTest(t, "Subscribe", frames.frames)
	if frame.GetMutation().GetSeq() != 1 {
		t.Fatalf("Subscribe after commit = %+v", frame)
	}
	streamCancel()
	if err := waitReceiptTest(t, "Subscribe cancel", streamDone); connect.CodeOf(err) != connect.CodeCanceled {
		t.Fatalf("Subscribe cancellation = %v, want canceled", err)
	}
}

func TestEdgeDeleteReceiptFollowerAppliesAndDeduplicates(t *testing.T) {
	f := newReceiptEdgeDeleteFixtureWithLimits(t, nil, hlc.NodeID{0x31}, 32, 1<<20)
	now := time.Now()
	keys := []graphcache.EdgeKey[string]{
		{Tail: "tail", Head: "present"},
		{Tail: "tail", Head: "absent"},
	}
	f.cache.AddEdgeWithExpiration("tail", "present", 1, now.Add(time.Hour))
	origin := hlc.NodeID{0x51}
	wire := replicatedReceiptDelete(t, f, origin, 1, 0x61, keys,
		[]time.Time{now.Add(-time.Minute), now.Add(-time.Minute)},
		[]bool{true, false}, []bool{true, false}, now, now.Add(30*time.Minute))
	var applies atomic.Int32
	var appliedOp string
	f.service.WithReplicationApplyHook(func(op string) {
		appliedOp = op
		applies.Add(1)
	})

	if err := f.service.ApplyMutation(context.Background(), wire); err != nil {
		t.Fatal(err)
	}
	if _, live := f.cache.GetWeight("tail", "present"); live {
		t.Fatal("follower left the accepted edge live")
	}
	if got := f.service.LocalSeq(origin); got != 1 || f.log.Len() != 1 {
		t.Fatalf("follower origin/log = %d/%d, want 1/1", got, f.log.Len())
	}
	for i, want := range []bool{true, false} {
		status, receipt, err := f.coordinator.Lookup(receiptIDFromWire(t, wire, i), time.Now())
		if err != nil || status != mutationreceipt.Confirmed || receipt.Result[0] != boolByte(want) {
			t.Fatalf("follower receipt[%d] = %v, %+v, %v", i, status, receipt, err)
		}
	}
	relay, ok := f.log.RetainedEntries()[0].Op.(*edgeDeleteReceiptEnvelope)
	if !ok || len(relay.Accepted) != 2 || relay.Accepted[0].Index != 0 || relay.Accepted[1].Index != 1 ||
		relay.Receipts[0].Result[0] != 1 || relay.Receipts[1].Result[0] != 0 {
		t.Fatalf("receiver-local relay envelope = %T %+v", f.log.RetainedEntries()[0].Op, relay)
	}
	if applies.Load() != 1 || appliedOp != "replicated_receipt_edge_delete" {
		t.Fatalf("success metrics = applies %d op %q", applies.Load(), appliedOp)
	}

	duplicate := proto.Clone(wire).(*pb.Mutation)
	for _, item := range duplicate.GetOp().GetReplicatedReceiptEdgeDelete().GetItems() {
		item.CausallyAccepted = !item.GetCausallyAccepted()
	}
	if err := applyReadOnlyDuplicate(t, f.service, duplicate); err != nil {
		t.Fatalf("committed duplicate with relay-local accepted-bit drift = %v", err)
	}
	if f.log.Len() != 1 || applies.Load() != 1 {
		t.Fatalf("committed duplicate republished: log=%d applies=%d", f.log.Len(), applies.Load())
	}
}

func TestEdgeDeleteReceiptFollowerUsesReceiverLocalAcceptedDecision(t *testing.T) {
	f := newReceiptEdgeDeleteFixtureWithLimits(t, nil, hlc.NodeID{0x32}, 32, 1<<20)
	now := time.Now()
	origin := hlc.NodeID{0x52}
	key := graphcache.EdgeKey[string]{Tail: "tail", Head: "newer"}
	newer := hlc.Timestamp{WallNs: now.Add(time.Minute).UnixNano(), NodeID: hlc.NodeID{0x7f}}
	if !f.cache.PutEdgeWithExpirationHLC(key.Tail, key.Head, 3, now.Add(time.Hour), newer) {
		t.Fatal("failed to seed receiver-newer edge")
	}
	wire := replicatedReceiptDelete(t, f, origin, 1, 0x62, []graphcache.EdgeKey[string]{key},
		[]time.Time{now.Add(-time.Minute)}, []bool{true}, []bool{true}, now, now.Add(30*time.Minute))
	if err := f.service.ApplyMutation(context.Background(), wire); err != nil {
		t.Fatal(err)
	}
	if weight, live := f.cache.GetWeight(key.Tail, key.Head); !live || weight != 3 {
		t.Fatalf("older receipt Delete changed receiver-newer edge: %v, %v", weight, live)
	}
	relay := f.log.RetainedEntries()[0].Op.(*edgeDeleteReceiptEnvelope)
	if len(relay.Accepted) != 0 || len(relay.GraphMutation().GetOp().GetDeleteEdges().GetEdges()) != 0 ||
		len(relay.Receipts) != 1 || relay.Receipts[0].Result[0] != 1 {
		t.Fatalf("relay used origin accepted bits instead of receiver decision: %+v", relay)
	}
	replicated, err := relay.ReplicationMutation()
	if err != nil {
		t.Fatal(err)
	}
	item := replicated.GetOp().GetReplicatedReceiptEdgeDelete().GetItems()[0]
	if item.GetCausallyAccepted() || !item.GetReceipt().GetOriginalResult().GetDeleteEdgeExisted() {
		t.Fatalf("relay lost local rejection or original result: %+v", item)
	}
}

func TestEdgeDeleteReceiptFollowerRejectsIntentConflictBeforeGraph(t *testing.T) {
	f := newReceiptEdgeDeleteFixtureWithLimits(t, nil, hlc.NodeID{0x33}, 32, 1<<20)
	now := time.Now()
	origin := hlc.NodeID{0x53}
	firstKey := graphcache.EdgeKey[string]{Tail: "tail", Head: "first"}
	first := replicatedReceiptDelete(t, f, origin, 1, 0x63, []graphcache.EdgeKey[string]{firstKey},
		[]time.Time{now.Add(-time.Minute)}, []bool{false}, []bool{true}, now, now.Add(30*time.Minute))
	if err := f.service.ApplyMutation(context.Background(), first); err != nil {
		t.Fatal(err)
	}

	conflictKey := graphcache.EdgeKey[string]{Tail: "tail", Head: "must-stay-live"}
	f.cache.AddEdgeWithExpiration(conflictKey.Tail, conflictKey.Head, 1, now.Add(time.Hour))
	conflict := replicatedReceiptDelete(t, f, origin, 2, 0x64, []graphcache.EdgeKey[string]{conflictKey},
		[]time.Time{now.Add(-time.Minute)}, []bool{true}, []bool{true}, now.Add(time.Millisecond), now.Add(30*time.Minute))
	firstReceipt := first.GetOp().GetReplicatedReceiptEdgeDelete().GetItems()[0].GetReceipt()
	conflictReceipt := conflict.GetOp().GetReplicatedReceiptEdgeDelete().GetItems()[0].GetReceipt()
	conflictReceipt.OperationId = append([]byte(nil), firstReceipt.GetOperationId()...)
	conflictReceipt.DeadlineUnixMs = firstReceipt.GetDeadlineUnixMs()
	if err := f.service.ApplyMutation(context.Background(), conflict); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("receipt intent conflict = %v, want InvalidArgument", err)
	}
	if _, live := f.cache.GetWeight(conflictKey.Tail, conflictKey.Head); !live {
		t.Fatal("receipt intent conflict changed graph")
	}
	if got := f.service.LocalSeq(origin); got != 1 || f.log.Len() != 1 {
		t.Fatalf("receipt intent conflict advanced origin/log = %d/%d", got, f.log.Len())
	}
}

func TestEdgeDeleteReceiptFollowerDrainsContiguousOutOfOrder(t *testing.T) {
	f := newReceiptEdgeDeleteFixtureWithLimits(t, nil, hlc.NodeID{0x34}, 32, 1<<20)
	now := time.Now()
	origin := hlc.NodeID{0x54}
	firstKey := graphcache.EdgeKey[string]{Tail: "tail", Head: "first"}
	secondKey := graphcache.EdgeKey[string]{Tail: "tail", Head: "second"}
	f.cache.AddEdgeWithExpiration(firstKey.Tail, firstKey.Head, 1, now.Add(time.Hour))
	f.cache.AddEdgeWithExpiration(secondKey.Tail, secondKey.Head, 1, now.Add(time.Hour))
	first := replicatedReceiptDelete(t, f, origin, 1, 0x65, []graphcache.EdgeKey[string]{firstKey},
		[]time.Time{now.Add(-time.Minute)}, []bool{true}, []bool{true}, now, now.Add(30*time.Minute))
	second := replicatedReceiptDelete(t, f, origin, 2, 0x66, []graphcache.EdgeKey[string]{secondKey},
		[]time.Time{now.Add(-time.Minute)}, []bool{true}, []bool{true}, now.Add(time.Millisecond), now.Add(30*time.Minute))
	var applies atomic.Int32
	f.service.WithReplicationApplyHook(func(string) { applies.Add(1) })

	if err := f.service.ApplyMutation(context.Background(), second); err != nil {
		t.Fatal(err)
	}
	secondStamp := hlcFromProto(second.GetHlc())
	queued := f.service.pendingMutations[origin][2]
	if queued == nil || queued.receipt == nil || queued.mutation != nil || queued.receiptStamp != secondStamp {
		t.Fatalf("queued receipt ownership = %+v", queued)
	}
	secondViaDifferentRelay := proto.Clone(second).(*pb.Mutation)
	secondViaDifferentRelay.GetOp().GetReplicatedReceiptEdgeDelete().Items[0].CausallyAccepted = false
	second.Hlc.WallNs++ // The queue must not read from the delivery frame again.
	if err := f.service.ApplyMutation(context.Background(), secondViaDifferentRelay); err != nil {
		t.Fatalf("pending duplicate with sender-local accepted-bit drift = %v", err)
	}
	if _, live := f.cache.GetWeight(secondKey.Tail, secondKey.Head); !live ||
		f.service.LocalSeq(origin) != 0 || f.log.Len() != 0 || applies.Load() != 0 {
		t.Fatalf("future sequence published early: live=%v seq=%d log=%d metrics=%d",
			live, f.service.LocalSeq(origin), f.log.Len(), applies.Load())
	}
	status, _, err := f.coordinator.Lookup(receiptIDFromWire(t, second, 0), time.Now())
	if err != nil || status != mutationreceipt.NotYetObserved {
		t.Fatalf("future receipt became visible: %v, %v", status, err)
	}

	if err := f.service.ApplyMutation(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	if _, live := f.cache.GetWeight(firstKey.Tail, firstKey.Head); live {
		t.Fatal("first contiguous receipt did not apply")
	}
	if _, live := f.cache.GetWeight(secondKey.Tail, secondKey.Head); live {
		t.Fatal("queued second receipt did not drain")
	}
	if entries := f.log.RetainedEntries(); len(entries) != 2 || entries[1].HLC != secondStamp {
		t.Fatalf("queued receipt published a different HLC: %+v", entries)
	}
	if f.service.LocalSeq(origin) != 2 || f.log.Len() != 2 || applies.Load() != 2 ||
		f.service.pendingCount != 0 || f.service.pendingBytes != 0 {
		t.Fatalf("contiguous drain = seq %d log %d metrics %d pending %d/%d",
			f.service.LocalSeq(origin), f.log.Len(), applies.Load(), f.service.pendingCount, f.service.pendingBytes)
	}
}

func TestEdgeDeleteReceiptFollowerCapacityStallsAndRecovers(t *testing.T) {
	f := newReceiptEdgeDeleteFixtureWithLimits(t, nil, hlc.NodeID{0x35}, 1, 1<<20)
	now := time.Now()
	seedDeadline := now.Add(2 * time.Minute)
	seedIssued := seedDeadline.Add(-time.Hour)
	seedWire := replicatedReceiptDelete(t, f, hlc.NodeID{0x75}, 1, 0x67,
		[]graphcache.EdgeKey[string]{{Tail: "seed", Head: "receipt"}},
		[]time.Time{seedIssued}, []bool{false}, []bool{false},
		seedIssued, seedIssued.Add(30*time.Minute))
	seedEnvelope, err := decodeReceiptEdgeDeleteMutation(seedWire)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := f.coordinator.store.Begin(now)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.PrepareCommitted(seedEnvelope.Receipts, seedEnvelope.HLC.WallNs/int64(time.Millisecond)); err != nil {
		tx.Abort()
		t.Fatal(err)
	}
	if err := tx.Stage(); err != nil {
		tx.Abort()
		t.Fatal(err)
	}
	tx.Commit()

	origin := hlc.NodeID{0x55}
	key := graphcache.EdgeKey[string]{Tail: "tail", Head: "capacity"}
	f.cache.AddEdgeWithExpiration(key.Tail, key.Head, 1, now.Add(time.Hour))
	incomingIssued := now.Add(-10 * time.Minute)
	wire := replicatedReceiptDelete(t, f, origin, 1, 0x68, []graphcache.EdgeKey[string]{key},
		[]time.Time{incomingIssued}, []bool{true}, []bool{true},
		incomingIssued, incomingIssued.Add(30*time.Minute))
	var applies atomic.Int32
	f.service.WithReplicationApplyHook(func(string) { applies.Add(1) })
	if err := f.service.ApplyMutation(context.Background(), wire); connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("live receipt capacity stall = %v, want ResourceExhausted", err)
	}
	if _, live := f.cache.GetWeight(key.Tail, key.Head); !live || f.service.LocalSeq(origin) != 0 ||
		f.log.Len() != 0 || applies.Load() != 0 || f.service.pendingMutations[origin][1] == nil {
		t.Fatalf("capacity stall published state: live=%v seq=%d log=%d metrics=%d pending=%v",
			live, f.service.LocalSeq(origin), f.log.Len(), applies.Load(), f.service.pendingMutations[origin][1])
	}
	if status, _, err := f.coordinator.Lookup(receiptIDFromWire(t, wire, 0), now); err != nil || status != mutationreceipt.NotYetObserved {
		t.Fatalf("stalled receipt status = %v, %v", status, err)
	}
	if got := f.coordinator.store.Stats(); got.Entries != 1 || got.ReplicationCapacityStalls != 1 {
		t.Fatalf("capacity stall Store stats = %+v", got)
	}

	if status, _, err := f.coordinator.store.Lookup(receiptIDFromWire(t, seedWire, 0), seedDeadline); err != nil ||
		status != mutationreceipt.NoLongerProvable {
		t.Fatalf("seed capacity expiry = %v, %v", status, err)
	}
	if err := f.service.ApplyMutation(context.Background(), wire); err != nil {
		t.Fatalf("capacity recovery retry = %v", err)
	}
	if _, live := f.cache.GetWeight(key.Tail, key.Head); live || f.service.LocalSeq(origin) != 1 ||
		f.log.Len() != 1 || applies.Load() != 1 {
		t.Fatalf("capacity recovery did not publish once: live=%v seq=%d log=%d metrics=%d",
			live, f.service.LocalSeq(origin), f.log.Len(), applies.Load())
	}
	if status, _, err := f.coordinator.Lookup(receiptIDFromWire(t, wire, 0), seedDeadline); err != nil ||
		status != mutationreceipt.Confirmed {
		t.Fatalf("recovered receipt status = %v, %v", status, err)
	}
}

func TestEdgeDeleteReceiptFollowerMixedAndFullyExpiredEnvelopes(t *testing.T) {
	f := newReceiptEdgeDeleteFixtureWithLimits(t, nil, hlc.NodeID{0x36}, 32, 1<<20)
	now := time.Now()
	origin := hlc.NodeID{0x56}
	keys := []graphcache.EdgeKey[string]{
		{Tail: "tail", Head: "expired-receipt"},
		{Tail: "tail", Head: "live-receipt"},
	}
	for _, key := range keys {
		f.cache.AddEdgeWithExpiration(key.Tail, key.Head, 1, now.Add(time.Hour))
	}
	originStamp := now.Add(-56 * time.Minute)
	mixed := replicatedReceiptDelete(t, f, origin, 1, 0x69, keys,
		[]time.Time{now.Add(-61 * time.Minute), now.Add(-51 * time.Minute)},
		[]bool{true, true}, []bool{true, true}, originStamp, originStamp.Add(30*time.Minute))
	if err := f.service.ApplyMutation(context.Background(), mixed); err != nil {
		t.Fatal(err)
	}
	for _, key := range keys {
		if _, live := f.cache.GetWeight(key.Tail, key.Head); live {
			t.Fatalf("mixed-expiry envelope left edge live: %+v", key)
		}
	}
	if status, _, err := f.coordinator.Lookup(receiptIDFromWire(t, mixed, 0), now); err != nil ||
		status != mutationreceipt.NoLongerProvable {
		t.Fatalf("expired sibling status = %v, %v", status, err)
	}
	if status, receipt, err := f.coordinator.Lookup(receiptIDFromWire(t, mixed, 1), now); err != nil ||
		status != mutationreceipt.Confirmed || receipt.Index != 1 || receipt.Count != 2 {
		t.Fatalf("live sibling status = %v, %+v, %v", status, receipt, err)
	}
	if got := f.coordinator.store.Stats(); got.Entries != 1 {
		t.Fatalf("mixed-expiry Store entries = %+v", got)
	}

	allExpiredKey := graphcache.EdgeKey[string]{Tail: "tail", Head: "all-expired"}
	f.cache.AddEdgeWithExpiration(allExpiredKey.Tail, allExpiredKey.Head, 1, now.Add(time.Hour))
	allExpiredStamp := now.Add(-55 * time.Minute)
	allExpired := replicatedReceiptDelete(t, f, origin, 2, 0x6a,
		[]graphcache.EdgeKey[string]{allExpiredKey}, []time.Time{now.Add(-time.Hour)},
		[]bool{true}, []bool{true}, allExpiredStamp, allExpiredStamp.Add(30*time.Minute))
	if err := f.service.ApplyMutation(context.Background(), allExpired); err != nil {
		t.Fatal(err)
	}
	if _, live := f.cache.GetWeight(allExpiredKey.Tail, allExpiredKey.Head); live {
		t.Fatal("fully expired receipt envelope skipped its graph effect")
	}
	if status, _, err := f.coordinator.Lookup(receiptIDFromWire(t, allExpired, 0), now); err != nil ||
		status != mutationreceipt.NoLongerProvable {
		t.Fatalf("fully expired receipt status = %v, %v", status, err)
	}
	if f.coordinator.store.Stats().Entries != 1 || f.service.LocalSeq(origin) != 2 || f.log.Len() != 2 {
		t.Fatalf("fully expired publication = store %d seq %d log %d",
			f.coordinator.store.Stats().Entries, f.service.LocalSeq(origin), f.log.Len())
	}
	relay := f.log.RetainedEntries()[1].Op.(*edgeDeleteReceiptEnvelope)
	if !relay.TombstoneExpiration.Equal(allExpiredStamp.Add(30*time.Minute)) || len(relay.Receipts) != 1 {
		t.Fatalf("expired relay renewed or dropped metadata: %+v", relay)
	}
}

func TestEdgeDeleteReceiptFollowerBindsPolicyAndDeadlineBeforeGraph(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*pb.Mutation)
		code   connect.Code
	}{
		{"policy", func(m *pb.Mutation) {
			m.GetOp().GetReplicatedReceiptEdgeDelete().PolicyFingerprint[0] ^= 1
		}, connect.CodeFailedPrecondition},
		{"deadline", func(m *pb.Mutation) {
			m.GetOp().GetReplicatedReceiptEdgeDelete().Items[0].Receipt.DeadlineUnixMs++
		}, connect.CodeInvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReceiptEdgeDeleteFixtureWithLimits(t, nil, hlc.NodeID{0x37}, 32, 1<<20)
			now := time.Now()
			origin := hlc.NodeID{0x57}
			key := graphcache.EdgeKey[string]{Tail: "tail", Head: tc.name}
			f.cache.AddEdgeWithExpiration(key.Tail, key.Head, 1, now.Add(time.Hour))
			wire := replicatedReceiptDelete(t, f, origin, 1, 0x6b, []graphcache.EdgeKey[string]{key},
				[]time.Time{now.Add(-time.Minute)}, []bool{true}, []bool{true}, now, now.Add(30*time.Minute))
			tc.mutate(wire)
			if err := f.service.ApplyMutation(context.Background(), wire); connect.CodeOf(err) != tc.code {
				t.Fatalf("%s mismatch = %v, want %v", tc.name, err, tc.code)
			}
			if _, live := f.cache.GetWeight(key.Tail, key.Head); !live ||
				f.service.LocalSeq(origin) != 0 || f.log.Len() != 0 || f.coordinator.store.Stats().Entries != 0 {
				t.Fatalf("%s mismatch published state", tc.name)
			}
		})
	}
}

func TestEdgeDeleteReceiptFollowerUsesBoundedOriginFreshness(t *testing.T) {
	t.Run("origin boundary survives follower clock lag", func(t *testing.T) {
		f := newReceiptEdgeDeleteFixtureWithLimits(t, nil, hlc.NodeID{0x3b}, 32, 1<<20)
		now := time.Now()
		stamp := now.Add(100 * time.Millisecond)
		origin := hlc.NodeID{0x5b}
		key := graphcache.EdgeKey[string]{Tail: "tail", Head: "origin-boundary"}
		f.cache.AddEdgeWithExpiration(key.Tail, key.Head, 1, now.Add(time.Hour))
		wire := replicatedReceiptDelete(t, f, origin, 1, 0x6f, []graphcache.EdgeKey[string]{key},
			[]time.Time{stamp.Add(5 * time.Minute)}, []bool{true}, []bool{true},
			stamp, stamp.Add(30*time.Minute))
		if err := f.service.ApplyMutation(context.Background(), wire); err != nil {
			t.Fatalf("origin-accepted +5m ID rejected against follower clock: %v", err)
		}
		if status, _, err := f.coordinator.Lookup(receiptIDFromWire(t, wire, 0), time.Now()); err != nil ||
			status != mutationreceipt.Confirmed {
			t.Fatalf("origin-boundary receipt = %v, %v", status, err)
		}
	})

	t.Run("unbounded future origin rejected", func(t *testing.T) {
		f := newReceiptEdgeDeleteFixtureWithLimits(t, nil, hlc.NodeID{0x3c}, 32, 1<<20)
		now := time.Now()
		stamp := now.Add(hlc.DefaultMaxSkew + time.Second)
		origin := hlc.NodeID{0x5c}
		key := graphcache.EdgeKey[string]{Tail: "tail", Head: "future"}
		f.cache.AddEdgeWithExpiration(key.Tail, key.Head, 1, now.Add(time.Hour))
		wire := replicatedReceiptDelete(t, f, origin, 1, 0x70, []graphcache.EdgeKey[string]{key},
			[]time.Time{stamp.Add(5 * time.Minute)}, []bool{true}, []bool{true},
			stamp, now.Add(30*time.Minute))
		if err := f.service.ApplyMutation(context.Background(), wire); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("future origin HLC = %v, want InvalidArgument", err)
		}
		if _, live := f.cache.GetWeight(key.Tail, key.Head); !live ||
			f.service.LocalSeq(origin) != 0 || f.log.Len() != 0 || f.coordinator.store.Stats().Entries != 0 {
			t.Fatal("future origin HLC published follower state")
		}
	})

	t.Run("old boundary includes origin HLC skew", func(t *testing.T) {
		f := newReceiptEdgeDeleteFixtureWithLimits(t, nil, hlc.NodeID{0x3d}, 32, 1<<20)
		receiverWall := time.Now()
		stamp := receiverWall.Add(hlc.DefaultMaxSkew)
		origin := hlc.NodeID{0x5d}
		key := graphcache.EdgeKey[string]{Tail: "tail", Head: "old-boundary"}
		f.cache.AddEdgeWithExpiration(key.Tail, key.Head, 1, receiverWall.Add(time.Hour))
		wire := replicatedReceiptDelete(t, f, origin, 1, 0x71, []graphcache.EdgeKey[string]{key},
			[]time.Time{receiverWall.Add(-5 * time.Minute)}, []bool{true}, []bool{true},
			stamp, stamp.Add(30*time.Minute))
		if err := f.service.ApplyMutation(context.Background(), wire); err != nil {
			t.Fatalf("origin-skew old-side boundary = %v", err)
		}
	})

	t.Run("old boundary plus one millisecond rejected", func(t *testing.T) {
		f := newReceiptEdgeDeleteFixtureWithLimits(t, nil, hlc.NodeID{0x3e}, 32, 1<<20)
		receiverWall := time.Now()
		stamp := receiverWall.Add(hlc.DefaultMaxSkew)
		origin := hlc.NodeID{0x5e}
		key := graphcache.EdgeKey[string]{Tail: "tail", Head: "too-old"}
		f.cache.AddEdgeWithExpiration(key.Tail, key.Head, 1, receiverWall.Add(time.Hour))
		wire := replicatedReceiptDelete(t, f, origin, 1, 0x72, []graphcache.EdgeKey[string]{key},
			[]time.Time{receiverWall.Add(-5*time.Minute - time.Millisecond)}, []bool{true}, []bool{true},
			stamp, stamp.Add(30*time.Minute))
		if err := f.service.ApplyMutation(context.Background(), wire); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("origin-skew old-side boundary +1ms = %v, want InvalidArgument", err)
		}
		if _, live := f.cache.GetWeight(key.Tail, key.Head); !live ||
			f.service.LocalSeq(origin) != 0 || f.log.Len() != 0 || f.coordinator.store.Stats().Entries != 0 {
			t.Fatal("too-old committed ID published follower state")
		}
	})

	t.Run("persisted Store high-water survives wall rollback", func(t *testing.T) {
		rawWall := time.Now().Truncate(time.Millisecond)
		highWater := rawWall.Add(2 * time.Minute)
		config := mutationreceipt.Config{
			Epoch: mutationreceipt.Epoch{0x42}, Retention: time.Hour,
			MaxEntries: 32, MaxBytes: 1 << 20, ClockHighWater: highWater,
		}
		f := newReceiptEdgeDeleteFixtureWithStoreConfigAndClock(
			t, nil, hlc.NodeID{0x3f}, config,
			hlc.Options{Now: func() int64 { return rawWall.UnixNano() }},
		)
		stamp := highWater.Add(hlc.DefaultMaxSkew)
		origin := hlc.NodeID{0x5f}
		key := graphcache.EdgeKey[string]{Tail: "tail", Head: "rollback"}
		f.cache.AddEdgeWithExpiration(key.Tail, key.Head, 1, highWater.Add(time.Hour))
		wire := replicatedReceiptDelete(t, f, origin, 1, 0x73, []graphcache.EdgeKey[string]{key},
			[]time.Time{highWater.Add(-5 * time.Minute)}, []bool{true}, []bool{true},
			stamp, highWater.Add(time.Hour))
		if err := f.service.ApplyMutation(context.Background(), wire); err != nil {
			t.Fatalf("receipt at persisted high-water skew boundary = %v", err)
		}
		if _, live := f.cache.GetWeight(key.Tail, key.Head); live ||
			f.service.LocalSeq(origin) != 1 || f.log.Len() != 1 || f.coordinator.store.Stats().Entries != 1 {
			t.Fatal("rollback-high-water receipt did not commit atomically")
		}
		remoteStamp := hlc.Timestamp{WallNs: stamp.UnixNano(), Logical: 1, NodeID: origin}
		if next := f.service.clock.Now(); !remoteStamp.Less(next) {
			t.Fatalf("rollback clock %v did not advance beyond committed origin %v", next, remoteStamp)
		}
		source, err := f.service.ReceiptWholeStateSource()
		if err != nil {
			t.Fatal(err)
		}
		capture, err := source.Capture(context.Background(), config)
		if err != nil {
			t.Fatalf("rollback receipt snapshot = %v", err)
		}
		if len(capture.Graph) == 0 || capture.Graph[0].GetHeader() == nil ||
			!remoteStamp.Less(hlcFromProto(capture.Graph[0].GetHeader().GetCutoffHlc())) {
			t.Fatalf("rollback snapshot cutoff did not exceed remote origin: %+v", capture.Graph)
		}
	})
}

func TestEdgeDeleteReceiptFollowerDefiniteWALRetryReusesEvidence(t *testing.T) {
	var attempts []mutationlog.MutationOp
	wal := receiptEdgeDeleteWALFunc(func(entry mutationlog.Entry) error {
		attempts = append(attempts, entry.Op)
		if len(attempts) == 1 {
			return &mutationlog.DefiniteWALAbort{Cause: errors.New("injected definite abort")}
		}
		return nil
	})
	f := newReceiptEdgeDeleteFixtureWithLimits(t, wal, hlc.NodeID{0x38}, 32, 1<<20)
	now := time.Now()
	origin := hlc.NodeID{0x58}
	key := graphcache.EdgeKey[string]{Tail: "tail", Head: "retry"}
	f.cache.AddEdgeWithExpiration(key.Tail, key.Head, 1, now.Add(time.Hour))
	wire := replicatedReceiptDelete(t, f, origin, 1, 0x6c, []graphcache.EdgeKey[string]{key},
		[]time.Time{now.Add(-time.Minute)}, []bool{true}, []bool{true}, now, now.Add(30*time.Minute))

	if err := f.service.ApplyMutation(context.Background(), wire); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("definite follower WAL abort = %v, want Unavailable", err)
	}
	pending := f.service.pendingMutations[origin][1]
	if pending == nil || pending.localReceipt == nil || len(attempts) != 1 || attempts[0] != pending.localReceipt {
		t.Fatalf("definite abort did not retain exact evidence: pending=%+v attempts=%d", pending, len(attempts))
	}
	retained := pending.localReceipt
	if _, live := f.cache.GetWeight(key.Tail, key.Head); !live ||
		f.service.LocalSeq(origin) != 0 || f.log.Len() != 0 {
		t.Fatalf("definite abort leaked graph/origin/log state")
	}
	if status, _, err := f.coordinator.Lookup(receiptIDFromWire(t, wire, 0), now); err != nil ||
		status != mutationreceipt.NotYetObserved {
		t.Fatalf("definite abort exposed receipt = %v, %v", status, err)
	}

	if err := f.service.ApplyMutation(context.Background(), wire); err != nil {
		t.Fatalf("definite follower WAL retry = %v", err)
	}
	if len(attempts) != 2 || attempts[1] != retained ||
		f.log.RetainedEntries()[0].Op != retained {
		t.Fatal("definite retry replaced the receiver-local WAL evidence")
	}
	if _, live := f.cache.GetWeight(key.Tail, key.Head); live ||
		f.service.LocalSeq(origin) != 1 || f.log.Len() != 1 {
		t.Fatalf("definite retry did not commit exactly once")
	}
}

func TestEdgeDeleteReceiptFollowerIndeterminateWALRetainsEvidenceAndFailStops(t *testing.T) {
	f := newReceiptEdgeDeleteFixtureWithLimits(t,
		receiptEdgeDeleteWALFunc(func(mutationlog.Entry) error { return errors.New("lost follower WAL acknowledgement") }),
		hlc.NodeID{0x39}, 32, 1<<20)
	now := time.Now()
	origin := hlc.NodeID{0x59}
	key := graphcache.EdgeKey[string]{Tail: "tail", Head: "ambiguous"}
	f.cache.AddEdgeWithExpiration(key.Tail, key.Head, 1, now.Add(time.Hour))
	wire := replicatedReceiptDelete(t, f, origin, 1, 0x6d, []graphcache.EdgeKey[string]{key},
		[]time.Time{now.Add(-time.Minute)}, []bool{true}, []bool{true}, now, now.Add(30*time.Minute))
	if err := f.service.ApplyMutation(context.Background(), wire); connect.CodeOf(err) != connect.CodeUnavailable ||
		!errors.Is(err, mutationlog.ErrWALIndeterminate) {
		t.Fatalf("indeterminate follower WAL = %v", err)
	}

	pending := f.service.pendingMutations[origin][1]
	var retained *edgeDeleteReceiptEnvelope
	if pending != nil {
		retained, _ = pending.localReceipt.(*edgeDeleteReceiptEnvelope)
	}
	if pending == nil || retained == nil ||
		retained.Receipts[0].ID != receiptIDFromWire(t, wire, 0) ||
		retained.Origin != origin || retained.OriginSeq != 1 {
		t.Fatalf("indeterminate follower WAL lost retry evidence: %+v", pending)
	}
	if _, live := f.cache.GetWeight(key.Tail, key.Head); !live ||
		f.service.LocalSeq(origin) != 0 || f.log.Len() != 0 {
		t.Fatalf("indeterminate cleanup leaked graph/origin/log state")
	}
	if _, _, err := f.coordinator.Lookup(receiptIDFromWire(t, wire, 0), now); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("receipt lookup after follower ambiguity = %v", err)
	}
	if err := f.service.ApplyMutation(context.Background(), wire); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("write after follower ambiguity = %v", err)
	}
	if _, err := f.service.Public().GetServerStatus(
		context.Background(), &pb.GetServerStatusRequest{},
	); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("status after follower ambiguity = %v", err)
	}
	if err := f.replication.Snapshot(
		context.Background(), &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}, &replicationSnapshotRecorder{},
	); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("Snapshot after follower ambiguity = %v", err)
	}
}

func TestEdgeDeleteReceiptFollowerLegacyWALUncertaintyFailStops(t *testing.T) {
	writes := 0
	f := newReceiptEdgeDeleteFixtureWithLimits(t,
		receiptEdgeDeleteWALFunc(func(mutationlog.Entry) error {
			writes++
			if writes == 1 {
				return errors.New("legacy WAL acknowledgement lost")
			}
			return nil
		}),
		hlc.NodeID{0x40}, 32, 1<<20)
	if _, err := f.log.Append("legacy", hlc.Timestamp{WallNs: time.Now().UnixNano(), NodeID: hlc.NodeID{0x7a}}); err == nil {
		t.Fatal("legacy append unexpectedly succeeded")
	}

	now := time.Now()
	origin := hlc.NodeID{0x60}
	key := graphcache.EdgeKey[string]{Tail: "tail", Head: "legacy-uncertain"}
	f.cache.AddEdgeWithExpiration(key.Tail, key.Head, 1, now.Add(time.Hour))
	wire := replicatedReceiptDelete(t, f, origin, 1, 0x74, []graphcache.EdgeKey[string]{key},
		[]time.Time{now.Add(-time.Minute)}, []bool{true}, []bool{true}, now, now.Add(30*time.Minute))
	err := f.service.ApplyMutation(context.Background(), wire)
	if connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, mutationlog.ErrLegacyWALUncertain) {
		t.Fatalf("legacy-uncertain follower commit = %v", err)
	}
	pending := f.service.pendingMutations[origin][1]
	if pending == nil || pending.localReceipt == nil || !f.service.receiptCommitFaulted {
		t.Fatalf("legacy uncertainty lost evidence or fail-stop: %+v", pending)
	}
	if _, live := f.cache.GetWeight(key.Tail, key.Head); !live ||
		f.service.LocalSeq(origin) != 0 || f.log.Len() != 0 || f.coordinator.store.Stats().Entries != 0 {
		t.Fatal("legacy uncertainty leaked graph/Store/origin/log state")
	}
	if _, _, err := f.coordinator.Lookup(receiptIDFromWire(t, wire, 0), now); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("receipt lookup after legacy uncertainty = %v", err)
	}
	if _, err := f.service.Public().GetEdge(
		context.Background(), &pb.GetEdgeRequest{Tail: key.Tail, Head: key.Head},
	); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("graph read after legacy uncertainty = %v", err)
	}
	if _, err := f.service.Public().GetServerStatus(
		context.Background(), &pb.GetServerStatusRequest{},
	); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("status after legacy uncertainty = %v", err)
	}
	if err := f.replication.Snapshot(
		context.Background(), &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}, &replicationSnapshotRecorder{},
	); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("Snapshot after legacy uncertainty = %v", err)
	}
	if err := f.replication.Subscribe(
		context.Background(), &pb.SubscribeRequest{},
		&receiptDeleteSubscribeSender{frames: make(chan *pb.SubscribeResponse, 1)},
	); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("Subscribe after legacy uncertainty = %v", err)
	}
	if err := f.service.ApplyMutation(context.Background(), wire); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("legacy uncertainty fail-stop self-cleared before restart: %v", err)
	}
}

func TestEdgeDeleteReceiptFollowerHeldWALHidesWholeCut(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	f := newReceiptEdgeDeleteFixtureWithLimits(t, receiptEdgeDeleteWALFunc(func(mutationlog.Entry) error {
		close(entered)
		<-release
		return nil
	}), hlc.NodeID{0x3a}, 32, 1<<20)
	now := time.Now()
	origin := hlc.NodeID{0x5a}
	key := graphcache.EdgeKey[string]{Tail: "tail", Head: "held"}
	f.cache.AddEdgeWithExpiration(key.Tail, key.Head, 1, now.Add(time.Hour))
	wire := replicatedReceiptDelete(t, f, origin, 1, 0x6e, []graphcache.EdgeKey[string]{key},
		[]time.Time{now.Add(-time.Minute)}, []bool{true}, []bool{true}, now, now.Add(30*time.Minute))
	var applies atomic.Int32
	f.service.WithReplicationApplyHook(func(string) { applies.Add(1) })
	applyDone := make(chan error, 1)
	go func() { applyDone <- f.service.ApplyMutation(context.Background(), wire) }()
	waitReceiptTest(t, "follower WAL stage", entered)

	started := make(chan struct{}, 5)
	receiptDone := make(chan mutationreceipt.Status, 1)
	go func() {
		started <- struct{}{}
		status, _, _ := f.coordinator.Lookup(receiptIDFromWire(t, wire, 0), time.Now())
		receiptDone <- status
	}()
	storeDone := make(chan mutationreceipt.Status, 1)
	go func() {
		started <- struct{}{}
		status, _, _ := f.coordinator.store.Lookup(receiptIDFromWire(t, wire, 0), time.Now())
		storeDone <- status
	}()
	graphDone := make(chan bool, 1)
	go func() {
		started <- struct{}{}
		_, live := f.cache.GetWeight(key.Tail, key.Head)
		graphDone <- live
	}()
	originDone := make(chan uint64, 1)
	go func() {
		started <- struct{}{}
		originDone <- f.service.LocalSeq(origin)
	}()
	snapshotDone := make(chan error, 1)
	go func() {
		started <- struct{}{}
		snapshotDone <- f.replication.Snapshot(context.Background(), &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}, &replicationSnapshotRecorder{})
	}()
	for range 5 {
		waitReceiptTest(t, "follower observer start", started)
	}
	select {
	case status := <-receiptDone:
		t.Fatalf("receipt status crossed follower WAL: %v", status)
	case status := <-storeDone:
		t.Fatalf("raw Store status crossed follower WAL: %v", status)
	case live := <-graphDone:
		t.Fatalf("graph read crossed follower WAL: %v", live)
	case seq := <-originDone:
		t.Fatalf("origin crossed follower WAL: %d", seq)
	case err := <-snapshotDone:
		t.Fatalf("Snapshot crossed follower WAL: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	if applies.Load() != 0 {
		t.Fatal("follower apply metric fired before the whole cut committed")
	}

	close(release)
	if err := waitReceiptTest(t, "follower apply", applyDone); err != nil {
		t.Fatal(err)
	}
	if status := waitReceiptTest(t, "follower receipt", receiptDone); status != mutationreceipt.Confirmed {
		t.Fatalf("receipt after follower commit = %v", status)
	}
	if status := waitReceiptTest(t, "follower Store", storeDone); status != mutationreceipt.Confirmed {
		t.Fatalf("Store after follower commit = %v", status)
	}
	if live := waitReceiptTest(t, "follower graph", graphDone); live {
		t.Fatal("graph after follower commit still contains edge")
	}
	if seq := waitReceiptTest(t, "follower origin", originDone); seq != 1 {
		t.Fatalf("origin after follower commit = %d", seq)
	}
	if err := waitReceiptTest(t, "follower Snapshot", snapshotDone); err != nil {
		t.Fatal(err)
	}
	if applies.Load() != 1 {
		t.Fatalf("follower apply metrics after commit = %d", applies.Load())
	}
}

func TestEdgeDeleteReceiptFollowerConvergesAndRecoversAboveCausalLimit(t *testing.T) {
	dir := t.TempDir()
	config := durableRuntimeTestConfig("")
	configure := config.ConfigureGraph
	config.ConfigureGraph = func(g *graphcache.GraphCache[string, *pb.Vertex]) error {
		g.SetCausalMetadataLimits(graphcache.CausalMetadataLimits{MaxEdgeEntries: 1})
		return configure(g)
	}
	runtime, service := openTarpReceiptTestRuntime(t, dir, config, true)
	f := receiptEdgeDeleteFixture{service: service, cache: runtime.graph, log: runtime.log, epoch: config.Receipt.Epoch, coordinator: service.receipts}
	now := time.Now()
	origin := hlc.NodeID{0x5d}
	firstStamp := now.Add(-time.Millisecond)
	first := &pb.Mutation{
		Origin: origin[:],
		Seq:    1,
		Hlc:    prototime.EncodeHLC(hlc.Timestamp{WallNs: firstStamp.UnixNano(), Logical: 1, NodeID: origin}),
		Op: &pb.MutationOp{Op: &pb.MutationOp_DeleteEdges{DeleteEdges: &pb.DeleteEdgesRequest{
			Edges: []*pb.EdgeKey{{Tail: "first", Head: "floor"}},
		}}},
		TombstoneExpiration: timestamppb.New(firstStamp.Add(30 * time.Minute)),
	}
	if err := f.service.ApplyMutation(context.Background(), first); err != nil {
		t.Fatalf("seed graph-only receipt follower capacity: %v", err)
	}
	if stats := f.cache.CausalMetadataStats(); stats.EdgeEntries != 1 || stats.EdgeOverLimit {
		t.Fatalf("seed causal metadata = %+v", stats)
	}

	secondKey := graphcache.EdgeKey[string]{Tail: "second", Head: "floor"}
	receipt := replicatedReceiptDelete(t, f, origin, 2, 0x71, []graphcache.EdgeKey[string]{secondKey},
		[]time.Time{now.Add(-time.Minute)}, []bool{false}, []bool{true},
		now, now.Add(30*time.Minute))
	if err := f.service.ApplyMutation(context.Background(), receipt); err != nil {
		t.Fatalf("receipt follower applied local causal admission limit: %v", err)
	}
	if stats := f.cache.CausalMetadataStats(); stats.EdgeEntries != 2 || !stats.EdgeOverLimit {
		t.Fatalf("receipt follower did not converge above local causal limit: %+v", stats)
	}
	reader, err := runtime.tarp.Pin()
	if err != nil {
		t.Fatal(err)
	}
	entry, err := reader.Read(f.log.RetainedEntries()[1])
	if err := errors.Join(err, reader.Close()); err != nil {
		t.Fatal(err)
	}
	effect, ok := entry.Op.(*edgeDeleteReceiptEnvelope)
	if !ok {
		t.Fatalf("over-limit receipt relay = %T", entry.Op)
	}
	expected := effect.Receipts
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	candidate, _ := openTarpReceiptTestRuntime(t, dir, config, false)
	if stats := candidate.graph.CausalMetadataStats(); stats.EdgeEntries != 2 || !stats.EdgeOverLimit {
		t.Fatalf("restarted causal metadata = %+v", stats)
	}
	if got := candidate.origins.LocalSeq(origin); got != 2 {
		t.Fatalf("restarted origin seq = %d, want 2", got)
	}
	for _, receipt := range expected {
		match, err := observeTestActiveReceipts(candidate, []mutationreceipt.ID{receipt.ID}, now)
		if err != nil || len(match) != 1 || match[0].Status != mutationreceipt.Confirmed || !sameReceiptWALDecision(match[0].Receipt, receipt) {
			t.Fatalf("durable receipt = %+v, err %v", match, err)
		}
	}
}

func TestStoredEdgeDeleteReceiptSurvivesInterruptedPublication(t *testing.T) {
	t.Run("ordered duplicate slots", func(t *testing.T) {
		checkStoredEdgeDeleteReceiptInterruption(t, 0)
	})
	t.Run("certified singleton with deferred Sources", func(t *testing.T) {
		checkStoredEdgeDeleteReceiptInterruption(t, 1)
	})
	t.Run("certified batch with deferred Sources", func(t *testing.T) {
		checkStoredEdgeDeleteReceiptInterruption(t, 2)
	})
}

func checkStoredEdgeDeleteReceiptInterruption(t *testing.T, deferredEdges int) {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	config := durableRuntimeTestConfig(dir)
	deferred := deferredEdges != 0
	if deferred {
		config.NamespaceFormat = keyspace.Version
		config.ConfigureGraph = func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
			graph.RetainDanglingEdgeHistory()
			graphcache.EnableStorageKeyPrefixIndex(graph)
			return nil
		}
	}
	config.BaselineCodec = &receiptBaselineTestCodec{}
	runtime, executor := openTarpReceiptTestRuntime(t, dir, config, true)
	pairs := []*pb.EdgeKey{{Tail: "tail", Head: "head"}}
	if deferredEdges == 2 {
		pairs = append(pairs, &pb.EdgeKey{Tail: "other-tail", Head: "other-head"})
	}
	put := &pb.PutEdgesRequest{}
	for _, pair := range pairs {
		put.Edges = append(put.Edges, &pb.Edge{Tail: pair.Tail, Head: pair.Head, Weight: 3})
	}
	if _, err := executor.Public().PutEdges(ctx, put); err != nil {
		t.Fatal(err)
	}
	keys, wantExisted := []*pb.EdgeKey{pairs[0], pairs[0]}, []bool{true, false}
	var previous *graphstore.ReadView
	var selectedKeys []graphstore.EdgeKey[string]
	var priorID graphstore.SourceID
	var retired uint64
	if deferred {
		const adds = 130
		req := &pb.AddEdgesRequest{}
		for index, pair := range pairs {
			for i := 1; i <= adds; i++ {
				req.Edges = append(req.Edges, &pb.Edge{Tail: pair.Tail, Head: pair.Head, Weight: 1})
				id := graphcache.ContribID{byte(i), byte(index)}
				req.ContribIds = append(req.ContribIds, id[:])
			}
		}
		if _, err := executor.Public().AddEdges(ctx, req); err != nil {
			t.Fatal(err)
		}
		if err := runtime.Close(); err != nil {
			t.Fatal(err)
		}
		runtime, executor = openCertifiedReceiptGraph(t, config)
		if !runtime.graph.UsesSettledUnprojectedEdgeHeaders() || runtime.graph.ResidentEdgeCount() != 0 {
			t.Fatal("certified fixture retained the Edge header in memory")
		}
		var err error
		previous, err = runtime.GraphStore().Read()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = previous.Close() })
		keys = pairs
		wantExisted = make([]bool, len(pairs))
		for index, pair := range pairs {
			selectedKeys = append(selectedKeys, graphstore.EdgeKey[string]{Tail: keyspace.DataPrefix + pair.Tail, Head: keyspace.DataPrefix + pair.Head})
			wantExisted[index] = true
		}
		priorID.ContribID = graphcache.ContribID{adds}
		retired = uint64((adds + 1) * len(pairs))
	}
	request := &pb.DeleteEdgesRequest{Edges: keys, ReceiptContext: publicReceiptContext(t, runtime, 0x65, len(keys))}
	// Keep the real Tarp WAL and interrupt only its in-memory ring publication.
	// At this point the graph, receipt and origin rows already share a commit.
	tip, _ := runtime.log.LastSeq()
	fault := errors.New("interrupted after graph commit")
	log, err := mutationlog.ResumeRetained(mutationlog.Options{
		Capacity: config.Log.Capacity,
		WAL:      runtime.tarp,
		Retained: interruptedRing{cause: fault, verifiedThrough: tip},
	}, tip, runtime.log.RetainedEntries())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()
	executor.log = log
	var interrupted any
	func() {
		defer func() { interrupted = recover() }()
		_, _ = executor.Public().DeleteEdges(ctx, request)
	}()
	if interrupted != fault || !executor.receiptCommitFaulted {
		t.Fatalf("interrupted receipt publication: %v, fenced=%t", interrupted, executor.receiptCommitFaulted)
	}
	if deferred {
		if obs := runtime.GraphStore().StorageObservation(); obs.GraphSourceRetirementPendingPairs != retired {
			t.Fatalf("interrupted commit did not publish Source debt: %+v", obs)
		}
		rows, err := diskRows()
		if err != nil {
			t.Fatal(err)
		}
		for index, key := range selectedKeys {
			priorID.ContribID[1] = byte(index)
			if source, found, err := rows.GetSelectedSource(ctx, previous, key, priorID); err != nil || !found || source.Weight != 1 {
				t.Fatalf("interrupted commit lost the prior selected Source for %+v: %+v/%t/%v", key, source, found, err)
			}
		}
		if err := previous.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	if deferred {
		runtime, executor = openCertifiedReceiptGraph(t, config)
		if obs := runtime.GraphStore().StorageObservation(); obs.GraphSourceRetirementPendingPairs != retired {
			t.Fatalf("reopened commit lost Source debt: %+v", obs)
		}
	} else {
		runtime, executor = openTarpReceiptTestRuntime(t, dir, config, false)
	}
	for _, pair := range pairs {
		if _, err := executor.Public().GetEdge(ctx, &pb.GetEdgeRequest{Tail: pair.Tail, Head: pair.Head}); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("recovery did not preserve Edge absence for %v: %v", pair, err)
		}
	}
	replay, err := executor.Public().DeleteEdges(ctx, request)
	if err != nil || replay.GetDeleted() != int32(len(pairs)) || !reflect.DeepEqual(replay.GetExisted(), wantExisted) {
		t.Fatalf("recovered original Delete result = %v, %v", replay, err)
	}
	if got, _ := runtime.log.LastSeq(); got != tip+1 {
		t.Fatalf("receipt replay advanced the recovered WAL from %d to %d", tip+1, got)
	}
}

func TestReceiptEdgeDeletePromotesSourcesWithExactOriginal(t *testing.T) {
	ctx := t.Context()
	runtime, service := openCertifiedReceiptOrdinaryAddRuntime(t)
	config := certifiedReceiptOrdinaryAddConfig(runtime.GraphStore().Directory())
	keys := []graphcache.EdgeKey[string]{{Tail: "a", Head: "b"}, {Tail: "x", Head: "y"}}
	const older = 130
	add := func(family byte, count int, weight float32) {
		t.Helper()
		batch := &pb.AddEdgesRequest{}
		for i, key := range keys {
			for j := range count {
				id := graphcache.ContribID{family, byte(i), byte(j)}
				batch.Edges = append(batch.Edges, &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: weight})
				batch.ContribIds = append(batch.ContribIds, id[:])
			}
		}
		if _, err := service.Public().AddEdges(ctx, batch); err != nil {
			t.Fatal(err)
		}
	}
	add(0x82, older, 1)
	stamp := runtime.clock.Now()
	stamp.NodeID = hlc.NodeID{0x83}
	add(0x84, 1, 7)

	issued := time.Unix(0, stamp.WallNs).Truncate(time.Millisecond).Add(-time.Second)
	call := receiptEdgeDeleteCall{Group: mutationreceipt.GroupID{0x85}}
	for i, key := range keys {
		id, err := mutationreceipt.NewID(runtime.receipt.epoch, issued, [24]byte{0x86, byte(i)})
		if err != nil {
			t.Fatal(err)
		}
		call.Items = append(call.Items, receiptEdgeDeleteItem{ID: id, Tail: keyspace.DataPrefix + key.Tail, Head: keyspace.DataPrefix + key.Head})
	}
	physical, intents, err := prepareEdgeDeleteReceiptCall(call, keyspace.Version)
	if err != nil {
		t.Fatal(err)
	}
	envelope := &edgeDeleteReceiptEnvelope{
		NamespaceFormat: keyspace.Version, Origin: stamp.NodeID, OriginSeq: 1, HLC: stamp,
		Epoch: runtime.receipt.epoch, PolicyFingerprint: runtime.receipt.store.PolicyFingerprint(),
		TombstoneExpiration: time.Unix(0, stamp.WallNs).Add(time.Hour), OriginalKeys: physical,
	}
	statusReq := &pb.GetReceiptStatusesRequest{}
	for i, intent := range intents {
		envelope.Accepted = append(envelope.Accepted, graphcache.IndexedEdgeDelete[string]{Index: i, Key: physical[i]})
		envelope.Receipts = append(envelope.Receipts, mutationreceipt.Receipt{
			Intent: intent, Result: []byte{byte(i)}, DeadlineMillis: issued.Add(runtime.receipt.policy.Retention).UnixMilli(),
		})
		statusReq.OperationIds = append(statusReq.OperationIds, intent.ID.Bytes())
	}
	wire, err := envelope.ReplicationMutation()
	if err != nil {
		t.Fatal(err)
	}
	before, _ := runtime.log.LastSeq()
	stages := 0
	stage := runtime.tarp.stage
	runtime.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
		keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		stages++
		if _, ok := writer.(*graphcache.EdgeDeleteTransaction[string, *pb.Vertex]); !ok {
			t.Fatalf("native Receipt Delete wrote through %T", writer)
		}
		if err := stage(ctx, gen, snap, batch, keys, writer); err != nil {
			return err
		}
		if stages == 1 {
			return sourceRetirementInputLimitForTest()
		}
		return nil
	}
	err = service.ApplyMutation(ctx, wire)
	runtime.tarp.stage = stage
	if err != nil || stages != 2 {
		t.Fatalf("promoted native Receipt Delete = %v, preparations %d", err, stages)
	}
	if got := runtime.GraphStore().StorageObservation().GraphSourceRetirementPendingPairs; got != uint64(len(keys)*(older+2)) {
		t.Fatalf("exact old retirement debt = %d", got)
	}
	checkSelected := func() {
		t.Helper()
		result, err := service.Public().GetReceiptStatuses(ctx, statusReq)
		if err != nil || len(result.GetStatuses()) != len(keys) {
			t.Fatalf("selected Original statuses = %v/%v", result, err)
		}
		for i, key := range keys {
			status := result.GetStatuses()[i]
			if status.GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
				!bytes.Equal(status.GetOperationId(), statusReq.OperationIds[i]) || status.GetReceipt().GetOriginalResult() == nil || status.GetReceipt().GetOriginalResult().GetDeleteEdgeExisted() != (i == 1) {
				t.Fatalf("receipt index %d changed: %v", i, status)
			}
			view, err := service.Public().GetEdge(ctx, &pb.GetEdgeRequest{Tail: key.Tail, Head: key.Head})
			if err != nil || view.GetEdge().GetWeight() != 7 {
				t.Fatalf("late Delete lost a newer Source for %v: %v/%v", key, view, err)
			}
		}
		if seq, _ := runtime.log.LastSeq(); seq != before+1 || requireCommittedOriginSequence(t, service, stamp.NodeID) != 1 {
			t.Fatalf("Receipt promotion advanced relay %d from %d", seq, before)
		}
	}
	checkSelected()
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	runtime, service = reopenCertifiedReceiptOrdinaryAddRuntime(t, config, len(keys))
	if err := service.ApplyMutation(ctx, wire); err != nil {
		t.Fatal(err)
	}
	checkSelected()
}
