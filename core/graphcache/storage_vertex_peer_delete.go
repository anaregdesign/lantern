package graphcache

import (
	"context"
	"errors"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
)

type peerVertexDeletePlan[S comparable, T any] struct {
	before    map[S]storedVertexBefore
	owner     *StoredVertexAbsence[S, T]
	outcomes  DeleteOutcomes
	indexes   []int
	appliedAt time.Time
}

// TryApplyOwnedPeerVertexDeletes applies a batch from one committed cut. The
// serving caller must exclude earlier WAL owners touching these keys and
// keep the returned absence owner until selecting the original Delete WAL.
// A zero expiration represents an unconditional floor-free Delete.
// Nil outcomes leave the graph unchanged and decline exact ownership.
func (c *GraphCache[S, T]) TryApplyOwnedPeerVertexDeletes(
	ctx context.Context, keys []S, stamp hlc.Timestamp, expiration time.Time,
) (DeleteOutcomes, *StoredVertexAbsence[S, T], error) {
	return c.tryApplyOwnedPeerVertexDeletes(ctx, keys, stamp, expiration, vertexOmissionIsolated)
}

// TryApplyGraphOnlyPeerVertexDeletes can acquire a permanent connected
// preimage. The caller excludes pending Vertex writes and incident Edge effects.
func (c *GraphCache[S, T]) TryApplyGraphOnlyPeerVertexDeletes(
	ctx context.Context, keys []S, stamp hlc.Timestamp, expiration time.Time,
) (DeleteOutcomes, *StoredVertexAbsence[S, T], error) {
	return c.tryApplyOwnedPeerVertexDeletes(ctx, keys, stamp, expiration, vertexOmissionPermanentConnected)
}

func (c *GraphCache[S, T]) tryApplyOwnedPeerVertexDeletes(
	ctx context.Context, keys []S, stamp hlc.Timestamp, expiration time.Time, scope vertexOmissionScope,
) (DeleteOutcomes, *StoredVertexAbsence[S, T], error) {
	withoutTombstones := expiration.IsZero()
	if len(keys) == 0 || !withoutTombstones && stamp == (hlc.Timestamp{}) {
		return nil, nil, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.supportsStagedVertexTerminalLocked() {
		return nil, nil, nil
	}
	if c.publicationGate != nil {
		c.publicationGate.Lock()
		defer c.publicationGate.Unlock()
	}
	if err := c.StorageError(); err != nil {
		return nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	view, err := c.storage.read()
	if err != nil {
		return nil, nil, c.onlineStorageError(ctx, err)
	}
	plan, err := c.planOwnedPeerVertexDeletesLocked(ctx, view, keys, stamp, withoutTombstones, scope)
	if closeErr := view.Close(); closeErr != nil {
		return nil, nil, c.storage.fence(errors.Join(err, closeErr))
	}
	if err != nil {
		if errors.Is(err, ErrStoredVertexAbsencePending) || errors.Is(err, ErrStoredVertexPutPreimage) {
			return nil, nil, err
		}
		return nil, nil, c.onlineStorageError(ctx, err)
	}
	if plan.owner == nil {
		return plan.outcomes, nil, nil
	}
	stage, err := c.prepareStagedVertexMutationLocked(vertexKeysAtIndexes(keys, plan.indexes), nil, nil, plan.appliedAt, plan.before)
	if err != nil {
		return nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if withoutTombstones {
		if err := stage.applyStoredAbsenceLocked(plan.owner); err != nil {
			return nil, nil, err
		}
		return plan.outcomes, plan.owner, nil
	}
	plan.owner.terminal = tombstoneEntry{ts: stamp, expiration: expiration}
	if err := plan.owner.registerLocked(); err != nil {
		return nil, nil, err
	}
	stage.absence = plan.owner
	stage.applyDeleteLocked(keys, plan.indexes, stamp, expiration, plan.before)
	return plan.outcomes, plan.owner, nil
}

func (c *GraphCache[S, T]) planOwnedPeerVertexDeletesLocked(
	ctx context.Context, view *graphstore.ReadView, keys []S, stamp hlc.Timestamp, withoutTombstones bool, scope vertexOmissionScope,
) (plan peerVertexDeletePlan[S, T], err error) {
	before, err := c.exactVertexPreimagesWithOmissionLocked(ctx, view, keys, scope, nil)
	if err != nil || before == nil {
		return plan, err
	}
	plan.before = before
	plan.appliedAt = c.applicationTime()
	plan.outcomes, plan.indexes = c.planExactVertexDeleteLocked(keys, stamp, before, withoutTombstones, plan.appliedAt)
	if len(plan.indexes) == 0 {
		return plan, ctx.Err()
	}
	plan.owner, err = c.prepareStoredVertexAbsenceOnCutLocked(ctx, view, vertexKeysAtIndexes(keys, plan.indexes),
		func(key S, row storedVertexBefore) error {
			if row != before[key].physicalOnly() {
				return graphstore.ErrInvalidRow
			}
			return nil
		},
		func(key S) bool { return before[key].omitted },
	)
	return plan, err
}
