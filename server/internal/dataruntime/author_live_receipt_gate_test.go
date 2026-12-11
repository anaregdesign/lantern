package dataruntime_test

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/backup"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/replicationstatus"
	"github.com/anaregdesign/lantern/server/replication"
	"google.golang.org/protobuf/proto"
)

func TestEnrolledReceiptNativeSnapshotRecoversRetainedGap(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	policy := mutationreceipt.Config{Epoch: mutationreceipt.Epoch{7}, Retention: time.Hour, MaxEntries: 32, MaxBytes: 1 << 20}
	donor, receiver, _ := startEnrolledGraphCohort(t, ctx, &policy)
	donorExec, receiverExec := donor.runtime.Executor(), receiver.runtime.Executor()
	donorPublic, receiverPublic := donorExec.Public(), receiverExec.Public()

	// Give the donor the exact receiver-local floor before retaining a gap
	// for the donor's own history. The receiver keeps custody of its Original.
	localDelivered := make(chan error, 1)
	stopSeed := startEnrolledGraphPump(t, ctx, receiver, donor, &enrolledGraphApply{
		Executor: donorExec,
		apply: func(ctx context.Context, mutation *pb.Mutation) error {
			err := donorExec.ApplyMutation(ctx, mutation)
			select {
			case localDelivered <- err:
			default:
			}
			return err
		},
	}, pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT)
	const localKey, localValue = "snapshot-receiver-local", "owned by receiver"
	if _, err := receiverPublic.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
		Key: localKey, Value: &pb.Vertex_String_{String_: localValue},
	}}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-localDelivered:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("donor missed the receiver's initial local Original")
	}
	stopSeed()
	before, err := receiver.custody.State()
	if err != nil || before.Acknowledged.Origin.LastSeq != 1 || before.Acknowledged.Original == ([32]byte{}) {
		t.Fatalf("receiver initial local Original: %v, %v", before.Acknowledged.Origin, err)
	}
	beforeEndpoint, err := receiverPublic.GetReceiptCapability(ctx, &pb.GetReceiptCapabilityRequest{})
	if err != nil || !beforeEndpoint.GetEnabled() {
		t.Fatalf("receiver initial Receipt capability: %v, %v", beforeEndpoint, err)
	}

	donorEndpoint, err := donorPublic.GetReceiptCapability(ctx, &pb.GetReceiptCapabilityRequest{})
	if err != nil || !donorEndpoint.GetEnabled() {
		t.Fatalf("donor initial Receipt capability: %v, %v", donorEndpoint, err)
	}
	operation, err := mutationreceipt.NewID(policy.Epoch, time.Now().Add(-time.Second), [24]byte{12})
	if err != nil {
		t.Fatal(err)
	}
	const remoteKey, remoteValue = "snapshot-donor-receipt", "exact accepted Receipt result"
	group := [16]byte{17}
	put, err := donorPublic.PutVertices(ctx, &pb.PutVerticesRequest{
		Vertices: []*pb.Vertex{{Key: remoteKey, Value: &pb.Vertex_String_{String_: remoteValue}}},
		ReceiptContext: &pb.MutationReceiptContext{
			OperationIds: [][]byte{operation.Bytes()}, LogicalCallId: group[:], Endpoint: donorEndpoint.GetEndpoint(),
		},
	})
	if err != nil || len(put.GetOutcomes()) != 1 || put.GetOutcomes()[0] != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		t.Fatalf("donor Receipt Put: %v, %v", put, err)
	}
	for i := range 12 {
		if _, err := donorPublic.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
			Key: fmt.Sprintf("snapshot-gap-%02d", i), Value: &pb.Vertex_Int64{Int64: int64(i)},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	statusRequest := &pb.GetReceiptStatusRequest{OperationId: operation.Bytes()}
	original, err := donorPublic.GetReceiptStatus(ctx, statusRequest)
	if err != nil || original.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
		original.GetStatus().GetReceipt().GetOriginalResult() == nil {
		t.Fatalf("donor exact Receipt status: %v, %v", original, err)
	}
	stream, err := graphv1connect.NewLanternReplicationServiceClient(receiver.client, donor.member.Origin).
		Subscribe(ctx, connect.NewRequest(&pb.SubscribeRequest{
			NamespaceFormat: keyspace.Version, FromLocalSeq: 2, AcceptReceiptEnvelopes: true,
		}))
	if err == nil {
		if stream.Receive() {
			_ = stream.Close()
			t.Fatal("donor still retained the Receipt Original at the initial Relay position")
		}
		err = stream.Err()
		_ = stream.Close()
	}
	if missing, classifyErr := replicationstatus.IsRetainedHistoryMissing(err); !missing || classifyErr != nil {
		t.Fatalf("donor did not prove a retained history gap over native TLS: %v, %v", err, classifyErr)
	}

	transport, err := replication.NewVerifiedPeerTransportWithMutationLimit(receiver.client, func(origin string) bool {
		return origin == donor.member.Origin
	}, enrolledGraphSendLimit)
	if err != nil {
		t.Fatal(err)
	}
	const maxGraphFrames = 64
	store := receiver.runtime.GraphStore()
	collector, err := backup.NewReceiptSnapshotCollector(backup.ReceiptSnapshotCollectorConfig{
		TempDir: t.TempDir(), ExpectedNamespaceFormat: keyspace.Version, ExpectedPolicy: policy, DefaultTTL: time.Hour,
		Limits: backup.ReceiptSnapshotCollectorLimits{
			MaxFrameBytes: enrolledGraphSendLimit, MaxFrames: 2 + 2*uint64(policy.MaxEntries) + maxGraphFrames,
			MaxTransportBytes: 4 << 20, MaxCanonicalSpoolBytes: 4 << 20, MaxActiveReceipts: uint64(policy.MaxEntries),
			MaxRetiredEpochs: uint64(policy.MaxEntries), MaxRetiredReceipts: uint64(policy.MaxEntries), MaxOrigins: 8, MaxGraphFrames: maxGraphFrames,
		},
		ExpectedRetiredConfig:  mutationreceipt.RetiredCatalogConfig{ActiveEpoch: policy.Epoch, MaxEntries: policy.MaxEntries, MaxBytes: uint64(policy.MaxBytes)},
		VerifyRelationshipKeys: store.VerifyOrderedScratchKeys,
	})
	if err != nil {
		t.Fatal(err)
	}
	installer, err := backup.NewReceiptSnapshotInstaller(collector, receiverExec, nil)
	if err != nil {
		t.Fatal(err)
	}
	caughtUp := &receiptSnapshotCaughtUp{done: make(chan struct{}, 1)}
	driver := replication.NewAntiEntropy(replication.AntiEntropyConfig{
		NodeID: receiver.identity.Origin, Peers: []string{donor.member.Origin}, Interval: 100 * time.Millisecond,
		PeerTransport: transport, NamespaceFormat: keyspace.Version, SubscribeTimeout: 4 * time.Second, Metrics: caughtUp,
	}, receiverExec, receiverExec, replication.NewPeerSnapshotReceiverWithLiveCoverage(installer, receiver.runtime.LiveSnapshotCoverage()))
	runCtx, stopDriver := context.WithCancel(ctx)
	stopped := make(chan error, 1)
	go func() { stopped <- driver.Run(runCtx) }()
	t.Cleanup(func() {
		stopDriver()
		select {
		case err := <-stopped:
			if err != nil {
				t.Errorf("anti-entropy driver failed: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Error("anti-entropy driver did not stop")
		}
	})
	select {
	case <-caughtUp.done:
		stopDriver()
	case <-ctx.Done():
		t.Fatal("anti-entropy did not select the signed Receipt Snapshot and claim its native tail")
	}

	after, err := receiver.custody.State()
	if err != nil || after.Phase != authorcustody.Active || after.Epoch != before.Epoch || after.Recovery != nil ||
		after.Acknowledged.Generation <= before.Acknowledged.Generation || after.Acknowledged.LocalSeq != before.Acknowledged.LocalSeq+1 ||
		after.Acknowledged.Origin != before.Acknowledged.Origin || after.Acknowledged.Original != before.Acknowledged.Original ||
		after.Acknowledged.Clock.Less(before.Acknowledged.Clock) || after.Acknowledged.Receipt.Epoch != policy.Epoch {
		t.Fatalf("Receipt Snapshot changed local authority: before %v, after %v, error %v", before.Acknowledged, after.Acknowledged, err)
	}
	endpoint, err := receiverPublic.GetReceiptCapability(ctx, &pb.GetReceiptCapabilityRequest{})
	if err != nil || !endpoint.GetEnabled() || !proto.Equal(endpoint.GetPolicy(), beforeEndpoint.GetPolicy()) ||
		!bytes.Equal(endpoint.GetEndpoint().GetNodeId(), beforeEndpoint.GetEndpoint().GetNodeId()) ||
		bytes.Equal(endpoint.GetEndpoint().GetGeneration(), beforeEndpoint.GetEndpoint().GetGeneration()) ||
		!bytes.Equal(endpoint.GetEndpoint().GetGeneration(), after.Acknowledged.Receipt.Generation[:]) {
		t.Fatalf("Receipt capability did not rotate the receiver's endpoint: %v, %v", endpoint, err)
	}
	confirmed, err := receiverPublic.GetReceiptStatus(ctx, statusRequest)
	if err != nil || !proto.Equal(confirmed.GetStatus(), original.GetStatus()) {
		t.Fatalf("Receipt Snapshot lost the exact authoritative result: %v, %v", confirmed, err)
	}
	for key, want := range map[string]string{localKey: localValue, remoteKey: remoteValue} {
		vertex, err := receiverPublic.GetVertex(ctx, &pb.GetVertexRequest{Key: key})
		if err != nil || vertex.GetVertex().GetString_() != want {
			t.Fatalf("receiver Graph %s: %v, %v", key, vertex, err)
		}
	}
	if _, err := receiverPublic.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "snapshot-receiver-next"}}); err != nil {
		t.Fatalf("receiver could not continue its local Original sequence: %v", err)
	}
	continued, err := receiver.custody.State()
	if err != nil || continued.Epoch != before.Epoch || continued.Acknowledged.Origin.LastSeq != after.Acknowledged.Origin.LastSeq+1 ||
		!after.Acknowledged.Origin.LastHLC.Less(continued.Acknowledged.Origin.LastHLC) {
		t.Fatalf("receiver did not acknowledge its next local Original: %v, %v", continued.Acknowledged.Origin, err)
	}
}

type receiptSnapshotCaughtUp struct{ done chan struct{} }

func (m *receiptSnapshotCaughtUp) OnAntiEntropyCaughtUp(string, string, uint64) {
	select {
	case m.done <- struct{}{}:
	default:
	}
}

func (*receiptSnapshotCaughtUp) OnAntiEntropyCycle()                        {}
func (*receiptSnapshotCaughtUp) OnAntiEntropyTick(string)                   {}
func (*receiptSnapshotCaughtUp) OnAntiEntropyBehind(string, string, uint64) {}
func (*receiptSnapshotCaughtUp) OnAntiEntropyError(string, string)          {}
func (*receiptSnapshotCaughtUp) OnSearchConfig(string, bool)                {}
