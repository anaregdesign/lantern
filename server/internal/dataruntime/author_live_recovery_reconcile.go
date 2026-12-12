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

// ReconcileAuthorRecovery settles a same-epoch Snapshot that was selected
// before the independent checkpoint was acknowledged. The caller owns the
// stopped native database and checkpoint through completion.
func ReconcileAuthorRecovery(ctx context.Context, db *graphstore.DB, owner *authorcustody.Owner, namespace string,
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
	if state.Phase != authorcustody.Recovering || state.Recovery == nil || state.Identity.Origin != db.NodeID() {
		return nil, authorcustody.ErrConflict
	}
	var selectedSequence uint64
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		binding, err := graphstore.ReadNodeBinding(ctx, view.Snapshot)
		if err != nil {
			return err
		}
		if binding != state.Identity.Digest() {
			return authorcustody.ErrConflict
		}
		before, after := state.Recovery.Before, state.Recovery.After
		if view.Generation == after.Generation && view.Revision == after.Revision {
			selectedSequence = view.Snapshot.Sequence()
			return nil
		}
		if view.Generation == before.Generation && view.Revision == before.Revision {
			cut, err := ReadAuthorCustodyCut(ctx, view, namespace, true)
			if err != nil {
				return err
			}
			if cut == before {
				return authorcustody.ErrPending
			}
		}
		return authorcustody.ErrConflict
	}); err != nil {
		return nil, err
	}
	coverage, err := resolve(ctx, state.Identity, state.Epoch)
	if err != nil {
		return nil, err
	}
	if err := CheckAuthorCoverageEpoch(coverage, state.Identity, state.Epoch); err != nil {
		return nil, err
	}
	cut, err := VerifyStoppedAuthorCut(ctx, db, namespace, coverage, policy, false)
	if err != nil {
		return nil, err
	}
	if cut != state.Recovery.After {
		return nil, authorcustody.ErrConflict
	}
	checkSelected := func(view *graphstore.ReadView) error {
		if view.Generation != cut.Generation || view.Revision != cut.Revision || view.Snapshot.Sequence() != selectedSequence {
			return authorcustody.ErrConflict
		}
		current, err := owner.State()
		if err != nil {
			return err
		}
		if current.Revision != state.Revision {
			return authorcustody.ErrConflict
		}
		return ctx.Err()
	}
	if err := db.WithReadView(checkSelected); err != nil {
		return nil, err
	}
	lower, upper, err := observe(ctx, state.Identity, state.Epoch)
	if err != nil {
		return nil, errors.Join(authorcustody.ErrPending, err)
	}
	if !coverage.ValidAt(lower, upper) {
		return nil, authorcustody.ErrPending
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		if err := checkSelected(view); err != nil {
			return err
		}
		return owner.FinishRecovery(state.Epoch, cut)
	}); err != nil {
		return nil, errors.Join(authorcustody.ErrPending, err)
	}
	return coverage, nil
}
