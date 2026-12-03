package rowrun

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"testing"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
)

func TestRowSortSpillsAndRewindsFinalEdits(t *testing.T) {
	dir := t.TempDir()
	sort := New(t.Context(), dir, 1<<20, nil)
	t.Cleanup(func() {
		if err := sort.Close(); err != nil {
			t.Error(err)
		}
	})
	for i := uint32(1); i <= 3*maxPendingEntries; i++ {
		key := binary.BigEndian.AppendUint32(nil, i)
		if err := sort.Set(key, key, false); err != nil {
			t.Fatal(err)
		}
	}
	key := binary.BigEndian.AppendUint32(nil, 1)
	if err := sort.Set(key, nil, true); err != nil {
		t.Fatal(err)
	}
	if err := sort.Seal(); err != nil || sort.run == nil {
		t.Fatalf("did not spill: %v", err)
	}
	for range 2 {
		var count uint32
		for row, err := range sort.Rows() {
			count++
			if err != nil || binary.BigEndian.Uint32([]byte(row.Key)) != count {
				t.Fatalf("row %d: %+v, %v", count, row, err)
			}
			if count == 1 && (!row.Deleted || len(row.Value) != 0) || count > 1 && (row.Deleted || !bytes.Equal(row.Value, []byte(row.Key))) {
				t.Fatalf("row %d did not retain its final edit: %+v", count, row)
			}
		}
		if count != 3*maxPendingEntries {
			t.Fatalf("row count %d", count)
		}
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("spool left linked scratch: %v, %v", entries, err)
	}
	if _, err := sort.run.file.WriteAt([]byte{1}, 13); err != nil {
		t.Fatal(err)
	}
	for _, err := range sort.Rows() {
		if !errors.Is(err, rowcodec.ErrInvalidRow) {
			t.Fatalf("spool corruption produced %v", err)
		}
		return
	}
	t.Fatal("missing spool corruption error")
}

func TestRowSortCanceledRead(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var workspace Workspace
	sort := New(ctx, t.TempDir(), 1<<20, &workspace)
	defer func() {
		if err := sort.Close(); err != nil {
			t.Error(err)
		}
		want := WorkspaceObservation{PeakOpenFiles: 1, PeakEncodedBytes: 21}
		if got := workspace.Observe(); got != want {
			t.Errorf("canceled run workspace = %+v, want %+v", got, want)
		}
	}()
	if err := sort.Set([]byte("row"), []byte("value"), false); err != nil {
		t.Fatal(err)
	}
	if err := sort.flush(); err != nil {
		t.Fatal(err)
	}
	if err := sort.Seal(); err != nil {
		t.Fatal(err)
	}
	cancel()
	for _, err := range sort.Rows() {
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled read returned %v", err)
		}
		return
	}
	t.Fatal("canceled spool did not report cancellation")
}

func TestRowRunWorkspaceCountsOverlappingMergeAndSorter(t *testing.T) {
	dir := t.TempDir()
	var workspace Workspace
	base := New(t.Context(), dir, 1<<20, &workspace)
	aux := New(t.Context(), dir, 1<<20, &workspace)
	write := func(sorter *Sorter, edits ...Edit) *rowRun {
		t.Helper()
		run, err := sorter.writeRun(func(yield func(Edit, error) bool) {
			for _, edit := range edits {
				if !yield(edit, nil) {
					return
				}
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	older := write(base, Edit{Key: "a", Value: []byte("old")}, Edit{Key: "b", Deleted: true})
	newer := write(base, Edit{Key: "a", Value: []byte("new")}, Edit{Key: "c", Value: []byte("value")})
	aux.run = write(aux, Edit{Key: "x", Value: []byte("auxiliary")})
	defer func() {
		if aux.run != nil {
			_ = aux.Close()
		}
	}()
	input := uint64(older.size + newer.size + aux.run.size)
	if got := workspace.Observe(); got != (WorkspaceObservation{OpenFiles: 3, EncodedBytes: input, PeakOpenFiles: 3, PeakEncodedBytes: input}) {
		t.Fatalf("simultaneous input runs = %+v", got)
	}
	var err error
	base.run, err = base.merge(older, newer)
	if err != nil {
		t.Fatal(err)
	}
	var merged []Edit
	for row, err := range base.Rows() {
		if err != nil {
			t.Fatal(err)
		}
		merged = append(merged, row)
	}
	if len(merged) != 3 || string(merged[0].Value) != "new" || !merged[1].Deleted || string(merged[2].Value) != "value" {
		t.Fatalf("changed merged postimage: %+v", merged)
	}
	output := uint64(base.run.size)
	want := WorkspaceObservation{
		OpenFiles: 2, EncodedBytes: output + uint64(aux.run.size), PeakOpenFiles: 4, PeakEncodedBytes: input + output,
	}
	if got := workspace.Observe(); got != want {
		t.Fatalf("merged workspace = %+v, want %+v", got, want)
	}
	err = errors.Join(base.Close(), aux.Close())
	base.run, aux.run = nil, nil
	if err != nil {
		t.Fatal(err)
	}
	want.OpenFiles, want.EncodedBytes = 0, 0
	if got := workspace.Observe(); got != want {
		t.Fatalf("released workspace = %+v, want %+v", got, want)
	}
}

func TestRowRunWorkspaceReleasesPartialOutputOnFailure(t *testing.T) {
	var workspace Workspace
	sort := New(t.Context(), t.TempDir(), 1<<20, &workspace)
	failure := errors.New("abort input after the first encoded record")
	row := Edit{Key: "a", Value: make([]byte, 8192)}
	_, err := sort.writeRun(func(yield func(Edit, error) bool) {
		if !yield(row, nil) {
			t.Fatal("could not prepare the first row")
		}
		want := WorkspaceObservation{OpenFiles: 1, EncodedBytes: 8206, PeakOpenFiles: 1, PeakEncodedBytes: 8206}
		if got := workspace.Observe(); got != want {
			t.Fatalf("partial run = %+v, want %+v", got, want)
		}
		yield(Edit{}, failure)
	})
	if !errors.Is(err, failure) {
		t.Fatalf("writeRun returned %v", err)
	}
	if got := workspace.Observe(); got != (WorkspaceObservation{PeakOpenFiles: 1, PeakEncodedBytes: 8206}) {
		t.Fatalf("failed run retained workspace: %+v", got)
	}
}

func TestRowRunWorkspaceReleasesMergeInputsOnCorruption(t *testing.T) {
	var workspace Workspace
	sort := New(t.Context(), t.TempDir(), 1<<20, &workspace)
	one := func(key string) *rowRun {
		t.Helper()
		run, err := sort.writeRun(func(yield func(Edit, error) bool) {
			yield(Edit{Key: key, Deleted: true}, nil)
		})
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	older, newer := one("a"), one("b")
	if _, err := older.file.WriteAt([]byte("c"), 13); err != nil {
		t.Fatal(err)
	}
	if _, err := sort.merge(older, newer); !errors.Is(err, rowcodec.ErrInvalidRow) {
		t.Fatalf("corrupt merge returned %v", err)
	}
	want := WorkspaceObservation{PeakOpenFiles: 3, PeakEncodedBytes: 28}
	if got := workspace.Observe(); got != want {
		t.Fatalf("failed merge workspace = %+v, want %+v", got, want)
	}
}
