package graphcache

import "github.com/anaregdesign/lantern/core/search"

// VertexCount returns the applied physical Vertex count under an RLock.
// Elapsed entries remain counted until reclamation.
func (c *GraphCache[S, T]) VertexCount() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.vertexCountLocked()
}

func (c *GraphCache[S, T]) vertexCountLocked() int {
	if c.storage != nil {
		return c.storage.vertexCount
	}
	return c.vertices.Count()
}

// EdgeCount returns the live (tail, head) edge count under an RLock. Like
// VertexCount it is intended for periodic gauge sampling, not hot paths.
func (c *GraphCache[S, T]) EdgeCount() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.edges.count()
}

// VertexHLCCount reports resident per-key LWW watermarks. Storage-backed
// graphs read acknowledged cold clocks from durable metadata. Use
// CausalMetadataStats to count all retained causal identities.
func (c *GraphCache[S, T]) VertexHLCCount() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.vertexHLC)
}

// VertexHLCHighWater reports the largest resident watermark count observed
// before a GC sweep or a committed publication drain (#727). The
// count is monotonic over the GraphCache's lifetime. It is zero before any
// such observation and does not measure retained heap.
func (c *GraphCache[S, T]) VertexHLCHighWater() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.vertexHLCHighWater
}

// CausalBarrierCounts reports retained accepted-expired Put LWW floors for
// vertices and edges. TTL GC preserves these barriers even after their
// payloads expire.
func (c *GraphCache[S, T]) CausalBarrierCounts() (vertices, edges int) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.vertexBarrierCount, len(c.edgeCausalBarriers)
}

// CapacityFootprint returns the identities retained by the live graph or by
// accepted-expired/expired-live Put causal barriers under one lock sample.
// The counts remain deliberately conservative for the legacy live soft-cap
// contract: an additive edge that also carries a barrier is counted twice.
// CausalMetadataStats separately accounts the exact identity union across live
// HLC floors, Put barriers, and Delete tombstones.
func (c *GraphCache[S, T]) CapacityFootprint() (vertices, edges int) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.vertexCountLocked() + c.vertexBarrierCount, c.edges.count() + len(c.edgeCausalBarriers)
}

// SearchIndexStats returns the current number of distinct terms and indexed
// documents in the optional search index. Both values are 0 when the search
// index is disabled. Safe for concurrent use; intended for Prometheus gauge
// sampling.
func (c *GraphCache[S, T]) SearchIndexStats() (terms, docs int) {
	stats := c.SearchIndexMemoryStats()
	return stats.LiveTerms, stats.Documents
}

// SearchIndexMemoryStats returns the complete index capacity/health snapshot.
func (c *GraphCache[S, T]) SearchIndexMemoryStats() search.IndexMemoryStats {
	idx, _, _ := c.lockSearchView()
	if idx == nil {
		return search.IndexMemoryStats{}
	}
	defer c.searchCommitMu.RUnlock()
	return idx.MemoryStats()
}
