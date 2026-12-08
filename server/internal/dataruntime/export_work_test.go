package dataruntime

import (
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

func TestSharedExportWorkHoldsCanceledBackupUntilPinRelease(t *testing.T) {
	runtime, executor := openTarpTestRuntime(t, t.TempDir(), 16)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "kept"}}); err != nil {
		t.Fatal(err)
	}
	backupBytes, snapshotBytes := runtime.exportWorkBytes()
	checkWork := func(wantBackups, wantSnapshots int, wantRefusals uint64) {
		t.Helper()
		wantBytes := uint64(wantBackups)*backupBytes + uint64(wantSnapshots)*snapshotBytes
		backups, snapshots, bytes, refusals := runtime.ExportWorkSample()
		if backups != wantBackups || snapshots != wantSnapshots || bytes != wantBytes || refusals != wantRefusals {
			t.Fatalf("export work = (%d, %d, %d, %d), want (%d, %d, %d, %d)",
				backups, snapshots, bytes, refusals, wantBackups, wantSnapshots, wantBytes, wantRefusals)
		}
	}
	checkWork(0, 0, 0)
	var finishSnapshots [maxActiveNativeSnapshots]func()
	for i := range finishSnapshots {
		_, finish, err := runtime.Replication().ReserveSnapshotRequest(ctx)
		if err != nil {
			t.Fatal(err)
		}
		finishSnapshots[i] = finish
		defer finish()
	}
	canceled, cancelReservation := context.WithCancel(ctx)
	cancelReservation()
	if _, _, err := runtime.Replication().ReserveSnapshotRequest(canceled); connect.CodeOf(err) != connect.CodeCanceled {
		t.Fatalf("canceled Snapshot admission = %v", err)
	}
	checkWork(0, maxActiveNativeSnapshots, 0)
	if _, _, err := runtime.Replication().ReserveSnapshotRequest(ctx); connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("native Snapshot family saturation = %v", err)
	}
	checkWork(0, maxActiveNativeSnapshots, 1)
	backupCtx, stop := context.WithCancel(ctx)
	defer stop()
	entered := make(chan struct{})
	unblock := make(chan struct{})
	done := make(chan error, 1)
	request := &pb.BackupSnapshotRequest{}
	go func() {
		done <- executor.BackupSnapshot(backupCtx, request, &recordingSender{onSend: func(*pb.BackupSnapshotResponse) error {
			close(entered)
			select {
			case <-ctx.Done():
			case <-unblock:
			}
			return backupCtx.Err()
		}})
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("backup returned before sending: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	stop()
	if pins := runtime.GraphStore().StorageObservation().GraphReadViews; pins != 1 {
		t.Fatalf("pinned backup during blocked send = %d", pins)
	}
	checkWork(1, maxActiveNativeSnapshots, 1)
	// The second public request fits its family cap but must return before
	// it even waits for the publication cut to take a new pin.
	executor.replicationCutMu.Lock()
	rejected := make(chan error, 1)
	go func() { rejected <- executor.BackupSnapshot(ctx, request, &recordingSender{}) }()
	select {
	case err := <-rejected:
		executor.replicationCutMu.Unlock()
		if connect.CodeOf(err) != connect.CodeResourceExhausted {
			t.Fatalf("mixed saturation = %v", err)
		}
	case <-ctx.Done():
		executor.replicationCutMu.Unlock()
		t.Fatal("shared admission waited for the publication cut")
	}
	if pins := runtime.GraphStore().StorageObservation().GraphReadViews; pins != 1 {
		t.Fatalf("shared capacity refusal changed read pins: %d", pins)
	}
	checkWork(1, maxActiveNativeSnapshots, 2)
	close(unblock)
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled backup = %v", err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if pins := runtime.GraphStore().StorageObservation().GraphReadViews; pins != 0 {
		t.Fatalf("pinned backup after send cleanup = %d", pins)
	}
	checkWork(0, maxActiveNativeSnapshots, 2)
	if err := executor.BackupSnapshot(ctx, request, &recordingSender{}); err != nil {
		t.Fatalf("backup credit not returned after cleanup: %v", err)
	}
	for _, finish := range finishSnapshots {
		finish()
	}
	checkWork(0, 0, 2)
}

func (w *exportWorkAdmission) count(kind exportWorkKind) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.active[kind]
}
