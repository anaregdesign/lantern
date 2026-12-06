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
	"fmt"
	"hash"
	"io"
	"iter"
	"math"
	"os"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/privatefile"
	"github.com/anaregdesign/lantern/core/storage/scratch"
)

const fileRowBytes = RowBytes + sha256.Size

var ErrScratchLimit = errors.New("origin scratch capacity exhausted")

// StorageBytes returns the exact fixed-record scratch file size for count rows.
func StorageBytes(count uint64) (uint64, bool) {
	return storageBytes(count, RowBytes)
}

func GraphStorageBytes(count uint64) (uint64, bool) {
	return storageBytes(count, GraphRowBytes)
}

func storageBytes(count uint64, rowBytes int) (uint64, bool) {
	stride := uint64(rowBytes + sha256.Size)
	if count > math.MaxInt64/stride {
		return 0, false
	}
	return count * stride, true
}

type scratchFile interface {
	io.Writer
	io.ReaderAt
}

// Spool owns one checked, ordered frontier beside the receiving database.
// Authenticated row records support point lookups without loading the section.
// Append and Seal belong to the collector. Read methods borrow the sealed file.
type Spool struct {
	file       io.ReaderAt
	owned      *os.File
	ownedPath  string
	volume     *scratch.VolumeLease
	syncOnSeal bool
	writer     *bufio.Writer
	proof      *Proof
	expected   uint64
	digest     [sha256.Size]byte
	key        [sha256.Size]byte
	sealed     bool
}

func NewSpool(dir string, count uint64, digest []byte, cutoff hlc.Timestamp) (*Spool, error) {
	s, err := prepareSpool(count, digest, NewProof(cutoff))
	if err != nil {
		return nil, err
	}
	file, err := privatefile.CreateTemp(dir, "lantern-snapshot-origins-")
	if err != nil {
		return nil, err
	}
	s.bindFile(file)
	s.owned = file
	s.ownedPath = file.Name()
	s.syncOnSeal = true
	return s, nil
}

// NewEphemeralReceiptSpool keeps the counted Origin file unlinked before any
// rows are written. The canonical stream already reserves the combined payload;
// this spool owns only a second file allowance on the same filesystem.
func NewEphemeralReceiptSpool(ctx context.Context, dir string, count uint64, digest []byte, cutoff hlc.Timestamp, budget *scratch.VolumeBudget, canonical *os.File) (*Spool, error) {
	s, err := prepareSpool(count, digest, NewProof(cutoff))
	if err != nil {
		return nil, err
	}
	if err := s.openEphemeral(dir, "lantern-snapshot-origins-", true); err != nil {
		return nil, errors.Join(err, s.Close())
	}
	if budget != nil {
		s.volume, err = budget.Reserve(ctx, canonical, 0, 1)
		if err != nil {
			return nil, errors.Join(fmt.Errorf("reserve Receipt Origin scratch file: %w", err), s.Close())
		}
		if err := s.volume.CheckFile(s.owned); err != nil {
			return nil, errors.Join(err, s.Close())
		}
	}
	s.syncOnSeal = true
	return s, nil
}

// CaptureGraphOrigins stages an ordered sequence frontier from a checked
// local source. Capture must finish its source proof before returning success.
// A retry can discard the entire first source with reset. The result owns its
// scratch and no longer depends on the capture callback or its read cut.
func CaptureGraphOrigins(ctx context.Context, dir, prefix string, maxBytes uint64, capture func(appendRow func(hlc.NodeID, uint64) error, reset func() error) error) (_ *Spool, resultErr error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	maxRows := min(maxBytes, uint64(math.MaxInt64)) / (GraphRowBytes + sha256.Size)
	var s *Spool
	var mac hash.Hash
	open := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		next, err := newSpool(NewGraphProof())
		if err != nil {
			return err
		}
		if err := next.openEphemeral(dir, prefix, false); err != nil {
			return err
		}
		s = next
		mac = hmac.New(sha256.New, s.key[:])
		return nil
	}
	if err := open(); err != nil {
		return nil, err
	}
	keep := false
	defer func() {
		if !keep {
			if err := s.Close(); err != nil {
				resultErr = errors.Join(resultErr, err)
			}
		}
	}()
	appendRow := func(id hlc.NodeID, seq uint64) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if s.proof.count == maxRows {
			return ErrScratchLimit
		}
		var raw [GraphRowBytes]byte
		return s.appendRow(mac, AppendGraphRow(raw[:0], id, seq))
	}
	reset := func() error {
		if err := s.Close(); err != nil {
			return err
		}
		return open()
	}
	if err := capture(appendRow, reset); err != nil {
		return nil, err
	}
	s.expected, s.digest = s.proof.Witness()
	if err := s.Seal(ctx); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	keep = true
	return s, nil
}

// NewEphemeralGraphSpool owns an unlinked sequence spool and its optional
// shared volume charge before receiving data. Seal need not sync the file.
func NewEphemeralGraphSpool(ctx context.Context, dir, prefix string, count uint64, digest []byte, budget *scratch.VolumeBudget) (*Spool, error) {
	s, err := prepareSpool(count, digest, NewGraphProof())
	if err != nil {
		return nil, err
	}
	if err := s.openEphemeral(dir, prefix, true); err != nil {
		return nil, errors.Join(err, s.Close())
	}
	if budget != nil {
		size, _ := GraphStorageBytes(count)
		s.volume, err = budget.Reserve(ctx, s.owned, size, 1)
		if err != nil {
			return nil, errors.Join(err, s.Close())
		}
	}
	return s, nil
}

func (s *Spool) openEphemeral(dir, prefix string, requireUnlink bool) error {
	file, err := privatefile.CreateTemp(dir, prefix)
	if err != nil {
		return err
	}
	s.owned = file
	// The complete image has no authority after process exit.
	if err := os.Remove(file.Name()); err != nil {
		s.ownedPath = file.Name()
		if requireUnlink {
			return fmt.Errorf("unlink ephemeral Origin scratch: %w", err)
		}
	}
	s.bindFile(file)
	return nil
}

// NewGraphSpoolOn borrows a staged GraphOnly scratch file. The caller owns
// its byte budget, sync and lifetime. Seal checks the section and flushes it.
func NewGraphSpoolOn(file scratchFile, count uint64, digest []byte) (*Spool, error) {
	if file == nil {
		return nil, ErrInvalid
	}
	s, err := prepareSpool(count, digest, NewGraphProof())
	if err != nil {
		return nil, err
	}
	s.bindFile(file)
	return s, nil
}

func prepareSpool(count uint64, digest []byte, proof *Proof) (*Spool, error) {
	if _, ok := storageBytes(count, proof.rowBytes); !ok || len(digest) != sha256.Size {
		return nil, ErrInvalid
	}
	s, err := newSpool(proof)
	if err != nil {
		return nil, err
	}
	s.expected, s.digest = count, [sha256.Size]byte(digest)
	return s, nil
}

func newSpool(proof *Proof) (*Spool, error) {
	s := &Spool{proof: proof}
	if _, err := rand.Read(s.key[:]); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Spool) bindFile(file scratchFile) {
	s.file = file
	s.writer = bufio.NewWriterSize(file, 64<<10)
}

func (s *Spool) Append(ctx context.Context, start uint64, raw []byte) error {
	rowBytes := s.proof.rowBytes
	if s.sealed || start != s.proof.count || len(raw) == 0 || len(raw)%rowBytes != 0 ||
		uint64(len(raw)/rowBytes) > s.expected-start {
		return ErrInvalid
	}
	mac := hmac.New(sha256.New, s.key[:])
	for len(raw) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.appendRow(mac, raw[:rowBytes]); err != nil {
			return err
		}
		raw = raw[rowBytes:]
	}
	return nil
}

func (s *Spool) appendRow(mac hash.Hash, raw []byte) error {
	if err := s.proof.Add(raw); err != nil {
		return err
	}
	var record [fileRowBytes]byte
	rowBytes := len(raw)
	copy(record[:rowBytes], raw)
	signRow(mac, record[:rowBytes], s.proof.count-1, record[rowBytes:rowBytes])
	_, err := s.writer.Write(record[:rowBytes+sha256.Size])
	return err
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
	if s.syncOnSeal {
		if err := s.owned.Sync(); err != nil {
			return err
		}
	}
	s.writer = nil
	s.sealed = true
	return nil
}

// Witness reports the canonical count and digest of a sealed spool.
func (s *Spool) Witness() (uint64, [sha256.Size]byte) {
	if !s.sealed {
		return 0, [sha256.Size]byte{}
	}
	return s.expected, s.digest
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
	rowBytes := s.proof.rowBytes
	stride := rowBytes + sha256.Size
	var record [fileRowBytes]byte
	if _, err := s.file.ReadAt(record[:stride], int64(index*uint64(stride))); err != nil {
		return Row{}, err
	}
	raw := record[:rowBytes]
	var tag [sha256.Size]byte
	signRow(mac, raw, index, tag[:0])
	if !hmac.Equal(tag[:], record[rowBytes:stride]) {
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
	var err error
	if s.owned != nil {
		err = s.owned.Close()
		s.owned = nil
	}
	if s.ownedPath != "" {
		if removeErr := os.Remove(s.ownedPath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			return errors.Join(err, removeErr)
		}
		s.ownedPath = ""
	}
	s.volume.Release()
	s.volume = nil
	return err
}
