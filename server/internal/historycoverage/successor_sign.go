package historycoverage

import (
	"bytes"
	"crypto/ed25519"

	"github.com/anaregdesign/lantern/core/hlc"
)

// CheckSuccessorCandidate checks an unsigned transition against both signed
// rosters, the independent predecessor, and the exact observed donor points.
func CheckSuccessorCandidate(candidate Certificate, trust Trust, actual Cut, lookup func(hlc.NodeID) (OriginPoint, error)) error {
	if err := candidate.validateShape(); err != nil {
		return err
	}
	if trust.Genesis || candidate.PreviousEpoch == 0 || candidate.PreviousEpoch != trust.Prior.Epoch ||
		candidate.PreviousCertificate != trust.Prior.Certificate {
		return invalid("successor proposal differs from selected predecessor")
	}
	active, _, members, err := authorizeCertificate(candidate, trust.Domain, trust.OperatorKey, trust.ActiveRoster)
	if err != nil {
		return err
	}
	if err := verifyPredecessor(candidate, trust, active, members); err != nil {
		return err
	}
	return checkCertificateCut(candidate, actual, lookup)
}

// SignSuccessorProposal signs the proposed certificate after matching the
// independent plan and complete donor artifact and checking the donor key.
func SignSuccessorProposal(raw []byte, expected Certificate, trust Trust, actual Cut,
	lookup func(hlc.NodeID) (OriginPoint, error), operator ed25519.PrivateKey,
) ([]byte, error) {
	if len(operator) != ed25519.PrivateKeySize || !bytes.Equal(operator.Public().(ed25519.PublicKey), trust.OperatorKey) {
		return nil, invalid("successor operator key differs")
	}
	proposal, err := decodeCertificate(raw)
	if err != nil {
		return nil, err
	}
	body, err := expected.marshalBody()
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(body, raw[:len(raw)-signaturesSize]) || proposal.OperatorSignature != ([ed25519.SignatureSize]byte{}) {
		return nil, invalid("donor proposal differs from the reviewed successor and verified artifact")
	}
	if err := CheckSuccessorCandidate(proposal, trust, actual, lookup); err != nil {
		return nil, err
	}
	donor, _ := findAuthor(proposal.Authors, proposal.Donor)
	if !ed25519.Verify(proposal.Authors[donor].Binding.Key[:], signedMessage(donorSignatureDomain, body), proposal.DonorSignature[:]) {
		return nil, invalid("missing exact successor donor signature")
	}
	message, err := proposal.OperatorSigningMessage()
	if err != nil {
		return nil, err
	}
	copy(proposal.OperatorSignature[:], ed25519.Sign(operator, message))
	return proposal.MarshalBinary()
}
