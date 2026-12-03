package dataruntime

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"iter"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/tarp"
)

const (
	tarpReceiptGroup byte = 9 + iota
	tarpReceiptGroupPosition
	tarpReceiptContribution
)

var errTarpReceiptIndex = errors.New("tarp active receipt admission index differs from its ledger")

type tarpReceiptGroupState struct{ count, live uint32 }

func (g tarpReceiptGroupState) encode() []byte {
	return binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, g.count), g.live)
}

func receiptGroupKey(gen uint64, group mutationreceipt.GroupID) []byte {
	return append(tarpServiceKey(gen, tarpReceiptGroup), group[:]...)
}
func receiptGroupPositionKey(gen uint64, group mutationreceipt.GroupID, position uint32) []byte {
	return binary.BigEndian.AppendUint32(append(tarpServiceKey(gen, tarpReceiptGroupPosition), group[:]...), position)
}
func receiptContributionKey(gen uint64, contrib mutationreceipt.ContribID) []byte {
	return append(tarpServiceKey(gen, tarpReceiptContribution), contrib[:]...)
}

// stageTarpReceiptGroups folds the hidden generation's certified position
// postings in key order. The active receipt witness charges each original;
// the posting count must agree before these summaries are eligible to publish.
func stageTarpReceiptGroups(ctx context.Context, target *graphstore.Generation, count uint64) error {
	if count == 0 {
		return ctx.Err()
	}
	batch := target.NewBatch(ctx, 128, 1<<20)
	gen := batch.ID()
	lower, upper := tarp.PrefixRange(tarpServiceKey(gen, tarpReceiptGroupPosition))
	return target.Database().WithReadView(func(view *graphstore.ReadView) error {
		var last mutationreceipt.GroupID
		var group tarpReceiptGroupState
		for entry, err := range view.Snapshot.ScanRange(ctx, lower, upper) {
			if err != nil {
				return err
			}
			key := entry.Key[len(lower):]
			if len(key) != len(last)+4 || len(entry.Value) != len(mutationreceipt.ID{}) || count == 0 {
				return errTarpReceiptIndex
			}
			var id mutationreceipt.GroupID
			copy(id[:], key)
			position := binary.BigEndian.Uint32(key[len(id):])
			if group.live == 0 || id != last {
				if group.live != 0 {
					batch.Put(receiptGroupKey(gen, last), group.encode())
					if err := batch.Err(); err != nil {
						return err
					}
				}
				raw, err := view.Snapshot.Get(append(tarpServiceKey(gen, tarpReceiptRow), entry.Value...))
				if err != nil {
					return err
				}
				row, err := decodeTarpReceipt(raw, entry.Value)
				if err != nil || row.Group != id || row.Index != position {
					return errors.Join(errTarpReceiptIndex, err)
				}
				last, group = id, tarpReceiptGroupState{count: row.Count}
			}
			if position >= group.count || group.live >= group.count {
				return errTarpReceiptIndex
			}
			group.live++
			count--
		}
		if count != 0 {
			return errTarpReceiptIndex
		}
		batch.Put(receiptGroupKey(gen, last), group.encode())
		return batch.Flush()
	})
}

type tarpReceiptAdmission struct {
	gen  uint64
	snap *tarp.Snapshot
}

func (r tarpReceiptAdmission) readGroup(group mutationreceipt.GroupID) (tarpReceiptGroupState, bool, error) {
	raw, err := r.snap.Get(receiptGroupKey(r.gen, group))
	if errors.Is(err, tarp.ErrNotFound) {
		return tarpReceiptGroupState{}, false, nil
	}
	if err != nil {
		return tarpReceiptGroupState{}, false, err
	}
	state, err := decodeTarpReceiptGroup(raw)
	return state, err == nil, err
}

func decodeTarpReceiptGroup(raw []byte) (tarpReceiptGroupState, error) {
	if len(raw) != 8 {
		return tarpReceiptGroupState{}, errTarpReceiptIndex
	}
	state := tarpReceiptGroupState{count: binary.BigEndian.Uint32(raw), live: binary.BigEndian.Uint32(raw[4:])}
	if state.live == 0 || state.live > state.count {
		return tarpReceiptGroupState{}, errTarpReceiptIndex
	}
	return state, nil
}

func (r tarpReceiptAdmission) Group(group mutationreceipt.GroupID) (uint32, bool, error) {
	state, found, err := r.readGroup(group)
	return state.count, found, err
}

func (r tarpReceiptAdmission) GroupPosition(group mutationreceipt.GroupID, position uint32) (mutationreceipt.ID, bool, error) {
	return r.binding(receiptGroupPositionKey(r.gen, group, position))
}

func (r tarpReceiptAdmission) Contribution(contrib mutationreceipt.ContribID) (mutationreceipt.ID, bool, error) {
	return r.binding(receiptContributionKey(r.gen, contrib))
}

func (r tarpReceiptAdmission) binding(key []byte) (mutationreceipt.ID, bool, error) {
	raw, err := r.snap.Get(key)
	if errors.Is(err, tarp.ErrNotFound) {
		return mutationreceipt.ID{}, false, nil
	}
	if err != nil {
		return mutationreceipt.ID{}, false, err
	}
	id, err := mutationreceipt.DecodeID(raw)
	if err != nil {
		return mutationreceipt.ID{}, false, errTarpReceiptIndex
	}
	return id, true, nil
}

func (r tarpReceiptAdmission) Receipt(id mutationreceipt.ID) (mutationreceipt.Receipt, bool, error) {
	raw, err := r.snap.Get(append(tarpServiceKey(r.gen, tarpReceiptRow), id[:]...))
	if errors.Is(err, tarp.ErrNotFound) {
		return mutationreceipt.Receipt{}, false, nil
	}
	if err != nil {
		return mutationreceipt.Receipt{}, false, err
	}
	row, err := decodeTarpReceipt(raw, id[:])
	if err != nil {
		return mutationreceipt.Receipt{}, false, errTarpReceiptIndex
	}
	if err = r.checkRowBindings(row); err != nil {
		return mutationreceipt.Receipt{}, false, err
	}
	return row, true, nil
}

func (r tarpReceiptAdmission) checkRowBindings(row mutationreceipt.Receipt) error {
	count, present, err := r.Group(row.Group)
	if err != nil {
		return err
	}
	if !present || count != row.Count || row.Index >= count {
		return errTarpReceiptIndex
	}
	bound, present, err := r.GroupPosition(row.Group, row.Index)
	if err != nil {
		return err
	}
	if !present || bound != row.ID {
		return errTarpReceiptIndex
	}
	if row.HasContrib {
		bound, present, err = r.Contribution(row.ContribID)
		if err != nil {
			return err
		}
		if !present || bound != row.ID {
			return errTarpReceiptIndex
		}
	}
	return nil
}

func (r *tarpRelay) withReceiptCut(
	runtime *receiptServingRuntime,
	highWater int64,
	use func(*graphstore.ReadView, tarpReceiptCut) error,
) error {
	return r.db.WithReadView(func(view *graphstore.ReadView) error {
		cut, err := readTarpReceiptCut(view.Snapshot, view.Generation)
		if err != nil {
			return err
		}
		if !cut.matchesPublished(runtime) || cut.highWater != highWater {
			return errTarpReceiptIndex
		}
		return use(view, cut)
	})
}

func (r *tarpRelay) withReceiptAdmissionCut(
	runtime *receiptServingRuntime,
	highWater int64,
	use func(mutationreceipt.AdmissionCut) error,
) error {
	return r.withReceiptCut(runtime, highWater, func(view *graphstore.ReadView, cut tarpReceiptCut) error {
		return use(mutationreceipt.AdmissionCut{
			Reader:  tarpReceiptAdmission{view.Generation, view.Snapshot},
			Entries: cut.count, Bytes: cut.bytes,
		})
	})
}

func (r *tarpRelay) receiptUsage(runtime *receiptServingRuntime, stats *mutationreceipt.Stats) error {
	return r.withReceiptCut(runtime, stats.HighWaterMillis, func(view *graphstore.ReadView, cut tarpReceiptCut) error {
		return receiptUsageOnView(context.Background(), view, cut, runtime.policy, stats)
	})
}

func receiptUsageOnView(ctx context.Context, view *graphstore.ReadView, cut tarpReceiptCut, policy mutationreceipt.Config, stats *mutationreceipt.Stats) error {
	live, err := readTarpReceiptLiveUsage(ctx, view.Generation, view.Snapshot, cut)
	if err != nil {
		return err
	}
	if live.Usage != cut.deadlineWitness().Usage {
		return errTarpReceiptIndex
	}
	if cut.count == 0 {
		if cut.bytes != 0 {
			return errTarpReceiptIndex
		}
		return nil
	}
	if cut.count > uint64(policy.MaxEntries) || cut.bytes > policy.MaxBytes {
		return errTarpReceiptIndex
	}
	// Active operation IDs sort by issue time within their fixed epoch
	// and retention policy, so the first row has the oldest deadline.
	lo, hi := tarp.PrefixRange(tarpServiceKey(view.Generation, tarpReceiptRow))
	for item, err := range view.Snapshot.ScanRange(ctx, lo, hi) {
		if err != nil {
			return err
		}
		row, err := decodeTarpReceipt(item.Value, item.Key[len(lo):])
		if err != nil {
			return err
		}
		if row.DeadlineMillis <= cut.highWater || uint64(row.DeadlineMillis) != live.Oldest {
			return errTarpReceiptIndex
		}
		stats.Entries, stats.Bytes, stats.OldestDeadlineMillis = int(live.Count), live.Bytes, row.DeadlineMillis
		return nil
	}
	return errTarpReceiptIndex
}

func (r *tarpRelay) classifyLocalReceipt(
	runtime *receiptServingRuntime,
	tx *mutationreceipt.Tx,
	intents []mutationreceipt.Intent,
) (class mutationreceipt.Classification, prior []mutationreceipt.Receipt, err error) {
	highWater, err := tx.ClockHighWaterMillis()
	if err != nil {
		return 0, nil, err
	}
	err = r.withReceiptAdmissionCut(runtime, highWater, func(cut mutationreceipt.AdmissionCut) error {
		var err error
		class, prior, err = tx.ClassifyFrom(intents, cut)
		return err
	})
	return class, prior, err
}

// Receipt records and their bindings share the graph/relay batch. Groups can
// span rows in the batch, so use the most recent staged header for that group.
type tarpReceiptIndexChanges struct {
	tarpReceiptAdmission
	writer graphstore.Writer
	groups map[mutationreceipt.GroupID]tarpReceiptGroupState
}

func (c *tarpReceiptIndexChanges) group(row mutationreceipt.Receipt) (tarpReceiptGroupState, error) {
	if group, staged := c.groups[row.Group]; staged {
		return group, nil
	}
	group, _, err := c.readGroup(row.Group)
	return group, err
}

func (c *tarpReceiptIndexChanges) setGroup(id mutationreceipt.GroupID, group tarpReceiptGroupState) {
	if c.groups == nil {
		c.groups = make(map[mutationreceipt.GroupID]tarpReceiptGroupState)
	}
	c.groups[id] = group
}

func (c *tarpReceiptIndexChanges) flushGroups() {
	for id, group := range c.groups {
		key := receiptGroupKey(c.gen, id)
		if group.live == 0 {
			c.writer.Delete(key)
		} else {
			c.writer.Put(key, group.encode())
		}
	}
}

func putTarpReceiptBindings(writer graphstore.Writer, gen uint64, row mutationreceipt.Receipt) {
	writer.Put(receiptGroupPositionKey(gen, row.Group, row.Index), row.ID.Bytes())
	if row.HasContrib {
		writer.Put(receiptContributionKey(gen, row.ContribID), row.ID.Bytes())
	}
}

func (c *tarpReceiptIndexChanges) add(row mutationreceipt.Receipt) error {
	if _, present, err := c.GroupPosition(row.Group, row.Index); err != nil {
		return err
	} else if present {
		return errTarpReceiptIndex
	}
	if row.HasContrib {
		if _, present, err := c.Contribution(row.ContribID); err != nil {
			return err
		} else if present {
			return errTarpReceiptIndex
		}
	}
	group, err := c.group(row)
	if err != nil {
		return err
	}
	if group.live == 0 {
		group.count = row.Count
	}
	if group.count != row.Count || group.live >= group.count || row.Index >= group.count {
		return errTarpReceiptIndex
	}
	group.live++
	c.setGroup(row.Group, group)
	putTarpReceiptBindings(c.writer, c.gen, row)
	return nil
}

func (c *tarpReceiptIndexChanges) remove(row mutationreceipt.Receipt) error {
	if err := c.checkRowBindings(row); err != nil {
		return err
	}
	group, err := c.group(row)
	if err != nil {
		return err
	}
	if group.live == 0 {
		return errTarpReceiptIndex
	}
	group.live--
	c.setGroup(row.Group, group)
	c.writer.Delete(receiptGroupPositionKey(c.gen, row.Group, row.Index))
	if row.HasContrib {
		c.writer.Delete(receiptContributionKey(c.gen, row.ContribID))
	}
	return nil
}

// Reopen checks index values from every physical active row, including an
// expired suffix left by an abrupt stop between bounded expiry batches.
type tarpReceiptIndexVerifier struct {
	tarpReceiptAdmission
	positionLimit      uint64
	positions, contrib uint64
}

func (v *tarpReceiptIndexVerifier) check(row mutationreceipt.Receipt) error {
	if v.positions >= v.positionLimit {
		return errTarpReceiptIndex
	}
	if err := v.checkRowBindings(row); err != nil {
		return err
	}
	v.positions++
	if row.HasContrib {
		v.contrib++
	}
	return nil
}

func (v *tarpReceiptIndexVerifier) finish(ctx context.Context) error {
	if v.positions != v.positionLimit {
		return errTarpReceiptIndex
	}
	if err := v.verifyGroupPositions(ctx); err != nil {
		return err
	}
	contributions := v.contrib
	for _, err := range v.snap.KeysPrefix(ctx, tarpServiceKey(v.gen, tarpReceiptContribution)) {
		if err != nil {
			return err
		}
		if contributions == 0 {
			return errTarpReceiptIndex
		}
		contributions--
	}
	if contributions != 0 {
		return errTarpReceiptIndex
	}
	return ctx.Err()
}

// Each physical receipt already proved its unique position and group shape.
// Join the ordered index families to count positions with one group in memory.
// The exact total additionally rules out postings without an original receipt.
func (v *tarpReceiptIndexVerifier) verifyGroupPositions(ctx context.Context) error {
	groupPrefix, groupEnd := tarp.PrefixRange(tarpServiceKey(v.gen, tarpReceiptGroup))
	nextGroup, stopGroups := iter.Pull2(v.snap.ScanRange(ctx, groupPrefix, groupEnd))
	defer stopGroups()
	positionPrefix := tarpServiceKey(v.gen, tarpReceiptGroupPosition)
	var last mutationreceipt.GroupID
	var state tarpReceiptGroupState
	var started bool
	remaining := v.positions
	for key, err := range v.snap.KeysPrefix(ctx, positionPrefix) {
		if err != nil {
			return err
		}
		posting := key[len(positionPrefix):]
		if len(posting) != len(last)+4 || remaining == 0 {
			return errTarpReceiptIndex
		}
		if !started || !bytes.Equal(posting[:len(last)], last[:]) {
			if state.live != 0 {
				return errTarpReceiptIndex
			}
			head, err, ok := nextGroup()
			if err != nil {
				return err
			}
			copy(last[:], posting)
			if !ok || !bytes.Equal(head.Key[len(groupPrefix):], last[:]) {
				return errTarpReceiptIndex
			}
			state, err = decodeTarpReceiptGroup(head.Value)
			if err != nil {
				return err
			}
			started = true
		}
		if state.live == 0 || binary.BigEndian.Uint32(posting[len(last):]) >= state.count {
			return errTarpReceiptIndex
		}
		state.live--
		remaining--
	}
	if state.live != 0 || remaining != 0 {
		return errTarpReceiptIndex
	}
	if _, err, ok := nextGroup(); err != nil {
		return err
	} else if ok {
		return errTarpReceiptIndex
	}
	return ctx.Err()
}
