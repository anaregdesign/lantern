package graphcache

import (
	"time"

	"github.com/anaregdesign/lantern/core/cache"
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
	if !c.edgeWriteAllowedLockedAt(addWrite, tail, head, ts, now) {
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
	applicationTime := c.applicationTime()
	if !c.vertexWriteAllowedLockedAt(key, ts, applicationTime) {
		return false
	}
	live := cache.IsLiveAt(expiration, applicationTime)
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
	stored := c.putLocalVertexLockedAtMode(key, value, expiration, applicationTime, false)
	if stored {
		c.recordVertexHLCLocked(key, ts)
		c.clearVertexCausalBarrierLocked(key)
	} else {
		c.applyVertexCausalBarrierLocked(key, ts)
	}
	c.clearVertexTombstoneLocked(key)
	return true
}

// ApplyVertexCausalBarrierHLC replays an explicit replication Snapshot causal
// barrier. It removes state only when ts wins the same LWW/tombstone checks as
// a Put; a strictly-newer local value remains untouched. A successful apply
// never creates a vertex and retains the floor independently of TTL GC.
func (c *GraphCache[S, T]) ApplyVertexCausalBarrierHLC(key S, ts hlc.Timestamp) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.searchIndex != nil {
		c.searchCommitMu.Lock()
		defer c.searchCommitMu.Unlock()
	}
	if !c.vertexWriteAllowedLockedAt(key, ts, c.applicationTime()) {
		return false
	}
	c.applyVertexCausalBarrierLocked(key, ts)
	c.clearVertexTombstoneLocked(key)
	return true
}

func (c *GraphCache[S, T]) applyVertexCausalBarrierLocked(key S, ts hlc.Timestamp) {
	c.vertices.Delete(key)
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
// Snapshot base imported from a folded backup. It retains that provenance for
// subsequent Snapshot relays without treating the aggregate as a new source.
func (c *GraphCache[S, T]) PutEdgeDerivedAggregateWithExpirationHLC(tail, head S, w float32, expiration time.Time, ts hlc.Timestamp) bool {
	return c.putEdgeWithExpirationHLC(tail, head, w, expiration, ts, true)
}

func (c *GraphCache[S, T]) putEdgeWithExpirationHLC(tail, head S, w float32, expiration time.Time, ts hlc.Timestamp, derivedAggregate bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.applicationTime()
	if !c.edgeWriteAllowedLockedAt(resetWrite, tail, head, ts, now) {
		return false
	}
	if !cache.IsLiveAt(expiration, now) {
		c.applyEdgeCausalBarrierLocked(tail, head, ts, now)
		c.clearEdgeTombstoneLocked(tail, head)
		return true
	}
	applied := c.putEdgeHLCModeLocked(tail, head, w, expiration, ts, derivedAggregate, false, now)
	if applied {
		c.clearEdgeCausalBarrierLocked(tail, head)
		c.clearEdgeTombstoneLocked(tail, head)
	}
	return applied
}

// ApplyEdgeCausalBarrierHLC is the explicit Snapshot replay seam for an
// accepted-expired PutEdge floor. It never creates endpoint vertices or an
// edge bucket and rejects a floor older than current live/retained state.
func (c *GraphCache[S, T]) ApplyEdgeCausalBarrierHLC(tail, head S, ts hlc.Timestamp) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.applicationTime()
	if !c.edgeWriteAllowedLockedAt(resetWrite, tail, head, ts, now) {
		return false
	}
	c.applyEdgeCausalBarrierLocked(tail, head, ts, now)
	c.clearEdgeTombstoneLocked(tail, head)
	return true
}

func (c *GraphCache[S, T]) applyEdgeCausalBarrierLocked(tail, head S, ts hlc.Timestamp, now time.Time) {
	c.recordEdgeCausalBarrierLocked(tail, head, ts)
	if !c.edges.resetWithoutPutHLC(tail, head, ts, now) {
		c.deleteEdgeLocked(tail, head)
	}
}

// Puts and Deletes may replay a reset at the same HLC. An Add must be
// strictly newer so replay cannot add a second effect at that position.
type causalWrite uint8

const (
	resetWrite causalWrite = iota
	addWrite
)

func (op causalWrite) admits(stamp, floor hlc.Timestamp) bool {
	if op == addWrite {
		return floor.Less(stamp)
	}
	return !stamp.Less(floor)
}

// An accepted-expired Put barrier survives TTL collection. A Delete
// tombstone suppresses writes only during its own retention interval.
func (op causalWrite) admitsRetained(stamp, barrier hlc.Timestamp, tombstone tombstoneEntry, now time.Time) bool {
	if barrier != (hlc.Timestamp{}) && !op.admits(stamp, barrier) {
		return false
	}
	return tombstone.ts == (hlc.Timestamp{}) || !cache.IsLiveAt(tombstone.expiration, now) || op.admits(stamp, tombstone.ts)
}

func (c *GraphCache[S, T]) vertexWriteAllowedLockedAt(key S, ts hlc.Timestamp, now time.Time) bool {
	if !resetWrite.admitsRetained(ts, c.vertexCausalBarriers[key], c.vertexTombstones[key], now) {
		return false
	}
	live, ok := c.vertexHLC[key]
	return !ok || resetWrite.admits(ts, live)
}

func (c *GraphCache[S, T]) recordVertexHLCLocked(key S, ts hlc.Timestamp) {
	if ts == (hlc.Timestamp{}) {
		c.clearVertexHLCLocked(key)
		return
	}
	if c.vertexHLC == nil {
		c.vertexHLC = make(map[S]hlc.Timestamp)
	}
	c.vertexHLC[key] = ts
	c.reconcileVertexCausalUsageLocked(key)
}

func (c *GraphCache[S, T]) clearVertexHLCLocked(key S) {
	if c.vertexHLC != nil {
		delete(c.vertexHLC, key)
	}
	c.reconcileVertexCausalUsageLocked(key)
}

// recordVertexCausalBarrierLocked retains the greatest accepted dead-on-arrival
// Put HLC for key. The barrier is intentionally independent of vertexHLC: the
// latter tracks live replicated values and is swept with the live set, while a
// delete-like overwrite must remain authoritative after GC.
func (c *GraphCache[S, T]) recordVertexCausalBarrierLocked(key S, ts hlc.Timestamp) {
	if ts == (hlc.Timestamp{}) {
		return
	}
	if c.vertexCausalBarriers == nil {
		c.vertexCausalBarriers = make(map[S]hlc.Timestamp)
	}
	if existing, ok := c.vertexCausalBarriers[key]; ok && ts.Less(existing) {
		return
	}
	c.vertexCausalBarriers[key] = ts
	c.ensureVertexCausalUsageLocked(key)
}

func (c *GraphCache[S, T]) clearVertexCausalBarrierLocked(key S) {
	if c.vertexCausalBarriers != nil {
		delete(c.vertexCausalBarriers, key)
		if len(c.vertexCausalBarriers) == 0 {
			c.vertexCausalBarriers = nil
		}
	}
	c.reconcileVertexCausalUsageLocked(key)
}

func (c *GraphCache[S, T]) clearVertexTombstoneLocked(key S) {
	if c.vertexTombstones != nil {
		delete(c.vertexTombstones, key)
	}
	c.compactVertexTombstoneDeadlinesLocked()
	c.refreshOldestVertexTombstoneDeadlineLocked()
	c.reconcileVertexCausalUsageLocked(key)
}

func (c *GraphCache[S, T]) edgeWriteAllowedLockedAt(op causalWrite, tail, head S, ts hlc.Timestamp, now time.Time) bool {
	key := EdgeKey[S]{Tail: tail, Head: head}
	if !op.admitsRetained(ts, c.edgeCausalBarriers[key], c.edgeTombstones[key], now) {
		return false
	}
	// Reject before endpoint creation. A local/Add-only bucket has no
	// replicated reset floor for Add admission.
	floor, ok := c.edges.lastPutHLC(tail, head)
	return !ok || op == addWrite && floor == (hlc.Timestamp{}) || op.admits(ts, floor)
}

func (c *GraphCache[S, T]) recordEdgeCausalBarrierLocked(tail, head S, ts hlc.Timestamp) {
	if ts == (hlc.Timestamp{}) {
		return
	}
	if c.edgeCausalBarriers == nil {
		c.edgeCausalBarriers = make(map[EdgeKey[S]]hlc.Timestamp)
	}
	key := EdgeKey[S]{Tail: tail, Head: head}
	if existing, ok := c.edgeCausalBarriers[key]; ok && ts.Less(existing) {
		return
	}
	c.edgeCausalBarriers[key] = ts
	c.ensureEdgeCausalUsageLocked(key)
}

func (c *GraphCache[S, T]) clearEdgeCausalBarrierLocked(tail, head S) {
	if c.edgeCausalBarriers != nil {
		delete(c.edgeCausalBarriers, EdgeKey[S]{Tail: tail, Head: head})
		if len(c.edgeCausalBarriers) == 0 {
			c.edgeCausalBarriers = nil
		}
	}
	c.reconcileEdgeCausalUsageLocked(EdgeKey[S]{Tail: tail, Head: head})
}

func (c *GraphCache[S, T]) clearEdgeTombstoneLocked(tail, head S) {
	key := EdgeKey[S]{Tail: tail, Head: head}
	if c.edgeTombstones != nil {
		delete(c.edgeTombstones, key)
	}
	c.removeEdgeTombstoneDeadlineLocked(key)
	c.reconcileEdgeCausalUsageLocked(key)
}
