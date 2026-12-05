package graphcache

import (
	"context"
	"fmt"
	"maps"
	"sync"

	"github.com/anaregdesign/lantern/core/graphstore"
)

// Only accepted protected Adds with a shared, unpublished header contribute
// here. Each entry belongs to its original WAL owner. A borrowed read holds
// mu before selecting its pin and through the fold, so acknowledging an Add
// cannot release the journal needed by that pin.
type pendingProtectedEdgeIncidence[S comparable] struct {
	mu         sync.RWMutex
	byEndpoint map[S]protectedEdgeHeaderOwners[S]
}

type protectedEdgeHeaderOwners[S comparable] map[EdgeKey[S]]map[*storedEdgeAddOwnership]struct{}

type protectedPendingHeader[S comparable] struct {
	key             graphstore.EdgeKey[S]
	lineage         uint64
	alreadySelected bool
}

// Each absent physical header in a covered Snapshot has exactly one proven
// original Add row. The endpoint index must name the same owners.
func (p *pendingProtectedEdgeIncidence[S]) coveredBySnapshot(expected map[EdgeKey[S]]*storedEdgeAddOwnership) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for endpoint, buckets := range p.byEndpoint {
		for key, owners := range buckets {
			if endpoint != key.Tail && endpoint != key.Head || expected[key] == nil || len(owners) != 1 {
				return false
			}
			if _, found := owners[expected[key]]; !found {
				return false
			}
		}
	}
	for key, owner := range expected {
		for _, endpoint := range [...]S{key.Tail, key.Head} {
			if _, found := p.byEndpoint[endpoint][key][owner]; !found {
				return false
			}
		}
	}
	return true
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
		p.byEndpoint = make(map[S]protectedEdgeHeaderOwners[S])
	}
	for _, endpoint := range [...]S{key.Tail, key.Head} {
		buckets := p.byEndpoint[endpoint]
		if buckets == nil {
			buckets = make(protectedEdgeHeaderOwners[S])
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

// The caller holds the graph lock and incidence read lock. Capture the exact
// header identity from each exact journal before entering any resident Vertex
// cache latch. An acknowledgement can retire the journal afterward; the
// actual pin will still determine whether the header needs to be counted.
func (c *GraphCache[S, T]) capturePendingEndpointHeadersLocked(endpoint S) []protectedPendingHeader[S] {
	store := c.storage
	var pending []protectedPendingHeader[S]
	for edge, owners := range store.pendingProtectedIncidence.byEndpoint[endpoint] {
		bucket := c.edges.bucket(edge.Tail, edge.Head)
		if bucket == nil || store.hasPendingEdgeFloor(edge) || store.hasContributionEdgeDependencyLocked(edge) {
			continue
		}
		if proof, ok := c.captureProtectedPendingHeaderLocked(edge, bucket, owners, false); ok {
			pending = append(pending, proof)
		}
	}
	return pending
}

func (c *GraphCache[S, T]) captureProtectedPendingHeaderLocked(edge EdgeKey[S], bucket *weight, owners map[*storedEdgeAddOwnership]struct{}, requireAll bool) (protectedPendingHeader[S], bool) {
	bucket.mu.Lock()
	defer bucket.mu.Unlock()
	pending, ok := bucket.reader.(*pendingStoredEdgeReader[S, T])
	if !ok || !pending.created && !requireAll || !pending.sharedHeader || pending.reset != nil || pending.pruneExpired ||
		pending.header != (graphstore.Edge{}) || pending.base.store != c.storage || pending.base.key != graphstore.EdgeKey[S](edge) {
		return protectedPendingHeader[S]{}, false
	}
	remaining := owners
	if requireAll {
		remaining = maps.Clone(owners)
	}
	for _, row := range pending.sources {
		if _, owned := remaining[row.owner]; !owned {
			continue
		}
		change, present := bucket.changes[row.ID]
		if row.before != nil || !present || change.deleted || !change.source.Equal(row.Source) {
			continue
		}
		if requireAll {
			delete(remaining, row.owner)
			if len(remaining) != 0 {
				continue
			}
		}
		return protectedPendingHeader[S]{key: pending.base.key, lineage: pending.lineage, alreadySelected: !pending.created}, true
	}
	return protectedPendingHeader[S]{}, false
}

// Borrow only the original protected header tokens incident to this write. The
// caller has already matched the complete tracked graph WAL census.
func (c *GraphCache[S, T]) borrowProtectedEdgeWriteIncidenceLocked(view *graphstore.ReadView, items []EdgeItem[S], owners []*StoredEdgeAddOwner[S, T]) (map[S]protectedEdgeHeaderOwners[S], error) {
	if len(owners) == 0 {
		return nil, nil
	}
	borrowed := pendingProtectedEdgeIncidence[S]{}
	endpoints := make(map[S]struct{}, 2*len(items))
	edges := make(map[EdgeKey[S]]struct{}, len(items))
	for _, item := range items {
		endpoints[item.Tail], endpoints[item.Head] = struct{}{}, struct{}{}
		edges[EdgeKey[S]{Tail: item.Tail, Head: item.Head}] = struct{}{}
	}
	for _, owner := range owners {
		if !owner.PreservesEndpoints() || !owner.RequiresIsolatedStorage() || owner.cache != c || owner.storage != c.storage ||
			view.Database() != owner.storage.db || view.Lineage() != owner.lineage {
			return nil, ErrStoredVertexPutPreimage
		}
		for _, bucket := range owner.buckets {
			key := EdgeKey[S](bucket.key)
			if _, overlaps := edges[key]; overlaps {
				return nil, ErrStoredVertexPutPreimage
			}
			_, tail := endpoints[key.Tail]
			_, head := endpoints[key.Head]
			if !tail && !head {
				continue
			}
			if bucket.sharedHeader {
				borrowed.retain(key, owner.token)
			} else if !bucket.floorCut.present {
				return nil, ErrStoredVertexPutPreimage
			}
		}
	}
	return borrowed.byEndpoint, nil
}

// The protected incidence read latch and the graph lock are held. Match the
// entire incident header index and its exact applied Sources before borrowing
// any accepted incidence. A supplied physical degree is already checked on view.
func (c *GraphCache[S, T]) protectedEdgeWriteEndpointDegreesLocked(ctx context.Context, view *graphstore.ReadView, key S,
	expected protectedEdgeHeaderOwners[S], checked *graphstore.TopologyDegree,
) (physical, applied graphstore.TopologyDegree, err error) {
	store := c.storage
	indexed := store.pendingProtectedIncidence.byEndpoint[key]
	if len(indexed) != len(expected) {
		return physical, applied, ErrStoredVertexPutPreimage
	}
	proofs := make([]protectedPendingHeader[S], 0, len(indexed))
	for edge, owners := range indexed {
		bucket := c.edges.bucket(edge.Tail, edge.Head)
		if !maps.Equal(owners, expected[edge]) || bucket == nil || store.hasPendingEdgeFloor(edge) || store.hasContributionEdgeDependencyLocked(edge) {
			return physical, applied, ErrStoredVertexPutPreimage
		}
		proof, ok := c.captureProtectedPendingHeaderLocked(edge, bucket, owners, true)
		if !ok {
			return physical, applied, ErrStoredVertexPutPreimage
		}
		proofs = append(proofs, proof)
	}
	if err := c.checkSettledFiniteVertexIncidenceScopeLocked(view, key, false, true); err != nil {
		return physical, applied, err
	}
	if checked != nil {
		physical = *checked
	} else if physical, err = c.committedEndpointIncidenceLocked(ctx, view, key); err != nil {
		return physical, applied, err
	}
	settled, err := c.settledEndpointIncidenceLocked(ctx, view, key, physical, false)
	if err != nil {
		return physical, applied, err
	}
	applied, err = c.protectedEdgeIncidenceOnCut(ctx, view, key, settled, proofs)
	return physical, applied, err
}

// An applied Edge adds at most one credit per direction while the selected
// cut proves its header absent, even if multiple operations own the header.
func (c *GraphCache[S, T]) protectedEdgeIncidenceOnCut(ctx context.Context, view *graphstore.ReadView, endpoint S, degree graphstore.TopologyDegree, proofs []protectedPendingHeader[S]) (graphstore.TopologyDegree, error) {
	rows := c.storage.rows
	for _, proof := range proofs {
		if view.Database() != c.storage.db || view.Lineage() != proof.lineage {
			return graphstore.TopologyDegree{}, graphstore.ErrGenerationChanged
		}
		edge := proof.key
		header, found, err := rows.GetEdge(view.Snapshot, view.Generation, edge)
		if err != nil {
			return graphstore.TopologyDegree{}, err
		}
		if proof.alreadySelected && !found || found && header != (graphstore.Edge{}) {
			return graphstore.TopologyDegree{}, fmt.Errorf("%w: selected shared Edge header differs from its Add owner", graphstore.ErrInvalidRow)
		}
		if err := checkStoredEdgeTopology(ctx, rows, view, edge, found); err != nil {
			return graphstore.TopologyDegree{}, err
		}
		if found {
			continue
		}
		if edge.Tail == endpoint {
			degree.Out, err = applyEndpointIncidence(degree.Out, 0, 1)
			if err != nil {
				return graphstore.TopologyDegree{}, err
			}
		}
		if edge.Head == endpoint {
			degree.In, err = applyEndpointIncidence(degree.In, 0, 1)
			if err != nil {
				return graphstore.TopologyDegree{}, err
			}
		}
	}
	return degree, nil
}
