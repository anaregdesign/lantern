package graphcache

import (
	"cmp"
	"context"
	"math"
	"slices"
	"time"

	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphstore"
)

// CoveredSnapshotAddReuse ties the exact permitted Graph delta to the
// in-memory acknowledgment of its certified, disjoint pending owners.
type CoveredSnapshotAddReuse struct {
	begin      func() (func(bool), error)
	insertions func(uint64) (*graphstore.GraphSourceInsertions, error)
	owners     int
	earliest   time.Time
}

// OwnerCount names the exact number of complete Graph WAL owners in this proof.
func (r *CoveredSnapshotAddReuse) OwnerCount() int {
	if r == nil {
		return 0
	}
	return r.owners
}

// liveAt uses the receiver's fixed Snapshot application time. If any
// owned Source was elapsed at that cut, normal restore must normalize it.
func (r *CoveredSnapshotAddReuse) liveAt(at time.Time) bool {
	return r != nil && !at.IsZero() && (r.earliest.IsZero() || at.Before(r.earliest))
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
	owner          *StoredEdgeAddOwner[S, T]
	ownerIndex     int
	bucket         *weight
	pending        *pendingStoredEdgeReader[S, T]
	fold           graph.EdgeSummary
	tailID, headID vertexID
}

// The cold-base scan certifies each affected bucket on one active revision.
// The certificate contains only the disjoint buckets named by complete owners.
type coveredSnapshotAddReuse[S comparable, T any] struct {
	ownerCount int
	earliest   time.Time
	byKey      map[graphstore.EdgeKey[S]]int
	buckets    []coveredSnapshotAddBucket[S, T]
}

func snapshotAddReuseCandidate[S comparable, T any](adds map[EdgeContributionKey[S]]StoredEdgeAddSnapshotSource[S, T]) *coveredSnapshotAddReuse[S, T] {
	var cache *GraphCache[S, T]
	var storage *storageResidency[S, T]
	owners := make(map[*StoredEdgeAddOwner[S, T]]struct{})
	bucketCount := 0
	for _, proof := range adds {
		owner := proof.owner
		if owner == nil || len(owner.buckets) == 0 {
			return nil
		}
		if _, seen := owners[owner]; seen {
			continue
		}
		if len(owners) == 0 {
			cache, storage = owner.cache, owner.storage
		}
		if owner.cache != cache || owner.storage != storage || len(owner.buckets) > len(adds)-bucketCount {
			return nil
		}
		owners[owner] = struct{}{}
		bucketCount += len(owner.buckets)
	}
	if bucketCount == 0 {
		return nil
	}
	reuse := &coveredSnapshotAddReuse[S, T]{
		ownerCount: len(owners), byKey: make(map[graphstore.EdgeKey[S]]int, bucketCount),
		buckets: make([]coveredSnapshotAddBucket[S, T], 0, bucketCount),
	}
	count := 0
	for owner := range owners {
		for i, bucket := range owner.buckets {
			_, overlap := reuse.byKey[bucket.key]
			if overlap || bucket.sharedHeader || len(bucket.rows) == 0 {
				return nil
			}
			reuse.byKey[bucket.key] = len(reuse.buckets)
			reuse.buckets = append(reuse.buckets, coveredSnapshotAddBucket[S, T]{owner: owner, ownerIndex: i})
			for j, row := range bucket.rows {
				identity := EdgeContributionKey[S]{Tail: bucket.key.Tail, Head: bucket.key.Head, ContribID: row.ID.ContribID}
				proof, ok := adds[identity]
				if !ok || proof.owner != owner || proof.bucketIndex != i || proof.rowIndex != j {
					return nil
				}
				if deadline := row.Source.Expiration; !deadline.IsZero() && (reuse.earliest.IsZero() || deadline.Before(reuse.earliest)) {
					reuse.earliest = deadline
				}
				count++
			}
		}
	}
	if count != len(adds) {
		return nil
	}
	return reuse
}

// permanentEndpoints limits the finite-Source lane to existing endpoints
// whose liveness cannot change while the private Snapshot is prepared.
func (r *coveredSnapshotAddReuse[S, T]) permanentEndpoints(ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView) (bool, error) {
	for _, proof := range r.buckets {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		key := proof.owner.buckets[proof.ownerIndex].key
		for _, endpoint := range [...]S{key.Tail, key.Head} {
			meta, found, err := rows.GetVertexMetadata(view.Snapshot, view.Generation, endpoint)
			if err != nil || !found || !meta.Expiration.IsZero() {
				return false, err
			}
		}
	}
	return true, ctx.Err()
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
		key := proof.owner.buckets[proof.ownerIndex].key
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
	first := r.buckets[0].owner
	c := first.cache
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
	if c.searchIndex != nil || c.storage != first.storage || c.storage.expectedGeneration != 0 ||
		!c.storage.sourceOrderVerified.Load() || !c.storage.ownsEdgeReaders(c.edges) || c.storage.hasDetachedReset.Load() {
		release()
		return nil, graphstore.ErrGenerationChanged
	}
	// Resolve every identity before taking the first weight lock.
	for _, proof := range r.buckets {
		key := proof.owner.buckets[proof.ownerIndex].key
		tail, head, ok := c.edges.lookupIDs(key.Tail, key.Head)
		if !ok || tail != proof.tailID || head != proof.headID || c.edges.bucket(key.Tail, key.Head) != proof.bucket {
			release()
			return nil, graphstore.ErrGenerationChanged
		}
	}
	for _, proof := range r.buckets {
		proof.bucket.mu.Lock()
		locked++
		if !proof.matches(proof.owner.buckets[proof.ownerIndex]) {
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
