package dataruntime

import (
	"context"
	"iter"

	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

// SealedActiveReceiptSource replays active originals from the same verified
// native receipt section that owns the retired cursor. An attempt can advance
// its view clock after proving which originals remain live.
type SealedActiveReceiptSource struct {
	graph    ReceiptBaselineGraphSource
	state    mutationreceipt.Snapshot
	rawCount uint64
	count    uint64
	rows     func(context.Context) iter.Seq2[*pb.SnapshotResponse, error]
}

func (s *SealedActiveReceiptSource) Count() uint64 { return s.count }

func (s *SealedActiveReceiptSource) Matches(graph ReceiptBaselineGraphSource, state mutationreceipt.Snapshot) bool {
	return s.graph == graph && len(state.Receipts) == 0 && s.state.Version == state.Version &&
		s.state.Epoch == state.Epoch && s.state.PolicyFingerprint == state.PolicyFingerprint &&
		s.state.ClockHighWaterMillis == state.ClockHighWaterMillis
}

func (s *SealedActiveReceiptSource) atClock(state mutationreceipt.Snapshot, count uint64) *SealedActiveReceiptSource {
	view := *s
	view.state, view.count = state, count
	return &view
}

func (s *SealedActiveReceiptSource) Rows(ctx context.Context) iter.Seq2[mutationreceipt.Receipt, error] {
	return func(yield func(mutationreceipt.Receipt, error) bool) {
		count := uint64(0)
		for row, err := range s.rowsAt(ctx, s.state.ClockHighWaterMillis) {
			if err == nil {
				count++
				if count > s.count {
					err = mutationreceipt.ErrInvalidSnapshot
				}
			}
			if !yield(row, err) || err != nil {
				return
			}
		}
		if count != s.count {
			yield(mutationreceipt.Receipt{}, mutationreceipt.ErrInvalidSnapshot)
		}
	}
}

func (s *SealedActiveReceiptSource) rowsAt(ctx context.Context, highWater int64) iter.Seq2[mutationreceipt.Receipt, error] {
	return func(yield func(mutationreceipt.Receipt, error) bool) {
		if s.rows == nil {
			yield(mutationreceipt.Receipt{}, mutationreceipt.ErrInvalidSnapshot)
			return
		}
		var seen uint64
		for frame, err := range s.rows(ctx) {
			if err != nil {
				yield(mutationreceipt.Receipt{}, err)
				return
			}
			wire := frame.GetReceipt()
			id, err := mutationreceipt.DecodeID(wire.GetOperationId())
			if err != nil {
				yield(mutationreceipt.Receipt{}, err)
				return
			}
			if receiptSnapshotReceiptEpoch(id) != s.state.Epoch {
				continue
			}
			seen++
			if seen > s.rawCount {
				yield(mutationreceipt.Receipt{}, mutationreceipt.ErrInvalidSnapshot)
				return
			}
			row, err := receiptFromSnapshotRow(wire)
			if err != nil {
				yield(mutationreceipt.Receipt{}, err)
				return
			}
			if row.DeadlineMillis > highWater && !yield(row, nil) {
				return
			}
		}
		if seen != s.rawCount {
			yield(mutationreceipt.Receipt{}, mutationreceipt.ErrInvalidSnapshot)
		}
	}
}

func receiptBaselineActiveRows(ctx context.Context, state mutationreceipt.Snapshot, source *SealedActiveReceiptSource) iter.Seq2[mutationreceipt.Receipt, error] {
	if source != nil {
		return source.Rows(ctx)
	}
	return func(yield func(mutationreceipt.Receipt, error) bool) {
		for _, row := range state.Receipts {
			if err := ctx.Err(); err != nil {
				yield(mutationreceipt.Receipt{}, err)
				return
			}
			if !yield(row, nil) {
				return
			}
		}
	}
}
