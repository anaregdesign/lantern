package dataruntime

import (
	"context"
	"errors"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
)

// ReconcileAuthorSuccessor settles the interrupted selection of a stopped
// node. The caller retains both the GraphStore and independent journal locks.
// Resolve and observe run only for the structurally matching successor image.
func ReconcileAuthorSuccessor(ctx context.Context, db *graphstore.DB, owner *authorcustody.Owner, namespace string,
	policy *mutationreceipt.Config,
	resolve func(context.Context, authorcustody.Identity, authorcustody.Epoch) (*historycoverage.Verified, error),
	observe func(context.Context, authorcustody.Identity, authorcustody.Epoch) (time.Time, time.Time, error),
) (*historycoverage.Verified, error) {
	if db == nil || owner == nil || namespace == "" || resolve == nil || observe == nil {
		return nil, authorcustody.ErrInvalid
	}
	state, err := owner.State()
	if err != nil {
		return nil, err
	}
	if state.Phase != authorcustody.Selecting || state.Selection == nil ||
		state.Selection.After.Generation <= state.Selection.Before.Generation || state.Identity.Origin != db.NodeID() {
		return nil, authorcustody.ErrConflict
	}
	marker, err := ReadAuthorCustodyEnrollment(ctx, db)
	if err != nil {
		return nil, err
	}
	if marker != state.Identity.Digest() {
		return nil, authorcustody.ErrConflict
	}
	selection := state.Selection
	var selectedSequence uint64
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		current, err := ReadAuthorCustodyCut(ctx, view, namespace, false)
		if err != nil {
			return err
		}
		before, after := selection.Before, selection.After
		before.Rows, after.Rows = [32]byte{}, [32]byte{}
		switch current {
		case after:
			selectedSequence = view.Snapshot.Sequence()
			return nil
		case before:
			rows, err := graphstore.StateDigest(ctx, view.Generation, view.Snapshot)
			if err != nil {
				return err
			}
			if rows == selection.Before.Rows {
				return authorcustody.ErrFrozen
			}
		}
		return authorcustody.ErrConflict
	}); err != nil {
		return nil, err
	}
	epoch := selection.Epoch
	coverage, err := resolve(ctx, state.Identity, epoch)
	if err != nil {
		return nil, err
	}
	if err := CheckAuthorCoverageEpoch(coverage, state.Identity, epoch); err != nil {
		return nil, err
	}
	if !matchesStoppedAuthorSelection(coverage, selection) {
		return nil, authorcustody.ErrConflict
	}
	cut, err := VerifyStoppedAuthorCut(ctx, db, namespace, coverage, policy, false)
	if err != nil {
		return nil, err
	}
	if cut != selection.After {
		return nil, authorcustody.ErrConflict
	}
	lower, upper, err := observe(ctx, state.Identity, epoch)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		if view.Generation != cut.Generation || view.Revision != cut.Revision || view.Snapshot.Sequence() != selectedSequence {
			return authorcustody.ErrConflict
		}
		return owner.FinishSelection(coverage, cut, lower, upper)
	}); err != nil {
		return nil, errors.Join(authorcustody.ErrFrozen, err)
	}
	return coverage, nil
}
