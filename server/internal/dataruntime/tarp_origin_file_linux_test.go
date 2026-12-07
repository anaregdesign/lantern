package dataruntime

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestOriginScratchPrefersLinuxUnnamedFile(t *testing.T) {
	graph := t.TempDir()
	probe, err := unix.Open(graph, unix.O_TMPFILE|unix.O_EXCL|unix.O_RDWR|unix.O_CLOEXEC, 0600)
	if errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EISDIR) || errors.Is(err, unix.ENOENT) {
		t.Skipf("test filesystem does not support Linux O_TMPFILE: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Close(probe); err != nil {
		t.Fatal(err)
	}
	sibling := filepath.Join(filepath.Dir(graph), originScratchSibling(filepath.Base(graph)))
	if err := os.Mkdir(sibling, 0700); err != nil {
		t.Fatal(err)
	}
	var files originScratchFiles
	f, err := files.open(t.Context(), graph)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var file, directory unix.Stat_t
	if err := errors.Join(unix.Fstat(int(f.Fd()), &file), unix.Stat(graph, &directory)); err != nil ||
		file.Nlink != 0 || file.Dev != directory.Dev {
		t.Fatalf("wanted an unnamed file on the Graph filesystem: links=%d device=%d, want %d, %v",
			file.Nlink, file.Dev, directory.Dev, err)
	}
	names, err := os.ReadDir(graph)
	if err != nil || len(names) != 0 {
		t.Fatalf("anonymous creation changed the inventory: %v/%v", names, err)
	}
	if _, err := os.Stat(sibling); err != nil {
		t.Fatalf("unnamed creation modified a foreign workspace: %v", err)
	}
	t.Logf("O_TMPFILE succeeded on device %d without touching the foreign sibling", file.Dev)
}
