package security

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"time"
)

const machineHistoricalMagic = "lantern/security/machine-credential-handoff\x00\x01"

const MachineCredentialRequestLimit = 8192

type authorityMachineAuthorization struct {
	witness     machineCredentialWitness
	operator    [32]byte
	scope       [32]byte
	low, high   time.Time
	attestation [32]byte
}

type machineHistoricalHeader struct {
	Version     uint16
	Scope       [32]byte
	Origin      uint32
	Incarnation [16]byte
	ID          FullChangeID
	Serial      uint64
	Operation   [32]byte
	Witness     machineCredentialWitness
	Time        authorityConsumeTime
	Workloads   [32]byte
	Renewal     []byte
}

func (h *S1Handoff) isExactPrefixOperator() bool {
	return h.configured != nil || h.machine != nil
}

func (h *S1Handoff) machineDigest() [32]byte {
	a := h.machine
	return s1Digest("machine-credential-handoff-v1", struct {
		ID                    FullChangeID
		Operation, Origin     [32]byte
		Serial                uint64
		Operator, Attestation [32]byte
	}{h.id, h.operation.digest, h.origin, h.serial, a.operator, a.attestation})
}

func (h *S1Handoff) validMachine(scope SemanticCut) bool {
	if h.configured != nil || h.authorization != nil || !h.id.valid() || h.id.Domain != scope.Domain || h.id.Cohort != scope.Cohort ||
		h.origin == ([32]byte{}) || h.serial == 0 || h.machine.attestation == ([32]byte{}) {
		return false
	}
	a := h.machine
	op, err := machineCredentialOperation(a.witness)
	return err == nil && op == h.operation && h.operation.reviewed.Domain == scope.Domain && h.operation.reviewed.Cohort == scope.Cohort &&
		machineCredentialID(h.operation, h.id.Namespace) == h.id
}

func machineCredentialOperation(w machineCredentialWitness) (OperationIdentity, error) {
	if _, err := w.Change.signingBytes(); err != nil {
		return OperationIdentity{}, err
	}
	wire, err := json.Marshal(w)
	if err != nil || len(wire) > MachineCredentialRequestLimit {
		return OperationIdentity{}, ErrS1Contract
	}
	return OperationIdentity{actor: w.Change.Identity, reviewed: w.Change.Reviewed, canonical: string(wire), digest: sha256.Sum256(wire)}, nil
}

func machineCredentialID(op OperationIdentity, namespace uint64) FullChangeID {
	nonce := s2cHash("machine-credential-original-v1", op.digest)
	return FullChangeID{S1Version, op.reviewed.Domain, op.reviewed.Cohort, namespace, [16]byte(nonce[:16])}
}

func evaluateMachineCredentialCandidate(s, advanced *S1ApplyState, h *S1Handoff) (S1ApplyResult, error) {
	if h.id.Namespace <= s.retiredThrough {
		return S1ApplyResult{}, ErrRevisionConflict
	}
	a := h.machine
	next, err := assessMachineCredentialChange(s, a.witness, a.operator, a.scope, a.low, a.high)
	if err != nil {
		return S1ApplyResult{}, err
	}
	advanced.projection = next
	// The exact authenticated chosen record at the signed slot is this operator
	// action's retained outcome. It is never made a human management Original.
	return S1ApplyResult{State: advanced, Status: S1Original}, nil
}

func machineHistoricalBody(h machineHistoricalHeader, bounds s2cBounds) ([]byte, error) {
	if !bounds.valid() || len(h.Renewal) > authorityRenewalMaxCertificate {
		return nil, errS2CHistorical
	}
	raw, err := json.Marshal(h)
	if err != nil || uint64(len(raw)) > bounds.HeaderBytes ||
		uint64(len(machineHistoricalMagic)+len(raw)+ed25519.SignatureSize) > bounds.HistoricalBytes {
		return nil, errS2CHistorical
	}
	return append([]byte(machineHistoricalMagic), raw...), nil
}

func machineHistoricalHandoff(h machineHistoricalHeader, t *s2cTrust, op OperationIdentity, origin s2cOriginDescriptor, body []byte) (*S1Handoff, error) {
	low, high := h.Time.utcTimes()
	certificate := verifiedAuthorityConsumeTime(authorityHistoricalHeader{Time: h.Time, ConsumeUpper: high, Workloads: h.Workloads, Renewal: h.Renewal}, t, op, origin)
	change := h.Witness.Change
	if certificate == nil || certificate.request.statement.Prefix != change.Prefix || certificate.request.statement.Slot != change.Slot {
		return nil, errS2CHistorical
	}
	if _, err := verifyMachineCredentialWitness(h.Witness, t.machineOperator, t.scope, low, high); err != nil {
		return nil, errS2CHistorical
	}
	handoff := &S1Handoff{id: h.ID, operation: op, origin: t.originDigests[origin.ID], serial: h.Serial,
		machine: &authorityMachineAuthorization{witness: h.Witness, operator: t.machineOperator, scope: t.scope, low: low, high: high, attestation: sha256.Sum256(body)}}
	if !handoff.valid(t.genesis.state.projection.cut) {
		return nil, errS2CHistorical
	}
	return handoff, nil
}

func verifyMachineHistoricalH(t *s2cTrust, encoded []byte) (*s2cHistoricalH, error) {
	if t == nil || !s2cValidPublicKey(t.machineOperator) || uint64(len(encoded)) > t.bounds.HistoricalBytes ||
		len(encoded) <= len(machineHistoricalMagic)+ed25519.SignatureSize || !bytes.HasPrefix(encoded, []byte(machineHistoricalMagic)) {
		return nil, errS2CHistorical
	}
	body, signature := encoded[:len(encoded)-ed25519.SignatureSize], encoded[len(encoded)-ed25519.SignatureSize:]
	header := body[len(machineHistoricalMagic):]
	var h machineHistoricalHeader
	if uint64(len(header)) > t.bounds.HeaderBytes || s2StrictJSON(header, &h, t.genesis.state.configuration.Policy) != nil ||
		h.Version != machineCredentialChangeVersion || h.Scope != t.scope || h.Origin != h.Witness.Change.Origin || h.Serial == 0 {
		return nil, errS2CHistorical
	}
	origin, known := t.origin(h.Origin)
	if !known || origin.Profile != authorityAdmissionProfile() || h.Incarnation != origin.Incarnation ||
		h.ID.Namespace != origin.Namespace || !ed25519.Verify(origin.PublicKey[:], body, signature) {
		return nil, errS2CHistorical
	}
	canonical, err := machineHistoricalBody(h, t.bounds)
	if err != nil || !bytes.Equal(canonical, body) {
		return nil, errS2CHistorical
	}
	op, err := machineCredentialOperation(h.Witness)
	if err != nil || op.digest != h.Operation {
		return nil, errS2CHistorical
	}
	handoff, err := machineHistoricalHandoff(h, t, op, origin, body)
	if err != nil {
		return nil, err
	}
	return &s2cHistoricalH{scope: t.scope, raw: string(encoded), handoff: handoff, originID: origin.ID}, nil
}
