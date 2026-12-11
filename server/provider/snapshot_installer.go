package provider

import (
	"errors"
	"log/slog"

	"time"

	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/server/backup"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/replication"
)

const (
	receiptSnapshotInstallerMaxFrameBytes          = 8 << 20
	receiptSnapshotInstallerMaxTransportBytes      = 512 << 20
	receiptSnapshotInstallerMaxCanonicalSpoolBytes = 512 << 20
	receiptSnapshotInstallerMaxOrigins             = 1 << 16
	receiptSnapshotInstallerMaxGraphFrames         = 1 << 20
)

// SnapshotInstallerSelection owns the shared outbound receive slot and the
// format policy used by both replication workers.
type SnapshotInstallerSelection struct {
	receiver *replication.PeerSnapshotReceiver
}

func NewSnapshotInstallerSelection(
	config ReceiptConfig,
	graphSpool GraphSnapshotSpoolConfig,
	peers PeerPlaneConfig,
	cacheConfig CacheConfig,
	searchConfig SearchConfig,
	runtime *dataruntime.ServingRuntime,
	primary *dataruntime.Executor,
	logger *slog.Logger,
	certified runtimeCertified,
) (*SnapshotInstallerSelection, error) {
	if runtime == nil || primary == nil || !certified.valid ||
		certified.runtime != runtime || certified.primary != primary ||
		certified.replication == nil {
		return nil, errors.New("receipt Snapshot installer requires a certified serving runtime")
	}
	return newBoundSnapshotInstaller(config, graphSpool, peers, cacheConfig, searchConfig, runtime, primary, logger)
}

func newBoundSnapshotInstaller(config ReceiptConfig, graphSpool GraphSnapshotSpoolConfig, peers PeerPlaneConfig,
	cacheConfig CacheConfig, searchConfig SearchConfig, runtime *dataruntime.ServingRuntime, primary *dataruntime.Executor,
	logger *slog.Logger,
) (*SnapshotInstallerSelection, error) {
	if err := validateGraphSnapshotSpoolConfig(graphSpool, config.Mode, peers); err != nil {
		return nil, err
	}
	switch config.Mode {
	case ReceiptModeGraphOnly:
		if runtime.ReceiptsEnabled() {
			return nil, errors.New("graph-only Snapshot installer selection received a durable runtime")
		}
		installer := replication.NewCertifiedGraphOnlySnapshotInstaller(primary,
			graphSpool, runtime.GraphStore().VolumeBudget())
		return &SnapshotInstallerSelection{receiver: replication.NewPeerSnapshotReceiverWithLiveCoverage(installer, runtime.LiveSnapshotCoverage())}, nil
	case ReceiptModeFresh, ReceiptModeRestart:
		if !runtime.ReceiptsEnabled() {
			return nil, errors.New("receipt Snapshot installer selection received a graph-only runtime")
		}
	default:
		return nil, errors.New("receipt Snapshot installer selection received an invalid runtime mode")
	}

	maxReceipts := uint64(config.MaxEntries)
	maxInt := uint64(^uint(0) >> 1)
	if maxReceipts > (maxInt-2-receiptSnapshotInstallerMaxGraphFrames)/2 {
		return nil, errors.New("receipt Snapshot independent section limits exceed platform frame capacity")
	}
	maxFrames := 2 + maxReceipts + maxReceipts + receiptSnapshotInstallerMaxGraphFrames
	store := runtime.GraphStore()
	collectorConfig := backup.ReceiptSnapshotCollectorConfig{
		TempDir:                    cacheConfig.DataDir,
		CanonicalSpoolVolumeBudget: store.VolumeBudget(),
		ExpectedNamespaceFormat:    runtime.DataNamespaceFormat(),
		Limits: backup.ReceiptSnapshotCollectorLimits{
			MaxFrameBytes:          receiptSnapshotInstallerMaxFrameBytes,
			MaxFrames:              maxFrames,
			MaxTransportBytes:      receiptSnapshotInstallerMaxTransportBytes,
			MaxCanonicalSpoolBytes: receiptSnapshotInstallerMaxCanonicalSpoolBytes,
			MaxActiveReceipts:      maxReceipts,
			MaxRetiredEpochs:       maxReceipts,
			MaxRetiredReceipts:     maxReceipts,
			MaxOrigins:             receiptSnapshotInstallerMaxOrigins,
			MaxGraphFrames:         receiptSnapshotInstallerMaxGraphFrames,
		},
		ExpectedPolicy: config.receiptConfig(time.Time{}),
		ExpectedRetiredConfig: mutationreceipt.RetiredCatalogConfig{
			ActiveEpoch: config.Epoch,
			MaxEntries:  config.MaxEntries,
			MaxBytes:    uint64(config.MaxBytes),
		},
		DefaultTTL:     cacheConfig.TTL,
		ConfigureGraph: receiptGraphConfigurator(cacheConfig, searchConfig),
	}
	if runtime.DataNamespaceFormat() != "" {
		collectorConfig.VerifyRelationshipKeys = store.VerifyOrderedScratchKeys
	}
	collector, err := backup.NewReceiptSnapshotCollector(collectorConfig)
	if err != nil {
		return nil, err
	}
	installer, err := backup.NewReceiptSnapshotInstaller(collector, primary, logger)
	if err != nil {
		return nil, err
	}
	return &SnapshotInstallerSelection{receiver: replication.NewPeerSnapshotReceiverWithLiveCoverage(installer, runtime.LiveSnapshotCoverage())}, nil
}

func (s *SnapshotInstallerSelection) selected() replication.SnapshotInstaller {
	if s == nil || s.receiver == nil {
		return nil
	}
	return s.receiver
}
