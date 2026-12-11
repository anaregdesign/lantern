package authorcustody

import (
	"errors"
	"os"
	"testing"

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

func TestRecoveryPreservesSameEpochAcrossReopen(t *testing.T) {
	for _, format := range []pb.SnapshotFormat{
		pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
		pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
	} {
		t.Run(format.String(), func(t *testing.T) {
			f := newCustodyFixtureFor(t, format)
			owner, state := f.createActive(t)
			intent, before := f.nextOriginal(state.Acknowledged)
			if err := owner.Begin(state.Epoch, state.Acknowledged, intent); err != nil {
				t.Fatal(err)
			}
			before.Rows = [32]byte{13}
			proof := [32]byte{18}
			after := recoveryAfter(before)
			if err := owner.BeginRecovery(state.Epoch, proof, before, after); !errors.Is(err, ErrPending) {
				t.Fatalf("overlapping Original intent admitted recovery: %v", err)
			}
			if err := owner.Commit(intent.Digest, before); err != nil {
				t.Fatal(err)
			}
			if err := owner.BeginRecovery(state.Epoch, proof, before, after); err != nil {
				t.Fatal(err)
			}
			if err := owner.CheckActive(state.Epoch, before); !errors.Is(err, ErrPending) {
				t.Fatalf("pending recovery allowed serving: %v", err)
			}
			if err := owner.AbortRecovery(state.Epoch, after); !errors.Is(err, ErrConflict) {
				t.Fatalf("candidate became proof of definitive refusal: %v", err)
			}
			if err := owner.AbortRecovery(state.Epoch, before); err != nil {
				t.Fatalf("could not settle an exact live refusal: %v", err)
			}
			if err := owner.CheckActive(state.Epoch, before); err != nil {
				t.Fatal(err)
			}
			if err := owner.BeginRecovery(state.Epoch, proof, before, after); err != nil {
				t.Fatal(err)
			}
			if err := owner.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := Open(f.path, f.id)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			pending, err := reopened.State()
			if err != nil || pending.Phase != Recovering || pending.Epoch != state.Epoch || pending.Acknowledged != before ||
				pending.Recovery == nil || *pending.Recovery != (Recovery{Proof: proof, Before: before, After: after}) {
				t.Fatalf("exact same-epoch witness was lost on reopen: %+v, %v", pending.Recovery, err)
			}
			pending.Recovery.After.Rows = [32]byte{255}
			if err := reopened.AbortRecovery(state.Epoch, before); !errors.Is(err, ErrConflict) {
				t.Fatalf("old image settled an uncertain native attempt: %v", err)
			}
			for _, cut := range []Cut{before, after.publication(), pending.Recovery.After} {
				if err := reopened.FinishRecovery(state.Epoch, cut); !errors.Is(err, ErrConflict) {
					t.Fatalf("third cut settled same-epoch recovery: %v", err)
				}
			}
			if err := reopened.FinishRecovery(state.Epoch, after); err != nil {
				t.Fatal(err)
			}
			active, err := reopened.State()
			if err != nil || active.Phase != Active || active.Epoch != state.Epoch || active.Recovery != nil || active.Acknowledged != after {
				t.Fatalf("selection did not preserve the exact active authority and after-image: %+v, %v", active, err)
			}
			if err := reopened.CheckActive(state.Epoch, before); !errors.Is(err, ErrConflict) {
				t.Fatalf("acknowledged same-epoch Snapshot allowed rollback: %v", err)
			}
			if err := reopened.CheckActive(state.Epoch, after); err != nil {
				t.Fatal(err)
			}
			intent, next := f.nextOriginal(after)
			if err := reopened.Begin(state.Epoch, after, intent); err != nil {
				t.Fatal(err)
			}
			if err := reopened.Commit(intent.Digest, next); err != nil {
				t.Fatalf("continued local Original was refused: %v", err)
			}
		})
	}
}

func TestRecoveryRefusesChangedLocalWitness(t *testing.T) {
	f := newCustodyFixture(t)
	owner, state := f.createActive(t)
	intent, before := f.nextOriginal(state.Acknowledged)
	if err := owner.Begin(state.Epoch, state.Acknowledged, intent); err != nil {
		t.Fatal(err)
	}
	if err := owner.Commit(intent.Digest, before); err != nil {
		t.Fatal(err)
	}
	before.Rows = [32]byte{13}
	before.Revision++
	before.Clock.WallNs++
	proof := [32]byte{18}
	after := recoveryAfter(before)
	for _, failure := range []struct {
		name   string
		change func(*Cut)
	}{
		{"digest", func(cut *Cut) { cut.Rows = [32]byte{} }},
		{"generation", func(cut *Cut) { cut.Generation = before.Generation }},
		{"revision", func(cut *Cut) { cut.Revision++ }},
		{"relay position", func(cut *Cut) { cut.LocalSeq++ }},
		{"relay digest", func(cut *Cut) { cut.Relay = [32]byte{} }},
		{"origin sequence", func(cut *Cut) { cut.Origin.LastSeq++ }},
		{"origin HLC", func(cut *Cut) { cut.Origin.LastHLC.WallNs++ }},
		{"original digest", func(cut *Cut) { cut.Original[0]++ }},
		{"clock lowered", func(cut *Cut) { cut.Clock.WallNs = before.Clock.WallNs - 1 }},
		{"receipt clock lowered", func(cut *Cut) { cut.Receipt.HighWaterMillis = before.Receipt.HighWaterMillis - 1 }},
		{"receipt epoch", func(cut *Cut) { cut.Receipt.Epoch[0]++ }},
		{"receipt endpoint", func(cut *Cut) { cut.Receipt.Generation = before.Receipt.Generation }},
		{"receipt baseline digest", func(cut *Cut) { cut.Receipt.BaselineDigest = [32]byte{} }},
	} {
		t.Run(failure.name, func(t *testing.T) {
			invalid := after
			failure.change(&invalid)
			if err := owner.BeginRecovery(state.Epoch, proof, before, invalid); !errors.Is(err, ErrConflict) {
				t.Fatalf("changed candidate became a durable recovery reservation: %v", err)
			}
		})
	}
	if err := owner.BeginRecovery(state.Epoch, [32]byte{}, before, after); !errors.Is(err, ErrConflict) {
		t.Fatalf("recovery reserved without the verified donor proof: %v", err)
	}
	if err := owner.CheckActive(state.Epoch, before); err != nil {
		t.Fatalf("rejected reservation changed the exact active cut: %v", err)
	}
}

func TestRecoveryDirectorySyncFailureRequiresReopen(t *testing.T) {
	f := newCustodyFixture(t)
	owner, state := f.createActive(t)
	before := state.Acknowledged
	after := recoveryAfter(before)
	failure := errors.New("injected recovery checkpoint directory sync failure")
	normal := owner.disk
	checkpoint := owner.lease.Path()
	published := false
	owner.disk.rename = func(from, to string) error {
		err := normal.rename(from, to)
		published = err == nil && to == checkpoint
		return err
	}
	owner.disk.syncDir = func(dir string) error {
		if published {
			return failure
		}
		return normal.syncDir(dir)
	}
	if err := owner.BeginRecovery(state.Epoch, [32]byte{1}, before, after); !errors.Is(err, ErrUncertain) || !errors.Is(err, failure) {
		t.Fatalf("failed durability returned the native selector authority: %v", err)
	}
	if err := owner.CheckActive(state.Epoch, before); !errors.Is(err, ErrUncertain) {
		t.Fatalf("live owner served with uncertain journal state: %v", err)
	}
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(f.path, f.id)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if err := reopened.CheckActive(state.Epoch, before); !errors.Is(err, ErrPending) {
		t.Fatalf("reopened owner served before resolving the exact candidate: %v", err)
	}
	if err := reopened.FinishRecovery(state.Epoch, after); err != nil {
		t.Fatalf("prepared postimage was not recoverable after selector uncertainty: %v", err)
	}
}

func TestRecoveryPreparationFailurePreservesPredecessor(t *testing.T) {
	f := newCustodyFixture(t)
	owner, state := f.createActive(t)
	normal := owner.disk
	failure := errors.New("injected custody preparation failure")
	calls := 0
	owner.disk.syncDir = func(dir string) error {
		calls++
		if calls == 2 {
			return failure
		}
		return normal.syncDir(dir)
	}
	before, after := state.Acknowledged, recoveryAfter(state.Acknowledged)
	if err := owner.BeginRecovery(state.Epoch, [32]byte{1}, before, after); !errors.Is(err, failure) ||
		errors.Is(err, ErrUncertain) {
		t.Fatalf("fresh preparation failure changed selector outcome: %v", err)
	}
	if err := owner.CheckActive(state.Epoch, before); err != nil {
		t.Fatalf("a preselection write faulted the predecessor: %v", err)
	}
	actual, err := readCheckpoint(f.path)
	if err != nil || actual.Revision != state.Revision || actual.Acknowledged != before || actual.Recovery != nil {
		t.Fatalf("preparation changed the durable predecessor: %+v, %v", actual, err)
	}
	owner.disk = normal
	if err := owner.BeginRecovery(state.Epoch, [32]byte{1}, before, after); err != nil {
		t.Fatalf("retry could not replace the incomplete preparation: %v", err)
	}
	if err := owner.AbortRecovery(state.Epoch, before); err != nil {
		t.Fatalf("exact refusal did not select the prepared predecessor: %v", err)
	}
}

func TestRecoverySettlementSyncFailureFencesUntilReopen(t *testing.T) {
	f := newCustodyFixture(t)
	owner, state := f.createActive(t)
	before, after := state.Acknowledged, recoveryAfter(state.Acknowledged)
	if err := owner.BeginRecovery(state.Epoch, [32]byte{1}, before, after); err != nil {
		t.Fatal(err)
	}
	failure := errors.New("injected custody settlement sync failure")
	owner.disk.syncDir = func(string) error { return failure }
	if err := owner.FinishRecovery(state.Epoch, after); !errors.Is(err, ErrUncertain) || !errors.Is(err, failure) {
		t.Fatalf("failed settlement durability permitted publication: %v", err)
	}
	if err := owner.CheckActive(state.Epoch, after); !errors.Is(err, ErrUncertain) {
		t.Fatalf("live owner acknowledged an uncertain settlement: %v", err)
	}
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(f.path, f.id)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	selected, err := reopened.State()
	if err != nil || selected.Phase != Active || selected.Acknowledged != after || selected.Recovery != nil {
		t.Fatalf("reopen did not certify the exact observed settlement: %+v, %v", selected, err)
	}
}

func TestRecoveryRejectsMissingOrMismatchedPreparedCheckpoint(t *testing.T) {
	for _, mismatch := range []bool{false, true} {
		name := "missing"
		if mismatch {
			name = "mismatched"
		}
		t.Run(name, func(t *testing.T) {
			f := newCustodyFixture(t)
			owner, state := f.createActive(t)
			before, after := state.Acknowledged, recoveryAfter(state.Acknowledged)
			if err := owner.BeginRecovery(state.Epoch, [32]byte{1}, before, after); err != nil {
				t.Fatal(err)
			}
			if err := owner.Close(); err != nil {
				t.Fatal(err)
			}
			canonical, err := readCheckpoint(f.path)
			if err != nil || canonical.Phase != Recovering {
				t.Fatalf("no durable reservation: %+v, %v", canonical, err)
			}
			prepared := recoveryCheckpoint(f.path, recoveryAfterImage)
			if err := os.Remove(prepared); err != nil {
				t.Fatal(err)
			}
			if mismatch {
				if err := writeCheckpoint(prepared, settledRecovery(canonical, before), true, owner.disk); err != nil {
					t.Fatal(err)
				}
			}
			reopened, err := Open(f.path, f.id)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			if err := reopened.FinishRecovery(state.Epoch, after); !errors.Is(err, ErrUncertain) {
				t.Fatalf("incomplete reservation released the exact native postimage: %v", err)
			}
			actual, err := readCheckpoint(f.path)
			if err != nil || actual.Revision != canonical.Revision || actual.Recovery == nil ||
				*actual.Recovery != *canonical.Recovery {
				t.Fatalf("incomplete reservation changed the custody checkpoint: %+v, %v", actual, err)
			}
		})
	}
}

func recoveryAfter(before Cut) Cut {
	after := before
	after.Generation++
	after.Revision++
	after.LocalSeq++
	after.Graph = [32]byte{14}
	after.Relay = [32]byte{15}
	after.Rows = [32]byte{16}
	after.Clock.WallNs++
	if before.Receipt != (ReceiptCut{}) {
		after.Receipt.Generation[0]++
		after.Receipt.HighWaterMillis++
		after.Receipt.BaselineDigest = [32]byte{17}
	}
	return after
}
