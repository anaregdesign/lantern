package backup

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"os"
)

const receiptVertexIndexEntryBytes = 16

// receiptVertexIndex supports exact endpoint membership in a canonical Graph
// stream without holding its Vertex keys or payloads on the heap. Keys are
// appended in wire order. The validator independently verifies that order
// before it starts any Edge lookups.
type receiptVertexIndex struct {
	keys, entries           *os.File
	writeKeys, writeEntries *bufio.Writer
	limits                  ReceiptSnapshotCollectorLimits
	keyBytes, count         uint64
}

func newReceiptVertexIndex(dir string, limits ReceiptSnapshotCollectorLimits) (*receiptVertexIndex, error) {
	keys, err := openReceiptIndexScratch(dir)
	if err != nil {
		return nil, err
	}
	entries, err := openReceiptIndexScratch(dir)
	if err != nil {
		return nil, errors.Join(err, keys.Close())
	}
	return &receiptVertexIndex{
		keys: keys, entries: entries,
		writeKeys: bufio.NewWriterSize(keys, 64<<10), writeEntries: bufio.NewWriterSize(entries, 64<<10),
		limits: limits,
	}, nil
}

func openReceiptIndexScratch(dir string) (*os.File, error) {
	f, err := os.CreateTemp(dir, ".lantern-receipt-vertices-")
	if err != nil {
		return nil, err
	}
	if err := os.Remove(f.Name()); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return f, nil
}

func (i *receiptVertexIndex) add(key string) error {
	width := uint64(len(key))
	if width == 0 || width > i.limits.MaxFrameBytes || i.count == i.limits.MaxGraphFrames || width > i.limits.MaxCanonicalSpoolBytes-i.keyBytes {
		return receiptSnapshotCollectError("invalid Vertex membership index size")
	}
	var entry [receiptVertexIndexEntryBytes]byte
	binary.BigEndian.PutUint64(entry[:8], i.keyBytes)
	binary.BigEndian.PutUint32(entry[8:12], uint32(width))
	checksum := crc32.Update(crc32.ChecksumIEEE(entry[:12]), crc32.IEEETable, []byte(key))
	binary.BigEndian.PutUint32(entry[12:], checksum)
	if _, err := i.writeKeys.WriteString(key); err != nil {
		return err
	}
	if _, err := i.writeEntries.Write(entry[:]); err != nil {
		return err
	}
	i.keyBytes += width
	i.count++
	return nil
}

func (i *receiptVertexIndex) seal() error {
	if i == nil {
		return nil
	}
	return errors.Join(i.writeKeys.Flush(), i.writeEntries.Flush())
}

func (i *receiptVertexIndex) close() error {
	if i == nil {
		return nil
	}
	return errors.Join(i.keys.Close(), i.entries.Close())
}

func (i *receiptVertexIndex) contains(ctx context.Context, key string) (bool, error) {
	if i == nil {
		return false, receiptSnapshotCollectError("Vertex membership index is missing")
	}
	var entry [receiptVertexIndexEntryBytes]byte
	var candidate []byte
	for lo, hi := uint64(0), i.count; lo < hi; {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		mid := lo + (hi-lo)/2
		if _, err := i.entries.ReadAt(entry[:], int64(mid*receiptVertexIndexEntryBytes)); err != nil {
			return false, err
		}
		offset := binary.BigEndian.Uint64(entry[:8])
		width := uint64(binary.BigEndian.Uint32(entry[8:12]))
		if offset > i.keyBytes || width == 0 || width > i.limits.MaxFrameBytes || width > i.keyBytes-offset {
			return false, receiptSnapshotCollectError("invalid Vertex membership index record")
		}
		if width > uint64(cap(candidate)) {
			candidate = make([]byte, width)
		}
		candidate = candidate[:width]
		if n, err := i.keys.ReadAt(candidate, int64(offset)); err != nil || uint64(n) != width {
			return false, errors.Join(io.ErrUnexpectedEOF, err)
		}
		if crc32.Update(crc32.ChecksumIEEE(entry[:12]), crc32.IEEETable, candidate) != binary.BigEndian.Uint32(entry[12:]) {
			return false, receiptSnapshotCollectError("Vertex membership index checksum mismatch")
		}
		switch bytes.Compare(candidate, []byte(key)) {
		case -1:
			lo = mid + 1
		case 0:
			return true, nil
		default:
			hi = mid
		}
	}
	return false, ctx.Err()
}
