package dataruntime_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/tarp"
)

const physicalSelectorColdOracle = "LANTERN_TEST_PHYSICAL_D4_SELECTOR_COLD"

type physicalSelectorPredecessor struct {
	Graph, Custody, Unsettled string
	Identity                  authorcustody.Identity
	Epoch                     authorcustody.Epoch
	Cut                       authorcustody.Cut
	Domain                    peerauth.Domain
	Operator                  ed25519.PublicKey
	Policy                    mutationreceipt.Config
	LocalID, RemoteID         []byte
	LocalRow                  []byte
}

func TestEnrolledReceiptSnapshotPhysicalSelectorENOSPC(t *testing.T) {
	if path := os.Getenv(physicalSelectorColdOracle); path != "" {
		verifyColdPhysicalSelectorPredecessor(t, path)
		return
	}
	workspace, exhaust := dataruntime.PhysicalENOSPCWorkspace(t)
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	policy := mutationreceipt.Config{Epoch: mutationreceipt.Epoch{8}, Retention: time.Hour, MaxEntries: 32, MaxBytes: 1 << 20}
	reserved, resume := make(chan authorcustody.State, 1), make(chan struct{})
	donor, receiver, coverage := startEnrolledGraphCohortConfigured(t, ctx, &policy, enrolledGraphFixtureOptions{
		ReceiverGraphPath: filepath.Join(workspace, "receiver"),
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
	seeded := make(chan error, 1)
	stopSeed := startEnrolledGraphPump(t, ctx, receiver, donor, &enrolledGraphApply{
		Executor: donorExec,
		apply: func(ctx context.Context, original *pb.Mutation) error {
			err := donorExec.ApplyMutation(ctx, original)
			select {
			case seeded <- err:
			default:
			}
			return err
		},
	}, pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT)
	localRequest, _ := putEnrolledSnapshotReceipt(t, ctx, receiver, policy, 1, "selector-predecessor")
	select {
	case err := <-seeded:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("donor did not receive the receiver's exact local Original")
	}
	stopSeed()
	remoteRequest, _ := putEnrolledSnapshotReceipt(t, ctx, donor, policy, 2, "selector-candidate")
	for i := range 12 {
		if _, err := donorExec.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
			Key: fmt.Sprintf("selector-gap-%02d", i), Value: &pb.Vertex_Int64{Int64: int64(i)},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	donorCut, err := donor.custody.State()
	if err != nil || donorCut.Acknowledged.LocalSeq != 14 {
		t.Fatalf("donor did not select the intended cut: %v, %v", donorCut.Acknowledged, err)
	}
	pin, err := receiver.db.ReadForQuery()
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()
	before, err := dataruntime.ReadAuthorCustodyCut(ctx, pin, keyspace.Version, true)
	if err != nil || before.Origin.LastSeq != 1 || before.Receipt.Count != 1 || before.Original == ([32]byte{}) {
		t.Fatalf("receiver did not select its acknowledged Original: %v, %v", before, err)
	}
	localRow, err := dataruntime.ReceiptRowAtTestCut(ctx, pin, localRequest.GetOperationId())
	if err != nil || len(localRow) == 0 {
		t.Fatalf("receiver did not select exact Receipt bytes: %v", err)
	}
	failed, stop := startPhysicalReceiptSnapshotPump(t, ctx, donor, receiver, policy, t.TempDir())
	defer stop()
	var recovery authorcustody.State
	select {
	case recovery = <-reserved:
	case outcome := <-failed.attempts:
		t.Fatalf("signed donor failed before reserving the native selector: %v", outcome.err)
	case <-ctx.Done():
		t.Fatal("signed donor did not enter the final selector")
	}
	if recovery.Phase != authorcustody.Recovering || recovery.Recovery == nil ||
		recovery.Recovery.Before != before || recovery.Recovery.After.Generation == before.Generation ||
		recovery.Recovery.After.Original != before.Original || recovery.Recovery.Proof == ([32]byte{}) {
		t.Fatalf("invalid D4 reservation at the native selector: %v", recovery)
	}
	currentPath := filepath.Join(receiver.graphPath, "CURRENT")
	physical, err := os.ReadFile(currentPath)
	if err != nil {
		t.Fatal(err)
	}
	// The unresolved journal captures the restart case where the writer
	// has no durable record of the live selector outcome.
	unsettled := filepath.Join(t.TempDir(), "custody.json")
	record, err := os.ReadFile(receiver.custodyPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unsettled, record, 0600); err != nil {
		t.Fatal(err)
	}
	release := exhaust()
	close(resume)
	refused := failed.await(t, ctx)
	stop()
	var abort *mutationlog.DefiniteWALAbort
	var op *tarp.OpError
	// At zero free blocks, an append may still fit in the allocated DATA
	// tail. A failed write of the temporary CURRENT also leaves the
	// predecessor selected, even after the DATA append was written.
	if !errors.Is(refused.err, syscall.ENOSPC) || !errors.As(refused.err, &abort) ||
		!errors.As(refused.err, &op) || op.Operation != "apply" || op.Outcome != tarp.NotApplied ||
		(op.Phase != "data.write" && op.Phase != "current.write") ||
		refused.result.Header != nil || refused.coverage != receiver.runtime.LiveSnapshotCoverage() || refused.coverage.Digest() != coverage.Digest() || refused.cut.Proof != recovery.Recovery.Proof ||
		refused.cut.Generation != donorCut.Acknowledged.Generation || refused.cut.Revision != donorCut.Acknowledged.Revision {
		t.Fatalf("expected a definite kernel ENOSPC for the reserved cut: cut=%v proofMatches=%v coverageMatches=%v: %v",
			refused.cut, refused.cut.Proof == recovery.Recovery.Proof, refused.coverage == receiver.runtime.LiveSnapshotCoverage(), refused.err)
	}
	current, err := os.ReadFile(currentPath)
	if err != nil || !bytes.Equal(physical, current) || receiver.db.CommittedRevision() != before.Revision {
		t.Fatalf("definite selector refusal changed the selected manifest: %v", err)
	}
	settled, err := receiver.custody.State()
	if err != nil || settled.Phase != authorcustody.Active || settled.Epoch != recovery.Epoch || settled.Acknowledged != before || settled.Recovery != nil {
		t.Fatalf("live typed refusal did not settle the exact predecessor: %v, %v", settled, err)
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := rows.GetVertex(pin.Snapshot, pin.Generation, keyspace.DataPrefix+"selector-predecessor"); !errors.Is(err, tarp.ErrUnhealthy) {
		t.Fatalf("native preexisting pin bypassed the storage fence: %v", err)
	}
	if got, err := receiver.runtime.Executor().Public().GetReceiptStatus(ctx, localRequest); got != nil || connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("serving before storage recovery exposed Receipt status: %v, %v", got, err)
	}
	if err := pin.Close(); err != nil {
		t.Fatal(err)
	}
	receiver.listener.Close()
	if err := receiver.runtime.Close(); !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("runtime close lost native capacity failure: %v", err)
	}
	receiver.runtime, receiver.db, receiver.custody = nil, nil, nil
	release()
	oracle := physicalSelectorPredecessor{
		Graph: receiver.graphPath, Custody: receiver.custodyPath, Unsettled: unsettled, Identity: receiver.identity,
		Epoch: recovery.Epoch, Cut: before, Domain: receiver.storeOptions.Domain, Operator: receiver.storeOptions.Key,
		Policy: policy, LocalID: localRequest.GetOperationId(), RemoteID: remoteRequest.GetOperationId(), LocalRow: localRow,
	}
	raw, err := json.Marshal(oracle)
	if err != nil {
		t.Fatal(err)
	}
	oraclePath := filepath.Join(t.TempDir(), "predecessor.json")
	if err := os.WriteFile(oraclePath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.CommandContext(ctx, executable, "-test.run=^TestEnrolledReceiptSnapshotPhysicalSelectorENOSPC$", "-test.v")
	child.Env = append(os.Environ(), physicalSelectorColdOracle+"="+oraclePath)
	out, err := child.CombinedOutput()
	if err != nil {
		t.Fatalf("cold verifier: %v\n%s", err, out)
	}
	t.Logf("kernel ENOSPC in %s at the native selector settled the prior Receipt cut; cold verifier PID %d:\n%s", op.Phase, child.ProcessState.Pid(), out)
}

func verifyColdPhysicalSelectorPredecessor(t *testing.T, path string) {
	t.Helper()
	volume := os.Getenv("LANTERN_TEST_PHYSICAL_ENOSPC_DIR")
	if os.Getenv("LANTERN_TEST_PHYSICAL_ENOSPC_CONFIRM") != "disposable-fs-only" || !filepath.IsAbs(volume) || !filepath.IsAbs(path) {
		t.Fatal("cold verifier requires the physical test's explicit mount and oracle")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var oracle physicalSelectorPredecessor
	if err := json.Unmarshal(raw, &oracle); err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(filepath.Dir(oracle.Graph)) != volume || filepath.Base(oracle.Graph) != "receiver" {
		t.Fatal("cold verifier Graph lies outside the disposable workspace")
	}
	ctx := t.Context()
	db, err := graphstore.OpenExisting(ctx, oracle.Graph, oracle.Identity.Origin)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	settled, err := authorcustody.Open(oracle.Custody, oracle.Identity)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = settled.Close() })
	state, err := settled.State()
	if err != nil || state.Phase != authorcustody.Active || state.Acknowledged != oracle.Cut ||
		state.Epoch != oracle.Epoch || state.Recovery != nil {
		t.Fatalf("cold verifier did not open the exact settled predecessor: %v, %v", state, err)
	}
	selection, err := dataruntime.ReadAuthorCoverageSelection(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	verified, err := historycoverage.RestoreSelected(selection.Certificate, oracle.Domain, oracle.Operator, selection.Roster, historycoverage.Selection{
		Epoch: state.Epoch.Number, Certificate: state.Epoch.Certificate, ActiveRoster: state.Epoch.Roster,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := dataruntime.VerifyStoppedAuthorCut(ctx, db, keyspace.Version, verified, &oracle.Policy, true); err != nil || got != oracle.Cut {
		t.Fatalf("cold Graph, Relay and Receipt certification differs: %v, %v", got, err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		if row, err := dataruntime.ReceiptRowAtTestCut(ctx, view, oracle.LocalID); err != nil || !bytes.Equal(row, oracle.LocalRow) {
			return fmt.Errorf("cold predecessor lost the exact accepted Receipt: %v", err)
		}
		if _, err := dataruntime.ReceiptRowAtTestCut(ctx, view, oracle.RemoteID); !errors.Is(err, tarp.ErrNotFound) {
			return fmt.Errorf("cold predecessor exposed the refused donor Receipt: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	unsettled, err := authorcustody.Open(oracle.Unsettled, oracle.Identity)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unsettled.Close() })
	unexpected := errors.New("cold predecessor reached fresh authority checks")
	if _, err := dataruntime.ReconcileAuthorRecovery(ctx, db, unsettled, keyspace.Version, &oracle.Policy,
		func(context.Context, authorcustody.Identity, authorcustody.Epoch) (*historycoverage.Verified, error) {
			return nil, unexpected
		},
		func(context.Context, authorcustody.Identity, authorcustody.Epoch) (time.Time, time.Time, error) {
			return time.Time{}, time.Time{}, unexpected
		},
	); !errors.Is(err, authorcustody.ErrPending) {
		t.Fatalf("cold old image became proof of an unresolved selector refusal: %v", err)
	}
	t.Log("certified exact Graph and Original Receipt; identical old image left unresolved custody fenced")
}
