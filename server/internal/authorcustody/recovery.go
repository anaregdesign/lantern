package authorcustody

import (
	"bytes"
	"errors"
	"math"

	"github.com/anaregdesign/lantern/core/mutationreceipt"
)

const (
	recoveryBefore      = "before"
	recoveryAfterImage  = "after"
	recoveryReservation = "reservation"
)

// Recovery pins the verified same-epoch donor proof and both exact native
// cuts. The author keeps its selected epoch and cannot write during recovery.
type Recovery struct {
	Proof         [32]byte
	Before, After Cut
}

func (recovery Recovery) valid(identity Identity) bool {
	before, after := recovery.Before, recovery.After
	if recovery.Proof == ([32]byte{}) || !before.recoveryWitness(identity) || !after.recoveryWitness(identity) ||
		after.Generation <= before.Generation || before.Revision == math.MaxUint64 || after.Revision != before.Revision+1 ||
		before.LocalSeq == math.MaxUint64 || after.LocalSeq != before.LocalSeq+1 ||
		after.Origin != before.Origin || after.Original != before.Original || after.Clock.Less(before.Clock) ||
		!after.Receipt.continuesEpoch(before.Receipt) {
		return false
	}
	if before.Receipt.Epoch == (mutationreceipt.Epoch{}) {
		return true
	}
	return after.Receipt.Generation != before.Receipt.Generation && after.Receipt.BaselineDigest != ([32]byte{})
}

// BeginRecovery durably reserves one exact same-epoch Snapshot selection.
// The caller verifies the signed donor proof and supplies the cuts from the
// same native selector witness before allowing that selector to proceed.
func (o *Owner) BeginRecovery(epoch Epoch, proof [32]byte, before, after Cut) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.checkActiveLocked(epoch, before); err != nil {
		return err
	}
	recovery := Recovery{Proof: proof, Before: before, After: after}
	state := o.state
	if state.Revision > math.MaxUint64-2 {
		return ErrInvalid
	}
	if !recovery.valid(state.Identity) {
		return ErrConflict
	}
	state.Phase, state.Acknowledged, state.Recovery = Recovering, before, &recovery
	state.Revision++
	if err := o.lease.WithPath(func(path string) error {
		for _, candidate := range []struct {
			slot string
			data State
		}{
			{recoveryBefore, settledRecovery(state, before)},
			{recoveryAfterImage, settledRecovery(state, after)},
			{recoveryReservation, state},
		} {
			if err := writeRecoveryCheckpoint(recoveryCheckpoint(path, candidate.slot), candidate.data, o.disk); err != nil {
				return err
			}
		}
		if err := selectRecoveryCheckpoint(recoveryCheckpoint(path, recoveryReservation), path, o.disk); err != nil {
			o.faulted = true
			return errors.Join(ErrUncertain, err)
		}
		return nil
	}); err != nil {
		return err
	}
	o.state = state
	o.liveRecovery = true
	return nil
}

// FinishRecovery acknowledges the exact durably selected postimage. The
// caller verifies the selected native certificate and current authorization.
// It may settle a pending recovery after reopen only with the full postimage.
func (o *Owner) FinishRecovery(epoch Epoch, observed Cut) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.readyLocked(); err != nil {
		return err
	}
	state := o.state
	if state.Phase != Recovering || state.Epoch != epoch || state.Recovery.After != observed {
		return ErrConflict
	}
	return o.completeRecoveryLocked(state, observed, recoveryAfterImage)
}

// AbortRecovery clears an exact live reservation when its caller has proof the
// reserved selector definitely did not commit. Reopen alone cannot establish
// that proof from the old image.
func (o *Owner) AbortRecovery(epoch Epoch, observed Cut) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.readyLocked(); err != nil {
		return err
	}
	state := o.state
	if !o.liveRecovery || state.Phase != Recovering || state.Epoch != epoch || state.Recovery.Before != observed {
		return ErrConflict
	}
	return o.completeRecoveryLocked(state, observed, recoveryBefore)
}

func settledRecovery(state State, observed Cut) State {
	state.Phase, state.Acknowledged, state.Recovery = Active, observed, nil
	state.Revision++
	return state
}

func (o *Owner) completeRecoveryLocked(state State, observed Cut, slot string) error {
	if state.Revision == math.MaxUint64 {
		return ErrInvalid
	}
	next := settledRecovery(state, observed)
	if err := o.lease.WithPath(func(path string) error {
		prepared := recoveryCheckpoint(path, slot)
		stored, err := readCheckpoint(prepared)
		if err != nil {
			return err
		}
		want, err := encodeCheckpoint(next)
		if err != nil {
			return err
		}
		have, err := encodeCheckpoint(stored)
		if err != nil || !bytes.Equal(have, want) {
			return ErrConflict
		}
		return selectRecoveryCheckpoint(prepared, path, o.disk)
	}); err != nil {
		o.faulted = true
		return errors.Join(ErrUncertain, err)
	}
	o.state = next
	o.liveRecovery = false
	return nil
}
