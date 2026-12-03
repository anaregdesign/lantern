package snapshotorigin

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"hash"
	"iter"
	"math"
	"os"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/privatefile"
)

const fileRowBytes = RowBytes + sha256.Size

// StorageBytes returns the exact fixed-record scratch file size for count rows.
func StorageBytes(count uint64) (uint64, bool) {
	if count > math.MaxInt64/fileRowBytes {
		return 0, false
	}
	return count * fileRowBytes, true
}

// Spool owns one checked, ordered frontier beside the receiving database.
// Authenticated row records support point lookups without loading the section.
// Append and Seal belong to the collector. Read methods borrow the sealed file.
type Spool struct {
	file     *os.File
	writer   *bufio.Writer
	proof    *Proof
	expected uint64
	digest   [sha256.Size]byte
	key      [sha256.Size]byte
	sealed   bool
}

func NewSpool(dir string, count uint64, digest []byte, cutoff hlc.Timestamp) (*Spool, error) {
	if _, ok := StorageBytes(count); !ok || len(digest) != sha256.Size {
		return nil, ErrInvalid
	}
	s := &Spool{expected: count, digest: [sha256.Size]byte(digest), proof: NewProof(cutoff)}
	if _, err := rand.Read(s.key[:]); err != nil {
		return nil, err
	}
	file, err := privatefile.CreateTemp(dir, "lantern-snapshot-origins-")
	if err != nil {
		return nil, err
	}
	s.file = file
	s.writer = bufio.NewWriterSize(file, 64<<10)
	return s, nil
}

func (s *Spool) Append(ctx context.Context, start uint64, raw []byte) error {
	if s.sealed || start != s.proof.count || len(raw) == 0 || len(raw)%RowBytes != 0 ||
		uint64(len(raw)/RowBytes) > s.expected-start {
		return ErrInvalid
	}
	mac := hmac.New(sha256.New, s.key[:])
	var record [fileRowBytes]byte
	for len(raw) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		part := raw[:RowBytes]
		if err := s.proof.Add(part); err != nil {
			return err
		}
		copy(record[:RowBytes], part)
		signRow(mac, record[:RowBytes], s.proof.count-1, record[RowBytes:RowBytes])
		if _, err := s.writer.Write(record[:]); err != nil {
			return err
		}
		raw = raw[RowBytes:]
	}
	return nil
}

func (s *Spool) Seal(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if count, digest := s.proof.Witness(); s.sealed || count != s.expected || digest != s.digest {
		return ErrInvalid
	}
	if err := s.writer.Flush(); err != nil {
		return err
	}
	if err := s.file.Sync(); err != nil {
		return err
	}
	s.writer = nil
	s.sealed = true
	return nil
}

func (s *Spool) Rows(ctx context.Context) iter.Seq2[Row, error] {
	return func(yield func(Row, error) bool) {
		if !s.sealed {
			yield(Row{}, ErrInvalid)
			return
		}
		mac := hmac.New(sha256.New, s.key[:])
		for index := range s.expected {
			row, err := s.read(ctx, mac, index)
			if !yield(row, err) || err != nil {
				return
			}
		}
	}
}

func (s *Spool) Point(ctx context.Context, origin hlc.NodeID) (Row, bool, error) {
	if !s.sealed {
		return Row{}, false, ErrInvalid
	}
	mac := hmac.New(sha256.New, s.key[:])
	for low, high := uint64(0), s.expected; low < high; {
		index := low + (high-low)/2
		row, err := s.read(ctx, mac, index)
		if err != nil {
			return Row{}, false, err
		}
		switch bytes.Compare(row.Origin[:], origin[:]) {
		case -1:
			low = index + 1
		case 1:
			high = index
		default:
			return row, true, nil
		}
	}
	return Row{}, false, ctx.Err()
}

func (s *Spool) read(ctx context.Context, mac hash.Hash, index uint64) (Row, error) {
	if err := ctx.Err(); err != nil {
		return Row{}, err
	}
	var record [fileRowBytes]byte
	if _, err := s.file.ReadAt(record[:], int64(index*fileRowBytes)); err != nil {
		return Row{}, err
	}
	raw := record[:RowBytes]
	var tag [sha256.Size]byte
	signRow(mac, raw, index, tag[:0])
	if !hmac.Equal(tag[:], record[RowBytes:]) {
		return Row{}, ErrInvalid
	}
	return decodeRow(raw)
}

func signRow(mac hash.Hash, raw []byte, index uint64, tag []byte) {
	var position [8]byte
	binary.BigEndian.PutUint64(position[:], index)
	mac.Reset()
	mac.Write(position[:])
	mac.Write(raw)
	mac.Sum(tag)
}

func (s *Spool) Close() error {
	return errors.Join(s.file.Close(), os.Remove(s.file.Name()))
}
