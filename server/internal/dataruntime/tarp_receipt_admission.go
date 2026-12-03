package dataruntime

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"iter"
	"maps"
	"math"
	"slices"
	"time"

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

// bornAfter is the durable clock at the most recent group admission. Only
// receipts with later deadlines belong to that use of the group identifier.
type tarpReceiptGroupState struct {
	count, members uint32
	bornAfter      int64
	latest         mutationreceipt.ID
}

func (g tarpReceiptGroupState) encode() []byte {
	out := binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, g.count), g.members)
	out = binary.BigEndian.AppendUint64(out, uint64(g.bornAfter))
	return append(out, g.latest[:]...)
}

func decodeTarpReceiptGroup(raw []byte) (tarpReceiptGroupState, error) {
	if len(raw) != 16+len(mutationreceipt.ID{}) {
		return tarpReceiptGroupState{}, errTarpReceiptIndex
	}
	latest, err := mutationreceipt.DecodeID(raw[16:])
	state := tarpReceiptGroupState{
		count: binary.BigEndian.Uint32(raw), members: binary.BigEndian.Uint32(raw[4:]),
		bornAfter: int64(binary.BigEndian.Uint64(raw[8:])), latest: latest,
	}
	if err != nil || state.members == 0 || state.members > state.count || state.bornAfter < 0 {
		return tarpReceiptGroupState{}, errTarpReceiptIndex
	}
	return state, nil
}

func receiptGroupKey(gen uint64, group mutationreceipt.GroupID) []byte {
	return append(tarpServiceKey(gen, tarpReceiptGroup), group[:]...)
}

func receiptGroupPositionPrefix(gen uint64, group mutationreceipt.GroupID, position uint32) []byte {
	return binary.BigEndian.AppendUint32(append(tarpServiceKey(gen, tarpReceiptGroupPosition), group[:]...), position)
}

func receiptGroupPositionKey(gen uint64, group mutationreceipt.GroupID, position uint32, id mutationreceipt.ID) []byte {
	return append(receiptGroupPositionPrefix(gen, group, position), id[:]...)
}

func receiptContributionPrefix(gen uint64, contrib mutationreceipt.ContribID) []byte {
	return append(tarpServiceKey(gen, tarpReceiptContribution), contrib[:]...)
}

func receiptContributionKey(gen uint64, contrib mutationreceipt.ContribID, id mutationreceipt.ID) []byte {
	return append(receiptContributionPrefix(gen, contrib), id[:]...)
}

type receiptGroupPosting struct {
	group    mutationreceipt.GroupID
	position uint32
	id       mutationreceipt.ID
}

func decodeReceiptGroupPosting(key []byte) (receiptGroupPosting, error) {
	var posting receiptGroupPosting
	groupEnd := len(posting.group)
	positionEnd := groupEnd + 4
	if len(key) != positionEnd+len(posting.id) {
		return receiptGroupPosting{}, errTarpReceiptIndex
	}
	copy(posting.group[:], key[:groupEnd])
	posting.position = binary.BigEndian.Uint32(key[groupEnd:positionEnd])
	var err error
	posting.id, err = mutationreceipt.DecodeID(key[positionEnd:])
	if err != nil {
		return receiptGroupPosting{}, errTarpReceiptIndex
	}
	return posting, nil
}

// stageTarpReceiptGroups folds one group at a time. A hidden baseline contains
// only rows live at its cutoff, so it starts with one use of each group.
func stageTarpReceiptGroups(ctx context.Context, target *graphstore.Generation, highWater int64, count uint64) error {
	if count == 0 {
		return ctx.Err()
	}
	batch := target.NewBatch(ctx, 128, 1<<20)
	gen := batch.ID()
	prefix := tarpServiceKey(gen, tarpReceiptGroupPosition)
	return target.Database().WithReadView(func(view *graphstore.ReadView) error {
		var last receiptGroupPosting
		var group tarpReceiptGroupState
		for key, err := range view.Snapshot.KeysPrefix(ctx, prefix) {
			if err != nil {
				return err
			}
			posting, err := decodeReceiptGroupPosting(key[len(prefix):])
			if err != nil || count == 0 {
				return errTarpReceiptIndex
			}
			if group.members == 0 || posting.group != last.group {
				if group.members != 0 {
					batch.Put(receiptGroupKey(gen, last.group), group.encode())
					if err := batch.Err(); err != nil {
						return err
					}
				}
				reader := tarpReceiptAdmission{gen: gen, snap: view.Snapshot}
				row, found, err := reader.readReceipt(posting.id)
				if err != nil || !found || row.Group != posting.group || row.Index != posting.position {
					return errors.Join(errTarpReceiptIndex, err)
				}
				group = tarpReceiptGroupState{count: row.Count, bornAfter: highWater}
			} else if posting.position == last.position {
				return errTarpReceiptIndex
			}
			if posting.position >= group.count || group.members >= group.count {
				return errTarpReceiptIndex
			}
			if bytes.Compare(group.latest[:], posting.id[:]) < 0 {
				group.latest = posting.id
			}
			group.members++
			last = posting
			count--
		}
		if count != 0 {
			return errTarpReceiptIndex
		}
		batch.Put(receiptGroupKey(gen, last.group), group.encode())
		return batch.Flush()
	})
}

type tarpReceiptAdmission struct {
	gen       uint64
	snap      *tarp.Snapshot
	policy    mutationreceipt.Config
	highWater int64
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

func (r tarpReceiptAdmission) readReceipt(id mutationreceipt.ID) (mutationreceipt.Receipt, bool, error) {
	raw, err := r.snap.Get(append(tarpServiceKey(r.gen, tarpReceiptRow), id[:]...))
	if errors.Is(err, tarp.ErrNotFound) {
		return mutationreceipt.Receipt{}, false, nil
	}
	if err != nil {
		return mutationreceipt.Receipt{}, false, err
	}
	row, err := decodeTarpReceipt(raw, id[:])
	if err != nil {
		return mutationreceipt.Receipt{}, false, errors.Join(errTarpReceiptIndex, err)
	}
	return row, true, nil
}

func (r tarpReceiptAdmission) deadline(id mutationreceipt.ID) (int64, error) {
	epoch, issued, err := id.EpochAndIssuedMillis()
	retention := r.policy.Retention.Milliseconds()
	if err != nil || epoch != r.policy.Epoch || retention <= 0 || issued > math.MaxInt64-retention {
		return 0, errTarpReceiptIndex
	}
	return issued + retention, nil
}

func (r tarpReceiptAdmission) Group(group mutationreceipt.GroupID) (uint32, bool, error) {
	state, found, err := r.readGroup(group)
	if err != nil || !found {
		return 0, false, err
	}
	row, found, err := r.readReceipt(state.latest)
	if err != nil || !found || row.Group != group || row.Count != state.count ||
		row.DeadlineMillis <= state.bornAfter || state.bornAfter > r.highWater {
		return 0, false, errors.Join(errTarpReceiptIndex, err)
	}
	if err := r.checkRowBindings(row); err != nil {
		return 0, false, err
	}
	if row.DeadlineMillis <= r.highWater {
		return 0, false, nil
	}
	return state.count, true, nil
}

func (r tarpReceiptAdmission) GroupPosition(group mutationreceipt.GroupID, position uint32) (mutationreceipt.ID, bool, error) {
	row, found, err := r.latestBinding(receiptGroupPositionPrefix(r.gen, group, position))
	if err != nil || !found {
		return mutationreceipt.ID{}, false, err
	}
	if row.Group != group || row.Index != position {
		return mutationreceipt.ID{}, false, errTarpReceiptIndex
	}
	return row.ID, true, nil
}

func (r tarpReceiptAdmission) Contribution(contrib mutationreceipt.ContribID) (mutationreceipt.ID, bool, error) {
	row, found, err := r.latestBinding(receiptContributionPrefix(r.gen, contrib))
	if err != nil || !found {
		return mutationreceipt.ID{}, false, err
	}
	if !row.HasContrib || row.ContribID != contrib {
		return mutationreceipt.ID{}, false, errTarpReceiptIndex
	}
	return row.ID, true, nil
}

// Bindings are ordered by ID, whose issue time is chronological in one
// epoch. At most two postings are required to prove the sole live owner.
func (r tarpReceiptAdmission) latestBinding(prefix []byte) (mutationreceipt.Receipt, bool, error) {
	lo, hi := tarp.PrefixRange(prefix)
	var owner mutationreceipt.Receipt
	for key, err := range r.snap.KeysRange(context.Background(), lo, hi, tarp.WithReverse()) {
		if err != nil {
			return mutationreceipt.Receipt{}, false, err
		}
		id, err := mutationreceipt.DecodeID(key[len(lo):])
		if err != nil {
			return mutationreceipt.Receipt{}, false, errTarpReceiptIndex
		}
		deadline, err := r.deadline(id)
		if err != nil {
			return mutationreceipt.Receipt{}, false, err
		}
		if deadline <= r.highWater {
			break
		}
		if owner.ID != (mutationreceipt.ID{}) {
			return mutationreceipt.Receipt{}, false, errTarpReceiptIndex
		}
		row, found, err := r.readReceipt(id)
		if err != nil || !found {
			return mutationreceipt.Receipt{}, false, errors.Join(errTarpReceiptIndex, err)
		}
		if err := r.checkRowBindings(row); err != nil {
			return mutationreceipt.Receipt{}, false, err
		}
		owner = row
	}
	return owner, owner.ID != (mutationreceipt.ID{}), nil
}

func (r tarpReceiptAdmission) Receipt(id mutationreceipt.ID) (mutationreceipt.Receipt, bool, error) {
	row, found, err := r.readReceipt(id)
	if err != nil || !found {
		return mutationreceipt.Receipt{}, false, err
	}
	if err := r.checkRowBindings(row); err != nil {
		return mutationreceipt.Receipt{}, false, err
	}
	if row.DeadlineMillis <= r.highWater {
		return mutationreceipt.Receipt{}, false, nil
	}
	bound, exists, err := r.GroupPosition(row.Group, row.Index)
	if err != nil || !exists || bound != row.ID {
		return mutationreceipt.Receipt{}, false, errors.Join(errTarpReceiptIndex, err)
	}
	if row.HasContrib {
		bound, exists, err := r.Contribution(row.ContribID)
		if err != nil || !exists || bound != row.ID {
			return mutationreceipt.Receipt{}, false, errors.Join(errTarpReceiptIndex, err)
		}
	}
	return row, true, nil
}

func (r tarpReceiptAdmission) checkRowBindings(row mutationreceipt.Receipt) error {
	if err := mutationreceipt.ValidateStoredActiveReceiptRow(r.policy, r.highWater, row); err != nil {
		return errors.Join(errTarpReceiptIndex, err)
	}
	state, found, err := r.readGroup(row.Group)
	if err != nil || !found || state.bornAfter > r.highWater ||
		(row.DeadlineMillis > state.bornAfter && (row.Count != state.count ||
			bytes.Compare(row.ID[:], state.latest[:]) > 0)) {
		return errors.Join(errTarpReceiptIndex, err)
	}
	latestDeadline, err := r.deadline(state.latest)
	if err != nil || latestDeadline <= state.bornAfter {
		return errors.Join(errTarpReceiptIndex, err)
	}
	if err := r.checkPosting(receiptGroupPositionKey(r.gen, row.Group, row.Index, row.ID)); err != nil {
		return err
	}
	if row.HasContrib {
		return r.checkPosting(receiptContributionKey(r.gen, row.ContribID, row.ID))
	}
	return nil
}

func (r tarpReceiptAdmission) checkPosting(key []byte) error {
	raw, err := r.snap.Get(key)
	if err != nil || len(raw) != 0 {
		return errors.Join(errTarpReceiptIndex, err)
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
	ctx context.Context,
	runtime *receiptServingRuntime,
	highWater int64,
	use func(mutationreceipt.AdmissionCut) error,
) error {
	return r.withReceiptCut(runtime, highWater, func(view *graphstore.ReadView, cut tarpReceiptCut) error {
		if cut.count > uint64(runtime.policy.MaxEntries) || cut.bytes > runtime.policy.MaxBytes {
			return errTarpReceiptIndex
		}
		live, err := readTarpReceiptLiveUsage(ctx, view.Generation, view.Snapshot, cut)
		if err != nil {
			return err
		}
		return use(mutationreceipt.AdmissionCut{
			Reader:  tarpReceiptAdmission{gen: view.Generation, snap: view.Snapshot, policy: runtime.policy, highWater: cut.highWater},
			Entries: live.Count, Bytes: live.Bytes,
		})
	})
}

func (r *tarpRelay) receiptUsage(runtime *receiptServingRuntime, stats *mutationreceipt.Stats) error {
	return r.withReceiptCut(runtime, stats.HighWaterMillis, func(view *graphstore.ReadView, cut tarpReceiptCut) error {
		return receiptUsageOnView(context.Background(), view, cut, runtime.policy, stats)
	})
}

func receiptUsageOnView(ctx context.Context, view *graphstore.ReadView, cut tarpReceiptCut, policy mutationreceipt.Config, stats *mutationreceipt.Stats) error {
	if cut.count > uint64(policy.MaxEntries) || cut.bytes > policy.MaxBytes {
		return errTarpReceiptIndex
	}
	live, err := readTarpReceiptLiveUsage(ctx, view.Generation, view.Snapshot, cut)
	if err != nil {
		return err
	}
	if live.Count == 0 {
		stats.Entries, stats.Bytes, stats.OldestDeadlineMillis = 0, 0, 0
		return nil
	}
	if live.Oldest > math.MaxInt64 {
		return errTarpReceiptIndex
	}
	// Active IDs sort by issue time. Seek directly to the first possible
	// member at the projected deadline, past any physical expiry debt.
	issued := int64(live.Oldest) - policy.Retention.Milliseconds()
	first, err := mutationreceipt.NewID(policy.Epoch, time.UnixMilli(issued), [24]byte{23: 1})
	if err != nil {
		return errors.Join(errTarpReceiptIndex, err)
	}
	prefix, hi := tarp.PrefixRange(tarpServiceKey(view.Generation, tarpReceiptRow))
	lo := append(prefix, first[:]...)
	for item, err := range view.Snapshot.ScanRange(ctx, lo, hi) {
		if err != nil {
			return err
		}
		row, err := decodeTarpReceipt(item.Value, item.Key[len(prefix):])
		if err != nil {
			return err
		}
		if uint64(row.DeadlineMillis) != live.Oldest {
			return errTarpReceiptIndex
		}
		if err := mutationreceipt.ValidateActiveSnapshotRow(policy, cut.highWater, row); err != nil {
			return errors.Join(errTarpReceiptIndex, err)
		}
		stats.Entries, stats.Bytes, stats.OldestDeadlineMillis = int(live.Count), live.Bytes, row.DeadlineMillis
		return nil
	}
	return errTarpReceiptIndex
}

func (r *tarpRelay) classifyLocalReceipt(
	ctx context.Context,
	runtime *receiptServingRuntime,
	tx *mutationreceipt.Tx,
	intents []mutationreceipt.Intent,
) (class mutationreceipt.Classification, prior []mutationreceipt.Receipt, err error) {
	highWater, err := tx.ClockHighWaterMillis()
	if err != nil {
		return 0, nil, err
	}
	err = r.withReceiptAdmissionCut(ctx, runtime, highWater, func(cut mutationreceipt.AdmissionCut) error {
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
	for _, id := range slices.SortedFunc(maps.Keys(c.groups), func(a, b mutationreceipt.GroupID) int {
		return bytes.Compare(a[:], b[:])
	}) {
		group := c.groups[id]
		key := receiptGroupKey(c.gen, id)
		if group.members == 0 {
			c.writer.Delete(key)
		} else {
			c.writer.Put(key, group.encode())
		}
	}
}

func putTarpReceiptBindings(writer graphstore.Writer, gen uint64, row mutationreceipt.Receipt) {
	writer.Put(receiptGroupPositionKey(gen, row.Group, row.Index, row.ID), nil)
	if row.HasContrib {
		writer.Put(receiptContributionKey(gen, row.ContribID, row.ID), nil)
	}
}

func (c *tarpReceiptIndexChanges) add(row mutationreceipt.Receipt) error {
	if err := mutationreceipt.ValidateActiveSnapshotRow(c.policy, c.highWater, row); err != nil {
		return errors.Join(errTarpReceiptIndex, err)
	}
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
	group, staged := c.groups[row.Group]
	if !staged {
		if _, live, err := c.Group(row.Group); err != nil {
			return err
		} else if live {
			return errTarpReceiptIndex
		}
		group = tarpReceiptGroupState{count: row.Count, bornAfter: c.highWater}
	}
	if group.count != row.Count || group.members >= group.count || row.Index >= group.count {
		return errTarpReceiptIndex
	}
	group.members++
	if bytes.Compare(group.latest[:], row.ID[:]) < 0 {
		group.latest = row.ID
	}
	c.setGroup(row.Group, group)
	putTarpReceiptBindings(c.writer, c.gen, row)
	return nil
}

func (c *tarpReceiptIndexChanges) remove(row mutationreceipt.Receipt) error {
	if err := c.checkRowBindings(row); err != nil {
		return err
	}
	if row.DeadlineMillis > c.highWater {
		return errTarpReceiptIndex
	}
	group, err := c.group(row)
	if err != nil || group.members == 0 {
		return errors.Join(errTarpReceiptIndex, err)
	}
	if row.DeadlineMillis > group.bornAfter {
		group.members--
		// Physical pruning follows operation ID order. Its last member
		// must also be the newest member named by the group header.
		if (row.ID == group.latest) != (group.members == 0) {
			return errTarpReceiptIndex
		}
		c.setGroup(row.Group, group)
	}
	c.writer.Delete(receiptGroupPositionKey(c.gen, row.Group, row.Index, row.ID))
	if row.HasContrib {
		c.writer.Delete(receiptContributionKey(c.gen, row.ContribID, row.ID))
	}
	return nil
}

// Each original row proves its exact posting. The ordered index passes
// check total completeness and distinguish retained from currently live owners.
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
	return v.verifyContributions(ctx)
}

func (v *tarpReceiptIndexVerifier) verifyContributions(ctx context.Context) error {
	prefix := tarpServiceKey(v.gen, tarpReceiptContribution)
	remaining := v.contrib
	var prior mutationreceipt.ContribID
	var haveLive bool
	for key, err := range v.snap.KeysPrefix(ctx, prefix) {
		if err != nil {
			return err
		}
		posting := key[len(prefix):]
		if remaining == 0 || len(posting) != len(prior)+len(mutationreceipt.ID{}) {
			return errTarpReceiptIndex
		}
		if !bytes.Equal(posting[:len(prior)], prior[:]) {
			copy(prior[:], posting)
			haveLive = false
		}
		id, err := mutationreceipt.DecodeID(posting[len(prior):])
		if err != nil {
			return errTarpReceiptIndex
		}
		deadline, err := v.deadline(id)
		if err != nil {
			return err
		}
		if deadline > v.highWater {
			if haveLive {
				return errTarpReceiptIndex
			}
			haveLive = true
		}
		remaining--
	}
	if remaining != 0 {
		return errTarpReceiptIndex
	}
	return ctx.Err()
}

// Count positions of the latest group use with constant per-group memory.
// Older postings remain exact evidence for their original primary rows.
func (v *tarpReceiptIndexVerifier) verifyGroupPositions(ctx context.Context) error {
	groupPrefix, groupEnd := tarp.PrefixRange(tarpServiceKey(v.gen, tarpReceiptGroup))
	nextGroup, stopGroups := iter.Pull2(v.snap.ScanRange(ctx, groupPrefix, groupEnd))
	defer stopGroups()
	positionPrefix := tarpServiceKey(v.gen, tarpReceiptGroupPosition)
	var group mutationreceipt.GroupID
	var state tarpReceiptGroupState
	var latest mutationreceipt.ID
	var lastPosition uint32
	var havePosition, started bool
	remaining := v.positions
	for key, err := range v.snap.KeysPrefix(ctx, positionPrefix) {
		if err != nil {
			return err
		}
		posting, err := decodeReceiptGroupPosting(key[len(positionPrefix):])
		if err != nil || remaining == 0 {
			return errTarpReceiptIndex
		}
		remaining--
		if !started || posting.group != group {
			if state.members != 0 || state.latest != latest {
				return errTarpReceiptIndex
			}
			head, err, ok := nextGroup()
			if err != nil {
				return err
			}
			group = posting.group
			if !ok || !bytes.Equal(head.Key[len(groupPrefix):], group[:]) {
				return errTarpReceiptIndex
			}
			state, err = decodeTarpReceiptGroup(head.Value)
			if err != nil || state.bornAfter > v.highWater {
				return errTarpReceiptIndex
			}
			started, havePosition, latest = true, false, mutationreceipt.ID{}
		}
		deadline, err := v.deadline(posting.id)
		if err != nil {
			return err
		}
		if deadline <= state.bornAfter {
			continue
		}
		if state.members == 0 || posting.position >= state.count || havePosition && lastPosition == posting.position {
			return errTarpReceiptIndex
		}
		lastPosition, havePosition = posting.position, true
		if bytes.Compare(latest[:], posting.id[:]) < 0 {
			latest = posting.id
		}
		state.members--
	}
	if state.members != 0 || state.latest != latest || remaining != 0 {
		return errTarpReceiptIndex
	}
	if _, err, ok := nextGroup(); err != nil {
		return err
	} else if ok {
		return errTarpReceiptIndex
	}
	return ctx.Err()
}
