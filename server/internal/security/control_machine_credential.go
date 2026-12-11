package security

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"math"
	"slices"
	"time"
)

const machineCredentialChangeVersion uint16 = 1
const machineCredentialChangeDomain = "lantern/security/machine-credential-change\x00\x01"

// machineCredentialChange is the exact intent of an offline operator. Empty
// ReplacesDigest provisions one credential. A predecessor and a replacement
// rotate it atomically. A predecessor by itself revokes it.
type machineCredentialChange struct {
	Version        uint16
	Scope          [32]byte
	Reviewed       SemanticCut
	Prefix         [32]byte
	Slot           uint64
	Origin         uint32
	NotBefore      time.Time
	ExpiresAt      time.Time
	Identity       Identity
	ReplacesDigest string
	Replacement    *MachineCredential
}

func (c machineCredentialChange) signingBytes() ([]byte, error) {
	if c.Version != machineCredentialChangeVersion || c.Scope == [32]byte{} || !c.Reviewed.valid() ||
		c.Prefix == [32]byte{} || c.Origin == 0 || c.Slot == math.MaxUint64 || c.Identity.Kind != MachinePrincipal || !c.Identity.valid() ||
		!s2cCanonicalTime(c.NotBefore, false) || !s2cCanonicalTime(c.ExpiresAt, false) || !c.ExpiresAt.After(c.NotBefore) ||
		c.ExpiresAt.Sub(c.NotBefore) > MaxMachineCredentialLifetime ||
		c.ReplacesDigest == "" && c.Replacement == nil || c.ReplacesDigest != "" && !validHexDigest(c.ReplacesDigest) {
		return nil, ErrS1Contract
	}
	if replacement := c.Replacement; replacement != nil {
		if !replacement.valid() || replacement.Identity != c.Identity || replacement.Digest == c.ReplacesDigest ||
			!s2cCanonicalTime(replacement.CreatedAt, false) || !s2cCanonicalTime(replacement.ExpiresAt, false) {
			return nil, ErrS1Contract
		}
	}
	encoded, err := json.Marshal(c)
	if err != nil {
		return nil, ErrS1Contract
	}
	return append([]byte(machineCredentialChangeDomain), encoded...), nil
}

type machineCredentialWitness struct {
	Change    machineCredentialChange
	Signature machineOperatorSignature
}

type machineOperatorSignature [ed25519.SignatureSize]byte

func (s machineOperatorSignature) MarshalText() ([]byte, error) {
	return base64.RawURLEncoding.AppendEncode(nil, s[:]), nil
}

func (s *machineOperatorSignature) UnmarshalText(encoded []byte) error {
	if len(encoded) != base64.RawURLEncoding.EncodedLen(len(s)) {
		return ErrS1Contract
	}
	n, err := base64.RawURLEncoding.Strict().Decode(s[:], encoded)
	if err != nil || n != len(s) {
		return ErrS1Contract
	}
	return nil
}

// verifyMachineCredentialWitness takes the pinned operator key and the native
// origin's authenticated consumption interval. Historical verification uses the
// same interval recorded in the signed handoff.
func verifyMachineCredentialWitness(w machineCredentialWitness, operator [ed25519.PublicKeySize]byte, scope [32]byte, low, high time.Time) ([]byte, error) {
	c := w.Change
	encoded, err := c.signingBytes()
	if err != nil || !s2cCanonicalTime(low, false) || !s2cCanonicalTime(high, false) || high.Before(low) ||
		scope != c.Scope || low.Before(c.NotBefore) || !high.Before(c.ExpiresAt) ||
		!s2cValidPublicKey(operator) || !ed25519.Verify(ed25519.PublicKey(operator[:]), encoded, w.Signature[:]) {
		return nil, ErrPermissionDenied
	}
	if replacement := c.Replacement; replacement != nil && (low.Before(replacement.CreatedAt) || !high.Before(replacement.ExpiresAt)) {
		return nil, ErrPermissionDenied
	}
	return encoded, nil
}

// assessMachineCredentialChange measures and builds the deterministic successor
// of the exact certified slot and prefix. Installing the proposed projection
// belongs to native consensus.
func assessMachineCredentialChange(state *S1ApplyState, witness machineCredentialWitness, operator [ed25519.PublicKeySize]byte, scope [32]byte, low, high time.Time) (*S1Projection, error) {
	if state == nil || state.projection == nil || state.projection.snapshot == nil {
		return nil, ErrS1Contract
	}
	p := state.projection
	c := witness.Change
	if c.Reviewed != p.cut || c.Prefix != state.prefix || c.Slot != state.slot {
		return nil, ErrRevisionConflict
	}
	encoded, err := verifyMachineCredentialWitness(witness, operator, scope, low, high)
	if err != nil {
		return nil, err
	}
	if c.ReplacesDigest != "" {
		predecessor, known := p.snapshot.machines[c.ReplacesDigest]
		if !known || predecessor.Identity != c.Identity {
			return nil, ErrRevisionConflict
		}
	}
	if c.Replacement != nil {
		if _, active := p.snapshot.AccessFor(c.Identity); !active {
			return nil, ErrPermissionDenied
		}
		if _, exists := p.snapshot.machines[c.Replacement.Digest]; exists {
			return nil, ErrRevisionConflict
		}
	}
	if p.cut.Sequence == math.MaxUint64 {
		return nil, ErrS1Contract
	}
	image := p.Image()
	if c.ReplacesDigest != "" {
		image.MachineCredentials = slices.DeleteFunc(image.MachineCredentials, func(credential MachineCredential) bool {
			return credential.Digest == c.ReplacesDigest
		})
	}
	limit := state.configuration.Capacity.ImageBytes
	if c.Replacement != nil {
		if len(image.MachineCredentials) == MaxMachineCredentials {
			return nil, ErrControlReserve
		}
		image.MachineCredentials = append(image.MachineCredentials, *c.Replacement)
		limit -= state.configuration.Capacity.RestrictiveImageBytes
	}
	snapshot, err := compileImage(image, p.snapshot.limits, p.snapshot)
	if err != nil {
		return nil, err
	}
	if len(snapshot.image) > int(limit) {
		return nil, ErrControlReserve
	}
	next := &S1Projection{snapshot: snapshot, lineage: p.lineage, cut: p.cut}
	next.cut.Sequence++
	next.cut.Previous = s1Digest("cut", p.cut)
	next.cut.Projection = next.projectionDigest()
	next.cut.Frontier = s1Digest("machine-credential-event-v1", struct {
		Previous [32]byte
		Change   string
	}{p.cut.Frontier, string(encoded)})
	return next, nil
}
