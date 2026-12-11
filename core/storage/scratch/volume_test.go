//go:build darwin || linux

package scratch

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"
)

func identifyVolume(file *os.File) (volumeIdentity, uint64, error) {
	raw, err := file.SyscallConn()
	if err != nil {
		return volumeIdentity{}, 0, err
	}
	return identifyVolumeConnection(raw)
}

func TestVolumeBudgetSharesCapacityAcrossDirectories(t *testing.T) {
	directory := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(directory, alias); err != nil {
		t.Fatal(err)
	}
	first, err := os.CreateTemp(directory, "scratch-*")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.Close() }()
	second, err := os.Open(alias)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = second.Close() }()
	_, block, err := identifyVolume(first)
	if err != nil {
		t.Fatal(err)
	}
	budget := NewVolumeBudget(3 * block)
	lease, err := budget.Reserve(t.Context(), first, block, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	if err := lease.CheckFile(second); err != nil {
		t.Fatal(err)
	}
	if _, err := budget.Reserve(t.Context(), second, 1, 1); !errors.Is(err, ErrVolumeBudget) {
		t.Fatalf("same-volume directory bypassed the charge: %v", err)
	}
	if sample := budget.Observe(); sample != (VolumeObservation{AccountedBytes: 3 * block, Refusals: 1}) {
		t.Fatalf("volume quota sample = %+v", sample)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(first.Name()); err != nil {
		t.Fatal(err)
	}
	lease.Release()
	lease.Release()
	if sample := budget.Observe(); sample != (VolumeObservation{Refusals: 1}) {
		t.Fatalf("released volume quota sample = %+v", sample)
	}
	retry, err := budget.Reserve(t.Context(), second, block, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer retry.Release()
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := budget.Reserve(canceled, second, block, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled reservation = %v", err)
	}
}

func TestVolumeBudgetAccountsForAcceptedWorkBeyondFreshCap(t *testing.T) {
	ctx := t.Context()
	dir, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dir.Close() })
	_, block, err := identifyVolume(dir)
	if err != nil {
		t.Fatal(err)
	}
	budget := NewVolumeBudget(3 * block)
	fresh, err := budget.Reserve(ctx, dir, block, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Release()
	accepted, err := budget.ReserveAccepted(ctx, dir, block, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer accepted.Release()
	if got := budget.Observe(); got != (VolumeObservation{AccountedBytes: 6 * block}) {
		t.Fatalf("accepted scratch was not charged: %+v", got)
	}
	if lease, err := budget.ReserveAccepted(ctx, dir, math.MaxUint64, 1); lease != nil || err == nil || errors.Is(err, ErrVolumeBudget) {
		t.Fatalf("overflowing accepted lease: %v, %v", lease, err)
	}
	if _, err := budget.Reserve(ctx, dir, block, 1); !errors.Is(err, ErrVolumeBudget) {
		t.Fatalf("fresh capacity with accepted charge above the cap: %v", err)
	}
	fresh.Release()
	if _, err := budget.Reserve(ctx, dir, block, 1); !errors.Is(err, ErrVolumeBudget) {
		t.Fatalf("fresh capacity with accepted charge equal to the cap: %v", err)
	}
	accepted.Release()
	retry, err := budget.Reserve(ctx, dir, block, 1)
	if err != nil {
		t.Fatal(err)
	}
	retry.Release()
	if got := budget.Observe(); got != (VolumeObservation{Refusals: 2}) {
		t.Fatalf("completed reservations retained capacity: %+v", got)
	}
}

func TestVolumeBudgetSeparatesFilesystems(t *testing.T) {
	one, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = one.Close() }()
	two, err := os.Open("/dev")
	if err != nil {
		t.Skipf("no second mounted filesystem available: %v", err)
	}
	defer func() { _ = two.Close() }()
	first, block1, err := identifyVolume(one)
	if err != nil {
		t.Fatal(err)
	}
	second, block2, err := identifyVolume(two)
	if err != nil || second == first {
		t.Skipf("no second identifiable filesystem available: %v", err)
	}
	capacity := 3 * max(block1, block2)
	budget := NewVolumeBudget(capacity)
	firstLease, err := budget.Reserve(t.Context(), one, capacity-2*block1, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer firstLease.Release()
	if err := firstLease.CheckFile(two); err == nil {
		t.Fatal("one volume lease covered a file on another filesystem")
	}
	secondLease, err := budget.Reserve(t.Context(), two, block2, 1)
	if err != nil {
		t.Fatal(err)
	}
	secondLease.Release()
}
