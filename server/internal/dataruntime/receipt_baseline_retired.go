package dataruntime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"iter"
	"math"
	"os"
	"path/filepath"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/core/privatefile"
	"github.com/anaregdesign/tarp"
)

const (
	retiredBaselineSpoolSuffix = ".receipt-baseline-spool"
	retiredBaselineSpoolOwner  = "LANTERN-RECEIPT-BASELINE"
)

type RetiredBaselineEpoch struct {
	Policy      mutationreceipt.RetiredEpochPolicy
	Fingerprint [32]byte
	Count       uint64
	Rows        iter.Seq2[mutationreceipt.Receipt, error]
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

// Check the live stream under its source clock and per-epoch limits. Transfer
// checks relationships for the distinct raw union. A selected ledger certifies
// its relationships directly from durable postings.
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

// reclaimRetiredBaselineSpool runs under the graph database's process lock.
// It handles pre-unlink names and unselected staging data. Refuse to recurse
// into an unmarked directory.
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

type retiredBaselineUnionLimits struct {
	active       mutationreceipt.Config
	highWater    int64
	rawEntries   int
	rawBytes     uint64
	policy       mutationreceipt.RetiredEpochPolicy
	fingerprint  [32]byte
	epochEntries int
	epochBytes   uint64
}

func (v *retiredBaselineUnionLimits) add(record retiredBaselineRecord) (live, startsEpoch bool, err error) {
	p, row := record.policy, record.receipt
	if v.rawEntries == 0 || p.Epoch != v.policy.Epoch {
		v.policy, v.fingerprint = p, record.fingerprint
		v.epochEntries, v.epochBytes = 0, 0
	} else if p != v.policy || record.fingerprint != v.fingerprint {
		return false, false, mutationreceipt.ErrInvalidRetiredCatalogSnapshot
	}
	cost := row.LogicalBytes()
	if v.rawEntries >= v.active.MaxEntries || cost > v.active.MaxBytes-v.rawBytes {
		return false, false, mutationreceipt.ErrRetiredCatalogCapacity
	}
	v.rawEntries++
	v.rawBytes += cost
	if row.DeadlineMillis <= v.highWater {
		return false, false, nil
	}
	if v.epochEntries >= p.MaxEntries || cost > p.MaxBytes-v.epochBytes {
		return false, false, errors.Join(mutationreceipt.ErrInvalidRetiredCatalogSnapshot, mutationreceipt.ErrInvalidSnapshot)
	}
	v.epochEntries++
	v.epochBytes += cost
	return true, v.epochEntries == 1, nil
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
	ctx context.Context, db *graphstore.DB, policy mutationreceipt.Config, highWater int64,
	incoming mutationreceipt.RetiredCatalogSnapshot, source *SealedRetiredReceiptSource, selected *tarpReceiptTable,
) (*RetiredBaselineSpool, error) {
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
	merge := func(visit func(retiredBaselineRecord, bool, bool) error) error {
		return mergeRetiredBaselineRows(ctx,
			retiredBaselineUnionLimits{active: policy, highWater: highWater},
			retiredBaselineInput{active: policy, highWater: incoming.ClockHighWaterMillis},
			retiredBaselineInput{active: policy, highWater: selected.cut.highWater},
			inputRows, selected.retiredBaselineRows(ctx), visit)
	}
	return spoolRetiredBaselineRows(ctx, db, policy, highWater, merge)
}

func spoolRetiredBaselineRows(ctx context.Context, db *graphstore.DB, policy mutationreceipt.Config, highWater int64,
	merge func(visit func(retiredBaselineRecord, bool, bool) error) error,
) (*RetiredBaselineSpool, error) {
	plan := retiredBaselineSpoolWriter{limit: math.MaxInt64}
	// Use the same pin and sealed input for both passes. The relationship
	// sorter releases its runs before we reserve and write the replay file.
	if err := verifyReceiptSnapshotRelationships(ctx, db.Directory(), uint64(policy.MaxEntries), policy.Epoch, db.VerifyOrderedScratchKeys,
		func(post func(mutationreceipt.SnapshotRelationship) error) error {
			return merge(func(record retiredBaselineRecord, live, startsEpoch bool) error {
				row := record.receipt
				if err := post(mutationreceipt.SnapshotRelationship{
					Epoch: record.policy.Epoch, Group: row.Group, Index: row.Index, Count: row.Count,
					HasContrib: row.HasContrib, ContribID: row.ContribID,
				}); err != nil {
					return err
				}
				if live {
					return plan.add(record, startsEpoch)
				}
				return nil
			})
		}); err != nil {
		return nil, err
	}
	return materializeRetiredBaselineSpool(ctx, db, highWater, plan.layout, func(add func(retiredBaselineRecord, bool) error) error {
		return merge(func(record retiredBaselineRecord, live, startsEpoch bool) error {
			if live {
				return add(record, startsEpoch)
			}
			return nil
		})
	})
}

func mergeRetiredBaselineRows(
	ctx context.Context, limits retiredBaselineUnionLimits, inputA, inputB retiredBaselineInput,
	rowsA, rowsB iter.Seq2[retiredBaselineRecord, error],
	visit func(record retiredBaselineRecord, live, startsEpoch bool) error,
) error {
	var a, b retiredBaselineRecord
	nextIncoming, stopIncoming := pullRetiredBaselineRows(rowsA, &a)
	defer stopIncoming()
	nextSelected, stopSelected := pullRetiredBaselineRows(rowsB, &b)
	defer stopSelected()

	ea, hasA := nextIncoming()
	eb, hasB := nextSelected()
	for hasA || hasB {
		if err := errors.Join(ctx.Err(), ea, eb); err != nil {
			return err
		}
		order := bytes.Compare(a.receipt.ID[:], b.receipt.ID[:])
		useA, useB := hasA && (!hasB || order <= 0), hasB && (!hasA || order >= 0)
		if useA {
			if err := inputA.check(a); err != nil {
				return err
			}
		}
		if useB {
			if err := inputB.check(b); err != nil {
				return err
			}
		}
		if useA && useB && (a.policy != b.policy || a.fingerprint != b.fingerprint || !sameReceiptWALDecision(a.receipt, b.receipt)) {
			return mutationreceipt.ErrInvalidRetiredCatalogSnapshot
		}
		row := &b
		if useA {
			row = &a
		}
		live, startsEpoch, err := limits.add(*row)
		if err != nil {
			return err
		}
		if err := visit(*row, live, startsEpoch); err != nil {
			return err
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
	return ctx.Err()
}
