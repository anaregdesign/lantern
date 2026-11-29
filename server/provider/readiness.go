package provider

import (
	"github.com/anaregdesign/lantern/server/internal/envconfig"
	"github.com/anaregdesign/lantern/server/readiness"
)

// ReadinessConfig groups the LB-drain hook knobs (#188).
//
//   - LANTERN_MAX_REPLICATION_LAG       maximum tolerated per-(peer, origin)
//     lag in mutation-seq units before the overall ("") gRPC health entry
//     flips to NOT_SERVING. Default 10000. Single-instance deployments
//     (no static peers and no dynamic discovery) bypass gating entirely.
type ReadinessConfig struct {
	MaxLag uint64
}

// NewReadinessConfig selects the Readiness slice of Config.
func NewReadinessConfig(c *Config) ReadinessConfig { return c.Readiness }

// loadReadinessConfig reads ReadinessConfig from the environment. Called
// from NewConfig so all env reads remain colocated.
func loadReadinessConfig(reader *envconfig.Reader) ReadinessConfig {
	return ReadinessConfig{
		MaxLag: uint64(reader.Int("LANTERN_MAX_REPLICATION_LAG", 10_000)),
	}
}

// NewReadinessGate constructs the readiness Gate that drives the overall
// ("") gRPC health entry. Either static peers or a dynamic resolver selects
// peer mode, except an authenticated workload with a verified fixed singleton
// topology. An empty dynamic discovery result is never singleton proof.
func NewReadinessGate(rc ReadinessConfig, pc PeerConfig, resolver *PeerResolver, hc *HealthChecker) *readiness.Gate {
	hasDynamicPeers := resolver != nil && resolver.Source != nil
	if hasDynamicPeers {
		if source, ok := resolver.Source.(workloadPeerSource); ok && source.fixedSingleton() {
			hasDynamicPeers = false
		}
	}
	return readiness.NewGate(rc.MaxLag, len(pc.Peers) > 0 || hasDynamicPeers, hc)
}
