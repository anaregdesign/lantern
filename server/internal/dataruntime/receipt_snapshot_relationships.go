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

// verifyReceiptSnapshotRelationships verifies the entire signed receipt
// section before handing anything to installation. Position postings sort by
// epoch, group and index, and contribution postings by epoch and ID. The
// sorter keeps duplicates so the scan can reject conflicts over run boundaries.
func verifyReceiptSnapshotRelationships(
	ctx context.Context, dir string, receiptFrames uint64, active mutationreceipt.Epoch,
	read func(record func(mutationreceipt.SnapshotRelationship) error) error,
) error {
	if receiptFrames > math.MaxUint64/2 {
		return mutationreceipt.ErrInvalidSnapshot
	}
	var previous string
	return graphstore.VerifyOrderedScratchKeys(ctx, dir, receiptPostingWidth, 2*receiptFrames,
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
