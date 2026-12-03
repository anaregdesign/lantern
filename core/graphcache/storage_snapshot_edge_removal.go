package graphcache

import (
	"context"

	"github.com/anaregdesign/lantern/core/graphstore"
)

// BeginSnapshotEdgeRemovalStorageGenerationInstall keeps the old topology and
// D4 intact until the exact staged terminal Delete has been selected.
func (c *GraphCache[S, T]) BeginSnapshotEdgeRemovalStorageGenerationInstall(
	ctx context.Context, candidate *GraphCache[S, T], base *ColdVertexSnapshotBase, removal *graphstore.SnapshotEdgeRemoval[S],
) (*WholeStateInstall[S, T], error) {
	if removal == nil {
		return nil, graphstore.ErrGenerationChanged
	}
	stage, err := c.beginReusedStorageGenerationInstall(candidate, base, nil)
	if err != nil {
		return nil, err
	}
	key, header, count, tombstone := removal.Bucket()
	appliedKey := EdgeKey[S](key)
	if c.storage.vertexOmissionPolicy().sparse() || c.edgeHasFloorsLocked(appliedKey) ||
		c.storage.hasPendingEdgeFloor(appliedKey) || c.storage.hasContributionEdgeDependencyLocked(appliedKey) ||
		!matchesSnapshotRemovedBucket(c.edges.bucket(key.Tail, key.Head), header, count) {
		stage.Abort()
		return nil, graphstore.ErrGenerationChanged
	}
	if err := c.storage.db.WithReadView(func(active *graphstore.ReadView) error {
		if !base.Matches(active) {
			return graphstore.ErrGenerationChanged
		}
		if err := c.storage.checkAppliedEdgeTombstoneCut(ctx, active); err != nil {
			return err
		}
		floors, err := c.storage.rows.ReadEdgeCausalFloors(ctx, active.Rows(), key)
		if err != nil {
			return err
		}
		if floors != (graphstore.EdgeCausalFloors{}) {
			return graphstore.ErrGenerationChanged
		}
		return ctx.Err()
	}); err != nil {
		stage.Abort()
		return nil, err
	}
	stage.commitDescriptors = func() {
		// The exact floor-free header loses its bucket after selection.
		// Transfer the causal identity directly to the selected D4.
		c.removeEdgeBucketLocked(key.Tail, key.Head)
		c.applyEdgeCausalOverlayLocked(appliedKey, edgeCausalOverlay{
			before: edgeCausalPreimage{present: true, header: header},
			after:  edgeCausalPreimage{tombstone: tombstoneEntry{ts: tombstone.HLC, expiration: tombstone.Expiration}},
		})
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
