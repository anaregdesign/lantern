package historycoverage

import (
	"math"
	"time"

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

// ReceiptEpochPolicy binds both the deployment epoch and immutable policy.
// The policy fingerprint does not include the epoch.
type ReceiptEpochPolicy struct {
	Epoch       [16]byte
	Fingerprint [32]byte
}

func (p ReceiptEpochPolicy) valid() bool {
	return p.Epoch != ([16]byte{}) && p.Fingerprint != ([32]byte{})
}

// ReceiptEpochHandoff is the pair of Receipt profiles signed by every
// predecessor, the donor and the operator. Zero denotes ordinary D4 coverage.
type ReceiptEpochHandoff struct {
	Predecessor ReceiptEpochPolicy
	Successor   ReceiptEpochPolicy
}

// IsRotation reports whether the transition declares a stopped Receipt handoff.
func (h ReceiptEpochHandoff) IsRotation() bool { return h != (ReceiptEpochHandoff{}) }

func (h ReceiptEpochHandoff) valid() bool {
	return h.Predecessor.valid() && h.Successor.valid() && h.Predecessor.Epoch != h.Successor.Epoch
}

// FrozenReceiptCut is the exact local native predecessor attested in one
// author's signed fence. Its profile is the transition's predecessor pair.
type FrozenReceiptCut struct {
	Generation      uint64
	Revision        uint64
	Rows            [32]byte
	HighWaterMillis int64
}

func (c FrozenReceiptCut) valid() bool {
	return c.Generation != 0 && c.Revision != 0 && c.Rows != ([32]byte{}) &&
		c.HighWaterMillis > 0 && c.HighWaterMillis <= math.MaxInt64/int64(time.Millisecond)
}

// ReceiptHandoffCandidate extends the signed donor Cut with the ordered
// canonical candidate frames and common Receipt high-water. The donor's
// source coordinates are in Cut, while Rows binds the separately staged
// Receipt Snapshot frames without their outer artifact header.
type ReceiptHandoffCandidate struct {
	Rows            [32]byte
	HighWaterMillis int64
}

// ReceiptHandoffWitness is derived independently from the canonical artifact
// and its staged donor evidence. Passing it explicitly keeps ordinary D4
// selection from accepting a stopped Receipt epoch transition.
type ReceiptHandoffWitness struct {
	Policy    ReceiptEpochPolicy
	Candidate ReceiptHandoffCandidate
}

func (c Certificate) checkReceiptHandoffShape() error {
	if !c.ReceiptHandoff.IsRotation() {
		if c.ReceiptCandidate != (ReceiptHandoffCandidate{}) {
			return invalid("Receipt candidate without stopped handoff")
		}
		return nil
	}
	if c.Cut.Format != pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT || c.ReceiptCandidate.Rows == ([32]byte{}) ||
		c.ReceiptCandidate.HighWaterMillis <= 0 || c.ReceiptCandidate.HighWaterMillis > c.Cut.HLC.WallNs/int64(time.Millisecond) {
		return invalid("stopped Receipt handoff has an invalid donor candidate")
	}
	frozenDonor := false
	for _, fence := range c.Fences {
		cut := fence.ReceiptCut
		if cut.HighWaterMillis > c.ReceiptCandidate.HighWaterMillis {
			return invalid("stopped Receipt candidate clock is behind a predecessor fence")
		}
		if fence.Binding.Member == c.Donor {
			if c.Cut.Generation != cut.Generation || c.Cut.Revision != cut.Revision {
				return invalid("stopped Receipt candidate does not use the donor's exact frozen Graph cut")
			}
			frozenDonor = true
		}
	}
	if !frozenDonor {
		return invalid("stopped Receipt candidate lacks the donor's own predecessor fence")
	}
	return nil
}
