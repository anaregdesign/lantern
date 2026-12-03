package dataruntime

import (
	"context"
	"iter"

	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

// SealedRetiredReceiptSource borrows the native collector's verified receipt
// section. Only policy and count metadata live here; each pass validates the
// ordered spool and yields one row at a time. The collector owns the file.
type SealedRetiredReceiptSource struct {
	active   mutationreceipt.Epoch
	graph    ReceiptBaselineGraphSource
	metadata mutationreceipt.RetiredCatalogSnapshot
	counts   []uint64
	total    uint64
	rows     func(context.Context) iter.Seq2[*pb.SnapshotResponse, error]
}

// MatchesGraph binds the receipt window to the graph cut that sealed it.
func (s *SealedRetiredReceiptSource) MatchesGraph(graph ReceiptBaselineGraphSource) bool {
	return s.graph == graph
}

func (s *SealedRetiredReceiptSource) Metadata() (highWater int64, epochs, receipts uint64) {
	return s.metadata.ClockHighWaterMillis, uint64(len(s.metadata.Epochs)), s.total
}

func (s *SealedRetiredReceiptSource) records(ctx context.Context) iter.Seq2[retiredBaselineRecord, error] {
	return func(yield func(retiredBaselineRecord, error) bool) {
		if len(s.counts) == 0 || s.rows == nil {
			yield(retiredBaselineRecord{}, mutationreceipt.ErrInvalidRetiredCatalogSnapshot)
			return
		}
		member := 0
		remaining := s.counts[member]
		for frame, err := range s.rows(ctx) {
			if err != nil {
				yield(retiredBaselineRecord{}, err)
				return
			}
			row, err := receiptFromSnapshotRow(frame.GetReceipt())
			if err != nil {
				yield(retiredBaselineRecord{}, err)
				return
			}
			epoch := receiptSnapshotReceiptEpoch(row.ID)
			if epoch == s.active {
				continue
			}
			if remaining == 0 {
				member++
				if member == len(s.counts) {
					yield(retiredBaselineRecord{}, mutationreceipt.ErrInvalidRetiredCatalogSnapshot)
					return
				}
				remaining = s.counts[member]
			}
			metadata := s.metadata.Epochs[member]
			if epoch != metadata.Policy.Epoch {
				yield(retiredBaselineRecord{}, mutationreceipt.ErrInvalidRetiredCatalogSnapshot)
				return
			}
			if !yield(retiredBaselineRecord{row, metadata.Policy, metadata.State.PolicyFingerprint}, nil) {
				return
			}
			remaining--
		}
		if remaining != 0 || member+1 != len(s.counts) {
			yield(retiredBaselineRecord{}, mutationreceipt.ErrInvalidRetiredCatalogSnapshot)
		}
	}
}

// Epochs yields canonical archive sections. Each member's Rows borrows the
// single source cursor and must be exhausted before advancing to the next epoch.
func (s *SealedRetiredReceiptSource) Epochs(ctx context.Context) iter.Seq2[RetiredBaselineEpoch, error] {
	return func(yield func(RetiredBaselineEpoch, error) bool) {
		next, stop := iter.Pull2(s.records(ctx))
		defer stop()
		for i, member := range s.metadata.Epochs {
			remaining := s.counts[i]
			rows := func(visit func(mutationreceipt.Receipt, error) bool) {
				for remaining != 0 {
					row, err, ok := next()
					if err == nil && (!ok || row.policy != member.Policy) {
						err = mutationreceipt.ErrInvalidRetiredCatalogSnapshot
					}
					if err != nil {
						visit(mutationreceipt.Receipt{}, err)
						return
					}
					remaining--
					if !visit(row.receipt, nil) {
						return
					}
				}
			}
			if !yield(RetiredBaselineEpoch{Policy: member.Policy, Fingerprint: member.State.PolicyFingerprint, Count: s.counts[i], Rows: rows}, nil) {
				return
			}
			if remaining != 0 {
				yield(RetiredBaselineEpoch{}, mutationreceipt.ErrInvalidRetiredCatalogSnapshot)
				return
			}
		}
		// Drain terminal checksum/EOF evidence, including any active rows
		// whose epoch sorts after the last retired epoch.
		if _, err, ok := next(); ok {
			if err == nil {
				err = mutationreceipt.ErrInvalidRetiredCatalogSnapshot
			}
			yield(RetiredBaselineEpoch{}, err)
		}
	}
}
