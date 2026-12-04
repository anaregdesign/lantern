package graphcache

import (
	"context"
	"errors"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/search"
)

// GCSweepStats describes the physical edge work in the last GC tick. A
// positive edge budget counts tail buckets; ScannedEdges exposes high-degree
// tails that can still dominate a budgeted tick. Contribution counts include
// expiry inside buckets that remain live, which the edge-expiration counter
// cannot represent. Managed-storage sweeps count individual durable expiries
// and structural scans separately. They do not attribute an individual
// expiration to a bucket that may also be removed on a later cut.
type GCSweepStats struct {
	ScannedTails                        int
	ScannedEdges                        int
	DeferredStructuralEdges             int // Buckets left for a later pass after reaching the Source row limit.
	ExpiredContributions                int
	CompactedContributionsInLiveBuckets int
	ZeroRemoved                         int
	DanglingRemoved                     int
	BacklogTails                        int
}

// flush performs the fused GC sweep over the edge map in a single walk.
// It removes zero-weight edges (returned as `zero`) and edges whose endpoints
// reference vertices that are no longer live (returned as `dangling`).
//
// Previously the GC tick walked the edge map twice and additionally cloned
// the whole tf map via snapshotTF before the dangling sweep; folding the two
// checks into one walk eliminates that O(E) snapshot allocation and roughly
// halves the c.mu.Lock hold time on large graphs.
func (c *GraphCache[S, T]) flush() (zero, dangling int) {
	return c.flushAt(c.applicationTime())
}

func (c *GraphCache[S, T]) flushAt(now time.Time) (zero, dangling int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.edgeBarrierProjectionOmittedLocked() {
		return 0, 0
	}

	c.sweepExpiredTombstonesLocked(now)
	c.sweepStaleVertexHLCLocked(now)

	// Per-flush endpoint-liveness memo (#839). The sweep consults keep once
	// per EDGE, which used to cost two dict resolves plus two vertex-cache
	// probes each — four lock round-trips per edge inside the most global
	// critical section the server has, with the tail re-paying them for
	// every head in its bucket and popular heads re-paying across tails.
	// Memoizing per distinct endpoint collapses that to one resolve+probe
	// per endpoint per tick.
	//
	// Scope: exactly this flush call. A budgeted sweep (#744) processes one
	// batch per flush call, so the memo never outlives a tick — a vertex
	// deleted between ticks is re-evaluated by the next tick's fresh memo,
	// and an ID recycled between ticks resolves against current state.
	liveByID := make(map[vertexID]bool)
	liveID := func(id vertexID) bool {
		if live, ok := liveByID[id]; ok {
			return live
		}
		key, ok := c.edges.resolveID(id)
		live := ok && c.vertices.HasAt(key, now)
		liveByID[id] = live
		return live
	}
	keep := func(tailID, headID vertexID) bool {
		if c.retainDanglingEdgeHistory {
			return true
		}
		return liveID(tailID) && liveID(headID)
	}
	indexDelete := c.headIndexOnFlushDeleteLocked()
	onDelete := func(tailID, headID vertexID, w *weight) {
		if tail, tailOK := c.edges.resolveID(tailID); tailOK {
			if head, headOK := c.edges.resolveID(headID); headOK {
				if c.storage != nil {
					c.storage.pending.edges = append(c.storage.pending.edges, EdgeKey[S]{Tail: tail, Head: head})
				}
				// Any physical bucket removal must retain its non-zero Put
				// floor—not only TTL-zero removal. A zero-weight live Put,
				// cancelling contributions, or dangling endpoint sweep can also
				// delete a bucket whose LWW metadata is still authoritative.
				if ts := w.lastPutTimestamp(); ts != (hlc.Timestamp{}) {
					c.setEdgeCausalBarrierLocked(EdgeKey[S]{Tail: tail, Head: head}, ts)
				}
			}
		}
		if indexDelete != nil {
			indexDelete(tailID, headID)
		}
	}

	if c.gcEdgeBudget <= 0 {
		// Full sweep (default): unchanged O(E) behavior and the safety net
		// that guarantees every expired/dangling edge is reclaimed each tick.
		c.gcSweepPlan = nil
		c.gcSweepPos = 0
		zero, dangling, stats := c.edges.flushFuncAt(keep, onDelete, now)
		stats.ZeroRemoved, stats.DanglingRemoved = zero, dangling
		c.gcLastSweep = stats
		return zero, dangling
	}
	return c.flushIncrementalLocked(keep, onDelete, now)
}

// migrateExpiredVertexHLCToBarriersLocked moves a live Put watermark into the
// retained store as soon as its value is no longer visible. This is the key
// resurrection invariant: TTL expiry may remove the payload, never its last
// replicated Put floor. Caller must hold c.mu.Lock.
func (c *GraphCache[S, T]) migrateExpiredVertexHLCToBarriersLocked(now time.Time, view *graphstore.ReadView) {
	if (len(c.vertexHLC) != 0 || c.storage != nil) && c.searchIndex != nil {
		c.searchCommitMu.Lock()
		defer c.searchCommitMu.Unlock()
	}
	c.visitExpiredVertexClocksLocked(now, view, c.applyVertexCausalBarrierLocked)
	if c.storage != nil {
		c.removeVertexProjectionsLocked(c.detachExpiredStoredVerticesLocked(now, view, true))
	}
}

// detachExpiredStoredVerticesLocked transfers the already-counted HLC
// before an acknowledged cold slot is detached. A generation copy supplies
// its existing pin. Standalone maintenance opens one lazily for the batch.
// Snapshot only detaches slots that need a causal floor.
func (c *GraphCache[S, T]) detachExpiredStoredVerticesLocked(now time.Time, view *graphstore.ReadView, clockedColdOnly bool) []S {
	borrowed := view != nil
	var err error
	removed := c.vertices.DetachExpiredMatchingAt(now, func(key S, expiration time.Time, cold bool) bool {
		if err != nil {
			return false
		}
		if _, clocked := c.vertexHLC[key]; !cold || clocked {
			return !clockedColdOnly
		}
		if view == nil {
			view, err = c.storage.read()
			if err != nil {
				return false
			}
		}
		metadata, found, readErr := c.storage.rows.GetVertexMetadata(view.Snapshot, view.Generation, key)
		if readErr != nil {
			err = readErr
			return false
		}
		if !found || !metadata.Expiration.Equal(expiration) {
			err = graphstore.ErrInvalidRow
			return false
		}
		if metadata.HLC == (hlc.Timestamp{}) {
			return !clockedColdOnly
		}
		barrier, readErr := c.appliedVertexBarrierFromCutLocked(view, key)
		if readErr != nil {
			err = readErr
			return false
		}
		c.applyVertexBarrierPreimageLocked(key, barrier.HLC)
		c.recordVertexCausalBarrierWithIdentityLocked(key, metadata.HLC, true)
		c.releaseVertexBarrierPreimageLocked()
		return true
	})
	if !borrowed && view != nil {
		err = errors.Join(err, view.Close())
	}
	if err != nil {
		_ = c.storage.fence(err)
	}
	return removed
}

func (c *GraphCache[S, T]) visitExpiredVertexClocksLocked(now time.Time, view *graphstore.ReadView, visit func(S, hlc.Timestamp)) {
	var owned *graphstore.ReadView
	defer func() {
		if owned != nil {
			if err := owned.Close(); err != nil {
				_ = c.storage.fence(err)
			}
		}
	}()
	for key, stamp := range c.vertexHLC {
		if c.vertices.HasAt(key, now) {
			continue
		}
		if view == nil && c.storage.readsSettledVertexBarriers() && c.vertexBarrierCount != 0 {
			if _, edited := c.vertexBarrierEdits[key]; !edited {
				var err error
				owned, err = c.storage.read()
				if err != nil {
					_ = c.storage.fence(err)
					return
				}
				view = owned
			}
		}
		barrier, err := c.appliedVertexBarrierFromCutLocked(view, key)
		if err != nil {
			return
		}
		c.applyVertexBarrierPreimageLocked(key, barrier.HLC)
		visit(key, stamp)
		c.releaseVertexBarrierPreimageLocked()
	}
}

// migrateExpiredEdgeHLCToBarriersLocked is the edge counterpart used by
// replication snapshot before it filters expired-but-unflushed buckets. GC
// performs the same transfer from its delete callback.
func (c *GraphCache[S, T]) migrateExpiredEdgeHLCToBarriersLocked(now time.Time) {
	type hidden struct {
		tail S
		head S
		ts   hlc.Timestamp
	}
	var hiddenBuckets []hidden
	c.edges.rangeBuckets(func(tail, head S, w *weight) bool {
		ts, reclaimable, err := w.reclamationStateAt(now, c.edges.edgeReader(tail, head).load)
		if err != nil {
			// The reader fenced storage. Preserve this bucket for recovery.
			return false
		}
		visible := !reclaimable && (c.retainDanglingEdgeHistory || (c.vertices.HasAt(tail, now) && c.vertices.HasAt(head, now)))
		if !visible {
			// A retained barrier can coexist with an Add-only bucket, whose
			// weight.lastHLC is zero. Once all Add rows are hidden at the
			// snapshot instant, remove that physical bucket too; otherwise a
			// later wall-clock rollback could reveal state that the snapshot
			// receiver never got. Preserve the greatest available Put floor.
			if barrier, ok := c.edgeCausalBarriers[EdgeKey[S]{Tail: tail, Head: head}]; ok && ts.Less(barrier) {
				ts = barrier
			}
			hiddenBuckets = append(hiddenBuckets, hidden{tail: tail, head: head, ts: ts})
		}
		return true
	})
	if c.StorageError() != nil {
		return
	}
	for _, bucket := range hiddenBuckets {
		if bucket.ts == (hlc.Timestamp{}) {
			c.deleteEdgeLocked(bucket.tail, bucket.head)
			continue
		}
		c.applyEdgeCausalBarrierLocked(bucket.tail, bucket.head, bucket.ts, now)
	}
}

// flushIncrementalLocked sweeps at most c.gcEdgeBudget tail buckets per call,
// advancing c.gcSweepPos across ticks (#744). When the cursor reaches the end
// of the current plan (or no plan exists) it snapshots the live tail set and
// starts a fresh cycle, so every tail present at cycle start is visited exactly
// once before the plan is rebuilt; tails created mid-cycle are picked up by the
// next cycle. This bounds the per-tick c.mu.Lock pause to O(budget × fan-out)
// while preserving eventual cleanup: any expired/dangling edge is reclaimed
// within at most two cycles. Caller must hold c.mu.Lock.
func (c *GraphCache[S, T]) flushIncrementalLocked(
	keep func(tailID, headID vertexID) bool,
	onDelete func(tailID, headID vertexID, w *weight),
	now time.Time,
) (zero, dangling int) {
	if c.gcSweepPos >= len(c.gcSweepPlan) {
		c.gcSweepPlan = c.edges.tailIDs()
		c.gcSweepPos = 0
	}
	// A valid positive budget may be MaxInt after a mid-cycle policy change.
	// Bound the increment before adding the current cursor to avoid overflow.
	end := c.gcSweepPos + min(c.gcEdgeBudget, len(c.gcSweepPlan)-c.gcSweepPos)
	batch := c.gcSweepPlan[c.gcSweepPos:end]
	c.gcSweepPos = end
	var stats GCSweepStats
	zero, dangling, stats = c.edges.flushTails(batch, keep, onDelete, now)
	if c.gcSweepPos >= len(c.gcSweepPlan) {
		// Cycle consumed: drop the plan so its backing array can be GC'd and
		// the next tick rebuilds the cursor against the current tail set.
		c.gcSweepPlan = nil
		c.gcSweepPos = 0
	}
	stats.ZeroRemoved, stats.DanglingRemoved = zero, dangling
	stats.BacklogTails = len(c.gcSweepPlan) - c.gcSweepPos
	c.gcLastSweep = stats
	return zero, dangling
}

// LastGCSweepStats returns the physical work from the most recent edge GC
// sweep. It is safe to call from an onGCDuration hook after Watch releases
// its aggregate lock.
func (c *GraphCache[S, T]) LastGCSweepStats() GCSweepStats {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.gcLastSweep
}

// vertexHLCShrinkFloor and vertexHLCShrinkDivisor govern when
// sweepStaleVertexHLCLocked reallocates vertexHLC to release its bucket array.
// Go never shrinks a map after delete, so a born-expired churn that peaks at
// hundreds of thousands of entries (#719) and is then drained back to the live
// set (#700) would otherwise leave the full-size backing store pinned on the
// heap — the retention behind the ttl_churn release-bench leak gate (#727).
// The sweep rebuilds the map only when the pre-sweep size cleared the floor and
// the survivors are at most 1/divisor of it: the floor keeps negligible maps
// off the copy path, and the ratio keeps a healthy steady-state workload —
// whose live set tracks the vertex cache, so survivors ≈ pre-sweep size — from
// ever rebuilding.
const (
	vertexHLCShrinkFloor   = 1024
	vertexHLCShrinkDivisor = 4
)

// sweepStaleVertexHLCLocked removes vertexHLC entries whose corresponding
// vertex is no longer live. It is called from flush() which already holds
// c.mu.Lock(), so it is safe to mutate c.vertexHLC without an additional lock.
// This bounds the map to the live replicated-key set rather than the all-time
// set, fixing the leak described in issue #700. After a large drain it also
// reallocates the map so Go can reclaim the oversized bucket array (#727).
func (c *GraphCache[S, T]) sweepStaleVertexHLCLocked(now time.Time) {
	if c.vertexHLC == nil {
		return
	}
	// Record the pre-drain peak first: len(vertexHLC) here is the per-cycle
	// high-water (writes only grow the map between GC ticks; this sweep is the
	// only drain). This is the value that sizes the retained bucket array, so
	// it must be captured before the delete loop below empties the map.
	before := len(c.vertexHLC)
	if before > c.vertexHLCHighWater {
		c.vertexHLCHighWater = before
	}
	c.visitExpiredVertexClocksLocked(now, nil, func(key S, ts hlc.Timestamp) {
		c.recordVertexCausalBarrierLocked(key, ts)
		c.clearVertexHLCLocked(key)
	})
	c.shrinkVertexHLCLocked(before)
}

func (c *GraphCache[S, T]) shrinkVertexHLCLocked(before int) {
	// Reclaim the oversized bucket array after a large drain. Go never shrinks a
	// map after delete, so without this the map keeps the heap it sized for its
	// high-water entry count even though len() has collapsed (#727). When the
	// pre-sweep size cleared the floor and the survivors are at most 1/divisor of
	// it, copy them into a right-sized map and drop the old one for the GC.
	if after := len(c.vertexHLC); before >= vertexHLCShrinkFloor && after <= before/vertexHLCShrinkDivisor {
		rebuilt := make(map[S]hlc.Timestamp, after)
		for key, ts := range c.vertexHLC {
			rebuilt[key] = ts
		}
		c.vertexHLC = rebuilt
	}
}

// SetGCHooks installs optional observability callbacks invoked from Watch
// after every GC tick. Either argument may be nil. Hooks run after the sweep
// releases its locks, so a duration hook may read LastGCSweepStats. Avoid
// writes from hooks; they would add work between measured ticks. Safe for
// concurrent use.
func (c *GraphCache[S, T]) SetGCHooks(onExpire func(kind string, n int), onGCDuration func(d time.Duration)) {
	c.hookMu.Lock()
	defer c.hookMu.Unlock()
	c.onExpire = onExpire
	c.onGCDuration = onGCDuration
}

// SetGCEdgeBudget bounds how many tail buckets the GC edge sweep walks per
// Watch tick (#744). A positive n caps each tick at n tails, spreading a large
// O(E) sweep across multiple ticks to bound the c.mu.Lock pause; the sweep
// carries a cursor across ticks so every tail is still reclaimed within bounded
// time. n <= 0 (the default) restores the full single-tick sweep and clears any
// in-flight cursor. Safe for concurrent use; takes effect on the next tick.
// Managed storage applies the tail budget across cooperative structural
// turns. Individual durable TTL expirations use their own bounded chunks.
func (c *GraphCache[S, T]) SetGCEdgeBudget(n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if n < 0 {
		n = 0
	}
	c.gcEdgeBudget = n
	if n == 0 {
		c.gcSweepPlan = nil
		c.gcSweepPos = 0
		if c.storage != nil {
			c.storage.structuralCursor = storageStructuralCursor[S]{}
		}
	}
}

// GCSweepBacklog reports how many tail buckets remain in the current
// incremental sweep cycle (#744) — those not yet visited by flush(). It is 0
// when the incremental sweep is disabled or a cycle has just completed. The
// managed-storage count is an estimate based on tails at cycle start and
// lets operators see when bounded cleanup is falling behind the write rate.
func (c *GraphCache[S, T]) GCSweepBacklog() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.storage != nil && c.storage.structuralCursor.generation != 0 {
		return c.storage.structuralCursor.remaining
	}
	return len(c.gcSweepPlan) - c.gcSweepPos
}

func (c *GraphCache[S, T]) snapshotHooks() (func(string, int), func(time.Duration)) {
	c.hookMu.RLock()
	defer c.hookMu.RUnlock()
	return c.onExpire, c.onGCDuration
}

// flushVertices serializes physical vertex expiry with replication snapshots.
// The inner cache has its own lock, but SnapshotReplication must atomically
// classify each HLC-tracked identity as either a live frame or a causal
// barrier. Letting Cache.Flush bypass c.mu could remove a value between that
// classification and materialization, causing the snapshot to carry neither.
func (c *GraphCache[S, T]) flushVertices() int {
	return c.flushVerticesAt(c.applicationTime())
}

func (c *GraphCache[S, T]) flushVerticesAt(now time.Time) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.searchIndex != nil {
		c.searchCommitMu.Lock()
		defer c.searchCommitMu.Unlock()
	}
	var removed []S
	if c.storage == nil {
		removed = c.vertices.DetachExpiredAt(now)
	} else {
		removed = c.detachExpiredStoredVerticesLocked(now, nil, false)
		c.storage.pending.vertices = append(c.storage.pending.vertices, removed...)
	}
	c.removeVertexProjectionsLocked(removed)
	return len(removed)
}

func (c *GraphCache[S, T]) Watch(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var continuation *time.Timer
	defer func() {
		if continuation != nil {
			continuation.Stop()
		}
	}()
	next := ticker.C
	scheduleContinuation := func() {
		if continuation == nil {
			continuation = time.NewTimer(onlineExpiryYield)
		} else {
			continuation.Reset(onlineExpiryYield)
		}
		next = continuation.C
	}
	if c.hasPendingOnlineExpiry() {
		scheduleContinuation()
	}

	for {
		select {
		case <-next:
		case <-ctx.Done():
			return
		}
		if ctx.Err() != nil {
			return
		}
		next = ticker.C
		start := time.Now()
		var result onlineStorageGCResult
		c.hookMu.RLock()
		var maintenance func(func() error) error
		if c.storage != nil {
			maintenance = c.storage.maintenance
		}
		c.hookMu.RUnlock()
		var err error
		if maintenance != nil {
			result, err = c.reclaimOnlineStorageTurn(ctx, storageMaintenance{run: maintenance, ownsSettledGraph: true}, c.applicationTime(), onlineExpiryTurnPages)
		} else {
			result.vertices, result.edges, result.dangling, err = c.flushWatchTick(ctx, c.applicationTime())
			result.duration = time.Since(start)
		}
		if err != nil {
			continue
		}
		if result.more {
			scheduleContinuation()
			continue
		}
		onExpire, onGC := c.snapshotHooks()
		if onExpire != nil {
			if result.vertices > 0 {
				onExpire("vertex", result.vertices)
			}
			if result.edges > 0 {
				onExpire("edge", result.edges)
			}
			if result.dangling > 0 {
				onExpire("dangling_edge", result.dangling)
			}
		}
		if onGC != nil {
			onGC(result.duration)
		}
	}
}

// flushWatchTick preserves the cache-only and caller-managed storage paths.
func (c *GraphCache[S, T]) flushWatchTick(ctx context.Context, now time.Time) (vertices, edges, dangling int, err error) {
	c.mu.RLock()
	omitted := c.edgeBarrierProjectionOmittedLocked()
	c.mu.RUnlock()
	if omitted {
		return 0, 0, 0, errStoredEdgeAddNeedsOwner
	}
	vertices = c.flushVerticesAt(now)
	if vertices > 0 {
		c.mu.RLock()
		index := c.searchIndex
		incomplete := index != nil && index.Health() != search.IndexHealthy
		c.mu.RUnlock()
		if incomplete {
			_ = c.RebuildSearchIndex()
		}
	}
	edges, dangling = c.flushAt(now)
	if c.storage != nil {
		err = c.flushStorage(ctx, now)
	}
	return vertices, edges, dangling, err
}
