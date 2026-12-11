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
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/internal/security"
)

type successorAuthorPlan struct {
	genesisPlan
	PreviousEpoch       uint64 `json:"previous_epoch"`
	PreviousCertificate string `json:"previous_certificate_sha256"`
	PreviousRoster      string `json:"previous_roster_sha256"`
	Epoch               uint64 `json:"epoch"`
	ActiveRoster        string `json:"active_roster_sha256"`
}

// DataAuthorSuccessorInputs are the independently reviewed successor plan,
// the operator-signed active roster and each predecessor's signed fence.
type DataAuthorSuccessorInputs struct {
	Plan, Roster string
	Fences       []string
}

type authorSuccessorProposal struct {
	candidate historycoverage.Certificate
	prior     *historycoverage.Verified
	trust     historycoverage.Trust
	manifest  peerauth.Manifest
	policy    [32]byte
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

func prepareAuthorSuccessor(plan successorAuthorPlan, roster []byte, old dataruntime.AuthorCoverageSelection,
	domain peerauth.Domain, operator ed25519.PublicKey, fencePaths []string,
) (authorSuccessorProposal, error) {
	selected := historycoverage.Selection{Epoch: plan.PreviousEpoch}
	var activeDigest [32]byte
	if plan.PreviousEpoch == 0 || plan.Epoch <= plan.PreviousEpoch ||
		!decodeGenesisHex(plan.PreviousCertificate, selected.Certificate[:]) || !decodeGenesisHex(plan.PreviousRoster, selected.ActiveRoster[:]) ||
		!decodeGenesisHex(plan.ActiveRoster, activeDigest[:]) || activeDigest != historycoverage.RosterDigest(roster) {
		return authorSuccessorProposal{}, authorcustody.ErrConflict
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
	return authorSuccessorProposal{candidate: candidate, prior: prior, manifest: manifest, policy: policy,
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
	actual, err := dataruntime.WriteAuthorSnapshotArtifact(ctx, db, owner, keyspace.Version, receipt, at, limits, artifact)
	if err != nil {
		return nil, err
	}
	if _, err := artifact.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	observed, lookup, err := proposal.readArtifact(ctx, artifact, limits)
	if err != nil || actual != observed {
		return nil, errors.Join(authorcustody.ErrConflict, err)
	}
	if err := historycoverage.CheckSuccessorCandidate(proposal.candidate, proposal.trust, actual, lookup); err != nil {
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
	for reader.Receive() {
		if header := reader.Msg().GetHeader(); header != nil {
			if header.GetNamespaceFormat() != keyspace.Version || header.GetFormat() != p.candidate.Cut.Format ||
				header.GetFormat() == pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT &&
					!bytes.Equal(header.GetReceiptMetadata().GetActivePolicy().GetFingerprint(), p.policy[:]) {
				return historycoverage.Cut{}, nil, authorcustody.ErrConflict
			}
		}
	}
	actual, err := reader.Cut()
	if err == nil {
		p.candidate.Cut = actual
	}
	return actual, reader.OriginPoint, err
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
	actual, lookup, err := proposal.readArtifact(ctx, artifact, limits)
	if err != nil {
		return nil, err
	}
	return historycoverage.SignSuccessorProposal(proposed, proposal.candidate, proposal.trust, actual, lookup, operator)
}
