//go:build linux || darwin

package dataruntime

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestOriginScratchDoesNotRemoveSubstitutedEntries(t *testing.T) {
	for _, directory := range []bool{false, true} {
		name := "file"
		if directory {
			name = "workspace"
		}

		t.Run(name, func(t *testing.T) {
			ctx, graph := t.Context(), t.TempDir()
			var owner originRecoveryScratch
			allow := blockOriginScratchUnlink(&owner)
			t.Cleanup(func() {
				if err := owner.files.close(); err != nil {
					t.Error(err)
				}
			})
			if file, err := owner.files.open(ctx, graph); file != nil || !errors.Is(err, errTestOriginUnlink) {
				t.Fatalf("early unlink fault did not stop creation: %v/%v", file, err)
			}
			work := requireEmptyOriginScratch(t, &owner, graph)
			path := work.file.Name()
			if directory {
				path = work.dir.Name()
			}
			moved := path + ".moved"
			if err := os.Rename(path, moved); err != nil {
				t.Fatal(err)
			}
			if directory {
				// An unrelated empty directory must not be deleted to
				// make room, even without any unknown payload in it.
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(path, nil, 0600); err != nil {
				t.Fatal(err)
			}
			allow()
			for range 2 {
				if file, err := owner.files.open(ctx, graph); file != nil || !errors.Is(err, errOriginScratchIdentity) ||
					owner.files.pending != work {
					t.Fatalf("substitution reused or replaced the owned slot: %v/%v", file, err)
				}
			}

			if _, err := os.Stat(moved); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(path); err != nil {
				t.Fatalf("unowned replacement was not preserved: %v", err)
			}
			if err := os.Rename(moved, path); err != nil {
				t.Fatal(err)
			}
			file, err := owner.files.open(ctx, graph)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = file.Close() }()
			var status unix.Stat_t
			if err := unix.Fstat(int(file.Fd()), &status); err != nil || status.Nlink != 0 ||
				owner.files.pending != nil {
				t.Fatalf("verified cleanup did not restore anonymous admission: links=%d, %v", status.Nlink, err)
			}
			if _, err := os.Lstat(filepath.Join(filepath.Dir(graph), originScratchSibling(filepath.Base(graph)))); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("anonymous fallback left a workspace: %v", err)
			}
		})
	}
}

func TestOriginScratchRejectsAnotherFilesystem(t *testing.T) {
	graph, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = graph.Close() }()
	other, err := os.Open("/dev")
	if err != nil {
		t.Skipf("no second filesystem available: %v", err)
	}
	defer func() { _ = other.Close() }()
	var first, second unix.Stat_t
	if err := errors.Join(unix.Fstat(int(graph.Fd()), &first), unix.Fstat(int(other.Fd()), &second)); err != nil {
		t.Fatal(err)
	}
	if first.Dev == second.Dev {
		t.Skip("no distinct test filesystem")
	}
	if _, err := verifyOriginScratchParent(graph, other, filepath.Base(graph.Name())); !errors.Is(err, errOriginScratchVolume) {
		t.Fatalf("cross-volume fallback did not refuse at the volume boundary: %v", err)
	}
}
