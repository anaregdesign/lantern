package historycoverage

import (
	"bytes"
	"crypto/ed25519"
	"encoding/binary"

	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

const (
	certificateMagic = "LHC2"
	fenceMagic       = "LHF2"

	receiptEpochPolicySize      = 16 + 32
	frozenReceiptCutSize        = 3*8 + 32
	receiptHandoffCandidateSize = 32 + 8
	transitionSize              = 4*32 + 4*8 + 16 + 2*receiptEpochPolicySize
	bindingSize                 = 16 + 32 + 16 + ed25519.PublicKeySize
	hlcSize                     = 8 + 4 + 16
	fenceSize                   = bindingSize + 8 + hlcSize + frozenReceiptCutSize + ed25519.SignatureSize
	authorSize                  = bindingSize + 8
	cutSize                     = 1 + 5*8 + hlcSize + 3*32
	certificateHeader           = len(certificateMagic) + transitionSize + cutSize + receiptHandoffCandidateSize + 2*2
	signaturesSize              = 2 * ed25519.SignatureSize

	// MaxCertificateBytes excludes the independently trusted signed rosters.
	MaxCertificateBytes = certificateHeader + MaxAuthors*fenceSize + MaxAuthors*authorSize + signaturesSize
	SignedFenceBytes    = len(fenceMagic) + transitionSize + fenceSize

	fenceSignatureDomain    = "lantern/d4/predecessor-fence/v2\x00"
	donorSignatureDomain    = "lantern/d4/donor-cut/v2\x00"
	operatorSignatureDomain = "lantern/d4/operator-certificate/v2\x00"
)

// Transition identifies the exact history handoff that every predecessor
// fences. It is established before the chosen donor freezes its final cut.
type Transition struct {
	Domain                          [32]byte
	PreviousEpoch, Epoch            uint64
	PreviousCertificate             [32]byte
	PredecessorRoster, ActiveRoster [32]byte
	Starts, Ends                    int64
	Donor                           [16]byte
	ReceiptHandoff                  ReceiptEpochHandoff
}

func (c Certificate) Transition() Transition {
	return Transition{Domain: c.Domain, PreviousEpoch: c.PreviousEpoch, Epoch: c.Epoch,
		PreviousCertificate: c.PreviousCertificate, PredecessorRoster: c.PredecessorRoster,
		ActiveRoster: c.ActiveRoster, Starts: c.Starts, Ends: c.Ends, Donor: c.Donor, ReceiptHandoff: c.ReceiptHandoff}
}

func (c *Certificate) setTransition(t Transition) {
	c.Domain, c.PreviousEpoch, c.Epoch = t.Domain, t.PreviousEpoch, t.Epoch
	c.PreviousCertificate, c.PredecessorRoster, c.ActiveRoster = t.PreviousCertificate, t.PredecessorRoster, t.ActiveRoster
	c.Starts, c.Ends, c.Donor = t.Starts, t.Ends, t.Donor
	c.ReceiptHandoff = t.ReceiptHandoff
}

func (t Transition) valid() bool {
	return t.Domain != ([32]byte{}) && t.ActiveRoster != ([32]byte{}) && t.Donor != ([16]byte{}) &&
		t.PreviousEpoch < t.Epoch && t.Starts > 0 && t.Starts < t.Ends &&
		(t.PreviousEpoch == 0) == (t.PreviousCertificate == ([32]byte{})) &&
		(t.PreviousEpoch == 0) == (t.PredecessorRoster == ([32]byte{})) &&
		(!t.ReceiptHandoff.IsRotation() || t.PreviousEpoch != 0 && t.ReceiptHandoff.valid())
}

// FenceSigningMessage is the canonical domain-separated predecessor signature
// input. The caller's durable writer authority owns when it may sign.
func (t Transition) FenceSigningMessage(f Fence) []byte {
	message := make([]byte, 0, len(fenceSignatureDomain)+transitionSize+fenceSize-ed25519.SignatureSize)
	message = appendTransition(append(message, fenceSignatureDomain...), t)
	return appendFencePoint(message, f)
}

func (c Certificate) FenceSigningMessage(f Fence) []byte {
	return c.Transition().FenceSigningMessage(f)
}

// SignedFence is a portable contribution to one certificate. Parsing
// establishes self-consistency, while certificate verification binds its key
// to the independently trusted predecessor roster and active author anchor.
type SignedFence struct {
	Transition Transition
	Fence      Fence
}

func (s SignedFence) MarshalBinary() ([]byte, error) {
	if err := s.validate(); err != nil {
		return nil, err
	}
	encoded := make([]byte, 0, SignedFenceBytes)
	encoded = appendTransition(append(encoded, fenceMagic...), s.Transition)
	encoded = appendFencePoint(encoded, s.Fence)
	return append(encoded, s.Fence.Signature[:]...), nil
}

func ParseSignedFence(raw []byte) (SignedFence, error) {
	if len(raw) != SignedFenceBytes || string(raw[:len(fenceMagic)]) != fenceMagic {
		return SignedFence{}, invalid("signed fence format or size")
	}
	d := decoder{raw: raw[len(fenceMagic):]}
	result := SignedFence{Transition: d.transition(), Fence: d.fence()}
	if err := result.validate(); err != nil {
		return SignedFence{}, err
	}
	return result, nil
}

func (s SignedFence) validate() error {
	f := s.Fence
	if !s.Transition.valid() || s.Transition.PreviousEpoch == 0 || !f.Binding.valid() ||
		!validPoint(f.Binding.Origin, OriginPoint{LastSeq: f.LastSeq, LastHLC: f.LastHLC}) ||
		!s.Transition.matchesReceiptFence(f.ReceiptCut) ||
		!ed25519.Verify(f.Binding.Key[:], s.Transition.FenceSigningMessage(f), f.Signature[:]) {
		return invalid("signed predecessor fence")
	}
	return nil
}

func (t Transition) matchesReceiptFence(cut FrozenReceiptCut) bool {
	if t.ReceiptHandoff.IsRotation() {
		return cut.valid()
	}
	return cut == (FrozenReceiptCut{})
}

// DonorSigningMessage binds the entire certificate body, including the exact
// selected cut and predecessor signatures, to the donor workload key.
func (c Certificate) DonorSigningMessage() ([]byte, error) {
	body, err := c.marshalBody()
	if err != nil {
		return nil, err
	}
	return signedMessage(donorSignatureDomain, body), nil
}

// OperatorSigningMessage also binds the independently supplied donor signature.
func (c Certificate) OperatorSigningMessage() ([]byte, error) {
	body, err := c.marshalBody()
	if err != nil {
		return nil, err
	}
	return signedMessage(operatorSignatureDomain, append(body, c.DonorSignature[:]...)), nil
}

func signedMessage(domain string, body []byte) []byte {
	message := make([]byte, 0, len(domain)+len(body))
	return append(append(message, domain...), body...)
}

// MarshalBinary encodes the canonical certificate. Serving code treats
// the bytes as evidence only after Verify succeeds.
func (c Certificate) MarshalBinary() ([]byte, error) {
	body, err := c.marshalBody()
	if err != nil {
		return nil, err
	}
	return append(append(body, c.DonorSignature[:]...), c.OperatorSignature[:]...), nil
}

func (c Certificate) marshalBody() ([]byte, error) {
	if err := c.validateShape(); err != nil {
		return nil, err
	}
	encoded := make([]byte, 0, certificateHeader+len(c.Fences)*fenceSize+len(c.Authors)*authorSize+signaturesSize)
	encoded = appendTransition(append(encoded, certificateMagic...), c.Transition())
	encoded = appendCut(encoded, c.Cut)
	encoded = append(encoded, c.ReceiptCandidate.Rows[:]...)
	encoded = binary.BigEndian.AppendUint64(encoded, uint64(c.ReceiptCandidate.HighWaterMillis))
	encoded = binary.BigEndian.AppendUint16(encoded, uint16(len(c.Fences)))
	encoded = binary.BigEndian.AppendUint16(encoded, uint16(len(c.Authors)))
	for _, fence := range c.Fences {
		encoded = append(appendFencePoint(encoded, fence), fence.Signature[:]...)
	}
	for _, author := range c.Authors {
		encoded = binary.BigEndian.AppendUint64(appendBinding(encoded, author.Binding), author.FirstSeq)
	}
	return encoded, nil
}

func decodeCertificate(raw []byte) (Certificate, error) {
	if len(raw) < certificateHeader+authorSize+signaturesSize || len(raw) > MaxCertificateBytes ||
		string(raw[:len(certificateMagic)]) != certificateMagic {
		return Certificate{}, invalid("certificate format or size")
	}
	d := decoder{raw: raw[len(certificateMagic):]}
	var result Certificate
	result.setTransition(d.transition())
	result.Cut = d.cut()
	result.ReceiptCandidate = ReceiptHandoffCandidate{Rows: [32]byte(d.take(32)), HighWaterMillis: int64(d.u64())}
	fences, authors := int(d.u16()), int(d.u16())
	if fences > MaxAuthors || authors == 0 || authors > MaxAuthors ||
		len(raw) != certificateHeader+fences*fenceSize+authors*authorSize+signaturesSize {
		return Certificate{}, invalid("certificate record count or trailing bytes")
	}
	result.Fences = make([]Fence, fences)
	for i := range result.Fences {
		result.Fences[i] = d.fence()
	}
	result.Authors = make([]Author, authors)
	for i := range result.Authors {
		result.Authors[i] = Author{Binding: d.binding(), FirstSeq: d.u64()}
	}
	copy(result.DonorSignature[:], d.take(ed25519.SignatureSize))
	copy(result.OperatorSignature[:], d.take(ed25519.SignatureSize))
	if err := result.validateShape(); err != nil {
		return Certificate{}, err
	}
	return result, nil
}

func (c Certificate) validateShape() error {
	validCut := c.Cut.valid() || c.PreviousEpoch == 0 && c.Cut.emptyGenesisShape()
	transition := c.Transition()
	if !transition.valid() || !validCut || len(c.Fences) > MaxAuthors ||
		len(c.Authors) == 0 || len(c.Authors) > MaxAuthors || (c.PreviousEpoch == 0) != (len(c.Fences) == 0) {
		return invalid("certificate transition, donor cut or record count")
	}
	var previous [16]byte
	origins := make(map[hlc.NodeID]bool, max(len(c.Fences), len(c.Authors)))
	for _, fence := range c.Fences {
		binding := fence.Binding
		if !binding.valid() || bytes.Compare(previous[:], binding.Member[:]) >= 0 || origins[binding.Origin] ||
			!validPoint(binding.Origin, OriginPoint{LastSeq: fence.LastSeq, LastHLC: fence.LastHLC}) ||
			!transition.matchesReceiptFence(fence.ReceiptCut) {
			return invalid("predecessor fences are invalid, duplicated or unordered")
		}
		previous, origins[binding.Origin] = binding.Member, true
	}
	clear(origins)
	previous = [16]byte{}
	for _, author := range c.Authors {
		binding := author.Binding
		if !binding.valid() || bytes.Compare(previous[:], binding.Member[:]) >= 0 || origins[binding.Origin] || author.FirstSeq == 0 {
			return invalid("active authors are invalid, duplicated or unordered")
		}
		previous, origins[binding.Origin] = binding.Member, true
	}
	return c.checkReceiptHandoffShape()
}

func (b Binding) valid() bool {
	return b.Member != ([16]byte{}) && b.Incarnation != ([32]byte{}) && b.Origin != (hlc.NodeID{}) &&
		b.Key != ([ed25519.PublicKeySize]byte{})
}

func appendTransition(dst []byte, t Transition) []byte {
	dst = append(dst, t.Domain[:]...)
	dst = binary.BigEndian.AppendUint64(dst, t.PreviousEpoch)
	dst = binary.BigEndian.AppendUint64(dst, t.Epoch)
	dst = append(dst, t.PreviousCertificate[:]...)
	dst = append(dst, t.PredecessorRoster[:]...)
	dst = append(dst, t.ActiveRoster[:]...)
	dst = binary.BigEndian.AppendUint64(dst, uint64(t.Starts))
	dst = binary.BigEndian.AppendUint64(dst, uint64(t.Ends))
	dst = append(dst, t.Donor[:]...)
	dst = appendReceiptEpochPolicy(dst, t.ReceiptHandoff.Predecessor)
	return appendReceiptEpochPolicy(dst, t.ReceiptHandoff.Successor)
}

func appendReceiptEpochPolicy(dst []byte, p ReceiptEpochPolicy) []byte {
	dst = append(dst, p.Epoch[:]...)
	return append(dst, p.Fingerprint[:]...)
}

func appendBinding(dst []byte, binding Binding) []byte {
	dst = append(dst, binding.Member[:]...)
	dst = append(dst, binding.Incarnation[:]...)
	dst = append(dst, binding.Origin[:]...)
	return append(dst, binding.Key[:]...)
}

func appendFencePoint(dst []byte, f Fence) []byte {
	dst = binary.BigEndian.AppendUint64(appendBinding(dst, f.Binding), f.LastSeq)
	dst = appendHLC(dst, f.LastHLC)
	dst = binary.BigEndian.AppendUint64(dst, f.ReceiptCut.Generation)
	dst = binary.BigEndian.AppendUint64(dst, f.ReceiptCut.Revision)
	dst = append(dst, f.ReceiptCut.Rows[:]...)
	return binary.BigEndian.AppendUint64(dst, uint64(f.ReceiptCut.HighWaterMillis))
}

func appendHLC(dst []byte, stamp hlc.Timestamp) []byte {
	dst = binary.BigEndian.AppendUint64(dst, uint64(stamp.WallNs))
	dst = binary.BigEndian.AppendUint32(dst, stamp.Logical)
	return append(dst, stamp.NodeID[:]...)
}

func appendCut(dst []byte, cut Cut) []byte {
	dst = append(dst, byte(cut.Format))
	dst = binary.BigEndian.AppendUint64(dst, cut.Generation)
	dst = binary.BigEndian.AppendUint64(dst, cut.Revision)
	dst = binary.BigEndian.AppendUint64(dst, cut.LocalSeq)
	dst = appendHLC(dst, cut.HLC)
	dst = binary.BigEndian.AppendUint64(dst, cut.OriginCount)
	dst = binary.BigEndian.AppendUint64(dst, cut.RetirementCount)
	dst = append(dst, cut.OriginDigest[:]...)
	dst = append(dst, cut.RetirementDigest[:]...)
	return append(dst, cut.SnapshotDigest[:]...)
}

// The entry points admit the exact header and record widths before decoding.
type decoder struct{ raw []byte }

func (d *decoder) take(n int) []byte {
	data := d.raw[:n]
	d.raw = d.raw[n:]
	return data
}

func (d *decoder) u16() uint16 { return binary.BigEndian.Uint16(d.take(2)) }
func (d *decoder) u64() uint64 { return binary.BigEndian.Uint64(d.take(8)) }

func (d *decoder) transition() Transition {
	return Transition{
		Domain: [32]byte(d.take(32)), PreviousEpoch: d.u64(), Epoch: d.u64(),
		PreviousCertificate: [32]byte(d.take(32)), PredecessorRoster: [32]byte(d.take(32)),
		ActiveRoster: [32]byte(d.take(32)), Starts: int64(d.u64()), Ends: int64(d.u64()), Donor: [16]byte(d.take(16)),
		ReceiptHandoff: ReceiptEpochHandoff{Predecessor: d.receiptEpochPolicy(), Successor: d.receiptEpochPolicy()},
	}
}

func (d *decoder) receiptEpochPolicy() ReceiptEpochPolicy {
	return ReceiptEpochPolicy{Epoch: [16]byte(d.take(16)), Fingerprint: [32]byte(d.take(32))}
}

func (d *decoder) binding() Binding {
	return Binding{
		Member: [16]byte(d.take(16)), Incarnation: [32]byte(d.take(32)),
		Origin: hlc.NodeID(d.take(16)), Key: [ed25519.PublicKeySize]byte(d.take(ed25519.PublicKeySize)),
	}
}

func (d *decoder) hlc() hlc.Timestamp {
	return hlc.Timestamp{WallNs: int64(d.u64()), Logical: binary.BigEndian.Uint32(d.take(4)), NodeID: hlc.NodeID(d.take(16))}
}

func (d *decoder) fence() Fence {
	return Fence{
		Binding: d.binding(), LastSeq: d.u64(), LastHLC: d.hlc(),
		ReceiptCut: FrozenReceiptCut{Generation: d.u64(), Revision: d.u64(), Rows: [32]byte(d.take(32)), HighWaterMillis: int64(d.u64())},
		Signature:  [ed25519.SignatureSize]byte(d.take(ed25519.SignatureSize)),
	}
}

func (d *decoder) cut() Cut {
	return Cut{
		Format: pb.SnapshotFormat(d.take(1)[0]), Generation: d.u64(), Revision: d.u64(), LocalSeq: d.u64(),
		HLC: d.hlc(), OriginCount: d.u64(), RetirementCount: d.u64(),
		OriginDigest: [32]byte(d.take(32)), RetirementDigest: [32]byte(d.take(32)), SnapshotDigest: [32]byte(d.take(32)),
	}
}
