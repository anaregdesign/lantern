package dataruntime

import (
	"bytes"
	"context"
	"reflect"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

func newActivatedReceiptService(
	t testing.TB,
	maxEntries int,
) (*ServingRuntime, *Executor, *Replication) {
	return newActivatedReceiptServiceWithLimits(t, maxEntries, 1<<20)
}

func newActivatedReceiptServiceWithLimits(
	t testing.TB,
	maxEntries int,
	maxBytes uint64,
) (*ServingRuntime, *Executor, *Replication) {
	t.Helper()
	config := durableRuntimeTestConfig(t.TempDir() + "/graph.db")
	config.Receipt.MaxEntries = maxEntries
	config.Receipt.MaxBytes = maxBytes
	return newActivatedReceiptServiceWithConfig(t, config)
}

func newActivatedReceiptServiceWithConfig(t testing.TB, config ReceiptDatabaseConfig) (*ServingRuntime, *Executor, *Replication) {
	t.Helper()
	runtime, err := OpenReceiptDatabase(t.Context(), config, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	primary := runtime.Executor().WithTombstoneTTL(time.Hour)
	replication := runtime.Replication()
	if err := runtime.CertifyInstallation(primary, replication); err != nil {
		t.Fatal(err)
	}
	if err := runtime.CertifyReceiptBackup(primary, replication); err != nil {
		t.Fatal(err)
	}
	if err := runtime.ActivatePublicReceipts(primary, replication); err != nil {
		t.Fatal(err)
	}
	return runtime, primary, replication
}

func receiptOperationID(
	t testing.TB,
	epoch mutationreceipt.Epoch,
	issued time.Time,
	seed byte,
) mutationreceipt.ID {
	t.Helper()
	id, err := mutationreceipt.NewID(epoch, issued, [24]byte{seed})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func commitReceiptForStatus(
	t testing.TB,
	store *mutationreceipt.Store,
	now time.Time,
	intent mutationreceipt.Intent,
	result byte,
) {
	t.Helper()
	tx, err := store.Begin(now)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()
	class, _, err := tx.Classify([]mutationreceipt.Intent{intent})
	if err != nil || class != mutationreceipt.Fresh {
		t.Fatalf("Classify = %v, %v", class, err)
	}
	if err := tx.Reserve([][]byte{{result}}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Stage(); err != nil {
		t.Fatal(err)
	}
	tx.Commit()
}

func TestReceiptReadSurfaceDisabled(t *testing.T) {
	svc := NewExecutor(nil)
	id := validReceiptOperationIDForTest(t, 0x01)
	capability, err := svc.GetReceiptCapability(context.Background(), &pb.GetReceiptCapabilityRequest{})
	if err != nil || capability.GetEnabled() || capability.GetPolicy() != nil ||
		capability.GetEndpoint() != nil || len(capability.GetSupportedMutations()) != 0 {
		t.Fatalf("disabled capability = (%v, %v)", capability, err)
	}
	if _, err := svc.GetReceiptStatus(context.Background(), &pb.GetReceiptStatusRequest{
		OperationId: id,
	}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("singular disabled status = %v, want FailedPrecondition", err)
	}
	if _, err := svc.GetReceiptStatuses(context.Background(), &pb.GetReceiptStatusesRequest{
		OperationIds: [][]byte{id},
	}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("plural disabled status = %v, want FailedPrecondition", err)
	}
	oversized := make([][]byte, MaxReceiptStatusBatchSize+1)
	for i := range oversized {
		oversized[i] = id
	}
	if _, err := svc.GetReceiptStatuses(context.Background(), &pb.GetReceiptStatusesRequest{
		OperationIds: oversized,
	}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("oversized disabled status = %v, want InvalidArgument", err)
	}
}

// newDurableReceiptStatusFixture installs retired evidence before committing a
// new active receipt through the public mutation path.
func newDurableReceiptStatusFixture(t *testing.T) (*ServingRuntime, *Executor, mutationreceipt.ID, mutationreceipt.ID) {
	t.Helper()
	return newDurableReceiptStatusFixtureWithResource(t, mutationreceipt.ResourceIdentity{})
}

func newDurableReceiptStatusFixtureWithResource(t *testing.T, resource mutationreceipt.ResourceIdentity) (*ServingRuntime, *Executor, mutationreceipt.ID, mutationreceipt.ID) {
	t.Helper()
	config := durableRuntimeTestConfig(t.TempDir() + "/graph.db")
	config.Receipt.MaxEntries = 8
	config.Receipt.MaxBytes = uint64(max(1<<20, len(resource.Key)+len(resource.Head)+1024))
	config.Now = time.Now().Add(-time.Minute).Truncate(time.Millisecond)
	config.Receipt.ClockHighWater = config.Now
	image := newReceiptBaselineTestImage(t, config)
	highWater := image.capture.Receipts.ClockHighWaterMillis
	oldConfig := mutationreceipt.Config{
		Epoch: mutationreceipt.Epoch{0x55}, Retention: 2 * time.Hour,
		MaxEntries: 8, MaxBytes: config.Receipt.MaxBytes, ClockHighWater: time.UnixMilli(highWater),
	}
	oldStore, err := mutationreceipt.New(oldConfig)
	if err != nil {
		t.Fatal(err)
	}
	retiredID := receiptOperationID(t, oldConfig.Epoch, config.Now, 0x44)
	commitReceiptForStatus(t, oldStore, config.Now, mutationreceipt.Intent{
		ID: retiredID, Group: mutationreceipt.GroupID{0x32}, Count: 1,
		Kind: mutationreceipt.DeleteEdge, Digest: mutationreceipt.IntentDigest([]byte("retired")), Resource: resource,
	}, 1)
	oldState, err := oldStore.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	setReceiptBaselineTestRetired(&image, mutationreceipt.RetiredCatalogSnapshot{
		Version: 1, ClockHighWaterMillis: highWater,
		Epochs: []mutationreceipt.RetiredEpochSnapshot{{
			Policy: mutationreceipt.RetiredEpochPolicy{
				Epoch: oldConfig.Epoch, Retention: oldConfig.Retention,
				MaxEntries: oldConfig.MaxEntries, MaxBytes: oldConfig.MaxBytes,
			},
			State: oldState,
		}},
	})
	config.BaselineCodec = image.codec
	runtime, svc, _ := newActivatedReceiptServiceWithConfig(t, config)
	if err := svc.InstallReceiptBaseline(t.Context(), image.capture); err != nil {
		t.Fatal(err)
	}
	ctx := publicReceiptContext(t, runtime, 0x41, 1)
	if _, err := svc.DeleteEdges(t.Context(), &pb.DeleteEdgesRequest{
		Edges: []*pb.EdgeKey{{Tail: "never-existed", Head: "edge"}}, ReceiptContext: ctx,
	}); err != nil {
		t.Fatal(err)
	}
	confirmedID, err := mutationreceipt.DecodeID(ctx.GetOperationIds()[0])
	if err != nil {
		t.Fatal(err)
	}
	return runtime, svc, confirmedID, retiredID
}

func TestReceiptReadSurfaceTriStateAndAlignment(t *testing.T) {
	runtime, svc, confirmedID, retiredID := newDurableReceiptStatusFixture(t)
	now := time.Now().Add(-time.Second)
	epoch := runtime.receipt.epoch
	unobservedID := receiptOperationID(t, epoch, now, 0x42)
	expiredID := receiptOperationID(t, epoch, now.Add(-2*time.Hour), 0x43)

	capability, err := svc.GetReceiptCapability(context.Background(), &pb.GetReceiptCapabilityRequest{})
	nodeID := runtime.clock.NodeID()
	if err != nil || !capability.GetEnabled() ||
		!bytes.Equal(capability.GetPolicy().GetDeploymentEpoch(), epoch[:]) ||
		!bytes.Equal(capability.GetEndpoint().GetNodeId(), nodeID[:]) ||
		len(capability.GetEndpoint().GetGeneration()) != 16 ||
		capability.GetServerNowUnixMs() == 0 ||
		!reflect.DeepEqual(capability.GetSupportedMutations(), []pb.ReceiptMutationKind{
			pb.ReceiptMutationKind_RECEIPT_MUTATION_KIND_PUT_VERTEX,
			pb.ReceiptMutationKind_RECEIPT_MUTATION_KIND_DELETE_VERTEX,
			pb.ReceiptMutationKind_RECEIPT_MUTATION_KIND_DELETE_EDGE,
			pb.ReceiptMutationKind_RECEIPT_MUTATION_KIND_ADD_EDGE,
			pb.ReceiptMutationKind_RECEIPT_MUTATION_KIND_DELETE_EDGE_CONTRIBUTION,
			pb.ReceiptMutationKind_RECEIPT_MUTATION_KIND_CREATE_EDGE,
		}) {
		t.Fatalf("capability = %+v, %v", capability, err)
	}

	response, err := svc.GetReceiptStatuses(context.Background(), &pb.GetReceiptStatusesRequest{
		OperationIds: [][]byte{
			unobservedID.Bytes(),
			confirmedID.Bytes(),
			expiredID.Bytes(),
			retiredID.Bytes(),
			confirmedID.Bytes(),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	statuses := response.GetStatuses()
	if len(statuses) != 5 ||
		statuses[0].GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_NOT_YET_OBSERVED ||
		statuses[0].GetReceipt() != nil ||
		statuses[1].GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
		statuses[1].GetReceipt().GetOriginalResult().GetDeleteEdgeExisted() ||
		statuses[2].GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_NO_LONGER_PROVABLE ||
		statuses[2].GetReceipt() != nil ||
		statuses[3].GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
		!statuses[3].GetReceipt().GetOriginalResult().GetDeleteEdgeExisted() ||
		!bytes.Equal(statuses[4].GetOperationId(), confirmedID.Bytes()) {
		t.Fatalf("aligned tri-state response = %+v", statuses)
	}
	if got := runtime.ReceiptStats().NoLongerProvableLookups; got != 1 {
		t.Fatalf("no-longer-provable status count = %d, want 1", got)
	}

	// The retired epoch's longer retention survives the active epoch's
	// cutoff, then expires at the original durable deadline.
	deadline := time.UnixMilli(int64(statuses[3].GetReceipt().GetDeadlineUnixMs()))
	for _, sample := range []struct {
		clock time.Time
		state pb.MutationReceiptState
	}{
		{clock: deadline.Add(-time.Second), state: pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED},
		{clock: deadline, state: pb.MutationReceiptState_MUTATION_RECEIPT_STATE_NO_LONGER_PROVABLE},
	} {
		if err := svc.withCommittedView(func() error {
			_, _, err := runtime.receipt.store.ObserveMany(nil, sample.clock)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		response, err := svc.GetReceiptStatus(t.Context(), &pb.GetReceiptStatusRequest{OperationId: retiredID.Bytes()})
		if err != nil || response.GetStatus().GetState() != sample.state {
			t.Fatalf("retired status at %v = %v, %v, want %v", sample.clock, response, err, sample.state)
		}
	}
}

func TestReceiptStatusProtoRendersCanonicalMutationResults(t *testing.T) {
	id := receiptOperationID(t, mutationreceipt.Epoch{0x46}, time.Now(), 0x47)
	base := mutationreceipt.Receipt{
		Intent: mutationreceipt.Intent{
			ID: id, Group: mutationreceipt.GroupID{0x48}, Count: 1,
			Digest: mutationreceipt.IntentDigest([]byte("status-result")),
		},
		DeadlineMillis: time.Now().Add(time.Hour).UnixMilli(),
	}
	tests := []struct {
		name   string
		kind   mutationreceipt.Kind
		result byte
		check  func(*pb.ReceiptResult) bool
	}{
		{
			name: "vertex put", kind: mutationreceipt.PutVertex,
			result: byte(pb.PutOutcome_PUT_OUTCOME_SUPERSEDED),
			check: func(result *pb.ReceiptResult) bool {
				return result.GetPutVertexOutcome() == pb.PutOutcome_PUT_OUTCOME_SUPERSEDED
			},
		},
		{
			name: "vertex delete", kind: mutationreceipt.DeleteVertex, result: 1,
			check: func(result *pb.ReceiptResult) bool {
				return result.GetDeleteVertexExisted()
			},
		},
		{
			name: "edge delete", kind: mutationreceipt.DeleteEdge, result: 0,
			check: func(result *pb.ReceiptResult) bool {
				_, ok := result.GetResult().(*pb.ReceiptResult_DeleteEdgeExisted)
				return ok && !result.GetDeleteEdgeExisted()
			},
		},
		{
			name: "contribution delete present false", kind: mutationreceipt.DeleteEdgeContribution, result: 0,
			check: func(result *pb.ReceiptResult) bool {
				_, ok := result.GetResult().(*pb.ReceiptResult_DeleteEdgeContributionExisted)
				return ok && !result.GetDeleteEdgeContributionExisted()
			},
		},
		{
			name: "contribution delete true", kind: mutationreceipt.DeleteEdgeContribution, result: 1,
			check: func(result *pb.ReceiptResult) bool {
				_, ok := result.GetResult().(*pb.ReceiptResult_DeleteEdgeContributionExisted)
				return ok && result.GetDeleteEdgeContributionExisted()
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			receipt := base
			receipt.Kind = tc.kind
			receipt.Result = []byte{tc.result}
			status, err := receiptStatusProto(id, mutationreceipt.Observation{
				Status:  mutationreceipt.Confirmed,
				Receipt: receipt,
			})
			if err != nil {
				t.Fatal(err)
			}
			if status.GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
				status.GetReceipt() == nil || !tc.check(status.GetReceipt().GetOriginalResult()) {
				t.Fatalf("rendered status = %+v", status)
			}
		})
	}
}

func TestReceiptReadSurfaceMalformedAndFaulted(t *testing.T) {
	runtime, svc, _ := newActivatedReceiptService(t, 8)
	if _, err := svc.GetReceiptStatuses(context.Background(), &pb.GetReceiptStatusesRequest{
		OperationIds: [][]byte{validReceiptOperationIDForTest(t, 1), {1}},
	}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("malformed plural status = %v, want InvalidArgument", err)
	}

	svc.replicationCutMu.Lock()
	svc.markReceiptCommitFaultLocked()
	svc.replicationCutMu.Unlock()
	capability, err := svc.GetReceiptCapability(context.Background(), &pb.GetReceiptCapabilityRequest{})
	if err != nil || capability.GetEnabled() || capability.GetPolicy() != nil ||
		capability.GetEndpoint() != nil {
		t.Fatalf("faulted capability = %+v, %v", capability, err)
	}
	id := receiptOperationID(t, runtime.receipt.epoch, time.Now(), 0x51)
	if _, err := svc.GetReceiptStatus(context.Background(), &pb.GetReceiptStatusRequest{
		OperationId: id.Bytes(),
	}); connect.CodeOf(err) != connect.CodeInternal {
		t.Fatalf("faulted status = %v, want Internal", err)
	}
}

func TestReceiptReadSurfaceRejectsFutureIDsBeforeAnyEpochLookup(t *testing.T) {
	runtime, svc, activeID, retiredID := newDurableReceiptStatusFixture(t)
	retiredEpoch, err := retiredID.Epoch()
	if err != nil {
		t.Fatal(err)
	}

	before, err := captureTestActiveReceipts(runtime)
	if err != nil {
		t.Fatal(err)
	}
	future := time.UnixMilli(before.ClockHighWaterMillis).Add(10 * time.Minute)
	tests := []struct {
		name  string
		epoch mutationreceipt.Epoch
	}{
		{name: "active epoch", epoch: runtime.receipt.epoch},
		{name: "retired epoch", epoch: retiredEpoch},
		{name: "unknown epoch", epoch: mutationreceipt.Epoch{0x7f}},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			futureID := receiptOperationID(t, tc.epoch, future, byte(0x80+i))
			if _, err := svc.GetReceiptStatuses(context.Background(), &pb.GetReceiptStatusesRequest{
				OperationIds: [][]byte{activeID.Bytes(), futureID.Bytes()},
			}); connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Fatalf("mixed future status = %v, want InvalidArgument", err)
			}
			after, err := captureTestActiveReceipts(runtime)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(after, before) {
				t.Fatalf("rejected future ID changed active evidence:\nbefore=%+v\nafter=%+v", before, after)
			}
		})
	}

	unobservedID := receiptOperationID(t, runtime.receipt.epoch, time.Now(), 0x91)
	response, err := svc.GetReceiptStatuses(context.Background(), &pb.GetReceiptStatusesRequest{
		OperationIds: [][]byte{activeID.Bytes(), unobservedID.Bytes()},
	})
	if err != nil {
		t.Fatal(err)
	}
	if statuses := response.GetStatuses(); len(statuses) != 2 ||
		statuses[0].GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
		statuses[1].GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_NOT_YET_OBSERVED {
		t.Fatalf("active epoch observations changed = %+v", statuses)
	}
}

func TestReceiptReadSurfaceCancellation(t *testing.T) {
	svc := NewExecutor(nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := svc.GetReceiptCapability(ctx, &pb.GetReceiptCapabilityRequest{}); connect.CodeOf(err) != connect.CodeCanceled {
		t.Fatalf("canceled capability = %v, want Canceled", err)
	}
	if _, err := svc.GetReceiptStatuses(ctx, &pb.GetReceiptStatusesRequest{}); connect.CodeOf(err) != connect.CodeCanceled {
		t.Fatalf("canceled status = %v, want Canceled", err)
	}
}

func BenchmarkReceiptStatusLookup(b *testing.B) {
	for _, family := range []string{"vertex_put", "vertex_delete", "edge_delete", "edge_add"} {
		b.Run(family, func(b *testing.B) {
			runtime, svc, _ := newActivatedReceiptService(b, 32)
			ctx := context.Background()
			receiptContext := receiptBenchmarkContext(b, runtime, time.Now().Add(-time.Second), 0)
			var err error
			switch family {
			case "vertex_put":
				_, err = svc.PutVertex(ctx, &pb.PutVertexRequest{
					Vertex: &pb.Vertex{
						Key: "benchmark-lookup-put", Value: &pb.Vertex_String_{String_: "value"},
					},
					IfAbsent: true, ReceiptContext: receiptContext,
				})
			case "vertex_delete":
				_, err = svc.DeleteVertex(ctx, &pb.DeleteVertexRequest{
					Key: "benchmark-lookup-absent-vertex", ReceiptContext: receiptContext,
				})
			case "edge_delete":
				_, err = svc.DeleteEdge(ctx, &pb.DeleteEdgeRequest{
					Tail: "benchmark-lookup-absent-tail", Head: "head",
					ReceiptContext: receiptContext,
				})
			case "edge_add":
				_, err = svc.AddEdge(ctx, &pb.AddEdgeRequest{
					Edge: &pb.Edge{
						Tail: "benchmark-lookup-add", Head: "head", Weight: 1.25,
					},
					ContribId:      bytes.Repeat([]byte{0x42}, 24),
					ReceiptContext: receiptContext,
				})
			}
			if err != nil {
				b.Fatalf("prepare %s receipt: %v", family, err)
			}
			request := &pb.GetReceiptStatusRequest{
				OperationId: receiptContext.GetOperationIds()[0],
			}
			first, err := svc.GetReceiptStatus(ctx, request)
			if err != nil || first.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
				first.GetStatus().GetReceipt().GetOriginalResult().GetResult() == nil {
				b.Fatalf("prepare %s confirmed status = %+v, %v", family, first, err)
			}

			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				response, err := svc.GetReceiptStatus(ctx, request)
				if err != nil ||
					response.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED {
					b.Fatalf("GetReceiptStatus() = %+v, %v", response, err)
				}
			}
		})
	}
}
