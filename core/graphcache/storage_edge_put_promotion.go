package graphcache

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
)

func (c *GraphCache[S, T]) prepareEdgeWritePromotionLocked(
	ctx context.Context, view *graphstore.ReadView, key EdgeKey[S], before edgeCausalPreimage, now time.Time,
) (*weight, error) {
	header, present, err := c.readSettledUnprojectedEdgeHeaderLocked(ctx, view, key)
	if err != nil {
		return nil, err
	}
	if !present || header != before.header {
		return nil, fmt.Errorf("%w: promoted Edge differs from its original header", graphstore.ErrInvalidRow)
	}
	physical := graphstore.EdgeKey[S](key)
	summary, err := c.storage.rows.Recovery(view.Rows()).SummarizeEdgeSources(ctx, physical, header, now)
	if err != nil {
		return nil, err
	}
	// The selected header can survive after its last Source has elapsed.
	// Keep that header and its ordinal even when the live fold is empty.
	bucket := newStoredWeight(header, summary.Retained)
	bucket.storedSummaryInvalid = summary.Expired
	bucket.makeCold()
	return bucket, nil
}

// Transfer only the original durable-only occupancy. The ordinary write
// reducer owns all subsequent membership transitions within this request.
func (c *GraphCache[S, T]) installEdgeWritePromotionsLocked(owner *AppliedEdgeRemovals[S]) error {
	count := 0
	for _, edit := range owner.causal {
		if edit.promoted {
			count++
		}
	}
	if err := c.checkUnprojectedEdgeRetirementsLocked(count); err != nil {
		return c.storage.fence(err)
	}
	for key, edit := range owner.causal {
		if !edit.promoted {
			continue
		}
		tail, head, canonical := c.dict.internPair(key.Tail, key.Head)
		c.edges.mu.Lock()
		c.edges.insertBucketLocked(tail, head, edit.projectedBucket)
		c.edges.edgeCount++
		c.edges.noteIncomingEdgeLocked(head)
		c.edges.mu.Unlock()
		c.onEdgeAddedLocked(true, tail, head, canonical.Head)
		c.storage.unprojectedEdgeCount--
	}
	return nil
}

// An unused before-slot returns to durable custody before the graph lock
// opens. Repeated inputs may remove and recreate the slot; only its exact
// final bucket can remain as the original WAL's temporary projection.
func (c *GraphCache[S, T]) finishEdgeWriteProjectionLocked(owner *AppliedEdgeRemovals[S]) error {
	for key, edit := range owner.causal {
		if !edit.settleProjection {
			continue
		}
		if edit.applied {
			edit.projectedBucket = c.edges.bucket(key.Tail, key.Head)
		} else {
			if edit.promoted {
				if err := c.reelideSettledEdgeLocked(key, edit.projectedBucket, owner.lineage); err != nil {
					return c.storage.fence(err)
				}
			}
			edit.promoted, edit.settleProjection, edit.projectedBucket = false, false, nil
		}
		owner.causal[key] = edit
	}
	return nil
}

// The ordinary WAL writer has released its rows and acknowledged the floor
// cut. Check the selected retained headers before transferring new and
// temporary buckets to durable custody. Terminal effects have no bucket.
func (c *GraphCache[S, T]) settlePublishedEdgeWritesLocked(
	owner AppliedEdgeRemovals[S], terminal map[EdgeKey[S]]pendingExistingEdgeAppend, count int,
) (err error) {
	if count == 0 {
		return nil
	}
	store := c.storage
	if !c.usesSettledUnprojectedEdgeHeadersLocked() || store.settledEdgeHeaderLineage != owner.lineage ||
		count > math.MaxInt-store.unprojectedEdgeCount {
		return store.fence(graphstore.ErrGenerationChanged)
	}
	view, err := store.read()
	if err != nil {
		return store.fence(err)
	}
	defer func() {
		if closeErr := view.Close(); closeErr != nil {
			err = store.fence(errors.Join(err, closeErr))
		}
	}()
	ctx := context.Background()
	if err := store.checkAppliedEdgeTombstoneCut(ctx, view); err != nil {
		return store.fence(err)
	}
	if _, err := checkSettledEdgeHeaderIndexes(ctx, store.rows, view); err != nil {
		return store.fence(err)
	}
	incidence := &store.pendingProtectedIncidence
	incidence.mu.RLock()
	defer incidence.mu.RUnlock()
	for key, edit := range owner.causal {
		if !edit.settleProjection || !edit.applied || !edit.after.present || terminal[key].terminal != nil {
			continue
		}
		physical := graphstore.EdgeKey[S](key)
		if store.hasPendingEdgeFloor(key) || store.pendingEdgeTopology.edits[key].owner != nil ||
			store.pendingExistingEdgeAppends[key].original.owner != nil || store.hasContributionEdgeDependencyLocked(key) ||
			store.detachedReset(physical) != nil || len(incidence.byEndpoint[key.Tail][key]) != 0 {
			return store.fence(fmt.Errorf("%w: acknowledged write still has a pending Edge owner", graphstore.ErrInvalidRow))
		}
		header, present, err := store.rows.GetEdge(view.Snapshot, view.Generation, physical)
		if err != nil {
			return store.fence(err)
		}
		if view.Lineage() != owner.lineage || !present || header != edit.after.header || edit.projectedBucket == nil ||
			c.edges.bucket(key.Tail, key.Head) != edit.projectedBucket {
			return store.fence(fmt.Errorf("%w: published write differs from its settled Edge", graphstore.ErrInvalidRow))
		}
		if err := checkStoredEdgeTopology(ctx, store.rows, view, physical, true); err != nil {
			return store.fence(err)
		}
	}
	for key, edit := range owner.causal {
		if edit.settleProjection && edit.applied && edit.after.present && terminal[key].terminal == nil {
			if err := c.reelideSettledEdgeLocked(key, edit.projectedBucket, owner.lineage); err != nil {
				return store.fence(err)
			}
		}
	}
	return nil
}
