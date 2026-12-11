package authorcustody

import (
	"bytes"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"math"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
)

// Freeze seals one exact settled cut and its transition. Signature bytes are
// returned only after the independent FROZEN record is durable. The same
// transition may retrieve the stored signature after a restart.
func (o *Owner) Freeze(epoch Epoch, observed Cut, transition historycoverage.Transition, signer crypto.Signer) (historycoverage.SignedFence, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.readyLocked(); err != nil {
		return historycoverage.SignedFence{}, err
	}
	state := o.state
	if state.Phase == Frozen {
		if state.Epoch != epoch || state.Acknowledged != observed || state.Transition != transition {
			return historycoverage.SignedFence{}, ErrConflict
		}
		if len(state.Fence) != 0 {
			return state.frozenProof()
		}
	} else if err := o.checkActiveLocked(epoch, observed); err != nil {
		return historycoverage.SignedFence{}, err
	}
	if signer == nil || !observed.recoveryWitness(state.Identity) || !transitionFencesEpoch(transition, state.Identity, epoch) {
		return historycoverage.SignedFence{}, ErrConflict
	}
	receipt, ok := frozenReceiptProof(transition, observed)
	if !ok {
		return historycoverage.SignedFence{}, ErrConflict
	}
	public, ok := signer.Public().(ed25519.PublicKey)
	if !ok || !bytes.Equal(public, state.Identity.Key[:]) {
		return historycoverage.SignedFence{}, ErrInvalid
	}
	if state.Phase != Frozen {
		// Persist the prohibition before signing, even for a signer whose
		// operation may outlive or be observed outside this process.
		state.Phase, state.Transition, state.Acknowledged = Frozen, transition, observed
		if err := o.persistLocked(state); err != nil {
			return historycoverage.SignedFence{}, err
		}
	}
	fence := historycoverage.Fence{Binding: epoch.Binding, LastSeq: observed.Origin.LastSeq, LastHLC: observed.Origin.LastHLC, ReceiptCut: receipt}
	signature, err := signer.Sign(rand.Reader, transition.FenceSigningMessage(fence), crypto.Hash(0))
	if err != nil {
		return historycoverage.SignedFence{}, err
	}
	if len(signature) != ed25519.SignatureSize {
		return historycoverage.SignedFence{}, ErrInvalid
	}
	copy(fence.Signature[:], signature)
	signed := historycoverage.SignedFence{Transition: transition, Fence: fence}
	encoded, err := signed.MarshalBinary()
	if err != nil {
		return historycoverage.SignedFence{}, err
	}
	state.Fence = encoded
	if err = o.persistLocked(state); err != nil {
		return historycoverage.SignedFence{}, err
	}
	return signed, nil
}

// CheckFrozen binds a restored image or stopped-node recovery point to the
// independently sealed final cut. It confers no ordinary serving authority.
func (o *Owner) CheckFrozen(epoch Epoch, observed Cut) (historycoverage.SignedFence, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.checkFrozenLocked(epoch, observed)
}

func (o *Owner) checkFrozenLocked(epoch Epoch, observed Cut) (historycoverage.SignedFence, error) {
	if err := o.readyLocked(); err != nil {
		return historycoverage.SignedFence{}, err
	}
	state := o.state
	if state.Phase != Frozen || state.Epoch != epoch || state.Acknowledged != observed {
		return historycoverage.SignedFence{}, ErrConflict
	}
	return state.frozenProof()
}

// BeginSelection admits exactly one verified successor and its frozen local
// preimage and candidate witness. lookup belongs to the actual pinned donor
// cut. after is measured from the detached local candidate before native
// selection. Resuming the same plan is idempotent.
func (o *Owner) BeginSelection(verified *historycoverage.Verified, actual historycoverage.Cut, lookup func(hlc.NodeID) (historycoverage.OriginPoint, error), before, after Cut) error {
	return o.beginSelection(verified, actual, historycoverage.ReceiptHandoffWitness{}, lookup, before, after)
}

// BeginReceiptHandoffSelection binds the independently verified staged donor
// artifact and the exact local ledger transformation to the stopped selector.
func (o *Owner) BeginReceiptHandoffSelection(verified *historycoverage.Verified, actual historycoverage.Cut, witness historycoverage.ReceiptHandoffWitness,
	lookup func(hlc.NodeID) (historycoverage.OriginPoint, error), before, after Cut,
) error {
	if witness == (historycoverage.ReceiptHandoffWitness{}) {
		return ErrInvalid
	}
	return o.beginSelection(verified, actual, witness, lookup, before, after)
}

func (o *Owner) beginSelection(verified *historycoverage.Verified, actual historycoverage.Cut, witness historycoverage.ReceiptHandoffWitness,
	lookup func(hlc.NodeID) (historycoverage.OriginPoint, error), before, after Cut,
) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.readyLocked(); err != nil {
		return err
	}
	state := o.state
	identity := state.Identity
	if verified == nil || lookup == nil || !before.recoveryWitness(identity) || !after.recoveryWitness(identity) ||
		after.Clock.Less(before.Clock) {
		return ErrInvalid
	}
	transition := verified.Transition()
	if !receiptSelectionMatches(transition.ReceiptHandoff, witness, before.Receipt, after.Receipt) {
		return ErrConflict
	}
	author, present := verified.Author(identity.Member)
	if transition.Domain != identity.Domain || !present || !identity.matches(author.Binding) {
		return ErrConflict
	}
	epoch := Epoch{
		Number: verified.Epoch(), Certificate: verified.Digest(), Roster: verified.ActiveRosterDigest(),
		Cohort: verified.ActiveCohort(), Starts: transition.Starts, Ends: transition.Ends, Binding: author.Binding,
	}
	selection := Selection{Epoch: epoch, Before: before, After: after, Donor: actual, ReceiptHandoff: witness}
	switch state.Phase {
	case Selecting:
		return o.checkPreparedSelectionLocked(selection)
	case Frozen:
		signed, err := o.checkFrozenLocked(state.Epoch, before)
		if err != nil {
			return err
		}
		predecessor, found := verified.PredecessorFence(identity.Member)
		if !found || predecessor != signed.Fence || transition != signed.Transition {
			return ErrConflict
		}
	case Unenrolled:
		// A member that already authored the predecessor must reopen its
		// original custody. Initial members and genuinely new successor
		// members both start at the established empty local cut.
		if _, previouslyEnrolled := verified.PredecessorFence(identity.Member); previouslyEnrolled || transition.ReceiptHandoff.IsRotation() ||
			before.Origin.LastSeq != 0 || before.LocalSeq != 0 {
			return ErrConflict
		}
	default:
		return ErrConflict
	}
	var local historycoverage.OriginPoint
	var seenLocal bool
	lookupSelected := func(origin hlc.NodeID) (historycoverage.OriginPoint, error) {
		if origin != identity.Origin {
			return lookup(origin)
		}
		if seenLocal {
			return local, nil
		}
		point, err := lookup(origin)
		if err == nil {
			local, seenLocal = point, true
		}
		return point, err
	}
	var proofErr error
	if transition.ReceiptHandoff.IsRotation() {
		proofErr = verified.CheckReceiptHandoff(actual, witness, lookupSelected)
	} else {
		proofErr = verified.CheckCut(actual, lookupSelected)
	}
	if proofErr != nil {
		return proofErr
	}
	if !seenLocal || local != after.Origin || local != before.Origin || after.Original != before.Original {
		return ErrConflict
	}
	if state.Revision > math.MaxUint64-2 {
		return ErrInvalid
	}
	state.Phase, state.Selection = Selecting, &selection
	state.Revision++
	return o.prepareCustodyLocked(state, namedCheckpoint{recoveryAfterImage, settledSelection(state)})
}

// CheckPreparedSelection verifies that the exact stopped selector still has
// its durable activation checkpoint before retrying the native write.
func (o *Owner) CheckPreparedSelection(selection Selection) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.readyLocked(); err != nil {
		return err
	}
	return o.checkPreparedSelectionLocked(selection)
}

func (o *Owner) checkPreparedSelectionLocked(selection Selection) error {
	state := o.state
	if state.Phase != Selecting || state.Selection == nil || *state.Selection != selection {
		return ErrConflict
	}
	if state.Revision == math.MaxUint64 {
		return ErrInvalid
	}
	return o.lease.WithPath(func(path string) error {
		return matchPreparedCheckpoint(recoveryCheckpoint(path, recoveryAfterImage), settledSelection(state))
	})
}

// FinishSelection opens the successor authority only after the exact staged
// local cut was selected durably and a qualified interval still fits the same
// verified certificate. Old or mismatched images leave custody closed.
func (o *Owner) FinishSelection(verified *historycoverage.Verified, observed Cut, lower, upper time.Time) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.readyLocked(); err != nil {
		return err
	}
	if verified == nil || !verified.ValidAt(lower, upper) ||
		verified.Transition().ReceiptHandoff.IsRotation() && verified.ReceiptCandidate().HighWaterMillis > lower.UnixMilli() {
		return ErrConflict
	}
	state := o.state
	if state.Phase == Active && state.Pending == nil && state.Epoch.Certificate == verified.Digest() && state.Acknowledged == observed {
		return nil
	}
	if state.Phase != Selecting || state.Selection == nil || state.Selection.Epoch.Certificate != verified.Digest() ||
		state.Selection.Epoch.Number != verified.Epoch() || state.Selection.Donor != verified.Cut() ||
		state.Selection.After != observed || state.Selection.ReceiptHandoff.Candidate != verified.ReceiptCandidate() {
		return ErrConflict
	}
	if state.Revision == math.MaxUint64 {
		return ErrInvalid
	}
	return o.selectPreparedCustodyLocked(recoveryAfterImage, settledSelection(state))
}

func settledSelection(state State) State {
	state.Revision++
	state.Phase = Active
	state.Epoch = state.Selection.Epoch
	state.Acknowledged = state.Selection.After
	state.Selection = nil
	state.Fence = nil
	state.Transition = historycoverage.Transition{}
	return state
}
