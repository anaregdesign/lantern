package graphcache

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphstore"
)

type omittedEdgeRead[S comparable] struct {
	view      *graphstore.ReadView
	endpoints omittedEdgeEndpoints[S]
	incidence *pendingProtectedEdgeIncidence[S]
}

func (r omittedEdgeRead[S]) close() error {
	if r.incidence != nil {
		defer r.incidence.mu.RUnlock()
	}
	if r.view != nil {
		return r.view.Close()
	}
	return nil
}

// Pin any omitted Edge headers and endpoint slots before the weight locks.
// The graph lock holds their structure while the current cut is borrowed.
func (c *GraphCache[S, T]) pinOmittedEdgeEndpointsLocked(buckets []edgeReadBucket[S]) omittedEdgeRead[S] {
	store := c.storage
	if !store.readsOmittedVertexSlots() || !store.topologyRequired || store.expectedGeneration != 0 ||
		store.recoveryExpired || c.StorageError() != nil {
		return omittedEdgeRead[S]{}
	}
	var read omittedEdgeRead[S]
	open := func() bool {
		if read.view != nil {
			return true
		}
		read.incidence = &store.pendingProtectedIncidence
		read.incidence.mu.RLock()
		var err error
		read.view, err = store.read()
		if err != nil {
			_ = store.fence(err)
			return false
		}
		read.endpoints = make(omittedEdgeEndpoints[S])
		return true
	}
	ctx := context.Background()
	var checkedFloors bool
	for i := range buckets {
		bucket := &buckets[i]
		if bucket.weight == nil {
			if !c.usesSettledUnprojectedEdgeHeadersLocked() {
				continue
			}
			if !open() {
				return read
			}
			if !checkedFloors {
				acknowledged := store.edgeFloors.Load()
				witness, err := read.view.EdgeTombstoneWitness(ctx)
				if err != nil {
					_ = store.fence(err)
					return read
				}
				if acknowledged == nil || witness != acknowledged.witness {
					continue // The writer still owns its unacknowledged cut.
				}
				census, err := read.view.EdgeFloorCensus(ctx)
				if err != nil || census != acknowledged.census {
					if err == nil {
						err = fmt.Errorf("%w: settled Edge read differs from its floor census", graphstore.ErrInvalidRow)
					}
					_ = store.fence(err)
					return read
				}
				checkedFloors = true
			}
			header, found, err := c.readSettledEdgeHeaderWithIncidenceLocked(ctx, read.view, bucket.key)
			if err != nil && !errors.Is(err, errStoredEdgeAddNeedsOwner) && !errors.Is(err, graphstore.ErrGenerationChanged) {
				_ = store.fence(err)
				return read
			}
			bucket.storedHeader, bucket.hasStoredHeader = header, found && err == nil
			continue
		}
		if store.hasDetachedReset.Load() {
			continue
		}
		for _, key := range [...]S{bucket.key.Tail, bucket.key.Head} {
			if _, checked := read.endpoints[key]; checked || c.appliedVertexSlotLocked(key).kind != appliedVertexMissing {
				continue
			}
			if !open() {
				return read
			}
			pending := c.capturePendingEndpointHeadersLocked(key)
			row, present, err := c.readOmittedVertexOnCutLocked(ctx, read.view, key, nil, true, pending, false)
			// An Edge read can see a graph-first topology edit before its WAL.
			if err != nil && !errors.Is(err, ErrStoredVertexPutPreimage) && !errors.Is(err, errStoredEndpointIncidenceMismatch) {
				_ = store.fence(err)
				read.endpoints = nil
				return read
			}
			read.endpoints[key] = storedEdgeEndpointBefore{
				meta:    graphstore.VertexMetadata{HLC: row.HLC, Expiration: row.Expiration},
				present: err == nil && present,
			}
		}
	}
	return read
}

func (c *GraphCache[S, T]) settledEdgeDetailOnCutLocked(cut *graphstore.ReadView, key EdgeKey[S], header graphstore.Edge, now time.Time) EdgeDetail {
	if c.StorageError() != nil {
		return EdgeDetail{}
	}
	store := c.storage
	for _, endpoint := range [...]S{key.Tail, key.Head} {
		slot := c.appliedVertexSlotLocked(endpoint)
		switch slot.kind {
		case appliedVertexOwnedAbsence:
			return EdgeDetail{}
		case appliedVertexWarm:
			if !cache.IsLiveAt(slot.expiration, now) {
				return EdgeDetail{}
			}
		default:
			live, err := store.rows.HasVertexAt(cut.Rows(), endpoint, now)
			if err != nil {
				_ = store.fence(err)
				return EdgeDetail{}
			}
			if !live {
				return EdgeDetail{}
			}
		}
	}
	entry := graphstore.EdgeEntry[S]{Key: graphstore.EdgeKey[S](key), Edge: header}
	summary, err := store.rows.LiveSourceSummary(context.Background(), cut.Rows(), entry, now, true)
	if err != nil {
		_ = store.fence(err)
		return EdgeDetail{}
	}
	if summary.Weight == 0 {
		return EdgeDetail{}
	}
	return EdgeDetail{Weight: summary.Weight, Expiration: summary.Expiration(), Found: true}
}

// The caller holds the weight lock and the checked endpoint pin. Resident
// weights already own their complete postimage; a cold bucket needs its
// exact committed header or a journal that can read this same pin.
func (c *GraphCache[S, T]) edgeDetailOnOmittedCutLocked(cut *graphstore.ReadView, key EdgeKey[S], bucket *weight, now time.Time) EdgeDetail {
	store := c.storage
	if store.hasPendingEdgeFloor(key) || store.hasContributionEdgeDependencyLocked(key) {
		return EdgeDetail{}
	}
	if !bucket.cold {
		weight, expiration, found := bucket.snapshotLockedAt(now, nil)
		if !found {
			return EdgeDetail{}
		}
		return EdgeDetail{Weight: weight, Expiration: expiration, Found: true}
	}

	physical := graphstore.EdgeKey[S](key)
	header, present, err := store.rows.GetEdge(cut.Snapshot, cut.Generation, physical)
	if err != nil {
		_ = store.fence(err)
		return EdgeDetail{}
	}
	var summary graph.EdgeSummary
	switch reader := bucket.reader.(type) {
	case *pendingStoredEdgeReader[S, T]:
		if reader.base.store != store || reader.base.key != physical {
			return EdgeDetail{}
		}
		summary, err = reader.summaryOnCut(cut, header, present, now)
	case nil:
		if !present || header.HLC != bucket.lastHLC || header.LastOrdinal != bucket.lastOrdinal ||
			len(bucket.changes) != 0 || !store.ownsEdgeReaders(c.edges) {
			return EdgeDetail{}
		}
		entry := graphstore.EdgeEntry[S]{Key: physical, Edge: header}
		summary, err = store.rows.LiveSourceSummary(context.Background(), cut.Rows(), entry, now, true)
	default:
		return EdgeDetail{}
	}
	if err != nil {
		_ = store.fence(err)
		return EdgeDetail{}
	}
	if summary.Weight == 0 {
		return EdgeDetail{}
	}
	return EdgeDetail{Weight: summary.Weight, Expiration: summary.Expiration(), Found: true}
}
