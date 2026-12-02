package graphcache

import (
	"context"
	"errors"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/search"
)

// NewStorageSnapshotCandidate returns a detached, empty projection with the
// receiver's graph and Search policy. Serving state, locks and hooks remain
// owned by the receiver.
func (c *GraphCache[S, T]) NewStorageSnapshotCandidate() *GraphCache[S, T] {
	c.mu.RLock()
	defer c.mu.RUnlock()
	candidate := NewGraphCacheWithStaging[S, T](c.defaultTTL)
	candidate.retainDanglingEdgeHistory = c.retainDanglingEdgeHistory
	candidate.causalLimits = c.causalLimits
	candidate.gcEdgeBudget = c.gcEdgeBudget
	if c.prefixKeys != nil {
		candidate.prefixKeys = c.prefixKeys
		candidate.prefixIndex = newRadix()
		candidate.headByTail = make(map[vertexID]*headIndex)
	}
	if c.searchIndex != nil {
		candidate.searchIndex = c.searchIndex.EmptyClone()
		candidate.searchExtract = c.searchExtract
	}
	return candidate
}

// RestoreStorage rebuilds the derived graph indexes from one pinned generation.
// The caller owns a fresh, private cache and discards it on any failure.
func (c *GraphCache[S, T]) RestoreStorage(ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView) error {
	if c.vertices.Count() != 0 || c.edges.count() != 0 {
		return errors.New("graphcache: recovery requires an empty cache")
	}
	if view == nil {
		return errors.New("graphcache: recovery requires an active read view")
	}
	if err := c.bindStorage(rows, view.Database()); err != nil {
		return err
	}
	c.BeginSearchIndexRecovery()
	return c.restoreStorage(ctx, rows.Recovery(view.Rows()))
}

// RestoreStagedStorage builds a cold candidate using only the unpublished
// generation's exact row cut. The caller keeps the candidate private and
// installs it with WholeStateInstall after publishing that generation.
// Unlike startup recovery, this operation never reclaims the active rows.
func (c *GraphCache[S, T]) RestoreStagedStorage(ctx context.Context, rows *graphstore.Rows[S, T], target *graphstore.Generation, now time.Time) error {
	return c.restoreStagedStorage(ctx, rows, target, func(recovery graphstore.RecoveryRows[S, T]) error {
		return c.restoreStorageLocked(ctx, recovery, now)
	})
}

// RestoreStagedGraphOnlyStorage preserves graph convergence when a local
// Search limit prevents indexing. A Search error leaves the detached index
// incomplete; a graph or storage error rejects the whole candidate. Both
// returns must be interpreted before selecting the hidden generation.
func (c *GraphCache[S, T]) RestoreStagedGraphOnlyStorage(ctx context.Context, rows *graphstore.Rows[S, T], target *graphstore.Generation, now time.Time) (searchErr, err error) {
	err = c.restoreStagedStorage(ctx, rows, target, func(recovery graphstore.RecoveryRows[S, T]) error {
		if c.searchIndex == nil {
			return c.restoreStorageRows(ctx, recovery, now, true, nil)
		}
		c.searchCommitMu.Lock()
		defer c.searchCommitMu.Unlock()
		var graphErr error
		searchErr = c.searchIndex.RebuildDocuments(func(yield func(S, search.Document, time.Time) error) error {
			var indexingErr error
			graphErr = c.restoreStorageRows(ctx, recovery, now, true, func(key S, doc search.Document, expiration time.Time) error {
				if indexingErr == nil {
					indexingErr = yield(key, doc, expiration)
				}
				return nil
			})
			return errors.Join(graphErr, indexingErr)
		})
		if graphErr != nil {
			searchErr = nil
			return graphErr
		}
		return nil
	})
	return searchErr, err
}

func (c *GraphCache[S, T]) restoreStagedStorage(ctx context.Context, rows *graphstore.Rows[S, T], target *graphstore.Generation, restore func(graphstore.RecoveryRows[S, T]) error) error {
	if c.vertices.Count() != 0 || c.edges.count() != 0 || c.storage != nil {
		return errors.New("graphcache: staged recovery requires an unbound empty cache")
	}
	if target == nil {
		return errors.New("graphcache: staged recovery requires a generation")
	}
	return target.Inspect(ctx, func(_, staged graphstore.GenerationRows) error {
		if err := staged.VerifyGraphMetadata(ctx); err != nil {
			return err
		}
		if err := c.bindStorage(rows, target.Database()); err != nil {
			return err
		}
		c.storage.expectedGeneration = staged.ID()
		c.BeginSearchIndexRecovery()
		c.mu.Lock()
		defer c.mu.Unlock()
		return restore(rows.Recovery(staged))
	})
}

// The row walk uses only this cut, including the payloads passed to Search.
// The serving owner separately binds hydration and completes expiry recovery.
func (c *GraphCache[S, T]) restoreStorage(ctx context.Context, recovery graphstore.RecoveryRows[S, T]) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.restoreStorageLocked(ctx, recovery, c.applicationTime())
}

func (c *GraphCache[S, T]) restoreStorageLocked(ctx context.Context, recovery graphstore.RecoveryRows[S, T], now time.Time) error {
	if c.searchIndex == nil {
		return c.restoreStorageRows(ctx, recovery, now, false, nil)
	}
	c.searchCommitMu.Lock()
	defer c.searchCommitMu.Unlock()
	return c.searchIndex.RebuildDocuments(func(yield func(S, search.Document, time.Time) error) error {
		return c.restoreStorageRows(ctx, recovery, now, false, yield)
	})
}

// Recover Edge endpoints first so connected Vertex descriptors can share
// their key storage. Build Vertex descriptors and search documents from the
// same decoded rows and verify floors before publishing the search index.
func (c *GraphCache[S, T]) restoreStorageRows(ctx context.Context, recovery graphstore.RecoveryRows[S, T], now time.Time, keepEmptyEdges bool, indexDocument func(S, search.Document, time.Time) error) error {
	c.storage.recoveryAt = now
	if err := c.restoreStorageEdges(ctx, recovery, now, keepEmptyEdges); err != nil {
		return err
	}
	for entry, err := range recovery.Vertices(ctx) {
		if err != nil {
			return err
		}
		key, v := c.dict.canonicalKey(entry.Key), entry.Vertex
		if !cache.IsLiveAt(v.Expiration, now) {
			c.storage.recoveryExpired = true
			c.recordVertexCausalBarrierLocked(key, v.HLC)
			continue
		}
		var zero T
		c.upsertVertexStorageLocked(key, zero, v.Expiration)
		c.vertices.ReleaseValue(key)
		c.recordVertexHLCLocked(key, v.HLC)
		if indexDocument != nil {
			if err := indexDocument(key, c.searchExtract(key, v.Value), v.Expiration); err != nil {
				return err
			}
		}
	}
	for entry, err := range recovery.Floors(ctx) {
		if err != nil {
			return err
		}
		if !cache.IsLiveAt(entry.Floor.Expiration, now) {
			c.storage.recoveryExpired = true
			continue
		}
		c.restoreStorageFloor(entry.Key, entry.Floor, now)
	}
	return ctx.Err()
}

func (c *GraphCache[S, T]) restoreStorageEdges(ctx context.Context, recovery graphstore.RecoveryRows[S, T], now time.Time, keepEmptyEdges bool) error {
	ordered, err := recovery.HasSourceOrder()
	if err != nil {
		return err
	}
	if !ordered {
		return c.restoreLegacyStorageEdges(ctx, recovery, now)
	}
	for entry, err := range recovery.Edges(ctx, now) {
		if err != nil {
			return err
		}
		// Mutable GraphOnly replay retains physical empty buckets. Carry
		// their exact header through staging without making an expired
		// Source live or changing startup reclamation.
		if entry.Count == 0 && (!keepEmptyEdges || entry.Retained.Count != 0) {
			c.storage.recoveryExpired = true
			c.recordEdgeCausalBarrierLocked(entry.Key.Tail, entry.Key.Head, entry.Edge.HLC)
			continue
		}
		c.storage.recoveryExpired = c.storage.recoveryExpired || entry.Expired
		bucket := newStoredWeight(entry.Edge, entry.EdgeSummary)
		canonical := c.installRecoveredBucket(entry.Key, bucket)
		c.storage.bindWeightLoader(canonical, bucket)
	}
	c.storage.sourceOrderVerified.Store(true)
	return nil
}

// An already pinned legacy cut cannot observe a new projection. Retain the
// original recovery path for these callers. Serving builds before pinning.
func (c *GraphCache[S, T]) restoreLegacyStorageEdges(ctx context.Context, recovery graphstore.RecoveryRows[S, T], now time.Time) error {
	for entry, err := range recovery.LegacyEdgeBuckets(ctx) {
		if err != nil {
			return err
		}
		bucket := &weight{lastHLC: entry.Edge.HLC, lastOrdinal: entry.Edge.LastOrdinal, needsSort: true}
		for _, s := range entry.Sources {
			v := s.Source
			if cache.IsLiveAt(v.Expiration, now) {
				bucket.values = append(bucket.values, weightFromSource(s))
			} else {
				c.storage.recoveryExpired = true
			}
		}
		bucket.flushLockedAt(now)
		if len(bucket.values) == 0 {
			c.storage.recoveryExpired = true
			c.recordEdgeCausalBarrierLocked(entry.Key.Tail, entry.Key.Head, bucket.lastHLC)
			continue
		}
		canonical := c.installRecoveredBucket(entry.Key, bucket)
		c.storage.bindWeight(canonical, bucket)
	}
	return ctx.Err()
}

// Keep the dictionary's endpoint bytes in the cold loader. Otherwise a
// recovered hub retains a second copy of its key for every incident Edge.
func (c *GraphCache[S, T]) installRecoveredBucket(key graphstore.EdgeKey[S], bucket *weight) graphstore.EdgeKey[S] {
	tail, head, canonical := c.dict.internPair(key.Tail, key.Head)
	heads := c.edges.tf[tail]
	if heads == nil {
		heads = make(map[vertexID]*weight)
		c.edges.tf[tail] = heads
	}
	heads[head] = bucket
	c.edges.edgeCount++
	c.edges.noteIncomingEdgeLocked(head)
	c.onEdgeAddedLocked(true, tail, head, canonical.Head)
	c.updateEdgeWatermarkUsageLocked(canonical, hlc.Timestamp{}, bucket.lastPutTimestamp())
	return graphstore.EdgeKey[S](canonical)
}

func (c *GraphCache[S, T]) restoreStorageFloor(k graphstore.FloorKey[S], f graphstore.Floor, now time.Time) {
	switch k.Kind {
	case graphstore.VertexBarrier:
		c.recordVertexCausalBarrierLocked(k.Key, f.HLC)
	case graphstore.EdgeBarrier:
		c.recordEdgeCausalBarrierLocked(k.Tail, k.Head, f.HLC)
	case graphstore.VertexTombstone:
		c.setVertexTombstoneLocked(k.Key, f.HLC, f.Expiration)
	case graphstore.EdgeTombstone:
		c.setEdgeTombstoneLocked(k.Tail, k.Head, f.HLC, f.Expiration)
	case graphstore.ContributionTombstone:
		c.setEdgeContributionTombstoneLocked(EdgeContributionKey[S]{k.Tail, k.Head, k.ContribID}, f.HLC, f.Expiration, now)
	}
}
