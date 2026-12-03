package mutationreceipt

import (
	"errors"
	"testing"
	"time"
)

func TestPrepareCommittedFromBorrowsOnlyAtFinalPersistedClock(t *testing.T) {
	var persisted int64
	config := Config{Epoch: Epoch{1}, Retention: time.Hour, MaxEntries: 8, MaxBytes: 4096}
	store, err := NewWithClockHighWaterSink(config, func(ms int64) error {
		persisted = ms
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	intent := testIntent(t, 1, testStart, GroupID{0x51}, 0, 1)
	row := Receipt{Intent: intent, DeadlineMillis: testStart.Add(time.Hour).UnixMilli(), Result: []byte{1}}
	accepted := testStart.Add(time.Minute).UnixMilli()

	tx, err := store.Begin(testStart)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()
	invalid := row
	invalid.DeadlineMillis++
	if err := tx.PrepareCommittedFrom([]Receipt{invalid}, accepted, func(int64, func(AdmissionCut) error) error {
		t.Fatal("borrowed a cut for a malformed originating envelope")
		return nil
	}); !errors.Is(err, ErrInvalidBatch) || persisted != testStart.UnixMilli() {
		t.Fatalf("malformed envelope returned %v, clock %d", err, persisted)
	}
	tx.Abort()

	tx, err = store.Begin(testStart)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()
	fault := errors.New("ledger read failed")
	if err := tx.PrepareCommittedFrom([]Receipt{row}, accepted, func(highWater int64, _ func(AdmissionCut) error) error {
		if store.mu.TryLock() {
			store.mu.Unlock()
			t.Fatal("borrow did not hold the Store clock")
		}
		if highWater != accepted || persisted != accepted {
			t.Fatalf("borrow used %d with persisted clock %d, want %d", highWater, persisted, accepted)
		}
		return fault
	}); !errors.Is(err, fault) {
		t.Fatalf("failed borrow = %v, want %v", err, fault)
	}
	if err := tx.Stage(); !errors.Is(err, ErrTransactionState) {
		t.Fatalf("failed borrow allowed Stage: %v", err)
	}
}

func TestPrepareCommittedFromBorrowFailureInvalidatesReservation(t *testing.T) {
	store := testStore(t, 8, 4096)
	tx, err := store.Begin(testStart)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()
	intent := testIntent(t, 1, testStart, GroupID{0x51}, 0, 1)
	row := Receipt{Intent: intent, DeadlineMillis: testStart.Add(time.Hour).UnixMilli(), Result: []byte{1}}
	fault := errors.New("read cut invalidated")
	if err := tx.PrepareCommittedFrom([]Receipt{row}, testStart.UnixMilli(), func(_ int64, use func(AdmissionCut) error) error {
		if err := use(AdmissionCut{Reader: memoryAdmissionReader{store}}); err != nil {
			t.Fatal(err)
		}
		return fault
	}); !errors.Is(err, fault) {
		t.Fatalf("borrow failure = %v, want %v", err, fault)
	}
	if err := tx.Stage(); !errors.Is(err, ErrTransactionState) {
		t.Fatalf("failed borrow allowed Stage: %v", err)
	}
}

func TestExternalAdmissionStoreKeepsEvidenceAcrossBaselineWithoutMemoryBindings(t *testing.T) {
	memory := testStore(t, 8, 4096)
	intent := testIntent(t, 1, testStart, GroupID{0x51}, 0, 1)
	intent.Kind, intent.HasContrib, intent.ContribID = AddEdge, true, ContribID{0x52}
	commitTestBatch(t, memory, testStart, []Intent{intent}, [][]byte{{0x3f, 0x80, 0, 0}})
	state, err := memory.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	config := Config{Epoch: Epoch{1}, Retention: time.Hour, MaxEntries: 8, MaxBytes: 4096}
	store, err := NewFromSnapshotWithExternalAdmission(config, state, func(int64) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	tx, err := store.Begin(testStart)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()
	if _, _, err := tx.Classify([]Intent{intent}); !errors.Is(err, ErrTransactionState) {
		t.Fatalf("external Store accepted in-memory classification: %v", err)
	}
	if err := tx.PrepareCommitted(state.Receipts, testStart.UnixMilli()); !errors.Is(err, ErrTransactionState) {
		t.Fatalf("external Store accepted in-memory peer admission: %v", err)
	}
	tx.Abort()
	stage, err := store.BeginSnapshotInstall(state)
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Abort()
	stage.Commit()
	if store.groups != nil || store.contributions != nil {
		t.Fatal("external admission retained in-memory group or contribution indexes")
	}
	if same, _, err := store.MatchesSnapshot(state); err != nil || !same {
		t.Fatalf("external Store lost active evidence: %t, %v", same, err)
	}
}
