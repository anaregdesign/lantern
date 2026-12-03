package dataruntime

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/mutationreceipt"
)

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
	if _, err := slot.snapshot(policy, highWater-1); !errors.Is(
		err,
		mutationreceipt.ErrRetiredCatalogClockRollback,
	) {
		t.Fatalf("retired clock rollback = %v", err)
	}
	wrongPolicy := policy
	wrongPolicy.MaxEntries++
	if _, err := slot.snapshot(wrongPolicy, highWater); !errors.Is(
		err,
		mutationreceipt.ErrInvalidRetiredCatalogConfig,
	) {
		t.Fatalf("retired policy drift = %v", err)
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
	snapshot, err := slot.snapshot(policy, later.UnixMilli())
	if err != nil || snapshot.ClockHighWaterMillis != later.UnixMilli() {
		t.Fatalf("retired lookup state = high-water %d, %v", snapshot.ClockHighWaterMillis, err)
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
	after, err := slot.snapshot(policy, later.UnixMilli())
	if err != nil || !reflect.DeepEqual(after, snapshot) {
		t.Fatal("rejected retired lookup changed catalog state")
	}
}
