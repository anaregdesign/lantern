package tarpstorage

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/anaregdesign/tarp"
)

func TestOpenSearchRejectsWiderEngineProfileBeforeCreatingStore(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "derived")
	db, err := OpenSearch(t.Context(), dir, tarp.Options{MaxRecordBytes: searchMaxRecordBytes + 1})
	if !errors.Is(err, tarp.ErrInvalidOptions) || db != nil {
		t.Fatalf("wider Search profile = %v, %v", db, err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("invalid Search options created storage: %v", err)
	}
}

func TestOpenSearchEnforcesEncodedRecordLimit(t *testing.T) {
	ctx := t.Context()
	db, err := OpenSearch(ctx, t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	const recordHeaderBytes = 48
	key := []byte("row")
	limit := searchMaxRecordBytes - len(key) - recordHeaderBytes
	value := make([]byte, limit+1)
	if err := db.Put(key, value[:limit]); err != nil {
		t.Fatalf("derived row at the encoded record limit: %v", err)
	}
	if err := db.Put(key, value); !errors.Is(err, tarp.ErrTooLarge) {
		t.Fatalf("derived row one byte over the limit: %v", err)
	}
	pin, err := db.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pin.Close() }()
	if got, err := SearchRecords.Read(ctx, pin, key, nil); err != nil || len(got) != limit {
		t.Fatalf("selected row after size refusal = %d bytes, %v", len(got), err)
	}
}
