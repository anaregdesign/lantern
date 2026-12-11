package provider

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/core/storage/scratch"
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

// InstallDataAuthorSuccessor verifies both signed rosters against the exact
// selected predecessor, then uses the configured bounded native installer.
func InstallDataAuthorSuccessor(ctx context.Context, db *graphstore.DB, owner *authorcustody.Owner, cfg *Config,
	certificatePath, rosterPath, artifactPath string,
) (result error) {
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
	if state.Phase != authorcustody.Frozen {
		return authorcustody.ErrConflict
	}
	prior, err := RestoreDataAuthorCoverage(ctx, db, state, peer.Identity)
	if err != nil {
		return err
	}
	history, err := dataruntime.ReadAuthorCoverageSelection(ctx, db)
	if err != nil {
		return err
	}
	domain, operator, err := configuredAuthorTrust(peer.Identity)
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
		Prior: prior.Anchor(), PredecessorRoster: history.Roster, ActiveRoster: roster}, lower, upper)
	if err != nil {
		return err
	}
	local, ok := successor.Author(state.Identity.Member)
	if !ok || local.Binding.Origin != state.Identity.Origin || local.Binding.Key != state.Identity.Key {
		return authorcustody.ErrConflict
	}
	transition := successor.Transition()
	epoch := authorcustody.Epoch{Number: successor.Epoch(), Certificate: successor.Digest(), Roster: successor.ActiveRosterDigest(),
		Cohort: successor.ActiveCohort(), Starts: transition.Starts, Ends: transition.Ends, Binding: local.Binding}
	observe := func() (time.Time, time.Time, error) {
		return sampleSuccessorTime(peer.Identity, state.Identity, epoch, lease)
	}
	file, err := openSecurityOperatorFile(artifactPath, false, int64(limits.MaxBytes))
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, file.Close()) }()
	stream, err := dataruntime.NewAuthorSnapshotArtifactReader(ctx, file, limits)
	if err != nil {
		return err
	}
	withoutSearch := search
	withoutSearch.Enabled = false
	graph := NewGraphCache(cache, withoutSearch)
	var receipt *dataruntime.ReceiptDatabaseConfig
	if receipts.Mode == ReceiptModeRestart {
		receipt = &dataruntime.ReceiptDatabaseConfig{Receipt: receipts.receiptConfig(time.Time{}), DefaultTTL: cache.TTL,
			ConfigureGraph: receiptGraphConfigurator(cache, withoutSearch), BaselineCodec: backup.ReceiptBaselineCodec{}}
	}
	return dataruntime.InstallStoppedAuthorSuccessor(ctx, db, graph, keyspace.Version, receipt, search.Enabled,
		dataruntime.AuthorSuccessorSnapshot{Owner: owner, Prior: prior, Successor: successor, Roster: roster, Stream: stream, Observe: observe},
		func(rt *dataruntime.ServingRuntime) (replication.SnapshotInstaller, error) {
			selection, err := newBoundSnapshotInstaller(receipts, cfg.GraphSnapshotSpool, peer, cache, withoutSearch, rt, rt.Executor(), slog.Default())
			if err != nil {
				return nil, err
			}
			return selection.selected(), nil
		})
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
	if state.Phase != authorcustody.Selecting || state.Selection == nil {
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
		if err := dataruntime.SelectStoppedAuthorPrepared(ctx, db, owner, keyspace.Version, verify, observe); err != nil {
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
