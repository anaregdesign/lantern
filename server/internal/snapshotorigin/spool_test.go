package snapshotorigin

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"slices"
	"testing"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/privatefile"
)

func TestSpoolSealsOrderedRowsAndRefusesCorruptRead(t *testing.T) {
	first, last := hlc.NodeID{1}, hlc.NodeID{3}
	rows := []Row{
		{Origin: first, LastSeq: 5, LastHLC: hlc.Timestamp{NodeID: first, WallNs: 10}},
		{Origin: last, LastSeq: 9, LastHLC: hlc.Timestamp{NodeID: last, WallNs: 20, Logical: 4}},
	}
	ctx, dir := t.Context(), t.TempDir()
	raw := AppendRow(AppendRow(nil, rows[0]), rows[1])
	digest := sha256.Sum256(raw)
	s, err := NewEphemeralReceiptSpool(ctx, func() (*os.File, error) {
		return privatefile.OpenUnlinkedOnVolume(dir, func(parent, _ string) (*os.File, error) {
			return privatefile.CreateTemp(parent, "origin-")
		})
	}, uint64(len(rows)), digest[:], rows[1].LastHLC, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	file := s.owned
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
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
	if _, err := file.WriteAt([]byte{1}, fileRowBytes+17); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Point(ctx, last); !errors.Is(err, ErrInvalid) {
		t.Fatalf("returned damaged Origin as authoritative: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := file.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("closing the spool left its Origin descriptor open: %v", err)
	}
}

func TestGraphSnapshotSpoolBorrowsScratchAndPreservesOriginHLC(t *testing.T) {
	first, last := hlc.NodeID{1}, hlc.NodeID{3}
	cutoff := hlc.Timestamp{NodeID: hlc.NodeID{7}, WallNs: 15}
	firstRow := Row{Origin: first, LastSeq: 7}
	lastRow := Row{Origin: last, LastSeq: 12, LastHLC: hlc.Timestamp{NodeID: last, WallNs: 12, Logical: 4}}
	raw := AppendRow(AppendRow(nil, firstRow), lastRow)
	digest := sha256.Sum256(raw)
	file, err := os.CreateTemp(t.TempDir(), "owner-*")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	spool, err := NewGraphSpoolOn(file, 2, digest[:], cutoff)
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
	if expected, ok := StorageBytes(2); err != nil || !ok || uint64(info.Size()) != expected {
		t.Fatalf("unexpected borrowed storage size: %v, %v", info, err)
	}
	for _, want := range []Row{firstRow, lastRow} {
		if row, found, err := spool.Point(t.Context(), want.Origin); err != nil || !found || row != want {
			t.Fatalf("GraphOnly Origin %v: %v, %t, %v", want.Origin, row, found, err)
		}
	}
	if err := spool.Close(); err != nil {
		t.Fatal(err)
	}
	if err := file.Sync(); err != nil {
		t.Fatal("closing the spool released its caller's file", err)
	}
}

func TestSnapshotProofRejectsUnprovedReceiptHLCAndInvalidGraphHLC(t *testing.T) {
	author := hlc.NodeID{1}
	cutoff := hlc.Timestamp{NodeID: hlc.NodeID{2}, WallNs: 10}
	for _, stamp := range []hlc.Timestamp{
		{WallNs: 9, NodeID: cutoff.NodeID},
		{WallNs: 11, NodeID: author},
		{NodeID: author},
	} {
		raw := AppendRow(nil, Row{Origin: author, LastSeq: 1, LastHLC: stamp})
		if err := NewGraphSnapshotProof(cutoff).Add(raw); !errors.Is(err, ErrInvalid) {
			t.Fatalf("GraphOnly Proof accepted invalid author HLC %v: %v", stamp, err)
		}
	}
	if err := NewProof(cutoff).Add(AppendRow(nil, Row{Origin: author, LastSeq: 1})); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Receipt Proof accepted missing author HLC: %v", err)
	}
}

func TestCaptureGraphOriginsDiscardsPartialImageAndBoundsFinalImage(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	const name = "resume-"
	const partialRows = 1500
	limit, _ := GraphStorageBytes(partialRows)
	first, last := hlc.NodeID{1}, hlc.NodeID{9}
	captured, err := CaptureGraphOrigins(ctx, dir, name, limit, func(appendRow func(hlc.NodeID, uint64) error, reset func() error) error {
		// Enough rows to flush part of the rejected attempt to disk.
		for i := range partialRows {
			id := hlc.NodeID{8, byte(i >> 8), byte(i)}
			if err := appendRow(id, 2); err != nil {
				return err
			}
		}
		if err := reset(); err != nil {
			return err
		}
		if err := appendRow(first, 7); err != nil {
			return err
		}
		return appendRow(last, 19)
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = captured.Close() })
	raw := AppendGraphRow(AppendGraphRow(nil, first, 7), last, 19)
	if count, digest := captured.Witness(); count != 2 || digest != sha256.Sum256(raw) {
		t.Fatalf("replacement witness = (%d, %x)", count, digest)
	}
	size, _ := GraphStorageBytes(2)
	if info, err := captured.owned.Stat(); err != nil || uint64(info.Size()) != size {
		t.Fatalf("replacement retained old scratch: %v, %v", info, err)
	}
	if _, found, err := captured.Point(ctx, hlc.NodeID{8}); err != nil || found {
		t.Fatalf("rejected Origin in captured image: %v, %v", found, err)
	}
	want := []Row{{Origin: first, LastSeq: 7}, {Origin: last, LastSeq: 19}}
	for range 2 {
		var got []Row
		for row, err := range captured.Rows(ctx) {
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, row)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("rewound frontier = %v, want %v", got, want)
		}
	}
	if err := captured.Close(); err != nil {
		t.Fatal(err)
	}
	if got, err := CaptureGraphOrigins(ctx, dir, name, size-1, func(appendRow func(hlc.NodeID, uint64) error, _ func() error) error {
		if err := appendRow(first, 7); err != nil {
			return err
		}
		return appendRow(last, 19)
	}); got != nil || !errors.Is(err, ErrScratchLimit) {
		t.Fatalf("over-budget frontier = %v, %v", got, err)
	}
	empty, err := CaptureGraphOrigins(ctx, dir, name, 0, func(_ func(hlc.NodeID, uint64) error, _ func() error) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if count, digest := empty.Witness(); count != 0 || digest != sha256.Sum256(nil) {
		t.Fatalf("empty frontier witness = (%d, %x)", count, digest)
	}
	if err := empty.Close(); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("scratch remains: %v, %v", entries, err)
	}
}
