package provider

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"path/filepath"
	"slices"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/backup"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/envconfig"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/tarp"
)

type dataAuthorGenesisStartup struct {
	certificateFile, rosterFile string
	origin                      hlc.NodeID
	format                      pb.SnapshotFormat
	policy                      [32]byte
}

func readDataAuthorGenesisStartup(reader *envconfig.Reader, peer PeerPlaneConfig, custody string) (dataAuthorGenesisStartup, error) {
	certificate := envconfig.DataAuthorGenesisCertificateFile.Read(reader)
	roster := envconfig.DataAuthorGenesisRosterFile.Read(reader)
	_, hasCertificate := reader.LookupEnv(envconfig.DataAuthorGenesisCertificateFile.Key())
	_, hasRoster := reader.LookupEnv(envconfig.DataAuthorGenesisRosterFile.Key())
	if !hasCertificate && !hasRoster {
		return dataAuthorGenesisStartup{}, nil
	}
	if !cleanAbsolutePath(certificate) || !cleanAbsolutePath(roster) || certificate == roster {
		return dataAuthorGenesisStartup{}, errors.New("LANTERN_DATA_AUTHOR_GENESIS_CERTIFICATE_FILE and LANTERN_DATA_AUTHOR_GENESIS_ROSTER_FILE require two absolute clean file paths")
	}
	if peer.ListenAddress == "" || peer.Identity.AuthMode != "off" || custody == "" {
		return dataAuthorGenesisStartup{}, errors.New("first-start author genesis requires an OFF native data peer and independent custody")
	}
	return dataAuthorGenesisStartup{certificateFile: certificate, rosterFile: roster}, nil
}

func (a *dataAuthorGenesisStartup) setProfile(receipt ReceiptConfig) error {
	a.format = pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1
	if receipt.Mode == ReceiptModeRestart {
		policy, err := mutationreceipt.New(receipt.receiptConfig(time.Time{}))
		if err != nil {
			return err
		}
		a.format, a.policy = pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT, policy.PolicyFingerprint()
	}
	return nil
}

// PrepareDataAuthorStartup consumes an explicit first-start genesis handoff
// before any listener or serving runtime is opened. A successful first start
// transfers the same authenticated OFF workload owner to normal composition.
func PrepareDataAuthorStartup(ctx context.Context, cache CacheConfig, peer PeerPlaneConfig, backups backup.Config) (*PeerIdentityRuntime, func(), error) {
	return prepareDataAuthorStartup(ctx, cache, peer, backups, newOFFWorkloadPeerIdentity)
}

func prepareDataAuthorStartup(ctx context.Context, cache CacheConfig, peer PeerPlaneConfig, backups backup.Config,
	openPeer func(context.Context, PeerPlaneConfig) (*PeerIdentityRuntime, func(), error),
) (selected *PeerIdentityRuntime, cleanup func(), result error) {
	genesis := cache.authorGenesis
	if genesis.certificateFile == "" {
		return nil, nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if err := validatePeerPlaneConfig(peer); err != nil || peer.ListenAddress == "" || peer.Identity.AuthMode != "off" || cache.DataDir == "" {
		return nil, nil, errors.Join(errDataAuthorUnbound, err)
	}
	dir, err := filepath.Abs(cache.DataDir)
	if err != nil {
		return nil, nil, err
	}
	if err := authorcustody.CheckLocation(cache.authorCustodyFile, dir, dir+".search", backups.Dir); err != nil {
		return nil, nil, err
	}
	var live *PeerIdentityRuntime
	defer func() {
		if result != nil {
			result = errors.Join(result, live.Close())
			selected, cleanup = nil, nil
		}
	}()
	db, err := graphstore.OpenExistingWithBudgets(ctx, dir, genesis.origin, cache.TarpBudgets)
	if err != nil {
		return nil, nil, err
	}
	defer func() { result = errors.Join(result, db.Close()) }()
	marker, err := dataruntime.ReadAuthorCustodyEnrollment(ctx, db)
	if err != nil {
		return nil, nil, err
	}
	owner, err := authorcustody.OpenBound(cache.authorCustodyFile, marker)
	if err != nil {
		return nil, nil, err
	}
	defer func() { result = errors.Join(result, owner.Close()) }()
	state, err := owner.State()
	if err != nil {
		return nil, nil, err
	}
	if state.Identity.Origin != db.NodeID() || state.Phase != authorcustody.Unenrolled && state.Phase != authorcustody.Active {
		return nil, nil, authorcustody.ErrConflict
	}
	selection, err := readDataAuthorGenesisSelection(genesis.certificateFile, genesis.rosterFile)
	if err != nil {
		return nil, nil, err
	}
	domain, operator, err := configuredAuthorTrust(peer.Identity)
	if err != nil {
		return nil, nil, err
	}
	certificate, err := historycoverage.CheckGenesisArtifact(selection.Certificate, domain, operator, selection.Roster, genesis.format, genesis.policy)
	if err != nil {
		return nil, nil, err
	}
	roster, err := peerauth.VerifyManifest(selection.Roster, operator, domain)
	if err != nil {
		return nil, nil, err
	}
	i := slices.IndexFunc(certificate.Authors, func(author historycoverage.Author) bool {
		return author.Binding.Member == state.Identity.Member
	})
	if i < 0 {
		return nil, nil, authorcustody.ErrConflict
	}
	binding := certificate.Authors[i].Binding
	if binding.Origin != state.Identity.Origin || binding.Key != state.Identity.Key {
		return nil, nil, authorcustody.ErrConflict
	}
	epoch := authorcustody.Epoch{Number: certificate.Epoch, Certificate: sha256.Sum256(selection.Certificate), Roster: certificate.ActiveRoster,
		Cohort: roster.Cohort(), Starts: certificate.Starts, Ends: certificate.Ends, Binding: binding}
	if _, err := dataAuthorSuccessorManifest(peer.Identity, state.Identity, epoch); err != nil {
		return nil, nil, err
	}
	stored, err := dataruntime.ReadAuthorCoverageSelection(ctx, db)
	if err != nil && !errors.Is(err, tarp.ErrNotFound) {
		return nil, nil, err
	}
	if err == nil && (!bytes.Equal(stored.Certificate, selection.Certificate) || !bytes.Equal(stored.Roster, selection.Roster)) {
		return nil, nil, authorcustody.ErrConflict
	}
	if state.Phase == authorcustody.Active {
		if err != nil || epoch != state.Epoch {
			return nil, nil, authorcustody.ErrConflict
		}
		return nil, nil, nil
	}
	format, policy, err := dataruntime.ReadAuthorGenesisProfile(ctx, db, owner, keyspace.Version)
	if err != nil || format != genesis.format || policy != genesis.policy {
		return nil, nil, errors.Join(authorcustody.ErrConflict, err)
	}
	live, closePeer, err := openPeer(ctx, peer)
	if err != nil {
		return nil, nil, err
	}
	if _, err := dataruntime.SelectAuthorGenesis(ctx, db, owner, keyspace.Version, selection, domain, operator,
		func() (time.Time, time.Time, error) {
			observation, err := checkDataAuthorLease(ctx, live, state.Identity.Domain, epoch)
			return observation.lower, observation.upper, err
		}); err != nil {
		return nil, nil, err
	}
	return live, closePeer, nil
}
