package graphcache

import (
	"context"
	"errors"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
)

// tombstoneEntry records a deletion's causal HLC and the wall-clock instant
// at which the tombstone itself expires and can be reaped. The HLC is the
// one stamped by the originating Delete RPC. Local Deletes compute expiration
// as now+TombstoneTTL and carry that same absolute deadline in the sequenced
// Mutation. Subscribe and Snapshot replay preserve the origin's expiration
// instead of renewing the window. Peers may still reap at slightly different
// times because their wall clocks differ. LWW uses the HLC while a floor lives.
//
// Tombstones are intentionally kept outside the vertex / edge maps so
// reads never accidentally surface a deleted key as "present". The
// post-#183 invariant is: a key is visible iff it is in the live cache
// AND there is no live tombstone whose HLC is >= the live entry's HLC.
// Because Delete*HLC atomically removes the live entry under the same
// write lock that stamps the tombstone, point reads do not need to
// consult the tombstone store — only the replication apply path does.
type tombstoneEntry struct {
	ts         hlc.Timestamp
	expiration time.Time
}

// Keep the earlier absolute expiration on equal-HLC replay.
func (c *GraphCache[S, T]) setVertexTombstoneWithIdentityLocked(key S, ts hlc.Timestamp, expiration time.Time, before graphstore.Floor, knownIdentity bool) {
	previous := c.vertexTombstoneBeforeApplyLocked(key, before)
	retained, accepted := previous.replace(ts, expiration)
	if !accepted {
		return
	}
	c.applyVertexTombstoneWithPreimageLocked(key, previous, retained, knownIdentity)
	if !previous.matchesFloor(retained.floor()) {
		c.trackVertexTombstoneEditLocked(key, previous.expiration, retained)
	}
}

func (c *GraphCache[S, T]) applyVertexTombstoneWithPreimageLocked(key S, previous, retained tombstoneEntry, knownIdentity bool) {
	_, clocked := c.vertexHLC[key]
	before := knownIdentity || previous.ts != (hlc.Timestamp{}) || clocked || c.vertexBarrierForApplyLocked(key) != (hlc.Timestamp{})
	c.setVertexTombstoneProjectionFromPreimageLocked(key, previous.expiration, retained)
	c.updateVertexCausalIdentityLocked(key, before, true)
}

// Recovery uses this projection path for already committed tombstone rows.
func (c *GraphCache[S, T]) installVertexTombstoneLocked(key S, retained tombstoneEntry, knownIdentity bool) {
	before := knownIdentity || c.vertexHasCausalStateLocked(key)
	c.setVertexTombstoneProjectionLocked(key, retained)
	c.updateVertexCausalIdentityLocked(key, before, true)
}

// edgeTombstoneLocked looks up the HLC and deadline from one applied entry.
func (c *GraphCache[S, T]) edgeTombstoneLocked(key EdgeKey[S]) (tombstoneEntry, bool) {
	entry, present := c.edgeTombstoneDeadlines.lookup(key)
	return tombstoneEntry{ts: entry.value, expiration: entry.deadline}, present
}

// setEdgeTombstoneLocked records the latest retained Delete for an Edge.
func (c *GraphCache[S, T]) setEdgeTombstoneLocked(tail, head S, ts hlc.Timestamp, expiration time.Time) {
	key := EdgeKey[S]{Tail: tail, Head: head}
	previous, found := c.edgeTombstoneLocked(key)
	retained, ok := previous.replace(ts, expiration)
	if !ok {
		return
	}
	if !previous.matchesFloor(retained.floor()) && c.storage != nil && c.storage.edgeFloorReplay != nil {
		before := c.residentEdgeFloorsLocked(key)
		after := before
		after.Tombstone = retained.floor()
		if !c.storeReplayedEdgeFloorsLocked(key, before, after) {
			return
		}
	}
	before := found || c.edgeHasCausalStateLocked(key)
	c.edgeTombstoneDeadlines.upsert(key, retained.expiration, retained.ts)
	c.accountEdgeTombstoneDeadlineLocked(key, previous.expiration, retained.expiration)
	c.updateEdgeCausalIdentityLocked(key, before, true)
}

// ApplySnapshotVertexTombstoneHLC restores a Delete floor with its original
// D4 deadline. Expired frames still count toward Snapshot framing, but must
// not recreate a floor or extend its retention on the receiver. Like
// Subscribe-applied Deletes, it is exempt from local causal admission limits.
func (c *GraphCache[S, T]) ApplySnapshotVertexTombstoneHLC(key S, ts hlc.Timestamp, expiration time.Time) {
	_ = c.applySnapshotVertexTombstoneHLC(key, ts, expiration, nil)
}

func (c *GraphCache[S, T]) applySnapshotVertexTombstoneHLC(key S, ts hlc.Timestamp, expiration time.Time, readBefore func() (storedVertexBefore, error)) error {
	if !time.Now().Before(expiration) {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.searchIndex != nil {
		c.searchCommitMu.Lock()
		defer c.searchCommitMu.Unlock()
	}
	state, coldClock, err := c.vertexReplayStateLocked(key, readBefore)
	if err != nil || state.transition(deleteWrite, ts, c.applicationTime()) != installDelete {
		return err
	}
	c.applyVertexBarrierPreimageLocked(key, state.barrier)
	defer c.releaseVertexBarrierPreimageLocked()
	c.deleteVertexLocked(key)
	c.recordVertexDeleteFloorsLocked(key, ts, expiration, state.tombstone.floor(), coldClock)
	return nil
}

// ApplySnapshotEdgeTombstoneHLC is the edge counterpart. Like other remote
// replication apply paths, snapshot replay is exempt from local admission
// limits so replicas cannot silently diverge under different local budgets.
func (c *GraphCache[S, T]) ApplySnapshotEdgeTombstoneHLC(tail, head S, ts hlc.Timestamp, expiration time.Time) {
	if !time.Now().Before(expiration) {
		return
	}
	c.DeleteEdgeHLC(tail, head, ts, expiration)
}

// DeleteVertexHLC removes the vertex and stamps a tombstone so a late
// Put*/Add* with an HLC strictly older than ts is rejected for the
// duration of expiration. Returns whether the vertex was present at
// call time. Edges of the vertex are NOT tombstoned by this call — they
// are still GC'd via the dangling sweep when their endpoints disappear,
// but a late AddEdge that re-creates an endpoint can still reappear.
// Callers that need full subgraph fencing should pair this with
// DeleteEdgesHLC for the relevant (tail, head) pairs.
func (c *GraphCache[S, T]) DeleteVertexHLC(key S, ts hlc.Timestamp, expiration time.Time) bool {
	return c.DeleteVerticesHLC([]S{key}, ts, expiration) != 0
}

// DeleteVerticesHLC is the batch sibling of DeleteVertexHLC. Every key
// receives a tombstone, including ones not present in the live cache —
// this is intentional so a Delete-before-Add race is still resolved by
// LWW once the (out-of-order) Add arrives.
func (c *GraphCache[S, T]) DeleteVerticesHLC(keys []S, ts hlc.Timestamp, expiration time.Time) int {
	n, _, _ := c.deleteVerticesHLC(keys, ts, expiration, false, false, false, nil)
	return n
}

// DeleteVerticesHLCChecked is the locally-originated sibling of
// DeleteVerticesHLC. A causal-metadata budget overflow leaves graph and
// causal state unchanged.
func (c *GraphCache[S, T]) DeleteVerticesHLCChecked(keys []S, ts hlc.Timestamp, expiration time.Time) (int, error) {
	n, _, err := c.deleteVerticesHLC(keys, ts, expiration, true, false, false, nil)
	return n, err
}

// DeleteVerticesHLCDecisions returns both the public Existed observation and
// the causally accepted request indexes without enforcing the local-origin
// metadata budget. Replication uses this path because an already-committed
// remote mutation must converge even when it takes the receiver over its
// local admission limit.
func (c *GraphCache[S, T]) DeleteVerticesHLCDecisions(keys []S, ts hlc.Timestamp, expiration time.Time) DeleteOutcomes {
	_, outcomes, _ := c.deleteVerticesHLC(keys, ts, expiration, false, false, true, nil)
	return outcomes
}

// DeleteVerticesHLCDecisionsChecked returns causal acceptance and public Existed
// observations under one graph lock. A missing key can accept a tombstone.
// Duplicate request positions remain distinct and ordered.
func (c *GraphCache[S, T]) DeleteVerticesHLCDecisionsChecked(keys []S, ts hlc.Timestamp, expiration time.Time) (DeleteOutcomes, error) {
	_, outcomes, err := c.deleteVerticesHLC(keys, ts, expiration, true, false, true, nil)
	return outcomes, err
}

func (c *GraphCache[S, T]) deleteVerticesHLC(keys []S, ts hlc.Timestamp, expiration time.Time, strict, deferSearchRecovery, withOutcomes bool, readBefore vertexPreimageReader[S]) (int, DeleteOutcomes, error) {
	if len(keys) == 0 {
		if withOutcomes {
			return 0, DeleteOutcomes{}, nil
		}
		return 0, nil, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.searchIndex != nil {
		c.searchCommitMu.Lock()
		defer c.searchCommitMu.Unlock()
	}
	before, err := readBefore.read()
	if readBefore == nil && c.storage != nil {
		before, err = c.appliedVertexPreimagesLocked(context.Background(), keys)
	}
	if err != nil {
		return 0, nil, err
	}
	// DeleteMany batches the vertex-index maintenance into one pass (#738);
	// Tombstones still go on EVERY accepted key (including absent ones) so
	// a Delete-before-Add race is resolved by LWW once the Add arrives.
	var accepted []S
	var acceptedIndexes []int
	var outcomes DeleteOutcomes
	if before != nil {
		outcomes, acceptedIndexes = c.planExactVertexDeleteLocked(keys, ts, before, false, c.applicationTime())
		accepted = vertexKeysAtIndexes(keys, acceptedIndexes)
	} else {
		accepted = make([]S, 0, len(keys))
		if withOutcomes {
			acceptedIndexes = make([]int, 0, len(keys))
		}
		now := c.applicationTime()
		for i, k := range keys {
			if c.vertexWriteAllowedLockedAt(k, ts, now) {
				accepted = append(accepted, k)
				if withOutcomes {
					acceptedIndexes = append(acceptedIndexes, i)
				}
			}
		}
	}
	if strict && ts != (hlc.Timestamp{}) {
		if err := c.checkVertexCausalCapacityLocked(accepted, before); err != nil {
			return 0, nil, err
		}
	}
	var n int
	if before != nil {
		c.deleteVerticesLocked(accepted, false)
		for _, existed := range outcomes {
			if existed.Existed {
				n++
			}
		}
	} else if withOutcomes {
		outcomes = make(DeleteOutcomes, len(keys))
		var acceptedOutcomes DeleteOutcomes
		n, acceptedOutcomes = c.deleteVerticesLocked(accepted, true)
		for i, exists := range acceptedOutcomes {
			outcomes[acceptedIndexes[i]] = exists
		}
	} else {
		n, _ = c.deleteVerticesLocked(accepted, false)
	}
	for _, key := range accepted {
		c.applyVertexBarrierPreimageLocked(key, before[key].barrier.HLC)
		c.recordVertexDeleteFloorsLocked(key, ts, expiration, before[key].tombstone, takeStoredVertexClock(before, key))
		c.releaseVertexBarrierPreimageLocked()
	}
	if !deferSearchRecovery {
		c.rebuildIncompleteSearchLocked()
	}
	return n, outcomes, nil
}

func (c *GraphCache[S, T]) recordVertexDeleteFloorsLocked(key S, ts hlc.Timestamp, expiration time.Time, before graphstore.Floor, coldClock bool) {
	c.setVertexTombstoneWithIdentityLocked(key, ts, expiration, before, coldClock)
	if coldClock {
		// Admission already compared this exact old clock to ts.
		c.recordVertexHLCWithKnownClockLocked(key, hlc.Timestamp{}, true)
	} else if live, ok := c.vertexHLC[key]; ok && !ts.Less(live) {
		c.clearVertexHLCLocked(key)
	}
	if barrier := c.vertexBarrierForApplyLocked(key); barrier != (hlc.Timestamp{}) && !ts.Less(barrier) {
		c.clearVertexCausalBarrierLocked(key)
	}
}

// DeleteEdgeHLC removes the (tail, head) edge and stamps a tombstone.
// See DeleteVertexHLC for the late-replay rationale.
func (c *GraphCache[S, T]) DeleteEdgeHLC(tail, head S, ts hlc.Timestamp, expiration time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.hasEdgeFloorReplayLocked() && c.storage.edgeFloorReplayStats.durableBase {
		_, existed := c.editDurableReplayEdgeFloorLocked(EdgeKey[S]{Tail: tail, Head: head}, ts, expiration, c.applicationTime(), deleteWrite)
		return existed
	}
	if c.checkEdgeFloorProducerLocked(false) != nil {
		return false
	}
	now := c.applicationTime()
	key := EdgeKey[S]{Tail: tail, Head: head}
	if c.hasEdgeFloorReplayLocked() {
		before, err := c.replayedEdgePreimageLocked(key)
		if err != nil || before.state().transition(deleteWrite, ts, now) != installDelete {
			return false
		}
		existed, _ := c.applyOwnedEdgeDeleteLocked(key, before, ts, expiration, now, nil)
		return existed
	}
	if !c.edgeWriteAllowedLockedAt(deleteWrite, tail, head, ts, now) {
		return false
	}
	existed, _, _ := c.applyEdgeDeleteLocked(key, ts, expiration, now, nil)
	return existed
}

// DeleteEdgesHLC is the batch sibling of DeleteEdgeHLC.
func (c *GraphCache[S, T]) DeleteEdgesHLC(keys []EdgeKey[S], ts hlc.Timestamp, expiration time.Time) int {
	n, _, _ := c.deleteEdgesHLC(context.Background(), keys, ts, expiration, false, false, nil)
	return n
}

// DeleteEdgesHLCChecked is the locally-originated sibling of DeleteEdgesHLC.
// It reserves every newly-retained edge identity before deleting any edge.
func (c *GraphCache[S, T]) DeleteEdgesHLCChecked(keys []EdgeKey[S], ts hlc.Timestamp, expiration time.Time) (int, error) {
	n, _, err := c.deleteEdgesHLC(context.Background(), keys, ts, expiration, true, false, nil)
	return n, err
}

// DeleteEdgesHLCDecisions is the replication-safe, non-strict sibling of
// DeleteEdgesHLCDecisionsChecked.
func (c *GraphCache[S, T]) DeleteEdgesHLCDecisions(keys []EdgeKey[S], ts hlc.Timestamp, expiration time.Time) DeleteOutcomes {
	_, outcomes, _ := c.deleteEdgesHLC(context.Background(), keys, ts, expiration, false, true, nil)
	return outcomes
}

// DeleteEdgesHLCDecisionsChecked is the edge sibling of
// DeleteVerticesHLCDecisionsChecked. Each input retains its acceptance and Existed bits.
func (c *GraphCache[S, T]) DeleteEdgesHLCDecisionsChecked(keys []EdgeKey[S], ts hlc.Timestamp, expiration time.Time) (DeleteOutcomes, error) {
	_, outcomes, err := c.deleteEdgesHLC(context.Background(), keys, ts, expiration, true, true, nil)
	return outcomes, err
}

// DeleteEdgesCapturingRemovals records the exact terminal buckets removed
// by this graph-first Delete. A zero deadline selects the existing floor-free
// Delete semantics, which do not compare HLC or install a D4 floor.
func (c *GraphCache[S, T]) DeleteEdgesCapturingRemovals(ctx context.Context, keys []EdgeKey[S], ts hlc.Timestamp, expiration time.Time, strict bool) (DeleteOutcomes, AppliedEdgeRemovals[S], error) {
	removals := EdgeWritesWithoutRemovals[S]()
	removals.floorOwner = &edgeFloorPublication{}
	if expiration.IsZero() {
		_, outcomes, err := c.deleteEdges(ctx, keys, true, &removals)
		return outcomes, removals, err
	}
	_, outcomes, err := c.deleteEdgesHLC(ctx, keys, ts, expiration, strict, true, &removals)
	return outcomes, removals, err
}

func (c *GraphCache[S, T]) deleteEdgesHLC(ctx context.Context, keys []EdgeKey[S], ts hlc.Timestamp, expiration time.Time, strict, withOutcomes bool, removals *AppliedEdgeRemovals[S]) (int, DeleteOutcomes, error) {
	if len(keys) == 0 {
		if withOutcomes {
			return 0, DeleteOutcomes{}, nil
		}
		return 0, nil, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.checkEdgeFloorProducerLocked(removals != nil); err != nil {
		return 0, nil, err
	}
	now := c.applicationTime()
	if err := c.prepareAppliedEdgeCausalEditsLocked(ctx, keys, removals); err != nil {
		return 0, nil, err
	}
	accepted := make([]EdgeKey[S], 0, len(keys))
	var acceptedIndexes []int
	if withOutcomes {
		acceptedIndexes = make([]int, 0, len(keys))
	}
	for i, k := range keys {
		if c.edgeAdmissionStateLocked(k, removals).transition(deleteWrite, ts, now) == installDelete {
			accepted = append(accepted, k)
			if withOutcomes {
				acceptedIndexes = append(acceptedIndexes, i)
			}
		}
	}
	if strict && ts != (hlc.Timestamp{}) {
		if err := c.checkEdgeCausalCapacityOnCutLocked(accepted, removals); err != nil {
			return 0, nil, err
		}
	}
	n := 0
	var outcomes DeleteOutcomes
	if withOutcomes {
		outcomes = make(DeleteOutcomes, len(keys))
	}
	for i, k := range accepted {
		existed, removed, err := c.applyEdgeDeleteLocked(k, ts, expiration, now, removals)
		if err != nil {
			return n, outcomes, err
		}
		if removed && removals != nil {
			removals.record(k)
		}
		if existed {
			n++
		}
		if withOutcomes {
			outcomes[acceptedIndexes[i]] = DeleteOutcome{Accepted: true, Existed: existed}
		}
	}
	return n, outcomes, nil
}

func (c *GraphCache[S, T]) applyEdgeDeleteLocked(key EdgeKey[S], ts hlc.Timestamp, expiration, now time.Time, owner *AppliedEdgeRemovals[S]) (existed, removed bool, err error) {
	if before, owned, err := c.edgeWritePreimageLocked(key, owner); err != nil {
		return false, false, err
	} else if owned {
		existed, removed = c.applyOwnedEdgeDeleteLocked(key, before, ts, expiration, now, owner)
		return existed, removed, c.StorageError()
	}
	tail, head := key.Tail, key.Head
	bucket := c.edges.bucket(tail, head)
	c.setEdgeTombstoneLocked(tail, head, ts, expiration)
	if bucket != nil {
		before := c.edgeHasCausalStateLocked(key)
		removed = c.resetEdgeDeleteBucketLocked(key, bucket, ts, now)
		c.updateEdgeCausalIdentityLocked(key, before, c.edgeHasCausalStateLocked(key))
	}
	if barrier, ok := c.edgeCausalBarriers[key]; ok && !ts.Less(barrier) {
		c.clearEdgeCausalBarrierLocked(tail, head)
	}
	return bucket != nil, removed, nil
}

func (c *GraphCache[S, T]) applyOwnedEdgeDeleteLocked(key EdgeKey[S], before edgeCausalPreimage, ts hlc.Timestamp,
	expiration, now time.Time, owner *AppliedEdgeRemovals[S],
) (existed, removed bool) {
	bucket := c.edges.bucket(key.Tail, key.Head)
	removed = c.resetEdgeDeleteBucketLocked(key, bucket, ts, now)
	if removed {
		bucket = nil
	}
	after := before.afterDelete(bucket, ts, expiration)
	c.applyEdgeCausalOverlayLocked(key, edgeCausalOverlay{before: before, after: after})
	c.recordAppliedEdgeCausalEditLocked(key, owner, after)
	return before.present, removed
}

func (c *GraphCache[S, T]) resetEdgeDeleteBucketLocked(key EdgeKey[S], bucket *weight, ts hlc.Timestamp, now time.Time) bool {
	return bucket != nil && !bucket.resetDeleteHLC(ts, now, c.edges.edgeReader(key.Tail, key.Head).load) &&
		c.removeEdgeBucketLocked(key.Tail, key.Head) != nil
}

// DeleteByPrefixHLC is the tombstone-aware sibling of DeleteByPrefix:
// every vertex whose projected key matches prefix receives a tombstone
// stamped at ts/expiration. Returns the number of vertices actually
// deleted (matching DeleteByPrefix). limit==0 means unlimited.
func (c *GraphCache[S, T]) DeleteByPrefixHLC(ctx context.Context, prefix string, limit uint32, ts hlc.Timestamp, expiration time.Time) (int, error) {
	keys, err := c.deleteByPrefixHLC(ctx, prefix, limit, ts, expiration, false, nil, false)
	return len(keys), err
}

// DeleteByPrefixHLCChecked is the locally-originated sibling of
// DeleteByPrefixHLC. Its full victim set is admitted atomically.
func (c *GraphCache[S, T]) DeleteByPrefixHLCChecked(ctx context.Context, prefix string, limit uint32, ts hlc.Timestamp, expiration time.Time) (int, error) {
	keys, err := c.DeleteByPrefixHLCCheckedKeys(ctx, prefix, limit, ts, expiration)
	return len(keys), err
}

// DeleteByPrefixHLCCheckedKeys returns the exact victim keys committed by the
// local prefix mutation. Replication origins use this set to
// log an exact DeleteVertices operation; replaying the broad prefix would let
// a peer delete identities that the origin's limit or causal budget did not
// commit.
func (c *GraphCache[S, T]) DeleteByPrefixHLCCheckedKeys(ctx context.Context, prefix string, limit uint32, ts hlc.Timestamp, expiration time.Time) ([]S, error) {
	return c.deleteByPrefixHLC(ctx, prefix, limit, ts, expiration, true, nil, false)
}

// DeleteByPrefixHLCCheckedKeysWithPreflight checks causal capacity, then
// preflights the exact causally accepted victims before deleting them under
// the same cache lock. preflight must not call back into GraphCache.
func (c *GraphCache[S, T]) DeleteByPrefixHLCCheckedKeysWithPreflight(ctx context.Context, prefix string, limit uint32, ts hlc.Timestamp, expiration time.Time, preflight func([]S) error) ([]S, error) {
	if preflight == nil {
		return nil, errors.New("HLC prefix delete requires a preflight callback")
	}
	return c.deleteByPrefixHLC(ctx, prefix, limit, ts, expiration, true, preflight, false)
}

func (c *GraphCache[S, T]) deleteByPrefixHLC(ctx context.Context, prefix string, limit uint32, ts hlc.Timestamp, expiration time.Time, strict bool, preflight func([]S) error, stored bool) ([]S, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.prefixKeys == nil {
		if preflight != nil {
			return nil, ctx.Err()
		}
		return nil, nil
	}
	useStorage := c.storedPrefixDeleteEnabledLocked(stored)
	var victims, accepted []S
	var before map[S]storedVertexBefore
	var storedPlan storedPrefixDeletePlan[S]
	var hadVictims bool
	if useStorage {
		var err error
		storedPlan, err = c.storedPrefixDeleteVictimsLocked(ctx, prefix, uint64(limit), &ts)
		if err != nil {
			return nil, err
		}
		accepted, hadVictims = storedPlan.keys, storedPlan.hadCandidates
	} else {
		victims = c.cachedPrefixDeleteVictimsLocked(ctx, prefix, uint64(limit))
		hadVictims = len(victims) != 0
		if err := c.StorageError(); err != nil {
			return nil, err
		}
		var err error
		before, err = c.appliedVertexPreimagesLocked(ctx, victims)
		if err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.searchIndex != nil && hadVictims {
		c.searchCommitMu.Lock()
		defer c.searchCommitMu.Unlock()
	}
	if !useStorage {
		accepted = victims[:0]
		now := c.applicationTime()
		for _, k := range victims {
			if c.vertexStateAtCut(k, before).transition(deleteWrite, ts, now) == installDelete {
				accepted = append(accepted, k)
			}
		}
	}
	if strict && ts != (hlc.Timestamp{}) {
		var err error
		if useStorage {
			err = c.checkVertexCausalIdentityGrowthLocked(storedPlan.newIdentities)
		} else {
			err = c.checkVertexCausalCapacityLocked(accepted, before)
		}
		if err != nil {
			return nil, err
		}
	}
	if preflight != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if len(accepted) > 0 {
			if err := preflight(accepted); err != nil {
				return nil, err
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	var plan *storedPrefixDeletePlan[S]
	if useStorage {
		plan = &storedPlan
	}
	c.applyCausalPrefixDeleteLocked(accepted, ts, expiration, before, plan)
	return accepted, nil
}

func (c *GraphCache[S, T]) applyCausalPrefixDeleteLocked(accepted []S, ts hlc.Timestamp, expiration time.Time, before map[S]storedVertexBefore, plan *storedPrefixDeletePlan[S]) {
	c.deleteVerticesLocked(accepted, false)
	for i, key := range accepted {
		coldClock := before[key].coldClocked
		barrier := before[key].barrier.HLC
		tombstone := before[key].tombstone
		if plan != nil {
			coldClock = plan.coldClocked[i]
			barrier = plan.barriers[key]
			tombstone = plan.tombstones[key]
		}
		c.applyVertexBarrierPreimageLocked(key, barrier)
		c.recordVertexDeleteFloorsLocked(key, ts, expiration, tombstone, coldClock)
		c.releaseVertexBarrierPreimageLocked()
	}
	c.rebuildIncompleteSearchLocked()
}

// sweepExpiredTombstonesLocked drops tombstones whose expiration has
// passed. Invoked from flush() so reaping rides on the existing GC tick
// rather than introducing a separate timer. Caller must hold c.mu.Lock.
func (c *GraphCache[S, T]) sweepExpiredTombstonesLocked(now time.Time) {
	// Storage GC clears a Vertex tombstone only after the durable writer
	// checks whether the same identity still has an acknowledged clock.
	if c.storage == nil {
		for k, t := range c.vertexTombstones {
			if !t.expiration.IsZero() && !now.Before(t.expiration) {
				c.clearVertexTombstoneLocked(k)
			}
		}
	}
	for c.edgeTombstoneDeadlines.Len() > 0 {
		first := c.edgeTombstoneDeadlines.entries[0]
		if first.deadline.IsZero() || now.Before(first.deadline) {
			break
		}
		if c.storage != nil {
			c.storage.pending.floors = append(c.storage.pending.floors, graphstore.FloorKey[S]{
				Kind: graphstore.EdgeTombstone, Tail: first.key.Tail, Head: first.key.Head,
			})
		}
		c.clearEdgeTombstoneLocked(first.key.Tail, first.key.Head)
		if c.StorageError() != nil {
			return
		}
	}
	// A serving Contribution floor belongs to the checked physical expiry
	// writer. The heap contains only unpublished overlays in that mode.
	if !c.durableContributionTombstones.active {
		for c.edgeContributionTombstones.Len() > 0 {
			first := c.edgeContributionTombstones.entries[0]
			if first.deadline.IsZero() || now.Before(first.deadline) {
				break
			}
			if c.storage != nil {
				c.storage.pending.floors = append(c.storage.pending.floors, contributionDeleteFloor(first.key))
			}
			c.clearEdgeContributionTombstoneLocked(first.key)
		}
	}
	c.edgeTombstoneDeadlines.shrink()
	c.edgeContributionTombstones.shrink()
	c.vertexTombstoneDeadlines.shrink()
}
