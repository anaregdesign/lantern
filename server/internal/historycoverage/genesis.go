package historycoverage

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
)

// EmptyGenesisCut describes the canonical empty history that an independently
// registered donor and operator can approve for an entirely new cohort.
// Receiver-local Graph identity, Receipt endpoint, and Receipt clock remain
// in the independently checked local native cut. Receipt policy is common.
func EmptyGenesisCut(format pb.SnapshotFormat, donor hlc.NodeID, receiptPolicy [32]byte) (Cut, error) {
	switch format {
	case pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1:
		if receiptPolicy != ([32]byte{}) {
			return Cut{}, invalid("GraphOnly genesis has a Receipt policy")
		}
	case pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT:
		if receiptPolicy == ([32]byte{}) {
			return Cut{}, invalid("Receipt genesis is missing its immutable policy commitment")
		}
	default:
		return Cut{}, invalid("unsupported empty genesis profile")
	}
	if donor == (hlc.NodeID{}) {
		return Cut{}, invalid("empty genesis is missing its donor")
	}
	raw := binary.BigEndian.AppendUint32([]byte("lantern/d4/empty-genesis/v1\x00"), uint32(format))
	raw = append(raw, donor[:]...)
	raw = append(raw, receiptPolicy[:]...)
	empty := sha256.Sum256(nil)
	return Cut{
		Format: format, Generation: 1, Revision: 1, HLC: hlc.Timestamp{NodeID: donor},
		OriginDigest: empty, RetirementDigest: empty, SnapshotDigest: sha256.Sum256(raw),
	}, nil
}

func (cut Cut) emptyGenesisShape() bool {
	empty := sha256.Sum256(nil)
	return (cut.Format == pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1 || cut.Format == pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT) &&
		cut.Generation == 1 && cut.Revision == 1 && cut.LocalSeq == 0 && cut.OriginCount == 0 && cut.RetirementCount == 0 &&
		cut.HLC.NodeID != (hlc.NodeID{}) && cut.HLC.WallNs == 0 && cut.HLC.Logical == 0 &&
		cut.OriginDigest == empty && cut.RetirementDigest == empty && cut.SnapshotDigest != ([32]byte{})
}

// VerifyGenesis verifies the all-member authorization and both signatures for
// the explicit empty epoch. It joins the common genesis profile to the exact
// native policy observed by the caller while the local Graph is stopped.
func VerifyGenesis(raw []byte, domain peerauth.Domain, operator ed25519.PublicKey, roster []byte,
	format pb.SnapshotFormat, receiptPolicy [32]byte, lower, upper time.Time) (*Verified, error) {
	verified, err := checkGenesisArtifact(raw, domain, operator, roster, format, receiptPolicy)
	if err != nil {
		return nil, err
	}
	if !verified.ValidAt(lower, upper) {
		return nil, invalid("trusted time is outside the coverage interval")
	}
	verified.emptyGenesis = true
	return verified, nil
}

// CheckGenesisArtifact verifies the signed empty-history authority and native
// profile before the caller acquires a live time owner. Selection still
// requires VerifyGenesis with the actual qualified observation.
func CheckGenesisArtifact(raw []byte, domain peerauth.Domain, operator ed25519.PublicKey, roster []byte,
	format pb.SnapshotFormat, receiptPolicy [32]byte) (Certificate, error) {
	verified, err := checkGenesisArtifact(raw, domain, operator, roster, format, receiptPolicy)
	if err != nil {
		return Certificate{}, err
	}
	return verified.certificate, nil
}

func checkGenesisArtifact(raw []byte, domain peerauth.Domain, operator ed25519.PublicKey, roster []byte,
	format pb.SnapshotFormat, receiptPolicy [32]byte) (*Verified, error) {
	verified, active, err := verifyAuthorized(raw, domain, operator, roster)
	if err != nil {
		return nil, err
	}
	certificate := verified.certificate
	if certificate.PreviousEpoch != 0 || certificate.PreviousCertificate != ([32]byte{}) {
		return nil, invalid("selected predecessor differs")
	}
	if err := verifyPredecessor(certificate, Trust{Genesis: true}, active, verified.members); err != nil {
		return nil, err
	}
	cut, err := EmptyGenesisCut(format, verified.Cut().HLC.NodeID, receiptPolicy)
	if err != nil {
		return nil, err
	}
	if verified.Epoch() != 1 || verified.Cut() != cut {
		return nil, invalid("signed genesis differs from this empty native history")
	}
	return verified, nil
}

// IsEmptyGenesis reports an explicitly verified new history. Restored
// certificates and ordinary D4 continuations grant no bootstrap authority.
func (v *Verified) IsEmptyGenesis() bool { return v != nil && v.emptyGenesis }

// SignGenesisProposal verifies the donor's exact proposal against the
// offline operator's independently reviewed complete certificate body.
func SignGenesisProposal(raw []byte, expected Certificate, domain peerauth.Domain, roster []byte,
	operator ed25519.PrivateKey, receiptPolicy [32]byte) ([]byte, error) {
	if len(operator) != ed25519.PrivateKeySize {
		return nil, invalid("invalid genesis operator key")
	}
	proposal, err := decodeCertificate(raw)
	if err != nil {
		return nil, err
	}
	plan, err := expected.marshalBody()
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(plan, raw[:len(raw)-signaturesSize]) || proposal.OperatorSignature != ([ed25519.SignatureSize]byte{}) ||
		proposal.PreviousEpoch != 0 || proposal.Epoch != 1 || !proposal.Cut.emptyGenesisShape() ||
		proposal.Domain != domain.Digest() || proposal.ActiveRoster != RosterDigest(roster) {
		return nil, invalid("donor proposal differs from the independently reviewed genesis")
	}
	manifest, err := peerauth.VerifyManifest(roster, operator.Public().(ed25519.PublicKey), domain)
	if err != nil {
		return nil, err
	}
	bindings := make([]Binding, len(proposal.Authors))
	for i, author := range proposal.Authors {
		bindings[i] = author.Binding
	}
	if _, err := verifyCohort(bindings, manifest, operator.Public().(ed25519.PublicKey)); err != nil {
		return nil, err
	}
	donor, ok := findAuthor(proposal.Authors, proposal.Donor)
	if !ok || !ed25519.Verify(proposal.Authors[donor].Binding.Key[:],
		signedMessage(donorSignatureDomain, plan), proposal.DonorSignature[:]) {
		return nil, invalid("missing exact genesis donor signature")
	}
	message, err := proposal.OperatorSigningMessage()
	if err != nil {
		return nil, err
	}
	copy(proposal.OperatorSignature[:], ed25519.Sign(operator, message))
	signed, err := proposal.MarshalBinary()
	if err != nil {
		return nil, err
	}
	// Check the signed artifact's designated authorization instant. Actual
	// activation independently observes qualified current UTC on the node.
	starts := time.Unix(0, expected.Starts)
	if _, err := VerifyGenesis(signed, domain, operator.Public().(ed25519.PublicKey), roster, expected.Cut.Format, receiptPolicy, starts, starts); err != nil {
		return nil, err
	}
	return signed, nil
}
