package rowrun

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"testing"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
)

func TestRowSortSpillsAndRewindsFinalEdits(t *testing.T) {
	dir := t.TempDir()
	sort := New(t.Context(), dir, 1<<20)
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

func TestRowSortCanceledRead(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sort := New(ctx, t.TempDir(), 1<<20)
	defer sort.Close()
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
