package graphcache

import (
	"context"
	"errors"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

type peerVertexDeletePlan[S comparable, T any] struct {
	before    map[S]storedVertexBefore
	owner     *StoredVertexAbsence[S, T]
	outcomes  DeleteOutcomes
	indexes   []int
	appliedAt time.Time
}

// PeerVertexDeleteTransaction owns the exact accepted replica rows until
// Commit, Abort, or transfer to the Original's append-only repair.
type PeerVertexDeleteTransaction[S comparable, T any] struct {
	stage      *stagedVertexMutation[S, T]
	plan       peerVertexDeletePlan[S, T]
	keys       []S
	stamp      hlc.Timestamp
	expiration time.Time
	stagedMutationLifecycle
}

// BeginStoredGraphOnlyPeerVertexDelete prepares the non-strict receiver
// decision without changing the graph or registering a pending absence.
// The caller holds the serving publication gate and keeps keys immutable.
func (c *GraphCache[S, T]) BeginStoredGraphOnlyPeerVertexDelete(
	ctx context.Context, keys []S, stamp hlc.Timestamp, expiration time.Time,
) (*PeerVertexDeleteTransaction[S, T], error) {
	if len(keys) == 0 || !expiration.IsZero() && stamp == (hlc.Timestamp{}) {
		return nil, ErrStoredVertexPutPreimage
	}
	c.mu.Lock()
	if c.publicationGate == nil || !c.supportsStagedVertexTerminalLocked() || !c.usesSettledUnprojectedEdgeHeadersLocked() {
		c.mu.Unlock()
		return nil, ErrStoredVertexPutPreimage
	}
	c.publicationGate.Lock()
	c.searchCommitMu.Lock()
	transferred := false
	defer func() {
		if !transferred {
			c.unlockStagedVertexBegin()
		}
	}()
	plan, err := c.prepareOwnedPeerVertexDeletesLocked(ctx, keys, stamp, expiration.IsZero(), vertexOmissionPermanentConnected)
	if err != nil {
		return nil, err
	}
	if plan.outcomes == nil {
		return nil, ErrStoredVertexPutPreimage
	}
	stage := &stagedVertexMutation[S, T]{cache: c}
	if plan.owner != nil {
		if !expiration.IsZero() {
			plan.owner.terminal = tombstoneEntry{ts: stamp, expiration: expiration}
		}
		stage, err = c.prepareStagedVertexMutationLocked(vertexKeysAtIndexes(keys, plan.indexes), nil, nil, plan.appliedAt, plan.before)
		if err != nil {
			return nil, err
		}
	}
	transferred = true
	return &PeerVertexDeleteTransaction[S, T]{
		stage: stage, plan: plan, keys: keys, stamp: stamp, expiration: expiration,
	}, nil
}

// Result returns detached, request-aligned acceptance and existence decisions.
func (tx *PeerVertexDeleteTransaction[S, T]) Result() DeleteOutcomes {
	return append(DeleteOutcomes{}, tx.plan.outcomes...)
}

// Commit releases the already applied stage after publication or retention.
func (tx *PeerVertexDeleteTransaction[S, T]) Commit() {
	if tx.closed || tx.plan.owner != nil && !tx.stage.applied {
		panic("graphcache: prepared peer Vertex Delete committed in invalid state")
	}
	tx.commit(tx.stage.release)
}

// Abort restores the original projection if the stage has been applied.
func (tx *PeerVertexDeleteTransaction[S, T]) Abort() {
	if tx != nil && !tx.closed {
		tx.abort(tx.stage.rollbackLocked, tx.stage.release)
	}
}

// ApplyPreparedPeerDelete installs the accepted effects under the same cut
// after the exact WAL envelope has been admitted.
func (tx *PeerVertexDeleteTransaction[S, T]) ApplyPreparedPeerDelete() {
	if tx == nil || tx.closed || tx.stage.applied {
		panic("graphcache: prepared peer Vertex Delete applied in invalid state")
	}
	if tx.plan.owner == nil {
		return
	}
	if tx.expiration.IsZero() {
		tx.stage.applyPreparedFloorFreeVertexDeleteLocked(tx.plan.owner)
		return
	}
	tx.stage.applyDeleteLocked(tx.keys, tx.plan.indexes, tx.stamp, tx.expiration, tx.plan.before)
}

// RetainForRepair binds the checked absence to the already-applied Original
// after a definite WAL refusal. Commit releases the stage locks.
func (tx *PeerVertexDeleteTransaction[S, T]) RetainForRepair() (*StoredVertexAbsence[S, T], error) {
	if tx == nil || tx.closed {
		return nil, ErrStoredVertexPutPreimage
	}
	owner := tx.plan.owner
	if owner == nil {
		return nil, nil
	}
	if !tx.stage.applied {
		return nil, ErrStoredVertexPutPreimage
	}
	if err := owner.registerLocked(); err != nil {
		return nil, err
	}
	tx.stage.absence = owner
	return owner, nil
}

// StoreRows uses the prepared accepted keys rather than the Original scope.
// An all-superseded Delete has no graph rows but still selects Origin and Relay.
func (tx *PeerVertexDeleteTransaction[S, T]) StoreRows(
	ctx context.Context, rows *graphstore.Rows[S, T], snap *tarp.Snapshot, batch graphstore.Writer, generation uint64, keys StorageKeys[S],
) error {
	if tx == nil || tx.closed || len(keys.Edges) != 0 || len(keys.Contributions) != 0 {
		return ErrStoredVertexWriterPreimage
	}
	owner := tx.plan.owner
	if owner == nil {
		return nil
	}
	if !tx.stage.applied || tx.stage.absence != nil {
		return ErrStoredVertexWriterPreimage
	}
	err := owner.storage.withBorrowedRows(snap, generation, func(view *graphstore.ReadView) error {
		return owner.storeExactAbsenceRowsLocked(ctx, view, rows, batch)
	})
	if _, mismatch := err.(*storedWritePreimageMismatch); mismatch {
		return errors.Join(ErrStoredVertexWriterPreimage, err)
	}
	return err
}

// StorageVerticesPublished settles the exact selected absence under the stage lock.
func (tx *PeerVertexDeleteTransaction[S, T]) StorageVerticesPublished(_ StorageKeys[S]) {
	if tx != nil && !tx.closed && tx.stage.applied {
		tx.plan.owner.acknowledgeSelectedAbsenceLocked()
	}
}

// StorageVerticesSettled reports post-commit acknowledgement failure before
// the coordinator releases the staged publication.
func (tx *PeerVertexDeleteTransaction[S, T]) StorageVerticesSettled(_ context.Context, _ []S) error {
	if tx == nil || tx.closed {
		return errStorageStageClosed
	}
	return tx.stage.cache.StorageError()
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
	plan, err := c.prepareOwnedPeerVertexDeletesLocked(ctx, keys, stamp, withoutTombstones, scope)
	if err != nil {
		return nil, nil, err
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

func (c *GraphCache[S, T]) prepareOwnedPeerVertexDeletesLocked(
	ctx context.Context, keys []S, stamp hlc.Timestamp, withoutTombstones bool, scope vertexOmissionScope,
) (peerVertexDeletePlan[S, T], error) {
	if err := c.StorageError(); err != nil {
		return peerVertexDeletePlan[S, T]{}, err
	}
	if err := ctx.Err(); err != nil {
		return peerVertexDeletePlan[S, T]{}, err
	}
	view, err := c.storage.read()
	if err != nil {
		return peerVertexDeletePlan[S, T]{}, c.onlineStorageError(ctx, err)
	}
	plan, err := c.planOwnedPeerVertexDeletesLocked(ctx, view, keys, stamp, withoutTombstones, scope)
	if closeErr := view.Close(); closeErr != nil {
		return peerVertexDeletePlan[S, T]{}, c.storage.fence(errors.Join(err, closeErr))
	}
	if err != nil {
		if errors.Is(err, ErrStoredVertexAbsencePending) || errors.Is(err, ErrStoredVertexPutPreimage) {
			return peerVertexDeletePlan[S, T]{}, err
		}
		return peerVertexDeletePlan[S, T]{}, c.onlineStorageError(ctx, err)
	}
	return plan, ctx.Err()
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
