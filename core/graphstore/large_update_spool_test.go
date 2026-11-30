package graphstore

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"testing"
)

func TestRowSortSpillsAndRewindsFinalEdits(t *testing.T) {
	dir := t.TempDir()
	sort := rowSort{ctx: t.Context(), dir: dir}
	t.Cleanup(func() {
		if err := sort.close(); err != nil {
			t.Error(err)
		}
	})
	for i := uint32(1); i <= 3*rowSortEntries; i++ {
		key := binary.BigEndian.AppendUint32(nil, i)
		if err := sort.set(key, rowChange{value: key}); err != nil {
			t.Fatal(err)
		}
	}
	key := binary.BigEndian.AppendUint32(nil, 1)
	if err := sort.set(key, rowChange{deleted: true}); err != nil {
		t.Fatal(err)
	}
	if err := sort.seal(); err != nil || sort.run == nil {
		t.Fatalf("did not spill: %v", err)
	}
	for range 2 {
		var count uint32
		for row, err := range sort.rows() {
			count++
			if err != nil || binary.BigEndian.Uint32([]byte(row.key)) != count {
				t.Fatalf("row %d: %+v, %v", count, row, err)
			}
			if count == 1 && (!row.deleted || len(row.value) != 0) || count > 1 && (row.deleted || !bytes.Equal(row.value, []byte(row.key))) {
				t.Fatalf("row %d did not retain its final edit: %+v", count, row)
			}
		}
		if count != 3*rowSortEntries {
			t.Fatalf("row count %d", count)
		}
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("spool left linked scratch: %v, %v", entries, err)
	}
	if _, err := sort.run.file.WriteAt([]byte{1}, 13); err != nil {
		t.Fatal(err)
	}
	for _, err := range sort.rows() {
		if !errors.Is(err, ErrInvalidRow) {
			t.Fatalf("spool corruption produced %v", err)
		}
		return
	}
	t.Fatal("missing spool corruption error")
}

func TestRowSortCanceledRead(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sort := rowSort{ctx: ctx, dir: t.TempDir()}
	defer sort.close()
	if err := sort.set([]byte("row"), rowChange{value: []byte("value")}); err != nil {
		t.Fatal(err)
	}
	if err := sort.flush(); err != nil {
		t.Fatal(err)
	}
	if err := sort.seal(); err != nil {
		t.Fatal(err)
	}
	cancel()
	for _, err := range sort.rows() {
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled read returned %v", err)
		}
		return
	}
	t.Fatal("canceled spool did not report cancellation")
}
