package backup

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

var errInjectedDirectorySync = errors.New("injected directory sync error")

type receiptBackupRepeatingReadDir struct {
	entry     os.DirEntry
	remaining int
}

func (d *receiptBackupRepeatingReadDir) ReadDir(n int) ([]os.DirEntry, error) {
	if d.remaining == 0 {
		return nil, io.EOF
	}
	count := min(n, d.remaining)
	entries := make([]os.DirEntry, count)
	for i := range entries {
		entries[i] = d.entry
	}
	d.remaining -= count
	return entries, nil
}

func (*receiptBackupRepeatingReadDir) Close() error {
	return nil
}

func canonicalReceiptBackupTestPath(t *testing.T, path string) string {
	t.Helper()
	components, err := receiptBackupDirectoryComponents(path)
	if err != nil {
		t.Fatal(err)
	}
	return components[len(components)-1]
}

func TestEnsureReceiptBackupDirectoryCreatesDurablePath(t *testing.T) {
	root := canonicalReceiptBackupTestPath(t, t.TempDir())
	target := filepath.Join(root, "one", "two", "backups")
	b := testBackupper(t, testConfig(target))
	baseFS := b.fs
	var events []string
	b.fs.mkdir = func(path string, mode os.FileMode) error {
		events = append(events, "mkdir:"+path)
		return baseFS.mkdir(path, mode)
	}
	b.fs.syncDir = func(path string) error {
		events = append(events, "sync:"+path)
		return baseFS.syncDir(path)
	}

	if err := b.ensureReceiptBackupDirectory(); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"sync:" + filepath.Dir(root),
		"mkdir:" + filepath.Join(root, "one"),
		"sync:" + root,
		"mkdir:" + filepath.Join(root, "one", "two"),
		"sync:" + filepath.Join(root, "one"),
		"mkdir:" + target,
		"sync:" + filepath.Join(root, "one", "two"),
	}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("durable directory events = %v, want %v", events, want)
	}
	for _, path := range []string{
		filepath.Join(root, "one"),
		filepath.Join(root, "one", "two"),
		target,
	} {
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() {
			t.Fatalf("created path %s = %+v, %v", path, info, err)
		}
	}
	if err := b.ensureReceiptBackupDirectory(); err != nil {
		t.Fatal(err)
	}
	want = append(want, "sync:"+filepath.Join(root, "one", "two"))
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("existing durable path was not re-certified: %v", events)
	}
}

func TestReceiptBackupSetPublishesIntoNewNestedDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "one", "two", "backups")
	b := testBackupper(t, testConfig(dir))
	b.now = func() time.Time { return time.Unix(0, 50).UTC() }
	if _, err := b.BackupNow(t.Context()); err != nil {
		t.Fatal(err)
	}
	evidence, err := b.graphPoints(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(evidence) != 1 || evidence[0].id != 50 {
		t.Fatalf("first nested-directory point = %v, want 50", evidence)
	}
}

func TestEnsureReceiptBackupDirectoryFailsClosedAtParentSyncBoundaries(t *testing.T) {
	for syncIndex := 0; syncIndex < 4; syncIndex++ {
		for _, after := range []bool{false, true} {
			position := "before"
			if after {
				position = "after"
			}
			t.Run(position+" parent sync "+string(rune('1'+syncIndex)), func(t *testing.T) {
				root := t.TempDir()
				target := filepath.Join(root, "one", "two", "backups")
				b := testBackupper(t, testConfig(target))
				baseFS := b.fs
				var syncCalls int
				b.fs.syncDir = func(path string) error {
					if syncCalls != syncIndex {
						syncCalls++
						return baseFS.syncDir(path)
					}
					syncCalls++
					if !after {
						return errInjectedDirectorySync
					}
					if err := baseFS.syncDir(path); err != nil {
						return err
					}
					return errInjectedDirectorySync
				}

				stats, err := b.BackupNow(t.Context())
				if !errors.Is(err, errInjectedDirectorySync) || stats != (Stats{}) {
					t.Fatalf("backup at parent-sync fault = %+v, %v", stats, err)
				}
				if syncCalls != syncIndex+1 {
					t.Fatalf("parent sync calls = %d, want %d", syncCalls, syncIndex+1)
				}
				walkErr := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
					if err != nil {
						return err
					}
					if strings.HasPrefix(entry.Name(), "lantern-tarp-") {
						t.Fatalf("directory durability failure created backup path %s", path)
					}
					return nil
				})
				if walkErr != nil {
					t.Fatal(walkErr)
				}

				restarted := testBackupper(t, testConfig(target))
				if _, err := restarted.BackupNow(t.Context()); err != nil {
					t.Fatalf("retry after parent-sync fault: %v", err)
				}
				if points, err := restarted.graphPoints(t.Context()); err != nil || len(points) != 1 {
					t.Fatalf("discover retry after parent-sync fault: %v", err)
				}
			})
		}
	}
}

func TestEnsureReceiptBackupDirectoryRejectsNonDirectoryComponents(t *testing.T) {
	for _, tc := range []struct {
		name   string
		create func(*testing.T, string, string)
	}{
		{
			name: "file",
			create: func(t *testing.T, path, _ string) {
				t.Helper()
				if err := os.WriteFile(path, []byte("not a directory"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "symlink",
			create: func(t *testing.T, path, target string) {
				t.Helper()
				if err := os.Mkdir(filepath.Join(target, "backups"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			real := filepath.Join(root, "real")
			if err := os.Mkdir(real, 0o755); err != nil {
				t.Fatal(err)
			}
			component := filepath.Join(root, "component")
			tc.create(t, component, real)
			b := testBackupper(t, testConfig(filepath.Join(component, "backups")))
			if err := b.ensureReceiptBackupDirectory(); err == nil {
				t.Fatal("non-directory backup path component was accepted")
			}
		})
	}
}

func TestReceiptBackupDirectoryScansAreBounded(t *testing.T) {
	entryDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(entryDir, "foreign"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(entryDir)
	if err != nil {
		t.Fatal(err)
	}

	b := testBackupper(t, testConfig(t.TempDir()))
	b.fs.openDir = func(string) (receiptBackupReadDir, error) {
		return &receiptBackupRepeatingReadDir{entry: entries[0], remaining: receiptBackupDirectoryMaxEntries + 1}, nil
	}
	if _, err := b.graphPoints(t.Context()); !errors.Is(err, errReceiptBackupDirectoryLimit) {
		t.Fatalf("entry-limit error = %v", err)
	}
	if point, err := b.latestGraphPoint(t.Context()); point.id != 0 || !errors.Is(err, errReceiptBackupDirectoryLimit) {
		t.Fatalf("latest point over directory limit = %+v, %v", point, err)
	}
	if stats, err := b.BackupNow(t.Context()); stats != (Stats{}) || !errors.Is(err, errReceiptBackupDirectoryLimit) {
		t.Fatalf("finite backup over directory limit = %+v, %v", stats, err)
	}
	if found, err := os.ReadDir(b.cfg.Dir); err != nil || len(found) != 0 {
		t.Fatalf("over-limit scan published files: %v, %v", found, err)
	}
}

func TestReceiptBackupDirectoryScanReportsReadAndCloseErrors(t *testing.T) {
	entryDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(entryDir, "foreign"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(entryDir)
	if err != nil {
		t.Fatal(err)
	}
	readErr := errors.New("injected directory read failure")
	closeErr := errors.New("injected directory close failure")
	b := testBackupper(t, testConfig(t.TempDir()))
	b.fs.openDir = func(string) (receiptBackupReadDir, error) {
		return &receiptBackupStaticReadDir{
			entries:  entries,
			readErr:  readErr,
			closeErr: closeErr,
		}, nil
	}
	var visited int
	err = b.scanReceiptBackupDirectory(func(os.DirEntry) error {
		visited++
		return nil
	})
	if visited != 1 {
		t.Fatalf("visited entries = %d, want 1", visited)
	}
	if !errors.Is(err, readErr) || !errors.Is(err, closeErr) {
		t.Fatalf("scan error = %v, want joined read and close errors", err)
	}
}
