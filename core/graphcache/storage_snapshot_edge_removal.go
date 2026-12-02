package graphcache

import "github.com/anaregdesign/lantern/core/graphstore"

// BeginSnapshotEdgeRemovalStorageGenerationInstall keeps the old topology and
// D4 intact until the exact staged terminal Delete has been selected.
func (c *GraphCache[S, T]) BeginSnapshotEdgeRemovalStorageGenerationInstall(
	candidate *GraphCache[S, T], base *ColdVertexSnapshotBase, removal *graphstore.SnapshotEdgeRemoval[S],
) (*WholeStateInstall[S, T], error) {
	if removal == nil {
		return nil, graphstore.ErrGenerationChanged
	}
	stage, err := c.beginReusedStorageGenerationInstall(candidate, base, nil)
	if err != nil {
		return nil, err
	}
	key, header, count, tombstone := removal.Bucket()
	if c.storage.vertexOmissionPolicy().sparse() || c.edgeHasFloorsLocked(EdgeKey[S](key)) ||
		!matchesSnapshotRemovedBucket(c.edges.bucket(key.Tail, key.Head), header, count) {
		stage.Abort()
		return nil, graphstore.ErrGenerationChanged
	}
	stage.commitDescriptors = func() {
		// Set D4 while the prior header still owns any causal identity. The
		// ordinary detach then keeps that identity owned by D4 and updates
		// endpoint refs and derived topology without reading either cut.
		c.setEdgeTombstoneLocked(key.Tail, key.Head, tombstone.HLC, tombstone.Expiration)
		c.deleteEdgeLocked(key.Tail, key.Head)
	}
	return stage, nil
}

func matchesSnapshotRemovedBucket(bucket *weight, header graphstore.Edge, count int) bool {
	if bucket == nil {
		return false
	}
	bucket.mu.Lock()
	defer bucket.mu.Unlock()
	return bucket.cold && bucket.reader == nil && len(bucket.changes) == 0 &&
		bucket.lastHLC == header.HLC && bucket.lastOrdinal == header.LastOrdinal && bucket.fold.Count == count
}
