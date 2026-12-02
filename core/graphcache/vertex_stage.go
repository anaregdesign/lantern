package graphcache

import (
	"sync/atomic"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/search"
)

type stagedVertexMutation[S comparable, T any] struct {
	cache           *GraphCache[S, T]
	slots           map[S]stagedVertexSlot[T]
	keys            []S
	prefixBefore    map[string]bool
	dict            stagedVertexDictionaryUndo[S]
	causal          stagedVertexCausalUndo[S]
	searchIndex     *search.InvertedIndex[S, search.Document]
	searchBefore    []search.PreparedItem[S]
	searchAfter     []search.PreparedItem[S]
	applicationTime time.Time
	vertexCount     int
	applied         bool
	absence         *StoredVertexAbsence[S, T]
}

type stagedVertexDictionaryUndo[S comparable] struct {
	free      []vertexID
	freeCells map[int]vertexID
	reverse   []S
	refcount  []uint32
	keys      map[S]stagedValue[vertexID]
	cells     map[vertexID]stagedDictRef[S]
}

type stagedVertexCausalUndo[S comparable] struct {
	hlcMap           map[S]hlc.Timestamp
	hlcs             map[S]stagedValue[hlc.Timestamp]
	tombstoneMap     map[S]tombstoneEntry
	tombstones       map[S]stagedValue[tombstoneEntry]
	retentionMap     map[S]time.Time
	retention        map[S]stagedValue[time.Time]
	tombstoneEditMap map[S]tombstoneEntry
	tombstoneEdits   map[S]stagedValue[tombstoneEntry]
	barrierMap       map[S]hlc.Timestamp
	barriers         map[S]stagedValue[hlc.Timestamp]
	barrierEditMap   map[S]hlc.Timestamp
	barrierEdits     map[S]stagedValue[hlc.Timestamp]
	barrierCount     int

	hlcHighWater   int
	identities     int
	usageBytes     uint64
	highWater      int
	bytesHighWater uint64
	rejected       uint64

	deadlines      stagedDeadlineHeapUndo[S]
	deadlineBytes  uint64
	oldestDeadline time.Time
}

type stagedDeadlineHeapUndo[K comparable] struct {
	entries causalDeadlineHeap[K]
	cells   map[int]causalDeadlineEntry[K]
}

func (u *stagedDeadlineHeapUndo[K]) capture(h *causalDeadlineHeap[K]) {
	u.entries = *h
	u.cells = make(map[int]causalDeadlineEntry[K])
}

func (u *stagedDeadlineHeapUndo[K]) touch(index int) {
	if index >= len(u.entries) {
		return
	}
	if _, ok := u.cells[index]; !ok {
		u.cells[index] = u.entries[index]
	}
}

func (u *stagedDeadlineHeapUndo[K]) swap(h *causalDeadlineHeap[K], i, j int) {
	u.touch(i)
	u.touch(j)
	(*h)[i], (*h)[j] = (*h)[j], (*h)[i]
}

func (u *stagedDeadlineHeapUndo[K]) push(h *causalDeadlineHeap[K], entry causalDeadlineEntry[K]) {
	*h = append(*h, entry)
	index := len(*h) - 1
	for index > 0 {
		parent := (index - 1) / 2
		if !(*h)[index].deadline.Before((*h)[parent].deadline) {
			break
		}
		u.swap(h, index, parent)
		index = parent
	}
}

func (u *stagedDeadlineHeapUndo[K]) pop(h *causalDeadlineHeap[K]) causalDeadlineEntry[K] {
	last := len(*h) - 1
	u.swap(h, 0, last)
	u.touch(last)
	entry := (*h)[last]
	var zero causalDeadlineEntry[K]
	(*h)[last] = zero
	*h = (*h)[:last]
	index := 0
	for {
		left := 2*index + 1
		if left >= len(*h) {
			break
		}
		child := left
		if right := left + 1; right < len(*h) &&
			(*h)[right].deadline.Before((*h)[left].deadline) {
			child = right
		}
		if !(*h)[child].deadline.Before((*h)[index].deadline) {
			break
		}
		u.swap(h, index, child)
		index = child
	}
	return entry
}

func (u *stagedDeadlineHeapUndo[K]) restore(h *causalDeadlineHeap[K]) {
	for index, entry := range u.cells {
		u.entries[index] = entry
	}
	*h = u.entries
}

func (u *stagedVertexDictionaryUndo[S]) capture(
	d *dictionary[S], keys []S, maximumAllocations int,
) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	u.free = d.free
	u.freeCells = make(map[int]vertexID, min(maximumAllocations, len(d.free)))
	u.reverse = d.reverse
	u.refcount = d.refcount
	u.keys = make(map[S]stagedValue[vertexID], len(keys))
	u.cells = make(map[vertexID]stagedDictRef[S], len(keys)+maximumAllocations)
	touchID := func(id vertexID) {
		if _, ok := u.cells[id]; ok {
			return
		}
		u.cells[id] = stagedDictRef[S]{
			key: d.reverse[id], count: atomic.LoadUint32(&d.refcount[id]),
		}
	}
	for _, key := range keys {
		id, ok := d.forward[key]
		u.keys[key] = stagedValue[vertexID]{value: id, set: ok}
		if ok {
			touchID(id)
		}
	}
	for i := 0; i < maximumAllocations && i < len(d.free); i++ {
		index := len(d.free) - 1 - i
		u.freeCells[index] = d.free[index]
		touchID(d.free[index])
	}
}

func (u *stagedVertexDictionaryUndo[S]) restore(d *dictionary[S]) {
	if u.keys == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for key, old := range u.keys {
		if old.set {
			d.forward[key] = old.value
		} else {
			delete(d.forward, key)
		}
	}
	for id, old := range u.cells {
		u.reverse[id] = old.key
		atomic.StoreUint32(&u.refcount[id], old.count)
	}
	for index, id := range u.freeCells {
		u.free[index] = id
	}
	d.reverse = u.reverse
	d.refcount = u.refcount
	d.free = u.free
}

func captureStagedVertexCausalUndo[S comparable, T any](
	u *stagedVertexCausalUndo[S], c *GraphCache[S, T], keys []S,
) {
	u.hlcMap = c.vertexHLC
	u.hlcs = make(map[S]stagedValue[hlc.Timestamp], len(keys))
	u.tombstoneMap = c.vertexTombstones
	u.retentionMap = c.vertexTombstoneRetention
	if u.tombstoneMap != nil {
		u.tombstones = make(map[S]stagedValue[tombstoneEntry], len(keys))
	}
	if u.retentionMap != nil {
		u.retention = make(map[S]stagedValue[time.Time], len(keys))
	}
	u.tombstoneEditMap = c.vertexTombstoneEdits
	if u.tombstoneEditMap != nil {
		u.tombstoneEdits = make(map[S]stagedValue[tombstoneEntry], len(keys))
	}
	u.barrierMap = c.vertexCausalBarriers
	u.barrierCount = c.vertexBarrierCount
	u.barriers = make(map[S]stagedValue[hlc.Timestamp], len(keys))
	u.barrierEditMap = c.vertexBarrierEdits
	if u.barrierEditMap != nil {
		u.barrierEdits = make(map[S]stagedValue[hlc.Timestamp], len(keys))
	}
	for _, key := range keys {
		value, ok := c.vertexHLC[key]
		u.hlcs[key] = stagedValue[hlc.Timestamp]{value: value, set: ok}
		if u.tombstones != nil {
			tombstone, present := c.vertexTombstones[key]
			u.tombstones[key] = stagedValue[tombstoneEntry]{value: tombstone, set: present}
		}
		if u.retention != nil {
			deadline, present := c.vertexTombstoneRetention[key]
			u.retention[key] = stagedValue[time.Time]{value: deadline, set: present}
		}
		if u.tombstoneEdits != nil {
			floor, changed := c.vertexTombstoneEdits[key]
			u.tombstoneEdits[key] = stagedValue[tombstoneEntry]{value: floor, set: changed}
		}
		barrier, ok := c.vertexCausalBarriers[key]
		u.barriers[key] = stagedValue[hlc.Timestamp]{value: barrier, set: ok}
		if u.barrierEdits != nil {
			stamp, changed := c.vertexBarrierEdits[key]
			u.barrierEdits[key] = stagedValue[hlc.Timestamp]{value: stamp, set: changed}
		}
	}
	u.hlcHighWater = c.vertexHLCHighWater
	u.identities = c.vertexCausalIdentityCount
	u.usageBytes = c.vertexCausalUsageBytes
	u.highWater = c.vertexCausalHighWater
	u.bytesHighWater = c.vertexCausalBytesHighWater
	u.rejected = c.vertexCausalRejected
	u.deadlines.capture(&c.vertexTombstoneDeadlines)
	u.deadlineBytes = c.vertexTombstoneDeadlineBytes
	u.oldestDeadline = c.oldestVertexTombstoneDeadline
}

func restoreStagedValues[K comparable, V any](
	target *map[K]V, original map[K]V, values map[K]stagedValue[V],
) {
	for key, old := range values {
		if old.set {
			if *target == nil {
				*target = original
			}
			(*target)[key] = old.value
		} else {
			delete(*target, key)
		}
	}
	if original == nil {
		*target = nil
	}
}

func restoreStagedVertexCausalUndo[S comparable, T any](
	u *stagedVertexCausalUndo[S], c *GraphCache[S, T],
) {
	restoreStagedValues(&c.vertexHLC, u.hlcMap, u.hlcs)
	restoreStagedValues(&c.vertexTombstones, u.tombstoneMap, u.tombstones)
	restoreStagedValues(&c.vertexTombstoneRetention, u.retentionMap, u.retention)
	restoreStagedValues(&c.vertexTombstoneEdits, u.tombstoneEditMap, u.tombstoneEdits)
	restoreStagedValues(&c.vertexCausalBarriers, u.barrierMap, u.barriers)
	c.vertexBarrierCount = u.barrierCount
	restoreStagedValues(&c.vertexBarrierEdits, u.barrierEditMap, u.barrierEdits)
	c.vertexHLCHighWater = u.hlcHighWater
	c.vertexCausalIdentityCount = u.identities
	c.vertexCausalUsageBytes = u.usageBytes
	c.vertexCausalHighWater = u.highWater
	c.vertexCausalBytesHighWater = u.bytesHighWater
	c.vertexCausalRejected = u.rejected
	u.deadlines.restore(&c.vertexTombstoneDeadlines)
	c.vertexTombstoneDeadlineBytes = u.deadlineBytes
	c.oldestVertexTombstoneDeadline = u.oldestDeadline
}

// takeColdClockLocked consumes the committed watermark as prior membership
// for one applied slot. A duplicate uses the earlier slot's applied state.
// The undo journal still holds the original resident slot and HLC map entry.
func (s *stagedVertexMutation[S, T]) takeColdClockLocked(key S, before map[S]storedVertexBefore) bool {
	row, ok := before[key]
	if !ok || !row.present || row.meta.HLC == (hlc.Timestamp{}) {
		return false
	}
	slot := s.slots[key]
	if !slot.omitted && (!slot.cold || !slot.expiration.Equal(row.meta.Expiration)) {
		return false
	}
	row.meta.HLC = hlc.Timestamp{}
	before[key] = row
	return true
}

func (s *stagedVertexMutation[S, T]) applyPutLocked(
	items []VertexItem[S, T], applied []int, outcomes []PutOutcome, ts hlc.Timestamp, before map[S]storedVertexBefore,
) {
	s.applyLocked(func() {
		for _, index := range applied {
			item := items[index]
			s.cache.applyVertexBarrierPreimageLocked(item.Key, before[item.Key].barrier.HLC)
			coldClock := s.takeColdClockLocked(item.Key, before)
			if outcomes[index] == PutOutcomeAppliedAndLive {
				s.recordVertexRemovalLocked(item.Key, false)
				s.upsertVertexLocked(item.Key, item.Value, item.Expiration)
				s.cache.recordVertexHLCWithKnownClockLocked(item.Key, ts, coldClock)
				s.cache.clearVertexCausalBarrierLocked(item.Key)
			} else {
				s.recordVertexRemovalLocked(item.Key, true)
				s.deleteVertexLocked(item.Key)
				s.cache.recordVertexCausalBarrierWithIdentityLocked(item.Key, ts, coldClock)
				s.cache.recordVertexHLCWithKnownClockLocked(item.Key, hlc.Timestamp{}, coldClock)
			}
			s.clearVertexTombstoneLocked(item.Key)
			s.cache.releaseVertexBarrierPreimageLocked()
		}
	})
}

func (s *stagedVertexMutation[S, T]) applyDeleteLocked(
	keys []S, accepted []int, ts hlc.Timestamp, expiration time.Time, before map[S]storedVertexBefore,
) {
	s.applyLocked(func() {
		for _, index := range accepted {
			key := keys[index]
			s.cache.applyVertexBarrierPreimageLocked(key, before[key].barrier.HLC)
			coldClock := s.takeColdClockLocked(key, before)
			s.recordVertexRemovalLocked(key, true)
			s.deleteVertexLocked(key)
			s.setVertexTombstoneLocked(key, ts, expiration, before[key].tombstone, coldClock)
			if coldClock {
				// Planning already checked this exact committed HLC.
				s.cache.recordVertexHLCWithKnownClockLocked(key, hlc.Timestamp{}, true)
			} else if live, ok := s.cache.vertexHLC[key]; ok && !ts.Less(live) {
				s.cache.clearVertexHLCLocked(key)
			}
			if barrier := s.cache.vertexBarrierForApplyLocked(key); barrier != (hlc.Timestamp{}) && !ts.Less(barrier) {
				s.cache.clearVertexCausalBarrierLocked(key)
			}
			s.cache.releaseVertexBarrierPreimageLocked()
		}
	})
}

func (s *stagedVertexMutation[S, T]) recordVertexRemovalLocked(key S, remove bool) {
	slot := s.slots[key]
	if slot.removePayload != remove {
		slot.removePayload = remove
		s.slots[key] = slot
	}
}

func (s *stagedVertexMutation[S, T]) ownsVertexRemoval(key S) bool {
	return s.slots[key].removePayload
}

func (s *stagedVertexMutation[S, T]) applyLocked(apply func()) {
	if s.applied {
		panic("graphcache: staged vertex mutation applied twice")
	}
	s.applied = true
	complete := false
	defer func() {
		if !complete {
			s.cache.releaseVertexBarrierPreimageLocked()
			s.rollbackLocked()
		}
	}()
	if s.searchIndex != nil {
		s.searchIndex.IndexManyPreparedValidatedAt(s.searchAfter, s.applicationTime)
	}
	apply()
	complete = true
}

func (s *stagedVertexMutation[S, T]) applyStoredAbsenceLocked(owner *StoredVertexAbsence[S, T]) error {
	if err := owner.registerLocked(); err != nil {
		return err
	}
	s.absence = owner
	s.applyLocked(func() {
		c := s.cache
		for _, key := range s.keys {
			before := owner.before[key].preimage
			c.applyVertexBarrierPreimageLocked(key, before.barrier.HLC)
			s.deleteVertexLocked(key)
			c.recordVertexHLCWithKnownClockLocked(key, hlc.Timestamp{}, before.meta.HLC != (hlc.Timestamp{}))
			c.clearVertexCausalBarrierLocked(key)
			c.releaseVertexBarrierPreimageLocked()
		}
	})
	return nil
}

func (s *stagedVertexMutation[S, T]) upsertVertexLocked(
	key S, value T, expiration time.Time,
) {
	if s.consumeOmittedVertexLocked(key) {
		s.cache.vertices.PutWithExpiration(key, value, expiration)
		return
	}
	s.cache.upsertVertexStorageLocked(key, value, expiration)
}

func (s *stagedVertexMutation[S, T]) deleteVertexLocked(key S) bool {
	omitted := s.consumeOmittedVertexLocked(key)
	if !s.cache.vertices.Detach(key) && !omitted {
		return false
	}
	if s.cache.storage != nil {
		s.cache.storage.vertexCount--
	}
	if s.cache.hasVertexDictionaryRefs() {
		id, ok := s.cache.dict.lookup(key)
		if !ok {
			panic("graphcache: staged vertex dictionary drift")
		}
		s.cache.dict.release(id)
	}
	if s.cache.prefixIndex != nil {
		s.cache.prefixIndex.delete(s.cache.prefixKeys.encode(key))
	}
	return true
}

func (s *stagedVertexMutation[S, T]) consumeOmittedVertexLocked(key S) bool {
	slot := s.slots[key]
	if !slot.omitted {
		return false
	}
	slot.omitted = false
	s.slots[key] = slot
	return true
}

func (s *stagedVertexMutation[S, T]) setVertexTombstoneLocked(
	key S, ts hlc.Timestamp, expiration time.Time, preimage graphstore.Floor, knownIdentity bool,
) {
	c := s.cache
	previous := c.vertexTombstoneBeforeApplyLocked(key, preimage)
	retained, ok := previous.replace(ts, expiration)
	if !ok {
		return
	}
	before := knownIdentity || c.vertexHasCausalStateLocked(key)
	c.setVertexTombstoneProjectionLocked(key, retained)
	if !previous.matchesFloor(retained.floor()) {
		c.trackVertexTombstoneEditLocked(key, retained)
	}
	expiration = retained.expiration
	if !expiration.IsZero() {
		s.causal.deadlines.push(
			&c.vertexTombstoneDeadlines,
			causalDeadlineEntry[S]{key: key, deadline: expiration},
		)
		c.vertexTombstoneDeadlineBytes += causalVertexDeadlineEntryBaseBytes + causalKeyPayloadBytes(key)
		c.updateVertexCausalBytesHighWaterLocked()
	}
	s.refreshOldestVertexTombstoneDeadlineLocked()
	c.updateVertexCausalIdentityLocked(key, before, true)
}

func (s *stagedVertexMutation[S, T]) clearVertexTombstoneLocked(key S) {
	c := s.cache
	present := c.dropVertexTombstoneProjectionLocked(key)
	s.refreshOldestVertexTombstoneDeadlineLocked()
	if present {
		c.trackVertexTombstoneEditLocked(key, tombstoneEntry{})
		c.updateVertexCausalIdentityLocked(key, true, c.vertexHasCausalStateLocked(key))
	}
}

func (s *stagedVertexMutation[S, T]) refreshOldestVertexTombstoneDeadlineLocked() {
	c := s.cache
	for len(c.vertexTombstoneDeadlines) > 0 {
		entry := c.vertexTombstoneDeadlines[0]
		current, ok := c.vertexTombstoneDeadlineLocked(entry.key)
		if ok && !current.IsZero() && current.Equal(entry.deadline) {
			c.oldestVertexTombstoneDeadline = entry.deadline
			return
		}
		removed := s.causal.deadlines.pop(&c.vertexTombstoneDeadlines)
		c.vertexTombstoneDeadlineBytes -= causalVertexDeadlineEntryBaseBytes + causalKeyPayloadBytes(removed.key)
	}
	c.oldestVertexTombstoneDeadline = time.Time{}
}

func (s *stagedVertexMutation[S, T]) rollbackLocked() {
	if !s.applied {
		return
	}
	c := s.cache
	if c.storage != nil {
		c.storage.vertexCount = s.vertexCount
	}
	if s.absence != nil {
		s.absence.releaseLocked()
	}
	for _, key := range s.keys {
		before := s.slots[key]
		if before.present {
			c.vertices.UpsertWithExpiration(key, before.value, before.expiration)
			if before.cold {
				c.vertices.ReleaseValue(key)
			}
		} else {
			c.vertices.Detach(key)
		}
	}
	s.dict.restore(c.dict)
	if c.prefixIndex != nil {
		for projected, present := range s.prefixBefore {
			if present {
				c.prefixIndex.insert(projected)
			} else {
				c.prefixIndex.delete(projected)
			}
		}
	}
	restoreStagedVertexCausalUndo(&s.causal, c)
	if s.searchIndex != nil {
		s.searchIndex.IndexManyPreparedValidatedAt(s.searchBefore, s.applicationTime)
	}
	s.applied = false
}

func (s *stagedVertexMutation[S, T]) release() {
	s.cache.releaseStagedMutation(true)
}

func (c *GraphCache[S, T]) unlockStagedVertexBegin() {
	c.releaseStagedMutation(true)
}
