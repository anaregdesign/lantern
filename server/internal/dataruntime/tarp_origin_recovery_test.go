package dataruntime

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/anaregdesign/lantern/core/hlc"
)

func TestOriginRecoveryScratchReservesBeforeBuildAndRefundsAfterCleanup(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	var scratch originRecoveryScratch
	witness := tarpOriginWitness{count: 2}
	if builder, err := scratch.newBuilder(ctx, filepath.Join(dir, "missing"), witness); builder != nil || !errors.Is(err, os.ErrNotExist) || scratch.reserved.Load() != 0 {
		t.Fatalf("failed open retained a scratch lease: %d/%v", scratch.reserved.Load(), err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if builder, err := scratch.newBuilder(canceled, dir, witness); builder != nil || !errors.Is(err, context.Canceled) || scratch.reserved.Load() != 0 {
		t.Fatalf("canceled builder retained a scratch lease: %d/%v", scratch.reserved.Load(), err)
	}
	overflow := tarpOriginWitness{count: uint64(math.MaxInt64)/originRecoveryRecordBytes + 1}
	if builder, err := scratch.newBuilder(ctx, dir, overflow); builder != nil || !errors.Is(err, errInvalidTarpOriginProof) || scratch.reserved.Load() != 0 {
		t.Fatalf("impossible witness acquired scratch: %d/%v", scratch.reserved.Load(), err)
	}
	builder, err := scratch.newBuilder(ctx, dir, witness)
	if err != nil {
		t.Fatal(err)
	}
	defer builder.close()
	want := witness.count * originRecoveryRecordBytes
	if reserved := scratch.reserved.Load(); reserved != want {
		t.Fatalf("scratch before first row = %d bytes, want %d", reserved, want)
	}
	image := builder.image
	originalPath := image.path
	// Simulate a named file whose directory entry cannot be removed after
	// close. Cleanup must retain the charge until the removal is confirmed.
	stuck := t.TempDir()
	if err := os.WriteFile(filepath.Join(stuck, "child"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	image.path = stuck
	if err := image.close(); err == nil || scratch.reserved.Load() != want {
		t.Fatalf("failed unlink returned scratch early: %d/%v", scratch.reserved.Load(), err)
	}
	image.path = originalPath
	for range 2 {
		if err := image.close(); err != nil || scratch.reserved.Load() != 0 {
			t.Fatalf("confirmed cleanup retained scratch: %d/%v", scratch.reserved.Load(), err)
		}
	}
}

func TestOriginRecoveryScratchHoldsOldAndNewThroughReaderAndReplacement(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	var state tarpOriginRecovery
	id := hlc.NodeID{1}
	build := func(seq uint64) (*originRecoveryImage, tarpAcknowledgedOrigins, OriginState) {
		t.Helper()
		row := OriginState{Origin: id, LastSeq: seq, LastHLC: hlc.Timestamp{WallNs: int64(seq), NodeID: id}}
		var proof tarpOriginProofBuilder
		if err := proof.add(id, encodeTarpOrigin(seq, row.LastHLC)); err != nil {
			t.Fatal(err)
		}
		root, err := proof.finish()
		if err != nil {
			t.Fatal(err)
		}
		witness := tarpOriginWitness{tip: seq, count: 1, root: root}
		image, err := state.scratch.build(ctx, dir, witness, func(accept func(OriginState) error) error { return accept(row) })
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = image.close() })
		return image, tarpAcknowledgedOrigins{tarpOriginWitness: witness}, row
	}
	base, prior, previous := build(1)
	state.adoptInitial(base)
	next, after, current := build(2)
	entered, release := make(chan struct{}), make(chan struct{})
	finishRead := sync.OnceFunc(func() { close(release) })
	var workers sync.WaitGroup
	defer func() {
		finishRead()
		workers.Wait()
		_ = state.close()
	}()
	readDone := make(chan error, 1)
	workers.Go(func() {
		owned, err := state.visit(ctx, &prior, func(row OriginState) error {
			if row != previous {
				t.Errorf("old reader received %+v, want %+v", row, previous)
			}
			close(entered)
			<-release
			return nil
		})
		if !owned {
			t.Error("old reader lost the acknowledged image")
		}
		readDone <- err
	})
	select {
	case <-entered:
	case err := <-readDone:
		t.Fatalf("reader did not acquire the acknowledged image: %v", err)
	}
	if state.mu.TryLock() {
		state.mu.Unlock()
		t.Fatal("Origin reader did not pin the selected recovery image")
	}
	replaced := make(chan *originRecoveryImage, 1)
	workers.Go(func() {
		old, ok := state.replace(next, after)
		if !ok {
			t.Error("replacement lost its sealed image")
		}
		replaced <- old
	})
	select {
	case <-replaced:
		t.Fatal("replacement retired the image before its reader finished")
	default:
	}
	if reserved := state.scratch.reserved.Load(); reserved != 2*originRecoveryRecordBytes {
		t.Fatalf("overlap reserved %d bytes", reserved)
	}
	finishRead()
	if err := <-readDone; err != nil {
		t.Fatal(err)
	}
	old := <-replaced
	if old != base || state.scratch.reserved.Load() != 2*originRecoveryRecordBytes {
		t.Fatal("published replacement released the retired file before close")
	}
	if err := old.close(); err != nil || state.scratch.reserved.Load() != originRecoveryRecordBytes {
		t.Fatalf("retired image lease = %d/%v", state.scratch.reserved.Load(), err)
	}
	if owned, err := state.visit(ctx, &after, func(row OriginState) error {
		if row != current {
			t.Errorf("selected row = %+v, want %+v", row, current)
		}
		return nil
	}); !owned || err != nil {
		t.Fatalf("replacement image ownership = %t/%v", owned, err)
	}
	if err := state.close(); err != nil || state.scratch.reserved.Load() != 0 {
		t.Fatalf("shutdown retained scratch = %d/%v", state.scratch.reserved.Load(), err)
	}
}
