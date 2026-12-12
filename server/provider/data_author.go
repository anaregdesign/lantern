package provider

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/server/backup"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/envconfig"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/internal/security"
)

var errDataAuthorUnbound = errors.New("data author custody has no live workload authority")

func validateDataAuthorProfile(replication ReplicationConfig, mode ReceiptMode, custodyFile string) error {
	switch {
	case replication.nativePeerPlane && custodyFile == "":
		return fmt.Errorf("%w: %s is required with the native data peer listener", errDataAuthorUnbound, envconfig.DataAuthorCustodyFile.Key())
	case !replication.nativePeerPlane && custodyFile != "":
		return fmt.Errorf("%w: %s requires the native data peer listener", errDataAuthorUnbound, envconfig.DataAuthorCustodyFile.Key())
	case replication.nativePeerPlane && mode == ReceiptModeFresh:
		return errors.New("native peer Receipt mode requires data-author init and LANTERN_RECEIPT_MODE=restart")
	}
	return nil
}

// ReadDataAuthorCustodyFile shares the strict checkpoint path contract across
// startup and stopped-node commands. An explicitly empty value is an error.
func ReadDataAuthorCustodyFile(reader *envconfig.Reader) (string, error) {
	path := envconfig.DataAuthorCustodyFile.Read(reader)
	if _, present := reader.LookupEnv(envconfig.DataAuthorCustodyFile.Key()); !present {
		return "", nil
	}
	if path == "" || !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsRune(path, 0) {
		return "", fmt.Errorf("%s requires an absolute clean checkpoint file path", envconfig.DataAuthorCustodyFile.Key())
	}
	return path, nil
}

// This handoff keeps the runtime's original-admission callback closed until
// composition checks the actual local workload certificate and live cohort.
type dataAuthorStartup struct {
	peer           atomic.Pointer[PeerIdentityRuntime]
	identityConfig PeerIdentityConfig
	// A successful Graph constructor supplies these before any bind or use.
	domain   [32]byte
	epoch    authorcustody.Epoch
	coverage *historycoverage.Verified
}

func (a *dataAuthorStartup) authorize(ctx context.Context, epoch authorcustody.Epoch) error {
	if a == nil {
		return errDataAuthorUnbound
	}
	_, err := checkDataAuthorLease(ctx, a.peer.Load(), a.domain, epoch)
	return err
}

func (a *dataAuthorStartup) sign(ctx context.Context, epoch authorcustody.Epoch, original historycoverage.Original) ([]byte, error) {
	if a == nil || a.coverage == nil || epoch != a.epoch || original.Origin != epoch.Binding.Origin {
		return nil, errDataAuthorUnbound
	}
	peer := a.peer.Load()
	observation, err := checkDataAuthorLease(ctx, peer, a.domain, epoch)
	if err != nil {
		return nil, err
	}
	signer, ok := peer.certificate.PrivateKey.(crypto.Signer)
	if !ok {
		return nil, errDataAuthorUnbound
	}
	return a.coverage.SignOriginal(signer, original, observation.cohort, observation.lower, observation.upper)
}

func (a *dataAuthorStartup) sampleSnapshotTime(ctx context.Context, epoch authorcustody.Epoch) (time.Time, error) {
	if a == nil || epoch != a.epoch {
		return time.Time{}, errDataAuthorUnbound
	}
	observation, err := checkDataAuthorLease(ctx, a.peer.Load(), a.domain, epoch)
	return observation.lower, err
}

func (a *dataAuthorStartup) signLiveSnapshot(ctx context.Context, epoch authorcustody.Epoch, cut historycoverage.LiveSnapshotCut) (string, error) {
	if a == nil || a.coverage == nil || epoch != a.epoch || cut.Clock.NodeID != epoch.Binding.Origin {
		return "", errDataAuthorUnbound
	}
	peer := a.peer.Load()
	observation, err := checkDataAuthorLease(ctx, peer, a.domain, epoch)
	if err != nil {
		return "", err
	}
	signer, ok := peer.certificate.PrivateKey.(crypto.Signer)
	if !ok {
		return "", errDataAuthorUnbound
	}
	return a.coverage.SignLiveSnapshot(signer, cut, observation.cohort, observation.lower, observation.upper)
}

// CertifyDataAuthorStartup validates the enrolled author with the same native
// peer lease used for service readiness. Certify it before acquiring any
// public or private listener.
func CertifyDataAuthorStartup(ctx context.Context, cfg CacheConfig, peer *PeerIdentityRuntime) error {
	if cfg.authorCustodyFile == "" && peer == nil {
		return nil
	}
	startup := cfg.authorStartup
	if startup == nil || startup.epoch.Number == 0 {
		return errDataAuthorUnbound
	}
	if _, err := checkDataAuthorLease(ctx, peer, startup.domain, startup.epoch); err != nil {
		return err
	}
	if !startup.peer.CompareAndSwap(nil, peer) {
		return errDataAuthorUnbound
	}
	return nil
}

type dataAuthorObservation struct {
	cohort       peerauth.Cohort
	lower, upper time.Time
}

func checkDataAuthorLease(ctx context.Context, peer *PeerIdentityRuntime, domain [32]byte, epoch authorcustody.Epoch) (dataAuthorObservation, error) {
	if err := ctx.Err(); err != nil {
		return dataAuthorObservation{}, err
	}
	if peer == nil || peer.store == nil || peer.certificate.Leaf == nil || peer.config.Time == nil ||
		peer.store.Domain().Digest() != domain {
		return dataAuthorObservation{}, errDataAuthorUnbound
	}
	public, ok := peer.certificate.Leaf.PublicKey.(ed25519.PublicKey)
	if !ok || len(public) != ed25519.PublicKeySize || [ed25519.PublicKeySize]byte(public) != epoch.Binding.Key {
		return dataAuthorObservation{}, errDataAuthorUnbound
	}
	self, cohort, lower, upper, err := peer.store.CheckLocalTimeBounds(ctx)
	if err != nil {
		return dataAuthorObservation{}, err
	}
	if !epoch.ValidAt(lower, upper) {
		return dataAuthorObservation{}, errDataAuthorUnbound
	}
	binding, err := historycoverage.BindAuthor(cohort, self, epoch.Binding.Origin, public)
	if err != nil || cohort != epoch.Cohort || binding != epoch.Binding {
		return dataAuthorObservation{}, errDataAuthorUnbound
	}
	return dataAuthorObservation{cohort: cohort, lower: lower, upper: upper}, nil
}

func openDataAuthor(ctx context.Context, db *graphstore.DB, cfg CacheConfig, receipt ReceiptConfig) (*dataruntime.AuthorCustodyRuntime, error) {
	marker, err := dataruntime.ReadAuthorCustodyEnrollment(ctx, db)
	if err != nil {
		return nil, err
	}
	if marker == ([32]byte{}) && cfg.authorCustodyFile == "" {
		return nil, nil
	}
	if marker == ([32]byte{}) || cfg.authorCustodyFile == "" || cfg.authorStartup == nil {
		return nil, fmt.Errorf("%w: data author enrollment and independent custody configuration must both be present", errDataAuthorUnbound)
	}
	owner, err := authorcustody.OpenBound(cfg.authorCustodyFile, marker)
	if err != nil {
		return nil, err
	}
	state, err := owner.State()
	if err != nil {
		return nil, errors.Join(err, owner.Close())
	}
	if state.Identity.Origin != db.NodeID() {
		return nil, errors.Join(authorcustody.ErrConflict, owner.Close())
	}
	var coverage *historycoverage.Verified
	switch state.Phase {
	case authorcustody.Active:
		coverage, err = RestoreDataAuthorCoverage(ctx, db, state, cfg.authorStartup.identityConfig)
	case authorcustody.Selecting:
		if state.IsSelectingGenesis() {
			err = fmt.Errorf("%w: prepared genesis requires the exact genesis certificate and roster", authorcustody.ErrPending)
		} else {
			coverage, err = ReconcileDataAuthorSuccessor(ctx, db, owner, receipt, cfg.authorStartup.identityConfig)
			if err == nil {
				state, err = owner.State()
			}
		}
	case authorcustody.Recovering:
		var policy *mutationreceipt.Config
		switch receipt.Mode {
		case ReceiptModeGraphOnly:
		case ReceiptModeRestart:
			configured := receipt.receiptConfig(time.Time{})
			policy = &configured
		default:
			return nil, errors.Join(authorcustody.ErrInvalid, owner.Close())
		}
		identity := cfg.authorStartup.identityConfig
		var peer *PeerIdentityRuntime
		coverage, err = dataruntime.ReconcileAuthorRecovery(ctx, db, owner, keyspace.Version, policy,
			func(ctx context.Context, author authorcustody.Identity, epoch authorcustody.Epoch) (*historycoverage.Verified, error) {
				return restoreDataAuthorEpoch(ctx, db, author, epoch, identity)
			}, func(ctx context.Context, author authorcustody.Identity, epoch authorcustody.Epoch) (time.Time, time.Time, error) {
				live, err := openDataAuthorRecoveryPeer(ctx, identity, epoch)
				if err != nil {
					return time.Time{}, time.Time{}, err
				}
				peer = live
				observation, err := checkDataAuthorLease(ctx, peer, author.Domain, epoch)
				return observation.lower, observation.upper, err
			})
		// Keep the selected membership owner through the custody acknowledgment.
		err = errors.Join(err, peer.Close())
		if err == nil {
			state, err = owner.State()
		}
	case authorcustody.Frozen:
		err = authorcustody.ErrFrozen
	default:
		err = authorcustody.ErrPending
	}
	if err != nil {
		return nil, errors.Join(err, owner.Close())
	}
	startup := cfg.authorStartup
	startup.domain, startup.epoch, startup.coverage = state.Identity.Domain, state.Epoch, coverage
	return &dataruntime.AuthorCustodyRuntime{Owner: owner, Authorize: startup.authorize, Coverage: coverage,
		SignOriginal: startup.sign, SampleSnapshotTime: startup.sampleSnapshotTime, SignLiveSnapshot: startup.signLiveSnapshot}, nil
}

func openDataAuthorRecoveryPeer(ctx context.Context, identity PeerIdentityConfig, epoch authorcustody.Epoch) (*PeerIdentityRuntime, error) {
	lease, err := security.OpenWorkloadTime(ctx)
	if err != nil {
		return nil, err
	}
	identity.StateMode = "resume"
	identity.Now, identity.TimeBounds, identity.Time = lease.VerificationTime, lease.TimeBounds, lease.Observe
	peer, _, err := newPeerIdentityRuntime(identity, &epoch.Cohort)
	if err != nil {
		return nil, errors.Join(err, lease.Close())
	}
	peer.timeLease = lease
	return peer, nil
}

// RestoreDataAuthorCoverage verifies the retained certificate and historical
// roster against independent custody and the configured workload trust.
// Stopped fencing needs this exact historical authority after its lease ends.
func RestoreDataAuthorCoverage(ctx context.Context, db *graphstore.DB, state authorcustody.State,
	identity PeerIdentityConfig) (*historycoverage.Verified, error) {
	if state.Phase != authorcustody.Active && state.Phase != authorcustody.Frozen {
		return nil, authorcustody.ErrConflict
	}
	return restoreDataAuthorEpoch(ctx, db, state.Identity, state.Epoch, identity)
}

func restoreDataAuthorEpoch(ctx context.Context, db *graphstore.DB, author authorcustody.Identity,
	epoch authorcustody.Epoch, identity PeerIdentityConfig) (*historycoverage.Verified, error) {
	if db == nil {
		return nil, authorcustody.ErrConflict
	}
	marker, err := dataruntime.ReadAuthorCustodyEnrollment(ctx, db)
	if err != nil {
		return nil, err
	}
	if marker == ([32]byte{}) || marker != author.Digest() || db.NodeID() != author.Origin {
		return nil, authorcustody.ErrConflict
	}
	selection, err := dataruntime.ReadAuthorCoverageSelection(ctx, db)
	if err != nil {
		return nil, err
	}
	domain, operator, err := configuredAuthorTrust(identity)
	if err != nil {
		return nil, err
	}
	coverage, err := historycoverage.RestoreSelected(selection.Certificate, domain, operator, selection.Roster, historycoverage.Selection{
		Epoch: epoch.Number, Certificate: epoch.Certificate, ActiveRoster: epoch.Roster,
	})
	if err != nil {
		return nil, err
	}
	if err := dataruntime.CheckAuthorCoverageEpoch(coverage, author, epoch); err != nil {
		return nil, err
	}
	return coverage, nil
}

// ReconcileDataAuthorSuccessor is shared by startup and stopped operations.
// It resolves only the independently prepared candidate and obtains qualified
// time after the selected native proof has been read and verified.
func ReconcileDataAuthorSuccessor(ctx context.Context, db *graphstore.DB, owner *authorcustody.Owner,
	receipt ReceiptConfig, identity PeerIdentityConfig) (*historycoverage.Verified, error) {
	var policy *mutationreceipt.Config
	switch receipt.Mode {
	case ReceiptModeGraphOnly:
	case ReceiptModeRestart:
		configured := receipt.receiptConfig(time.Time{})
		policy = &configured
	default:
		return nil, authorcustody.ErrInvalid
	}
	restore := func(ctx context.Context, author authorcustody.Identity, epoch authorcustody.Epoch) (*historycoverage.Verified, error) {
		return restoreDataAuthorEpoch(ctx, db, author, epoch, identity)
	}
	observe := func(ctx context.Context, author authorcustody.Identity, epoch authorcustody.Epoch) (time.Time, time.Time, error) {
		return observeDataAuthorSuccessor(ctx, identity, author, epoch)
	}
	return dataruntime.ReconcileAuthorSuccessor(ctx, db, owner, keyspace.Version, policy, restore, observe)
}

func observeDataAuthorSuccessor(ctx context.Context, identity PeerIdentityConfig, author authorcustody.Identity,
	epoch authorcustody.Epoch) (time.Time, time.Time, error) {
	manifest, err := dataAuthorSuccessorManifest(identity, author, epoch)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	lease, err := security.OpenWorkloadTime(ctx)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	defer lease.Close()
	lower, upper, err := lease.TimeBounds()
	if err != nil || !epoch.ValidAt(lower, upper) ||
		lower.Before(manifest.IssuedAt) || !upper.Before(manifest.ExpiresAt.Add(-peerauth.ClockMargin)) {
		return time.Time{}, time.Time{}, errDataAuthorUnbound
	}
	return lower, upper, nil
}

func dataAuthorSuccessorManifest(identity PeerIdentityConfig, author authorcustody.Identity,
	epoch authorcustody.Epoch) (peerauth.Manifest, error) {
	domain, operator, err := configuredAuthorTrust(identity)
	if err != nil {
		return peerauth.Manifest{}, err
	}
	raw, err := readSecurityOperatorFile(identity.ManifestFile, false, peerauth.MaxManifestBytes)
	if err != nil {
		return peerauth.Manifest{}, err
	}
	manifest, err := peerauth.VerifyManifest(raw, operator, domain)
	if err != nil || domain.Digest() != author.Domain || manifest.Cohort() != epoch.Cohort ||
		len(identity.FixedMembers) != 0 && !slices.Equal(manifest.Members, identity.FixedMembers) {
		return peerauth.Manifest{}, errDataAuthorUnbound
	}
	member := slices.IndexFunc(manifest.Members, func(member peerauth.Member) bool { return member.Identity == identity.SelfIdentity })
	if member < 0 {
		return peerauth.Manifest{}, errDataAuthorUnbound
	}
	binding, err := historycoverage.BindAuthor(manifest.Cohort(), manifest.Members[member], author.Origin, author.Key[:])
	if err != nil || binding != epoch.Binding {
		return peerauth.Manifest{}, errDataAuthorUnbound
	}
	return manifest, nil
}

// ReadDataAuthorSigningKey loads the stopped workload's existing Ed25519
// key using the same private-file checks as its native peer listener.
func ReadDataAuthorSigningKey(path string) (ed25519.PrivateKey, error) {
	raw, err := readSecurityOperatorFile(path, true, 64<<10)
	if err != nil {
		return nil, err
	}
	defer clear(raw)
	block, rest := pem.Decode(raw)
	if block == nil || block.Type != "PRIVATE KEY" || len(bytes.TrimSpace(rest)) != 0 {
		return nil, authorcustody.ErrInvalid
	}
	defer clear(block.Bytes)
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, authorcustody.ErrInvalid
	}
	key, ok := parsed.(ed25519.PrivateKey)
	if !ok {
		return nil, authorcustody.ErrInvalid
	}
	return key, nil
}

// ReadDataAuthorReceiptPolicy reads the same immutable epoch policy used at
// runtime. Author init itself initializes the selected empty ledger, so the
// resulting Receipt Graph will always use restart mode.
func ReadDataAuthorReceiptPolicy(reader *envconfig.Reader) (*mutationreceipt.Config, error) {
	receipt := loadReceiptConfig(reader)
	if len(reader.Findings()) != 0 {
		return nil, errors.New("invalid receipt configuration for data-author")
	}
	if receipt.Mode == ReceiptModeGraphOnly {
		return nil, validateReceiptConfig(receipt, backup.Config{}, ReplicationConfig{})
	}
	if receipt.Mode != ReceiptModeRestart || receipt.MaxBytes <= 0 {
		return nil, errors.New("data-author initialization in receipt mode requires restart and a positive retained byte budget")
	}
	policy := receipt.receiptConfig(time.Time{})
	if _, err := mutationreceipt.New(policy); err != nil {
		return nil, err
	}
	return &policy, nil
}

// ActivateDataAuthorGenesis reads the portable signed artifacts under the
// same independently configured workload trust used by serving.
func ActivateDataAuthorGenesis(ctx context.Context, db *graphstore.DB, owner *authorcustody.Owner, peer PeerPlaneConfig,
	certificatePath, rosterPath string) (*historycoverage.Verified, error) {
	if err := validatePeerPlaneConfig(peer); err != nil || peer.ListenAddress == "" {
		return nil, errDataAuthorUnbound
	}
	domain, operator, err := configuredAuthorTrust(peer.Identity)
	if err != nil {
		return nil, err
	}
	selection, err := readDataAuthorGenesisSelection(certificatePath, rosterPath)
	if err != nil {
		return nil, err
	}
	current, err := readSecurityOperatorFile(peer.Identity.ManifestFile, false, peerauth.MaxManifestBytes)
	if err != nil {
		return nil, err
	}
	manifest, err := peerauth.VerifyManifest(current, operator, domain)
	if err != nil {
		return nil, err
	}
	authorization, err := peerauth.VerifyManifest(selection.Roster, operator, domain)
	if err != nil || authorization.Cohort() != manifest.Cohort() ||
		len(peer.Identity.FixedMembers) != 0 && !slices.Equal(manifest.Members, peer.Identity.FixedMembers) {
		return nil, errDataAuthorUnbound
	}
	state, err := owner.State()
	if err != nil {
		return nil, err
	}
	var local peerauth.Member
	for _, member := range manifest.Members {
		if member.Identity == peer.Identity.SelfIdentity {
			local = member
			break
		}
	}
	public, err := x509.MarshalPKIXPublicKey(ed25519.PublicKey(state.Identity.Key[:]))
	if err != nil || local.ID != state.Identity.Member || local.SPKI != sha256.Sum256(public) {
		return nil, errDataAuthorUnbound
	}
	lease, err := security.OpenWorkloadTime(ctx)
	if err != nil {
		return nil, err
	}
	defer lease.Close()
	observe := func() (time.Time, time.Time, error) {
		lower, upper, err := lease.TimeBounds()
		if err != nil || lower.IsZero() || upper.IsZero() || lower.After(upper) ||
			lower.Before(manifest.IssuedAt) || !upper.Before(manifest.ExpiresAt.Add(-peerauth.ClockMargin)) {
			return time.Time{}, time.Time{}, errDataAuthorUnbound
		}
		return lower, upper, nil
	}
	return dataruntime.SelectAuthorGenesis(ctx, db, owner, keyspace.Version, selection, domain, operator, observe)
}

func readDataAuthorGenesisSelection(certificatePath, rosterPath string) (dataruntime.AuthorCoverageSelection, error) {
	certificate, err := readSecurityOperatorFile(certificatePath, false, int64(historycoverage.MaxCertificateBytes))
	if err != nil {
		return dataruntime.AuthorCoverageSelection{}, err
	}
	roster, err := readSecurityOperatorFile(rosterPath, false, peerauth.MaxManifestBytes)
	if err != nil {
		return dataruntime.AuthorCoverageSelection{}, err
	}
	return dataruntime.AuthorCoverageSelection{Certificate: certificate, Roster: roster}, nil
}

func configuredAuthorTrust(cfg PeerIdentityConfig) (peerauth.Domain, ed25519.PublicKey, error) {
	ca, err := readSecurityOperatorFile(cfg.CAFile, false, 1<<20)
	if err != nil {
		return peerauth.Domain{}, nil, err
	}
	operator, err := loadOperatorPublicKey(cfg.OperatorKeyFile)
	if err != nil {
		return peerauth.Domain{}, nil, err
	}
	domain := peerauth.Domain{Deployment: cfg.Deployment, NamespaceFormat: keyspace.Version, AuthMode: cfg.AuthMode,
		SecurityGeneration: cfg.SecurityGeneration, WriterPublicKey: cfg.WriterPublicKey,
		TrustDigest: sha256.Sum256(ca), CurrentProfile: cfg.CurrentProfile}
	if cfg.ExpectedDomain != (peerauth.Domain{}) && (domain != cfg.ExpectedDomain || !bytes.Equal(operator, cfg.ExpectedOperatorKey[:])) {
		return peerauth.Domain{}, nil, errDataAuthorUnbound
	}
	return domain, operator, nil
}
