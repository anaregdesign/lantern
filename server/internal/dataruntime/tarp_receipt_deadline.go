package dataruntime

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"iter"
	"slices"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/receiptdeadline"
	"github.com/anaregdesign/tarp"
)

const tarpReceiptDeadline byte = 12

var tarpActiveReceiptFamilies = [...]byte{
	tarpReceiptRow, tarpReceiptGroup, tarpReceiptGroupPosition, tarpReceiptContribution, tarpReceiptDeadline,
}

func (c tarpReceiptCut) deadlineWitness() receiptdeadline.Witness {
	return receiptdeadline.Witness{
		Usage: receiptdeadline.Usage{Count: c.count, Bytes: c.bytes, Digest: c.digest},
		Hash:  c.deadlineRoot,
	}
}

func (c *tarpReceiptCut) setDeadlineRoot(root receiptdeadline.Witness) error {
	if root.Usage != c.deadlineWitness().Usage {
		return receiptdeadline.ErrProof
	}
	c.deadlineRoot = root.Hash
	return nil
}

func receiptDeadlineEntry(row mutationreceipt.Receipt, digest [sha256.Size]byte) receiptdeadline.Entry {
	return receiptdeadline.Entry{Deadline: uint64(row.DeadlineMillis), Bytes: row.LogicalBytes(), Digest: digest}
}

func readTarpReceiptDeadlineNode(ctx context.Context, gen uint64, snap *tarp.Snapshot) receiptdeadline.Load {
	return func(prefix receiptdeadline.Prefix) ([]byte, bool, error) {
		raw, err := snap.GetContext(ctx, prefix.AppendKey(tarpServiceKey(gen, tarpReceiptDeadline)))
		if errors.Is(err, tarp.ErrNotFound) {
			return nil, false, nil
		}
		return raw, err == nil, err
	}
}

func readTarpReceiptLiveUsage(ctx context.Context, gen uint64, snap *tarp.Snapshot, cut tarpReceiptCut) (receiptdeadline.Live, error) {
	return receiptdeadline.After(cut.deadlineWitness(), uint64(cut.highWater), readTarpReceiptDeadlineNode(ctx, gen, snap))
}

func writeTarpReceiptDeadlineNode(gen uint64, writer graphstore.Writer, ctx context.Context) receiptdeadline.Emit {
	return func(prefix receiptdeadline.Prefix, raw []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		key := prefix.AppendKey(tarpServiceKey(gen, tarpReceiptDeadline))
		if len(raw) == 0 {
			writer.Delete(key)
		} else {
			writer.Put(key, raw)
		}
		return nil
	}
}

func stageTarpReceiptDeadlineEffects(ctx context.Context, gen uint64, snap *tarp.Snapshot, writer graphstore.Writer,
	prior receiptdeadline.Witness, cut *tarpReceiptCut, effects []receiptdeadline.Effect,
) error {
	slices.SortFunc(effects, func(a, b receiptdeadline.Effect) int {
		return cmp.Compare(a.Deadline, b.Deadline)
	})
	root, err := receiptdeadline.ChangeOrdered(prior, func(yield func(receiptdeadline.Effect, error) bool) {
		for _, effect := range effects {
			if !yield(effect, nil) {
				return
			}
		}
	}, readTarpReceiptDeadlineNode(ctx, gen, snap), writeTarpReceiptDeadlineNode(gen, writer, ctx))
	if err != nil {
		return err
	}
	return cut.setDeadlineRoot(root)
}

func tarpActiveDeadlineRows(ctx context.Context, gen uint64, snap *tarp.Snapshot, policy mutationreceipt.Config,
	cut tarpReceiptCut, check func(mutationreceipt.Receipt) error,
) iter.Seq2[receiptdeadline.Entry, error] {
	return func(yield func(receiptdeadline.Entry, error) bool) {
		lo, hi := tarp.PrefixRange(tarpServiceKey(gen, tarpReceiptRow))
		remaining, bytesLeft := cut.count, cut.bytes
		for item, err := range snap.ScanRange(ctx, lo, hi) {
			if err != nil {
				yield(receiptdeadline.Entry{}, err)
				return
			}
			if remaining == 0 {
				yield(receiptdeadline.Entry{}, errTarpReceiptIndex)
				return
			}
			row, err := decodeTarpReceipt(item.Value, item.Key[len(lo):])
			if err == nil {
				err = mutationreceipt.ValidateStoredActiveReceiptRow(policy, cut.highWater, row)
			}
			if err == nil && check != nil {
				err = check(row)
			}
			if err != nil {
				yield(receiptdeadline.Entry{}, err)
				return
			}
			entry := receiptDeadlineEntry(row, sha256.Sum256(item.Value))
			if entry.Bytes > bytesLeft {
				yield(receiptdeadline.Entry{}, errTarpReceiptIndex)
				return
			}
			remaining--
			bytesLeft -= entry.Bytes
			if !yield(entry, nil) {
				return
			}
		}
		if remaining != 0 || bytesLeft != 0 {
			yield(receiptdeadline.Entry{}, errTarpReceiptIndex)
		}
	}
}

// Rebuild the expected node stream from primary order, check each exact value,
// and count the whole family to rule out extra nodes.
func verifyTarpReceiptDeadlines(ctx context.Context, gen uint64, snap *tarp.Snapshot,
	policy mutationreceipt.Config, cut tarpReceiptCut, check func(mutationreceipt.Receipt) error,
) error {
	load := readTarpReceiptDeadlineNode(ctx, gen, snap)
	var expectedNodes uint64
	root, err := receiptdeadline.Build(tarpActiveDeadlineRows(ctx, gen, snap, policy, cut, check),
		func(key receiptdeadline.Prefix, expected []byte) error {
			actual, found, err := load(key)
			if err != nil {
				return err
			}
			if !found || !bytes.Equal(actual, expected) {
				return receiptdeadline.ErrProof
			}
			expectedNodes++
			return nil
		})
	if err != nil {
		return err
	}
	if root != cut.deadlineWitness() {
		return receiptdeadline.ErrProof
	}
	for _, err := range snap.KeysPrefix(ctx, tarpServiceKey(gen, tarpReceiptDeadline)) {
		if err != nil {
			return err
		}
		if expectedNodes == 0 {
			return receiptdeadline.ErrProof
		}
		expectedNodes--
	}
	if expectedNodes != 0 {
		return receiptdeadline.ErrProof
	}
	return ctx.Err()
}

func stageTarpActiveReceipts(ctx context.Context, target *graphstore.Generation,
	policy mutationreceipt.Config, cut *tarpReceiptCut, rows iter.Seq2[mutationreceipt.Receipt, error],
) (graphstore.GenerationServiceSeal, error) {
	var empty graphstore.GenerationServiceSeal
	primary := target.NewBatch(ctx, 128, 1<<20)
	projection := target.NewBatch(ctx, 128, 1<<20)
	gen := target.ID()
	emit := writeTarpReceiptDeadlineNode(gen, projection, ctx)
	root, err := receiptdeadline.Build(func(yield func(receiptdeadline.Entry, error) bool) {
		for row, err := range rows {
			if err == nil {
				err = mutationreceipt.ValidateActiveSnapshotRow(policy, cut.highWater, row)
			}
			if err != nil {
				yield(receiptdeadline.Entry{}, err)
				return
			}
			raw, err := encodeTarpReceipt(row)
			if err != nil {
				yield(receiptdeadline.Entry{}, err)
				return
			}
			digest := sha256.Sum256(raw)
			if err := cut.addActiveReceipt(policy, row, digest); err != nil {
				yield(receiptdeadline.Entry{}, err)
				return
			}
			putTarpReceiptBindings(primary, gen, row)
			primary.Put(append(tarpServiceKey(gen, tarpReceiptRow), row.ID[:]...), raw)
			if !yield(receiptDeadlineEntry(row, digest), primary.Err()) {
				return
			}
		}
	}, func(prefix receiptdeadline.Prefix, raw []byte) error {
		if err := emit(prefix, raw); err != nil {
			return err
		}
		return projection.Err()
	})
	if err != nil {
		return empty, err
	}
	if err := cut.setDeadlineRoot(root); err != nil {
		return empty, err
	}
	if err := primary.Flush(); err != nil {
		return empty, err
	}
	if err := projection.Flush(); err != nil {
		return empty, err
	}
	if err := stageTarpReceiptGroups(ctx, target, cut.highWater, cut.count); err != nil {
		return empty, err
	}
	return target.SealServiceRows(ctx, func(active *graphstore.ReadView, staged graphstore.GenerationRows) error {
		indexes := tarpReceiptIndexVerifier{
			tarpReceiptAdmission: tarpReceiptAdmission{gen: staged.ID(), snap: active.Snapshot, policy: policy, highWater: cut.highWater},
			positionLimit:        cut.count,
		}
		if err := verifyTarpReceiptDeadlines(ctx, staged.ID(), active.Snapshot, policy, *cut, indexes.check); err != nil {
			return err
		}
		return indexes.finish(ctx)
	}, tarpActiveReceiptFamilies[:]...)
}
