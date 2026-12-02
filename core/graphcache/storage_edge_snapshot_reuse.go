package graphcache

import (
	"math"

	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphstore"
)

// CoveredSnapshotAddReuse ties the exact permitted Graph delta to the
// in-memory acknowledgment of its one certified pending owner.
type CoveredSnapshotAddReuse struct {
	begin      func() (func(bool), error)
	insertions func(uint64) (*graphstore.GraphSourceInsertions, error)
}

// SourceInsertions gives the allowed additions to the original Graph.
func (r *CoveredSnapshotAddReuse) SourceInsertions(generation uint64) (*graphstore.GraphSourceInsertions, error) {
	return r.insertions(generation)
}

// Begin holds the old reader until the caller reports definite selection.
func (r *CoveredSnapshotAddReuse) Begin() (finish func(selected bool), err error) {
	return r.begin()
}

// coveredSnapshotAddReuse names the one resident bucket whose durable base
// will absorb all of its pending Sources. The cold-base scan supplies the
// bucket, reader and exact canonical fold on the certified active revision.
type coveredSnapshotAddReuse[S comparable, T any] struct {
	owner   *StoredEdgeAddOwner[S, T]
	key     graphstore.EdgeKey[S]
	bucket  *weight
	pending *pendingStoredEdgeReader[S, T]
	fold    graph.EdgeSummary
}

func snapshotAddReuseCandidate[S comparable, T any](adds map[EdgeContributionKey[S]]StoredEdgeAddSnapshotSource[S, T]) *coveredSnapshotAddReuse[S, T] {
	var owner *StoredEdgeAddOwner[S, T]
	for _, proof := range adds {
		if owner == nil {
			owner = proof.owner
			if owner == nil || len(owner.buckets) != 1 || len(owner.buckets[0].rows) != len(adds) {
				return nil
			}
		}
		if proof.owner != owner || proof.bucketIndex != 0 || proof.CreatesBucket() {
			return nil
		}
		_, row, _ := proof.Source()
		if !row.Source.Expiration.IsZero() {
			return nil
		}
	}
	if owner == nil {
		return nil
	}
	return &coveredSnapshotAddReuse[S, T]{owner: owner, key: owner.buckets[0].key}
}

// begin acquires the same two Graph locks as a whole-state install. The
// caller keeps its outer serving cut throughout. No DB read or Graph lock
// acquisition takes place in the successful publication callback.
func (r *coveredSnapshotAddReuse[S, T]) begin() (func(bool), error) {
	c := r.owner.cache
	c.mu.Lock()
	c.publicationGate.Lock()
	release := func() {
		c.publicationGate.Unlock()
		c.mu.Unlock()
	}
	if err := c.StorageError(); err != nil {
		release()
		return nil, err
	}
	if c.searchIndex != nil || c.storage != r.owner.storage || c.storage.expectedGeneration != 0 ||
		!c.storage.sourceOrderVerified.Load() || !c.storage.ownsEdgeReaders(c.edges) ||
		c.edges.bucket(r.key.Tail, r.key.Head) != r.bucket || c.storage.hasDetachedReset.Load() {
		release()
		return nil, graphstore.ErrGenerationChanged
	}
	w := r.bucket
	w.mu.Lock()
	owned := r.owner.buckets[0]
	matches := w.cold && w.reader == r.pending && len(w.values) == 0 && !w.storedSummaryInvalid &&
		w.lastHLC == owned.header.HLC && w.lastOrdinal == owned.header.LastOrdinal &&
		w.fold.Count == r.fold.Count && math.Float32bits(w.fold.Weight) == math.Float32bits(r.fold.Weight) &&
		matchesStoredSummary(w.fold, r.fold) && len(w.changes) == len(owned.rows)
	if matches {
		for _, row := range owned.rows {
			change, found := w.changes[row.ID]
			if !found || change.deleted || !change.source.Equal(row.Source) {
				matches = false
				break
			}
		}
	}
	if !matches {
		w.mu.Unlock()
		release()
		return nil, graphstore.ErrGenerationChanged
	}
	closed := false
	return func(selected bool) {
		if closed {
			return
		}
		closed = true
		if selected {
			w.releaseWeightLocked()
			c.resetStorageGenerationMaintenanceLocked()
		}
		w.mu.Unlock()
		release()
	}, nil
}
