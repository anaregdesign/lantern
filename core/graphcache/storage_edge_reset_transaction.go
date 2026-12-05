package graphcache

import (
	"context"
	"errors"
	"slices"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/tarp"
)

// ErrStoredEdgeResetPreimage means a prepared reset's checked preimage
// changed before the write. The caller must abort rather than retain it.
var ErrStoredEdgeResetPreimage = errors.New("graphcache: stored Edge reset preimage changed")

// EdgeResetTransaction holds the final effects of an ordered Put batch or
// a point Delete over retained Add owners. StoreRows streams committed Sources.
// The caller owns the serving publication cut until Commit or Abort.
type EdgeResetTransaction[S comparable, T any] struct {
	cache            *GraphCache[S, T]
	plans            []plannedStoredEdgeReset[S, T]
	owners           StoredEdgeResetBatch[S, T]
	outcomes         []PutOutcome
	retirementBudget *graphstore.EdgeSourceRetirementBudget
	applied          bool
	stagedMutationLifecycle
}

// Result returns detached Put decisions in request order. Point Deletes are
// admitted as a whole and have no Put decisions.
func (tx *EdgeResetTransaction[S, T]) Result() []PutOutcome {
	return append([]PutOutcome(nil), tx.outcomes...)
}

// StoreRows stages only the accepted Edges against their original cut.
// Repeated calls leave the projection and accepted decisions unchanged.
func (tx *EdgeResetTransaction[S, T]) StoreRows(
	ctx context.Context, rows *graphstore.Rows[S, T], snap *tarp.Snapshot,
	batch graphstore.Writer, generation uint64, _ StorageKeys[S],
) error {
	if tx == nil || tx.closed || tx.applied {
		return errStorageStageClosed
	}
	for _, owner := range tx.owners {
		err := owner.storeRows(ctx, rows, snap, batch, generation, true)
		// A read or close error joined with a comparison failure still
		// requires the caller's ordinary storage recovery.
		if _, mismatch := err.(*storedWritePreimageMismatch); mismatch {
			return errors.Join(ErrStoredEdgeResetPreimage, err)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// PromoteSourceRetirement transfers the fixed survivor postimage to hidden
// storage after a definite staged input refusal.
func (tx *EdgeResetTransaction[S, T]) PromoteSourceRetirement(ctx context.Context) (bool, error) {
	if tx == nil || tx.closed || tx.applied || tx.retirementBudget.HasCandidate() ||
		!slices.ContainsFunc(tx.owners, func(owner *StoredEdgeResetOwner[S, T]) bool {
			return owner.retirement.CopiesSurvivors()
		}) {
		return false, nil
	}
	budget := tx.retirementBudget
	if err := budget.BeginCandidatePromotion(ctx, tx.cache.storage.db); err != nil {
		return false, err
	}
	rows := tx.cache.storage.rows
	for _, owner := range tx.owners {
		if err := rows.PromoteMaskedEdgeSourceRetirement(ctx, budget, owner.retirement); err != nil {
			return false, err
		}
	}
	return true, budget.FinishCandidatePromotion()
}

// StorageEdgeResetsPublished installs the prepared projection after Tarp
// selection and acknowledges only the reset and floor edits in this batch.
func (tx *EdgeResetTransaction[S, T]) StorageEdgeResetsPublished(previous, published graphstore.EdgeTombstoneWitness) error {
	tx.apply(true)
	return tx.cache.finishStorageEdgeResetsLocked(previous, published, tx.owners)
}

// RetainForRepair installs the admitted effects after a definite WAL refusal.
// The caller retains the returned owners with the original envelope. A plan
// borrowing a disk section or a candidate requires durable selection before
// it is accepted.
func (tx *EdgeResetTransaction[S, T]) RetainForRepair() StoredEdgeResetBatch[S, T] {
	if tx.retirementBudget.HasSpilled() || tx.retirementBudget.HasCandidate() {
		return nil
	}
	tx.apply(false)
	return tx.owners
}

func (tx *EdgeResetTransaction[S, T]) apply(selected bool) {
	if tx.closed || tx.applied {
		panic("graphcache: prepared Edge reset applied in invalid state")
	}
	if len(tx.owners) != 0 && tx.owners[0].putEndpoints != nil {
		tx.owners[0].putEndpoints.applyLocked(selected)
	}
	for _, plan := range tx.plans {
		tx.cache.applyStoredEdgeResetPlan(plan, selected)
	}
	tx.applied = true
}

// Commit releases the selected or retained projection.
func (tx *EdgeResetTransaction[S, T]) Commit() {
	if tx.closed || !tx.applied {
		panic("graphcache: prepared Edge reset committed in invalid state")
	}
	tx.commit(tx.release)
}

// Abort releases an unused plan. Once Tarp has selected the rows, a caller
// that fails to finish publication must fence serving and recover that cut.
func (tx *EdgeResetTransaction[S, T]) Abort() {
	if tx != nil && !tx.closed {
		tx.closed = true
		tx.release()
	}
}

func (tx *EdgeResetTransaction[S, T]) release() {
	_ = tx.retirementBudget.Close()
	tx.retirementBudget = nil
	tx.cache.releaseStagedEdges()
}
