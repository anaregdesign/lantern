package authorcustody

import (
	"time"

	"github.com/anaregdesign/lantern/server/internal/historycoverage"
)

// ActivateGenesis acknowledges an explicitly verified empty history after
// the exact certificate and roster have been durably stored in the selected
// native Graph. This transition is available only to a newly enrolled Origin.
func (o *Owner) ActivateGenesis(verified *historycoverage.Verified, observed Cut, lower, upper time.Time) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.readyLocked(); err != nil {
		return err
	}
	state := o.state
	if !verified.IsEmptyGenesis() || !verified.ValidAt(lower, upper) ||
		verified.Transition().Domain != state.Identity.Domain || !observed.recoveryWitness(state.Identity) ||
		observed.Generation != 1 || observed.Revision != 2 || observed.LocalSeq != 0 ||
		observed.Origin != (historycoverage.OriginPoint{}) || observed.Receipt.Count != 0 || observed.Receipt.RetiredCount != 0 {
		return ErrConflict
	}
	author, ok := verified.Author(state.Identity.Member)
	if !ok || !state.Identity.matches(author.Binding) {
		return ErrConflict
	}
	transition := verified.Transition()
	epoch := Epoch{
		Number: verified.Epoch(), Certificate: verified.Digest(), Roster: verified.ActiveRosterDigest(),
		Cohort: verified.ActiveCohort(), Starts: transition.Starts, Ends: transition.Ends, Binding: author.Binding,
	}
	if state.Phase == Active && state.Pending == nil && state.Epoch == epoch && state.Acknowledged == observed {
		return nil
	}
	if state.Phase != Unenrolled {
		return ErrConflict
	}
	state.Phase, state.Epoch, state.Acknowledged = Active, epoch, observed
	return o.persistLocked(state)
}
