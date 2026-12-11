package historycoverage

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/internal/protoschema"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	originalProofMagic      = "LHO1"
	originalSignatureDomain = "lantern/d4/author-original/v1\x00"
	originalProofBodySize   = len(originalProofMagic) + 2*32 + 8 + len(hlc.NodeID{}) + 8 + hlcSize + 1 + 8 + 32
	OriginalProofBytes      = originalProofBodySize + ed25519.SignatureSize
)

type OriginalKind uint8

const (
	OriginalMutation OriginalKind = 1
	OriginalDelete   OriginalKind = 2
)

// Original identifies one immutable WAL Original. Digest excludes this proof
// and the accepting replica's projection. Only an exact Delete has a
// deadline, in its existing Graph or Receipt wire field.
type Original struct {
	Origin   hlc.NodeID
	Sequence uint64
	HLC      hlc.Timestamp
	Kind     OriginalKind
	Deadline time.Time
	Digest   [32]byte
}

// OriginalForMutation extracts the signed statement from a validated
// Original. The durable WAL owner supplies the canonical Original digest.
func OriginalForMutation(m *pb.Mutation, digest [32]byte) (Original, error) {
	stamp, operation := m.GetHlc(), m.GetOp().GetOp()
	if len(m.GetOrigin()) != len(hlc.NodeID{}) || len(stamp.GetNodeId()) != len(hlc.NodeID{}) ||
		operation == nil || protoschema.IsNilPointer(operation) {
		return Original{}, invalid("Original identity, clock or operation")
	}
	o := Original{Origin: hlc.NodeID(m.GetOrigin()), Sequence: m.GetSeq(),
		HLC:  hlc.Timestamp{NodeID: hlc.NodeID(stamp.GetNodeId()), WallNs: stamp.GetWallNs(), Logical: stamp.GetLogical()},
		Kind: OriginalMutation, Digest: digest,
	}
	var deadline *timestamppb.Timestamp
	var nestedDeadline bool
	switch operation := operation.(type) {
	case *pb.MutationOp_DeleteVertex, *pb.MutationOp_DeleteVertices,
		*pb.MutationOp_DeleteEdge, *pb.MutationOp_DeleteEdges,
		*pb.MutationOp_DeleteEdgeContribution, *pb.MutationOp_DeleteEdgeContributions:
		o.Kind, deadline = OriginalDelete, m.GetTombstoneExpiration()
	case *pb.MutationOp_ReplicatedReceiptVertexDelete:
		o.Kind, nestedDeadline, deadline = OriginalDelete, true, operation.ReplicatedReceiptVertexDelete.GetTombstoneExpiration()
	case *pb.MutationOp_ReplicatedReceiptEdgeDelete:
		o.Kind, nestedDeadline, deadline = OriginalDelete, true, operation.ReplicatedReceiptEdgeDelete.GetTombstoneExpiration()
	case *pb.MutationOp_ReplicatedReceiptEdgeContributionDelete:
		o.Kind, nestedDeadline, deadline = OriginalDelete, true, operation.ReplicatedReceiptEdgeContributionDelete.GetTombstoneExpiration()
	case *pb.MutationOp_PutVertex, *pb.MutationOp_PutVertices,
		*pb.MutationOp_PutEdge, *pb.MutationOp_PutEdges,
		*pb.MutationOp_AddEdge, *pb.MutationOp_AddEdges,
		*pb.MutationOp_ReplicatedPutVertices, *pb.MutationOp_ReplicatedPutEdges,
		*pb.MutationOp_ReplicatedReceiptVertexPut, *pb.MutationOp_ReplicatedReceiptEdgeAdd,
		*pb.MutationOp_GraphMutation, *pb.MutationOp_EdgeCreateEffect:
	default:
		return Original{}, invalid("operation is outside live D4 Original coverage")
	}
	if m.GetTombstoneExpiration() != nil && (o.Kind == OriginalMutation || nestedDeadline) {
		return Original{}, invalid("unexpected top-level Original D4 deadline")
	}
	if o.Kind == OriginalDelete {
		if deadline == nil || deadline.CheckValid() != nil {
			return Original{}, invalid("Delete has no valid absolute D4 deadline")
		}
		o.Deadline = deadline.AsTime()
	}
	if !o.valid() {
		return Original{}, invalid("invalid Original")
	}
	return o, nil
}

func (o Original) valid() bool {
	if o.Origin == (hlc.NodeID{}) || o.Sequence == 0 || o.Digest == ([32]byte{}) ||
		!validPoint(o.Origin, OriginPoint{LastSeq: o.Sequence, LastHLC: o.HLC}) {
		return false
	}
	switch o.Kind {
	case OriginalMutation:
		return o.Deadline.IsZero()
	case OriginalDelete:
		_, ok := unixNanos(o.Deadline)
		return ok
	default:
		return false
	}
}

// OriginalProof is the fixed portable proof from the author workload.
// Parsing establishes framing only. Live receivers use VerifyOriginal.
type OriginalProof struct {
	Domain, Certificate [32]byte
	Epoch               uint64
	Original            Original
	Signature           [ed25519.SignatureSize]byte
}

func (p OriginalProof) valid() bool {
	return p.Domain != ([32]byte{}) && p.Certificate != ([32]byte{}) && p.Epoch != 0 && p.Original.valid()
}

func (p OriginalProof) appendBody(dst []byte) []byte {
	dst = append(dst, originalProofMagic...)
	dst = append(dst, p.Domain[:]...)
	dst = append(dst, p.Certificate[:]...)
	dst = binary.BigEndian.AppendUint64(dst, p.Epoch)
	o := p.Original
	dst = append(dst, o.Origin[:]...)
	dst = binary.BigEndian.AppendUint64(dst, o.Sequence)
	dst = appendHLC(dst, o.HLC)
	dst = append(dst, byte(o.Kind))
	var deadline uint64
	if o.Kind == OriginalDelete {
		deadline = uint64(o.Deadline.UnixNano())
	}
	dst = binary.BigEndian.AppendUint64(dst, deadline)
	return append(dst, o.Digest[:]...)
}

func (p OriginalProof) MarshalBinary() ([]byte, error) {
	if !p.valid() || p.Signature == ([ed25519.SignatureSize]byte{}) {
		return nil, invalid("unsigned or invalid Original proof")
	}
	body := p.appendBody(make([]byte, 0, OriginalProofBytes))
	return append(body, p.Signature[:]...), nil
}

func ParseOriginalProof(raw []byte) (OriginalProof, error) {
	if len(raw) != OriginalProofBytes || string(raw[:len(originalProofMagic)]) != originalProofMagic {
		return OriginalProof{}, invalid("Original proof format or size")
	}
	d := decoder{raw: raw[len(originalProofMagic):]}
	p := OriginalProof{Domain: [32]byte(d.take(32)), Certificate: [32]byte(d.take(32)), Epoch: d.u64()}
	o := Original{Origin: hlc.NodeID(d.take(len(hlc.NodeID{}))), Sequence: d.u64(), HLC: d.hlc(), Kind: OriginalKind(d.take(1)[0])}
	deadline := d.u64()
	if deadline != 0 {
		o.Deadline = time.Unix(0, int64(deadline)).UTC()
	}
	o.Digest = [32]byte(d.take(32))
	p.Original = o
	p.Signature = [ed25519.SignatureSize]byte(d.take(ed25519.SignatureSize))
	if !p.valid() || p.Signature == ([ed25519.SignatureSize]byte{}) {
		return OriginalProof{}, invalid("unsigned or invalid Original proof")
	}
	return p, nil
}

// SignOriginal signs the outgoing Original only under the live local cohort
// and trusted bounds. The caller still owns the durable sequence, custody
// and precommit checks, including the live local workload lease.
func (v *Verified) SignOriginal(signer crypto.Signer, original Original, cohort peerauth.Cohort, lower, upper time.Time) ([]byte, error) {
	if v == nil || signer == nil || cohort != v.cohort || !v.ValidAt(lower, upper) {
		return nil, invalid("Original signing lacks the active cohort or trusted interval")
	}
	author, err := v.originalAuthor(original)
	if err != nil {
		return nil, err
	}
	public, ok := signer.Public().(ed25519.PublicKey)
	if !ok || !bytes.Equal(public, author.Binding.Key[:]) {
		return nil, invalid("Original signer differs from its certified author")
	}
	proof := v.originalProof(original)
	body := proof.appendBody(make([]byte, 0, OriginalProofBytes))
	message := signedMessage(originalSignatureDomain, body)
	signature, err := signer.Sign(rand.Reader, message, crypto.Hash(0))
	if err != nil {
		return nil, err
	}
	if len(signature) != ed25519.SignatureSize || !ed25519.Verify(public, message, signature) {
		return nil, invalid("Original signer did not return a valid Ed25519 signature")
	}
	return append(body, signature...), nil
}

// VerifyOriginal authenticates the current workload hop and the originating
// workload independently. The lease supplies the trusted interval used for
// this same coverage observation. Sequence continuity is a caller obligation.
func (v *Verified) VerifyOriginal(ctx context.Context, admission *peerauth.Admission, original Original, raw []byte) error {
	if _, err := v.CheckAdmission(ctx, admission); err != nil {
		return err
	}
	return v.VerifyRetainedOriginal(original, raw)
}

// VerifyRetainedOriginal proves immutable content under the selected historical
// certificate. Live publication separately checks a current Admission.
func (v *Verified) VerifyRetainedOriginal(original Original, raw []byte) error {
	if v == nil {
		return invalid("retained Original has no selected certificate")
	}
	author, err := v.originalAuthor(original)
	if err != nil {
		return err
	}
	if _, err := ParseOriginalProof(raw); err != nil {
		return err
	}
	var body [originalProofBodySize]byte
	expected := v.originalProof(original).appendBody(body[:0])
	if !bytes.Equal(raw[:originalProofBodySize], expected) ||
		!ed25519.Verify(author.Binding.Key[:], signedMessage(originalSignatureDomain, expected), raw[originalProofBodySize:]) {
		return invalid("Original proof differs from its author, epoch or exact payload")
	}
	return nil
}

func (v *Verified) originalAuthor(original Original) (Author, error) {
	if !original.valid() {
		return Author{}, invalid("invalid Original")
	}
	author, ok := v.Origin(original.Origin)
	if !ok || original.Sequence < author.FirstSeq {
		return Author{}, invalid("Original does not follow its certified author fence")
	}
	if original.Kind == OriginalDelete && original.Deadline.UnixNano() < v.certificate.Ends {
		return Author{}, invalid("Delete deadline does not cover the selected interval")
	}
	return author, nil
}

func (v *Verified) originalProof(original Original) OriginalProof {
	return OriginalProof{Domain: v.certificate.Domain, Certificate: v.digest, Epoch: v.certificate.Epoch, Original: original}
}
