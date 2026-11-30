package provider

import (
	"log/slog"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	v1 "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/envconfig"
	"github.com/anaregdesign/lantern/server/replication"
)

// AntiEntropyConfig groups the periodic anti-entropy driver knobs (#186).
//
//   - LANTERN_ANTI_ENTROPY_INTERVAL_MS   tick cadence in ms. Default
//     30000 (30s). Set to 0 to disable the driver entirely while
//     keeping the rest of the replication stack enabled.
//   - LANTERN_ANTI_ENTROPY_SUBSCRIBE_TIMEOUT_MS  caps the duration of
//     a single catch-up Subscribe stream. Default 30000 (30s).
//   - LANTERN_ANTI_ENTROPY_GAP_WARN_THRESHOLD  when a per-peer catch-up
//     gap (peer_seq - local_seq) exceeds this many mutations, emit a
//     warn-level "gap exceeds threshold" log in addition to the
//     standard info-level catch-up log. Default 1024. Set to 0 to
//     disable the warn (info log still fires).
type AntiEntropyConfig struct {
	Interval         time.Duration
	SubscribeTimeout time.Duration
	GapWarnThreshold uint64
}

// NewAntiEntropyConfig selects the AntiEntropy slice of Config.
func NewAntiEntropyConfig(c *Config) AntiEntropyConfig { return c.AntiEntropy }

// loadAntiEntropyConfig reads AntiEntropyConfig from the environment.
// Called from NewConfig so all env reads remain colocated.
func loadAntiEntropyConfig(reader *envconfig.Reader) AntiEntropyConfig {
	return AntiEntropyConfig{
		Interval:         time.Duration(reader.Int("LANTERN_ANTI_ENTROPY_INTERVAL_MS", 30_000)) * time.Millisecond,
		SubscribeTimeout: time.Duration(reader.Int("LANTERN_ANTI_ENTROPY_SUBSCRIBE_TIMEOUT_MS", 30_000)) * time.Millisecond,
		GapWarnThreshold: uint64(reader.Int("LANTERN_ANTI_ENTROPY_GAP_WARN_THRESHOLD", 1024)),
	}
}

// NewAntiEntropyDriver constructs the periodic anti-entropy driver
// (#186). The driver is the convergence safety net for the pump:
// once per Interval it polls each peer's PeerStatus and triggers a
// bounded Subscribe-or-Snapshot catch-up when the peer's own
// origin watermark exceeds the local one.
//
// Neither static peers nor a dynamic resolver, or a zero Interval, yields a
// driver whose Run is a no-op (returns immediately), so the same composition
// supports single-instance, pump-only, and full-HA topologies.
func NewAntiEntropyDriver(
	pc PeerConfig,
	resolver *PeerResolver,
	rc ReplicationConfig,
	ac AntiEntropyConfig,
	peerTransport *replication.PeerTransport,
	svc *dataruntime.Executor,
	pump *replication.Pump,
	m replication.AntiEntropyMetrics,
	lifecycle replication.LifecycleObserver,
	logger *slog.Logger,
	installer *SnapshotInstallerSelection,
) *replication.AntiEntropy {
	cfg := newAntiEntropyReplicationConfig(pc, resolver, rc, ac, peerTransport, svc, m, lifecycle, logger)
	cfg.Pump = pump
	return replication.NewAntiEntropy(cfg, svc, svc, installer.selected())
}

// NewSearchCertifiedAntiEntropyDriver shares the exact certified Pump and
// sealed Search installation. It adds no managed replication-policy owner.
func NewSearchCertifiedAntiEntropyDriver(
	pc PeerConfig,
	resolver *PeerResolver,
	rc ReplicationConfig,
	ac AntiEntropyConfig,
	peerTransport *replication.PeerTransport,
	svc *dataruntime.Executor,
	cache *graphcache.GraphCache[string, *v1.Vertex],
	pump *replication.Pump,
	m replication.AntiEntropyMetrics,
	lifecycle replication.LifecycleObserver,
	logger *slog.Logger,
	installer *SnapshotInstallerSelection,
	certified runtimeCertified,
	manager *ManagedOperationalRuntime,
	search managedSearchCertified,
	pumpCertified searchPumpCertified,
) (*replication.AntiEntropy, error) {
	if installer != pumpCertified.installer || !pumpCertified.validFor(certified, manager, svc, cache, search, pump) {
		return nil, errManagedOperational
	}
	rc.NodeID = certified.runtime.NodeID()
	driver := NewAntiEntropyDriver(pc, resolver, rc, ac, peerTransport, svc, pump, m, lifecycle, logger, installer)
	if !pumpCertified.validFor(certified, manager, svc, cache, search, pump) ||
		!driver.UsesPump(pump) || driver.SearchConfigFingerprint() != pumpCertified.fingerprint {
		return nil, errManagedOperational
	}
	return driver, nil
}

func newAntiEntropyReplicationConfig(
	pc PeerConfig,
	resolver *PeerResolver,
	rc ReplicationConfig,
	ac AntiEntropyConfig,
	peerTransport *replication.PeerTransport,
	svc *dataruntime.Executor,
	m replication.AntiEntropyMetrics,
	lifecycle replication.LifecycleObserver,
	logger *slog.Logger,
) replication.AntiEntropyConfig {
	var source replication.PeerSource
	if resolver != nil {
		source = resolver.Source
	}
	return replication.AntiEntropyConfig{
		NodeID:                  rc.NodeID,
		Peers:                   pc.Peers,
		Source:                  source,
		Interval:                ac.Interval,
		SubscribeTimeout:        ac.SubscribeTimeout,
		GapWarnThreshold:        ac.GapWarnThreshold,
		Logger:                  logger,
		Metrics:                 m,
		Lifecycle:               lifecycle,
		PeerTransport:           peerTransport,
		SearchConfigFingerprint: svc.SearchConfigFingerprint(),
		NamespaceFormat:         svc.DataNamespaceFormat(),
	}
}
