package privatefile

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenUnlinkedSibling(t *testing.T) {
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(parent, "graph")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	anchor, err := os.Open(directory)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = anchor.Close() }()

	const prefix = ".lantern-test-scratch-"
	foreign := filepath.Join(parent, prefix+"4b522c47bfac8843056b351b696c37ef")
	if err := os.WriteFile(foreign, []byte("unowned"), 0o600); err != nil {
		t.Fatal(err)
	}
	create := func(dir, _ string) (*os.File, error) {
		return CreateTemp(dir, prefix)
	}

	// Two input runs and one merge output can coexist.
	var files [3]*os.File
	for i := range files {
		file, err := OpenUnlinkedSibling(anchor, create)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = file.Close() })
		files[i] = file
		if filepath.Dir(file.Name()) != parent {
			t.Fatalf("scratch was not created as a sibling: %s", file.Name())
		}
		if _, err := os.Lstat(file.Name()); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("scratch still has an entry before payload: %v", err)
		}
		if _, err := file.Write([]byte{byte(i)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := files[0].Close(); err != nil {
		t.Fatal(err)
	}
	for i := 1; i < len(files); i++ {
		var got [1]byte
		if _, err := files[i].ReadAt(got[:], 0); err != nil || got[0] != byte(i) {
			t.Fatalf("file %d lost its own payload: %v/%v", i, got, err)
		}
	}
	if got, err := os.ReadFile(foreign); err != nil || string(got) != "unowned" {
		t.Fatalf("foreign sibling was changed: %q/%v", got, err)
	}
	if names, err := os.ReadDir(directory); err != nil || len(names) != 0 {
		t.Fatalf("strict root gained a scratch entry: %v/%v", names, err)
	}
}
