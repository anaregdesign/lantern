package security

import (
	"context"
	"crypto/ed25519"
	"errors"
	"math"
	"strings"
	"time"
)

// MachineCredentialReview is a bounded digest-only operator input tied to the
// node and exact native cut that produced it.
type MachineCredentialReview struct {
	Scope, Prefix, Operator [32]byte
	Cut                     SemanticCut
	Slot                    uint64
	Origin                  uint32
	NotBefore               time.Time
}

type machineCredentialResult struct {
	Applied bool
	Slot    uint64
}

func (o *authorityOriginOwner) machineReview(ctx context.Context) (MachineCredentialReview, error) {
	n := o.network
	k := n.kernel
	k.gate.Lock()
	defer k.gate.Unlock()
	defer k.poisonPanic()
	if ctx.Err() != nil || !o.machineOriginLocked() || k.chosen != nil {
		return MachineCredentialReview{}, ErrAuthorityUnavailable
	}
	now, _, err := n.receiver.currentLocked()
	if err != nil {
		return MachineCredentialReview{}, ErrAuthorityUnavailable
	}
	s := k.replayState
	return MachineCredentialReview{k.trust.scope, s.prefix, k.trust.machineOperator, s.projection.cut, s.slot, o.descriptor.ID, time.Unix(0, int64(now.utc.low)).UTC()}, nil
}

func (o *authorityOriginOwner) machineOriginLocked() bool {
	k := o.network.kernel
	member, found := k.trust.member(k.config.Member)
	return k.readyLocked() == nil && !o.closed && found && member.Proposer && o.descriptor.ID == k.config.OwnedOrigin &&
		o.descriptor.Namespace > k.replayState.retiredThrough && o.descriptor.Profile == authorityAdmissionProfile() &&
		s2cValidPublicKey(k.trust.machineOperator) && len(o.key) == ed25519.PrivateKeySize
}

// One bounded index into the retained certified history proves the exact
// operator action. An installed different value is a definite stale cut.
// An accepted or reserved candidate without an installed outcome is unresolved.
func (o *authorityOriginOwner) machineResultLocked(op OperationIdentity, change machineCredentialChange) (machineCredentialResult, error) {
	k := o.network.kernel
	if k.readyLocked() != nil {
		return machineCredentialResult{}, ErrAuthorityUnavailable
	}
	slot := change.Slot + 1
	if k.replayState.slot >= slot {
		h := k.history[slot-1].h
		if h == nil || h.handoff.machine == nil || h.handoff.operation != op {
			return machineCredentialResult{}, ErrRevisionConflict
		}
		return machineCredentialResult{Applied: true, Slot: slot}, nil
	}
	if k.replayState.slot != change.Slot || k.replayState.prefix != change.Prefix || k.replayState.projection.cut != change.Reviewed {
		return machineCredentialResult{}, ErrRevisionConflict
	}
	return machineCredentialResult{}, nil
}

func (o *authorityOriginOwner) machineChange(ctx context.Context, witness machineCredentialWitness, submit bool) (machineCredentialResult, error) {
	if !o.network.enterCall() {
		return machineCredentialResult{}, ErrAuthorityUnavailable
	}
	defer o.network.calls.Done()
	op, err := machineCredentialOperation(witness)
	change := witness.Change
	k := o.network.kernel
	key := k.trust.machineOperator
	unsigned, signErr := change.signingBytes()
	if err != nil || signErr != nil || !s2cValidPublicKey(key) || change.Scope != k.trust.scope ||
		!ed25519.Verify(key[:], unsigned, witness.Signature[:]) {
		return machineCredentialResult{}, ErrPermissionDenied
	}

	result, candidate, err := o.machineCheckOrSeal(ctx, witness, op, submit)
	if err != nil || result.Applied || candidate == ([32]byte{}) {
		return result, err
	}
	target := s2cBeginTarget{change.Slot + 1, change.Prefix}
	_, driveErr := o.network.driveAt(ctx, candidate, &target)
	k.gate.Lock()
	defer k.gate.Unlock()
	result, err = o.machineResultLocked(op, change)
	if err != nil || result.Applied {
		return result, err
	}
	return result, errors.Join(errS2CUnknown, driveErr)
}

func (o *authorityOriginOwner) machineCheckOrSeal(ctx context.Context, w machineCredentialWitness, op OperationIdentity, submit bool) (machineCredentialResult, [32]byte, error) {
	k := o.network.kernel
	k.gate.Lock()
	defer k.gate.Unlock()
	defer k.poisonPanic()
	var zero [32]byte
	if ctx.Err() != nil {
		return machineCredentialResult{}, zero, ctx.Err()
	}
	change := w.Change
	r, err := o.machineResultLocked(op, change)
	if err != nil || r.Applied || !submit {
		return r, zero, err
	}
	if !o.machineOriginLocked() || change.Origin != o.descriptor.ID {
		return r, zero, ErrAuthorityUnavailable
	}
	id := machineCredentialID(op, o.descriptor.Namespace)
	if serial := k.originIDs[id]; serial != 0 {
		digest := k.serials[serial]
		if h := k.origins[digest]; h != nil && h.handoff.machine != nil && h.handoff.operation == op {
			return r, digest, nil
		}
		// An interrupted reservation cannot be replaced with a later consume.
		return r, zero, errS2CUnknown
	}
	if k.chosen != nil || k.originSerial == math.MaxUint64 {
		return r, zero, ErrAuthorityUnavailable
	}
	candidate, err := o.sealMachineCredentialLocked(ctx, w, op, id)
	return r, candidate, err
}

func (o *authorityOriginOwner) sealMachineCredentialLocked(ctx context.Context, w machineCredentialWitness, op OperationIdentity, id FullChangeID) ([32]byte, error) {
	n, k := o.network, o.network.kernel
	start, end, err := o.eligibilityLocked(ctx)
	if err != nil {
		return [32]byte{}, err
	}
	now, active, err := n.receiver.currentLocked()
	if err != nil {
		return [32]byte{}, err
	}
	h := machineHistoricalHeader{Version: machineCredentialChangeVersion, Scope: k.trust.scope, Origin: o.descriptor.ID, Incarnation: o.descriptor.Incarnation,
		ID: id, Serial: k.originSerial + 1, Operation: op.digest, Witness: w, Time: authoritySampleClaim(now, active), Workloads: n.binding, Renewal: []byte(active.certificate.raw)}
	body, historical, err := o.previewMachineHistorical(h, op, start, end)
	if err != nil {
		return [32]byte{}, err
	}
	// The final sample can grow only these unsigned counters; the renewal,
	// witness and identity are frozen. Bound storage and chosen credit before
	// awarding one durable origin reservation.
	maximum := h
	maximum.Time.Counter, maximum.Time.SourceSequence, maximum.Time.UTCLow, maximum.Time.UTCHigh = math.MaxUint64, math.MaxUint64, math.MaxUint64, math.MaxUint64
	maxBody, err := machineHistoricalBody(maximum, k.trust.bounds)
	if err != nil {
		return [32]byte{}, err
	}
	hBound := uint64(len(maxBody) + ed25519.SignatureSize)
	if uint64(len(k.pending)) >= k.config.PendingCount || k.pendingBytes > k.config.PendingBytes || hBound > k.config.PendingBytes-k.pendingBytes {
		return [32]byte{}, errS2CCapacity
	}
	preview, err := s2cPreviewCandidate(k.trust, k.b.state, k.trust.genesis.roots, k.config.BScope, k.b.receipt, historical,
		s2cLogicalCommit(k.trust, k.replayState.slot+1, historical.digest()))
	if err != nil {
		return [32]byte{}, err
	}
	historical.raw = strings.Repeat(" ", int(hBound))
	// Only the commit value, installed prefix and capsule digest can grow
	// when the final consume changes their [32]byte JSON representations.
	preview.charge += 3 * 32 * 2
	credit, err := k.completionCredit(historical, preview)
	if err != nil {
		return [32]byte{}, err
	}
	originCharge, err := s2cPCharge(hBound)
	if err != nil {
		return [32]byte{}, err
	}
	credit.PBytes, err = s2CheckedAdd(credit.PBytes, originCharge)
	if err != nil {
		return [32]byte{}, err
	}
	credit.PRecords++
	if _, err = k.reserveOriginLocked(id, op.digest, credit); err != nil {
		return [32]byte{}, err
	}
	if err = ctx.Err(); err != nil {
		return [32]byte{}, err
	}
	now, sameActive, err := n.receiver.currentLocked()
	if err != nil || sameActive != active {
		return [32]byte{}, ErrAuthorityUnavailable
	}
	h.Time = authoritySampleClaim(now, active)
	body, historical, err = o.previewMachineHistorical(h, op, start, end)
	if err != nil {
		return [32]byte{}, err
	}
	if uint64(len(body)+ed25519.SignatureSize) > hBound {
		k.unknown = errS2CUnknown
		return [32]byte{}, k.unknown
	}
	// Check the exact frozen successor against the hard common and local
	// capsule/payload limits before sealing the final native consume.
	if _, err = s2cPreviewCandidate(k.trust, k.b.state, k.trust.genesis.roots, k.config.BScope, k.b.receipt, historical,
		s2cLogicalCommit(k.trust, k.replayState.slot+1, historical.digest())); err != nil {
		return [32]byte{}, err
	}
	return k.persistSealedOriginLocked(append(body, ed25519.Sign(o.key, body)...))
}

func (o *authorityOriginOwner) previewMachineHistorical(h machineHistoricalHeader, op OperationIdentity, start, end time.Time) ([]byte, *s2cHistoricalH, error) {
	k := o.network.kernel
	low, high := h.Time.utcTimes()
	if low.Before(start) || !high.Before(end) {
		return nil, nil, ErrAuthorityUnavailable
	}
	body, err := machineHistoricalBody(h, k.trust.bounds)
	if err != nil {
		return nil, nil, err
	}
	handoff, err := machineHistoricalHandoff(h, k.trust, op, o.descriptor, body)
	if err != nil {
		return nil, nil, err
	}
	return body, &s2cHistoricalH{scope: k.trust.scope, raw: string(body), handoff: handoff, originID: o.descriptor.ID}, nil
}
