package graphcache

import (
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/search"
)

// AddEdgeWithExpirationContribHLC is the tombstone-aware sibling of
// AddEdgeWithExpirationContrib used by the replication apply path (#183).
// When a live edge tombstone exists for (tail, head) whose HLC is strictly
// newer than ts the contribution is dropped and false is returned, preventing
// a late Add* from resurrecting a freshly-deleted edge. Otherwise behaviour
// matches AddEdgeWithExpirationContrib, including ContribID-based dedup. A
// successful apply leaves an older live Delete tombstone in place so late
// pre-Delete mutations remain fenced for the rest of its D4 window.
func (c *GraphCache[S, T]) AddEdgeWithExpirationContribHLC(tail, head S, w float32, expiration time.Time, contribID ContribID, ts hlc.Timestamp) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.applicationTime()
	if c.edgeAddEffectLocked(tail, head, contribID, ts, now) != appendSource {
		return false
	}
	applied, _ := c.addEdgeContribHLCLocked(tail, head, w, expiration, contribID, ts, now)
	// A newer Add does not erase the earlier Delete floor. A delayed Put or
	// Add older than that Delete must remain fenced for the whole D4 horizon.
	return applied
}

// PutVertexWithExpirationHLC is the LWW-aware sibling of
// PutVertexWithExpiration used by the replication apply path. When the stored
// HLC for key is strictly newer than ts the call is a no-op and returns
// applied=false. A zero ts always applies and may mark live state as having no
// causal floor, but it is never retained as a barrier after the payload is
// absent. Local writers continue to use
// PutVertexWithExpiration; this helper is intentionally narrow to the
// replicated path so non-replicated workloads pay nothing.
func (c *GraphCache[S, T]) PutVertexWithExpirationHLC(key S, value T, expiration time.Time, ts hlc.Timestamp) bool {
	applied, _ := c.putVertexWithExpirationHLC(key, value, expiration, ts, nil)
	return applied
}

func (c *GraphCache[S, T]) putVertexWithExpirationHLC(key S, value T, expiration time.Time, ts hlc.Timestamp, readBefore func() (storedVertexBefore, error)) (bool, error) {
	var prepared search.PreparedDocument
	var prepErr error
	for {
		// Analysis runs outside the aggregate lock. Capture the exact index
		// under that lock and retry if a replacement was published meanwhile;
		// a PreparedDocument is valid only for the index that produced it.
		c.mu.RLock()
		index, extract := c.searchIndex, c.searchExtract
		c.mu.RUnlock()
		prepared, prepErr = search.PreparedDocument{}, nil
		if index != nil {
			prepared, _, prepErr = index.Prepare(extract(key, value))
		}
		c.mu.Lock()
		if c.searchIndex == index {
			break
		}
		c.mu.Unlock()
	}
	defer c.mu.Unlock()
	if c.searchIndex != nil {
		c.searchCommitMu.Lock()
		defer c.searchCommitMu.Unlock()
	}
	state, coldClock, err := c.vertexReplayStateLocked(key, readBefore)
	if err != nil {
		return false, err
	}
	applicationTime := c.applicationTime()
	effect := state.transition(putWriteAt(expiration, false, applicationTime), ts, applicationTime)
	if effect == supersededWrite {
		return false, nil
	}
	live := effect == installPayload
	if c.searchIndex != nil && c.searchIndex.Health() != search.IndexHealthy {
		prepErr = search.ErrIndexIncomplete
	}
	// Preparation happens outside the graph lock and deliberately analyzes the
	// value even when a preliminary wall-clock sample would call it expired.
	// The injectable/final application clock may move backwards before commit;
	// retaining the prepared document prevents a live value with an empty search
	// projection. Conversely an error is irrelevant when the final sample is
	// expired because the only index mutation is a deletion marker.
	if !live {
		prepared = search.PreparedDocument{}
		if prepErr != search.ErrIndexIncomplete {
			prepErr = nil
		}
	}
	if c.searchIndex != nil && prepErr == nil {
		prepErr = c.searchIndex.ValidateManyPreparedAt([]search.PreparedItem[S]{{ID: key, Prepared: prepared, Expiration: expiration}}, applicationTime)
	}
	if prepErr != nil && c.searchIndex != nil {
		c.searchIndex.MarkIncomplete()
	} else if c.searchIndex != nil {
		c.searchIndex.IndexManyPreparedValidatedAt([]search.PreparedItem[S]{{ID: key, Prepared: prepared, Expiration: expiration}}, applicationTime)
	}
	c.applyVertexBarrierPreimageLocked(key, state.barrier)
	defer c.releaseVertexBarrierPreimageLocked()
	stored := c.putLocalVertexLockedAtMode(key, value, expiration, applicationTime, false)
	if stored {
		c.recordVertexHLCWithKnownClockLocked(key, ts, coldClock)
		c.clearVertexCausalBarrierLocked(key)
	} else {
		c.recordVertexCausalBarrierWithIdentityLocked(key, ts, coldClock)
		c.recordVertexHLCWithKnownClockLocked(key, hlc.Timestamp{}, coldClock)
	}
	c.clearVertexTombstoneLocked(key)
	return true, nil
}

// ApplyVertexCausalBarrierHLC replays an explicit replication Snapshot causal
// barrier. It removes state only when ts wins the same LWW/tombstone checks as
// a Put; a strictly-newer local value remains untouched. A successful apply
// never creates a vertex and retains the floor independently of TTL GC.
func (c *GraphCache[S, T]) ApplyVertexCausalBarrierHLC(key S, ts hlc.Timestamp) bool {
	applied, _ := c.applyVertexCausalBarrierHLC(key, ts, nil)
	return applied
}

func (c *GraphCache[S, T]) applyVertexCausalBarrierHLC(key S, ts hlc.Timestamp, readBefore func() (storedVertexBefore, error)) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.searchIndex != nil {
		c.searchCommitMu.Lock()
		defer c.searchCommitMu.Unlock()
	}
	state, coldClock, err := c.vertexReplayStateLocked(key, readBefore)
	if err != nil || state.transition(barrierWrite, ts, c.applicationTime()) != installBarrier {
		return false, err
	}
	c.applyVertexBarrierPreimageLocked(key, state.barrier)
	defer c.releaseVertexBarrierPreimageLocked()
	c.deleteVertexLocked(key)
	c.recordVertexCausalBarrierWithIdentityLocked(key, ts, coldClock)
	c.recordVertexHLCWithKnownClockLocked(key, hlc.Timestamp{}, coldClock)
	c.clearVertexTombstoneLocked(key)
	return true, nil
}

func (c *GraphCache[S, T]) applyVertexCausalBarrierLocked(key S, ts hlc.Timestamp) {
	c.deleteVertexLocked(key)
	c.recordVertexCausalBarrierLocked(key, ts)
	c.clearVertexHLCLocked(key)
}

// PutEdgeWithExpirationHLC is the LWW-aware sibling of PutEdgeWithExpiration
// used by the replication apply path. Returns applied=false when the stored
// edge's last accepted HLC is strictly newer than ts. A rejected Put is an
// exact no-op, including its endpoint vertices; accepted live Puts still
// auto-create endpoints as PutEdgeWithExpiration does.
func (c *GraphCache[S, T]) PutEdgeWithExpirationHLC(tail, head S, w float32, expiration time.Time, ts hlc.Timestamp) bool {
	return c.putEdgeWithExpirationHLC(tail, head, w, expiration, ts, false)
}

// PutEdgeDerivedAggregateWithExpirationHLC replays a trusted graph-only
// reset source imported from a folded backup. It retains that provenance for
// subsequent Snapshot relays without treating the aggregate as a new source.
func (c *GraphCache[S, T]) PutEdgeDerivedAggregateWithExpirationHLC(tail, head S, w float32, expiration time.Time, ts hlc.Timestamp) bool {
	return c.putEdgeWithExpirationHLC(tail, head, w, expiration, ts, true)
}

func (c *GraphCache[S, T]) putEdgeWithExpirationHLC(tail, head S, w float32, expiration time.Time, ts hlc.Timestamp, derivedAggregate bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkEdgeFloorProducerLocked(false) != nil {
		return false
	}
	if c.publicationGate != nil && c.storage != nil && c.storage.omitsPermanentIsolatedVertices {
		c.publicationGate.Lock()
		defer c.publicationGate.Unlock()
	}
	now := c.applicationTime()
	item := EdgeItem[S]{Tail: tail, Head: head, Weight: w, Expiration: expiration, DerivedAggregate: derivedAggregate}
	omitted, err := c.prepareOmittedEdgeEndpointsLocked([]EdgeItem[S]{item})
	if err != nil {
		return false
	}
	return c.applyEdgePutLocked(item, ts, now, nil, omitted, nil) != PutOutcomeSuperseded
}

func (c *GraphCache[S, T]) applyEdgePutLocked(item EdgeItem[S], ts hlc.Timestamp, now time.Time, revivals *EdgeEndpointRevivals[S], omitted omittedEdgeEndpoints[S], removals *AppliedEdgeRemovals[S]) PutOutcome {
	tail, head := item.Tail, item.Head
	key := EdgeKey[S]{Tail: tail, Head: head}
	before, ownsFloors, err := c.edgeWritePreimageLocked(key, removals)
	if err != nil {
		return PutOutcomeSuperseded
	}
	var state causalState
	if ownsFloors {
		state = before.state()
	} else {
		state = c.edgeCausalStateLocked(tail, head)
	}
	effect := state.transition(putWriteAt(item.Expiration, item.CausalBarrier, now), ts, now)
	after := before
	switch effect {
	case installPayload:
		if !c.putEdgeHLCModeLocked(tail, head, item.Weight, item.Expiration, ts, item.DerivedAggregate, item.NoEndpointCreation, now, revivals, omitted) {
			return PutOutcomeSuperseded
		}
		after.barrier = hlc.Timestamp{}
		if !ownsFloors {
			c.updateEdgeWatermarkUsageLocked(key, state.watermark, ts)
			c.clearEdgeCausalBarrierLocked(tail, head)
		}
		if removals != nil {
			delete(removals.byKey, key)
		}
	case installBarrier:
		if ownsFloors {
			if ts != (hlc.Timestamp{}) && !ts.Less(after.barrier) {
				after.barrier = ts
			}
			if c.resetEdgeBarrierBucketLocked(tail, head, ts, now) && removals != nil {
				removals.record(key)
			}
		} else if c.applyEdgeCausalBarrierLocked(tail, head, ts, now) && removals != nil {
			removals.record(key)
		}
	default:
		return effect.putOutcome()
	}
	if ownsFloors {
		after.tombstone = tombstoneEntry{}
		after = after.withBucket(c.edges.bucket(tail, head))
		c.applyEdgeCausalOverlayLocked(key, edgeCausalOverlay{before: before, after: after})
		c.recordAppliedEdgeCausalEditLocked(key, removals, after)
	} else {
		c.clearEdgeTombstoneLocked(tail, head)
	}
	return effect.putOutcome()
}

// ApplyEdgeCausalBarrierHLC is the explicit Snapshot replay seam for an
// accepted-expired PutEdge floor. It never creates endpoint vertices or an
// edge bucket and rejects a floor older than current live/retained state.
func (c *GraphCache[S, T]) ApplyEdgeCausalBarrierHLC(tail, head S, ts hlc.Timestamp) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.hasEdgeFloorReplayLocked() && c.storage.edgeFloorReplayStats.durableBase {
		accepted, _ := c.editDurableReplayEdgeFloorLocked(EdgeKey[S]{Tail: tail, Head: head}, ts, time.Time{}, c.applicationTime(), barrierWrite)
		return accepted
	}
	item := EdgeItem[S]{Tail: tail, Head: head, CausalBarrier: true}
	return c.applyEdgePutLocked(item, ts, c.applicationTime(), nil, nil, nil) == PutOutcomeExpired
}

func (c *GraphCache[S, T]) applyEdgeCausalBarrierLocked(tail, head S, ts hlc.Timestamp, now time.Time) (removed bool) {
	if c.edgeBarrierProjectionOmittedLocked() {
		return false
	}
	c.recordEdgeCausalBarrierLocked(tail, head, ts)
	key := EdgeKey[S]{Tail: tail, Head: head}
	before := c.edgeHasCausalStateLocked(key)
	removed = c.resetEdgeBarrierBucketLocked(tail, head, ts, now)
	c.updateEdgeCausalIdentityLocked(key, before, c.edgeHasCausalStateLocked(key))
	return removed
}

func (c *GraphCache[S, T]) resetEdgeBarrierBucketLocked(tail, head S, ts hlc.Timestamp, now time.Time) bool {
	return !c.edges.resetWithoutPutHLC(tail, head, ts, now) && c.removeEdgeBucketLocked(tail, head) != nil
}

func (c *GraphCache[S, T]) vertexCausalStateLocked(key S) causalState {
	state := causalState{watermark: c.vertexHLC[key], barrier: c.vertexBarrierForApplyLocked(key), tombstone: c.vertexTombstones[key]}
	if c.storage != nil && c.storage.vertexFloorReplay != nil {
		floor, _ := c.vertexTombstoneFromReplayLocked(key)
		state.tombstone = tombstoneEntry{ts: floor.HLC, expiration: floor.Expiration}
	}
	return state
}

func (c *GraphCache[S, T]) vertexWriteAllowedLockedAt(key S, ts hlc.Timestamp, now time.Time) bool {
	return c.vertexCausalStateLocked(key).transition(deleteWrite, ts, now) == installDelete
}

func (c *GraphCache[S, T]) recordVertexHLCLocked(key S, ts hlc.Timestamp) {
	c.recordVertexHLCWithKnownClockLocked(key, ts, false)
}

func (c *GraphCache[S, T]) recordVertexHLCWithKnownClockLocked(key S, ts hlc.Timestamp, wasClocked bool) {
	if !wasClocked {
		_, wasClocked = c.vertexHLC[key]
	}
	clocked := ts != (hlc.Timestamp{})
	if clocked {
		if c.vertexHLC == nil {
			c.vertexHLC = make(map[S]hlc.Timestamp)
		}
		c.vertexHLC[key] = ts
	} else {
		delete(c.vertexHLC, key)
	}
	if wasClocked != clocked && !c.vertexHasFloorsLocked(key) {
		c.updateVertexCausalIdentityLocked(key, wasClocked, clocked)
	}
}

func (c *GraphCache[S, T]) clearVertexHLCLocked(key S) {
	c.recordVertexHLCLocked(key, hlc.Timestamp{})
}

// recordVertexCausalBarrierLocked retains the greatest accepted dead-on-arrival
// Put HLC for key. The barrier is intentionally independent of vertexHLC: the
// latter tracks live replicated values and is swept with the live set, while a
// delete-like overwrite must remain authoritative after GC.
func (c *GraphCache[S, T]) recordVertexCausalBarrierLocked(key S, ts hlc.Timestamp) {
	c.recordVertexCausalBarrierWithIdentityLocked(key, ts, false)
}

func (c *GraphCache[S, T]) recordVertexCausalBarrierWithIdentityLocked(key S, ts hlc.Timestamp, knownIdentity bool) {
	if c.installVertexCausalBarrierLocked(key, ts, knownIdentity) {
		c.trackVertexBarrierEditLocked(key, ts)
	}
}

func (c *GraphCache[S, T]) installVertexCausalBarrierLocked(key S, ts hlc.Timestamp, knownIdentity bool) bool {
	if ts == (hlc.Timestamp{}) {
		return false
	}
	existing := c.vertexBarrierForApplyLocked(key)
	present := existing != (hlc.Timestamp{})
	if present && !existing.Less(ts) {
		return false
	}
	before := knownIdentity || present || c.vertexHasCausalStateLocked(key)
	if c.storage.tracksReplayVertexBarriers() {
		if !c.storeReplayedVertexBarrierLocked(key, ts) {
			return false
		}
	} else if c.storage.readsSettledVertexBarriers() {
		if c.applyingVertexBarrier.known && c.applyingVertexBarrier.key == key {
			c.applyingVertexBarrier.stamp = ts
		}
	} else {
		if c.vertexCausalBarriers == nil {
			c.vertexCausalBarriers = make(map[S]hlc.Timestamp)
		}
		c.vertexCausalBarriers[key] = ts
	}
	if !present {
		c.vertexBarrierCount++
	}
	c.updateVertexCausalIdentityLocked(key, before, true)
	return true
}

func (c *GraphCache[S, T]) clearVertexCausalBarrierLocked(key S) {
	if c.vertexBarrierForApplyLocked(key) == (hlc.Timestamp{}) {
		return
	}
	if c.storage.tracksReplayVertexBarriers() {
		if !c.storeReplayedVertexBarrierLocked(key, hlc.Timestamp{}) {
			return
		}
	} else if c.storage.readsSettledVertexBarriers() {
		if c.applyingVertexBarrier.known && c.applyingVertexBarrier.key == key {
			c.applyingVertexBarrier.stamp = hlc.Timestamp{}
		}
	} else {
		delete(c.vertexCausalBarriers, key)
		if len(c.vertexCausalBarriers) == 0 {
			c.vertexCausalBarriers = nil
		}
	}
	c.vertexBarrierCount--
	c.trackVertexBarrierEditLocked(key, hlc.Timestamp{})
	c.updateVertexCausalIdentityLocked(key, true, c.vertexHasCausalStateLocked(key))
}

func (c *GraphCache[S, T]) clearVertexTombstoneLocked(key S) {
	c.clearVertexTombstoneWithRetainedClockLocked(key, false)
}

func (c *GraphCache[S, T]) clearVertexTombstoneWithRetainedClockLocked(key S, retainedClock bool) {
	_, clocked := c.vertexHLC[key]
	hasBarrier := c.vertexBarrierForApplyLocked(key) != (hlc.Timestamp{})
	deadline, present := c.vertexTombstoneDeadlineLocked(key)
	if present {
		c.clearVertexTombstoneProjectionFromPreimageLocked(key, deadline)
		c.updateVertexCausalIdentityLocked(key, true, retainedClock || clocked || hasBarrier)
		c.trackVertexTombstoneEditLocked(key, deadline, tombstoneEntry{})
	}
}

func (c *GraphCache[S, T]) edgeCausalStateLocked(tail, head S) causalState {
	key := EdgeKey[S]{Tail: tail, Head: head}
	if c.hasEdgeFloorReplayLocked() {
		before, err := c.replayedEdgePreimageLocked(key)
		if err != nil {
			return causalState{unavailable: true}
		}
		return before.state()
	}
	stamp, present := c.edges.lastPutHLC(tail, head)
	barrier, available := c.edgeBarrierForCausalStateLocked(key)
	if !available {
		return causalState{unavailable: true}
	}
	tombstone, _ := c.edgeTombstoneLocked(key)
	return causalState{watermark: stamp, hasWatermark: present, barrier: barrier, tombstone: tombstone}
}

func (c *GraphCache[S, T]) edgeAddEffectLocked(tail, head S, id ContribID, ts hlc.Timestamp, now time.Time) causalEffect {
	return c.edgeAddEffectFromStateLocked(EdgeKey[S]{Tail: tail, Head: head}, id, ts, now,
		c.edgeCausalStateLocked(tail, head))
}

func (c *GraphCache[S, T]) edgeAddEffectFromStateLocked(key EdgeKey[S], id ContribID, ts hlc.Timestamp, now time.Time, state causalState) causalEffect {
	if !id.IsZero() {
		var err error
		state.contribution, _, err = c.appliedContributionTombstoneLocked(EdgeContributionKey[S]{Tail: key.Tail, Head: key.Head, ContribID: id})
		if err != nil {
			return supersededWrite
		}
	}
	return state.transition(addWrite, ts, now)
}

func (c *GraphCache[S, T]) edgeWriteAllowedLockedAt(op causalWrite, tail, head S, ts hlc.Timestamp, now time.Time) bool {
	return c.edgeCausalStateLocked(tail, head).transition(op, ts, now) != supersededWrite
}

func (c *GraphCache[S, T]) recordEdgeCausalBarrierLocked(tail, head S, ts hlc.Timestamp) {
	key := EdgeKey[S]{Tail: tail, Head: head}
	if c.setEdgeCausalBarrierLocked(key, ts) {
		_, tombstoned := c.edgeTombstoneLocked(key)
		stamp, _ := c.edges.lastPutHLC(tail, head)
		c.updateEdgeCausalIdentityLocked(key, tombstoned || stamp != (hlc.Timestamp{}), true)
	}
}

// setEdgeCausalBarrierLocked inserts or advances the barrier and reports a
// newly retained floor. Bucket reclamation transfers an already counted HLC
// here without consulting the Edge cache while its write lock is held.
func (c *GraphCache[S, T]) setEdgeCausalBarrierLocked(key EdgeKey[S], ts hlc.Timestamp) bool {
	if ts == (hlc.Timestamp{}) || c.edgeBarrierProjectionOmittedLocked() {
		return false
	}
	existing, found := c.edgeCausalBarriers[key]
	if found && ts.Less(existing) {
		return false
	}
	if ts != existing && c.storage != nil && c.storage.edgeFloorReplay != nil {
		before := c.residentEdgeFloorsLocked(key)
		after := before
		after.Barrier = ts
		if !c.storeReplayedEdgeFloorsLocked(key, before, after) {
			return false
		}
	}
	if c.edgeCausalBarriers == nil {
		c.edgeCausalBarriers = make(map[EdgeKey[S]]hlc.Timestamp)
	}
	if ts != existing && c.storage != nil {
		// This compatibility writer has no original WAL owner. Keep its
		// unacknowledged effects in the same projection as its readers.
		c.storage.readsSettledEdgeBarrierPoints = false
	}
	c.edgeCausalBarriers[key] = ts
	return !found
}

func (c *GraphCache[S, T]) clearEdgeCausalBarrierLocked(tail, head S) {
	if c.edgeBarrierProjectionOmittedLocked() {
		return
	}
	key := EdgeKey[S]{Tail: tail, Head: head}
	if _, found := c.edgeCausalBarriers[key]; !found {
		return
	}
	if c.storage != nil && c.storage.edgeFloorReplay != nil {
		before := c.residentEdgeFloorsLocked(key)
		after := before
		after.Barrier = hlc.Timestamp{}
		if !c.storeReplayedEdgeFloorsLocked(key, before, after) {
			return
		}
	}
	if c.storage != nil {
		c.storage.readsSettledEdgeBarrierPoints = false
	}
	delete(c.edgeCausalBarriers, key)
	if len(c.edgeCausalBarriers) == 0 {
		c.edgeCausalBarriers = nil
	}
	c.updateEdgeCausalIdentityLocked(key, true, c.edgeHasCausalStateLocked(key))
}

func (c *GraphCache[S, T]) clearEdgeTombstoneLocked(tail, head S) {
	key := EdgeKey[S]{Tail: tail, Head: head}
	previous, found := c.edgeTombstoneLocked(key)
	if !found {
		return
	}
	if c.storage != nil && c.storage.edgeFloorReplay != nil {
		before := c.residentEdgeFloorsLocked(key)
		after := before
		after.Tombstone = graphstore.Floor{}
		if !c.storeReplayedEdgeFloorsLocked(key, before, after) {
			return
		}
	}
	c.removeEdgeTombstoneProjectionLocked(key, previous.expiration)
}

func (c *GraphCache[S, T]) removeEdgeTombstoneProjectionLocked(key EdgeKey[S], expiration time.Time) {
	c.edgeTombstoneDeadlines.remove(key)
	c.accountEdgeTombstoneDeadlineLocked(key, expiration, time.Time{})
	c.updateEdgeCausalIdentityLocked(key, true, c.edgeHasCausalStateLocked(key))
}
