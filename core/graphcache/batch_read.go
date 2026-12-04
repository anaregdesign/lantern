package graphcache

import (
	"context"
	"errors"
	"sort"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphstore"
)

// VisitVertices reads the requested keys in order under one graph cut and TTL
// sample. A load error stops the visit before the unreadable key. The visitor
// may copy values and must not reenter the cache.
func (c *GraphCache[S, T]) VisitVertices(ctx context.Context, keys []S, visit func(S, T, bool)) error {
	if len(keys) == 1 {
		if err := ctx.Err(); err != nil {
			return err
		}
		// A single key needs only the ordinary point read.
		value, found, err := c.ReadVertex(keys[0])
		if err != nil {
			return err
		}
		visit(keys[0], value, found)
		return c.StorageError()
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	now := time.Now()
	if c.storage != nil && len(keys) != 0 {
		return c.visitStoredVerticesLocked(ctx, keys, now, visit)
	}
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return err
		}
		value, found, err := c.vertices.GetAtChecked(key, now)
		if err != nil {
			return err
		}
		visit(key, value, found)
	}
	return c.StorageError()
}

func (c *GraphCache[S, T]) visitStoredVerticesLocked(ctx context.Context, keys []S, now time.Time, visit func(S, T, bool)) error {
	pending, err := c.capturePendingVertexReadHeadersLocked(ctx, keys)
	if err != nil {
		return err
	}
	// Storage publication can cool a warm key without taking c.mu. Keep the
	// applied residency stable across callbacks and pin before yielding any
	// item when this request includes a cold payload.
	return c.vertices.WithResidentRead(func(lookup func(S) (T, time.Time, bool, bool)) (err error) {
		var cut *graphstore.ReadView
		var pinErr error
		sparse := c.storage.readsOmittedVertexSlots()
		for _, key := range keys {
			if err := ctx.Err(); err != nil {
				return err
			}
			_, expiry, present, cold := lookup(key)
			if cold && cache.IsLiveAt(expiry, now) || sparse && !present {
				cut, pinErr = c.storage.read()
				break
			}
		}
		if cut != nil {
			defer func() {
				if closeErr := cut.Close(); closeErr != nil {
					err = errors.Join(err, c.storage.fence(closeErr))
				}
			}()
		}

		var zero T
		for _, key := range keys {
			if err := ctx.Err(); err != nil {
				return err
			}
			value, expiration, present, cold := lookup(key)
			slot := c.appliedVertexSlotFromResidentLocked(key, value, expiration, present, cold)
			if !cache.IsLiveAt(slot.expiration, now) {
				visit(key, zero, false)
				continue
			}
			switch slot.kind {
			case appliedVertexWarm:
				visit(key, slot.value, true)
			case appliedVertexCold:
				if pinErr != nil {
					return c.storage.fence(pinErr)
				}
				row, err := c.storage.readColdVertex(cut.Snapshot, cut.Generation, key, slot.expiration)
				if err != nil {
					return c.storage.fence(err)
				}
				visit(key, row.Value, true)
			case appliedVertexOwnedAbsence:
				if sparse {
					if pinErr != nil {
						return c.storage.fence(pinErr)
					}
					if !c.pendingVertexAbsenceLocked(key).matchesCut(cut) {
						return c.storage.fence(graphstore.ErrGenerationChanged)
					}
				}
				visit(key, zero, false)
			case appliedVertexMissing:
				if !sparse {
					visit(key, zero, false)
					continue
				}
				if pinErr != nil {
					return c.storage.fence(pinErr)
				}
				proofs, pendingIncidence := pending[key]
				scope := omittedVertexReadScope{connected: c.storage.topologyRequired, point: true, pendingIncidence: pendingIncidence}
				raw, found, err := c.readOmittedVertexOnCutLocked(ctx, cut, key, nil, scope, proofs, true)
				if err != nil {
					if errors.Is(err, ErrStoredVertexPutPreimage) || errors.Is(err, ctx.Err()) {
						return err
					}
					return c.storage.fence(err)
				}
				if !found || !cache.IsLiveAt(raw.Expiration, now) {
					visit(key, zero, false)
					continue
				}
				row, err := c.storage.rows.DecodeVertexBytes(key, raw)
				if err != nil {
					return c.storage.fence(err)
				}
				visit(key, row.Value, true)
			}
		}
		return c.StorageError()
	})
}

// Take any weight locks needed by pending incidence before the resident
// cache latch. The graph lock holds membership stable across both phases.
// Keep only immutable header evidence for requested omitted keys. Choose
// the durable pin after taking the residency latch to include any cooling.
func (c *GraphCache[S, T]) capturePendingVertexReadHeadersLocked(ctx context.Context, keys []S) (map[S][]protectedPendingHeader[S], error) {
	store := c.storage
	if !store.readsOmittedVertexSlots() || !store.topologyRequired {
		return nil, nil
	}
	incidence := &store.pendingProtectedIncidence
	incidence.mu.RLock()
	defer incidence.mu.RUnlock()
	if len(incidence.byEndpoint) == 0 {
		return nil, nil
	}
	var checked map[S][]protectedPendingHeader[S]
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if _, found := checked[key]; len(incidence.byEndpoint[key]) == 0 || found || c.appliedVertexSlotLocked(key).kind != appliedVertexMissing {
			continue
		}
		if checked == nil {
			checked = make(map[S][]protectedPendingHeader[S])
		}
		checked[key] = c.capturePendingEndpointHeadersLocked(key)
	}
	return checked, nil
}

// EdgeDetail is one request-index-aligned GetEdgeDetails result. Found is
// false for an absent, expired, zero-sum, or dangling edge.
type EdgeDetail = graph.EdgeDetail

type edgeReadBucket[S comparable] struct {
	key             EdgeKey[S]
	tailID, headID  vertexID
	weight          *weight
	storedHeader    graphstore.Edge
	hasStoredHeader bool
	detail          EdgeDetail
}

// GetEdgeDetails observes all requested edges at one cut. Duplicate keys
// receive the same result in their original request positions. GraphCache.mu
// excludes structural writes, GC, and snapshots that install graph state;
// taking every distinct weight lock before sampling time also excludes the
// existing-edge Add fast path, which deliberately bypasses GraphCache.mu.
//
// Weight locks are acquired in dictionary-ID order. Other multi-edge readers
// use the same order, while the Add fast path holds at most one weight lock.
// No dictionary or edge-map lock is acquired after the first weight lock, and
// every bucket is unlocked before GraphCache.mu is released. Omitted
// endpoints are checked before locking buckets. Their Source folds borrow
// the same pin as the endpoint proof.
func (c *GraphCache[S, T]) GetEdgeDetails(keys []EdgeKey[S]) []EdgeDetail {
	results := make([]EdgeDetail, len(keys))
	if len(keys) == 0 {
		return results
	}

	c.mu.RLock()
	defer c.mu.RUnlock()

	byKey := make(map[EdgeKey[S]]int, len(keys))
	unique := make([]edgeReadBucket[S], 0, len(keys))
	order := make([]int, 0, len(keys))
	for _, key := range keys {
		if _, duplicate := byKey[key]; duplicate {
			continue
		}
		byKey[key] = len(unique)
		entry := edgeReadBucket[S]{key: key}
		if tailID, headID, ok := c.edges.lookupIDs(key.Tail, key.Head); ok {
			c.edges.mu.RLock()
			entry.weight = c.edges.tf[tailID].get(headID)
			c.edges.mu.RUnlock()
			if entry.weight != nil {
				entry.tailID, entry.headID = tailID, headID
				order = append(order, len(unique))
			}
		}
		unique = append(unique, entry)
	}

	read := c.pinOmittedEdgeEndpointsLocked(unique)
	if read.incidence != nil {
		defer func() {
			if err := read.close(); err != nil {
				_ = c.storage.fence(err)
			}
		}()
	}

	sort.Slice(order, func(i, j int) bool {
		a, b := unique[order[i]], unique[order[j]]
		if a.tailID != b.tailID {
			return a.tailID < b.tailID
		}
		return a.headID < b.headID
	})
	for _, i := range order {
		unique[i].weight.mu.Lock()
	}
	defer func() {
		for i := len(order) - 1; i >= 0; i-- {
			unique[order[i]].weight.mu.Unlock()
		}
	}()

	// This instant is inside the interval when every requested weight is
	// locked and the graph structure is stable. Apply it to both endpoint
	// liveness and contribution expiration.
	now := time.Now()
	omitted := read.endpoints
	for _, i := range order {
		entry := &unique[i]
		if !c.edgeEndpointLiveLocked(entry.key.Tail, omitted, now) || !c.edgeEndpointLiveLocked(entry.key.Head, omitted, now) {
			continue
		}
		if omitted[entry.key.Tail].present || omitted[entry.key.Head].present {
			entry.detail = c.edgeDetailOnOmittedCutLocked(read.view, entry.key, entry.weight, now)
			continue
		}
		w, exp, ok := entry.weight.snapshotLockedAt(now, c.edges.edgeReader(entry.key.Tail, entry.key.Head).load)
		if ok {
			entry.detail = EdgeDetail{Weight: w, Expiration: exp, Found: true}
		}
	}
	for i := range unique {
		entry := &unique[i]
		if entry.hasStoredHeader {
			entry.detail = c.settledEdgeDetailOnCutLocked(read.view, entry.key, entry.storedHeader, now)
		}
	}
	for i, key := range keys {
		results[i] = unique[byKey[key]].detail
	}
	return results
}
