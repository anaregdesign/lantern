package rowrun

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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

func TestRowSortStorageRootSpillsOutsideInventory(t *testing.T) {
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(parent, "graph")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	sorter := NewAtStorageRoot(t.Context(), root, 4, nil)
	t.Cleanup(func() {
		if err := sorter.Close(); err != nil {
			t.Error(err)
		}
	})
	for i := range maxPendingEntries + 1 {
		if err := sorter.Set(binary.BigEndian.AppendUint32(nil, uint32(i)), nil, false); err != nil {
			t.Fatal(err)
		}
	}
	if err := sorter.Seal(); err != nil || sorter.run == nil {
		t.Fatalf("did not spill: %v", err)
	}
	path := sorter.run.file.Name()
	if filepath.IsAbs(path) {
		if filepath.Dir(path) != parent {
			t.Fatalf("fallback run was not created in the sibling directory: %q", path)
		}
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("fallback has a live name: %v", err)
		}
	}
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
		}, 0)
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
	workspace := NewWorkspace(1, 1)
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
	}, 0)
	if !errors.Is(err, failure) {
		t.Fatalf("writeRun returned %v", err)
	}
	if got := workspace.Observe(); got != (WorkspaceObservation{PeakOpenFiles: 1, PeakEncodedBytes: 8206}) {
		t.Fatalf("failed run retained workspace: %+v", got)
	}
}

func TestRowRunWorkspaceReleasesMergeInputsOnCorruption(t *testing.T) {
	workspace := NewWorkspace(1, 3)
	sort := New(t.Context(), t.TempDir(), 1<<20, &workspace)
	one := func(key string) *rowRun {
		t.Helper()
		run, err := sort.writeRun(func(yield func(Edit, error) bool) {
			yield(Edit{Key: key, Deleted: true}, nil)
		}, 0)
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

func TestRowSortCapsCarryWithSealedPeerAndKeepsLatestEdits(t *testing.T) {
	const levels, files = 2, 6
	dir := t.TempDir()
	workspace := NewWorkspace(levels, files)
	primary, auxiliary := New(t.Context(), dir, 64, &workspace), New(t.Context(), dir, 64, &workspace)
	defer func() {
		if err := errors.Join(primary.Close(), auxiliary.Close()); err != nil {
			t.Error(err)
		}
		if got := workspace.Observe(); got.OpenFiles != 0 || got.EncodedBytes != 0 || workspace.opening != 0 {
			t.Errorf("unreleased carry workspace %+v", got)
		}
	}()
	set := func(sort *Sorter, key, value string, deleted bool) {
		t.Helper()
		if err := sort.Set([]byte(key), []byte(value), deleted); err != nil {
			t.Fatal(err)
		}
	}
	flush := func(sort *Sorter) {
		t.Helper()
		if err := sort.flush(); err != nil {
			t.Fatal(err)
		}
	}
	set(primary, "delete", "old", false)
	set(primary, "overwrite", "older", false)
	flush(primary)
	set(auxiliary, "floor", "other sealed sorter", false)
	flush(auxiliary)
	if err := errors.Join(primary.Seal(), auxiliary.Seal()); err != nil {
		t.Fatal(err)
	}
	const updates = 16
	for i := range updates {
		value := fmt.Sprintf("%02d", i)
		set(primary, value, value, false)
		set(primary, "overwrite", value, false)
		if i == 0 || i == updates-1 {
			set(primary, "delete", "", true)
		}
		flush(primary)
		if len(primary.levels) > levels || workspace.Observe().OpenFiles > files {
			t.Fatalf("carry exceeded shared descriptor bound at update %d: %+v", i, workspace.Observe())
		}
	}
	if err := primary.Seal(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		var count int
		for edit, err := range primary.Rows() {
			if err != nil {
				t.Fatal(err)
			}
			want := Edit{Key: fmt.Sprintf("%02d", count), Value: []byte(fmt.Sprintf("%02d", count))}
			switch count {
			case updates:
				want = Edit{Key: "delete", Deleted: true}
			case updates + 1:
				want = Edit{Key: "overwrite", Value: []byte("15")}
			}
			if edit.Key != want.Key || !bytes.Equal(edit.Value, want.Value) || edit.Deleted != want.Deleted {
				t.Fatalf("edit %d = %+v, want %+v", count, edit, want)
			}
			count++
		}
		if count != updates+2 {
			t.Fatalf("only %d edits after capped carries", count)
		}
	}
	for edit, err := range auxiliary.Rows() {
		if err != nil || edit.Key != "floor" || string(edit.Value) != "other sealed sorter" {
			t.Fatalf("auxiliary changed during primary carries: %+v/%v", edit, err)
		}
	}
	if got := workspace.Observe(); got.OpenFiles != 2 || got.PeakOpenFiles != files {
		t.Fatalf("test did not exercise the overlapping descriptor ceiling: %+v", got)
	}
}

func TestRowRunWorkspaceRefusesBeforeOpenAndReleasesFailedReservation(t *testing.T) {
	dir := t.TempDir()
	workspace := NewWorkspace(1, 1)
	missing := New(t.Context(), filepath.Join(dir, "missing", "db"), 128, &workspace)
	write := func(yield func(Edit, error) bool) { yield(Edit{Key: "a", Value: []byte("new")}, nil) }
	if _, err := missing.writeRun(write, 0); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed open = %v", err)
	}
	if got := workspace.Observe(); got != (WorkspaceObservation{}) || workspace.opening != 0 {
		t.Fatalf("file-open failure retained a slot: %+v", got)
	}
	// A reserved slot must stop the second sorter before it reaches even an
	// invalid directory. Open-file metrics still count only opened files.
	if err := workspace.reserveOpen(); err != nil {
		t.Fatal(err)
	}
	if _, err := missing.writeRun(write, 0); !errors.Is(err, errWorkspaceOpenFiles) {
		t.Fatalf("second sorter bypassed an in-flight reservation: %v", err)
	}
	workspace.finishOpen(false)
	sort := New(t.Context(), dir, 128, &workspace)
	for range 2 {
		run, err := sort.writeRun(write, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := missing.writeRun(write, 0); !errors.Is(err, errWorkspaceOpenFiles) {
			t.Fatalf("second sorter bypassed an open descriptor: %v", err)
		}
		if err := run.close(); err != nil {
			t.Fatal(err)
		}
	}
	if got := workspace.Observe(); got.OpenFiles != 0 || got.PeakOpenFiles != 1 || got.EncodedBytes != 0 || workspace.opening != 0 {
		t.Fatalf("released descriptor workspace = %+v", got)
	}
}
