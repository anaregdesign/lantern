package historycoverage

import (
	"errors"
	"slices"
	"testing"

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

func TestReceiptGenesisBindsEpochBeforeIssuance(t *testing.T) {
	fixture := makeCoverageFixture(t)
	domain := fixture.trust.Domain
	operator := fixture.trust.OperatorKey
	roster := fixture.trust.PredecessorRoster
	prior := fixture.trust.Prior
	policy := ReceiptEpochPolicy{Epoch: [16]byte{0x11}, Fingerprint: [32]byte{0x12}}
	format := pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT
	donor := prior.Authors[0].Binding
	cut, err := EmptyGenesisCut(format, donor.Origin, policy)
	if err != nil {
		t.Fatal(err)
	}
	expected := Certificate{
		Domain: prior.Domain, Epoch: 1, ActiveRoster: prior.Roster, Starts: prior.Starts,
		Ends: fixture.certificate.Ends, Donor: donor.Member, Cut: cut, Authors: prior.Authors,
	}
	proposal := fixture.donorProposal(t, expected)
	claims := 0
	claim := func() error { claims++; return nil }
	wrong := policy
	wrong.Epoch[0]++
	if _, err := SignGenesisProposal(proposal, expected, domain, roster, fixture.operator, wrong, claim); !errors.Is(err, ErrInvalid) {
		t.Fatalf("signed Receipt genesis under a different epoch with the same policy: %v", err)
	}
	corrupt := slices.Clone(proposal)
	corrupt[len(corrupt)-signaturesSize] ^= 1
	if _, err := SignGenesisProposal(corrupt, expected, domain, roster, fixture.operator, policy, claim); !errors.Is(err, ErrInvalid) || claims != 0 {
		t.Fatalf("invalid Receipt genesis invoked issuance or passed: %d, %v", claims, err)
	}
	if _, err := SignGenesisProposal(proposal, expected, domain, roster, fixture.operator, policy, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("signed Receipt genesis before issuance: %v", err)
	}
	signed, err := SignGenesisProposal(proposal, expected, domain, roster, fixture.operator, policy, claim)
	if err != nil || claims != 1 {
		t.Fatalf("exact Receipt genesis signing: %d claims, %v", claims, err)
	}
	if _, err := VerifyGenesis(signed, domain, operator, roster, format, policy, fixture.now, fixture.now); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyGenesis(signed, domain, operator, roster, format, wrong, fixture.now, fixture.now); !errors.Is(err, ErrInvalid) {
		t.Fatalf("accepted Receipt genesis under a different epoch with the same policy: %v", err)
	}
}
