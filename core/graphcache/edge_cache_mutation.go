package graphcache

import (
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
)

// addWithExpiration appends a (value, expiration) contribution to the
// (tail, head) edge. It returns:
//
//   - created: true if this call created a new (tail, head) bucket (i.e.
//     this is the first contribution for the edge), false when the bucket
//     already existed and this call merely appended to its weight.
//   - tailID, headID: the dict-resolved endpoint IDs, valid whenever a
//     dict is configured. Callers use these IDs to maintain side indexes
//     (e.g. the per-tail head radix) without re-entering the dict.
//
// Fast path: existing edge. A hot counter-style edge gets updated every
// few ms; the slow path below would acquire the dict write lock twice
// (intern tail, intern head) and the dict release lock twice (revert
// the bumps) plus the edgeCache write lock — five global serialization
// points to append a float to a slice. If both endpoints are already
// interned AND the (tail, head) bucket already exists, we can skip
// every dict mutation and the edgeCache write lock entirely.
//
// Race note: a concurrent delete between RUnlock and the weight append
// can leave us appending to a *weight that has just been detached from
// the map. That is harmless — the weight pointer stays valid, but the
// orphan is no longer reachable through tf, so the write effectively
// vanishes. The user-visible semantics of "concurrent add+delete on the
// same edge" are already racy under the slow path; the fast path
// preserves that contract without introducing new visibility issues.
func (c *edgeCache[S]) addWithExpiration(tail, head S, w float32, expiration time.Time) (created bool, tailID, headID vertexID) {
	created, tailID, headID, _, _ = c.addWithExpirationContribAt(tail, head, w, expiration, ContribID{}, time.Now())
	return
}

// addWithExpirationContrib is the dedup-aware sibling used by the
// replication apply path. When contribID is non-zero and the same
// contribution has already been recorded on the (tail, head) edge, the
// call is an exact no-op (no intern, no append, no bucket creation) and
// returns applied=false. A zero contribID falls through to the legacy
// additive semantics.
//
// The dict-refcount and bucket-creation accounting mirror addWithExpiration
// so callers can drive both helpers through onEdgeAddedLocked without
// branching on the dedup outcome — applied=false simply means "skip
// downstream side indexes too".
//
// `now` supplies the liveness clock and `effective` returns the post-apply
// live weight sum for the edge (#897); see weight.addWithExpirationContribAt.
func (c *edgeCache[S]) addWithExpirationContribAt(tail, head S, w float32, expiration time.Time, contribID ContribID, now time.Time) (created bool, tailID, headID vertexID, applied bool, effective float32) {
	return c.addWithExpirationContribHLCAt(tail, head, w, expiration, contribID, hlc.Timestamp{}, now)
}

func (c *edgeCache[S]) addWithExpirationContribHLCAt(tail, head S, w float32, expiration time.Time, contribID ContribID, ts hlc.Timestamp, now time.Time) (created bool, tailID, headID vertexID, applied bool, effective float32) {
	if c.dict != nil {
		if tID, hID, okT, okH := c.dict.lookupBoth(tail, head); okT && okH {
			c.mu.RLock()
			if edge := c.tf[tID].get(hID); edge != nil {
				c.mu.RUnlock()
				applied, effective = edge.addWithExpirationContribHLCAt(w, expiration, contribID, ts, now, c.edgeReader(tail, head).load)
				return false, tID, hID, applied, effective
			}
			c.mu.RUnlock()
		}
	}

	// Slow path: new edge (or first writer when dict is nil in tests).
	// Intern both endpoints OUTSIDE the edgeCache lock so the dict can serve
	// readers in parallel. The intern call is the +1 we either keep (new
	// edge) or undo (existing edge) under the edgeCache lock below.
	tailID, headID = c.internEndpoints(tail, head)

	c.mu.Lock()
	defer c.mu.Unlock()

	edge := c.tf[tailID].get(headID)
	if edge == nil {
		edge = newWeight()
		c.insertBucketLocked(tailID, headID, edge)
		c.noteIncomingEdgeLocked(headID)
		c.edgeCount++
		created = true
	} else if c.dict != nil {
		// Edge already present: revert the intern bumps to keep the
		// "one ref per endpoint per edge" invariant. This branch is
		// now rare — the fast path above handles the common case —
		// but it remains correct for the lookupBoth-missed window
		// (e.g. tail interned between lookupBoth and intern).
		c.dict.release(tailID)
		c.dict.release(headID)
	}

	applied, effective = edge.addWithExpirationContribHLCAt(w, expiration, contribID, ts, now, c.edgeReader(tail, head).load)
	return created, tailID, headID, applied, effective
}

func (c *edgeCache[S]) resetWithoutPutHLC(tail, head S, ts hlc.Timestamp, now time.Time) bool {
	w := c.bucket(tail, head)
	return w != nil && w.resetWithoutPutHLC(ts, now, c.edgeReader(tail, head).load)
}

func (c *edgeCache[S]) bucket(tail, head S) *weight {
	tailID, headID, ok := c.lookupIDs(tail, head)
	if !ok {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.tf[tailID].get(headID)
}

func (c *edgeCache[S]) internEndpoints(tail, head S) (vertexID, vertexID) {
	if c.dict == nil {
		return 0, 0
	}
	return c.dict.intern(tail), c.dict.intern(head)
}

// putWithExpiration atomically replaces the (tail, head) edge weight with a
// single contribution. When the bucket already exists the replacement happens
// in place under the weight's own lock (edge.replace), so a lock-free reader
// never observes a transient missing edge — this is the local PutEdge
// atomic-replace contract, previously enforced by holding GraphCache.mu across
// a delete+add. When the bucket is absent it is created exactly like
// addWithExpiration. Returns created and the endpoint IDs for side indexes,
// plus the previous Put watermark for causal accounting.
func (c *edgeCache[S]) putWithExpiration(tail, head S, w float32, expiration time.Time) (created bool, tailID, headID vertexID, before hlc.Timestamp) {
	if c.dict != nil {
		if tID, hID, okT, okH := c.dict.lookupBoth(tail, head); okT && okH {
			c.mu.RLock()
			if edge := c.tf[tID].get(hID); edge != nil {
				c.mu.RUnlock()
				return false, tID, hID, edge.replace(w, expiration)
			}
			c.mu.RUnlock()
		}
	}

	tailID, headID = c.internEndpoints(tail, head)

	c.mu.Lock()
	defer c.mu.Unlock()

	edge := c.tf[tailID].get(headID)
	if edge == nil {
		edge = newWeight()
		c.insertBucketLocked(tailID, headID, edge)
		c.noteIncomingEdgeLocked(headID)
		c.edgeCount++
		created = true
	} else if c.dict != nil {
		c.dict.release(tailID)
		c.dict.release(headID)
	}
	return created, tailID, headID, edge.replace(w, expiration)
}

// addExistingContribByIDAt appends to the weight of an already-present
// (tailID, headID) edge identified by pre-resolved ids, without interning,
// creating buckets, or touching the dict. It returns ok=false when the
// bucket is absent (the caller must then fall back to the slow path),
// applied to report whether the contribution changed the weight (mirrors
// addWithExpirationContribAt's dedup result), and effective as the post-apply
// live weight sum (#897; see weight.addWithExpirationContribAt).
//
// The caller MUST have pinned both ids (see dictionary.pinBoth) for the
// duration of this call: addExistingContribByID does NOT hold GraphCache.mu,
// so the pin is what prevents a concurrent DeleteEdge + vertex flush from
// freeing and recycling an endpoint id mid-append. The edgeCache read lock
// covers both bucket lookup and append, so deleting a targeted contribution
// cannot discard an unrelated concurrent Add.
func (c *edgeCache[S]) addExistingContribByIDAt(tailID, headID vertexID, w float32, expiration time.Time, contribID ContribID, now time.Time) (applied bool, effective float32, ok bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.weightReaders.Load() != 0 {
		return false, 0, false
	}
	edge := c.tf[tailID].get(headID)
	if edge == nil {
		return false, 0, false
	}
	applied, effective = edge.addWithExpirationContribAt(w, expiration, contribID, now)
	return applied, effective, true
}

// addExistingContribByKeysAt keeps durable dictionary references structural
// while excluding concurrent bucket removal and respecting weight readers.
func (c *edgeCache[S]) addExistingContribByKeysAt(tail, head S, w float32, expiration time.Time, contribID ContribID, now time.Time) (applied bool, effective float32, ok bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.weightReaders.Load() != 0 {
		return false, 0, false
	}
	edge := c.bucketByKeysLocked(tail, head)
	if edge == nil {
		return false, 0, false
	}
	applied, effective = edge.addWithExpirationContribHLCAt(w, expiration, contribID, hlc.Timestamp{}, now, c.edgeReader(tail, head).load)
	return applied, effective, true
}

// putWithExpirationHLC is the LWW-aware sibling of addWithExpiration used
// by the replication apply path (#182) for replicated Put-style writes.
// A fresh bucket becomes visible after its reset is accepted. A rejected
// reset leaves both the bucket and its endpoint references untouched.
func (c *edgeCache[S]) putWithExpirationHLC(tail, head S, w float32, expiration time.Time, ts hlc.Timestamp) (created bool, tailID, headID vertexID, applied bool) {
	return c.putWithExpirationHLCMode(tail, head, w, expiration, ts, false, time.Now())
}

func (c *edgeCache[S]) putWithExpirationHLCMode(tail, head S, w float32, expiration time.Time, ts hlc.Timestamp, derivedAggregate bool, now time.Time) (created bool, tailID, headID vertexID, applied bool) {
	if c.dict != nil {
		if tID, hID, okT, okH := c.dict.lookupBoth(tail, head); okT && okH {
			c.mu.RLock()
			if edge := c.tf[tID].get(hID); edge != nil {
				c.mu.RUnlock()
				applied = edge.putWithExpirationHLCMode(w, expiration, ts, derivedAggregate, now, c.edgeReader(tail, head).load)
				return false, tID, hID, applied
			}
			c.mu.RUnlock()
		}
	}

	tailID, headID = c.internEndpoints(tail, head)

	c.mu.Lock()
	defer c.mu.Unlock()

	if edge := c.tf[tailID].get(headID); edge != nil {
		if c.dict != nil {
			c.dict.release(tailID)
			c.dict.release(headID)
		}
		return false, tailID, headID, edge.putWithExpirationHLCMode(w, expiration, ts, derivedAggregate, now, c.edgeReader(tail, head).load)
	}
	edge := newWeight()
	if !edge.putWithExpirationHLCMode(w, expiration, ts, derivedAggregate, now, nil) {
		if c.dict != nil {
			c.dict.release(tailID)
			c.dict.release(headID)
		}
		return false, tailID, headID, false
	}
	c.insertBucketLocked(tailID, headID, edge)
	c.noteIncomingEdgeLocked(headID)
	c.edgeCount++
	return true, tailID, headID, true
}

// lastPutHLC returns the LWW floor for an existing edge bucket. A present
// bucket whose floor is the zero timestamp still returns ok=true; callers must
// distinguish physical presence from whether any replicated Put has occurred.
func (c *edgeCache[S]) lastPutHLC(tail, head S) (hlc.Timestamp, bool) {
	tailID, headID, ok := c.lookupIDs(tail, head)
	if !ok {
		return hlc.Timestamp{}, false
	}
	c.mu.RLock()
	edge := c.tf[tailID].get(headID)
	c.mu.RUnlock()
	if edge == nil {
		return hlc.Timestamp{}, false
	}
	return edge.lastPutTimestamp(), true
}

func (c *edgeCache[S]) addWithTTL(tail, head S, w float32, ttl time.Duration) {
	c.addWithExpiration(tail, head, w, time.Now().Add(ttl))
}

func (c *edgeCache[S]) add(tail, head S, w float32) {
	c.addWithTTL(tail, head, w, c.defaultTTL)
}

// delete removes the Edge and returns its bucket and resolved IDs for
// secondary indexes and causal accounting. Removal releases the endpoint references.
func (c *edgeCache[S]) delete(tail, head S) (removed *weight, tailID, headID vertexID) {
	tID, hID, ok := c.lookupIDs(tail, head)
	if !ok {
		return nil, 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.deleteLocked(tID, hID), tID, hID
}

// deleteLocked performs the same work as delete but assumes the caller already
// holds c.mu in write mode AND has already resolved the endpoints to ids.
// On a successful removal it releases one dict reference per endpoint.
func (c *edgeCache[S]) deleteLocked(tailID, headID vertexID) *weight {
	removed := c.removeBucketLocked(tailID, headID)
	if removed == nil {
		return nil
	}

	if c.df != nil {
		c.df[headID]--
		if c.df[headID] <= 0 {
			delete(c.df, headID)
		}
	}
	c.edgeCount--
	if c.dict != nil {
		c.dict.release(tailID)
		c.dict.release(headID)
	}
	return removed
}

func (c *edgeCache[S]) flush() int {
	zero, _, _ := c.flushFunc(nil, nil)
	return zero
}

// flushFunc is the fused single-walk sweep used by GraphCache GC. In one
// pass it removes zero-weight edges (counted in `zero`) and edges for which
// the supplied keep predicate returns false (counted in `dangling`). A nil
// keep skips the second check and behaves like flush.
//
// onDelete, if non-nil, fires once per successful removal with the
// (tailID, headID) of the edge just deleted. It runs while c.mu is held
// write-locked alongside the keep predicate, so it must not take c.mu
// itself. It exists so callers can maintain side indexes (e.g. the
// per-tail head radix) under the same critical section as the underlying
// delete, preserving the atomicity contract observed by ScanEdgesByPrefix.
//
// Caller is responsible for any cross-structure consistency: the predicate
// runs while c.mu is held write-locked, so it must not take c.mu itself.
// The typical caller (GraphCache.Watch) wraps the call in the surrounding
// GraphCache.mu.Lock() so the predicate can read sibling state (e.g. the
// vertex cache) without further locking.
func (c *edgeCache[S]) flushFunc(keep func(tail, head vertexID) bool, onDelete func(tail, head vertexID, w *weight)) (zero, dangling int, stats GCSweepStats) {
	return c.flushFuncAt(keep, onDelete, time.Now())
}

func (c *edgeCache[S]) flushFuncAt(keep func(tail, head vertexID) bool, onDelete func(tail, head vertexID, w *weight), now time.Time) (zero, dangling int, stats GCSweepStats) {
	c.mu.Lock()
	defer c.mu.Unlock()

	for tailID, heads := range c.tf {
		stats.ScannedTails++
		z, d := c.sweepHeadsLocked(tailID, heads, keep, onDelete, &stats, now)
		zero += z
		dangling += d
	}
	return
}

// tailIDs snapshots the current set of tail vertexIDs present in tf. It is the
// plan source for the incremental GC sweep (#744): GraphCache walks the
// returned IDs in bounded batches across ticks. Stale IDs (tails deleted before
// they are visited) are tolerated by flushTails, and tails created after the
// snapshot are swept in the next cycle.
func (c *edgeCache[S]) tailIDs() []vertexID {
	c.mu.RLock()
	defer c.mu.RUnlock()
	ids := make([]vertexID, 0, len(c.tf))
	for tailID := range c.tf {
		ids = append(ids, tailID)
	}
	return ids
}

// flushTails is the bounded counterpart to flushFunc (#744): it applies the
// same zero-weight + keep-predicate sweep, but only to the supplied tail
// buckets. Tails absent from tf (deleted since the plan was built) are skipped.
// Counts and onDelete semantics match flushFunc exactly.
func (c *edgeCache[S]) flushTails(tailIDs []vertexID, keep func(tail, head vertexID) bool, onDelete func(tail, head vertexID, w *weight), now time.Time) (zero, dangling int, stats GCSweepStats) {
	c.mu.Lock()
	defer c.mu.Unlock()

	for _, tailID := range tailIDs {
		heads, ok := c.tf[tailID]
		if !ok {
			continue
		}
		stats.ScannedTails++
		z, d := c.sweepHeadsLocked(tailID, heads, keep, onDelete, &stats, now)
		zero += z
		dangling += d
	}
	return
}

// sweepHeadsLocked removes zero-weight edges (counted in `zero`) and edges for
// which keep returns false (counted in `dangling`) from one tail's head bucket.
// onDelete, if non-nil, fires once per removal before the underlying delete.
// Caller must hold c.mu write-locked. Shared by flushFunc (full walk) and
// flushTails (bounded incremental walk).
func (c *edgeCache[S]) sweepHeadsLocked(tailID vertexID, heads edgeHeadSet, keep func(tail, head vertexID) bool, onDelete func(tail, head vertexID, w *weight), stats *GCSweepStats, now time.Time) (zero, dangling int) {
	stats.ScannedEdges += heads.count()
	var tail S
	var boundTail bool
	if c.readerBinding.Load() != nil {
		tail, boundTail = c.resolveID(tailID)
	}
	for headID, w := range heads.all {
		var load weightReaderLoader
		if boundTail {
			// The Edge map lock keeps these IDs live. Capture the key before
			// the weight acquires its lock or opens a durable read view.
			if head, found := c.resolveID(headID); found {
				load = c.edgeReader(tail, head).load
			}
		}
		isZero, pruned := w.isZeroAndPrunedAt(now, load)
		stats.ExpiredContributions += pruned
		switch {
		case isZero:
			if onDelete != nil {
				onDelete(tailID, headID, w)
			}
			if c.deleteLocked(tailID, headID) != nil {
				zero++
			}
		case keep != nil && !keep(tailID, headID):
			if onDelete != nil {
				onDelete(tailID, headID, w)
			}
			if c.deleteLocked(tailID, headID) != nil {
				dangling++
			}
		default:
			stats.CompactedContributionsInLiveBuckets += pruned
			if pruned > 0 && c.onPruned != nil {
				c.onPruned(tailID, headID)
			}
		}
	}
	return
}
