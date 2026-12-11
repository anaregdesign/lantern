package dataruntime

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"iter"
	"os"
	"path/filepath"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/core/privatefile"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/protoschema"
	"google.golang.org/protobuf/proto"
)

const (
	retiredSpoolFrameHeader = 4 // protobuf byte length
	retiredSpoolEpochCount  = 8 // number of following receipt frames
	retiredSpoolPolicyMax   = 128
)

type retiredBaselineSpoolLayout struct {
	size             int64
	epochs, receipts uint64
}

// RetiredBaselineSpool owns one unlinked file and its exact encoded extent.
// The archive codec and hidden stager can replay it without either input.
type RetiredBaselineSpool struct {
	file      *os.File
	volume    *scratch.VolumeLease
	highWater int64
	layout    retiredBaselineSpoolLayout
	witness   tarpReceiptCut
}

func materializeRetiredBaselineSpool(ctx context.Context, db *graphstore.DB, highWater int64, layout retiredBaselineSpoolLayout,
	replay func(add func(retiredBaselineRecord, bool) error) error,
) (_ *RetiredBaselineSpool, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	spool := &RetiredBaselineSpool{layout: layout, highWater: highWater}
	if layout.size == 0 {
		return spool, nil
	}
	file, err := openRetiredBaselineSpoolFile(db.Directory() + retiredBaselineSpoolSuffix)
	if err != nil {
		return nil, err
	}
	spool.file = file
	sealed := false
	defer func() {
		if !sealed {
			err = errors.Join(err, spool.Close())
		}
	}()
	if budget := db.VolumeBudget(); budget != nil {
		spool.volume, err = budget.Reserve(ctx, file, uint64(layout.size), 1)
		if err != nil {
			return nil, fmt.Errorf("reserve retired Receipt spool: %w", err)
		}
	}
	writer := retiredBaselineSpoolWriter{file: file, limit: layout.size}
	if err := replay(writer.add); err != nil {
		return nil, err
	}
	if writer.layout != layout {
		return nil, mutationreceipt.ErrInvalidRetiredCatalogSnapshot
	}
	if err := writer.finishEpoch(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	spool.witness = writer.witness
	sealed = true
	return spool, nil
}

func openRetiredBaselineSpoolFile(dir string) (*os.File, error) {
	// A crash before unlink must leave the empty name outside Tarp's sealed
	// directory, where its existing owner marker makes reclamation safe.
	if err := prepareRetiredBaselineSpoolDirectory(dir); err != nil {
		return nil, err
	}
	file, err := privatefile.CreateTemp(dir, ".lantern-retired-receipts-")
	if err != nil {
		return nil, errors.Join(err, reclaimRetiredBaselineSpool(dir))
	}
	if err := os.Remove(file.Name()); err != nil {
		return nil, errors.Join(fmt.Errorf("unlink retired Receipt spool: %w", err), file.Close(), reclaimRetiredBaselineSpool(dir))
	}
	return file, nil
}

// Close releases the spool file and its volume reservation.
func (s *RetiredBaselineSpool) Close() error {
	if s == nil || s.file == nil {
		return nil
	}
	// A share-delete filesystem may keep the name delete-pending until Close.
	err := errors.Join(s.file.Close(), reclaimRetiredBaselineSpool(filepath.Dir(s.file.Name())))
	s.file = nil
	s.volume.Release()
	s.volume = nil
	return err
}

// The first pass sizes exactly the same frames without encoding them. The
// second may backpatch a count within the extent but cannot grow past it.
type retiredBaselineSpoolWriter struct {
	file        *os.File // nil during sizing
	limit       int64
	layout      retiredBaselineSpoolLayout
	epochOffset int64
	epochRows   uint64
	witness     tarpReceiptCut
}

func (w *retiredBaselineSpoolWriter) add(record retiredBaselineRecord, startsEpoch bool) error {
	p := record.policy
	if startsEpoch {
		if err := w.finishEpoch(); err != nil {
			return err
		}
		w.epochOffset, w.epochRows = w.layout.size, 0
		config := mutationreceipt.Config{Epoch: p.Epoch, Retention: p.Retention, MaxEntries: p.MaxEntries, MaxBytes: p.MaxBytes}
		if err := w.writeFrame(tarpRetiredPolicy, p.Epoch[:], receiptSnapshotPolicy(config, record.fingerprint)); err != nil {
			return err
		}
		w.layout.epochs++
	}
	frame, err := borrowedReceiptSnapshotRow(record.receipt)
	if err != nil {
		return err
	}
	identity := retiredBaselineRowIdentity(p.Epoch, record.receipt.ID)
	if err := w.writeFrame(tarpRetiredRow, identity[:], frame); err != nil {
		return err
	}
	w.epochRows++
	w.layout.receipts++
	return nil
}

func (w *retiredBaselineSpoolWriter) writeFrame(family byte, identity []byte, frame proto.Message) error {
	header, maxWidth := retiredSpoolFrameHeader, tarpstorage.GraphMaxRecordBytes
	if family == tarpRetiredPolicy {
		header += retiredSpoolEpochCount
		maxWidth = retiredSpoolPolicyMax
	}
	size := proto.Size(frame)
	if size <= 0 || size > maxWidth || int64(header+size) > w.limit-w.layout.size {
		return fmt.Errorf("%w: retired Receipt spool frame exceeds its extent", mutationreceipt.ErrInvalidRetiredCatalogSnapshot)
	}
	if w.file != nil {
		raw := make([]byte, header, header+size)
		binary.BigEndian.PutUint32(raw[header-retiredSpoolFrameHeader:], uint32(size))
		raw, err := (proto.MarshalOptions{Deterministic: true}).MarshalAppend(raw, frame)
		if err != nil {
			return err
		}
		if len(raw) != header+size {
			return mutationreceipt.ErrInvalidRetiredCatalogSnapshot
		}
		if _, err := w.file.Write(raw); err != nil {
			return err
		}
		w.witness.addRetired(family, identity, raw[header:])
	}
	w.layout.size += int64(header + size)
	return nil
}

func (w *retiredBaselineSpoolWriter) finishEpoch() error {
	if w.file == nil || w.epochRows == 0 {
		return nil
	}
	var count [retiredSpoolEpochCount]byte
	binary.BigEndian.PutUint64(count[:], w.epochRows)
	_, err := w.file.WriteAt(count[:], w.epochOffset)
	return err
}

func retiredBaselineRowIdentity(epoch mutationreceipt.Epoch, id mutationreceipt.ID) [len(mutationreceipt.Epoch{}) + len(mutationreceipt.ID{})]byte {
	var key [len(mutationreceipt.Epoch{}) + len(mutationreceipt.ID{})]byte
	copy(key[:], epoch[:])
	copy(key[len(epoch):], id[:])
	return key
}

func (s *RetiredBaselineSpool) Metadata() (highWater int64, epochs, receipts uint64) {
	return s.highWater, s.layout.epochs, s.layout.receipts
}

// Epochs replays the whole seal each time. A member's Rows borrows this pass's
// cursor and must be exhausted before advancing to the next member.
func (s *RetiredBaselineSpool) Epochs(ctx context.Context) iter.Seq2[RetiredBaselineEpoch, error] {
	return func(yield func(RetiredBaselineEpoch, error) bool) {
		if err := s.visitEpochs(ctx, yield); err != nil {
			yield(RetiredBaselineEpoch{}, err)
		}
	}
}

func (s *RetiredBaselineSpool) visitEpochs(ctx context.Context, yield func(RetiredBaselineEpoch, error) bool) error {
	if err := ctx.Err(); err != nil || s.layout.size == 0 {
		return err
	}
	if s.file == nil {
		return os.ErrClosed
	}
	info, err := s.file.Stat()
	if err != nil {
		return err
	}
	if info.Size() != s.layout.size {
		return mutationreceipt.ErrInvalidRetiredCatalogSnapshot
	}
	reader := retiredBaselineSpoolReader{
		in:   bufio.NewReader(io.NewSectionReader(s.file, 0, s.layout.size)),
		left: s.layout.size,
	}
	receipts := s.layout.receipts
	var previous mutationreceipt.Epoch
	for range s.layout.epochs {
		if err := ctx.Err(); err != nil {
			return err
		}
		var header [retiredSpoolEpochCount]byte
		if err := reader.read(header[:]); err != nil {
			return err
		}
		count := binary.BigEndian.Uint64(header[:])
		raw, err := reader.readFrame(retiredSpoolPolicyMax)
		if err != nil {
			return err
		}
		policy, err := decodeTarpReceiptPolicy(raw, s.highWater)
		if err != nil || count == 0 || count > receipts || count > uint64(policy.MaxEntries) ||
			bytes.Compare(previous[:], policy.Epoch[:]) >= 0 {
			return errors.Join(mutationreceipt.ErrInvalidRetiredCatalogSnapshot, err)
		}
		previous = policy.Epoch
		reader.witness.addRetired(tarpRetiredPolicy, policy.Epoch[:], raw)
		remaining := count
		var last mutationreceipt.ID
		var rowErr error
		rows := func(visit func(mutationreceipt.Receipt, error) bool) {
			for remaining > 0 && rowErr == nil {
				var row mutationreceipt.Receipt
				row, rowErr = reader.row(ctx, policy.Epoch, last)
				if rowErr != nil {
					visit(mutationreceipt.Receipt{}, rowErr)
					return
				}
				last = row.ID
				remaining--
				if !visit(row, nil) {
					return
				}
			}
		}
		if !yield(RetiredBaselineEpoch{Policy: tarpRetiredEpochPolicy(policy.Config), Fingerprint: policy.fingerprint, Count: count, Rows: rows}, nil) {
			return nil
		}
		if rowErr != nil {
			return rowErr
		}
		if remaining != 0 {
			return mutationreceipt.ErrInvalidRetiredCatalogSnapshot
		}
		receipts -= count
	}
	if receipts != 0 || reader.left != 0 || reader.witness != s.witness {
		return mutationreceipt.ErrInvalidRetiredCatalogSnapshot
	}
	return ctx.Err()
}

type retiredBaselineSpoolReader struct {
	in      *bufio.Reader
	left    int64
	witness tarpReceiptCut
}

func (r *retiredBaselineSpoolReader) read(dst []byte) error {
	if int64(len(dst)) > r.left {
		return mutationreceipt.ErrInvalidRetiredCatalogSnapshot
	}
	if _, err := io.ReadFull(r.in, dst); err != nil {
		return errors.Join(mutationreceipt.ErrInvalidRetiredCatalogSnapshot, err)
	}
	r.left -= int64(len(dst))
	return nil
}

func (r *retiredBaselineSpoolReader) readFrame(maxWidth int) ([]byte, error) {
	var header [retiredSpoolFrameHeader]byte
	if err := r.read(header[:]); err != nil {
		return nil, err
	}
	width := int64(binary.BigEndian.Uint32(header[:]))
	if width == 0 || width > int64(maxWidth) || width > r.left {
		return nil, mutationreceipt.ErrInvalidRetiredCatalogSnapshot
	}
	raw := make([]byte, width)
	if err := r.read(raw); err != nil {
		return nil, err
	}
	return raw, nil
}

func (r *retiredBaselineSpoolReader) row(ctx context.Context, epoch mutationreceipt.Epoch, last mutationreceipt.ID) (mutationreceipt.Receipt, error) {
	if err := ctx.Err(); err != nil {
		return mutationreceipt.Receipt{}, err
	}
	raw, err := r.readFrame(tarpstorage.GraphMaxRecordBytes)
	if err != nil {
		return mutationreceipt.Receipt{}, err
	}
	var frame pb.SnapshotReceipt
	if err := proto.Unmarshal(raw, &frame); err != nil {
		return mutationreceipt.Receipt{}, err
	}
	if err := protoschema.RejectUnknownFields(frame.ProtoReflect()); err != nil {
		return mutationreceipt.Receipt{}, err
	}
	row, err := receiptFromSnapshotRow(&frame)
	if err != nil || receiptSnapshotReceiptEpoch(row.ID) != epoch || bytes.Compare(last[:], row.ID[:]) >= 0 {
		return mutationreceipt.Receipt{}, errors.Join(mutationreceipt.ErrInvalidRetiredCatalogSnapshot, err)
	}
	key := retiredBaselineRowIdentity(epoch, row.ID)
	r.witness.addRetired(tarpRetiredRow, key[:], raw)
	return row, nil
}

func (s *RetiredBaselineSpool) stage(ctx context.Context, target *graphstore.Generation, cut *tarpReceiptCut) error {
	batch := target.NewBatch(ctx, 128, 1<<20)
	for member, err := range s.Epochs(ctx) {
		if err != nil {
			return err
		}
		p := member.Policy
		config := mutationreceipt.Config{Epoch: p.Epoch, Retention: p.Retention, MaxEntries: p.MaxEntries, MaxBytes: p.MaxBytes}
		raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(receiptSnapshotPolicy(config, member.Fingerprint))
		if err != nil {
			return err
		}
		cut.addRetired(tarpRetiredPolicy, p.Epoch[:], raw)
		batch.Put(append(tarpServiceKey(batch.ID(), tarpRetiredPolicy), p.Epoch[:]...), raw)
		if err := batch.Err(); err != nil {
			return err
		}
		for row, err := range member.Rows {
			if err != nil {
				return err
			}
			if err := batch.Err(); err != nil {
				return err
			}
			raw, err := encodeTarpReceipt(row)
			if err != nil {
				return err
			}
			identity := retiredBaselineRowIdentity(p.Epoch, row.ID)
			cut.addRetired(tarpRetiredRow, identity[:], raw)
			batch.Put(append(tarpServiceKey(batch.ID(), tarpRetiredRow), identity[:]...), raw)
			putTarpRetiredReceiptRelationships(batch, batch.ID(), p.Epoch, row)
			if err := batch.Err(); err != nil {
				return err
			}
		}
	}
	return batch.Flush()
}
