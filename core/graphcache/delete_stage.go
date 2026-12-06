package graphcache

import (
	"context"
	"errors"
	"maps"
	"sync/atomic"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
)

type edgeDeleteMode uint8

const (
	appliedEdgeDelete edgeDeleteMode = iota
	storedEdgeDelete
	storedCausalPrefixDelete
)

// stagedEdgeDelete is the sparse undo journal behind EdgeDeleteTransaction.
// Its caller must hold c.mu and publicationGate throughout preparation,
// application, rollback, and the eventual WAL publication boundary.
type stagedEdgeDelete[S comparable, T any] struct {
	cache            *GraphCache[S, T]
	plans            []*stagedEdgeDeletePlan[S]
	outcomes         DeleteOutcomes
	accepted         []IndexedEdgeDelete[S]
	undo             stagedEdgeDeleteUndo[S]
	ts               hlc.Timestamp
	expireAt         time.Time
	applied          bool
	stored           *storedEdgeDeletes[S]
	storedProjection bool
	topology         terminalEdgeTopology[S]
	fallback         AppliedEdgeRemovals[S]
	certifiedFloors  bool
}

type stagedEdgeDeletePlan[S comparable] struct {
	key             EdgeKey[S]
	before          *weight
	after           *weight
	causalBefore    edgeCausalPreimage
	barrierEdited   bool
	tombstoneEdited bool
	touched         bool
	tailID          vertexID
	headID          vertexID
	removedIndex    bool
}

type stagedValue[V any] struct {
	value V
	set   bool
}

type stagedDictRef[S comparable] struct {
	key   S
	count uint32
}

type retiredEdgeEndpoint[S comparable] struct {
	key        S
	expiration time.Time
}

type stagedEdgeDeleteUndo[S comparable] struct {
	oldEdgeCount     int
	unprojectedEdges int
	tailsBefore      map[vertexID]edgeHeadSet
	df               map[vertexID]stagedValue[int]
	headIndexes      map[vertexID]*headIndex
	dictRefs         map[vertexID]stagedDictRef[S]
	dictFree         []vertexID
	retiredEndpoints []retiredEdgeEndpoint[S]

	barrierMap    map[EdgeKey[S]]hlc.Timestamp
	barriers      map[EdgeKey[S]]stagedValue[hlc.Timestamp]
	usageCount    int
	usageBytes    uint64
	highWater     int
	bytesHigh     uint64
	deadlines     stagedIndexedDeadlineUndo[EdgeKey[S], hlc.Timestamp]
	deadlinePeak  int
	deadlineBytes uint64
}

// stagedIndexedDeadlineUndo records only heap paths touched by this batch.
// The indexed heap has one entry per key, so an upsert/remove performs at
// most O(log retained tombstones) swaps without rebuilding unrelated entries.
type stagedIndexedDeadlineUndo[K comparable, V comparable] struct {
	entries   []causalDeadlineEntry[K, V]
	positions map[K]int
	peak      int
	cells     map[int]causalDeadlineEntry[K, V]
	keys      map[K]stagedValue[int]
}

func (u *stagedIndexedDeadlineUndo[K, V]) capture(h *indexedCausalDeadlineHeap[K, V]) {
	u.entries = h.entries
	u.positions = h.positions
	u.peak = h.peak
	u.cells = make(map[int]causalDeadlineEntry[K, V])
	u.keys = make(map[K]stagedValue[int])
}

func (u *stagedIndexedDeadlineUndo[K, V]) touchCell(index int) {
	if index >= len(u.entries) {
		return
	}
	if _, seen := u.cells[index]; !seen {
		u.cells[index] = u.entries[index]
	}
}

func (u *stagedIndexedDeadlineUndo[K, V]) touchKey(key K) {
	if _, seen := u.keys[key]; !seen {
		pos, ok := u.positions[key]
		u.keys[key] = stagedValue[int]{pos, ok}
	}
}

func (u *stagedIndexedDeadlineUndo[K, V]) swap(h *indexedCausalDeadlineHeap[K, V], i, j int) {
	u.touchCell(i)
	u.touchCell(j)
	u.touchKey(h.entries[i].key)
	u.touchKey(h.entries[j].key)
	h.entries[i], h.entries[j] = h.entries[j], h.entries[i]
	h.positions[h.entries[i].key] = i
	h.positions[h.entries[j].key] = j
}

func (u *stagedIndexedDeadlineUndo[K, V]) up(h *indexedCausalDeadlineHeap[K, V], index int) {
	for index > 0 {
		parent := (index - 1) / 2
		if !h.Less(index, parent) {
			return
		}
		u.swap(h, parent, index)
		index = parent
	}
}

func (u *stagedIndexedDeadlineUndo[K, V]) down(h *indexedCausalDeadlineHeap[K, V], index int) bool {
	start := index
	for {
		left := 2*index + 1
		if left >= h.Len() {
			break
		}
		child := left
		if right := left + 1; right < h.Len() && h.Less(right, left) {
			child = right
		}
		if !h.Less(child, index) {
			break
		}
		u.swap(h, index, child)
		index = child
	}
	return index != start
}

func (u *stagedIndexedDeadlineUndo[K, V]) fix(h *indexedCausalDeadlineHeap[K, V], index int) {
	if !u.down(h, index) {
		u.up(h, index)
	}
}

func (u *stagedIndexedDeadlineUndo[K, V]) upsert(h *indexedCausalDeadlineHeap[K, V], key K, deadline time.Time, value V) bool {
	if index, ok := h.positions[key]; ok {
		entry := &h.entries[index]
		changedDeadline := !entry.deadline.Equal(deadline)
		if changedDeadline || entry.value != value {
			u.touchCell(index)
			entry.value = value
		}
		if changedDeadline {
			entry.deadline = deadline
			u.fix(h, index)
		}
		return false
	}
	if h.positions == nil {
		h.positions = make(map[K]int)
	}
	u.touchKey(key)
	h.positions[key] = len(h.entries)
	h.entries = append(h.entries, causalDeadlineEntry[K, V]{key: key, deadline: deadline, value: value})
	if len(h.entries) > h.peak {
		h.peak = len(h.entries)
	}
	u.up(h, len(h.entries)-1)
	return true
}

func (u *stagedIndexedDeadlineUndo[K, V]) remove(h *indexedCausalDeadlineHeap[K, V], key K) bool {
	index, ok := h.positions[key]
	if !ok {
		return false
	}
	last := len(h.entries) - 1
	if index != last {
		u.swap(h, index, last)
	}
	u.touchCell(last)
	u.touchKey(key)
	delete(h.positions, key)
	var zero causalDeadlineEntry[K, V]
	h.entries[last] = zero
	if last == 0 {
		h.entries = nil
		h.positions = nil
		h.peak = 0
	} else {
		h.entries = h.entries[:last]
		if index < last {
			u.fix(h, index)
		}
	}
	return true
}

func (u *stagedIndexedDeadlineUndo[K, V]) restore(h *indexedCausalDeadlineHeap[K, V]) {
	for index, old := range u.cells {
		u.entries[index] = old
	}
	h.entries = u.entries
	if u.positions != nil {
		for key, old := range u.keys {
			if old.set {
				u.positions[key] = old.value
			} else {
				delete(u.positions, key)
			}
		}
	}
	h.positions = u.positions
	h.peak = u.peak
}

// prepareStagedEdgeDeleteLocked computes exact original outcomes and captures
// only touched entries. Both
// locks must be held here so an Add fast path cannot alter a weight or a
// dictionary refcount between preparation and application.
func (c *GraphCache[S, T]) prepareStagedEdgeDeleteLocked(
	keys []EdgeKey[S], ts hlc.Timestamp, expiration, now time.Time,
) (*stagedEdgeDelete[S, T], error) {
	return c.prepareStagedEdgeDeleteLockedWithCapacity(context.Background(), keys, ts, expiration, now, true, appliedEdgeDelete, nil)
}

func (c *GraphCache[S, T]) prepareStagedEdgeDeleteLockedWithCapacity(
	ctx context.Context,
	keys []EdgeKey[S],
	ts hlc.Timestamp,
	expiration, now time.Time,
	strict bool, mode edgeDeleteMode,
	prefix *storedEdgePrefixSelection[S],
) (_ *stagedEdgeDelete[S, T], err error) {
	if c.publicationGate == nil {
		return nil, errors.New("graphcache: staged Delete requires a publication gate")
	}
	if c.dict == nil {
		return nil, errors.New("graphcache: staged Delete requires a dictionary")
	}
	if c.storage != nil && c.storage.omitsSettledEdgeBarriers &&
		(!c.storage.readsSettledEdgeBarrierPoints || !c.readsCertifiedServingEdgeFloorsLocked()) {
		return nil, graphstore.ErrGenerationChanged
	}
	stage := &stagedEdgeDelete[S, T]{cache: c, ts: ts, expireAt: expiration}
	defer func() {
		if err != nil {
			stage.releaseEdit()
		}
	}()
	stored := mode != appliedEdgeDelete
	if stored {
		err = stage.planStoredDeletes(ctx, keys, now, mode == storedCausalPrefixDelete, prefix)
		if prefix != nil && len(prefix.keys) == 0 {
			return nil, err
		}
	} else {
		stage.allocateOutcomes(len(keys))
		err = stage.prepareFallbackCausalEditsLocked(ctx, keys)
		if err == nil {
			err = stage.planCacheDeletes(keys, now)
		}
	}
	if err != nil {
		return nil, err
	}
	if strict && ts != (hlc.Timestamp{}) && c.causalLimits.MaxEdgeEntries > 0 && (!stored || !expiration.IsZero()) {
		if err := stage.checkCausalCapacityLocked(); err != nil {
			return nil, err
		}
	}
	if err := stage.captureBucketUndoLocked(); err != nil {
		return nil, err
	}
	return stage, nil
}

func (s *stagedEdgeDelete[S, T]) allocateOutcomes(count int) {
	s.outcomes = make(DeleteOutcomes, count)
	s.accepted = make([]IndexedEdgeDelete[S], 0, count)
}

func (s *stagedEdgeDelete[S, T]) captureBucketUndoLocked() error {
	s.captureUndoLocked()
	needed := make(map[vertexID]uint32)
	for _, plan := range s.plans {
		if plan.before != nil && plan.after == nil {
			needed[plan.tailID]++
			needed[plan.headID]++
		}
	}
	for id, count := range needed {
		current := s.undo.dictRefs[id].count
		if current == freedRefcount || current < count {
			return errors.New("graphcache: staged edge dictionary refcount drift")
		}
	}
	unprojectedTerminal := s.stored != nil && len(s.stored.terminalUnprojected) != 0
	if s.storedProjection && s.cache.storage.omitsPermanentIsolatedVertices && (len(needed) != 0 || unprojectedTerminal) {
		s.undo.retiredEndpoints = make([]retiredEdgeEndpoint[S], 0, len(needed))
	}
	return nil
}

// A staged Delete owns only the retained buckets its accepted plans removed.
// An accepted floor-only operation does not claim an unrelated primary row.
func (stage *stagedEdgeDelete[S, T]) storageRemovals() storageRemovals[S] {
	removals := storageRemovals[S]{edge: stage.fallback}
	if stage.cache.storage == nil {
		return removals
	}
	for _, plan := range stage.plans {
		if plan.before != nil && plan.after == nil {
			removals.edge.record(plan.key)
		}
	}
	return removals
}

func (stage *stagedEdgeDelete[S, T]) plannedKeys() []EdgeKey[S] {
	keys := make([]EdgeKey[S], 0, len(stage.plans))
	for _, plan := range stage.plans {
		keys = append(keys, plan.key)
	}
	return keys
}

func (stage *stagedEdgeDelete[S, T]) prepareFallbackCausalEditsLocked(ctx context.Context, keys []EdgeKey[S]) error {
	stage.fallback = EdgeWritesWithoutRemovals[S]()
	return stage.cache.prepareAppliedEdgeCausalEditsLocked(ctx, keys, &stage.fallback)
}

func (stage *stagedEdgeDelete[S, T]) planCacheDeletes(keys []EdgeKey[S], now time.Time) error {
	c, ts := stage.cache, stage.ts
	byKey := make(map[EdgeKey[S]]*stagedEdgeDeletePlan[S], len(keys))
	for i, key := range keys {
		var causal causalState
		if before, settled := stage.fallback.settledPreimage(key); settled {
			causal = before.state()
		} else {
			causal = c.edgeCausalStateLocked(key.Tail, key.Head)
		}
		if causal.transition(deleteWrite, ts, now) != installDelete {
			continue
		}
		stage.outcomes[i].Accepted = true
		stage.accepted = append(stage.accepted, IndexedEdgeDelete[S]{Index: i, Key: key})
		plan := byKey[key]
		if plan == nil {
			var err error
			plan, err = stage.planBucketLocked(key, nil)
			if err != nil {
				return err
			}
			plan.after, err = c.cloneWeightForStaging(plan.before, key, now)
			if err != nil {
				return err
			}
			byKey[key] = plan
			stage.plans = append(stage.plans, plan)
		}
		if plan.after == nil {
			continue
		}
		stage.outcomes[i].Existed = true
		plan.after.retainAddsNewerThanLocked(ts)
		plan.after.lastHLC = hlc.Timestamp{}
		plan.after.flushLockedAt(now)
		if len(plan.after.values) == 0 {
			plan.after = nil
		}
	}
	return nil
}

func (c *GraphCache[S, T]) cloneWeightForStaging(before *weight, key EdgeKey[S], now time.Time) (*weight, error) {
	if err := c.StorageError(); err != nil {
		return nil, err
	}
	if before == nil {
		return nil, nil
	}
	before.mu.Lock()
	defer before.mu.Unlock()
	if before.cold {
		reader := before.sourceReader(c.edges.edgeReader(key.Tail, key.Head).load)
		if reader == nil {
			return nil, graphstore.ErrInvalidRow
		}
		values, err := reader.values()
		if fault := c.StorageError(); fault != nil {
			return nil, fault
		}
		if err != nil {
			return nil, err
		}
		// The detached candidate owns the decoded buffer. Its first fold
		// also journals any expired sources to remove if this stage commits.
		after := &weight{lastHLC: before.lastHLC, lastOrdinal: before.lastOrdinal, reader: before.reader, changes: maps.Clone(before.changes)}
		after.beginEdit(values, now)
		return after, nil
	}
	return &weight{
		reader:      before.reader,
		changes:     maps.Clone(before.changes),
		values:      append([]weightValue(nil), before.values...),
		fold:        before.fold,
		needsSort:   before.needsSort,
		lastHLC:     before.lastHLC,
		lastOrdinal: before.lastOrdinal,
	}, nil
}

func (s *stagedEdgeDelete[S, T]) captureUndoLocked() {
	c := s.cache
	u := &s.undo
	u.oldEdgeCount = c.edges.edgeCount
	if s.stored != nil && len(s.stored.terminalUnprojected) != 0 {
		u.unprojectedEdges = c.storage.unprojectedEdgeCount
	}
	if !s.storedProjection {
		u.tailsBefore = make(map[vertexID]edgeHeadSet)
	}
	if c.edges.df != nil {
		u.df = make(map[vertexID]stagedValue[int])
	}
	u.headIndexes = make(map[vertexID]*headIndex)
	u.dictRefs = make(map[vertexID]stagedDictRef[S])
	s.certifiedFloors = c.readsCertifiedServingEdgeFloorsLocked()
	if !s.certifiedFloors {
		u.barrierMap = c.edgeCausalBarriers
		u.barriers = make(map[EdgeKey[S]]stagedValue[hlc.Timestamp], len(s.plans))
		u.deadlines.capture(&c.edgeTombstoneDeadlines)
	}
	u.usageCount = c.edgeCausalIdentityCount
	u.usageBytes = c.edgeCausalUsageBytes
	u.highWater = c.edgeCausalHighWater
	u.bytesHigh = c.edgeCausalBytesHighWater
	u.deadlinePeak = c.edgeTombstoneDeadlines.peak
	u.deadlineBytes = c.edgeTombstoneDeadlineBytes

	d := c.dict
	if d != nil {
		d.mu.RLock()
		u.dictFree = d.free
	}
	for _, plan := range s.plans {
		key := plan.key
		if !s.certifiedFloors {
			b, ok := c.edgeCausalBarriers[key]
			u.barriers[key] = stagedValue[hlc.Timestamp]{b, ok}
		}
		if plan.before == nil {
			continue
		}
		if u.tailsBefore != nil {
			u.tailsBefore[plan.tailID] = c.edges.tf[plan.tailID]
		}
		if u.df != nil {
			if _, seen := u.df[plan.headID]; !seen {
				count, present := c.edges.df[plan.headID]
				u.df[plan.headID] = stagedValue[int]{count, present}
			}
		}
		if c.headByTail != nil {
			u.headIndexes[plan.tailID] = c.headByTail[plan.tailID]
		}
		if d != nil {
			for _, id := range [...]vertexID{plan.tailID, plan.headID} {
				if _, seen := u.dictRefs[id]; !seen {
					u.dictRefs[id] = stagedDictRef[S]{
						key: d.reverse[id], count: atomic.LoadUint32(&d.refcount[id]),
					}
				}
			}
		}
	}
	if d != nil {
		d.mu.RUnlock()
	}
}

// applyLocked changes graph, head index, dictionary, tombstone, deadline
// index, and causal usage under the two exclusive gates. Its changes stay
// hidden until the transaction releases those gates after the external commit.
func (s *stagedEdgeDelete[S, T]) applyLocked() {
	if s.applied {
		panic("graphcache: staged Delete applied twice")
	}
	s.applied = true
	complete := false
	defer func() {
		if !complete {
			s.rollbackLocked()
		}
	}()
	s.applyStoredOccupancyLocked()
	for _, plan := range s.plans {
		before := plan.causalBefore
		var after edgeCausalPreimage
		if s.stored == nil {
			after = before.afterDelete(plan.after, s.ts, s.expireAt)
		} else {
			after = s.stored.edits[plan.key].causal.after
		}
		s.applyBucketLocked(plan)
		s.stageEdgeFloorProjectionLocked(plan, after)
	}
	complete = true
}

func (s *stagedEdgeDelete[S, T]) applyStoredOccupancyLocked() {
	if s.stored != nil && len(s.stored.terminalUnprojected) != 0 {
		s.cache.storage.unprojectedEdgeCount -= len(s.stored.terminalUnprojected)
	}
}

// The plan owns one adjacency change after the two visibility gates are held.
func (s *stagedEdgeDelete[S, T]) applyBucketLocked(plan *stagedEdgeDeletePlan[S]) {
	if plan.before == nil {
		return
	}
	c := s.cache
	func() {
		c.edges.mu.Lock()
		defer c.edges.mu.Unlock()
		if plan.after != nil {
			c.edges.replaceBucketLocked(plan.tailID, plan.headID, plan.after)
		} else if c.edges.deleteLocked(plan.tailID, plan.headID) == nil {
			panic("graphcache: staged Edge Delete bucket drift")
		}
		plan.touched = true
	}()
	if plan.after == nil && c.headByTail != nil {
		index := c.headByTail[plan.tailID]
		plan.removedIndex = true
		if index.delete(plan.headID, c.prefixKeys.encode(plan.key.Head)) {
			delete(c.headByTail, plan.tailID)
		}
	}
}

// The certified stage already owns the original rows. Its rollback needs
// only these touched keys rather than a journal of heap positions.
func (s *stagedEdgeDelete[S, T]) stageEdgeFloorProjectionLocked(plan *stagedEdgeDeletePlan[S], after edgeCausalPreimage) {
	store := s.cache.storage
	plan.barrierEdited = plan.causalBefore.barrier != after.barrier && (store == nil || !store.omitsSettledEdgeBarriers)
	plan.tombstoneEdited = !plan.causalBefore.tombstone.matchesFloor(after.tombstone.floor())
	var undo *stagedIndexedDeadlineUndo[EdgeKey[S], hlc.Timestamp]
	if !s.certifiedFloors {
		undo = &s.undo.deadlines
	}
	s.cache.applyEdgeCausalOverlayWithUndoLocked(plan.key, edgeCausalOverlay{before: plan.causalBefore, after: after}, undo)
	s.cache.recordAppliedEdgeCausalEditLocked(plan.key, &s.fallback, after)
}

// rollbackLocked restores the exact logical state captured before applyLocked.
// Only touched graph/index/dictionary/causal entries are visited. It is safe
// to call after a partially completed apply (including a panic) while both
// exclusive gates are still held.
func (s *stagedEdgeDelete[S, T]) rollbackLocked() {
	if !s.applied {
		return
	}
	c := s.cache
	u := &s.undo
	if s.stored != nil && len(s.stored.terminalUnprojected) != 0 {
		c.storage.unprojectedEdgeCount = u.unprojectedEdges
	}
	if s.certifiedFloors {
		for _, plan := range s.plans {
			if plan.barrierEdited {
				c.setEdgeBarrierProjectionLocked(plan.key, plan.causalBefore.barrier)
				plan.barrierEdited = false
			}
			if plan.tombstoneEdited {
				c.restoreEdgeTombstoneProjectionLocked(plan.key, plan.causalBefore.tombstone)
				plan.tombstoneEdited = false
			}
		}
		c.edgeTombstoneDeadlines.peak = max(u.deadlinePeak, c.edgeTombstoneDeadlines.Len())
	} else {
		for key, old := range u.barriers {
			if old.set {
				if c.edgeCausalBarriers == nil {
					c.edgeCausalBarriers = u.barrierMap
				}
				c.edgeCausalBarriers[key] = old.value
			} else {
				delete(c.edgeCausalBarriers, key)
			}
		}
		if u.barrierMap == nil {
			c.edgeCausalBarriers = nil
		}
		u.deadlines.restore(&c.edgeTombstoneDeadlines)
	}
	c.edgeCausalIdentityCount = u.usageCount
	c.edgeCausalUsageBytes = u.usageBytes
	c.edgeCausalHighWater = u.highWater
	c.edgeCausalBytesHighWater = u.bytesHigh
	c.edgeTombstoneDeadlineBytes = u.deadlineBytes

	if c.dict != nil {
		d := c.dict
		d.mu.Lock()
		d.free = u.dictFree
		for id, old := range u.dictRefs {
			d.forward[old.key] = id
			d.reverse[id] = old.key
			atomic.StoreUint32(&d.refcount[id], old.count)
		}
		d.mu.Unlock()
	}
	for _, endpoint := range u.retiredEndpoints {
		c.materializeOmittedEndpointLocked(endpoint.key, endpoint.expiration)
	}
	c.edges.mu.Lock()
	if !s.storedProjection {
		// Graph-first stages restore their original containers.
		for tailID, heads := range u.tailsBefore {
			c.edges.tf[tailID] = heads
		}
		for _, plan := range s.plans {
			if plan.before != nil {
				c.edges.replaceBucketLocked(plan.tailID, plan.headID, plan.before)
			}
		}
	} else {
		// A clean stored stage owns the exact touched buckets. Reinsert
		// removed membership without retaining an old tail container.
		for _, plan := range s.plans {
			if !plan.touched {
				continue
			}
			if plan.after == nil {
				c.edges.insertBucketLocked(plan.tailID, plan.headID, plan.before)
			} else {
				c.edges.replaceBucketLocked(plan.tailID, plan.headID, plan.before)
			}
			plan.touched = false
		}
	}
	for headID, old := range u.df {
		if old.set {
			c.edges.df[headID] = old.value
		} else {
			delete(c.edges.df, headID)
		}
	}
	c.edges.edgeCount = u.oldEdgeCount
	c.edges.mu.Unlock()
	if c.headByTail != nil {
		for tailID, index := range u.headIndexes {
			c.headByTail[tailID] = index
		}
		for _, plan := range s.plans {
			if plan.removedIndex {
				c.headByTail[plan.tailID].insert(plan.headID, c.prefixKeys.encode(plan.key.Head))
				plan.removedIndex = false
			}
		}
	}
	s.applied = false
}
