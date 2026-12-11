package backup

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/anaregdesign/lantern/core/privatefile"
)

func TestNativeReceiptSnapshotSpoolSibling(t *testing.T) {
	root := t.TempDir()
	directory := filepath.Join(root, "graph")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	anchor, err := os.Open(directory)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = anchor.Close() }()
	open := func(role receiptSnapshotSpoolRole) (*os.File, error) {
		return privatefile.OpenUnlinkedSibling(anchor, createReceiptSnapshotSpoolSibling(role))
	}

	canonicalName := filepath.Join(root, receiptSnapshotSpoolSibling("graph", receiptSnapshotCanonical))
	originName := filepath.Join(root, receiptSnapshotSpoolSibling("graph", receiptSnapshotCountedOrigins))
	if err := os.WriteFile(originName, []byte("unowned"), 0o600); err != nil {
		t.Fatal(err)
	}
	canonical, err := open(receiptSnapshotCanonical)
	if err != nil {
		t.Fatalf("occupied Origin sibling prevented canonical scratch: %v", err)
	}
	defer func() { _ = canonical.Close() }()
	if spool, err := open(receiptSnapshotCountedOrigins); !errors.Is(err, os.ErrExist) || spool != nil {
		t.Fatalf("an occupied sibling returned a spool: %v/%v", spool, err)
	}
	if got, err := os.ReadFile(originName); err != nil || string(got) != "unowned" {
		t.Fatalf("foreign sibling was changed: %q/%v", got, err)
	}
	if err := os.Remove(originName); err != nil {
		t.Fatal(err)
	}

	origins, err := open(receiptSnapshotCountedOrigins)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = origins.Close() }()
	first, err := canonical.Stat()
	if err != nil {
		t.Fatal(err)
	}
	second, err := origins.Stat()
	if err != nil || os.SameFile(first, second) {
		t.Fatalf("Origin scratch did not get a separate file: %v", err)
	}
	for _, entry := range []struct {
		file *os.File
		name string
	}{{canonical, canonicalName}, {origins, originName}} {
		if check, err := os.Open(entry.name); err == nil {
			_ = check.Close()
			t.Fatalf("receive scratch remained openable by name: %s", entry.name)
		}
		if _, err := entry.file.Write([]byte("receive")); err != nil {
			t.Fatal(err)
		}
		if err := entry.file.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(entry.name); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("receive scratch name persisted after close: %v", err)
		}
	}
	assertReceiptSnapshotTempDirEmpty(t, directory)
}
