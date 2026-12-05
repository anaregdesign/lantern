package graphcache

import (
	"context"
	"errors"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
)

// PrepareStoredEdgePrefixReset plans the dirty-cut prefix transition over
// the caller's ordered, distinct live candidates. The caller proves candidate
// order and endpoint visibility while holding the serving publication gate.
// Each accepted victim owns its complete Source removal through selection or
// original WAL repair. Superseded candidates leave an empty result slot.
func (c *GraphCache[S, T]) PrepareStoredEdgePrefixReset(
	ctx context.Context, candidates []EdgeKey[S], stamp hlc.Timestamp, expiration time.Time,
) (*EdgeResetTransaction[S, T], DeleteOutcomes, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if len(candidates) == 0 {
		return nil, nil, nil
	}
	if c.publicationGate == nil {
		return nil, nil, ErrStoredEdgePrefixPreimage
	}
	c.mu.Lock()
	c.publicationGate.Lock()
	transferred := false
	defer func() {
		if !transferred {
			c.releaseStagedEdges()
		}
	}()
	if !c.readsCertifiedServingEdgeFloorsLocked() {
		return nil, nil, ErrStoredEdgePrefixPreimage
	}
	view, err := c.storedEdgeResetView(ctx)
	if err != nil {
		return nil, nil, err
	}
	if view == nil {
		return nil, nil, ErrStoredEdgePrefixPreimage
	}
	plans, outcomes, err := c.planStoredEdgePrefixResets(ctx, view, candidates, stamp, expiration)
	err = errors.Join(err, ctx.Err(), view.Close())
	if err != nil {
		return nil, nil, err
	}
	if len(plans) == 0 {
		return nil, outcomes, nil
	}
	tx := c.newPendingEdgeResetTransaction(plans, nil)
	transferred = true
	return tx, outcomes, nil
}

func (c *GraphCache[S, T]) planStoredEdgePrefixResets(
	ctx context.Context, view *graphstore.ReadView, candidates []EdgeKey[S], stamp hlc.Timestamp, expiration time.Time,
) ([]plannedStoredEdgeReset[S, T], DeleteOutcomes, error) {
	floorFree := expiration.IsZero()
	now := c.applicationTime()
	outcomes := make(DeleteOutcomes, len(candidates))
	seen := make(map[EdgeKey[S]]struct{}, len(candidates))
	plans := make([]plannedStoredEdgeReset[S, T], 0, len(candidates))
	var newCausal, unprojected int
	for i, key := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if _, duplicate := seen[key]; duplicate {
			return nil, nil, ErrStoredEdgePrefixOrder
		}
		seen[key] = struct{}{}
		bucket := c.edges.bucket(key.Tail, key.Head)
		before, err := c.readSettledEdgePutPreimageLocked(ctx, view, key, bucket)
		if errors.Is(err, errStoredEdgeAddNeedsOwner) {
			return nil, nil, ErrStoredEdgePrefixPreimage
		}
		if err != nil {
			return nil, nil, c.onlineStorageError(ctx, err)
		}
		if !before.present {
			return nil, nil, ErrStoredEdgePrefixPreimage
		}
		state := before.state()
		after := before.afterFloorFreeDelete()
		if !floorFree {
			if state.transition(deleteWrite, stamp, now) != installDelete {
				continue
			}
			after = before.afterDelete(nil, stamp, expiration)
			if stamp != (hlc.Timestamp{}) && !state.hasEdgeCausalIdentity() && after.state().hasEdgeCausalIdentity() {
				newCausal++
			}
		}
		plan, err := c.planStoredEdgePrefixReset(ctx, view, key, bucket, before, after, now)
		if err != nil {
			return nil, nil, err
		}
		if bucket == nil {
			unprojected++
		}
		plans = append(plans, plan)
		outcomes[i] = DeleteOutcome{Accepted: true, Existed: true}
	}
	if err := c.checkEdgeCausalGrowthLocked(newCausal); err != nil {
		return nil, nil, err
	}
	if err := c.checkUnprojectedEdgeRetirementsLocked(unprojected); err != nil {
		return nil, nil, c.storage.fence(err)
	}
	return plans, outcomes, ctx.Err()
}

func (c *GraphCache[S, T]) planStoredEdgePrefixReset(
	ctx context.Context, view *graphstore.ReadView, key EdgeKey[S], bucket *weight, before, after edgeCausalPreimage, now time.Time,
) (plannedStoredEdgeReset[S, T], error) {
	physical := graphstore.EdgeKey[S](key)
	reset, present, err := c.storage.rows.GetSource(view.Snapshot, view.Generation, physical, graphstore.SourceID{})
	if err != nil {
		return plannedStoredEdgeReset[S, T]{}, c.onlineStorageError(ctx, err)
	}
	owner := &StoredEdgeResetOwner[S, T]{
		store:             c.storage,
		key:               physical,
		lineage:           view.Lineage(),
		before:            ownedEdgeResetCut{edgeCausalPreimage: before, reset: storedResetSource{row: reset, present: present}},
		after:             ownedEdgeResetCut{edgeCausalPreimage: after},
		effect:            storedEdgeResetEffect{removeHeader: true, removeEverySource: true},
		unprojected:       bucket == nil,
		certifiedTopology: true,
	}
	reader := &pendingStoredEdgeReader[S, T]{
		base:         &storedEdgeReader[S, T]{store: c.storage, key: physical},
		generation:   view.Generation,
		lineage:      view.Lineage(),
		revision:     view.Revision,
		header:       before.header,
		appliedAt:    now,
		reset:        owner,
		resetPending: true,
	}
	return plannedStoredEdgeReset[S, T]{key: key, bucket: bucket, reader: reader, effect: installDelete}, nil
}
