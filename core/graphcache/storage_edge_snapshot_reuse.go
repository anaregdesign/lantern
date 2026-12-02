package graphcache

import (
	"cmp"
	"math"
	"slices"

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

// Begin holds the old readers until the caller reports definite selection.
func (r *CoveredSnapshotAddReuse) Begin() (finish func(selected bool), err error) {
	return r.begin()
}

type coveredSnapshotAddBucket[S comparable, T any] struct {
	ownerIndex     int
	bucket         *weight
	pending        *pendingStoredEdgeReader[S, T]
	fold           graph.EdgeSummary
	tailID, headID vertexID
}

// The cold-base scan certifies each affected bucket on one active revision.
// The certificate contains only buckets and Sources defined by the owner.
type coveredSnapshotAddReuse[S comparable, T any] struct {
	owner   *StoredEdgeAddOwner[S, T]
	byKey   map[graphstore.EdgeKey[S]]int
	buckets []coveredSnapshotAddBucket[S, T]
}

func snapshotAddReuseCandidate[S comparable, T any](adds map[EdgeContributionKey[S]]StoredEdgeAddSnapshotSource[S, T]) *coveredSnapshotAddReuse[S, T] {
	var owner *StoredEdgeAddOwner[S, T]
	for _, proof := range adds {
		owner = proof.owner
		break
	}
	if owner == nil || len(owner.buckets) == 0 || len(owner.buckets) > len(adds) {
		return nil
	}
	reuse := &coveredSnapshotAddReuse[S, T]{
		owner: owner, byKey: make(map[graphstore.EdgeKey[S]]int, len(owner.buckets)),
		buckets: make([]coveredSnapshotAddBucket[S, T], len(owner.buckets)),
	}
	count := 0
	for i, bucket := range owner.buckets {
		_, duplicate := reuse.byKey[bucket.key]
		if duplicate || bucket.sharedHeader || len(bucket.rows) == 0 {
			return nil
		}
		reuse.byKey[bucket.key] = i
		reuse.buckets[i].ownerIndex = i
		for j, row := range bucket.rows {
			identity := EdgeContributionKey[S]{Tail: bucket.key.Tail, Head: bucket.key.Head, ContribID: row.ID.ContribID}
			proof, ok := adds[identity]
			if !ok || proof.owner != owner || proof.bucketIndex != i || proof.rowIndex != j || !row.Source.Expiration.IsZero() {
				return nil
			}
			count++
		}
	}
	if count != len(adds) {
		return nil
	}
	return reuse
}

// ready sets the weight-lock order to match GetEdgeDetails. The caller holds
// the Graph lock. Every bucket must have been certified before this point.
func (r *coveredSnapshotAddReuse[S, T]) ready(c *GraphCache[S, T]) bool {
	seen := make(map[*weight]struct{}, len(r.buckets))
	for i := range r.buckets {
		proof := &r.buckets[i]
		if proof.bucket == nil {
			return false
		}
		if _, duplicate := seen[proof.bucket]; duplicate {
			return false
		}
		seen[proof.bucket] = struct{}{}
		key := r.owner.buckets[proof.ownerIndex].key
		tail, head, ok := c.edges.lookupIDs(key.Tail, key.Head)
		if !ok {
			return false
		}
		proof.tailID, proof.headID = tail, head
	}
	slices.SortFunc(r.buckets, func(a, b coveredSnapshotAddBucket[S, T]) int {
		if tail := cmp.Compare(a.tailID, b.tailID); tail != 0 {
			return tail
		}
		return cmp.Compare(a.headID, b.headID)
	})
	r.byKey = nil
	return true
}

// begin takes the Graph and weight locks before the caller enters the log.
// Validation does no DB I/O and the publication callback acquires no locks.
func (r *coveredSnapshotAddReuse[S, T]) begin() (func(bool), error) {
	c := r.owner.cache
	c.mu.Lock()
	c.publicationGate.Lock()
	locked := 0
	release := func() {
		for i := locked - 1; i >= 0; i-- {
			r.buckets[i].bucket.mu.Unlock()
		}
		c.publicationGate.Unlock()
		c.mu.Unlock()
	}
	if err := c.StorageError(); err != nil {
		release()
		return nil, err
	}
	if c.searchIndex != nil || c.storage != r.owner.storage || c.storage.expectedGeneration != 0 ||
		!c.storage.sourceOrderVerified.Load() || !c.storage.ownsEdgeReaders(c.edges) || c.storage.hasDetachedReset.Load() {
		release()
		return nil, graphstore.ErrGenerationChanged
	}
	// Resolve every identity before taking the first weight lock.
	for _, proof := range r.buckets {
		key := r.owner.buckets[proof.ownerIndex].key
		tail, head, ok := c.edges.lookupIDs(key.Tail, key.Head)
		if !ok || tail != proof.tailID || head != proof.headID || c.edges.bucket(key.Tail, key.Head) != proof.bucket {
			release()
			return nil, graphstore.ErrGenerationChanged
		}
	}
	for _, proof := range r.buckets {
		proof.bucket.mu.Lock()
		locked++
		if !proof.matches(r.owner.buckets[proof.ownerIndex]) {
			release()
			return nil, graphstore.ErrGenerationChanged
		}
	}
	closed := false
	return func(selected bool) {
		if closed {
			return
		}
		closed = true
		if selected {
			for _, proof := range r.buckets {
				proof.bucket.releaseWeightLocked()
			}
			c.resetStorageGenerationMaintenanceLocked()
		}
		release()
	}, nil
}

func (p coveredSnapshotAddBucket[S, T]) matches(owned ownedStoredEdgeAppend[S]) bool {
	w := p.bucket
	if !w.cold || w.reader != p.pending || len(w.values) != 0 || w.storedSummaryInvalid ||
		w.lastHLC != owned.header.HLC || w.lastOrdinal != owned.header.LastOrdinal ||
		w.fold.Count != p.fold.Count || math.Float32bits(w.fold.Weight) != math.Float32bits(p.fold.Weight) ||
		!matchesStoredSummary(w.fold, p.fold) || len(w.changes) != len(owned.rows) {
		return false
	}
	for _, row := range owned.rows {
		change, found := w.changes[row.ID]
		if !found || change.deleted || !change.source.Equal(row.Source) {
			return false
		}
	}
	return true
}
