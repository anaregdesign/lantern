package graphcache

import (
	"context"
	"sync"

	"github.com/anaregdesign/lantern/core/graphstore"
)

// Only accepted protected Adds with a shared, unpublished header contribute
// here. Each entry belongs to its original WAL owner. A borrowed read holds
// mu before selecting its pin and through the fold, so acknowledging an Add
// cannot release the journal needed by that pin.
type pendingProtectedEdgeIncidence[S comparable] struct {
	mu         sync.RWMutex
	byEndpoint map[S]map[EdgeKey[S]]map[*storedEdgeAddOwnership]struct{}
}

func (s *stagedEdgeAdd[S, T]) commitProtectedIncidenceLocked() {
	store := s.cache.storage
	if !s.retainedIncidence || s.storedOwner == nil || !store.readsOmittedVertexSlots() || !store.topologyRequired {
		return
	}
	incidence := &store.pendingProtectedIncidence
	incidence.mu.Lock()
	defer incidence.mu.Unlock()
	for _, bucket := range s.storedOwner.buckets {
		if bucket.edgeOnly && bucket.sharedHeader {
			incidence.retain(EdgeKey[S](bucket.key), s.storedOwner.token)
		}
	}
}

func (p *pendingProtectedEdgeIncidence[S]) retain(key EdgeKey[S], owner *storedEdgeAddOwnership) {
	if p.byEndpoint == nil {
		p.byEndpoint = make(map[S]map[EdgeKey[S]]map[*storedEdgeAddOwnership]struct{})
	}
	for _, endpoint := range [...]S{key.Tail, key.Head} {
		buckets := p.byEndpoint[endpoint]
		if buckets == nil {
			buckets = make(map[EdgeKey[S]]map[*storedEdgeAddOwnership]struct{})
			p.byEndpoint[endpoint] = buckets
		}
		owners := buckets[key]
		if owners == nil {
			owners = make(map[*storedEdgeAddOwnership]struct{})
			buckets[key] = owners
		}
		owners[owner] = struct{}{}
	}
}

func (p *pendingProtectedEdgeIncidence[S]) release(key EdgeKey[S], owner *storedEdgeAddOwnership) {
	for _, endpoint := range [...]S{key.Tail, key.Head} {
		buckets := p.byEndpoint[endpoint]
		owners := buckets[key]
		delete(owners, owner)
		if len(owners) == 0 {
			delete(buckets, key)
		}
		if len(buckets) == 0 {
			delete(p.byEndpoint, endpoint)
		}
	}
	if len(p.byEndpoint) == 0 {
		p.byEndpoint = nil
	}
}

// Reconcile only currently applied, still unpublished headers that have at
// least one exact protected Source owner. Each Edge adds at most one credit
// per direction even if more than one operation owns the header.
func (c *GraphCache[S, T]) protectedEdgeIncidenceOnCutLocked(ctx context.Context, view *graphstore.ReadView, endpoint S, degree graphstore.TopologyDegree) (graphstore.TopologyDegree, error) {
	store := c.storage
	for edge, owners := range store.pendingProtectedIncidence.byEndpoint[endpoint] {
		bucket := c.edges.bucket(edge.Tail, edge.Head)
		if bucket == nil || store.hasPendingEdgeFloor(edge) || store.hasContributionEdgeDependencyLocked(edge) {
			continue
		}
		owned, err := c.proveProtectedPendingHeaderLocked(ctx, view, edge, bucket, owners)
		if err != nil {
			return graphstore.TopologyDegree{}, err
		}
		if owned {
			if edge.Tail == endpoint {
				degree.Out++
			}
			if edge.Head == endpoint {
				degree.In++
			}
		}
	}
	return degree, nil
}

func (c *GraphCache[S, T]) proveProtectedPendingHeaderLocked(ctx context.Context, view *graphstore.ReadView, edge EdgeKey[S], bucket *weight, owners map[*storedEdgeAddOwnership]struct{}) (bool, error) {
	bucket.mu.Lock()
	defer bucket.mu.Unlock()
	pending, ok := bucket.reader.(*pendingStoredEdgeReader[S, T])
	if !ok || !pending.created || !pending.sharedHeader || pending.reset != nil || pending.pruneExpired ||
		pending.header != (graphstore.Edge{}) || pending.base.store != c.storage || pending.base.key != graphstore.EdgeKey[S](edge) {
		return false, nil
	}
	for _, row := range pending.sources {
		if _, owned := owners[row.owner]; !owned {
			continue
		}
		change, present := bucket.changes[row.ID]
		if row.before != nil || !present || change.deleted || !change.source.Equal(row.Source) {
			continue
		}
		header, found, err := c.storage.rows.GetEdge(view.Snapshot, view.Generation, pending.base.key)
		if err != nil || found {
			return false, err
		}
		if err := pending.validateBase(ctx, view, header, found); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}
