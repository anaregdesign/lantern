package dataruntime

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"iter"
	"os"
	"path/filepath"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/core/privatefile"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/proto"
)

const (
	retiredBaselineSpoolSuffix = ".receipt-baseline-spool"
	retiredBaselineSpoolOwner  = "LANTERN-RECEIPT-BASELINE"
	retiredBaselineBatchRows   = 128
	retiredBaselineBatchBytes  = 1 << 20
)

const (
	retiredSpoolPolicy byte = iota + 1
	retiredSpoolRow
	retiredSpoolGroup
	retiredSpoolPosition
	retiredSpoolContribution
)

// RetiredBaselineSpool is the attempt-owned, immutable retired output of a
// validated union. The archive codec and generation stager borrow it until
// the attempt ends. No selected graph generation refers to this spool.
type RetiredBaselineSpool struct {
	dir       string
	db        *tarp.DB
	snapshot  *tarp.Snapshot
	highWater int64
	epochs    uint64
	receipts  uint64
	witness   tarpReceiptCut
}

type RetiredBaselineEpoch struct {
	Policy      mutationreceipt.RetiredEpochPolicy
	Fingerprint [32]byte
	Count       uint64
	Rows        iter.Seq2[mutationreceipt.Receipt, error]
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
			identity := append(append([]byte(nil), p.Epoch[:]...), row.ID[:]...)
			cut.addRetired(tarpRetiredRow, identity, raw)
			batch.Put(append(tarpServiceKey(batch.ID(), tarpRetiredRow), identity...), raw)
			if err := batch.Err(); err != nil {
				return err
			}
		}
	}
	return batch.Flush()
}

func (s *RetiredBaselineSpool) Metadata() (highWater int64, epochs, receipts uint64) {
	return s.highWater, s.epochs, s.receipts
}

func (s *RetiredBaselineSpool) Epochs(ctx context.Context) iter.Seq2[RetiredBaselineEpoch, error] {
	return func(yield func(RetiredBaselineEpoch, error) bool) {
		lower, upper := tarp.PrefixRange([]byte{retiredSpoolPolicy})
		epochs, receipts := s.epochs, s.receipts
		for entry, err := range s.snapshot.ScanRange(ctx, lower, upper) {
			if err != nil {
				yield(RetiredBaselineEpoch{}, err)
				return
			}
			if len(entry.Value) <= 8 {
				yield(RetiredBaselineEpoch{}, mutationreceipt.ErrInvalidRetiredCatalogSnapshot)
				return
			}
			count := binary.BigEndian.Uint64(entry.Value)
			var wire pb.ReceiptPolicy
			if err := proto.Unmarshal(entry.Value[8:], &wire); err != nil {
				yield(RetiredBaselineEpoch{}, err)
				return
			}
			config, fingerprint, err := receiptSnapshotStoreState(&wire, uint64(s.highWater))
			if err != nil || epochs == 0 || count == 0 || count > receipts || count > uint64(config.MaxEntries) ||
				!bytes.Equal(entry.Key[1:], config.Epoch[:]) {
				yield(RetiredBaselineEpoch{}, errors.Join(mutationreceipt.ErrInvalidRetiredCatalogSnapshot, err))
				return
			}
			epoch := RetiredBaselineEpoch{
				Policy: tarpRetiredEpochPolicy(config), Fingerprint: fingerprint.PolicyFingerprint, Count: count,
				Rows: s.rows(ctx, config.Epoch, count),
			}
			if !yield(epoch, nil) {
				return
			}
			epochs--
			receipts -= count
		}
		if epochs != 0 || receipts != 0 {
			yield(RetiredBaselineEpoch{}, mutationreceipt.ErrInvalidRetiredCatalogSnapshot)
		}
	}
}

func (s *RetiredBaselineSpool) rows(ctx context.Context, epoch mutationreceipt.Epoch, count uint64) iter.Seq2[mutationreceipt.Receipt, error] {
	return func(yield func(mutationreceipt.Receipt, error) bool) {
		remaining := count
		lower, upper := tarp.PrefixRange(append([]byte{retiredSpoolRow}, epoch[:]...))
		for entry, err := range s.snapshot.ScanRange(ctx, lower, upper) {
			if err != nil {
				yield(mutationreceipt.Receipt{}, err)
				return
			}
			if remaining == 0 {
				yield(mutationreceipt.Receipt{}, mutationreceipt.ErrInvalidRetiredCatalogSnapshot)
				return
			}
			row, err := decodeTarpReceipt(entry.Value, entry.Key[len(lower):])
			if err == nil && receiptSnapshotReceiptEpoch(row.ID) != epoch {
				err = mutationreceipt.ErrInvalidRetiredCatalogSnapshot
			}
			if !yield(row, err) || err != nil {
				return
			}
			remaining--
		}
		if remaining != 0 {
			yield(mutationreceipt.Receipt{}, mutationreceipt.ErrInvalidRetiredCatalogSnapshot)
		}
	}
}

func (s *RetiredBaselineSpool) close() error {
	if s == nil {
		return nil
	}
	var pinErr error
	if s.snapshot != nil {
		pinErr = s.snapshot.Close()
	}
	return errors.Join(pinErr, s.db.Close(), os.RemoveAll(s.dir))
}

type retiredBaselineRecord struct {
	receipt     mutationreceipt.Receipt
	policy      mutationreceipt.RetiredEpochPolicy
	fingerprint [32]byte
}

func retiredSnapshotRows(ctx context.Context, state mutationreceipt.RetiredCatalogSnapshot) iter.Seq2[retiredBaselineRecord, error] {
	return func(yield func(retiredBaselineRecord, error) bool) {
		if state.Version != 1 {
			yield(retiredBaselineRecord{}, mutationreceipt.ErrInvalidRetiredCatalogSnapshot)
			return
		}
		var previous mutationreceipt.Epoch
		for i, member := range state.Epochs {
			if member.State.Version != 1 || member.State.Epoch != member.Policy.Epoch ||
				member.State.ClockHighWaterMillis != state.ClockHighWaterMillis || len(member.State.Receipts) == 0 ||
				i != 0 && bytes.Compare(previous[:], member.Policy.Epoch[:]) >= 0 {
				yield(retiredBaselineRecord{}, mutationreceipt.ErrInvalidRetiredCatalogSnapshot)
				return
			}
			previous = member.Policy.Epoch
			for _, row := range member.State.Receipts {
				err := ctx.Err()
				if !yield(retiredBaselineRecord{row, member.Policy, member.State.PolicyFingerprint}, err) || err != nil {
					return
				}
			}
		}
	}
}

func (t *tarpReceiptTable) retiredBaselineRows(ctx context.Context) iter.Seq2[retiredBaselineRecord, error] {
	return func(yield func(retiredBaselineRecord, error) bool) {
		var epoch mutationreceipt.Epoch
		var policy mutationreceipt.RetiredEpochPolicy
		var fingerprint [32]byte
		for record, err := range t.records(ctx, tarpRetiredRow) {
			if err != nil {
				yield(retiredBaselineRecord{}, err)
				return
			}
			row, err := decodeTarpReceipt(record.raw, record.keyID)
			if err != nil {
				yield(retiredBaselineRecord{}, err)
				return
			}
			if row.DeadlineMillis <= t.cut.highWater {
				continue
			}
			if current := receiptSnapshotReceiptEpoch(row.ID); epoch != current {
				if current == t.cut.epoch {
					yield(retiredBaselineRecord{}, mutationreceipt.ErrInvalidRetiredCatalogSnapshot)
					return
				}
				stored, err := t.retiredPolicy(ctx, current)
				if errors.Is(err, tarp.ErrNotFound) {
					err = mutationreceipt.ErrInvalidRetiredCatalogSnapshot
				}
				if err != nil {
					yield(retiredBaselineRecord{}, err)
					return
				}
				epoch, policy, fingerprint = current, tarpRetiredEpochPolicy(stored.Config), stored.fingerprint
			}
			if !yield(retiredBaselineRecord{row, policy, fingerprint}, nil) {
				return
			}
		}
	}
}

// Each source has its own clock and per-epoch limits. The union writer checks
// cross-row relationships over the distinct raw union, which contains every row
// of each source; no second relationship set is needed to validate a source.
type retiredBaselineInput struct {
	active       mutationreceipt.Config
	highWater    int64
	policy       mutationreceipt.RetiredEpochPolicy
	fingerprint  [32]byte
	lastID       mutationreceipt.ID
	entries      int
	bytes        uint64
	epochEntries int
	epochBytes   uint64
}

func (v *retiredBaselineInput) check(record retiredBaselineRecord) error {
	p, row := record.policy, record.receipt
	if p.Epoch == v.active.Epoch {
		return mutationreceipt.ErrActiveEpochReceipt
	}
	if v.entries > 0 && bytes.Compare(v.lastID[:], row.ID[:]) >= 0 {
		return mutationreceipt.ErrInvalidRetiredCatalogSnapshot
	}
	config := mutationreceipt.Config{Epoch: p.Epoch, Retention: p.Retention, MaxEntries: p.MaxEntries, MaxBytes: p.MaxBytes}
	if v.epochEntries == 0 || p.Epoch != v.policy.Epoch {
		policy, err := mutationreceipt.New(config)
		if err != nil || policy.PolicyFingerprint() != record.fingerprint {
			return errors.Join(mutationreceipt.ErrInvalidRetiredCatalogSnapshot, err)
		}
		v.epochEntries, v.epochBytes = 0, 0
	} else if p != v.policy || record.fingerprint != v.fingerprint {
		return mutationreceipt.ErrInvalidRetiredCatalogSnapshot
	}
	cost := row.LogicalBytes()
	if v.entries >= v.active.MaxEntries || cost > v.active.MaxBytes-v.bytes {
		return mutationreceipt.ErrRetiredCatalogCapacity
	}
	if v.epochEntries >= p.MaxEntries || cost > p.MaxBytes-v.epochBytes {
		return errors.Join(mutationreceipt.ErrInvalidRetiredCatalogSnapshot, mutationreceipt.ErrInvalidSnapshot)
	}
	if err := mutationreceipt.ValidateActiveSnapshotRow(config, v.highWater, row); err != nil {
		return errors.Join(mutationreceipt.ErrInvalidRetiredCatalogSnapshot, err)
	}
	v.lastID, v.policy, v.fingerprint = row.ID, p, record.fingerprint
	v.entries++
	v.bytes += cost
	v.epochEntries++
	v.epochBytes += cost
	return nil
}

type retiredBaselineWriter struct {
	spool        *RetiredBaselineSpool
	active       mutationreceipt.Config
	batch        tarp.WriteBatch
	pending      map[string]uint32
	batchBytes   int
	rawEntries   int
	rawBytes     uint64
	policy       mutationreceipt.RetiredEpochPolicy
	fingerprint  [32]byte
	epochEntries uint64
	epochBytes   uint64
}

// reclaimRetiredBaselineSpool runs under the graph database's process lock.
// The spool is a sibling because Tarp owns and validates every child of
// its storage directory. Refuse to recurse into an unmarked directory.
func reclaimRetiredBaselineSpool(dir string) error {
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("invalid receipt baseline spool workspace %q", dir)
	}
	owner, err := os.Lstat(filepath.Join(dir, retiredBaselineSpoolOwner))
	if errors.Is(err, os.ErrNotExist) {
		// A process can exit between creating the workspace and its marker.
		return os.Remove(dir)
	}
	if err != nil {
		return err
	}
	if !owner.Mode().IsRegular() || owner.Size() != 0 {
		return fmt.Errorf("invalid receipt baseline spool owner in %q", dir)
	}
	return os.RemoveAll(dir)
}

func prepareRetiredBaselineSpoolDirectory(dir string) error {
	if err := reclaimRetiredBaselineSpool(dir); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	// Persist the marker before creating spool data so a reboot can safely
	// distinguish this workspace from an unrelated sibling.
	owner, err := os.OpenFile(filepath.Join(dir, retiredBaselineSpoolOwner), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return errors.Join(err, os.Remove(dir))
	}
	if err := errors.Join(owner.Sync(), owner.Close(), privatefile.SyncDirectory(dir)); err != nil {
		return errors.Join(err, os.RemoveAll(dir))
	}
	return nil
}

func newRetiredBaselineSpool(ctx context.Context, dir string, highWater int64) (*RetiredBaselineSpool, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := prepareRetiredBaselineSpoolDirectory(dir); err != nil {
		return nil, err
	}
	db, err := tarp.OpenContext(ctx, filepath.Join(dir, "rows"), tarp.Options{
		BTreeMemoryBudgetBytes: 4 << 20, ValueCacheBudgetBytes: 64 << 20,
		MaxRecordBytes: 33 << 20, ReadFileHandles: 8,
	})
	if err != nil {
		return nil, errors.Join(err, os.RemoveAll(dir))
	}
	return &RetiredBaselineSpool{dir: dir, db: db, highWater: highWater}, nil
}

func (w *retiredBaselineWriter) flush(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if w.batch.Len() == 0 {
		return nil
	}
	if err := w.spool.db.Apply(&w.batch); err != nil {
		return err
	}
	// Reset retains Tarp's arena. Do not reuse an oversized receipt's arena
	// for subsequent narrow pages.
	if w.batchBytes > retiredBaselineBatchBytes {
		w.batch = tarp.WriteBatch{}
	} else {
		w.batch.Reset()
	}
	clear(w.pending)
	w.batchBytes = 0
	return nil
}

func (w *retiredBaselineWriter) reserve(ctx context.Context, rows, width int) error {
	if w.batch.Len() != 0 && (w.batch.Len()+rows > retiredBaselineBatchRows || w.batchBytes+width > retiredBaselineBatchBytes) {
		return w.flush(ctx)
	}
	return ctx.Err()
}

func (w *retiredBaselineWriter) put(key, raw []byte) {
	w.batch.Put(key, raw)
	w.batchBytes += len(key) + len(raw)
}

type retiredBaselineRelationship struct {
	key   []byte
	value uint32
}

// needsRelationship checks both the queued and durable prefix without copying
// anything into the batch. A reserve-time flush can only move that prefix to disk.
func (w *retiredBaselineWriter) needsRelationship(ctx context.Context, key []byte, value uint32) (bool, error) {
	var previous uint32
	if cached, ok := w.pending[string(key)]; ok {
		previous = cached
	} else {
		raw, err := w.spool.db.GetContext(ctx, key)
		if errors.Is(err, tarp.ErrNotFound) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		if len(raw) != 4 {
			return false, mutationreceipt.ErrInvalidRetiredCatalogSnapshot
		}
		previous = binary.BigEndian.Uint32(raw)
	}
	// Group cardinality can repeat. A position or contribution can appear
	// only once after exact operation-ID duplicates have been folded.
	if key[0] != retiredSpoolGroup || previous != value {
		return false, errors.Join(mutationreceipt.ErrInvalidRetiredCatalogSnapshot, mutationreceipt.ErrInvalidSnapshot)
	}
	return false, nil
}

func (w *retiredBaselineWriter) finishEpoch(ctx context.Context) error {
	if w.epochEntries == 0 {
		return nil
	}
	config := mutationreceipt.Config{
		Epoch: w.policy.Epoch, Retention: w.policy.Retention, MaxEntries: w.policy.MaxEntries, MaxBytes: w.policy.MaxBytes,
	}
	policy := receiptSnapshotPolicy(config, w.fingerprint)
	key := append([]byte{retiredSpoolPolicy}, w.policy.Epoch[:]...)
	if err := w.reserve(ctx, 1, len(key)+8+proto.Size(policy)); err != nil {
		return err
	}
	raw, err := proto.MarshalOptions{Deterministic: true}.MarshalAppend(binary.BigEndian.AppendUint64(nil, w.epochEntries), policy)
	if err != nil {
		return err
	}
	w.put(key, raw)
	w.spool.witness.addRetired(tarpRetiredPolicy, w.policy.Epoch[:], raw[8:])
	w.spool.epochs++
	w.epochEntries, w.epochBytes = 0, 0
	return nil
}

func (w *retiredBaselineWriter) add(ctx context.Context, record retiredBaselineRecord) error {
	p, row := record.policy, record.receipt
	if w.rawEntries == 0 || p.Epoch != w.policy.Epoch {
		if err := w.finishEpoch(ctx); err != nil {
			return err
		}
		w.policy, w.fingerprint = p, record.fingerprint
	} else if p != w.policy || record.fingerprint != w.fingerprint {
		return mutationreceipt.ErrInvalidRetiredCatalogSnapshot
	}
	cost := row.LogicalBytes()
	if w.rawEntries >= w.active.MaxEntries || cost > w.active.MaxBytes-w.rawBytes {
		return mutationreceipt.ErrRetiredCatalogCapacity
	}
	w.rawEntries++
	w.rawBytes += cost
	relationships := [3]retiredBaselineRelationship{
		{key: append(append([]byte{retiredSpoolGroup}, p.Epoch[:]...), row.Group[:]...), value: row.Count},
		{key: binary.BigEndian.AppendUint32(append(append([]byte{retiredSpoolPosition}, p.Epoch[:]...), row.Group[:]...), row.Index)},
	}
	if row.HasContrib {
		relationships[2].key = append(append([]byte{retiredSpoolContribution}, p.Epoch[:]...), row.ContribID[:]...)
	}
	edits := relationships[:0]
	width := 0
	for _, rel := range relationships {
		if rel.key == nil {
			break
		}
		needed, err := w.needsRelationship(ctx, rel.key, rel.value)
		if err != nil {
			return err
		}
		if needed {
			edits = append(edits, rel)
			width += len(rel.key) + 4
		}
	}
	var frame *pb.SnapshotReceipt
	var key []byte
	if row.DeadlineMillis > w.spool.highWater {
		if w.epochEntries >= uint64(p.MaxEntries) || cost > p.MaxBytes-w.epochBytes {
			return errors.Join(mutationreceipt.ErrInvalidRetiredCatalogSnapshot, mutationreceipt.ErrInvalidSnapshot)
		}
		var err error
		frame, err = borrowedReceiptSnapshotRow(row)
		if err != nil {
			return err
		}
		key = append(append([]byte{retiredSpoolRow}, p.Epoch[:]...), row.ID[:]...)
		width += len(key) + proto.Size(frame)
	}
	rows := len(edits)
	if frame != nil {
		rows++
	}
	if err := w.reserve(ctx, rows, width); err != nil {
		return err
	}
	for _, rel := range edits {
		w.pending[string(rel.key)] = rel.value
		w.put(rel.key, binary.BigEndian.AppendUint32(nil, rel.value))
	}
	if frame != nil {
		raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(frame)
		if err != nil {
			return err
		}
		w.put(key, raw)
		w.spool.witness.addRetired(tarpRetiredRow, key[1:], raw)
		w.spool.receipts++
		w.epochEntries++
		w.epochBytes += cost
	}
	if w.batch.Len() >= retiredBaselineBatchRows || w.batchBytes >= retiredBaselineBatchBytes {
		return w.flush(ctx)
	}
	return ctx.Err()
}

func pullRetiredBaselineRows(rows iter.Seq2[retiredBaselineRecord, error], slot *retiredBaselineRecord) (next func() (error, bool), stop func()) {
	// Pull retains its last yield while decoding the next row. Yield only
	// the error signal so the merge can release the record before advancing.
	return iter.Pull(func(yield func(error) bool) {
		for row, err := range rows {
			*slot = row
			if !yield(err) || err != nil {
				return
			}
		}
	})
}

func spoolRetiredBaselineUnion(
	ctx context.Context, dir string, policy mutationreceipt.Config, highWater int64,
	incoming mutationreceipt.RetiredCatalogSnapshot, source *SealedRetiredReceiptSource, selected *tarpReceiptTable,
) (result *RetiredBaselineSpool, err error) {
	if incoming.ClockHighWaterMillis < 0 || selected.cut.highWater < 0 {
		return nil, mutationreceipt.ErrInvalidRetiredCatalogSnapshot
	}
	if incoming.ClockHighWaterMillis > highWater || selected.cut.highWater > highWater {
		return nil, mutationreceipt.ErrRetiredCatalogClockRollback
	}
	inputRows := retiredSnapshotRows(ctx, incoming)
	if source != nil {
		if incomingHighWater, _, total := source.Metadata(); incomingHighWater != incoming.ClockHighWaterMillis ||
			total == 0 || len(incoming.Epochs) != 0 {
			return nil, mutationreceipt.ErrInvalidRetiredCatalogSnapshot
		}
		inputRows = source.records(ctx)
	}
	spool, err := newRetiredBaselineSpool(ctx, dir, highWater)
	if err != nil {
		return nil, err
	}
	defer func() {
		if result == nil {
			err = errors.Join(err, spool.close())
		}
	}()
	var a, b retiredBaselineRecord
	nextIncoming, stopIncoming := pullRetiredBaselineRows(inputRows, &a)
	defer stopIncoming()
	nextSelected, stopSelected := pullRetiredBaselineRows(selected.retiredBaselineRows(ctx), &b)
	defer stopSelected()

	ea, hasA := nextIncoming()
	eb, hasB := nextSelected()
	inputA := retiredBaselineInput{active: policy, highWater: incoming.ClockHighWaterMillis}
	inputB := retiredBaselineInput{active: policy, highWater: selected.cut.highWater}
	writer := retiredBaselineWriter{spool: spool, active: policy, pending: make(map[string]uint32)}
	for hasA || hasB {
		if err := errors.Join(ea, eb); err != nil {
			return nil, err
		}
		order := bytes.Compare(a.receipt.ID[:], b.receipt.ID[:])
		useA, useB := hasA && (!hasB || order <= 0), hasB && (!hasA || order >= 0)
		if useA {
			if err := inputA.check(a); err != nil {
				return nil, err
			}
		}
		if useB {
			if err := inputB.check(b); err != nil {
				return nil, err
			}
		}
		if useA && useB && (a.policy != b.policy || a.fingerprint != b.fingerprint || !sameReceiptWALDecision(a.receipt, b.receipt)) {
			return nil, mutationreceipt.ErrInvalidRetiredCatalogSnapshot
		}
		row := &b
		if useA {
			row = &a
		}
		if err := writer.add(ctx, *row); err != nil {
			return nil, err
		}
		// An exact duplicate consumes both lookaheads before either pull.
		if useA {
			a = retiredBaselineRecord{}
		}
		if useB {
			b = retiredBaselineRecord{}
		}
		if useA {
			ea, hasA = nextIncoming()
		}
		if useB {
			eb, hasB = nextSelected()
		}
	}
	if err := writer.finishEpoch(ctx); err != nil {
		return nil, err
	}
	if err := writer.flush(ctx); err != nil {
		return nil, err
	}
	spool.snapshot, err = spool.db.Snapshot()
	if err != nil {
		return nil, err
	}
	return spool, nil
}
