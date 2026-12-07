package dataruntime

import (
	"context"
	"encoding/binary"
	"errors"
	"math"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
)

const (
	receiptPositionPosting     byte = 1
	receiptContributionPosting byte = 2
	receiptPostingEpochEnd          = 1 + len(mutationreceipt.Epoch{})
	receiptPostingGroupEnd          = receiptPostingEpochEnd + len(mutationreceipt.GroupID{})
	receiptPostingIndexEnd          = receiptPostingGroupEnd + 4
	receiptPostingWidth             = receiptPostingIndexEnd + 4
)

// ReceiptSnapshotKeyVerifier visits bounded relationship postings in byte order.
type ReceiptSnapshotKeyVerifier func(
	ctx context.Context, width int, maxKeys uint64,
	build func(add func([]byte) error) error, verify func(string) error,
) error

// verifyReceiptSnapshotRelationships proves uniqueness in a receipt row
// stream, including a signed Snapshot or the retired rows on Full reopen.
// Position postings sort by epoch, group and index. Contribution postings sort
// by epoch and ID. The sorter preserves duplicates across run boundaries.
func verifyReceiptSnapshotRelationships(
	ctx context.Context, dir string, maxReceipts uint64, active mutationreceipt.Epoch, verifyKeys ReceiptSnapshotKeyVerifier,
	read func(record func(mutationreceipt.SnapshotRelationship) error) error,
) error {
	if maxReceipts > math.MaxUint64/2 {
		return mutationreceipt.ErrInvalidSnapshot
	}
	if verifyKeys == nil {
		verifyKeys = func(ctx context.Context, width int, maxKeys uint64, build func(func([]byte) error) error, verify func(string) error) error {
			return graphstore.VerifyOrderedScratchKeys(ctx, dir, width, maxKeys, build, verify)
		}
	}
	var previous string
	return verifyKeys(ctx, receiptPostingWidth, 2*maxReceipts,
		func(add func([]byte) error) error {
			return read(func(row mutationreceipt.SnapshotRelationship) error {
				var posting [receiptPostingWidth]byte
				posting[0] = receiptPositionPosting
				copy(posting[1:receiptPostingEpochEnd], row.Epoch[:])
				copy(posting[receiptPostingEpochEnd:receiptPostingGroupEnd], row.Group[:])
				binary.BigEndian.PutUint32(posting[receiptPostingGroupEnd:receiptPostingIndexEnd], row.Index)
				binary.BigEndian.PutUint32(posting[receiptPostingIndexEnd:], row.Count)
				if err := add(posting[:]); err != nil {
					return err
				}
				if row.HasContrib {
					posting[0] = receiptContributionPosting
					copy(posting[receiptPostingEpochEnd:], row.ContribID[:])
					return add(posting[:])
				}
				return nil
			})
		}, func(current string) error {
			var conflict bool
			switch current[0] {
			case receiptPositionPosting:
				conflict = previous != "" && current[:receiptPostingGroupEnd] == previous[:receiptPostingGroupEnd] &&
					(current[:receiptPostingIndexEnd] == previous[:receiptPostingIndexEnd] ||
						current[receiptPostingIndexEnd:] != previous[receiptPostingIndexEnd:])
			case receiptContributionPosting:
				conflict = current == previous
			default:
				return mutationreceipt.ErrInvalidSnapshot
			}
			if conflict {
				if current[1:receiptPostingEpochEnd] == string(active[:]) {
					return mutationreceipt.ErrInvalidSnapshot
				}
				return errors.Join(mutationreceipt.ErrInvalidRetiredCatalogSnapshot, mutationreceipt.ErrInvalidSnapshot)
			}
			previous = current
			return nil
		})
}
