package graphcache

import "time"

// Ordinary writes and GC publish physical membership and Search removals
// together under mu and searchCommitMu. Prepared mutations publish Search
// from their final postimages and manage membership in their own undo journal.
func (c *GraphCache[S, T]) removeVertexProjectionsLocked(removed []S) {
	if len(removed) == 0 {
		return
	}
	c.removeVertexMembershipLocked(removed)
	if c.searchIndex != nil {
		c.searchIndex.DeleteMany(removed)
	}
}

func (c *GraphCache[S, T]) deleteVertexLocked(key S) bool {
	if !c.vertices.Detach(key) {
		return false
	}
	c.removeVertexProjectionsLocked([]S{key})
	return true
}

func (c *GraphCache[S, T]) deleteVerticesLocked(keys []S, withOutcomes bool) (int, DeleteOutcomes) {
	removed := c.vertices.DeleteMany(keys)
	var outcomes DeleteOutcomes
	if withOutcomes {
		outcomes = make(DeleteOutcomes, len(keys))
		// DeleteMany returns the first successful occurrence in input order.
		next := 0
		for i, key := range keys {
			existed := next < len(removed) && key == removed[next]
			outcomes[i] = DeleteOutcome{Accepted: true, Existed: existed}
			if existed {
				next++
			}
		}
	}
	c.removeVertexProjectionsLocked(removed)
	return len(removed), outcomes
}

// onEndpointVertexCreatedLocked updates the vertex-side indexes for an
// auto-created edge endpoint. Prefix membership is inserted once per physical
// slot; search projection runs on every creation/revival so an extractor can
// emit a key-only document from (key, zero T). Caller must hold c.mu.
func (c *GraphCache[S, T]) onEndpointVertexCreatedLocked(key S, expiration time.Time, firstInsert bool) {
	if firstInsert {
		c.insertVertexPrefixLocked(key)
	}
	if c.searchIndex != nil {
		var value T
		if err := c.searchIndex.IndexWithExpiration(key, c.searchExtract(key, value), expiration); err != nil {
			c.searchIndex.MarkIncomplete()
		}
	}
}

func (c *GraphCache[S, T]) insertVertexPrefixLocked(key S) {
	if c.prefixIndex != nil {
		c.prefixIndex.insert(c.prefixExtract(key))
	}
}

// removeVertexMembershipLocked releases one dictionary reference and prefix
// entry per removed physical slot. The caller owns the Search projection.
func (c *GraphCache[S, T]) removeVertexMembershipLocked(keys []S) {
	if c.dict != nil {
		c.dict.releaseKeys(keys)
	}
	if c.prefixIndex != nil {
		prefixes := make([]string, len(keys))
		for i, key := range keys {
			prefixes[i] = c.prefixExtract(key)
		}
		c.prefixIndex.deleteMany(prefixes)
	}
}

// A prepared batch has already published the final Search document per key.
// Only physical membership changes here, even if a later item revives the key.
func (c *GraphCache[S, T]) deleteVertexStoragePreindexedLocked(key S) {
	if c.vertices.Detach(key) {
		c.removeVertexMembershipLocked([]S{key})
	}
}

// onEdgeAddedLocked maintains the per-tail head index after a successful
// edges.addWithExpiration. When created is false the underlying bucket already
// existed and the index already reflects it; the call is a no-op. Caller must
// hold c.mu.
func (c *GraphCache[S, T]) onEdgeAddedLocked(created bool, tailID, headID vertexID, head S) {
	if !created || c.headByTail == nil {
		return
	}
	c.onEdgeAddedProjectedLocked(tailID, headID, c.prefixExtract(head))
}

// onEdgeAddedProjectedLocked accepts a projection prepared before graph
// ownership, so staged publication never invokes a user extractor.
func (c *GraphCache[S, T]) onEdgeAddedProjectedLocked(tailID, headID vertexID, projected string) {
	if c.headByTail == nil {
		return
	}
	hi := c.headByTail[tailID]
	if hi == nil {
		hi = newHeadIndex()
		c.headByTail[tailID] = hi
	}
	hi.insert(headID, projected)
}

// onEdgeDeletedLocked maintains the per-tail head index after a successful
// edges.delete (or before a flushFunc deleteLocked). The head argument is the
// original S key the caller already has in hand, so we never have to resolve it
// through the dict, which matters because dict refs are released by deleteLocked.
// Caller must hold c.mu.
func (c *GraphCache[S, T]) onEdgeDeletedLocked(tailID, headID vertexID, head S) {
	if c.headByTail == nil {
		return
	}
	hi, ok := c.headByTail[tailID]
	if !ok {
		return
	}
	if empty := hi.delete(headID, c.prefixExtract(head)); empty {
		delete(c.headByTail, tailID)
	}
}

// headIndexOnFlushDeleteLocked returns the onDelete callback handed to
// edgeCache.flushFunc. It captures head S BEFORE deleteLocked runs (flushFunc
// invokes the callback first), so resolveID is guaranteed to succeed. Returns
// nil when the head index is disabled, in which case flushFunc skips the call
// entirely. Caller must hold c.mu.
func (c *GraphCache[S, T]) headIndexOnFlushDeleteLocked() func(tailID, headID vertexID) {
	if c.headByTail == nil {
		return nil
	}
	return func(tailID, headID vertexID) {
		head, ok := c.edges.resolveID(headID)
		if !ok {
			return
		}
		c.onEdgeDeletedLocked(tailID, headID, head)
	}
}

// disableHeadIndexForTesting drops the per-tail head index so
// ScanEdgesByPrefix falls back to the v1 materialise-and-sort path. It exists
// so regression tests and before/after benchmarks can exercise the fallback
// under identical data. Not part of the public API.
func (c *GraphCache[S, T]) disableHeadIndexForTesting() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.headByTail = nil
}
