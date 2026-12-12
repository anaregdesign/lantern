package provider

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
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
	"github.com/anaregdesign/lantern/server/replication"
)

func DataAuthorArtifactLimits(config *Config) (dataruntime.AuthorSnapshotArtifactLimits, error) {
	var frame int
	var size uint64
	switch config.Receipts.Mode {
	case ReceiptModeGraphOnly:
		spool := config.GraphSnapshotSpool
		if err := spool.ValidateConfiguration(); err != nil {
			return dataruntime.AuthorSnapshotArtifactLimits{}, err
		}
		frame, size = min(spool.MaxFrameBytes, 32<<20), spool.MaxDiskBytes
	case ReceiptModeRestart:
		frame, size = receiptSnapshotInstallerMaxFrameBytes, receiptSnapshotInstallerMaxTransportBytes
	default:
		return dataruntime.AuthorSnapshotArtifactLimits{}, authorcustody.ErrInvalid
	}
	return dataruntime.AuthorSnapshotArtifactLimits{MaxFrameBytes: frame, MaxBytes: size, MaxFrames: size / 9}, nil
}

func stoppedAuthorVolume(db *graphstore.DB, cache CacheConfig) error {
	if db.VolumeBudget() != nil {
		return nil
	}
	budget := cache.StorageVolumeBudget
	if budget == nil && cache.StorageVolumeBudgetBytes != 0 {
		budget = scratch.NewVolumeBudget(cache.StorageVolumeBudgetBytes)
	}
	if budget != nil {
		return db.SetVolumeBudget(budget)
	}
	return nil
}

// DataAuthorSuccessorPriorFiles binds the external predecessor for an
// unenrolled receiver to the independent, operator-reviewed plan.
type DataAuthorSuccessorPriorFiles struct {
	Plan, Certificate, Roster string
}

type authorSuccessorArtifactSource func(context.Context, *historycoverage.Verified, dataruntime.AuthorSnapshotArtifactLimits,
	*security.WorkloadTime, func(context.Context, *dataruntime.AuthorSnapshotArtifactReader, func(context.Context) error) error) error

// InstallDataAuthorSuccessor uses the configured native installer after
// verifying both signed rosters against the receiver's trusted predecessor.
func InstallDataAuthorSuccessor(ctx context.Context, db *graphstore.DB, owner *authorcustody.Owner, cfg *Config,
	certificatePath, rosterPath, artifactPath string, priorFiles DataAuthorSuccessorPriorFiles,
) error {
	return installDataAuthorSuccessor(ctx, db, owner, cfg, certificatePath, rosterPath, priorFiles,
		func(ctx context.Context, _ *historycoverage.Verified, limits dataruntime.AuthorSnapshotArtifactLimits,
			_ *security.WorkloadTime, install func(context.Context, *dataruntime.AuthorSnapshotArtifactReader, func(context.Context) error) error,
		) (result error) {
			file, err := openSecurityOperatorFile(artifactPath, false, int64(limits.MaxBytes))
			if err != nil {
				return err
			}
			defer func() { result = errors.Join(result, file.Close()) }()
			stream, err := dataruntime.NewAuthorSnapshotArtifactReader(ctx, file, limits)
			if err != nil {
				return err
			}
			return install(ctx, stream, nil)
		})
}

func installDataAuthorSuccessor(ctx context.Context, db *graphstore.DB, owner *authorcustody.Owner, cfg *Config,
	certificatePath, rosterPath string, priorFiles DataAuthorSuccessorPriorFiles, source authorSuccessorArtifactSource,
) (result error) {
	if db == nil || owner == nil || cfg == nil || source == nil {
		return authorcustody.ErrInvalid
	}
	limits, err := DataAuthorArtifactLimits(cfg)
	if err != nil {
		return err
	}
	cache, search, peer, receipts := cfg.Cache, cfg.Search, cfg.PeerPlane, cfg.Receipts
	cache.DataDir = db.Directory()
	if err := stoppedAuthorVolume(db, cache); err != nil {
		return err
	}
	state, err := owner.State()
	if err != nil {
		return err
	}
	domain, operator, err := configuredAuthorTrust(peer.Identity)
	if err != nil {
		return err
	}
	prior, priorRoster, reviewed, err := readInstallSuccessorPredecessor(ctx, db, state, peer.Identity, domain, operator, priorFiles)
	if err != nil {
		return err
	}
	certificate, err := readSecurityOperatorFile(certificatePath, false, int64(historycoverage.MaxCertificateBytes))
	if err != nil {
		return err
	}
	roster, err := readSecurityOperatorFile(rosterPath, false, peerauth.MaxManifestBytes)
	if err != nil {
		return err
	}
	lease, err := security.OpenWorkloadTime(ctx)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, lease.Close()) }()
	lower, upper, err := lease.TimeBounds()
	if err != nil {
		return err
	}
	successor, err := historycoverage.Verify(certificate, historycoverage.Trust{Domain: domain, OperatorKey: operator,
		Prior: prior.Anchor(), PredecessorRoster: priorRoster, ActiveRoster: roster}, lower, upper)
	if err != nil {
		return err
	}
	local, ok := successor.Author(state.Identity.Member)
	if !ok || local.Binding.Origin != state.Identity.Origin || local.Binding.Key != state.Identity.Key {
		return authorcustody.ErrConflict
	}
	transition := successor.Transition()
	var predecessorReceipt *mutationreceipt.Config
	if transition.ReceiptHandoff.IsRotation() {
		if state.Phase != authorcustody.Frozen || priorFiles.Plan == "" || receipts.Mode != ReceiptModeRestart {
			return errors.Join(authorcustody.ErrConflict, errors.New("Receipt epoch handoff requires frozen custody, a reviewed --plan, and the successor Receipt configuration"))
		}
		plan, err := readAuthorSuccessorPlan(priorFiles.Plan)
		if err != nil {
			return err
		}
		plannedTransition, err := plan.transition()
		if err != nil || plannedTransition != transition {
			return errors.Join(authorcustody.ErrConflict, err)
		}
		before, after, _, err := plan.receiptPolicies()
		configured := receipts.receiptConfig(time.Time{})
		if err != nil || !matchesAuthorReceiptPolicy(after, &configured) {
			return errors.Join(authorcustody.ErrConflict, err)
		}
		predecessorReceipt = before
	} else if state.Phase == authorcustody.Frozen && priorFiles.Plan != "" {
		return errors.New("a frozen author uses a reviewed install plan only for a Receipt epoch handoff")
	}
	if reviewed != nil {
		if local.FirstSeq != 1 {
			return authorcustody.ErrConflict
		}
		if err := checkReviewedSuccessor(*reviewed, prior, successor, roster, domain, operator, receipts); err != nil {
			return err
		}
		key, err := ReadDataAuthorSigningKey(peer.Identity.KeyFile)
		if err != nil {
			return err
		}
		matches := bytes.Equal(key.Public().(ed25519.PublicKey), local.Binding.Key[:])
		clear(key)
		if !matches {
			return authorcustody.ErrConflict
		}
	}
	epoch := authorcustody.Epoch{Number: successor.Epoch(), Certificate: successor.Digest(), Roster: successor.ActiveRosterDigest(),
		Cohort: successor.ActiveCohort(), Starts: transition.Starts, Ends: transition.Ends, Binding: local.Binding}
	observe := func() (time.Time, time.Time, error) {
		return sampleSuccessorTime(peer.Identity, state.Identity, epoch, lease)
	}
	withoutSearch := search
	withoutSearch.Enabled = false
	var receipt *dataruntime.ReceiptDatabaseConfig
	if receipts.Mode == ReceiptModeRestart {
		receipt = &dataruntime.ReceiptDatabaseConfig{Receipt: receipts.receiptConfig(time.Time{}), DefaultTTL: cache.TTL,
			ConfigureGraph: receiptGraphConfigurator(cache, withoutSearch), BaselineCodec: backup.ReceiptBaselineCodec{}}
	}
	return source(ctx, successor, limits, lease, func(ctx context.Context, stream *dataruntime.AuthorSnapshotArtifactReader, checkSource func(context.Context) error) error {
		graph := NewGraphCache(cache, withoutSearch)
		return dataruntime.InstallStoppedAuthorSuccessor(ctx, db, graph, keyspace.Version, receipt, search.Enabled,
			dataruntime.AuthorSuccessorSnapshot{Owner: owner, Prior: prior, Successor: successor, Roster: roster, Stream: stream,
				Observe: observe, CheckSource: checkSource, PredecessorReceipt: predecessorReceipt},
			func(rt *dataruntime.ServingRuntime) (replication.SnapshotInstaller, error) {
				selection, err := newBoundSnapshotInstaller(receipts, cfg.GraphSnapshotSpool, peer, cache, withoutSearch, rt, rt.Executor(), slog.Default())
				if err != nil {
					return nil, err
				}
				return selection.selected(), nil
			})
	})
}

func readInstallSuccessorPredecessor(ctx context.Context, db *graphstore.DB, state authorcustody.State, identity PeerIdentityConfig,
	domain peerauth.Domain, operator ed25519.PublicKey, files DataAuthorSuccessorPriorFiles,
) (*historycoverage.Verified, []byte, *successorAuthorPlan, error) {
	switch state.Phase {
	case authorcustody.Frozen:
		if files.Certificate != "" || files.Roster != "" {
			return nil, nil, nil, errors.New("a frozen author uses its locally selected predecessor")
		}
		prior, err := RestoreDataAuthorCoverage(ctx, db, state, identity)
		if err != nil {
			return nil, nil, nil, err
		}
		history, err := dataruntime.ReadAuthorCoverageSelection(ctx, db)
		return prior, history.Roster, nil, err
	case authorcustody.Unenrolled:
		if files.Plan == "" || files.Certificate == "" || files.Roster == "" {
			return nil, nil, nil, errors.New("an unenrolled author requires --plan, --prior-certificate, and --prior-roster")
		}
		binding, err := dataruntime.ReadAuthorCustodyEnrollment(ctx, db)
		if err != nil {
			return nil, nil, nil, err
		}
		if binding != state.Identity.Digest() || db.NodeID() != state.Identity.Origin {
			return nil, nil, nil, authorcustody.ErrConflict
		}
		return readReviewedSuccessorPredecessor(state.Identity, domain, operator, files)
	default:
		return nil, nil, nil, authorcustody.ErrConflict
	}
}

func readReviewedSuccessorPredecessor(local authorcustody.Identity, domain peerauth.Domain, operator ed25519.PublicKey,
	files DataAuthorSuccessorPriorFiles,
) (*historycoverage.Verified, []byte, *successorAuthorPlan, error) {
	plan, err := readAuthorSuccessorPlan(files.Plan)
	if err != nil {
		return nil, nil, nil, err
	}
	selected := historycoverage.Selection{Epoch: plan.PreviousEpoch}
	var reviewedDomain [32]byte
	if !decodeGenesisHex(plan.Domain, reviewedDomain[:]) || local.Domain != reviewedDomain || domain.Digest() != reviewedDomain ||
		plan.PreviousEpoch == 0 || plan.Epoch <= plan.PreviousEpoch ||
		!decodeGenesisHex(plan.PreviousCertificate, selected.Certificate[:]) || !decodeGenesisHex(plan.PreviousRoster, selected.ActiveRoster[:]) {
		return nil, nil, nil, authorcustody.ErrConflict
	}
	certificate, err := readSecurityOperatorFile(files.Certificate, false, int64(historycoverage.MaxCertificateBytes))
	if err != nil {
		return nil, nil, nil, err
	}
	roster, err := readSecurityOperatorFile(files.Roster, false, peerauth.MaxManifestBytes)
	if err != nil {
		return nil, nil, nil, err
	}
	prior, err := historycoverage.RestoreSelected(certificate, domain, operator, roster, selected)
	if err != nil {
		return nil, nil, nil, err
	}
	if _, exists := prior.Author(local.Member); exists {
		return nil, nil, nil, authorcustody.ErrConflict
	}
	if _, exists := prior.Origin(local.Origin); exists {
		return nil, nil, nil, authorcustody.ErrConflict
	}
	return prior, roster, &plan, nil
}

func checkReviewedSuccessor(plan successorAuthorPlan, prior, successor *historycoverage.Verified, roster []byte,
	domain peerauth.Domain, operator ed25519.PublicKey, receipts ReceiptConfig,
) error {
	manifest, err := peerauth.VerifyManifest(roster, operator, domain)
	if err != nil {
		return err
	}
	expected, policy, err := plan.certificate(manifest, roster)
	if err != nil {
		return err
	}
	var activeDigest [32]byte
	if !decodeGenesisHex(plan.ActiveRoster, activeDigest[:]) || activeDigest != expected.ActiveRoster {
		return authorcustody.ErrConflict
	}
	expected.PreviousEpoch, expected.Epoch = plan.PreviousEpoch, plan.Epoch
	expected.PreviousCertificate, expected.PredecessorRoster = prior.Digest(), prior.ActiveRosterDigest()
	if successor.Transition() != expected.Transition() || successor.Cut().Format != expected.Cut.Format ||
		!slices.EqualFunc(expected.Authors, successor.Anchor().Authors, func(a, b historycoverage.Author) bool { return a.Binding == b.Binding }) {
		return authorcustody.ErrConflict
	}
	if expected.Cut.Format == pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT {
		if receipts.Mode != ReceiptModeRestart {
			return authorcustody.ErrConflict
		}
		configured := receipts.receiptConfig(time.Time{})
		profile, err := receiptPolicyPair(&configured)
		if err != nil {
			return err
		}
		if profile != policy {
			return authorcustody.ErrConflict
		}
	} else if receipts.Mode != ReceiptModeGraphOnly {
		return authorcustody.ErrConflict
	}
	return nil
}

func sampleSuccessorTime(config PeerIdentityConfig, author authorcustody.Identity, epoch authorcustody.Epoch,
	lease *security.WorkloadTime,
) (time.Time, time.Time, error) {
	manifest, err := dataAuthorSuccessorManifest(config, author, epoch)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	lower, upper, err := lease.TimeBounds()
	if err != nil || !epoch.ValidAt(lower, upper) || lower.Before(manifest.IssuedAt) || !upper.Before(manifest.ExpiresAt.Add(-peerauth.ClockMargin)) {
		return time.Time{}, time.Time{}, errors.Join(errDataAuthorUnbound, err)
	}
	return lower, upper, nil
}

// ResumeDataAuthorSuccessor retries the original prepared selector or settles
// its selected successor. One qualified clock source covers both operations.
func ResumeDataAuthorSuccessor(ctx context.Context, db *graphstore.DB, owner *authorcustody.Owner, cfg *Config) (result error) {
	if err := stoppedAuthorVolume(db, cfg.Cache); err != nil {
		return err
	}
	state, err := owner.State()
	if err != nil {
		return err
	}
	if state.Phase != authorcustody.Selecting || state.Selection == nil || state.IsSelectingGenesis() {
		return authorcustody.ErrConflict
	}
	var receipt *mutationreceipt.Config
	switch cfg.Receipts.Mode {
	case ReceiptModeGraphOnly:
	case ReceiptModeRestart:
		policy := cfg.Receipts.receiptConfig(time.Time{})
		receipt = &policy
	default:
		return authorcustody.ErrInvalid
	}
	identity := cfg.PeerPlane.Identity
	domain, operator, err := configuredAuthorTrust(identity)
	if err != nil {
		return err
	}
	verify := func(selection dataruntime.AuthorCoverageSelection, _ authorcustody.Identity, epoch authorcustody.Epoch) (*historycoverage.Verified, error) {
		return historycoverage.RestoreSelected(selection.Certificate, domain, operator, selection.Roster,
			historycoverage.Selection{Epoch: epoch.Number, Certificate: epoch.Certificate, ActiveRoster: epoch.Roster})
	}
	var lease *security.WorkloadTime
	defer func() {
		if lease != nil {
			result = errors.Join(result, lease.Close())
		}
	}()
	observe := func(ctx context.Context, author authorcustody.Identity, epoch authorcustody.Epoch) (time.Time, time.Time, error) {
		if lease == nil {
			var err error
			lease, err = security.OpenWorkloadTime(ctx)
			if err != nil {
				return time.Time{}, time.Time{}, err
			}
		}
		return sampleSuccessorTime(identity, author, epoch, lease)
	}
	release := db.DeferSourceReclaim()
	defer release()
	var before bool
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		before = view.Generation == state.Selection.Before.Generation && view.Revision == state.Selection.Before.Revision
		return nil
	}); err != nil {
		return err
	}
	if before {
		if err := dataruntime.SelectStoppedAuthorPrepared(ctx, db, owner, keyspace.Version, receipt, verify, observe); err != nil {
			return err
		}
	}
	_, err = dataruntime.ReconcileAuthorSuccessor(ctx, db, owner, keyspace.Version, receipt,
		func(ctx context.Context, author authorcustody.Identity, epoch authorcustody.Epoch) (*historycoverage.Verified, error) {
			selection, err := dataruntime.ReadAuthorCoverageSelection(ctx, db)
			if err != nil {
				return nil, err
			}
			return verify(selection, author, epoch)
		}, observe)
	return err
}
