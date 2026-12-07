package dataruntime

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/core/storage/scratch"
)

func TestRetiredBaselineSpoolReplaysSealedEpochs(t *testing.T) {
	ctx := t.Context()
	const clock = 1_800_000_000_000
	policy := mutationreceipt.Config{Epoch: mutationreceipt.Epoch{0xf0}, Retention: time.Hour, MaxEntries: 32, MaxBytes: 1 << 20}
	state, _ := mustRetiredCatalogSnapshot(t, policy, clock, 0x31)
	other, _ := mustRetiredCatalogSnapshot(t, policy, clock, 0x32)
	want := []mutationreceipt.RetiredEpochSnapshot{state.Epochs[0], other.Epochs[0]}

	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	budget := scratch.NewVolumeBudget(1 << 20)
	if err := db.SetVolumeBudget(budget); err != nil {
		t.Fatal(err)
	}
	spool, err := spoolRetiredBaselineUnion(ctx, db, policy, clock, other, nil, retiredBaselineSelectedTable(t, state))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = spool.close() })

	replay := func() error {
		var members []mutationreceipt.RetiredEpochSnapshot
		for epoch, err := range spool.Epochs(ctx) {
			if err != nil {
				return err
			}
			member := mutationreceipt.RetiredEpochSnapshot{Policy: epoch.Policy, State: mutationreceipt.Snapshot{
				Version: 1, Epoch: epoch.Policy.Epoch, PolicyFingerprint: epoch.Fingerprint, ClockHighWaterMillis: clock,
			}}
			for row, err := range epoch.Rows {
				if err != nil {
					return err
				}
				member.State.Receipts = append(member.State.Receipts, row)
			}
			members = append(members, member)
		}
		if !reflect.DeepEqual(members, want) {
			t.Fatalf("replayed union differs from its ordered inputs: %+v", members)
		}
		return nil
	}
	for range 2 {
		if err := replay(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Lstat(spool.file.Name()); !errors.Is(err, os.ErrNotExist) &&
		(runtime.GOOS != "windows" || !errors.Is(err, os.ErrPermission)) {
		t.Fatalf("sealed spool has a name: %v", err)
	}
	if budget.Observe().AccountedBytes == 0 {
		t.Fatal("sealed spool lost its reservation")
	}
	// Change the second Original without changing its encoding length or
	// protobuf shape. A complete replay must still reject the seal.
	if _, err := spool.file.WriteAt([]byte{0x7f}, spool.layout.size-1); err != nil {
		t.Fatal(err)
	}
	if err := replay(); !errors.Is(err, mutationreceipt.ErrInvalidRetiredCatalogSnapshot) {
		t.Fatalf("altered Original passed the terminal check: %v", err)
	}
	file := spool.file
	if err := spool.close(); err != nil {
		t.Fatal(err)
	}
	if _, err := file.Stat(); !errors.Is(err, os.ErrClosed) || budget.Observe().AccountedBytes != 0 {
		t.Fatalf("closed attempt retains its file or credit: %v; %+v", err, budget.Observe())
	}
	if _, err := os.Lstat(filepath.Dir(file.Name())); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("closed attempt retains its workspace: %v", err)
	}
}
