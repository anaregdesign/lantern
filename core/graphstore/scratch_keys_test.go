package graphstore

import (
	"context"
	"encoding/binary"
	"errors"
	"iter"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/storage/scratch"
)

func TestVerifyOrderedScratchKeysPreservesDuplicatesAcrossRuns(t *testing.T) {
	dir := t.TempDir()
	const rows = 9_000
	seen := 0
	err := VerifyOrderedScratchKeys(t.Context(), dir, 2, rows+1, func(add func([]byte) error) error {
		for range rows {
			if err := add([]byte("zz")); err != nil {
				return err
			}
		}
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
			t.Fatalf("active scratch runs left names: %v/%v", entries, err)
		}
		return add([]byte("aa"))
	}, func(key string) error {
		want := "zz"
		if seen == 0 {
			want = "aa"
		}
		if key != want {
			t.Fatalf("key %d = %q, want %q", seen, key, want)
		}
		seen++
		return nil
	})
	if err != nil || seen != rows+1 {
		t.Fatalf("visited %d scratch keys: %v", seen, err)
	}
}

func TestVerifyOrderedScratchKeysCleansInterruptedRuns(t *testing.T) {
	const (
		scratchEnv = "LANTERN_TEST_ORDERED_KEYS_INTERRUPTED_DIRECTORY"
		exitCode   = 89
	)
	if dir := os.Getenv(scratchEnv); dir != "" {
		err := VerifyOrderedScratchKeys(t.Context(), dir, 1, 5_000, func(add func([]byte) error) error {
			for range 5_000 {
				if err := add([]byte{1}); err != nil {
					return err
				}
			}
			os.Exit(exitCode) // The first sorted run has spilled and defers cannot run.
			return nil
		}, func(string) error { return nil })
		t.Fatalf("scratch build did not exit: %v", err)
	}
	dir := t.TempDir()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.CommandContext(t.Context(), executable, "-test.run=^TestVerifyOrderedScratchKeysCleansInterruptedRuns$")
	child.Env = append(os.Environ(), scratchEnv+"="+dir)
	var exited *exec.ExitError
	if output, err := child.CombinedOutput(); !errors.As(err, &exited) || exited.ExitCode() != exitCode {
		t.Fatalf("interrupted child = %v (%s)", err, output)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("interrupted scratch run left names: %v/%v", entries, err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err = VerifyOrderedScratchKeys(ctx, dir, 1, 5_000, func(add func([]byte) error) error {
		for range 5_000 {
			if err := add([]byte{1}); err != nil {
				return err
			}
		}
		cancel()
		return nil
	}, func(string) error {
		t.Fatal("canceled scratch run reached the verifier")
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled scratch run = %v", err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("canceled scratch run left names: %v/%v", entries, err)
	}
}

func TestWithOrderedScratchKeysDiscardsUnneededRuns(t *testing.T) {
	dir := t.TempDir()
	const rows = 5_000
	err := WithOrderedScratchKeys(t.Context(), dir, 1, rows, func(add func([]byte) error) (bool, error) {
		for range rows {
			if err := add([]byte("a")); err != nil {
				return false, err
			}
		}
		return false, nil
	}, func(iter.Seq2[string, error]) error {
		t.Fatal("discarded keys reached the sealed consumer")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("discarded scratch run left names: %v/%v", entries, err)
	}
}

func TestWithOrderedScratchKeysReleasesMergeInputsOnVolumeRefusal(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	db, err := Open(ctx, dir, hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	directory, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	probe := scratch.NewVolumeBudget(1 << 20)
	unit, err := probe.Reserve(ctx, directory, 0, 1)
	if err != nil {
		t.Fatal(errors.Join(err, directory.Close()))
	}
	block := probe.Observe().AccountedBytes / 2
	unit.Release()
	if err := directory.Close(); err != nil {
		t.Fatal(err)
	}
	const resident, width, rowBytes = 4096, 8, 8 + 8 + 13
	charge := func(n uint64) uint64 { return ((n*rowBytes+block-1)/block + 2) * block }
	first := charge(resident)
	limit := first + charge(1) + charge(resident+1) - 1
	budget := scratch.NewVolumeBudget(limit)
	if err := db.SetVolumeBudget(budget); err != nil {
		t.Fatal(err)
	}
	var firstRun uint64
	err = db.WithOrderedScratchKeys(ctx, width, resident+1, func(add func([]byte) error) (bool, error) {
		var key [width]byte
		for range resident + 1 {
			if err := add(key[:]); err != nil {
				return false, err
			}
		}
		firstRun = budget.Observe().AccountedBytes
		return true, nil
	}, func(iter.Seq2[string, error]) error {
		t.Fatal("merge refusal must precede catalog use")
		return nil
	})
	t.Logf("merge refusal: limit=%d first run=%d inputs=%d output=%d final=%+v",
		limit, firstRun, first+charge(1), charge(resident+1), budget.Observe())
	if !errors.Is(err, scratch.ErrVolumeBudget) || firstRun != first ||
		budget.Observe() != (scratch.VolumeObservation{Refusals: 1}) {
		t.Fatalf("merge refusal kept scratch or did not reach the merge: first run=%d volume=%+v err=%v",
			firstRun, budget.Observe(), err)
	}
}

func TestVerifyOrderedScratchKeysChargesOnlySpilledProofs(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db, err := Open(ctx, dir, hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	const capacity = 4 << 20
	budget := scratch.NewVolumeBudget(capacity)
	if err := db.SetVolumeBudget(budget); err != nil {
		t.Fatal(err)
	}
	directory, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = directory.Close() }()
	connection, err := directory.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	holder, err := budget.ReserveConnection(ctx, connection, capacity, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()

	const keyWidth = 32
	verify := func(ctx context.Context, rows uint64, onFirst func()) error {
		t.Helper()
		var seen uint64
		err := db.VerifyOrderedScratchKeys(ctx, keyWidth, rows, func(add func([]byte) error) error {
			var key [keyWidth]byte
			for order := rows; order > 0; order-- {
				binary.BigEndian.PutUint64(key[:], order)
				if err := add(key[:]); err != nil {
					return err
				}
			}
			return nil
		}, func(key string) error {
			if seen == 0 {
				onFirst()
			}
			seen++
			if got := binary.BigEndian.Uint64([]byte(key)); got != seen {
				t.Fatalf("sorted scratch key %d = %d", seen, got)
			}
			return nil
		})
		if err == nil && seen != rows {
			t.Fatalf("verified %d of %d keys", seen, rows)
		}
		return err
	}
	if err := verify(ctx, 2, func() {
		if got := budget.Observe(); got != (scratch.VolumeObservation{AccountedBytes: capacity}) {
			t.Fatalf("resident proof acquired a lease under pressure: %+v", got)
		}
	}); err != nil {
		t.Fatal(err)
	}
	const spilled = 9000
	if err := verify(ctx, spilled, func() { t.Fatal("refused spill reached verification") }); !errors.Is(err, scratch.ErrVolumeBudget) {
		t.Fatalf("spilled proof under pressure = %v", err)
	}
	holder.Release()

	checkCharge := func() {
		if got := budget.Observe(); got.AccountedBytes == 0 || got.Refusals != 1 {
			t.Fatalf("sealed proof lost its volume custody: %+v", got)
		}
	}
	if err := verify(ctx, spilled, checkCharge); err != nil {
		t.Fatal(err)
	}
	if got := budget.Observe(); got != (scratch.VolumeObservation{Refusals: 1}) {
		t.Fatalf("completed proof retained a lease: %+v", got)
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := verify(cancelCtx, spilled, func() {
		checkCharge()
		cancel()
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted proof = %v", err)
	}
	if got := budget.Observe(); got != (scratch.VolumeObservation{Refusals: 1}) {
		t.Fatalf("interrupted proof retained a lease: %+v", got)
	}
}

func TestVerifyAcceptedOrderedScratchKeysChargesSpillsAtExhaustedFreshCapacity(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db, err := Open(ctx, filepath.Join(dir, "graph"), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	budget := scratch.NewVolumeBudget(0)
	if err := db.SetVolumeBudget(budget); err != nil {
		t.Fatal(err)
	}
	workspace := filepath.Join(dir, "receipt-proof")
	prepare := func() error { return os.Mkdir(workspace, 0o700) }
	const width = 8
	verify := func(ctx context.Context, rows uint64, visit func(string) error) error {
		return db.VerifyAcceptedOrderedScratchKeysWithSpillDirectory(ctx, workspace, prepare, width, rows, func(add func([]byte) error) error {
			var key [width]byte
			for n := rows; n > 0; n-- {
				binary.BigEndian.PutUint64(key[:], n)
				if err := add(key[:]); err != nil {
					return err
				}
			}
			return nil
		}, visit)
	}
	if err := verify(ctx, 2, func(string) error {
		if got := budget.Observe(); got != (scratch.VolumeObservation{}) {
			t.Fatalf("resident accepted proof charged scratch: %+v", got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(workspace); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("resident accepted proof created workspace: %v", err)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := verify(ctx, 9_000, func(key string) error {
		if got := budget.Observe(); got.AccountedBytes == 0 || got.Refusals != 0 || binary.BigEndian.Uint64([]byte(key)) != 1 {
			t.Fatalf("spilled accepted proof lacked a sorted charged run: %+v", got)
		}
		cancel()
		return ctx.Err()
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("accepted proof at zero fresh capacity: %v", err)
	}
	files, err := os.ReadDir(workspace)
	if got := budget.Observe(); got != (scratch.VolumeObservation{}) || err != nil || len(files) != 0 {
		t.Fatalf("interrupted accepted proof retained charge or run: %+v, %v, %v", got, files, err)
	}
}
