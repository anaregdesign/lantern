package dataruntime_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/backup"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/replicationstatus"
	"github.com/anaregdesign/lantern/server/replication"
	"github.com/anaregdesign/tarp"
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
	installer := newEnrolledReceiptSnapshotInstaller(t, receiver, policy, t.TempDir())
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

func TestEnrolledReceiptSnapshotPhysicalMarkerENOSPC(t *testing.T) {
	workspace, exhaust := dataruntime.PhysicalENOSPCWorkspace(t)
	ctx, cancel := context.WithTimeout(t.Context(), 55*time.Second)
	defer cancel()
	policy := mutationreceipt.Config{Epoch: mutationreceipt.Epoch{8}, Retention: time.Hour, MaxEntries: 32, MaxBytes: 1 << 20}
	donor, receiver, coverage := startEnrolledGraphCohortWithReceiverPath(t, ctx, &policy, filepath.Join(workspace, "receiver"))
	budget := scratch.NewVolumeBudget(32 << 20)
	if err := receiver.db.SetVolumeBudget(budget); err != nil {
		t.Fatal(err)
	}
	spool := t.TempDir()
	donorExec := donor.runtime.Executor()
	localDelivered := make(chan error, 1)
	stopSeed := startEnrolledGraphPump(t, ctx, receiver, donor, &enrolledGraphApply{
		Executor: donorExec,
		apply: func(ctx context.Context, original *pb.Mutation) error {
			err := donorExec.ApplyMutation(ctx, original)
			select {
			case localDelivered <- err:
			default:
			}
			return err
		},
	}, pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT)
	localRequest, localStatus := putEnrolledSnapshotReceipt(t, ctx, receiver, policy, 1, "before-pressure")
	select {
	case err := <-localDelivered:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("donor did not receive the signed receiver-local Receipt")
	}
	stopSeed()
	endpoint, err := receiver.runtime.Executor().Public().GetReceiptCapability(ctx, &pb.GetReceiptCapabilityRequest{})
	if err != nil || !endpoint.GetEnabled() {
		t.Fatalf("selected Receipt endpoint: %v, %v", endpoint, err)
	}
	remoteRequest, remoteStatus := putEnrolledSnapshotReceipt(t, ctx, donor, policy, 2, "after-retry")
	for i := range 12 {
		if _, err := donorExec.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
			Key: fmt.Sprintf("marker-gap-%02d", i), Value: &pb.Vertex_Int64{Int64: int64(i)},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	donorState, err := donor.custody.State()
	if err != nil || donorState.Acknowledged.LocalSeq != 14 {
		t.Fatalf("donor did not retain the intended cut: %v, %v", donorState.Acknowledged, err)
	}
	before, err := receiver.custody.State()
	if err != nil || before.Acknowledged.Origin.LastSeq != 1 || before.Acknowledged.Original == ([32]byte{}) {
		t.Fatalf("receiver did not acknowledge its local Original: %v, %v", before.Acknowledged, err)
	}
	beforeCoverage, err := dataruntime.ReadAuthorCoverageSelection(ctx, receiver.db)
	if err != nil {
		t.Fatal(err)
	}
	predecessor, err := receiver.db.ReadForQuery()
	if err != nil {
		t.Fatal(err)
	}
	defer predecessor.Close()
	selected, err := dataruntime.ReadAuthorCustodyCut(ctx, predecessor, keyspace.Version, true)
	if err != nil || selected.LocalSeq != 1 || selected.Receipt.Count != 1 || selected.Original != before.Acknowledged.Original ||
		!bytes.Equal(selected.Receipt.Generation[:], endpoint.GetEndpoint().GetGeneration()) ||
		selected.Receipt.HighWaterMillis != int64(endpoint.GetServerNowUnixMs()) {
		t.Fatalf("selected predecessor differs from the admitted Receipt: %v, %v", selected, err)
	}
	localRow, err := dataruntime.ReceiptRowAtTestCut(ctx, predecessor, localRequest.GetOperationId())
	if err != nil || len(localRow) == 0 {
		t.Fatalf("predecessor lacks the exact local Receipt: %v", err)
	}
	readCurrent := func() []byte {
		t.Helper()
		value, err := os.ReadFile(filepath.Join(receiver.graphPath, "CURRENT"))
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	assertCustodyUnchanged := func() {
		t.Helper()
		state, err := receiver.custody.State()
		if err != nil || state.Revision != before.Revision || state.Epoch != before.Epoch || state.Acknowledged != before.Acknowledged ||
			state.Phase != authorcustody.Active || state.Pending != nil || state.Recovery != nil || state.Selection != nil {
			t.Fatalf("refused marker changed independent custody: %v, %v", state, err)
		}
	}
	assertSpoolReturned := func() {
		t.Helper()
		entries, err := os.ReadDir(spool)
		if err != nil || len(entries) != 0 || budget.Observe() != (scratch.VolumeObservation{}) {
			t.Fatalf("Receipt Snapshot retained spool or volume credits: %v, %+v, %v", entries, budget.Observe(), err)
		}
	}

	refusalCtx, stopRefusalDeadline := context.WithTimeout(ctx, 12*time.Second)
	defer stopRefusalDeadline()
	hidden, continueMarker := make(chan struct{}, 1), make(chan struct{})
	restoreHook := dataruntime.PauseReceiptBaselineBeforeFinalCut(receiver.runtime, func() error {
		hidden <- struct{}{}
		select {
		case <-continueMarker:
			return nil
		case <-refusalCtx.Done():
			return refusalCtx.Err()
		}
	})
	failed, stopRefusal := startPhysicalReceiptSnapshotPump(t, refusalCtx, donor, receiver, policy, spool)
	select {
	case <-hidden:
	case result := <-failed.attempts:
		t.Fatalf("signed Snapshot refused before its fully staged marker: %v", result.err)
	case <-refusalCtx.Done():
		t.Fatal("signed Snapshot did not finish detached staging")
	}
	if got := receiver.db.StorageObservation(); got.GraphSnapshotGenerationReservations != 1 {
		t.Fatalf("Receipt baseline had no hidden generation before final cut: %+v", got)
	}
	physicalBefore := readCurrent()
	release := exhaust()
	close(continueMarker)
	refused := failed.await(t, refusalCtx)
	stopRefusal()
	restoreHook()
	var abort *mutationlog.DefiniteWALAbort
	var failure *tarp.OpError
	if !errors.Is(refused.err, syscall.ENOSPC) || !errors.As(refused.err, &abort) || !errors.As(refused.err, &failure) ||
		failure.Operation != "apply" || failure.Phase != "data.write" || failure.Outcome != tarp.NotApplied || refused.result.Header != nil ||
		refused.cut.Proof == ([32]byte{}) || refused.cut.Generation != donorState.Acknowledged.Generation || refused.cut.Revision != donorState.Acknowledged.Revision ||
		refused.coverage != receiver.runtime.LiveSnapshotCoverage() {
		t.Fatalf("expected an authenticated hidden marker refusal caused by kernel ENOSPC: proof=%+v, error=%v", refused.cut, refused.err)
	}
	assertCustodyUnchanged()
	assertSpoolReturned()
	if !bytes.Equal(readCurrent(), physicalBefore) || receiver.db.CommittedRevision() != selected.Revision {
		t.Fatal("hidden marker refusal changed CURRENT or the selected revision")
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := rows.GetVertex(predecessor.Snapshot, predecessor.Generation, keyspace.DataPrefix+"before-pressure"); !errors.Is(err, tarp.ErrUnhealthy) {
		t.Fatalf("preexisting native pin bypassed the storage health fence: %v", err)
	}
	if got, err := receiver.runtime.Executor().Public().GetReceiptStatus(ctx, localRequest); got != nil || err == nil {
		t.Fatalf("fenced runtime disclosed Receipt status: %v, %v", got, err)
	}
	if got := receiver.db.StorageObservation(); got.GraphReadViews != 1 || got.GraphRowRunOpenFiles != 0 {
		t.Fatalf("refusal leaked Graph pins or row-run files: %+v", got)
	}
	t.Logf("kernel ENOSPC at signed hidden Receipt marker %s, outcome=%s; selected generation=%d revision=%d fenced", failure.Phase, failure.Outcome, selected.Generation, selected.Revision)
	if err := predecessor.Close(); err != nil {
		t.Fatal(err)
	}
	receiver.listener.Close()
	if err := receiver.runtime.Close(); !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("close lost the native capacity failure: %v", err)
	}
	receiver.runtime, receiver.db, receiver.custody = nil, nil, nil
	release()
	receiver.db, err = graphstore.OpenExisting(ctx, receiver.graphPath, receiver.identity.Origin)
	if err != nil {
		t.Fatal(err)
	}
	if err := receiver.db.SetVolumeBudget(budget); err != nil {
		t.Fatal(err)
	}
	receiver.custody, err = authorcustody.Open(receiver.custodyPath, receiver.identity)
	if err != nil {
		t.Fatal(err)
	}
	assertCustodyUnchanged()
	if err := receiver.db.WithReadView(func(view *graphstore.ReadView) error {
		cut, err := dataruntime.ReadAuthorCustodyCut(ctx, view, keyspace.Version, true)
		if err != nil || cut != selected {
			return fmt.Errorf("fresh native reopen changed the selected predecessor: %v, %v", cut, err)
		}
		if raw, err := dataruntime.ReceiptRowAtTestCut(ctx, view, localRequest.GetOperationId()); err != nil || !bytes.Equal(raw, localRow) {
			return fmt.Errorf("fresh native reopen changed the exact local Receipt result: %v", err)
		}
		if _, err := dataruntime.ReceiptRowAtTestCut(ctx, view, remoteRequest.GetOperationId()); !errors.Is(err, tarp.ErrNotFound) {
			return fmt.Errorf("refused donor Receipt entered the selected predecessor: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reopenedCoverage, err := dataruntime.ReadAuthorCoverageSelection(ctx, receiver.db)
	if err != nil || !bytes.Equal(reopenedCoverage.Certificate, coverage.Bytes()) ||
		!bytes.Equal(reopenedCoverage.Certificate, beforeCoverage.Certificate) || !bytes.Equal(reopenedCoverage.Roster, beforeCoverage.Roster) ||
		historycoverage.RosterDigest(reopenedCoverage.Roster) != coverage.ActiveRosterDigest() {
		t.Fatalf("fresh native reopen selected a different signed authority: %v", err)
	}
	if err := receiver.db.PrepareSnapshotGeneration(ctx); err != nil {
		t.Fatal(err)
	}
	// Reopen at the fixture's admitted Receipt clock so the preserved donor
	// cut still covers it. Capability and status probes would advance the
	// local high-water beyond the frozen donor cut before retrying.
	receiver.openRuntimeAt(t, ctx, coverage, &policy, time.UnixMilli(int64(endpoint.GetServerNowUnixMs())))
	assertCustodyUnchanged()
	public := receiver.runtime.Executor().Public()
	if got, err := public.GetVertex(ctx, &pb.GetVertexRequest{Key: "before-pressure"}); err != nil || got.GetVertex().GetString_() != "before-pressure" {
		t.Fatalf("fresh runtime did not serve the exact prior Graph effect: %v, %v", got, err)
	}
	awaitEnrolledSnapshotTailRelease(t, ctx, donor)

	retry, stopRetry := startPhysicalReceiptSnapshotPump(t, ctx, donor, receiver, policy, spool)
	installed := retry.await(t, ctx)
	if installed.err != nil || installed.coverage != receiver.runtime.LiveSnapshotCoverage() || installed.cut.Proof == ([32]byte{}) ||
		installed.cut.Generation != refused.cut.Generation || installed.cut.Revision != refused.cut.Revision || installed.result.Header.GetCutoffLocalSeq() != donorState.Acknowledged.LocalSeq {
		t.Fatalf("retry did not install the same durable signed donor cut: %v, %v", installed.cut, installed.err)
	}
	select {
	case <-retry.ready:
	case <-ctx.Done():
		t.Fatal("retry did not claim its signed reserved tail")
	}
	stopRetry()
	assertSpoolReturned()
	after, err := receiver.custody.State()
	if err != nil || after.Phase != authorcustody.Active || after.Epoch != before.Epoch || after.Recovery != nil ||
		after.Acknowledged.Generation <= selected.Generation || after.Acknowledged.LocalSeq != selected.LocalSeq+1 ||
		after.Acknowledged.Origin != selected.Origin || after.Acknowledged.Original != selected.Original || after.Acknowledged.Receipt.Generation == selected.Receipt.Generation {
		t.Fatalf("signed retry did not atomically preserve Original and rotate Receipt selection: %v, %v", after, err)
	}
	for _, test := range []struct {
		request *pb.GetReceiptStatusRequest
		status  *pb.GetReceiptStatusResponse
		key     string
	}{{localRequest, localStatus, "before-pressure"}, {remoteRequest, remoteStatus, "after-retry"}} {
		if got, err := public.GetReceiptStatus(ctx, test.request); err != nil || !proto.Equal(got, test.status) {
			t.Fatalf("retry changed %s's exact Receipt result: %v, %v", test.key, got, err)
		}
		if got, err := public.GetVertex(ctx, &pb.GetVertexRequest{Key: test.key}); err != nil || got.GetVertex().GetString_() != test.key {
			t.Fatalf("retry lost the matching Graph effect %s: %v, %v", test.key, got, err)
		}
	}
	t.Logf("fresh reopen preserved predecessor Receipt and D4 custody; verified retry selected donor revision=%d with both exact Originals", installed.cut.Revision)
}

func putEnrolledSnapshotReceipt(t *testing.T, ctx context.Context, peer *enrolledGraphPeer, policy mutationreceipt.Config, nonce byte, key string) (*pb.GetReceiptStatusRequest, *pb.GetReceiptStatusResponse) {
	t.Helper()
	public := peer.runtime.Executor().Public()
	endpoint, err := public.GetReceiptCapability(ctx, &pb.GetReceiptCapabilityRequest{})
	if err != nil || !endpoint.GetEnabled() {
		t.Fatalf("Receipt endpoint unavailable: %v, %v", endpoint, err)
	}
	operation, err := mutationreceipt.NewID(policy.Epoch, time.Now().Add(-time.Second), [24]byte{nonce})
	if err != nil {
		t.Fatal(err)
	}
	group := [16]byte{nonce}
	put, err := public.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: key, Value: &pb.Vertex_String_{String_: key}}},
		ReceiptContext: &pb.MutationReceiptContext{OperationIds: [][]byte{operation.Bytes()}, LogicalCallId: group[:], Endpoint: endpoint.GetEndpoint()}})
	if err != nil || len(put.GetOutcomes()) != 1 || put.GetOutcomes()[0] != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		t.Fatalf("Receipt Put %s: %v, %v", key, put, err)
	}
	request := &pb.GetReceiptStatusRequest{OperationId: operation.Bytes()}
	status, err := public.GetReceiptStatus(ctx, request)
	if err != nil || status.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
		status.GetStatus().GetReceipt().GetOriginalResult() == nil {
		t.Fatalf("missing original Receipt status: %v, %v", status, err)
	}
	return request, status
}

func newEnrolledReceiptSnapshotInstaller(t *testing.T, receiver *enrolledGraphPeer, policy mutationreceipt.Config, spool string) *backup.ReceiptSnapshotInstaller {
	t.Helper()
	const maxGraphFrames = 64
	collector, err := backup.NewReceiptSnapshotCollector(backup.ReceiptSnapshotCollectorConfig{
		TempDir: spool, ExpectedNamespaceFormat: keyspace.Version, ExpectedPolicy: policy, DefaultTTL: time.Hour,
		Limits: backup.ReceiptSnapshotCollectorLimits{
			MaxFrameBytes: enrolledGraphSendLimit, MaxFrames: 2 + 2*uint64(policy.MaxEntries) + maxGraphFrames,
			MaxTransportBytes: 4 << 20, MaxCanonicalSpoolBytes: 4 << 20, MaxActiveReceipts: uint64(policy.MaxEntries),
			MaxRetiredEpochs: uint64(policy.MaxEntries), MaxRetiredReceipts: uint64(policy.MaxEntries), MaxOrigins: 8, MaxGraphFrames: maxGraphFrames,
		},
		ExpectedRetiredConfig:      mutationreceipt.RetiredCatalogConfig{ActiveEpoch: policy.Epoch, MaxEntries: policy.MaxEntries, MaxBytes: uint64(policy.MaxBytes)},
		VerifyRelationshipKeys:     receiver.db.VerifyOrderedScratchKeys,
		CanonicalSpoolVolumeBudget: receiver.db.VolumeBudget(),
	})
	if err != nil {
		t.Fatal(err)
	}
	installer, err := backup.NewReceiptSnapshotInstaller(collector, receiver.runtime.Executor(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return installer
}

type runningPhysicalReceiptSnapshot struct {
	ready    <-chan struct{}
	attempts <-chan physicalSpoolAttempt
}

func (r runningPhysicalReceiptSnapshot) await(t *testing.T, ctx context.Context) physicalSpoolAttempt {
	t.Helper()
	select {
	case result := <-r.attempts:
		return result
	case <-ctx.Done():
		t.Fatalf("native Receipt Snapshot did not finish: %v", ctx.Err())
		return physicalSpoolAttempt{}
	}
}

func startPhysicalReceiptSnapshotPump(t *testing.T, ctx context.Context, donor, receiver *enrolledGraphPeer, policy mutationreceipt.Config, spool string) (runningPhysicalReceiptSnapshot, func()) {
	t.Helper()
	transport, err := replication.NewVerifiedPeerTransportWithMutationLimit(receiver.client, func(origin string) bool {
		return origin == donor.member.Origin
	}, enrolledGraphSendLimit)
	if err != nil {
		t.Fatal(err)
	}
	observed := &physicalSpoolInstaller{boundedEnrolledSnapshotInstaller: newEnrolledReceiptSnapshotInstaller(t, receiver, policy, spool), attempts: make(chan physicalSpoolAttempt, 1)}
	snapshots := replication.NewPeerSnapshotReceiverWithLiveCoverage(observed, receiver.runtime.LiveSnapshotCoverage())
	lifecycle := &enrolledGraphBootstrap{ready: make(chan struct{})}
	pump := replication.NewPump(replication.Config{
		NodeID: receiver.identity.Origin, Peers: []string{donor.member.Origin}, PeerTransport: transport,
		NamespaceFormat: keyspace.Version, Lifecycle: lifecycle, BackoffMin: time.Minute, BackoffMax: time.Minute,
	}, receiver.runtime.Executor(), snapshots)
	run, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- pump.Run(run) }()
	stop := sync.OnceFunc(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Receipt Snapshot Pump failed: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Error("Receipt Snapshot Pump did not stop")
		}
	})
	t.Cleanup(stop)
	return runningPhysicalReceiptSnapshot{ready: lifecycle.ready, attempts: observed.attempts}, stop
}

func awaitEnrolledSnapshotTailRelease(t *testing.T, ctx context.Context, donor *enrolledGraphPeer) {
	t.Helper()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		slots, entries, reserved, _ := donor.runtime.Replication().SnapshotTailSample()
		if slots == 0 && entries == 0 && reserved == 0 && donor.db.StorageObservation().GraphReadViews == 0 {
			return
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatalf("donor retained a refused Snapshot's pin or tail: slots=%d entries=%d bytes=%d", slots, entries, reserved)
		}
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
