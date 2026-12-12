package dataruntime

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/tarp"
)

const tarpRetiredReceiptRelationship byte = 13

var errTarpRetiredReceiptRelationship = errors.Join(
	errors.New("tarp retired receipt relationship index differs from its ledger"),
	mutationreceipt.ErrInvalidRetiredCatalogSnapshot,
	mutationreceipt.ErrInvalidSnapshot,
)

// The key carries the group count so the ordered proof needs only keys.
// Values in both posting families identify the exact primary row.
func tarpRetiredPositionKey(gen uint64, epoch mutationreceipt.Epoch, row mutationreceipt.Receipt) []byte {
	key := append(tarpServiceKey(gen, tarpRetiredReceiptRelationship), receiptPositionPosting)
	key = append(key, epoch[:]...)
	key = append(key, row.Group[:]...)
	key = binary.BigEndian.AppendUint32(key, row.Index)
	return binary.BigEndian.AppendUint32(key, row.Count)
}

func tarpRetiredContributionKey(gen uint64, epoch mutationreceipt.Epoch, id mutationreceipt.ContribID) []byte {
	key := append(tarpServiceKey(gen, tarpRetiredReceiptRelationship), receiptContributionPosting)
	key = append(key, epoch[:]...)
	return append(key, id[:]...)
}

func putTarpRetiredReceiptRelationships(w graphstore.Writer, gen uint64, epoch mutationreceipt.Epoch, row mutationreceipt.Receipt) {
	w.Put(tarpRetiredPositionKey(gen, epoch, row), row.ID[:])
	if row.HasContrib {
		w.Put(tarpRetiredContributionKey(gen, epoch, row.ContribID), row.ID[:])
	}
}

func checkTarpRetiredReceiptRelationship(ctx context.Context, snap *tarp.Snapshot, key []byte, id mutationreceipt.ID) error {
	actual, err := readTarpReceiptValue(ctx, snap, key, len(id))
	if err != nil || !bytes.Equal(actual, id[:]) {
		return errors.Join(errTarpRetiredReceiptRelationship, err)
	}
	return nil
}

type tarpRetiredReceiptRelationshipVerifier struct {
	snap                     *tarp.Snapshot
	gen                      uint64
	positions, contributions uint64
}

func (v *tarpRetiredReceiptRelationshipVerifier) check(ctx context.Context, epoch mutationreceipt.Epoch, row mutationreceipt.Receipt) error {
	if err := checkTarpRetiredReceiptRelationship(ctx, v.snap, tarpRetiredPositionKey(v.gen, epoch, row), row.ID); err != nil {
		return err
	}
	v.positions++
	if row.HasContrib {
		if err := checkTarpRetiredReceiptRelationship(ctx, v.snap, tarpRetiredContributionKey(v.gen, epoch, row.ContribID), row.ID); err != nil {
			return err
		}
		v.contributions++
	}
	return nil
}

// Exact ownership of the forward keys and reverse cardinality prove complete
// coverage with no orphan or shared posting. The position range separately
// rejects multiple counts or repeated positions within an epoch and group.
func (v tarpRetiredReceiptRelationshipVerifier) finish(ctx context.Context) error {
	prefix := tarpServiceKey(v.gen, tarpRetiredReceiptRelationship)
	var previous [receiptPostingWidth]byte
	for key, err := range v.snap.KeysPrefix(ctx, prefix) {
		if err != nil {
			return err
		}
		posting := key[len(prefix):]
		if len(posting) == 0 {
			return errTarpRetiredReceiptRelationship
		}
		switch posting[0] {
		case receiptPositionPosting:
			if len(posting) != receiptPostingWidth || v.positions == 0 {
				return errTarpRetiredReceiptRelationship
			}
			if bytes.Equal(posting[:receiptPostingGroupEnd], previous[:receiptPostingGroupEnd]) &&
				(bytes.Equal(posting[:receiptPostingIndexEnd], previous[:receiptPostingIndexEnd]) ||
					!bytes.Equal(posting[receiptPostingIndexEnd:], previous[receiptPostingIndexEnd:])) {
				return errTarpRetiredReceiptRelationship
			}
			copy(previous[:], posting)
			v.positions--
		case receiptContributionPosting:
			if len(posting) != receiptPostingEpochEnd+len(mutationreceipt.ContribID{}) || v.contributions == 0 {
				return errTarpRetiredReceiptRelationship
			}
			v.contributions--
		default:
			return errTarpRetiredReceiptRelationship
		}
	}
	if v.positions != 0 || v.contributions != 0 {
		return errTarpRetiredReceiptRelationship
	}
	return ctx.Err()
}
