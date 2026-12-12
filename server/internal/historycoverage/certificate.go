// Package historycoverage verifies portable, bounded D4 reconciliation
// evidence. The caller supplies the independently trusted selected history
// anchor, signed workload rosters and exact durable donor cut.
package historycoverage

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/internal/snapshotretirement"
)

const MaxAuthors = peerauth.MaxMembers

var ErrInvalid = errors.New("invalid D4 history coverage evidence")

// Binding identifies one author within the signed data workload cohort.
// Key is the raw Ed25519 public key whose PKIX SPKI digest is pinned there.
type Binding struct {
	Member      [16]byte
	Incarnation [32]byte
	Origin      hlc.NodeID
	Key         [ed25519.PublicKeySize]byte
}

// Fence records the final durable Original in the predecessor epoch. A
// never-used author has sequence zero and the zero HLC.
type Fence struct {
	Binding    Binding
	LastSeq    uint64
	LastHLC    hlc.Timestamp
	ReceiptCut FrozenReceiptCut
	Signature  [ed25519.SignatureSize]byte
}

// Author starts the new epoch immediately after the frozen Origin position.
type Author struct {
	Binding  Binding
	FirstSeq uint64
}

// Cut commits to the selected donor generation and the exact canonical wire
// Snapshot, including its counted Origin and retired D4 sections.
type Cut struct {
	Format                         pb.SnapshotFormat
	Generation, Revision, LocalSeq uint64
	HLC                            hlc.Timestamp
	OriginCount, RetirementCount   uint64
	OriginDigest, RetirementDigest [32]byte
	SnapshotDigest                 [32]byte
}

// Certificate joins every predecessor author fence, the current authors,
// an independently signed donor cut and operator authority. Starts and Ends
// are UTC Unix nanoseconds and define the half-open coverage interval.
type Certificate struct {
	Domain                            [32]byte
	PreviousEpoch, Epoch              uint64
	PreviousCertificate               [32]byte
	PredecessorRoster, ActiveRoster   [32]byte
	Starts, Ends                      int64
	Donor                             [16]byte
	ReceiptHandoff                    ReceiptEpochHandoff
	Cut                               Cut
	ReceiptCandidate                  ReceiptHandoffCandidate
	Fences                            []Fence
	Authors                           []Author
	DonorSignature, OperatorSignature [ed25519.SignatureSize]byte
}

// Anchor is the compact active authority selected with the prior Graph cut.
// The reader obtains it from verified local storage or configured authority.
// Keeping this bounded image avoids walking a history of certificates.
type Anchor struct {
	Domain, Certificate, Roster [32]byte
	Cohort                      peerauth.Cohort
	Epoch                       uint64
	Starts                      int64
	Authors                     []Author
}

// Trust comes from the verifier's local authority, outside the certificate
// being verified. Genesis is authorized only for an independently certified
// new history. A continuity transition requires the entire previous anchor.
type Trust struct {
	Domain                          peerauth.Domain
	OperatorKey                     ed25519.PublicKey
	Prior                           Anchor
	Genesis                         bool
	PredecessorRoster, ActiveRoster []byte
}

// Verified owns an immutable, authenticated certificate. CheckCut still
// needs to join its advertised image with the actual selected donor rows.
type Verified struct {
	certificate  Certificate
	digest       [32]byte
	raw          []byte
	cohort       peerauth.Cohort
	donor        peerauth.Member
	members      map[[16]byte]peerauth.Member
	emptyGenesis bool
}

func invalid(reason string) error { return fmt.Errorf("%w: %s", ErrInvalid, reason) }

// RosterDigest binds the exact operator-signed lease used to authorize the
// certificate. The stable cohort separately binds author incarnations.
func RosterDigest(raw []byte) [32]byte { return sha256.Sum256(raw) }

func Incarnation(cohort [32]byte, member [16]byte) [32]byte {
	h := sha256.New()
	_, _ = h.Write([]byte("lantern/d4/workload-incarnation/v1\x00"))
	_, _ = h.Write(cohort[:])
	_, _ = h.Write(member[:])
	var result [32]byte
	h.Sum(result[:0])
	return result
}

// BindAuthor derives the portable binding from a verified signed roster
// member. The caller supplies the registered Graph Origin from node storage.
func BindAuthor(cohort peerauth.Cohort, member peerauth.Member, origin hlc.NodeID, public ed25519.PublicKey) (Binding, error) {
	if cohort.Revision == 0 || cohort.Digest == ([32]byte{}) || len(public) != ed25519.PublicKeySize {
		return Binding{}, invalid("missing workload roster or Ed25519 key")
	}
	binding := Binding{Member: member.ID, Incarnation: Incarnation(cohort.Digest, member.ID), Origin: origin, Key: [ed25519.PublicKeySize]byte(public)}
	spki, err := x509.MarshalPKIXPublicKey(public)
	if err != nil || sha256.Sum256(spki) != member.SPKI || !binding.valid() {
		return Binding{}, invalid("workload Ed25519 key or Graph Origin differs from its signed roster slot")
	}
	return binding, nil
}

// Verify checks a successor against its independently selected predecessor
// and both signed rosters, then requires the whole trusted interval to be live.
func Verify(raw []byte, trust Trust, lower, upper time.Time) (*Verified, error) {
	verified, err := verify(raw, trust, lower, upper)
	if err != nil {
		return nil, err
	}
	if verified.Cut().emptyGenesisShape() {
		return nil, invalid("empty genesis requires an exact native policy check")
	}
	return verified, nil
}

func verify(raw []byte, trust Trust, lower, upper time.Time) (*Verified, error) {
	verified, active, err := verifyAuthorized(raw, trust.Domain, trust.OperatorKey, trust.ActiveRoster)
	if err != nil {
		return nil, err
	}
	certificate := verified.certificate
	if certificate.PreviousEpoch != trust.Prior.Epoch || certificate.PreviousCertificate != trust.Prior.Certificate {
		return nil, invalid("selected predecessor differs")
	}
	if !verified.ValidAt(lower, upper) {
		return nil, invalid("trusted time is outside the coverage interval")
	}
	if err := verifyPredecessor(certificate, trust, active, verified.members); err != nil {
		return nil, err
	}
	return verified, nil
}

// Selection is copied from the independently selected author custody record.
// A candidate certificate or Snapshot header cannot supply this input.
type Selection struct {
	Epoch                     uint64
	Certificate, ActiveRoster [32]byte
}

// RestoreSelected resolves the exact previously selected authority even when
// its live interval has expired. It verifies the active authorization and
// independent selected digests again. A successor must still use Verify.
func RestoreSelected(raw []byte, domain peerauth.Domain, operator ed25519.PublicKey, activeRoster []byte, selected Selection) (*Verified, error) {
	if selected.Epoch == 0 || selected.Certificate == ([32]byte{}) || selected.ActiveRoster == ([32]byte{}) ||
		len(raw) == 0 || len(raw) > MaxCertificateBytes || len(activeRoster) == 0 || len(activeRoster) > peerauth.MaxManifestBytes ||
		sha256.Sum256(raw) != selected.Certificate || RosterDigest(activeRoster) != selected.ActiveRoster {
		return nil, invalid("selected certificate or authorization roster differs")
	}
	verified, _, err := verifyAuthorized(raw, domain, operator, activeRoster)
	if err != nil {
		return nil, err
	}
	if verified.Epoch() != selected.Epoch {
		return nil, invalid("selected history epoch differs")
	}
	return verified, nil
}

func verifyAuthorized(raw []byte, domain peerauth.Domain, operator ed25519.PublicKey, roster []byte) (*Verified, peerauth.Manifest, error) {
	certificate, err := decodeCertificate(raw)
	if err != nil {
		return nil, peerauth.Manifest{}, err
	}
	active, donor, activeMembers, err := authorizeCertificate(certificate, domain, operator, roster)
	if err != nil {
		return nil, peerauth.Manifest{}, err
	}
	bodyEnd := len(raw) - signaturesSize
	donorIndex, _ := findAuthor(certificate.Authors, certificate.Donor)
	donorKey := certificate.Authors[donorIndex].Binding.Key
	if !ed25519.Verify(operator, signedMessage(operatorSignatureDomain, raw[:bodyEnd+ed25519.SignatureSize]), certificate.OperatorSignature[:]) ||
		!ed25519.Verify(donorKey[:], signedMessage(donorSignatureDomain, raw[:bodyEnd]), certificate.DonorSignature[:]) {
		return nil, peerauth.Manifest{}, invalid("donor or operator signature")
	}
	return &Verified{certificate: certificate, digest: sha256.Sum256(raw), raw: bytes.Clone(raw),
		cohort: active.Cohort(), donor: donor, members: activeMembers}, active, nil
}

func authorizeCertificate(certificate Certificate, domain peerauth.Domain, operator ed25519.PublicKey, roster []byte) (peerauth.Manifest, peerauth.Member, map[[16]byte]peerauth.Member, error) {
	if certificate.Domain != domain.Digest() || len(operator) != ed25519.PublicKeySize ||
		len(roster) == 0 || len(roster) > peerauth.MaxManifestBytes || certificate.ActiveRoster != RosterDigest(roster) {
		return peerauth.Manifest{}, peerauth.Member{}, nil, invalid("domain or active roster differs")
	}
	active, err := peerauth.VerifyManifest(roster, operator, domain)
	if err != nil {
		return peerauth.Manifest{}, peerauth.Member{}, nil, invalid("active roster signature or identity")
	}
	issued, issuedOK := unixNanos(active.IssuedAt)
	expires, expiresOK := unixNanos(active.ExpiresAt.Add(-peerauth.ClockMargin))
	if !issuedOK || !expiresOK || certificate.Starts < issued || certificate.Starts >= expires {
		return peerauth.Manifest{}, peerauth.Member{}, nil, invalid("coverage authorization instant is outside the signed roster lease")
	}
	bindings := make([]Binding, len(certificate.Authors))
	for i, author := range certificate.Authors {
		bindings[i] = author.Binding
	}
	activeMembers, err := verifyCohort(bindings, active, operator)
	if err != nil {
		return peerauth.Manifest{}, peerauth.Member{}, nil, err
	}
	donor, found := activeMembers[certificate.Donor]
	donorIndex, authorFound := findAuthor(certificate.Authors, certificate.Donor)
	if !found || !authorFound || certificate.Cut.HLC.NodeID != certificate.Authors[donorIndex].Binding.Origin {
		return peerauth.Manifest{}, peerauth.Member{}, nil, invalid("donor is not the certified active Graph author")
	}
	return active, donor, activeMembers, nil
}

func verifyPredecessor(c Certificate, trust Trust, active peerauth.Manifest, activeMembers map[[16]byte]peerauth.Member) error {
	prior := trust.Prior
	if prior.Epoch == 0 {
		if !trust.Genesis || prior.Domain != ([32]byte{}) || prior.Certificate != ([32]byte{}) ||
			prior.Roster != ([32]byte{}) || prior.Cohort != (peerauth.Cohort{}) || prior.Starts != 0 ||
			len(prior.Authors) != 0 || len(trust.PredecessorRoster) != 0 ||
			c.PredecessorRoster != ([32]byte{}) || len(c.Fences) != 0 {
			return invalid("genesis lacks independently selected empty history")
		}
		for _, author := range c.Authors {
			if author.FirstSeq != 1 {
				return invalid("genesis author must start at sequence one")
			}
		}
		return nil
	}
	if trust.Genesis || prior.Domain != c.Domain || prior.Certificate == ([32]byte{}) || prior.Starts <= 0 || c.Starts < prior.Starts ||
		prior.Roster != c.PredecessorRoster || len(trust.PredecessorRoster) == 0 ||
		len(trust.PredecessorRoster) > peerauth.MaxManifestBytes || c.PredecessorRoster != RosterDigest(trust.PredecessorRoster) ||
		len(prior.Authors) == 0 || len(prior.Authors) != len(c.Fences) {
		return invalid("predecessor authority differs from selected history")
	}
	predecessor, err := peerauth.VerifyManifest(trust.PredecessorRoster, trust.OperatorKey, trust.Domain)
	predecessorCohort, activeCohort := predecessor.Cohort(), active.Cohort()
	if err != nil || prior.Cohort != predecessorCohort || activeCohort.Revision < predecessorCohort.Revision ||
		activeCohort.Revision == predecessorCohort.Revision && activeCohort != predecessorCohort ||
		active.Version < predecessor.Version ||
		active.Version == predecessor.Version && c.ActiveRoster != c.PredecessorRoster {
		return invalid("predecessor roster signature or active roster rollback")
	}
	bindings := make([]Binding, len(c.Fences))
	for i, fence := range c.Fences {
		bindings[i] = fence.Binding
	}
	predecessorMembers, err := verifyCohort(bindings, predecessor, trust.OperatorKey)
	if err != nil {
		return err
	}
	fences := make(map[hlc.NodeID]Fence, len(c.Fences))
	for i, fence := range c.Fences {
		old := prior.Authors[i]
		if old.Binding != fence.Binding || old.FirstSeq == 0 || fence.LastSeq < old.FirstSeq-1 ||
			!validPoint(fence.Binding.Origin, OriginPoint{LastSeq: fence.LastSeq, LastHLC: fence.LastHLC}) ||
			!ed25519.Verify(fence.Binding.Key[:], c.FenceSigningMessage(fence), fence.Signature[:]) {
			return invalid("missing exact predecessor fence, position or signature")
		}
		fences[fence.Binding.Origin] = fence
	}
	for _, author := range c.Authors {
		if fence, continuing := fences[author.Binding.Origin]; continuing {
			if author.Binding.Member != fence.Binding.Member || predecessorMembers[fence.Binding.Member] != activeMembers[author.Binding.Member] ||
				author.Binding.Key != fence.Binding.Key || fence.LastSeq == ^uint64(0) || author.FirstSeq != fence.LastSeq+1 {
				return invalid("continued Graph Origin differs from its fenced author or position")
			}
		} else if c.ReceiptHandoff.IsRotation() {
			return invalid("stopped Receipt handoff requires a frozen predecessor for each active author")
		} else if author.FirstSeq != 1 {
			return invalid("new Graph Origin must start at sequence one")
		}
	}
	return nil
}

func verifyCohort(bindings []Binding, roster peerauth.Manifest, operator ed25519.PublicKey) (map[[16]byte]peerauth.Member, error) {
	if len(bindings) != len(roster.Members) {
		return nil, invalid("certificate does not represent every signed roster member")
	}
	members := make(map[[16]byte]peerauth.Member, len(roster.Members))
	for _, member := range roster.Members {
		members[member.ID] = member
	}
	seenKeys := make(map[[ed25519.PublicKeySize]byte]bool, len(bindings))
	cohort := roster.Cohort()
	for _, binding := range bindings {
		member, found := members[binding.Member]
		if !found || binding.Incarnation != Incarnation(cohort.Digest, binding.Member) ||
			seenKeys[binding.Key] || bytes.Equal(binding.Key[:], operator) {
			return nil, invalid("workload incarnation or independent signing key differs from roster")
		}
		if _, err := BindAuthor(cohort, member, binding.Origin, binding.Key[:]); err != nil {
			return nil, err
		}
		seenKeys[binding.Key] = true
	}
	return members, nil
}

func unixNanos(at time.Time) (int64, bool) {
	ns := at.UnixNano()
	return ns, ns > 0 && at.Equal(time.Unix(0, ns))
}

func containsTime(starts, ends int64, lower, upper time.Time) bool {
	low, lowOK := unixNanos(lower)
	high, highOK := unixNanos(upper)
	return lowOK && highOK && starts <= low && low <= high && high < ends
}

func findAuthor(authors []Author, id [16]byte) (int, bool) {
	return slices.BinarySearchFunc(authors, id, func(author Author, target [16]byte) int {
		return bytes.Compare(author.Binding.Member[:], target[:])
	})
}

func (v *Verified) Bytes() []byte    { return bytes.Clone(v.raw) }
func (v *Verified) Digest() [32]byte { return v.digest }
func (v *Verified) Epoch() uint64    { return v.certificate.Epoch }
func (v *Verified) Cut() Cut         { return v.certificate.Cut }
func (v *Verified) ReceiptCandidate() ReceiptHandoffCandidate {
	return v.certificate.ReceiptCandidate
}
func (v *Verified) Donor() peerauth.Member        { return v.donor }
func (v *Verified) Deadline() time.Time           { return time.Unix(0, v.certificate.Ends).UTC() }
func (v *Verified) Transition() Transition        { return v.certificate.Transition() }
func (v *Verified) ActiveCohort() peerauth.Cohort { return v.cohort }

func (v *Verified) PredecessorFence(member [16]byte) (Fence, bool) {
	i, found := slices.BinarySearchFunc(v.certificate.Fences, member, func(fence Fence, target [16]byte) int {
		return bytes.Compare(fence.Binding.Member[:], target[:])
	})
	if !found {
		return Fence{}, false
	}
	return v.certificate.Fences[i], true
}
func (v *Verified) Author(member [16]byte) (Author, bool) {
	i, found := findAuthor(v.certificate.Authors, member)
	if !found {
		return Author{}, false
	}
	return v.certificate.Authors[i], true
}

// Member resolves the signed active slot. Live admission is checked separately.
func (v *Verified) Member(member peerauth.Member) (Author, bool) {
	if member.ID == ([16]byte{}) || v.members[member.ID] != member {
		return Author{}, false
	}
	return v.Author(member.ID)
}

// CheckAdmission joins a live transport hop to the selected history cohort.
// The returned slot identifies the hop. Relayed Originals retain their own
// author signature and can have a different Origin.
func (v *Verified) CheckAdmission(ctx context.Context, admission *peerauth.Admission) (Author, error) {
	author, _, _, err := v.admittedAuthor(ctx, admission)
	return author, err
}

func (v *Verified) admittedAuthor(ctx context.Context, admission *peerauth.Admission) (Author, time.Time, time.Time, error) {
	if v == nil || admission == nil || admission.Cohort() != v.cohort {
		return Author{}, time.Time{}, time.Time{}, invalid("current admission differs from the active history cohort")
	}
	lower, upper, err := admission.CheckTimeBounds(ctx)
	if err != nil {
		return Author{}, time.Time{}, time.Time{}, err
	}
	if !v.ValidAt(lower, upper) {
		return Author{}, time.Time{}, time.Time{}, invalid("live admission lies outside the history interval")
	}
	if author, found := v.Member(admission.Member()); found {
		return author, lower, upper, nil
	}
	return Author{}, time.Time{}, time.Time{}, invalid("current admission does not match a certified workload")
}

func (v *Verified) ActiveRosterDigest() [32]byte { return v.certificate.ActiveRoster }

func (v *Verified) Origin(origin hlc.NodeID) (Author, bool) {
	for _, author := range v.certificate.Authors {
		if author.Binding.Origin == origin {
			return author, true
		}
	}
	return Author{}, false
}

func (v *Verified) Anchor() Anchor {
	c := v.certificate
	return Anchor{Domain: c.Domain, Certificate: v.digest, Roster: c.ActiveRoster, Cohort: v.cohort, Epoch: c.Epoch,
		Starts: c.Starts, Authors: slices.Clone(c.Authors)}
}

func (v *Verified) ValidAt(lower, upper time.Time) bool {
	return v != nil && containsTime(v.certificate.Starts, v.certificate.Ends, lower, upper)
}

// OriginPoint is the row on the exact selected donor Origin index. A proven
// absent row returns the zero point. An unproved row returns an error.
type OriginPoint struct {
	LastSeq uint64
	LastHLC hlc.Timestamp
}

func validPoint(origin hlc.NodeID, point OriginPoint) bool {
	if point.LastSeq == 0 {
		return point.LastHLC == (hlc.Timestamp{})
	}
	return validHLC(point.LastHLC) && point.LastHLC.NodeID == origin
}

func validHLC(stamp hlc.Timestamp) bool {
	return stamp.WallNs > 0 && stamp.NodeID != (hlc.NodeID{})
}

// CheckCut joins independently observed canonical digests and the exact donor
// generation with all predecessor fence points and active starting positions.
// lookup must borrow the same certified donor cut used to provide actual.
func (v *Verified) CheckCut(actual Cut, lookup func(hlc.NodeID) (OriginPoint, error)) error {
	if v == nil {
		return invalid("missing verified donor cut")
	}
	return checkCertificateCut(v.certificate, actual, ReceiptHandoffWitness{}, lookup)
}

// CheckReceiptHandoff joins a verified stopped handoff to the canonical donor
// artifact and its independently observed Receipt candidate. The native
// receiver still proves its own frozen and staged cuts before selection.
func (v *Verified) CheckReceiptHandoff(actual Cut, witness ReceiptHandoffWitness,
	lookup func(hlc.NodeID) (OriginPoint, error),
) error {
	if v == nil || witness == (ReceiptHandoffWitness{}) {
		return invalid("missing verified Receipt handoff or donor witness")
	}
	return checkCertificateCut(v.certificate, actual, witness, lookup)
}

func checkCertificateCut(c Certificate, actual Cut, witness ReceiptHandoffWitness, lookup func(hlc.NodeID) (OriginPoint, error)) error {
	if lookup == nil || actual != c.Cut {
		return invalid("actual donor cut differs from signed cut")
	}
	if witness != (ReceiptHandoffWitness{Policy: c.ReceiptHandoff.Successor, Candidate: c.ReceiptCandidate}) {
		return invalid("actual Receipt handoff witness differs from signed candidate")
	}
	for _, fence := range c.Fences {
		point, err := lookup(fence.Binding.Origin)
		if err != nil {
			return err
		}
		if !validPoint(fence.Binding.Origin, point) || actual.HLC.Less(point.LastHLC) ||
			point.LastSeq != fence.LastSeq || point.LastHLC != fence.LastHLC {
			return invalid("selected donor Origin omits an exact predecessor fence")
		}
	}
	for _, author := range c.Authors {
		point, err := lookup(author.Binding.Origin)
		if err != nil {
			return err
		}
		if !validPoint(author.Binding.Origin, point) || actual.HLC.Less(point.LastHLC) || point.LastSeq != author.FirstSeq-1 {
			return invalid("selected donor Origin differs from the active starting position")
		}
	}
	return nil
}

func (cut Cut) valid() bool {
	return (cut.Format == pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1 || cut.Format == pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT) &&
		cut.Generation != 0 && cut.Revision != 0 && validHLC(cut.HLC) &&
		cut.OriginDigest != ([32]byte{}) && cut.RetirementDigest != ([32]byte{}) && cut.SnapshotDigest != ([32]byte{}) &&
		cut.RetirementCount <= snapshotretirement.MaxCells
}
