package graphcache

import "time"

// onVerticesEvicted keeps all vertex-owned side structures in sync with a batch
// of vertex cache evictions. It is installed as cache.Cache.SetOnEvictMany and
// may be invoked by Delete, DeleteMany, Clear, or Flush (a single-key Delete
// arrives here as a one-element slice). Each underlying structure (dict, prefix
// radix, search index) is updated under a single one of its own locks for the
// whole batch, so a namespace-wide or TTL-flush delete pays one acquisition per
// structure instead of one per key (#738). Every production vertex mutation
// and GC path currently holds GraphCache.mu when this synchronous hook fires;
// the hook itself must not acquire that lock. This matters if the search index
// pointer is ever replaced while another goroutine is preparing documents.
func (c *GraphCache[S, T]) onVerticesEvicted(keys []S) {
	if len(keys) == 0 {
		return
	}
	if c.dict != nil {
		c.dict.releaseKeys(keys)
	}
	c.deleteVerticesIndexes(keys)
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

// deleteVerticesIndexes removes a batch of keys from the prefix radix and the
// search index, each under one of its own write locks for the whole batch. It
// is shared by onVerticesEvicted (#738).
func (c *GraphCache[S, T]) deleteVerticesIndexes(keys []S) {
	if len(keys) == 0 {
		return
	}
	if c.prefixIndex != nil {
		prefixes := make([]string, len(keys))
		for i, key := range keys {
			prefixes[i] = c.prefixExtract(key)
		}
		c.prefixIndex.deleteMany(prefixes)
	}
	if c.searchIndex != nil {
		c.searchIndex.DeleteMany(keys)
	}
}

// deleteVertexStoragePreindexedLocked removes a vertex slot when the batch
// owns the final Search projection. Only a slot that was present owns a
// dictionary reference and prefix entry.
func (c *GraphCache[S, T]) deleteVertexStoragePreindexedLocked(key S) {
	if !c.vertices.DeleteWithoutNotification(key) {
		return
	}
	if c.dict != nil {
		c.dict.releaseKeys([]S{key})
	}
	if c.prefixIndex != nil {
		c.prefixIndex.delete(c.prefixExtract(key))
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
