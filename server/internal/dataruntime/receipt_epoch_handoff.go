package dataruntime

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"math"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/tarp"
)

// PrepareStoppedReceiptHandoff converts the certified predecessor ledger into
// a next-epoch Receipt capture at the authenticated handoff clock. The donor
// passes nil. A receiver supplies the donor's sealed candidate and retains
// its independent Graph and Origin sources. The caller owns the stopped
// authority, frozen read view, donor source and returned RetiredSpool.
func PrepareStoppedReceiptHandoff(ctx context.Context, db *graphstore.DB, frozen *graphstore.ReadView,
	predecessor, successor mutationreceipt.Config, highWater int64, donor *ReceiptWholeStateCapture,
) (ReceiptWholeStateCapture, error) {
	if db == nil || frozen == nil || frozen.Database() != db || frozen.Snapshot == nil ||
		predecessor.Epoch == successor.Epoch {
		return ReceiptWholeStateCapture{}, mutationreceipt.ErrInvalidSnapshot
	}
	table, err := openTarpReceiptTable(ctx, frozen.Generation, frozen.Snapshot, clearReceiptClockHighWater(predecessor), true)
	if err != nil {
		return ReceiptWholeStateCapture{}, fmt.Errorf("verify frozen Receipt profile: %w", err)
	}
	return prepareStoppedReceiptHandoff(ctx, db, table, successor, highWater, donor)
}

func prepareStoppedReceiptHandoff(ctx context.Context, db *graphstore.DB, table *tarpReceiptTable,
	successor mutationreceipt.Config, highWater int64, donor *ReceiptWholeStateCapture,
) (ReceiptWholeStateCapture, error) {
	if table.cut.epoch == successor.Epoch || highWater < 0 || highWater > math.MaxInt64/int64(time.Millisecond) {
		return ReceiptWholeStateCapture{}, mutationreceipt.ErrInvalidSnapshot
	}
	successor.ClockHighWater = time.UnixMilli(highWater)
	validator, err := mutationreceipt.New(successor)
	if err != nil {
		return ReceiptWholeStateCapture{}, err
	}
	if table.cut.highWater > highWater {
		return ReceiptWholeStateCapture{}, mutationreceipt.ErrRetiredCatalogClockRollback
	}
	if _, err := table.retiredPolicy(ctx, successor.Epoch); !errors.Is(err, tarp.ErrNotFound) {
		return ReceiptWholeStateCapture{}, errors.Join(mutationreceipt.ErrActiveEpochReceipt, err)
	}
	if err := table.certifyLedger(ctx); err != nil {
		return ReceiptWholeStateCapture{}, fmt.Errorf("verify frozen Receipt ledger: %w", err)
	}
	active := mutationreceipt.Snapshot{
		Version: 1, Epoch: successor.Epoch, PolicyFingerprint: validator.PolicyFingerprint(),
		ClockHighWaterMillis: highWater, Receipts: []mutationreceipt.Receipt{},
	}
	candidate := ReceiptWholeStateCapture{}
	var donorRows iter.Seq2[retiredBaselineRecord, error]
	if donor != nil {
		donorRows, err = stoppedReceiptDonorRows(ctx, table, *donor, successor, active)
		if err != nil {
			return ReceiptWholeStateCapture{}, err
		}
		candidate = *donor
	} else {
		donorRows = func(func(retiredBaselineRecord, error) bool) {}
	}
	localRows := table.stoppedReceiptRows(ctx, highWater)
	merge := func(visit func(retiredBaselineRecord, bool, bool) error) error {
		input := retiredBaselineInput{active: successor, highWater: highWater}
		return mergeRetiredBaselineRows(ctx, retiredBaselineUnionLimits{active: successor, highWater: highWater},
			input, input, donorRows, localRows, visit)
	}
	spool, err := spoolRetiredBaselineRows(ctx, db, successor, highWater, merge)
	if err != nil {
		return ReceiptWholeStateCapture{}, fmt.Errorf("carry frozen Receipt originals: %w", err)
	}
	candidate.Policy, candidate.Receipts, candidate.ActiveSource = successor, active, nil
	candidate.Retired = mutationreceipt.RetiredCatalogSnapshot{
		Version: 1, ClockHighWaterMillis: highWater, Epochs: []mutationreceipt.RetiredEpochSnapshot{},
	}
	candidate.RetiredSource, candidate.RetiredSpool = nil, spool
	return candidate, nil
}

func stoppedReceiptDonorRows(ctx context.Context, table *tarpReceiptTable, donor ReceiptWholeStateCapture,
	successor mutationreceipt.Config, active mutationreceipt.Snapshot,
) (iter.Seq2[retiredBaselineRecord, error], error) {
	if donor.GraphSource == nil || donor.RetiredSpool != nil ||
		clearReceiptClockHighWater(donor.Policy) != clearReceiptClockHighWater(successor) ||
		donor.Policy.ClockHighWater.UnixMilli() != active.ClockHighWaterMillis ||
		donor.Receipts.Epoch != active.Epoch || donor.Receipts.PolicyFingerprint != active.PolicyFingerprint ||
		donor.Receipts.ClockHighWaterMillis != active.ClockHighWaterMillis || len(donor.Receipts.Receipts) != 0 ||
		donor.Retired.Version != 1 || donor.Retired.ClockHighWaterMillis != active.ClockHighWaterMillis || len(donor.Retired.Epochs) != 0 {
		return nil, mutationreceipt.ErrInvalidSnapshot
	}
	if err := mutationreceipt.ValidateCanonicalSnapshot(successor, donor.Receipts); err != nil {
		return nil, err
	}
	if source := donor.ActiveSource; source != nil {
		if source.Count() != 0 || !source.Matches(donor.GraphSource, donor.Receipts) {
			return nil, mutationreceipt.ErrInvalidSnapshot
		}
		for _, err := range source.Rows(ctx) {
			return nil, errors.Join(mutationreceipt.ErrInvalidSnapshot, err)
		}
	}
	if source := donor.RetiredSource; source != nil {
		highWater, _, count := source.Metadata()
		if source.active != active.Epoch || !source.MatchesGraph(donor.GraphSource) || highWater != active.ClockHighWaterMillis || count == 0 {
			return nil, mutationreceipt.ErrInvalidRetiredCatalogSnapshot
		}
		// A local epoch still has its original policy even when every
		// one of its rows expires at the handoff clock.
		for _, member := range source.metadata.Epochs {
			prior := table.active
			if member.Policy.Epoch != table.cut.epoch {
				var err error
				prior, err = table.retiredPolicy(ctx, member.Policy.Epoch)
				if errors.Is(err, tarp.ErrNotFound) {
					continue
				}
				if err != nil {
					return nil, err
				}
			}
			if member.Policy != tarpRetiredEpochPolicy(prior.Config) || member.State.PolicyFingerprint != prior.fingerprint {
				return nil, mutationreceipt.ErrInvalidRetiredCatalogSnapshot
			}
		}
		return source.records(ctx), nil
	}
	return func(func(retiredBaselineRecord, error) bool) {}, nil
}

func (t *tarpReceiptTable) stoppedReceiptRows(ctx context.Context, highWater int64) iter.Seq2[retiredBaselineRecord, error] {
	return func(yield func(retiredBaselineRecord, error) bool) {
		stopped := errors.New("stopped Receipt consumer")
		err := t.scanCertified(ctx, func(policy tarpReceiptPolicy, row mutationreceipt.Receipt) error {
			if row.DeadlineMillis > highWater &&
				!yield(retiredBaselineRecord{row, tarpRetiredEpochPolicy(policy.Config), policy.fingerprint}, nil) {
				return stopped
			}
			return nil
		})
		if err != nil && err != stopped {
			yield(retiredBaselineRecord{}, err)
		}
	}
}
