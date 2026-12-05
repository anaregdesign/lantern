//go:build darwin || linux

package scratch

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestVolumePendingDirectorySurvivesPathReplacement(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "db")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
	connection, err := file.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	budget := NewVolumeBudget(1 << 20)
	node := [16]byte{1}
	if finish, err := budget.ReserveRecoverableDirectory(ctx, connection, t.TempDir(), node, 4096, 1); err == nil || finish != nil {
		t.Fatalf("accepted mismatched writer directory: %v", err)
	}
	finish, err := budget.ReserveRecoverableDirectory(ctx, connection, path, node, 4096, 1)
	if err != nil {
		t.Fatal(err)
	}
	finish(false)
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	before := budget.Observe().AccountedBytes
	if before == 0 {
		t.Fatal("deferred recovery dropped the volume charge")
	}
	old := path + "-old"
	if err := os.Rename(path, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := budget.ResolveDirectory(path, node, true); err != nil {
		t.Fatal(err)
	}
	if err := budget.ResolveDirectory(old, [16]byte{2}, true); !errors.Is(err, errDirectoryRecovery) {
		t.Fatalf("accepted wrong owner on exact directory: %v", err)
	}
	if got := budget.Observe().AccountedBytes; got != before {
		t.Fatalf("replacement directory or foreign owner released %d bytes", before-got)
	}
	if err := budget.ResolveDirectory(old, node, true); err != nil {
		t.Fatal(err)
	}
	if got := budget.Observe().AccountedBytes; got != 0 {
		t.Fatalf("original directory left %d reserved bytes", got)
	}
}
