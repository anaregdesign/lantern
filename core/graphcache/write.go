package graphcache

import (
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/hlc"
)

// addEdgeContribLocked applies additive edge semantics with optional
// contribution dedup. An existing contribution must be checked before
// auto-creating endpoints: one may have expired while its edge contribution
// remains live, and a duplicate Add must not revive it. The defensive
// created-without-applied branch preserves side-index correctness if
// edgeCache's current "new bucket always applies" invariant ever changes.
// It returns the dedup result plus the post-apply live weight sum (#897; on a
// dedup no-op, the current live sum). `now` supplies the liveness clock.
// Caller must hold c.mu.
func (c *GraphCache[S, T]) addEdgeContribLocked(tail, head S, w float32, expiration time.Time, contribID ContribID, now time.Time) (applied bool, effective float32) {
	return c.addEdgeContribHLCLocked(tail, head, w, expiration, contribID, hlc.Timestamp{}, now)
}

func (c *GraphCache[S, T]) addEdgeContribHLCLocked(tail, head S, w float32, expiration time.Time, contribID ContribID, ts hlc.Timestamp, now time.Time) (applied bool, effective float32) {
	return c.addEdgeContribHLCModeLocked(tail, head, w, expiration, contribID, ts, now, false, nil, nil)
}

func (c *GraphCache[S, T]) addEdgeContribHLCModeLocked(tail, head S, w float32, expiration time.Time, contribID ContribID, ts hlc.Timestamp, now time.Time, noEndpointCreation bool, revivals *EdgeEndpointRevivals[S], omitted omittedEdgeEndpoints[S]) (applied bool, effective float32) {
	if !contribID.IsZero() && c.edgeContributionTombstoneLockedAt(EdgeContributionKey[S]{Tail: tail, Head: head, ContribID: contribID}, now) {
		return false, c.edges.liveSumAt(tail, head, now)
	}
	clocks, err := c.implicitEdgeVertexClocksLocked(tail, head, now, noEndpointCreation, omitted)
	if err != nil {
		return false, 0
	}
	created, tailID, headID, applied, effective := c.edges.addWithExpirationContribHLCAt(tail, head, w, expiration, contribID, ts, now)
	if created && len(omitted) != 0 {
		c.promoteOmittedEdgeEndpointsLocked(tail, head, omitted)
	}
	if applied || created {
		if !noEndpointCreation {
			c.ensureEdgeVerticesLocked(tail, head, expiration, now, clocks, revivals, omitted)
		}
		c.onEdgeAddedLocked(created, tailID, headID, head)
	}
	return applied, effective
}

// tryAddExistingEdgeContrib is the lock-free hot path for additive writes to
// an edge that ALREADY exists between two LIVE endpoints. On success it
// appends to the edge weight without taking c.mu, returning ok=true and the
// dedup result; on any miss it returns ok=false so the caller falls back to
// the locked slow path (addEdgeContribLocked).
//
// It returns ok=false — deferring to the slow path — in every case that the
// slow path handles differently:
//   - a compound graph read has pinned the edge weights,
//   - dict is nil (test caches without interning),
//   - either endpoint is missing from the dictionary,
//   - either endpoint is NOT live (expired-but-not-yet-flushed): the slow
//     path must revive it via ensureVertexLocked, and only the slow path may
//     mint the (tail, head) bucket,
//   - the (tail, head) bucket does not yet exist (new edge needs interning,
//     bucket creation, and onEdgeAddedLocked side-index maintenance).
//
// Restricting the fast path to existing edges between live endpoints is what
// makes skipping ensureVertexLocked and onEdgeAddedLocked correct:
// ensureVertexLocked is a no-op once an endpoint is live, and
// onEdgeAddedLocked is a no-op when the bucket already exists (created=false).
// Standalone writes pin endpoint IDs for the append. Durable writes resolve
// both keys under the Edge map lock and need no transient references.
//
// `now` supplies the liveness clock and effective returns the post-apply live
// weight sum (#897).
func (c *GraphCache[S, T]) tryAddExistingEdgeContrib(tail, head S, w float32, expiration time.Time, contribID ContribID, now time.Time) (applied bool, effective float32, ok bool) {
	if !contribID.IsZero() && c.contributionTombstonesPresent.Load() {
		return false, 0, false
	}
	if c.publicationGate != nil {
		c.publicationGate.RLock()
		defer c.publicationGate.RUnlock()
	} else if !contribID.IsZero() {
		c.mu.RLock()
		defer c.mu.RUnlock()
	}
	// Recheck under the exclusion gate: a Delete may have installed its
	// tombstone after the optimistic first check but before this Add arrived.
	if !contribID.IsZero() && c.contributionTombstonesPresent.Load() {
		return false, 0, false
	}
	if c.dict == nil {
		return false, 0, false
	}
	if c.dict.edgeOnly {
		if !c.vertices.HasAt(tail, now) || !c.vertices.HasAt(head, now) {
			return false, 0, false
		}
		return c.edges.addExistingContribByKeysAt(tail, head, w, expiration, contribID, now)
	}
	tailID, headID, release, pinned := c.dict.pinBoth(tail, head)
	if !pinned {
		return false, 0, false
	}
	defer release()
	if !c.vertices.HasAt(tail, now) || !c.vertices.HasAt(head, now) {
		return false, 0, false
	}
	return c.edges.addExistingContribByIDAt(tailID, headID, w, expiration, contribID, now)
}

// putEdgeLocked atomically replaces one edge under the caller's aggregate
// write lock. It replaces an existing edge's weight in place (edgeCache.
// putWithExpiration → weight.replace) rather than delete+add, so a lock-free
// point reader (GetWeight / GetEdgeDetail, which dropped GraphCache.mu in #740)
// never observes a transient missing edge. It intentionally does not call
// onEdgeDeletedLocked: the head key is unchanged, so the head-side prefix index
// is untouched and its insert path is idempotent.
func (c *GraphCache[S, T]) putEdgeLocked(tail, head S, w float32, expiration time.Time) {
	c.putEdgeLockedAt(tail, head, w, expiration, time.Now())
}

// putEdgeLockedAt applies the delete-like semantics of an edge Put against the
// caller's authoritative application sample. A dead-on-arrival candidate
// removes any previous bucket but never creates a bucket or endpoint vertices;
// therefore a later wall-clock rollback cannot make it visible again. Caller
// must hold c.mu.
func (c *GraphCache[S, T]) putEdgeLockedAt(tail, head S, w float32, expiration, now time.Time) (stored bool) {
	return c.putEdgeModeLockedAt(tail, head, w, expiration, now, false)
}

func (c *GraphCache[S, T]) putEdgeModeLockedAt(tail, head S, w float32, expiration, now time.Time, noEndpointCreation bool) (stored bool) {
	if c.edgeBarrierProjectionOmittedLocked() {
		return false
	}
	if !cache.IsLiveAt(expiration, now) {
		c.deleteEdgeLocked(tail, head)
		return false
	}
	clocks, err := c.implicitEdgeVertexClocksLocked(tail, head, now, noEndpointCreation, nil)
	if err != nil {
		return false
	}
	if !noEndpointCreation {
		c.ensureVertexLocked(tail, expiration, now, clocks[tail])
		c.ensureVertexLocked(head, expiration, now, clocks[head])
	}
	created, tailID, headID, before := c.edges.putWithExpiration(tail, head, w, expiration)
	c.onEdgeAddedLocked(created, tailID, headID, head)
	c.updateEdgeWatermarkUsageLocked(EdgeKey[S]{Tail: tail, Head: head}, before, hlc.Timestamp{})
	return true
}

func (c *GraphCache[S, T]) putEdgeHLCModeLocked(tail, head S, w float32, expiration time.Time, ts hlc.Timestamp, derivedAggregate, noEndpointCreation bool, now time.Time, revivals *EdgeEndpointRevivals[S], omitted omittedEdgeEndpoints[S]) bool {
	clocks, err := c.implicitEdgeVertexClocksLocked(tail, head, now, noEndpointCreation, omitted)
	if err != nil {
		return false
	}
	created, tailID, headID, applied := c.edges.putWithExpirationHLCMode(tail, head, w, expiration, ts, derivedAggregate, now)
	if !applied {
		return false
	}
	if created && len(omitted) != 0 {
		c.promoteOmittedEdgeEndpointsLocked(tail, head, omitted)
	}
	if !noEndpointCreation {
		c.ensureEdgeVerticesLocked(tail, head, expiration, now, clocks, revivals, omitted)
	}
	if created {
		c.onEdgeAddedLocked(true, tailID, headID, head)
	}
	return true
}

func (c *GraphCache[S, T]) ensureEdgeVerticesLocked(tail, head S, expiration, now time.Time, clocks map[S]hlc.Timestamp, revivals *EdgeEndpointRevivals[S], omitted omittedEdgeEndpoints[S]) {
	for _, key := range [...]S{tail, head} {
		if row := omitted[key]; row.present {
			if cache.IsLiveAt(row.meta.Expiration, now) {
				continue
			}
			if _, _, present, _ := c.vertices.PeekResident(key); !present {
				// An overwrite of an existing Edge skips bucket promotion.
				// This is still a replacement of the counted physical slot.
				c.materializeOmittedEndpointLocked(key, row.meta.Expiration)
			}
			delete(omitted, key)
		}
		clock := clocks[key]
		if c.ensureVertexLocked(key, expiration, now, clock) && revivals != nil {
			revivals.record(key, clock, expiration)
		}
	}
}

func (c *GraphCache[S, T]) implicitEdgeVertexClocksLocked(tail, head S, now time.Time, noEndpointCreation bool, omitted omittedEdgeEndpoints[S]) (map[S]hlc.Timestamp, error) {
	if noEndpointCreation {
		return nil, nil
	}
	keys := []S{tail, head}
	clocks, err := c.coldVertexClocksLocked(keys, &now)
	if err != nil {
		return nil, err
	}
	for _, key := range keys {
		if row := omitted[key]; row.present && !cache.IsLiveAt(row.meta.Expiration, now) {
			clocks = retainOmittedEndpointClock(clocks, key, row.meta.HLC)
		}
	}
	return clocks, nil
}

func retainOmittedEndpointClock[S comparable](clocks map[S]hlc.Timestamp, key S, stamp hlc.Timestamp) map[S]hlc.Timestamp {
	if stamp == (hlc.Timestamp{}) {
		return clocks
	}
	if clocks == nil {
		clocks = make(map[S]hlc.Timestamp)
	}
	clocks[key] = stamp
	return clocks
}

// deleteEdgeLocked removes one edge and updates all edge-owned secondary
// indexes when the storage layer reports that a bucket was present. Caller
// must hold c.mu.
func (c *GraphCache[S, T]) deleteEdgeLocked(tail, head S) bool {
	if c.edgeBarrierProjectionOmittedLocked() {
		return false
	}
	bucket := c.removeEdgeBucketLocked(tail, head)
	if bucket == nil {
		return false
	}
	c.updateEdgeWatermarkUsageLocked(EdgeKey[S]{Tail: tail, Head: head}, bucket.lastPutTimestamp(), hlc.Timestamp{})
	return true
}

// removeEdgeBucketLocked also updates the head index. Callers that change
// the watermark before removing the bucket account for both steps together.
func (c *GraphCache[S, T]) removeEdgeBucketLocked(tail, head S) *weight {
	bucket, tailID, headID := c.edges.delete(tail, head)
	if bucket != nil {
		c.onEdgeDeletedLocked(tailID, headID, head)
	}
	return bucket
}
