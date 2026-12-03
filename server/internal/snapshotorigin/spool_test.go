package snapshotorigin

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"slices"
	"testing"

	"github.com/anaregdesign/lantern/core/hlc"
)

func TestSpoolSealsOrderedRowsAndRefusesCorruptRead(t *testing.T) {
	first, last := hlc.NodeID{1}, hlc.NodeID{3}
	rows := []Row{
		{Origin: first, LastSeq: 5, LastHLC: hlc.Timestamp{NodeID: first, WallNs: 10}},
		{Origin: last, LastSeq: 9, LastHLC: hlc.Timestamp{NodeID: last, WallNs: 20, Logical: 4}},
	}
	ctx := t.Context()
	raw := AppendRow(AppendRow(nil, rows[0]), rows[1])
	digest := sha256.Sum256(raw)
	s, err := NewSpool(t.TempDir(), uint64(len(rows)), digest[:], rows[1].LastHLC)
	if err != nil {
		t.Fatal(err)
	}
	name := s.owned.Name()
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(name); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("temporary Origin file still exists: %v", err)
		}
	})
	if err := s.Append(ctx, 1, raw[RowBytes:]); !errors.Is(err, ErrInvalid) {
		t.Fatalf("accepted a gap: %v", err)
	}
	if err := s.Append(ctx, 0, raw[:RowBytes]); err != nil {
		t.Fatal(err)
	}
	if err := s.Seal(ctx); !errors.Is(err, ErrInvalid) {
		t.Fatalf("sealed a short frontier: %v", err)
	}
	if err := s.Append(ctx, 1, raw[RowBytes:]); err != nil {
		t.Fatal(err)
	}
	if err := s.Seal(ctx); err != nil {
		t.Fatal(err)
	}
	var got []Row
	for row, err := range s.Rows(ctx) {
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, row)
	}
	if !slices.Equal(rows, got) {
		t.Fatalf("rewound rows: %v", got)
	}
	if row, found, err := s.Point(ctx, last); err != nil || !found || row != rows[1] {
		t.Fatalf("last Origin: %v, %t, %v", row, found, err)
	}
	if _, found, err := s.Point(ctx, hlc.NodeID{2}); err != nil || found {
		t.Fatalf("absent Origin: %t, %v", found, err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := s.Point(canceled, first); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled point lookup: %v", err)
	}
	if _, err := s.owned.WriteAt([]byte{1}, fileRowBytes+17); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Point(ctx, last); !errors.Is(err, ErrInvalid) {
		t.Fatalf("returned damaged Origin as authoritative: %v", err)
	}
}

func TestGraphSpoolBorrowsScratchAndSealsSequenceRows(t *testing.T) {
	first, last := hlc.NodeID{1}, hlc.NodeID{3}
	raw := AppendGraphRow(AppendGraphRow(nil, first, 7), last, 12)
	digest := sha256.Sum256(raw)
	file, err := os.CreateTemp(t.TempDir(), "owner-*")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	spool, err := NewGraphSpoolOn(file, 2, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	if err := spool.Append(t.Context(), 0, raw); err != nil {
		t.Fatal(err)
	}
	if err := spool.Seal(t.Context()); err != nil {
		t.Fatal(err)
	}
	info, err := file.Stat()
	if expected, ok := GraphStorageBytes(2); err != nil || !ok || uint64(info.Size()) != expected {
		t.Fatalf("unexpected borrowed storage size: %v, %v", info, err)
	}
	if row, found, err := spool.Point(t.Context(), last); err != nil || !found || row != (Row{Origin: last, LastSeq: 12}) {
		t.Fatalf("last GraphOnly Origin: %v, %t, %v", row, found, err)
	}
	if err := spool.Close(); err != nil {
		t.Fatal(err)
	}
	if err := file.Sync(); err != nil {
		t.Fatal("closing the spool released its caller's file", err)
	}
}
