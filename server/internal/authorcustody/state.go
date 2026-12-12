// Package authorcustody owns the independent, bounded publication witness for
// one data-workload author. Its directory must be provisioned outside the data
// image and must never be rolled back with Graph storage.
package authorcustody

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"errors"
	"math"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
)

var (
	ErrInvalid   = errors.New("invalid data author custody")
	ErrConflict  = errors.New("data author custody differs from the selected cut")
	ErrClosed    = errors.New("data author custody is closed")
	ErrPending   = errors.New("data author custody has unfinished publication")
	ErrFrozen    = errors.New("data author is frozen")
	ErrUncertain = errors.New("data author custody publication is uncertain")
)

const stateVersion = 2

// Identity is selected from independent deployment/workload provisioning and
// an explicitly enrolled local Graph Origin. A renewal never replaces it.
type Identity struct {
	Domain [32]byte
	Member [16]byte
	Origin hlc.NodeID
	Key    [ed25519.PublicKeySize]byte
}

// Digest is the stable enrollment commitment stored in the native Graph.
// A Graph image never carries the independent checkpoint itself.
func (id Identity) Digest() [32]byte {
	if !id.valid() {
		return [32]byte{}
	}
	bytes := make([]byte, 0, len("LANTERN-DATA-AUTHOR-IDENTITY-V1")+len(id.Domain)+len(id.Member)+len(id.Origin)+len(id.Key))
	bytes = append(bytes, "LANTERN-DATA-AUTHOR-IDENTITY-V1"...)
	bytes = append(bytes, id.Domain[:]...)
	bytes = append(bytes, id.Member[:]...)
	bytes = append(bytes, id.Origin[:]...)
	bytes = append(bytes, id.Key[:]...)
	return sha256.Sum256(bytes)
}

func (id Identity) valid() bool {
	return id.Domain != ([32]byte{}) && id.Member != ([16]byte{}) &&
		id.Origin != (hlc.NodeID{}) && id.Key != ([ed25519.PublicKeySize]byte{})
}

func (id Identity) matches(binding historycoverage.Binding) bool {
	return binding.Member == id.Member && binding.Origin == id.Origin &&
		binding.Key == id.Key && binding.Incarnation != ([32]byte{})
}

// Epoch identifies the independently verified certificate and its own local
// author slot. The active roster is retained by digest for the next fence.
type Epoch struct {
	Number       uint64
	Certificate  [32]byte
	Roster       [32]byte
	Cohort       peerauth.Cohort
	Starts, Ends int64
	Binding      historycoverage.Binding
}

func (epoch Epoch) valid(id Identity) bool {
	return epoch.Number != 0 && epoch.Certificate != ([32]byte{}) &&
		epoch.Roster != ([32]byte{}) && epoch.Cohort.Revision != 0 && epoch.Cohort.Digest != ([32]byte{}) &&
		epoch.Starts > 0 && epoch.Ends > epoch.Starts && id.matches(epoch.Binding) &&
		epoch.Binding.Incarnation == historycoverage.Incarnation(epoch.Cohort.Digest, id.Member)
}

// ValidAt requires the entire qualified observation in the selected history interval.
func (epoch Epoch) ValidAt(lower, upper time.Time) bool {
	return epoch.Starts > 0 && epoch.Ends > epoch.Starts &&
		!lower.IsZero() && !upper.IsZero() && !lower.After(upper) &&
		!lower.Before(time.Unix(0, epoch.Starts)) && upper.Before(time.Unix(0, epoch.Ends))
}

// ReceiptCut commits to the selected Receipt Store, including retired and
// baseline rows. The zero value designates a GraphOnly cut.
type ReceiptCut struct {
	Epoch                 mutationreceipt.Epoch
	PolicyFingerprint     [32]byte
	Generation            [16]byte
	HighWaterMillis       int64
	Count, RetiredCount   uint64
	Digest, RetiredDigest [32]byte
	BaselineDigest        [32]byte
}

func (cut ReceiptCut) valid() bool {
	if cut.Epoch == (mutationreceipt.Epoch{}) {
		return cut == (ReceiptCut{})
	}
	return cut.PolicyFingerprint != ([32]byte{}) && cut.Generation != ([16]byte{}) && cut.HighWaterMillis >= 0 &&
		(cut.Count == 0 || cut.Digest != ([32]byte{})) &&
		(cut.RetiredCount == 0 || cut.RetiredDigest != ([32]byte{}))
}

func (cut ReceiptCut) continues(previous ReceiptCut) bool {
	return cut.Generation == previous.Generation && cut.continuesEpoch(previous)
}

func (cut ReceiptCut) continuesEpoch(previous ReceiptCut) bool {
	return cut.Profile() == previous.Profile() && cut.HighWaterMillis >= previous.HighWaterMillis
}

func (cut ReceiptCut) Profile() historycoverage.ReceiptEpochPolicy {
	return historycoverage.ReceiptEpochPolicy{Epoch: cut.Epoch, Fingerprint: cut.PolicyFingerprint}
}

func receiptSelectionMatches(handoff historycoverage.ReceiptEpochHandoff, witness historycoverage.ReceiptHandoffWitness, before, after ReceiptCut) bool {
	if handoff == (historycoverage.ReceiptEpochHandoff{}) {
		return witness == (historycoverage.ReceiptHandoffWitness{}) && after.continuesEpoch(before)
	}
	return before.Profile() == handoff.Predecessor && after.Profile() == handoff.Successor &&
		before.Epoch != after.Epoch && before.Generation != after.Generation &&
		witness.Policy == handoff.Successor && witness.Candidate.Rows != ([32]byte{}) &&
		witness.Candidate.HighWaterMillis == after.HighWaterMillis && after.HighWaterMillis >= before.HighWaterMillis &&
		after.Count == 0 && after.Digest == ([32]byte{})
}

// Cut is a value captured from one actual settled local publication. Graph is
// the bounded native selected Graph proof commitment. Rows is the full
// verified row digest used only by stopped/selection witnesses. LocalSeq and
// Relay are local retention evidence. Original binds the latest canonical
// local Original to its exact Origin sequence and HLC. Clock is the distinct
// local merged clock.
type Cut struct {
	Generation, Revision, LocalSeq uint64
	Graph, Relay, Original         [32]byte
	Rows                           [32]byte
	Origin                         historycoverage.OriginPoint
	Clock                          hlc.Timestamp
	Receipt                        ReceiptCut
}

func (cut Cut) valid(id Identity) bool {
	return cut.Generation != 0 && cut.Revision != 0 && cut.Graph != ([32]byte{}) &&
		(cut.LocalSeq == 0 || cut.Relay != ([32]byte{})) &&
		validOriginPoint(id, cut.Origin) && (cut.Origin.LastSeq == 0) == (cut.Original == ([32]byte{})) &&
		cut.Clock.NodeID == id.Origin &&
		cut.Clock.WallNs >= 0 && !cut.Clock.Less(cut.Origin.LastHLC) && cut.Receipt.valid()
}

func (cut Cut) publication() Cut {
	cut.Rows = [32]byte{}
	return cut
}

func (cut Cut) recoveryWitness(id Identity) bool {
	return cut.Rows != ([32]byte{}) && cut.valid(id)
}

// follows is a bounded comparison of independently captured publications.
// A native writer must preserve Original with its actual effect. Expiration,
// incoming remote work and Receipt clock writes can move the selected cut but
// cannot lower it or rewrite an acknowledged local Original in place.
func (cut Cut) follows(previous Cut, id Identity) bool {
	return cut.valid(id) && cut.Generation >= previous.Generation &&
		cut.Revision >= previous.Revision && cut.LocalSeq >= previous.LocalSeq &&
		(cut.LocalSeq > previous.LocalSeq || cut.Relay == previous.Relay) &&
		!cut.Clock.Less(previous.Clock) && cut.Receipt.continues(previous.Receipt)
}

func (cut Cut) covers(previous Cut, id Identity) bool {
	cut, previous = cut.publication(), previous.publication()
	if !cut.follows(previous, id) || cut.Origin != previous.Origin || cut.Original != previous.Original {
		return false
	}
	if cut.Generation == previous.Generation && cut.Revision == previous.Revision &&
		cut.LocalSeq == previous.LocalSeq && cut.Receipt.HighWaterMillis == previous.Receipt.HighWaterMillis {
		return cut == previous
	}
	return true
}

func validOriginPoint(id Identity, point historycoverage.OriginPoint) bool {
	if point.LastSeq == 0 {
		return point.LastHLC == (hlc.Timestamp{})
	}
	return point.LastHLC.NodeID == id.Origin && point.LastHLC.WallNs > 0
}

// Intent pins the local Original and its exact native publication target
// before the data-store attempt.
type Intent struct {
	Digest [32]byte
	Origin historycoverage.OriginPoint
	After  Cut
}

func (intent Intent) valid(id Identity, previous Cut) bool {
	if intent.Digest == ([32]byte{}) || !validOriginPoint(id, intent.Origin) {
		return false
	}
	after := intent.After
	if !after.follows(previous, id) || after.Rows != ([32]byte{}) ||
		after.Origin != intent.Origin || after.Original != intent.Digest ||
		after.Generation != previous.Generation || after.Receipt.Generation != previous.Receipt.Generation ||
		previous.Revision == math.MaxUint64 || after.Revision != previous.Revision+1 ||
		previous.LocalSeq == math.MaxUint64 || after.LocalSeq != previous.LocalSeq+1 {
		return false
	}
	return previous.Origin.LastSeq < math.MaxUint64 && intent.Origin.LastSeq == previous.Origin.LastSeq+1 &&
		previous.Origin.LastHLC.Less(intent.Origin.LastHLC)
}

type Phase string

const (
	Unenrolled Phase = "unenrolled"
	Active     Phase = "active"
	Frozen     Phase = "frozen"
	Selecting  Phase = "selecting"
	Recovering Phase = "recovering"
)

// Selection binds an independently verified donor to both exact local cuts.
// No output or author lease becomes active while this selection is unsettled.
type Selection struct {
	Epoch          Epoch
	Before, After  Cut
	Donor          historycoverage.Cut
	ReceiptHandoff historycoverage.ReceiptHandoffWitness
}

// State is a detached observation of the durable record. Holding its fields
// does not authorize a write. Fence, when present, is the exact portable
// SignedFence encoding and remains immutable across reopens and retries.
type State struct {
	Version      uint16
	Revision     uint64
	Identity     Identity
	Phase        Phase
	Epoch        Epoch
	Acknowledged Cut
	Pending      *Intent
	Transition   historycoverage.Transition
	Fence        []byte
	Selection    *Selection
	Recovery     *Recovery `json:",omitempty"`
}

func (s State) clone() State {
	if s.Pending != nil {
		intent := *s.Pending
		s.Pending = &intent
	}
	s.Fence = bytes.Clone(s.Fence)
	if s.Selection != nil {
		selection := *s.Selection
		s.Selection = &selection
	}
	if s.Recovery != nil {
		recovery := *s.Recovery
		s.Recovery = &recovery
	}
	return s
}

func (s State) valid() bool {
	if s.Version != stateVersion || s.Revision == 0 || !s.Identity.valid() ||
		(s.Recovery != nil) != (s.Phase == Recovering) {
		return false
	}
	empty := s.Epoch == (Epoch{}) && s.Acknowledged == (Cut{})
	unfenced := s.Transition == (historycoverage.Transition{}) && len(s.Fence) == 0
	settled := s.Epoch.valid(s.Identity) && s.Acknowledged.valid(s.Identity)
	switch s.Phase {
	case Unenrolled:
		return empty && s.Pending == nil && unfenced && s.Selection == nil
	case Active:
		return settled && (s.Pending == nil || s.Pending.valid(s.Identity, s.Acknowledged)) &&
			unfenced && s.Selection == nil
	case Recovering:
		return settled && s.Pending == nil && unfenced && s.Selection == nil &&
			s.Recovery.Before == s.Acknowledged && s.Recovery.valid(s.Identity)
	case Frozen:
		if !settled || s.Acknowledged.Rows == ([32]byte{}) || s.Pending != nil || s.Selection != nil || !transitionFencesEpoch(s.Transition, s.Identity, s.Epoch) {
			return false
		}
		if _, ok := frozenReceiptProof(s.Transition, s.Acknowledged); !ok {
			return false
		}
		if len(s.Fence) == 0 {
			return true // Durable write prohibition precedes signing.
		}
		_, err := s.frozenProof()
		return err == nil
	case Selecting:
		if s.Pending != nil || s.Selection == nil || !s.Selection.Epoch.valid(s.Identity) ||
			s.Selection.Epoch.Number <= s.Epoch.Number || !s.Selection.Before.recoveryWitness(s.Identity) ||
			!s.Selection.After.recoveryWitness(s.Identity) || s.Selection.Donor == (historycoverage.Cut{}) {
			return false
		}
		before, after := s.Selection.Before, s.Selection.After
		if (after.Generation <= before.Generation && !s.IsSelectingGenesis()) ||
			before.Origin != after.Origin || before.Original != after.Original || after.Clock.Less(before.Clock) ||
			!receiptSelectionMatches(s.Transition.ReceiptHandoff, s.Selection.ReceiptHandoff, before.Receipt, after.Receipt) {
			return false
		}
		if empty {
			return unfenced && before.Origin.LastSeq == 0 && before.LocalSeq == 0
		}
		if !settled || before != s.Acknowledged {
			return false
		}
		fence, err := s.frozenProof()
		return err == nil && fence.Transition.Epoch == s.Selection.Epoch.Number &&
			fence.Transition.ActiveRoster == s.Selection.Epoch.Roster
	default:
		return false
	}
}

func (s State) frozenProof() (historycoverage.SignedFence, error) {
	signed, err := historycoverage.ParseSignedFence(s.Fence)
	if err != nil {
		return historycoverage.SignedFence{}, err
	}
	if signed.Transition != s.Transition || !transitionFencesEpoch(signed.Transition, s.Identity, s.Epoch) ||
		signed.Fence.Binding != s.Epoch.Binding || signed.Fence.LastSeq != s.Acknowledged.Origin.LastSeq ||
		signed.Fence.LastHLC != s.Acknowledged.Origin.LastHLC {
		return historycoverage.SignedFence{}, ErrConflict
	}
	receipt, ok := frozenReceiptProof(s.Transition, s.Acknowledged)
	if !ok || signed.Fence.ReceiptCut != receipt {
		return historycoverage.SignedFence{}, ErrConflict
	}
	return signed, nil
}

func frozenReceiptProof(transition historycoverage.Transition, cut Cut) (historycoverage.FrozenReceiptCut, bool) {
	handoff := transition.ReceiptHandoff
	if handoff == (historycoverage.ReceiptEpochHandoff{}) {
		return historycoverage.FrozenReceiptCut{}, true
	}
	if cut.Receipt.Profile() != handoff.Predecessor || handoff.Predecessor.Epoch == ([16]byte{}) ||
		handoff.Successor.Epoch == ([16]byte{}) || handoff.Successor.Epoch == handoff.Predecessor.Epoch ||
		handoff.Successor.Fingerprint == ([32]byte{}) || cut.Receipt.HighWaterMillis <= 0 {
		return historycoverage.FrozenReceiptCut{}, false
	}
	return historycoverage.FrozenReceiptCut{Generation: cut.Generation, Revision: cut.Revision,
		Rows: cut.Rows, HighWaterMillis: cut.Receipt.HighWaterMillis}, true
}

func transitionFencesEpoch(t historycoverage.Transition, id Identity, epoch Epoch) bool {
	return t.Domain == id.Domain && t.PreviousEpoch == epoch.Number &&
		t.PreviousCertificate == epoch.Certificate && t.PredecessorRoster == epoch.Roster &&
		t.Epoch > epoch.Number && t.ActiveRoster != ([32]byte{}) && t.Donor != ([16]byte{}) &&
		t.Starts >= epoch.Starts && t.Ends > t.Starts
}
