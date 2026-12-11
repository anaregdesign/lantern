package authorcustody

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCheckLocationKeepsJournalAndLeaseOutsideManagedDirectories(t *testing.T) {
	root := t.TempDir()
	graph, custody := filepath.Join(root, "graph"), filepath.Join(root, "custody")
	for _, dir := range []string{graph, custody} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(graph, alias); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	for _, test := range []struct {
		name, path, managed string
		wantOK              bool
	}{
		{"separate", filepath.Join(custody, "author"), graph, true},
		{"in graph", filepath.Join(graph, "author"), graph, false},
		{"aliased graph", filepath.Join(alias, "author"), graph, false},
		{"aliased custody", filepath.Join(graph, "author"), alias, false},
		{"managed equals custody lease", filepath.Join(custody, "author"), filepath.Join(custody, "author.lease"), false},
		{"new graph directory", filepath.Join(custody, "author"), filepath.Join(root, "new", "graph"), true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := CheckLocation(test.path, test.managed); (err == nil) != test.wantOK {
				t.Fatalf("CheckLocation: %v", err)
			}
		})
	}
}
