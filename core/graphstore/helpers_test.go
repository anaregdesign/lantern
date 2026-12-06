package graphstore

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func corruptDATAValue(t *testing.T, directory string, value []byte) (restore func()) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(directory, "DATA-*"))
	if err != nil {
		t.Fatal(err)
	}
	var path string
	var offset int64
	for _, name := range files {
		buf, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if pos := bytes.Index(buf, value); pos >= 0 {
			if path != "" || bytes.Contains(buf[pos+len(value):], value) {
				t.Fatal("fixture value is not unique in DATA")
			}
			path, offset = name, int64(pos+len(value)-1)
		}
	}
	if path == "" {
		t.Fatal("fixture value not found in DATA")
	}
	data, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = data.Close() })
	last := value[len(value)-1]
	if _, err := data.WriteAt([]byte{last ^ 1}, offset); err != nil {
		t.Fatal(err)
	}
	restored := false
	restore = func() {
		if restored {
			return
		}
		restored = true
		if _, err := data.WriteAt([]byte{last}, offset); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(restore)
	return restore
}

func putResetForTest[K comparable, V any](rows *Rows[K, V], w Writer, gen uint64, key EdgeKey[K], edge Edge, source Source) error {
	if err := rows.PutEdge(w, gen, key, edge); err != nil {
		return err
	}
	return rows.ReplaceSource(w, gen, key, SourceID{}, nil, &source)
}

func assertSourceRetirementObservation(t *testing.T, db *DB, pairs, encodedBytes uint64) {
	t.Helper()
	got := db.StorageObservation()
	if got.GraphSourceRetirementPendingPairs != pairs || got.GraphSourceRetirementPendingEncodedBytes != encodedBytes {
		t.Fatalf("Source retirement observation = %d pairs/%d bytes, want %d/%d",
			got.GraphSourceRetirementPendingPairs, got.GraphSourceRetirementPendingEncodedBytes, pairs, encodedBytes)
	}
}
