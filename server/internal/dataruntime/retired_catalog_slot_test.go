package dataruntime

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/mutationreceipt"
)

func TestRetiredReceiptCatalogSlotKeepsIdentityAcrossReplaceAndAbort(t *testing.T) {
	highWater := time.Date(2026, 9, 25, 2, 0, 0, 0, time.UTC).UnixMilli()
	policy := mutationreceipt.Config{
		Epoch: mutationreceipt.Epoch{0x31}, Retention: time.Hour,
		MaxEntries: 8, MaxBytes: 1 << 20,
	}
	slot, err := newEmptyRetiredReceiptCatalogSlot(policy, highWater)
	if err != nil {
		t.Fatal(err)
	}
	identity := slot
	empty, revision, err := slot.snapshot(policy, highWater)
	if err != nil || len(empty.Epochs) != 0 {
		t.Fatalf("fresh retired catalog = %+v, rev=%d, err=%v", empty, revision, err)
	}

	incoming, _ := mustRetiredCatalogSnapshot(t, policy, highWater, 0x41)
	stage, err := slot.beginReplace(policy, revision, highWater, incoming)
	if err != nil {
		t.Fatal(err)
	}
	stage.Abort()
	if slot != identity {
		t.Fatal("retired catalog slot identity changed after abort")
	}
	afterAbort, revisionAfterAbort, err := slot.snapshot(policy, highWater)
	if err != nil || !reflect.DeepEqual(afterAbort, empty) || revisionAfterAbort != revision {
		t.Fatalf("aborted retired replacement = %+v, rev=%d, err=%v", afterAbort, revisionAfterAbort, err)
	}

	stage, err = slot.beginReplace(policy, revision, highWater, incoming)
	if err != nil {
		t.Fatal(err)
	}
	stage.Commit()
	if slot != identity {
		t.Fatal("retired catalog slot identity changed after commit")
	}
	installed, installedRevision, err := slot.snapshot(policy, highWater)
	if err != nil || !reflect.DeepEqual(installed, incoming) || installedRevision != revision+1 {
		t.Fatalf("installed retired catalog = %+v, rev=%d, err=%v", installed, installedRevision, err)
	}
	if _, err := slot.beginReplace(policy, revision, highWater, incoming); !errors.Is(
		err,
		errRetiredCatalogSlotDrift,
	) {
		t.Fatalf("stale retired replacement = %v", err)
	}
}

func TestRetiredReceiptCatalogSlotRejectsPolicyAndClockDrift(t *testing.T) {
	highWater := time.Date(2026, 9, 25, 2, 0, 0, 0, time.UTC).UnixMilli()
	policy := mutationreceipt.Config{
		Epoch: mutationreceipt.Epoch{0x51}, Retention: time.Hour,
		MaxEntries: 8, MaxBytes: 1 << 20,
	}
	slot, err := newEmptyRetiredReceiptCatalogSlot(policy, highWater)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := slot.snapshot(policy, highWater-1); !errors.Is(
		err,
		mutationreceipt.ErrRetiredCatalogClockRollback,
	) {
		t.Fatalf("retired clock rollback = %v", err)
	}
	wrongPolicy := policy
	wrongPolicy.MaxEntries++
	if _, _, err := slot.snapshot(wrongPolicy, highWater); !errors.Is(
		err,
		mutationreceipt.ErrInvalidRetiredCatalogConfig,
	) {
		t.Fatalf("retired policy drift = %v", err)
	}
	activeEpoch, _ := mustRetiredCatalogSnapshot(t, policy, highWater, 0x61)
	activeEpoch.Epochs[0].Policy.Epoch = policy.Epoch
	activeEpoch.Epochs[0].State.Epoch = policy.Epoch
	if _, err := slot.beginReplace(policy, 1, highWater, activeEpoch); !errors.Is(
		err,
		mutationreceipt.ErrActiveEpochReceipt,
	) {
		t.Fatalf("active-epoch retired replacement = %v", err)
	}
}

func TestRetiredReceiptCatalogSlotMatchesSnapshotAdvancesOnceOnMismatch(t *testing.T) {
	highWater := time.Date(2026, 9, 25, 2, 0, 0, 0, time.UTC).UnixMilli()
	policy := mutationreceipt.Config{
		Epoch: mutationreceipt.Epoch{0x61}, Retention: time.Hour,
		MaxEntries: 8, MaxBytes: 1 << 20,
	}
	state, _ := mustRetiredCatalogSnapshot(t, policy, highWater, 0x62)
	slot, err := newRetiredReceiptCatalogSlot(policy, highWater, state)
	if err != nil {
		t.Fatal(err)
	}
	full, revision, err := slot.snapshot(policy, highWater)
	if err != nil {
		t.Fatal(err)
	}
	if matches, current, err := slot.matchesSnapshot(policy, highWater, full); err != nil || !matches || current != revision {
		t.Fatalf("same-clock retired comparison = %t/%d/%v", matches, current, err)
	}
	deadline := state.Epochs[0].State.Receipts[0].DeadlineMillis
	for range 2 {
		if matches, current, err := slot.matchesSnapshot(policy, deadline, full); err != nil || matches || current != revision+1 {
			t.Fatalf("expired retired observation = %t/%d/%v", matches, current, err)
		}
	}
	empty, newRevision, err := slot.snapshot(policy, deadline)
	if err != nil || len(empty.Epochs) != 0 || newRevision != revision+1 {
		t.Fatalf("expired catalog aftermath = %+v/%d/%v", empty, newRevision, err)
	}
	if matches, current, err := slot.matchesSnapshot(policy, deadline, empty); err != nil || !matches || current != newRevision {
		t.Fatalf("exact empty retired catalog = %t/%d/%v", matches, current, err)
	}
	if _, _, err := slot.matchesSnapshot(policy, highWater, full); !errors.Is(err, mutationreceipt.ErrRetiredCatalogClockRollback) {
		t.Fatalf("retired comparison rollback = %v", err)
	}
	badPolicy := policy
	badPolicy.MaxEntries++
	if _, _, err := slot.matchesSnapshot(badPolicy, highWater, full); !errors.Is(err, mutationreceipt.ErrInvalidRetiredCatalogConfig) {
		t.Fatalf("retired comparison changed error ordering: %v", err)
	}
}

func TestRetiredReceiptCatalogSlotRejectsNoncanonicalReplacement(t *testing.T) {
	highWater := time.Date(2026, 9, 25, 2, 0, 0, 0, time.UTC).UnixMilli()
	policy := mutationreceipt.Config{
		Epoch: mutationreceipt.Epoch{0x61}, Retention: time.Hour,
		MaxEntries: 8, MaxBytes: 1 << 20,
	}
	slot, err := newEmptyRetiredReceiptCatalogSlot(policy, highWater)
	if err != nil {
		t.Fatal(err)
	}
	empty, revision, err := slot.snapshot(policy, highWater)
	if err != nil {
		t.Fatal(err)
	}
	incoming, _ := mustRetiredCatalogSnapshot(t, policy, highWater, 0x62)
	incoming.Epochs[0].State.Receipts[0].Result = []byte{}
	for _, bad := range []mutationreceipt.RetiredCatalogSnapshot{
		{Version: empty.Version, ClockHighWaterMillis: empty.ClockHighWaterMillis},
		incoming,
	} {
		stage, err := slot.beginReplace(policy, revision, highWater, bad)
		if stage != nil {
			stage.Abort()
		}
		if !errors.Is(err, mutationreceipt.ErrInvalidRetiredCatalogSnapshot) {
			t.Fatalf("noncanonical retired replacement = %v", err)
		}
	}
	if matches, current, err := slot.matchesSnapshot(policy, highWater, empty); err != nil || !matches || current != revision {
		t.Fatalf("rejected replacement changed slot = %t/%d/%v", matches, current, err)
	}
}

func TestRetiredReceiptCatalogSlotLookupManyPreservesIdentityAndClock(t *testing.T) {
	highWater := time.Date(2026, 9, 25, 2, 0, 0, 0, time.UTC).UnixMilli()
	policy := mutationreceipt.Config{
		Epoch: mutationreceipt.Epoch{0x71}, Retention: time.Hour,
		MaxEntries: 8, MaxBytes: 1 << 20,
	}
	state, id := mustRetiredCatalogSnapshot(t, policy, highWater, 0x72)
	slot, err := newRetiredReceiptCatalogSlot(policy, highWater, state)
	if err != nil {
		t.Fatal(err)
	}
	unknown, err := mutationreceipt.NewID(
		state.Epochs[0].Policy.Epoch,
		time.UnixMilli(highWater),
		[24]byte{0x73},
	)
	if err != nil {
		t.Fatal(err)
	}
	later := time.UnixMilli(highWater).Add(time.Minute)
	observations, err := slot.lookupMany(policy, []mutationreceipt.ID{id, unknown, id}, later)
	if err != nil {
		t.Fatal(err)
	}
	if len(observations) != 3 ||
		observations[0].Status != mutationreceipt.Confirmed ||
		observations[1].Status != mutationreceipt.NoLongerProvable ||
		observations[2].Status != mutationreceipt.Confirmed {
		t.Fatalf("retired lookup observations = %+v", observations)
	}
	snapshot, revision, err := slot.snapshot(policy, later.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.ClockHighWaterMillis != later.UnixMilli() || revision != 2 {
		t.Fatalf("retired lookup state = high-water %d, revision %d", snapshot.ClockHighWaterMillis, revision)
	}

	active, err := mutationreceipt.NewID(policy.Epoch, later, [24]byte{0x74})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := slot.lookupMany(
		policy,
		[]mutationreceipt.ID{id, active},
		later.Add(time.Minute),
	); got != nil || !errors.Is(err, mutationreceipt.ErrActiveEpochReceipt) {
		t.Fatalf("active-epoch lookup = %+v, %v", got, err)
	}
	after, afterRevision, err := slot.snapshot(policy, later.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(after, snapshot) || afterRevision != revision {
		t.Fatal("rejected retired lookup changed catalog state")
	}
}
