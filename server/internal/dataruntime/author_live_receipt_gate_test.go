package dataruntime_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/internal/replicationstatus"
	"github.com/anaregdesign/lantern/server/replication"
	"github.com/anaregdesign/tarp"
	"golang.org/x/sys/unix"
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

const (
	receiptCustodyChild = "enrolled-receipt-custody-physical-child"
	receiptCustodyExit  = 74
)

func TestEnrolledReceiptSnapshotPhysicalCustodyENOSPC(t *testing.T) {
	if n := len(os.Args); n >= 5 && os.Args[n-4] == receiptCustodyChild {
		phase, volume, evidence := os.Args[n-3], os.Args[n-2], os.Args[n-1]
		checkReceiptCustodyTestVolumes(t, volume, evidence)
		switch phase {
		case "writer":
			testPhysicalReceiptCustodyWriter(t, volume, evidence)
		case "reopen":
			testPhysicalReceiptCustodyReopen(t, volume, evidence)
		default:
			t.Fatalf("unknown physical custody phase %q", phase)
		}
		return
	}
	volume, exhaust := dataruntime.PhysicalENOSPCWorkspace(t)
	evidence, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(evidence, 0o700); err != nil {
		t.Fatal(err)
	}
	checkReceiptCustodyTestVolumes(t, volume, evidence)
	ctx, cancel := context.WithTimeout(t.Context(), 70*time.Second)
	defer cancel()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	newChild := func(phase string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, self, "-test.run=^TestEnrolledReceiptSnapshotPhysicalCustodyENOSPC$", "-test.v", "-test.timeout=45s",
			"--", receiptCustodyChild, phase, volume, evidence)
		cmd.Env = append(os.Environ(), "TMPDIR="+evidence)
		return cmd
	}
	writer := newChild("writer")
	stdin, err := writer.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	var output bytes.Buffer
	writer.Stdout, writer.Stderr = &output, &output
	if err := writer.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- writer.Wait() }()
	writerJoined := false
	defer func() {
		if writerJoined {
			return
		}
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("physical custody child did not exit after cancellation")
		}
	}()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		_, err := os.Stat(filepath.Join(evidence, "recovering"))
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		select {
		case <-ticker.C:
		case err := <-done:
			writerJoined = true
			t.Fatalf("writer exited before the durable custody reservation: %v\n%s", err, output.String())
		case <-ctx.Done():
			t.Fatalf("writer did not reach recovery reservation: %v", ctx.Err())
		}
	}
	before := readPhysicalReceiptCustodyFile(t, filepath.Join(volume, "custody"), 64<<10)
	entriesBefore, err := os.ReadDir(volume)
	if err != nil {
		t.Fatal(err)
	}
	release := exhaust()
	if _, err := stdin.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		writerJoined = true
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != receiptCustodyExit {
			t.Fatalf("writer did not exit after exact Graph and custody settlement under pressure: %v\n%s", err, output.String())
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	t.Logf("writer PID %d exited without cleanup:\n%s", writer.ProcessState.Pid(), output.String())
	if after := readPhysicalReceiptCustodyFile(t, filepath.Join(volume, "custody"), 64<<10); bytes.Equal(after, before) {
		t.Fatal("writer did not replace the independent Recovering checkpoint while the filler was held")
	}
	entriesAfter, err := os.ReadDir(volume)
	if err != nil {
		t.Fatal(err)
	}
	known := make(map[string]struct{}, len(entriesBefore))
	for _, entry := range entriesBefore {
		known[entry.Name()] = struct{}{}
	}
	for _, entry := range entriesAfter {
		if _, existed := known[entry.Name()]; !existed && entry.Name() != "filler" {
			t.Fatalf("settlement allocated a new custody directory entry: %s", entry.Name())
		}
	}
	t.Log("settlement required no additional custody directory entry")
	release()
	reopen := newChild("reopen")
	after, err := reopen.CombinedOutput()
	if err != nil {
		t.Fatalf("separate runtime could not reopen the exact settled postimage: %v\n%s", err, after)
	}
	if reopen.ProcessState.Pid() == writer.ProcessState.Pid() {
		t.Fatal("cold reopen did not use an independent process")
	}
	t.Logf("cold verifier PID %d:\n%s", reopen.ProcessState.Pid(), after)
}

type physicalReceiptCustodyOracle struct {
	Recovery     authorcustody.State
	AfterReads   authorcustody.Cut
	Domain       peerauth.Domain
	Operator     ed25519.PublicKey
	Member       peerauth.Member
	Certificates []peerauth.CertificateWindow
	// A test-generated workload key. The bounded oracle is mode 0600 inside
	// the parent's private tempdir, which it removes even after the hard exit.
	Workload ed25519.PrivateKey
	Local    []byte
	Remote   []byte
}

func physicalReceiptCustodyPolicy() mutationreceipt.Config {
	return mutationreceipt.Config{Epoch: mutationreceipt.Epoch{0x45}, Retention: time.Hour, MaxEntries: 32, MaxBytes: 1 << 20}
}

func checkReceiptCustodyTestVolumes(t *testing.T, volume, evidence string) {
	t.Helper()
	if os.Getenv("LANTERN_TEST_PHYSICAL_ENOSPC_CONFIRM") != "disposable-fs-only" ||
		filepath.Dir(volume) != os.Getenv("LANTERN_TEST_PHYSICAL_ENOSPC_DIR") || !strings.HasPrefix(filepath.Base(volume), "lantern-enospc-") {
		t.Fatal("physical custody child requires its parent-owned disposable workspace")
	}
	var held, ordinary unix.Stat_t
	for _, path := range []string{volume, evidence} {
		canonical, err := filepath.EvalSymlinks(path)
		if err != nil || !filepath.IsAbs(path) || canonical != path {
			t.Fatalf("physical Receipt test requires an exact private directory: %v", err)
		}
	}
	if err := errors.Join(unix.Stat(volume, &held), unix.Stat(evidence, &ordinary)); err != nil ||
		held.Dev == ordinary.Dev || held.Mode&unix.S_IFMT != unix.S_IFDIR || ordinary.Mode&unix.S_IFMT != unix.S_IFDIR ||
		held.Mode&0o777 != 0o700 || ordinary.Mode&0o777 != 0o700 {
		t.Fatalf("custody pressure and Graph evidence require separate private filesystems: %v", err)
	}
}

func readPhysicalReceiptCustodyFile(t *testing.T, path string, limit int64) []byte {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err := errors.Join(err, file.Close()); err != nil || int64(len(raw)) > limit {
		t.Fatalf("could not read bounded physical evidence %s: %v", filepath.Base(path), err)
	}
	return raw
}

func testPhysicalReceiptCustodyWriter(t *testing.T, volume, evidence string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	policy := physicalReceiptCustodyPolicy()
	reserved, resume := make(chan authorcustody.State, 1), make(chan struct{})
	donor, receiver, _ := startEnrolledGraphCohortConfigured(t, ctx, &policy, enrolledGraphFixtureOptions{
		Directory: evidence, ReceiverCustodyPath: filepath.Join(volume, "custody"),
		BeforeAuthorSnapshotSettlement: func(ctx context.Context, state authorcustody.State) error {
			select {
			case reserved <- state:
			case <-ctx.Done():
				return ctx.Err()
			}
			select {
			case <-resume:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	})
	donorExec := donor.runtime.Executor()
	localApplied := make(chan error, 1)
	stopSeed := startEnrolledGraphPump(t, ctx, receiver, donor, &enrolledGraphApply{
		Executor: donorExec,
		apply: func(ctx context.Context, msg *pb.Mutation) error {
			err := donorExec.ApplyMutation(ctx, msg)
			select {
			case localApplied <- err:
			default:
			}
			return err
		},
	}, pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT)
	_, local := putEnrolledSnapshotReceipt(t, ctx, receiver, policy, 1, "custody-local")
	select {
	case err := <-localApplied:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("donor missed the signed receiver-local Receipt")
	}
	stopSeed()
	_, remote := putEnrolledSnapshotReceipt(t, ctx, donor, policy, 2, "custody-remote")
	for i := range 12 {
		if _, err := donorExec.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
			Key: fmt.Sprintf("custody-gap-%02d", i), Value: &pb.Vertex_Int64{Int64: int64(i)},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	donorState, err := donor.custody.State()
	if err != nil || donorState.Acknowledged.LocalSeq != 14 {
		t.Fatalf("unexpected signed donor cutoff: %+v, %v", donorState.Acknowledged, err)
	}
	flight, stopFlight := startPhysicalReceiptSnapshotPump(t, ctx, donor, receiver, policy, t.TempDir())
	var state authorcustody.State
	select {
	case state = <-reserved:
	case result := <-flight.attempts:
		t.Fatalf("signed Receipt Snapshot failed before the durable reservation: %v", result.err)
	case <-ctx.Done():
		t.Fatal("writer did not reserve the exact signed candidate")
	}
	if state.Phase != authorcustody.Recovering || state.Recovery == nil || state.Recovery.Proof == ([32]byte{}) ||
		state.Recovery.Before.Receipt.Count != 1 || state.Recovery.After.Receipt.Count != 2 ||
		state.Recovery.Before.Original == ([32]byte{}) || state.Recovery.After.Original != state.Recovery.Before.Original ||
		state.Recovery.After.Receipt.Generation == state.Recovery.Before.Receipt.Generation {
		t.Fatalf("reservation did not bind both exact Receipt cuts: %+v", state.Recovery)
	}
	localRaw, localErr := proto.Marshal(local)
	remoteRaw, remoteErr := proto.Marshal(remote)
	if err := errors.Join(localErr, remoteErr); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(evidence, "recovering"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var instruction [1]byte
	if _, err := io.ReadFull(os.Stdin, instruction[:]); err != nil || instruction[0] != 1 {
		t.Fatalf("custody-pressure rendezvous failed: %v", err)
	}
	close(resume)
	installed := flight.await(t, ctx)
	stopFlight()
	if installed.err != nil || installed.result.Header == nil || installed.cut.Proof != state.Recovery.Proof ||
		installed.cut.Generation != donorState.Acknowledged.Generation || installed.cut.Revision != donorState.Acknowledged.Revision {
		t.Fatalf("snapshot could not settle the signed postimage while the custody filler was held: %v", installed.err)
	}
	expected := state.Recovery.After
	if cut := readPhysicalReceiptCustodyCut(t, ctx, receiver.db); cut != expected {
		t.Fatalf("selected native postimage = %+v, want %+v", cut, expected)
	}
	active, err := receiver.custody.State()
	if err != nil || active.Phase != authorcustody.Active || active.Recovery != nil || active.Epoch != state.Epoch ||
		active.Revision != state.Revision+1 || active.Acknowledged != expected {
		t.Fatalf("writer did not acknowledge the exact selected cut under pressure: %+v, %v", active, err)
	}
	assertPhysicalReceiptCustodyVisible(t, ctx, receiver.runtime.Executor().Public(), expected, localRaw, remoteRaw)
	afterReads := readPhysicalReceiptCustodyCut(t, ctx, receiver.db)
	// Receipt reads can durably advance the clock. Record the exact final
	// selected rows and confirm that only clock publication advanced the cut.
	clockOnly := expected
	clockOnly.Revision, clockOnly.Rows = afterReads.Revision, afterReads.Rows
	clockOnly.Receipt.HighWaterMillis = afterReads.Receipt.HighWaterMillis
	if afterReads != clockOnly || afterReads.Revision < expected.Revision ||
		afterReads.Receipt.HighWaterMillis < expected.Receipt.HighWaterMillis ||
		receiver.custody.CheckActive(state.Epoch, afterReads) != nil {
		t.Fatalf("live Receipt reads changed the acknowledged Graph and Original: %+v", afterReads)
	}
	proof, err := json.Marshal(physicalReceiptCustodyOracle{
		Recovery: state, AfterReads: afterReads, Domain: receiver.storeOptions.Domain, Operator: receiver.storeOptions.Key,
		Member: receiver.member, Certificates: receiver.storeOptions.SelfCertificates, Workload: receiver.key,
		Local: localRaw, Remote: remoteRaw,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(evidence, "oracle.json"), proof, 0o600); err != nil {
		t.Fatal(err)
	}
	fmt.Printf("settled Graph generation=%d revision=%d and disclosed both exact Receipts while the custody filler was held\n",
		expected.Generation, expected.Revision)
	// Intentionally lose every live owner, transport and in-memory proof.
	os.Exit(receiptCustodyExit)
}

func readPhysicalReceiptCustodyCut(t *testing.T, ctx context.Context, db *graphstore.DB) (cut authorcustody.Cut) {
	t.Helper()
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		var err error
		cut, err = dataruntime.ReadAuthorCustodyCut(ctx, view, keyspace.Version, true)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return cut
}

func testPhysicalReceiptCustodyReopen(t *testing.T, volume, evidence string) {
	t.Helper()
	ctx := t.Context()
	var proof physicalReceiptCustodyOracle
	if raw := readPhysicalReceiptCustodyFile(t, filepath.Join(evidence, "oracle.json"), 32<<10); json.Unmarshal(raw, &proof) != nil ||
		proof.Recovery.Phase != authorcustody.Recovering || proof.Recovery.Recovery == nil || len(proof.Workload) != ed25519.PrivateKeySize ||
		!bytes.Equal(proof.Workload.Public().(ed25519.PublicKey), proof.Recovery.Identity.Key[:]) {
		t.Fatal("invalid private custody test oracle")
	}
	identity, epoch, expected := proof.Recovery.Identity, proof.Recovery.Epoch, proof.Recovery.Recovery.After
	db, err := graphstore.OpenExisting(ctx, filepath.Join(evidence, "graph-1"), identity.Origin)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	owner, err := authorcustody.Open(filepath.Join(volume, "custody"), identity)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	state, err := owner.State()
	if err != nil || state.Phase != authorcustody.Active || state.Recovery != nil || state.Acknowledged != expected ||
		state.Revision != proof.Recovery.Revision+1 || state.Epoch != epoch || owner.CheckActive(epoch, expected) != nil {
		t.Fatalf("cold owner did not retain the exact selected custody cut: %+v, %v", state, err)
	}
	policy := physicalReceiptCustodyPolicy()
	retained, err := dataruntime.ReadAuthorCoverageSelection(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	coverage, err := historycoverage.RestoreSelected(retained.Certificate, proof.Domain, proof.Operator, retained.Roster,
		historycoverage.Selection{Epoch: epoch.Number, Certificate: epoch.Certificate, ActiveRoster: epoch.Roster})
	if err != nil {
		t.Fatal(err)
	}
	if err := dataruntime.CheckAuthorCoverageEpoch(coverage, identity, epoch); err != nil {
		t.Fatal(err)
	}
	if selected, err := dataruntime.VerifyStoppedAuthorCut(ctx, db, keyspace.Version, coverage, &policy, false); err != nil ||
		selected != proof.AfterReads || owner.CheckActive(epoch, selected) != nil {
		t.Fatalf("cold Graph and Receipt certification differs from selected custody: %+v, %v", selected, err)
	}
	opts := peerauth.StoreOptions{Path: filepath.Join(evidence, "lease-1"), Domain: proof.Domain, Key: proof.Operator,
		Self: proof.Member, SelfCertificates: proof.Certificates, Now: time.Now}
	lease, err := peerauth.ResumeStore(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	self, roster, low, high, err := lease.CheckLocalTimeBounds(ctx)
	if err != nil || self != proof.Member || self.ID != identity.Member || roster != epoch.Cohort || !coverage.ValidAt(low, high) {
		t.Fatalf("cold reopen did not prove current signed authority: %v", err)
	}
	peer := &enrolledGraphPeer{db: db, custody: owner, identity: identity, member: proof.Member, store: lease, key: proof.Workload}
	peer.openRuntimeAt(t, ctx, coverage, &policy, time.UnixMilli(expected.Receipt.HighWaterMillis))
	defer peer.runtime.Close()
	public := peer.runtime.Executor().Public()
	assertPhysicalReceiptCustodyVisible(t, ctx, public, expected, proof.Local, proof.Remote)
	if _, err := public.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "cold-custody-next"}}); err != nil {
		t.Fatalf("cold runtime failed to continue with its selected author identity: %v", err)
	}
	next, err := owner.State()
	if err != nil || next.Epoch != epoch || next.Acknowledged.Origin.LastSeq != expected.Origin.LastSeq+1 || next.Acknowledged.Original == expected.Original {
		t.Fatalf("cold runtime failed to acknowledge its next Original: %v, %v", next.Acknowledged.Origin, err)
	}
	t.Logf("reopened generation=%d revision=%d with acknowledged Graph revision=%d, verified both exact Receipts under current signed authority and continued Original sequence=%d",
		proof.AfterReads.Generation, proof.AfterReads.Revision, expected.Revision, next.Acknowledged.Origin.LastSeq)
}

func assertPhysicalReceiptCustodyVisible(t *testing.T, ctx context.Context, public *dataruntime.PublicAPI, expected authorcustody.Cut, local, remote []byte) {
	t.Helper()
	endpoint, err := public.GetReceiptCapability(ctx, &pb.GetReceiptCapabilityRequest{})
	if err != nil || !endpoint.GetEnabled() || !bytes.Equal(endpoint.GetEndpoint().GetGeneration(), expected.Receipt.Generation[:]) {
		t.Fatalf("runtime did not expose the selected Receipt endpoint: %v, %v", endpoint, err)
	}
	for _, test := range []struct {
		key string
		raw []byte
	}{{"custody-local", local}, {"custody-remote", remote}} {
		want := new(pb.GetReceiptStatusResponse)
		if err := proto.Unmarshal(test.raw, want); err != nil {
			t.Fatal(err)
		}
		got, err := public.GetReceiptStatus(ctx, &pb.GetReceiptStatusRequest{OperationId: want.GetStatus().GetOperationId()})
		if err != nil || !proto.Equal(got, want) {
			t.Fatalf("settlement changed %s exact Receipt: %v, %v", test.key, got, err)
		}
		if vertex, err := public.GetVertex(ctx, &pb.GetVertexRequest{Key: test.key}); err != nil || vertex.GetVertex().GetString_() != test.key {
			t.Fatalf("settlement lost %s Graph effect: %v, %v", test.key, vertex, err)
		}
	}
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
	return startEnrolledReceiptSnapshotPump(t, ctx, donor, receiver, newEnrolledReceiptSnapshotInstaller(t, receiver, policy, spool))
}

func startEnrolledReceiptSnapshotPump(t *testing.T, ctx context.Context, donor, receiver *enrolledGraphPeer, installer boundedEnrolledSnapshotInstaller) (runningPhysicalReceiptSnapshot, func()) {
	t.Helper()
	transport, err := replication.NewVerifiedPeerTransportWithMutationLimit(receiver.client, func(origin string) bool {
		return origin == donor.member.Origin
	}, enrolledGraphSendLimit)
	if err != nil {
		t.Fatal(err)
	}
	observed := &physicalSpoolInstaller{boundedEnrolledSnapshotInstaller: installer, attempts: make(chan physicalSpoolAttempt, 1)}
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
