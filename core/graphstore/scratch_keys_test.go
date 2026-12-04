package graphstore

import (
	"context"
	"errors"
	"iter"
	"os"
	"os/exec"
	"testing"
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
