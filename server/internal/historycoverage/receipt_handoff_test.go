package historycoverage

import (
	"crypto/ed25519"
	"errors"
	"slices"
	"testing"

	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

func makeReceiptHandoffFixture(t *testing.T, continuing bool) coverageFixture {
	t.Helper()
	fixture := makeCoverageFixture(t)
	certificate := &fixture.certificate
	if continuing {
		fixture.trust.ActiveRoster = fixture.trust.PredecessorRoster
		certificate.ActiveRoster = certificate.PredecessorRoster
		certificate.Authors = slices.Clone(fixture.trust.Prior.Authors)
		for i := range certificate.Authors {
			certificate.Authors[i].FirstSeq = certificate.Fences[i].LastSeq + 1
		}
	}
	certificate.ReceiptHandoff = ReceiptEpochHandoff{
		Predecessor: ReceiptEpochPolicy{Epoch: [16]byte{1}, Fingerprint: [32]byte{0x51}},
		Successor:   ReceiptEpochPolicy{Epoch: [16]byte{2}, Fingerprint: [32]byte{0x51}},
	}
	clock := fixture.now.UnixMilli()
	certificate.ReceiptCandidate = ReceiptHandoffCandidate{Rows: [32]byte{0x55}, HighWaterMillis: clock}
	for i := range certificate.Fences {
		fence := &certificate.Fences[i]
		fence.ReceiptCut = FrozenReceiptCut{
			Generation: certificate.Cut.Generation, Revision: certificate.Cut.Revision,
			Rows: [32]byte{byte(i + 1)}, HighWaterMillis: clock - int64(len(certificate.Fences)-1-i),
		}
		copy(fence.Signature[:], ed25519.Sign(fixture.keys[fence.Binding.Member], certificate.FenceSigningMessage(*fence)))
	}
	return fixture
}

func TestReceiptHandoffRequiresExplicitWitnessAndIssuance(t *testing.T) {
	fixture := makeReceiptHandoffFixture(t, true)
	certificate := fixture.certificate
	lookup := func(id hlc.NodeID) (OriginPoint, error) { return fixture.points[id], nil }
	witness := ReceiptHandoffWitness{Policy: certificate.ReceiptHandoff.Successor, Candidate: certificate.ReceiptCandidate}
	raw := fixture.donorProposal(t, certificate)
	if _, err := SignSuccessorProposal(raw, certificate, fixture.trust, certificate.Cut, lookup, fixture.operator); !errors.Is(err, ErrInvalid) {
		t.Fatalf("ordinary signer admitted a stopped Receipt handoff: %v", err)
	}
	claims := 0
	claim := func() error { claims++; return nil }
	for _, observed := range []ReceiptHandoffWitness{
		{}, {Policy: certificate.ReceiptHandoff.Predecessor, Candidate: witness.Candidate},
		{Policy: witness.Policy, Candidate: ReceiptHandoffCandidate{Rows: [32]byte{0x56}, HighWaterMillis: witness.Candidate.HighWaterMillis}},
	} {
		if _, err := SignReceiptHandoffProposal(raw, certificate, fixture.trust, certificate.Cut, observed, lookup, fixture.operator, claim); !errors.Is(err, ErrInvalid) {
			t.Fatalf("accepted missing or changed Receipt handoff witness: %v", err)
		}
	}
	corrupt := slices.Clone(raw)
	corrupt[len(corrupt)-signaturesSize] ^= 1
	if _, err := SignReceiptHandoffProposal(corrupt, certificate, fixture.trust, certificate.Cut, witness, lookup, fixture.operator, claim); !errors.Is(err, ErrInvalid) || claims != 0 {
		t.Fatalf("bad donor signature invoked issuance or passed: %d, %v", claims, err)
	}
	if _, err := SignReceiptHandoffProposal(raw, certificate, fixture.trust, certificate.Cut, witness, lookup, fixture.operator, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("missing issuance claim signed the handoff: %v", err)
	}
	unavailable := errors.New("operator custody unavailable")
	if signed, err := SignReceiptHandoffProposal(raw, certificate, fixture.trust, certificate.Cut, witness, lookup, fixture.operator,
		func() error { return unavailable }); !errors.Is(err, unavailable) || len(signed) != 0 {
		t.Fatalf("failed issuance returned an artifact or lost its error: %d, %v", len(signed), err)
	}
	signed, err := SignReceiptHandoffProposal(raw, certificate, fixture.trust, certificate.Cut, witness, lookup, fixture.operator, claim)
	if err != nil || claims != 1 {
		t.Fatalf("exact handoff signing: %d claims, %v", claims, err)
	}
	verified, err := Verify(signed, fixture.trust, fixture.now, fixture.now)
	if err != nil {
		t.Fatal(err)
	}
	if verified.Transition() != certificate.Transition() || verified.ReceiptCandidate() != witness.Candidate {
		t.Fatal("certificate did not preserve the authenticated Receipt handoff")
	}
	fence, found := verified.PredecessorFence(certificate.Donor)
	if !found || fence != certificate.Fences[0] {
		t.Fatal("certificate did not preserve the donor's exact frozen Receipt cut")
	}
	if err := verified.CheckCut(certificate.Cut, lookup); !errors.Is(err, ErrInvalid) {
		t.Fatalf("ordinary selector admitted a stopped Receipt handoff: %v", err)
	}
	if err := verified.CheckReceiptHandoff(certificate.Cut, witness, lookup); err != nil {
		t.Fatal(err)
	}
	witness.Candidate.HighWaterMillis--
	if err := verified.CheckReceiptHandoff(certificate.Cut, witness, lookup); !errors.Is(err, ErrInvalid) {
		t.Fatalf("selector accepted a different Receipt high-water: %v", err)
	}
}

func TestReceiptHandoffRejectsUnfencedReceiverAndInvalidFrozenCuts(t *testing.T) {
	fixture := makeReceiptHandoffFixture(t, false)
	certificate := fixture.certificate
	lookup := func(id hlc.NodeID) (OriginPoint, error) { return fixture.points[id], nil }
	witness := ReceiptHandoffWitness{Policy: certificate.ReceiptHandoff.Successor, Candidate: certificate.ReceiptCandidate}
	if err := CheckReceiptHandoffCandidate(certificate, fixture.trust, certificate.Cut, witness, lookup); !errors.Is(err, ErrInvalid) {
		t.Fatalf("admitted an active receiver with no predecessor fence: %v", err)
	}
	fixture = makeReceiptHandoffFixture(t, true)
	for name, change := range map[string]func(*Certificate){
		"clock below a predecessor": func(c *Certificate) { c.ReceiptCandidate.HighWaterMillis-- },
		"clock outside cutoff HLC":  func(c *Certificate) { c.ReceiptCandidate.HighWaterMillis++ },
		"staged graph revision":     func(c *Certificate) { c.Cut.Revision++ },
		"non-Receipt donor":         func(c *Certificate) { c.Cut.Format = pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1 },
		"missing frozen cut":        func(c *Certificate) { c.Fences[0].ReceiptCut = FrozenReceiptCut{} },
		"reused epoch": func(c *Certificate) {
			c.ReceiptHandoff.Successor.Epoch = c.ReceiptHandoff.Predecessor.Epoch
		},
	} {
		t.Run(name, func(t *testing.T) {
			candidate := fixture.certificate
			candidate.Fences = slices.Clone(candidate.Fences)
			change(&candidate)
			if _, err := candidate.DonorSigningMessage(); !errors.Is(err, ErrInvalid) {
				t.Fatalf("prepared invalid signed handoff: %v", err)
			}
		})
	}
}
