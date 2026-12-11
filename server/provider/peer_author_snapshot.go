package provider

import (
	"context"
	"errors"
	"path/filepath"

	"github.com/anaregdesign/lantern/server/internal/envconfig"
	"github.com/anaregdesign/lantern/server/replication"
)

type authorSnapshotPublicationConfig struct {
	artifact string
	spool    GraphSnapshotSpoolConfig
}

func loadAuthorSnapshotPublicationConfig(reader *envconfig.Reader, cfg *Config) (authorSnapshotPublicationConfig, error) {
	artifact := envconfig.DataAuthorSnapshotArtifactFile.Read(reader)
	directory := envconfig.DataAuthorSnapshotSpoolDir.Read(reader)
	_, artifactSet := reader.LookupEnv(envconfig.DataAuthorSnapshotArtifactFile.Key())
	_, directorySet := reader.LookupEnv(envconfig.DataAuthorSnapshotSpoolDir.Key())
	if !artifactSet && !directorySet {
		return authorSnapshotPublicationConfig{}, nil
	}
	if !cleanAbsolutePath(artifact) || !cleanAbsolutePath(directory) ||
		cfg.Cache.authorCustodyFile == "" || cfg.PeerPlane.ListenAddress == "" {
		return authorSnapshotPublicationConfig{}, errors.New("authored Snapshot publication requires an enrolled peer and explicit artifact file and private spool paths")
	}
	graph, err := filepath.Abs(cfg.Cache.DataDir)
	if err != nil || pathsOverlap(artifact, directory) || pathsOverlap(graph, directory) ||
		(cfg.GraphSnapshotSpool.Directory != "" && pathsOverlap(cfg.GraphSnapshotSpool.Directory, directory)) ||
		pathsOverlap(cfg.Cache.authorCustodyFile, directory) {
		return authorSnapshotPublicationConfig{}, errors.New("authored Snapshot publication requires a dedicated spool directory")
	}
	limits, err := DataAuthorArtifactLimits(cfg)
	if err != nil {
		return authorSnapshotPublicationConfig{}, err
	}
	spool := GraphSnapshotSpoolConfig{Directory: directory, MaxDiskBytes: limits.MaxBytes, MaxFrameBytes: limits.MaxFrameBytes}
	if err := spool.Validate(); err != nil {
		return authorSnapshotPublicationConfig{}, err
	}
	return authorSnapshotPublicationConfig{artifact: artifact, spool: spool}, nil
}

func (config authorSnapshotPublicationConfig) prepare(ctx context.Context, peer *PeerIdentityRuntime,
	certified runtimeCertified,
) (_ *replication.AuthorSnapshotArtifactPublication, result error) {
	if config.artifact == "" {
		return nil, nil
	}
	approved, err := certified.runtime.ActivatedAuthorCoverage(ctx)
	if err != nil {
		return nil, err
	}
	self, cohort, lower, upper, err := peer.store.CheckLocalTimeBounds(ctx)
	if err != nil || self != approved.Donor() || cohort != approved.ActiveCohort() || !approved.ValidAt(lower, upper) {
		return nil, errors.Join(errDataAuthorUnbound, err)
	}
	file, err := openSecurityOperatorFile(config.artifact, true, int64(config.spool.MaxDiskBytes))
	if err != nil {
		return nil, err
	}
	defer func() { result = errors.Join(result, file.Close()) }()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	return replication.PrepareAuthorSnapshotArtifactPublication(ctx, approved, self, file, info.Size(), config.spool,
		certified.runtime.GraphStore().VolumeBudget())
}
