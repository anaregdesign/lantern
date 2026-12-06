package graphcache

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
)

// ErrStoredEdgePutEndpointUnproved leaves an implicit Edge Put on the applied
// path when a clean selected Vertex preimage cannot own its endpoint effects.
var ErrStoredEdgePutEndpointUnproved = errors.New("graphcache: unproved implicit Edge Put endpoint")

type storedEdgePutEndpoints[S comparable, T any] struct {
	cache     *GraphCache[S, T]
	store     *storageResidency[S, T]
	lineage   uint64
	endpoints []storedEdgePutEndpoint[S]
}

type storedEdgePutEndpoint[S comparable] struct {
	key        S
	before     storedVertexPhysicalRow
	degree     *graphstore.TopologyDegree
	borrowed   protectedEdgeHeaderOwners[S]
	expiration time.Time
	omitted    bool
	write      bool
	promote    bool
}

// A successful live Put is the only effect that can create or revive an
// endpoint. The first such input supplies its lifetime, independently of
// the last reset of any Edge sharing that endpoint.
func (c *GraphCache[S, T]) planStoredEdgePutEndpointsLocked(
	ctx context.Context, view *graphstore.ReadView, items []EdgeItem[S], outcomes []PutOutcome, at time.Time,
	projectedNew []EdgeKey[S], owners []*StoredEdgeAddOwner[S, T], disjoint bool,
) (*storedEdgePutEndpoints[S, T], error) {
	borrowed, err := c.borrowProtectedEdgeWriteIncidenceLocked(view, items, owners)
	if errors.Is(err, ErrStoredVertexPutPreimage) {
		return nil, ErrStoredEdgePutEndpointUnproved
	}
	if err != nil {
		return nil, err
	}
	if len(borrowed) != 0 {
		if !c.readsCommittedEndpointIncidenceLocked() {
			return nil, ErrStoredEdgePutEndpointUnproved
		}
		incidence := &c.storage.pendingProtectedIncidence
		incidence.mu.RLock()
		defer incidence.mu.RUnlock()
	}
	scope := endpointIncidenceCommitted
	if disjoint && len(owners) == 0 && c.storage.hasDetachedReset.Load() && c.releasesFiniteConnectedVerticesLocked() {
		scope = endpointIncidenceDisjointReset
	}
	plan := &storedEdgePutEndpoints[S, T]{cache: c, store: c.storage, lineage: view.Lineage()}
	positions := make(map[S]int)
	observe := func(key S) (*storedEdgePutEndpoint[S], error) {
		if i, found := positions[key]; found {
			return &plan.endpoints[i], nil
		}
		if len(plan.endpoints) == 0 {
			if err := c.checkAppliedVertexTombstoneWitness(ctx, view); err != nil {
				return nil, err
			}
		}
		entry, err := c.readStoredEdgePutEndpointLocked(ctx, view, key, at, borrowed[key], scope)
		if err != nil {
			return nil, err
		}
		positions[key] = len(plan.endpoints)
		plan.endpoints = append(plan.endpoints, entry)
		return &plan.endpoints[len(plan.endpoints)-1], nil
	}
	for i, item := range items {
		if item.NoEndpointCreation || outcomes[i] != PutOutcomeAppliedAndLive {
			continue
		}
		for _, key := range [...]S{item.Tail, item.Head} {
			endpoint, err := observe(key)
			if err != nil {
				return nil, err
			}
			if endpoint.write || endpoint.before.preimage.lifetime(at).live {
				continue
			}
			if c.searchIndex != nil {
				// The RAM Search path accepts the graph edit even on an index
				// budget failure. Leave that path in charge of its projection.
				return nil, ErrStoredEdgePutEndpointUnproved
			}
			endpoint.write = true
			endpoint.expiration = item.Expiration
		}
	}
	for _, edge := range projectedNew {
		for _, key := range [...]S{edge.Tail, edge.Head} {
			endpoint, err := observe(key)
			if err != nil {
				return nil, err
			}
			// A first projected bucket needs an existing isolated slot.
			// An already connected omission remains owned by storage.
			endpoint.promote = endpoint.omitted && !endpoint.write && endpoint.degree != nil && *endpoint.degree == (graphstore.TopologyDegree{})
		}
	}
	if len(plan.endpoints) == 0 {
		return nil, nil
	}
	return plan, ctx.Err()
}

func (c *GraphCache[S, T]) readStoredEdgePutEndpointLocked(
	ctx context.Context, view *graphstore.ReadView, key S, at time.Time, borrowed protectedEdgeHeaderOwners[S], scope endpointIncidenceView,
) (storedEdgePutEndpoint[S], error) {
	entry := storedEdgePutEndpoint[S]{key: key}
	if err := ctx.Err(); err != nil {
		return entry, err
	}
	proof, err := c.readStoredLogicalEndpointLocked(ctx, view, key, at, true, scope)
	if errors.Is(err, ErrStoredVertexPutPreimage) || errors.Is(err, ErrStoredVertexAbsencePending) || proof.ownedAbsence {
		return entry, ErrStoredEdgePutEndpointUnproved
	}
	if err != nil {
		return entry, err
	}
	before := proof.before
	entry.omitted = before.present && c.appliedVertexSlotLocked(key).kind == appliedVertexMissing
	entry.degree = proof.degree
	connected := entry.degree != nil && *entry.degree != (graphstore.TopologyDegree{})
	if len(borrowed) != 0 {
		physical, applied, err := c.protectedEdgeWriteEndpointDegreesLocked(ctx, view, key, borrowed, entry.degree)
		if errors.Is(err, ErrStoredVertexPutPreimage) {
			return entry, ErrStoredEdgePutEndpointUnproved
		}
		if err != nil {
			return entry, c.onlineStorageError(ctx, err)
		}
		// Borrowed headers can qualify a connected omission but do not
		// belong in the Put's selected degree or its row writer.
		entry.degree, entry.borrowed = &physical, borrowed
		connected = applied != (graphstore.TopologyDegree{})
	}
	if entry.omitted && connected {
		if err := c.checkConnectedVertexFloorsOnCutLocked(ctx, view, key); errors.Is(err, ErrStoredVertexPutPreimage) {
			return entry, ErrStoredEdgePutEndpointUnproved
		} else if err != nil {
			return entry, c.onlineStorageError(ctx, err)
		}
	}
	store := c.storage
	physical, err := store.readVertexFloors(view.Snapshot, view.Generation, key, storedVertexBefore{
		meta: before.meta, present: before.present, receiptHeader: before.receiptHeader,
	})
	if err == nil {
		entry.before, err = store.checkedVertexRowFromMetadata(ctx, view, key, physical)
	}
	if err != nil {
		return entry, c.onlineStorageError(ctx, err)
	}
	return entry, nil
}

// storeRows borrows the writer's original cut. Leaving the plan immutable
// allows Tarp to prepare the exact same rows more than once.
func (p *storedEdgePutEndpoints[S, T]) storeRows(
	ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, batch graphstore.Writer, fresh bool,
) error {
	if p == nil {
		return nil
	}
	mismatch := func(err error) error {
		if fresh {
			return &storedWritePreimageMismatch{cause: err}
		}
		return err
	}
	// A physical copy keeps the lineage. Compare the original scoped rows
	// against the writer's generation, including on a retained retry.
	if view.Database() != p.store.db || view.Lineage() != p.lineage {
		return mismatch(graphstore.ErrGenerationChanged)
	}
	if err := p.cache.checkAppliedVertexTombstoneWitness(ctx, view); err != nil {
		return err
	}
	for _, endpoint := range p.endpoints {
		if err := ctx.Err(); err != nil {
			return err
		}
		before, err := p.store.checkedVertexRow(ctx, view, endpoint.key)
		if err != nil {
			return err
		}
		if before != endpoint.before {
			return mismatch(fmt.Errorf("%w: implicit Edge Put Vertex preimage changed", graphstore.ErrInvalidRow))
		}
		if endpoint.degree != nil {
			degree, err := p.cache.storedTopologyDegreeOnCutLocked(view, endpoint.key)
			if err != nil {
				return err
			}
			if fresh && degree != *endpoint.degree {
				return mismatch(fmt.Errorf("%w: implicit Edge Put endpoint incidence changed", graphstore.ErrInvalidRow))
			}
			if err := p.cache.checkCommittedEndpointAdjacencyLocked(ctx, view, endpoint.key, degree); err != nil {
				return err
			}
			if fresh && len(endpoint.borrowed) != 0 {
				incidence := &p.store.pendingProtectedIncidence
				incidence.mu.RLock()
				_, _, err := p.cache.protectedEdgeWriteEndpointDegreesLocked(ctx, view, endpoint.key, endpoint.borrowed, &degree)
				incidence.mu.RUnlock()
				if errors.Is(err, ErrStoredVertexPutPreimage) {
					return mismatch(err)
				}
				if err != nil {
					return err
				}
			}
		}
		if endpoint.write {
			row := graphstore.Vertex[T]{Expiration: endpoint.expiration, HLC: endpoint.before.preimage.meta.HLC}
			if err := rows.PutVertex(batch, view.Generation, endpoint.key, row); err != nil {
				return err
			}
		}
	}
	return nil
}

// applyLocked installs the selected or retained endpoints without adopting an
// Edge clock or changing either Vertex floor. An omitted row was already
// counted and owns its prefix entry.
func (p *storedEdgePutEndpoints[S, T]) applyLocked(_ bool) {
	if p == nil {
		return
	}
	c := p.cache
	var implicit T
	for _, endpoint := range p.endpoints {
		switch {
		case endpoint.write:
			key := c.dict.canonicalKey(endpoint.key)
			c.retainColdVertexClockLocked(key, endpoint.before.preimage.meta.HLC)
			if endpoint.omitted {
				c.vertices.PutWithExpiration(key, implicit, endpoint.expiration)
			} else {
				c.upsertVertexStorageLocked(key, implicit, endpoint.expiration)
			}
		case endpoint.promote:
			c.materializeOmittedEndpointLocked(endpoint.key, endpoint.before.preimage.meta.Expiration)
		}
	}
}

// storagePublishedLocked consumes only this operation's selected postimages.
// Edge topology and floor acknowledgment precedes descriptor retirement.
func (p *storedEdgePutEndpoints[S, T]) storagePublishedLocked() (err error) {
	if p == nil {
		return nil
	}
	var writes, settled []S
	for _, endpoint := range p.endpoints {
		if endpoint.write {
			writes = append(writes, endpoint.key)
		}
		if endpoint.write || endpoint.promote {
			settled = append(settled, endpoint.key)
		}
	}
	if len(settled) == 0 {
		return nil
	}
	c := p.cache
	view, err := p.store.read()
	if err != nil {
		return p.store.fence(err)
	}
	defer func() {
		if closeErr := view.Close(); closeErr != nil {
			err = errors.Join(err, p.store.fence(closeErr))
		}
	}()
	if view.Lineage() != p.lineage {
		return p.store.fence(graphstore.ErrGenerationChanged)
	}
	for _, endpoint := range p.endpoints {
		if !endpoint.write {
			continue
		}
		if err := p.checkSelectedEndpointLocked(view, endpoint); err != nil {
			return p.store.fence(err)
		}
	}
	c.releasePublishedVerticesOnCutLocked(writes, view)
	return c.storageVerticesSettledOnCutLocked(context.Background(), settled, nil, view, true)
}

func (p *storedEdgePutEndpoints[S, T]) checkSelectedEndpointLocked(view *graphstore.ReadView, endpoint storedEdgePutEndpoint[S]) error {
	key := endpoint.key
	stamp := endpoint.before.preimage.meta.HLC
	slot := p.cache.appliedVertexSlotLocked(key)
	if slot.kind != appliedVertexWarm || !slot.expiration.Equal(endpoint.expiration) || p.cache.vertexHLC[key] != stamp {
		return fmt.Errorf("%w: applied implicit Edge Put endpoint changed", graphstore.ErrInvalidRow)
	}
	rows := p.store.rows
	row, found, err := rows.GetVertexBytes(view.Snapshot, view.Generation, key)
	if err != nil {
		return err
	}
	if !found || row.HLC != stamp || !row.Expiration.Equal(endpoint.expiration) {
		return fmt.Errorf("%w: selected implicit Edge Put endpoint differs from its postimage", graphstore.ErrInvalidRow)
	}
	var implicit T
	for _, value := range [...]T{implicit, slot.value} {
		matches, err := rows.ValueMatches(value, row.Value)
		if err != nil {
			return err
		}
		if !matches {
			return fmt.Errorf("%w: selected implicit Edge Put endpoint payload changed", graphstore.ErrInvalidRow)
		}
	}
	return nil
}

func (p *storedEdgePutEndpoints[S, T]) touches(match func(S) bool) bool {
	if p != nil {
		for _, endpoint := range p.endpoints {
			if endpoint.write && match(endpoint.key) {
				return true
			}
		}
	}
	return false
}

func (p *storedEdgePutEndpoints[S, T]) dependsOn(match func(S) bool) bool {
	if p != nil {
		for _, endpoint := range p.endpoints {
			if match(endpoint.key) {
				return true
			}
		}
	}
	return false
}
