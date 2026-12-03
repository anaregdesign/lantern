package graphcache

import (
	"math"
	"time"

	"github.com/anaregdesign/lantern/core/search"
)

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

// EdgeCount returns the applied structural Edge count. Empty buckets still
// occupy an identity until terminal reclamation removes their headers.
func (c *GraphCache[S, T]) EdgeCount() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.edgeCountLocked()
}

// ResidentEdgeCount returns the number of Edge buckets currently held in
// memory, including temporary buckets with an unpublished accepted effect.
func (c *GraphCache[S, T]) ResidentEdgeCount() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.edges.count()
}

func (c *GraphCache[S, T]) edgeCountLocked() int {
	count := c.edges.count()
	if c.usesSettledUnprojectedEdgeHeadersLocked() {
		count = min(math.MaxInt-count, c.storage.unprojectedEdgeCount) + count
	}
	return count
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
	return c.vertexBarrierCount, c.appliedEdgeBarrierCountLocked()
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
	edgeCount := c.edgeCountLocked()
	edgeBarriers := c.appliedEdgeBarrierCountLocked()
	return c.vertexCountLocked() + c.vertexBarrierCount, edgeCount + min(math.MaxInt-edgeCount, edgeBarriers)
}

func (c *GraphCache[S, T]) appliedEdgeBarrierCountLocked() int {
	if c.hasEdgeFloorReplayLocked() {
		return c.storage.edgeFloorReplayStats.barriers
	}
	if c.storage != nil && c.storage.startupEdgeFloors != nil {
		return int(c.storage.startupEdgeFloors.normalized.Barriers)
	}
	if cut := c.appliedEdgeCensusForStatsLocked(); cut != nil {
		count := int(cut.census.Barriers)
		for _, edit := range c.storage.pendingEdgeFloors {
			count += floorCountChange(edit.before.barrier, edit.after.barrier)
		}
		for _, retirement := range c.storage.contributionEdgeRetirements {
			count += floorCountChange(retirement.before.barrier, retirement.after.barrier)
		}
		return count
	}
	return len(c.edgeCausalBarriers)
}

func (c *GraphCache[S, T]) appliedEdgeCensusForStatsLocked() *appliedEdgeFloorCut {
	store := c.storage
	if store == nil || store.recoveryExpired || store.graphSnapshotReplay {
		return nil
	}
	return store.edgeFloors.Load()
}

func (c *GraphCache[S, T]) appliedEdgeTombstoneMinimumLocked() time.Time {
	store := c.storage
	if c.hasEdgeFloorReplayLocked() {
		return store.edgeFloorReplayStats.oldest
	}
	if store != nil && store.startupEdgeFloors != nil {
		return store.startupEdgeFloors.normalized.OldestDeadline
	}
	if store != nil && !store.recoveryExpired && !store.graphSnapshotReplay {
		if cut := store.edgeFloors.Load(); cut != nil {
			return cut.oldest
		}
	}
	return c.edgeTombstoneMinimumLocked()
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
