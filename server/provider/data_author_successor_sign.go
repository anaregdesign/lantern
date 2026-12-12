package provider

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"math"
	"slices"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/backup"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/internal/security"
)

type successorAuthorPlan struct {
	genesisPlan
	PreviousEpoch       uint64                 `json:"previous_epoch"`
	PreviousCertificate string                 `json:"previous_certificate_sha256"`
	PreviousRoster      string                 `json:"previous_roster_sha256"`
	Epoch               uint64                 `json:"epoch"`
	ActiveRoster        string                 `json:"active_roster_sha256"`
	PreviousReceipt     *DataAuthorReceiptPlan `json:"previous_receipt,omitempty"`
}

// DataAuthorSuccessorInputs are the independently reviewed successor plan,
// the operator-signed active roster and each predecessor's signed fence.
type DataAuthorSuccessorInputs struct {
	Plan, Roster             string
	Fences                   []string
	IssuanceDirectory        string
	VerificationScratch      string
	VerificationScratchBytes uint64
}

type authorSuccessorProposal struct {
	candidate historycoverage.Certificate
	prior     *historycoverage.Verified
	trust     historycoverage.Trust
	manifest  peerauth.Manifest
	policy    historycoverage.ReceiptEpochPolicy
	previous  *mutationreceipt.Config
	next      *mutationreceipt.Config
	witness   historycoverage.ReceiptHandoffWitness
}

func readAuthorSuccessorInputs(inputs DataAuthorSuccessorInputs) (successorAuthorPlan, []byte, error) {
	if len(inputs.Fences) == 0 || len(inputs.Fences) > historycoverage.MaxAuthors {
		return successorAuthorPlan{}, nil, authorcustody.ErrInvalid
	}
	plan, err := readAuthorSuccessorPlan(inputs.Plan)
	if err != nil {
		return plan, nil, err
	}
	roster, err := readSecurityOperatorFile(inputs.Roster, false, peerauth.MaxManifestBytes)
	return plan, roster, err
}

func readAuthorSuccessorPlan(path string) (successorAuthorPlan, error) {
	var plan successorAuthorPlan
	raw, err := readSecurityOperatorFile(path, false, 64<<10)
	if err != nil {
		return plan, err
	}
	if err := strictSecurityConfigJSON(string(raw), &plan); err != nil {
		return plan, errors.New("invalid successor plan JSON")
	}
	return plan, nil
}

func (plan successorAuthorPlan) receiptPolicies() (current, next *mutationreceipt.Config, handoff historycoverage.ReceiptEpochHandoff, err error) {
	next, err = plan.Receipt.config()
	if err != nil || (plan.Format == "receipt") != (next != nil) {
		return nil, nil, handoff, errors.Join(authorcustody.ErrInvalid, err)
	}
	if plan.PreviousReceipt == nil {
		return next, next, handoff, nil
	}
	current, err = plan.PreviousReceipt.config()
	if err != nil || next == nil || current.Epoch == next.Epoch {
		return nil, nil, handoff, errors.Join(authorcustody.ErrInvalid, err)
	}
	handoff.Predecessor, err = receiptPolicyPair(current)
	if err != nil {
		return nil, nil, handoff, err
	}
	handoff.Successor, err = receiptPolicyPair(next)
	return current, next, handoff, err
}

func (plan successorAuthorPlan) transition() (historycoverage.Transition, error) {
	transition := historycoverage.Transition{PreviousEpoch: plan.PreviousEpoch, Epoch: plan.Epoch,
		Starts: plan.Starts.UnixNano(), Ends: plan.Ends.UnixNano()}
	if transition.PreviousEpoch == 0 || transition.Epoch <= transition.PreviousEpoch ||
		transition.Starts <= 0 || transition.Ends <= transition.Starts ||
		!time.Unix(0, transition.Starts).Equal(plan.Starts) || !time.Unix(0, transition.Ends).Equal(plan.Ends) ||
		!decodeGenesisHex(plan.Domain, transition.Domain[:]) || !decodeGenesisHex(plan.Donor, transition.Donor[:]) ||
		!decodeGenesisHex(plan.PreviousCertificate, transition.PreviousCertificate[:]) ||
		!decodeGenesisHex(plan.PreviousRoster, transition.PredecessorRoster[:]) ||
		!decodeGenesisHex(plan.ActiveRoster, transition.ActiveRoster[:]) {
		return historycoverage.Transition{}, authorcustody.ErrInvalid
	}
	_, _, handoff, err := plan.receiptPolicies()
	transition.ReceiptHandoff = handoff
	return transition, err
}

// ReadDataAuthorFenceTransition reads the exact reviewed transition and binds
// the stopped node's explicitly configured Receipt policy before it can fence.
func ReadDataAuthorFenceTransition(path string, configured *mutationreceipt.Config) (historycoverage.Transition, error) {
	plan, err := readAuthorSuccessorPlan(path)
	if err != nil {
		return historycoverage.Transition{}, err
	}
	transition, err := plan.transition()
	if err != nil {
		return historycoverage.Transition{}, err
	}
	current, _, _, err := plan.receiptPolicies()
	if err != nil || !matchesAuthorReceiptPolicy(current, configured) {
		return historycoverage.Transition{}, errors.Join(authorcustody.ErrConflict, err)
	}
	return transition, nil
}

func matchesAuthorReceiptPolicy(expected, configured *mutationreceipt.Config) bool {
	if expected == nil || configured == nil {
		return expected == configured
	}
	return expected.Epoch == configured.Epoch && expected.Retention == configured.Retention &&
		expected.MaxEntries == configured.MaxEntries && expected.MaxBytes == configured.MaxBytes
}

func prepareAuthorSuccessor(plan successorAuthorPlan, roster []byte, old dataruntime.AuthorCoverageSelection,
	domain peerauth.Domain, operator ed25519.PublicKey, fencePaths []string,
) (authorSuccessorProposal, error) {
	transition, err := plan.transition()
	if err != nil || transition.Domain != domain.Digest() || transition.ActiveRoster != historycoverage.RosterDigest(roster) {
		return authorSuccessorProposal{}, errors.Join(authorcustody.ErrConflict, err)
	}
	selected := historycoverage.Selection{Epoch: transition.PreviousEpoch, Certificate: transition.PreviousCertificate, ActiveRoster: transition.PredecessorRoster}
	previous, next, _, err := plan.receiptPolicies()
	if err != nil {
		return authorSuccessorProposal{}, err
	}
	prior, err := historycoverage.RestoreSelected(old.Certificate, domain, operator, old.Roster, selected)
	if err != nil {
		return authorSuccessorProposal{}, err
	}
	manifest, err := peerauth.VerifyManifest(roster, operator, domain)
	if err != nil {
		return authorSuccessorProposal{}, err
	}
	candidate, policy, err := plan.certificate(manifest, roster)
	if err != nil {
		return authorSuccessorProposal{}, err
	}
	candidate.PreviousEpoch, candidate.Epoch = selected.Epoch, plan.Epoch
	candidate.PreviousCertificate, candidate.PredecessorRoster = selected.Certificate, selected.ActiveRoster
	candidate.ReceiptHandoff = transition.ReceiptHandoff
	anchor := prior.Anchor()
	if len(fencePaths) != len(anchor.Authors) {
		return authorSuccessorProposal{}, authorcustody.ErrConflict
	}
	indexed := make(map[hlc.NodeID]historycoverage.Fence, len(fencePaths))
	for _, path := range fencePaths {
		raw, err := readSecurityOperatorFile(path, false, int64(historycoverage.SignedFenceBytes))
		if err != nil {
			return authorSuccessorProposal{}, err
		}
		signed, err := historycoverage.ParseSignedFence(raw)
		if err != nil || signed.Transition != candidate.Transition() {
			return authorSuccessorProposal{}, errors.Join(authorcustody.ErrConflict, err)
		}
		binding := signed.Fence.Binding
		priorAuthor, found := prior.Author(binding.Member)
		if !found || priorAuthor.Binding != binding || signed.Fence.LastSeq < priorAuthor.FirstSeq-1 {
			return authorSuccessorProposal{}, authorcustody.ErrConflict
		}
		if _, duplicate := indexed[binding.Origin]; duplicate {
			return authorSuccessorProposal{}, authorcustody.ErrConflict
		}
		indexed[binding.Origin] = signed.Fence
		candidate.Fences = append(candidate.Fences, signed.Fence)
	}
	slices.SortFunc(candidate.Fences, func(a, b historycoverage.Fence) int {
		return bytes.Compare(a.Binding.Member[:], b.Binding.Member[:])
	})
	for i := range candidate.Authors {
		author := &candidate.Authors[i]
		if fence, found := indexed[author.Binding.Origin]; found {
			if fence.LastSeq == math.MaxUint64 {
				return authorSuccessorProposal{}, authorcustody.ErrConflict
			}
			author.FirstSeq = fence.LastSeq + 1
		}
	}
	return authorSuccessorProposal{candidate: candidate, prior: prior, manifest: manifest, policy: policy, previous: previous, next: next,
		trust: historycoverage.Trust{Domain: domain, OperatorKey: operator, Prior: anchor, PredecessorRoster: old.Roster, ActiveRoster: roster}}, nil
}

// ProposeDataAuthorSuccessor renders the local frozen donor itself. Artifact
// must be a new, empty, read/write file owned by the stopped operation.
func ProposeDataAuthorSuccessor(ctx context.Context, db *graphstore.DB, owner *authorcustody.Owner, peer PeerPlaneConfig,
	receipt *mutationreceipt.Config, inputs DataAuthorSuccessorInputs, limits dataruntime.AuthorSnapshotArtifactLimits,
	artifact io.ReadWriteSeeker,
) ([]byte, error) {
	return proposeDataAuthorSuccessor(ctx, db, owner, peer, receipt, inputs, limits, artifact, sampleAuthorSuccessor)
}

func proposeDataAuthorSuccessor(ctx context.Context, db *graphstore.DB, owner *authorcustody.Owner, peer PeerPlaneConfig,
	receipt *mutationreceipt.Config, inputs DataAuthorSuccessorInputs, limits dataruntime.AuthorSnapshotArtifactLimits,
	artifact io.ReadWriteSeeker, sample func(context.Context, peerauth.Manifest) (time.Time, error),
) ([]byte, error) {
	if db == nil || owner == nil || artifact == nil || validatePeerPlaneConfig(peer) != nil || peer.ListenAddress == "" {
		return nil, errDataAuthorUnbound
	}
	domain, operator, err := configuredAuthorTrust(peer.Identity)
	if err != nil {
		return nil, err
	}
	plan, roster, err := readAuthorSuccessorInputs(inputs)
	if err != nil {
		return nil, err
	}
	old, err := dataruntime.ReadAuthorCoverageSelection(ctx, db)
	if err != nil {
		return nil, err
	}
	proposal, err := prepareAuthorSuccessor(plan, roster, old, domain, operator, inputs.Fences)
	if err != nil {
		return nil, err
	}
	if !matchesAuthorReceiptPolicy(proposal.previous, receipt) {
		return nil, authorcustody.ErrConflict
	}
	state, err := owner.State()
	if err != nil {
		return nil, err
	}
	signed, err := historycoverage.ParseSignedFence(state.Fence)
	if err != nil || state.Phase != authorcustody.Frozen || state.Identity.Member != proposal.candidate.Donor ||
		signed.Transition != proposal.candidate.Transition() || !slices.Contains(proposal.candidate.Fences, signed.Fence) ||
		len(peer.Identity.FixedMembers) != 0 && !slices.Equal(proposal.manifest.Members, peer.Identity.FixedMembers) {
		return nil, errors.Join(authorcustody.ErrConflict, err)
	}
	if err := dataruntime.CheckAuthorCoverageEpoch(proposal.prior, state.Identity, state.Epoch); err != nil {
		return nil, err
	}
	member := slices.IndexFunc(proposal.manifest.Members, func(member peerauth.Member) bool { return member.Identity == peer.Identity.SelfIdentity })
	if member < 0 || proposal.manifest.Members[member].ID != state.Identity.Member {
		return nil, authorcustody.ErrConflict
	}
	key, err := ReadDataAuthorSigningKey(peer.Identity.KeyFile)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	if !bytes.Equal(key.Public().(ed25519.PublicKey), state.Identity.Key[:]) {
		return nil, authorcustody.ErrConflict
	}
	cut, err := dataruntime.VerifyStoppedAuthorCut(ctx, db, keyspace.Version, proposal.prior, receipt, false)
	if err != nil {
		return nil, err
	}
	if _, err := owner.CheckFrozen(state.Epoch, cut); err != nil {
		return nil, err
	}
	at, err := sample(ctx, proposal.manifest)
	if err != nil {
		return nil, err
	}
	var actual historycoverage.Cut
	var witness historycoverage.ReceiptHandoffWitness
	if proposal.candidate.ReceiptHandoff.IsRotation() {
		var highWater int64
		for _, fence := range proposal.candidate.Fences {
			highWater = max(highWater, fence.ReceiptCut.HighWaterMillis)
		}
		actual, witness, err = dataruntime.WriteReceiptHandoffSnapshotArtifact(ctx, db, owner, keyspace.Version,
			*proposal.previous, *proposal.next, at, highWater, limits, artifact)
	} else {
		actual, err = dataruntime.WriteAuthorSnapshotArtifact(ctx, db, owner, keyspace.Version, receipt, at, limits, artifact)
	}
	if err != nil {
		return nil, err
	}
	if _, err := artifact.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	observed, lookup, err := proposal.readArtifact(ctx, artifact, limits)
	if err != nil || actual != observed || witness != proposal.witness {
		return nil, errors.Join(authorcustody.ErrConflict, err)
	}
	if proposal.candidate.ReceiptHandoff.IsRotation() {
		err = historycoverage.CheckReceiptHandoffCandidate(proposal.candidate, proposal.trust, actual, witness, lookup)
	} else {
		err = historycoverage.CheckSuccessorCandidate(proposal.candidate, proposal.trust, actual, lookup)
	}
	if err != nil {
		return nil, err
	}
	message, err := proposal.candidate.DonorSigningMessage()
	if err != nil {
		return nil, err
	}
	copy(proposal.candidate.DonorSignature[:], ed25519.Sign(key, message))
	return proposal.candidate.MarshalBinary()
}

func sampleAuthorSuccessor(ctx context.Context, manifest peerauth.Manifest) (time.Time, error) {
	lease, err := security.OpenWorkloadTime(ctx)
	if err != nil {
		return time.Time{}, err
	}
	defer lease.Close()
	lower, upper, err := lease.TimeBounds()
	if err != nil {
		return time.Time{}, err
	}
	if lower.UnixNano() <= 0 || upper.Before(lower) || lower.Before(manifest.IssuedAt) || !upper.Before(manifest.ExpiresAt.Add(-peerauth.ClockMargin)) {
		return time.Time{}, errDataAuthorUnbound
	}
	return lower, nil
}

func (p *authorSuccessorProposal) readArtifact(ctx context.Context, source io.Reader, limits dataruntime.AuthorSnapshotArtifactLimits) (historycoverage.Cut,
	func(hlc.NodeID) (historycoverage.OriginPoint, error), error,
) {
	return p.readArtifactWithCollector(ctx, source, limits, nil)
}

func (p *authorSuccessorProposal) readArtifactWithCollector(ctx context.Context, source io.Reader, limits dataruntime.AuthorSnapshotArtifactLimits,
	collector *backup.ReceiptSnapshotCollector,
) (historycoverage.Cut, func(hlc.NodeID) (historycoverage.OriginPoint, error), error,
) {
	reader, err := dataruntime.NewAuthorSnapshotArtifactReader(ctx, source, limits)
	if err != nil {
		return historycoverage.Cut{}, nil, err
	}
	origins := make([]hlc.NodeID, 0, len(p.candidate.Fences)+len(p.candidate.Authors))
	for _, fence := range p.candidate.Fences {
		origins = append(origins, fence.Binding.Origin)
	}
	for _, author := range p.candidate.Authors {
		origins = append(origins, author.Binding.Origin)
	}
	if err := reader.TrackOrigins(origins); err != nil {
		return historycoverage.Cut{}, nil, err
	}
	if collector != nil {
		if err := collector.VerifyBounded(ctx, reader); err != nil {
			return historycoverage.Cut{}, nil, err
		}
	} else {
		for reader.Receive() {
			if header := reader.Msg().GetHeader(); header != nil {
				policy := header.GetReceiptMetadata().GetActivePolicy()
				if header.GetNamespaceFormat() != keyspace.Version || header.GetFormat() != p.candidate.Cut.Format ||
					header.GetFormat() == pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT &&
						(!bytes.Equal(policy.GetDeploymentEpoch(), p.policy.Epoch[:]) || !bytes.Equal(policy.GetFingerprint(), p.policy.Fingerprint[:])) {
					return historycoverage.Cut{}, nil, authorcustody.ErrConflict
				}
			}
		}
	}
	actual, err := reader.Cut()
	if err != nil {
		return historycoverage.Cut{}, nil, err
	}
	p.candidate.Cut = actual
	if p.candidate.ReceiptHandoff.IsRotation() {
		p.witness, err = reader.ReceiptHandoffWitness()
		if err != nil || p.witness.Policy != p.policy {
			return historycoverage.Cut{}, nil, errors.Join(authorcustody.ErrConflict, err)
		}
		p.candidate.ReceiptCandidate = p.witness.Candidate
	}
	return actual, reader.OriginPoint, nil
}

func newAuthorReceiptRotationCollector(inputs DataAuthorSuccessorInputs, limits dataruntime.AuthorSnapshotArtifactLimits,
	policy mutationreceipt.Config,
) (*backup.ReceiptSnapshotCollector, error) {
	dir := inputs.VerificationScratch
	if err := checkPrivateReceiptOperatorDirectory(dir); err != nil {
		return nil, err
	}
	if err := errors.Join(authorcustody.CheckLocation(dir, inputs.IssuanceDirectory), authorcustody.CheckLocation(inputs.IssuanceDirectory, dir)); err != nil {
		return nil, err
	}
	spoolBytes := min(limits.MaxBytes, uint64(receiptSnapshotInstallerMaxCanonicalSpoolBytes))
	budgetBytes := inputs.VerificationScratchBytes
	if budgetBytes == 0 {
		budgetBytes = spoolBytes + (128 << 20)
	}
	budget := scratch.NewVolumeBudget(budgetBytes)
	maxReceipts := min(uint64(policy.MaxEntries), limits.MaxFrames, spoolBytes)
	maxGraph := min(limits.MaxFrames, uint64(receiptSnapshotInstallerMaxGraphFrames))
	return backup.NewReceiptSnapshotCollector(backup.ReceiptSnapshotCollectorConfig{
		TempDir: dir, ExpectedNamespaceFormat: keyspace.Version, ExpectedPolicy: policy, DefaultTTL: policy.Retention,
		ExpectedRetiredConfig: mutationreceipt.RetiredCatalogConfig{ActiveEpoch: policy.Epoch, MaxEntries: policy.MaxEntries, MaxBytes: policy.MaxBytes},
		Limits: backup.ReceiptSnapshotCollectorLimits{
			MaxFrameBytes: min(uint64(limits.MaxFrameBytes), uint64(receiptSnapshotInstallerMaxFrameBytes)),
			MaxFrames:     2 + 2*maxReceipts + maxGraph, MaxTransportBytes: spoolBytes, MaxCanonicalSpoolBytes: spoolBytes,
			MaxActiveReceipts: maxReceipts, MaxRetiredEpochs: maxReceipts, MaxRetiredReceipts: maxReceipts,
			MaxOrigins: receiptSnapshotInstallerMaxOrigins, MaxGraphFrames: maxGraph,
		},
		CanonicalSpoolVolumeBudget: budget,
		VerifyRelationshipKeys: func(ctx context.Context, width int, maxKeys uint64, build func(func([]byte) error) error, verify func(string) error) error {
			return graphstore.VerifyOrderedScratchKeysOnVolume(ctx, dir, budget, width, maxKeys, build, verify)
		},
	})
}

// SignDataAuthorSuccessor checks the full frozen donor artifact and reviewed
// predecessor anchor without serving configuration or donor key material.
func SignDataAuthorSuccessor(ctx context.Context, inputs DataAuthorSuccessorInputs,
	priorCertificate, priorRoster, artifactPath, proposalPath, operatorPath string,
	limits dataruntime.AuthorSnapshotArtifactLimits,
) (raw []byte, err error) {
	plan, roster, err := readAuthorSuccessorInputs(inputs)
	if err != nil {
		return nil, err
	}
	var envelope struct {
		Payload struct {
			Domain peerauth.Domain `json:"domain"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(roster, &envelope); err != nil {
		return nil, peerauth.ErrMembership
	}
	var domain [32]byte
	if !decodeGenesisHex(plan.Domain, domain[:]) || domain != envelope.Payload.Domain.Digest() {
		return nil, errDataAuthorUnbound
	}
	old := dataruntime.AuthorCoverageSelection{}
	old.Certificate, err = readSecurityOperatorFile(priorCertificate, false, int64(historycoverage.MaxCertificateBytes))
	if err != nil {
		return nil, err
	}
	old.Roster, err = readSecurityOperatorFile(priorRoster, false, peerauth.MaxManifestBytes)
	if err != nil {
		return nil, err
	}
	operator, err := ReadDataAuthorSigningKey(operatorPath)
	if err != nil {
		return nil, err
	}
	defer clear(operator)
	proposal, err := prepareAuthorSuccessor(plan, roster, old, envelope.Payload.Domain, operator.Public().(ed25519.PublicKey), inputs.Fences)
	if err != nil {
		return nil, err
	}
	proposed, err := readSecurityOperatorFile(proposalPath, false, int64(historycoverage.MaxCertificateBytes))
	if err != nil {
		return nil, err
	}
	if limits.MaxBytes == 0 || limits.MaxBytes > math.MaxInt64 {
		return nil, dataruntime.ErrAuthorSnapshotArtifact
	}
	artifact, err := openSecurityOperatorFile(artifactPath, false, int64(limits.MaxBytes))
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := artifact.Close(); closeErr != nil {
			raw, err = nil, errors.Join(err, closeErr)
		}
	}()
	var collector *backup.ReceiptSnapshotCollector
	if proposal.candidate.ReceiptHandoff.IsRotation() {
		collector, err = newAuthorReceiptRotationCollector(inputs, limits, *proposal.next)
		if err != nil {
			return nil, err
		}
	}
	actual, lookup, err := proposal.readArtifactWithCollector(ctx, artifact, limits, collector)
	if err != nil {
		return nil, err
	}
	if proposal.candidate.ReceiptHandoff.IsRotation() {
		record, err := newReceiptEpochIssuance(domain, operator, plan, proposal.candidate.ReceiptHandoff)
		if err != nil {
			return nil, err
		}
		claim := func() error { return record.claimSuccessor(inputs.IssuanceDirectory, proposed) }
		return historycoverage.SignReceiptHandoffProposal(proposed, proposal.candidate, proposal.trust, actual, proposal.witness, lookup, operator, claim)
	}
	return historycoverage.SignSuccessorProposal(proposed, proposal.candidate, proposal.trust, actual, lookup, operator)
}
