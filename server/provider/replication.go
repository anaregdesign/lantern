package provider

import (
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/lantern/server/internal/envconfig"
)

// MutationLogConfig sizes the in-memory mutation log ring buffer used by
// the replication subsystem.
//
//   - LANTERN_MUTATION_LOG_CAPACITY           (default 100000)
//     Under the leaderless Subscribe contract (#415, Reading B) each
//     replica appends entries from EVERY cluster origin (local writes
//     plus remote applies that reached us through the peer pump),
//     so effective per-origin retention at constant capacity scales
//     ~1/N with cluster size. Operators running clusters with N > 1
//     replicas at sustained write rates should size capacity as
//     roughly `peak_cluster_rps × retention_seconds × safety_margin`
//     and watch `lantern_mutation_log_fill_ratio` for headroom.
//   - LANTERN_MUTATION_LOG_RETAINED_BYTES adds a logical byte limit to the
//     durable replay suffix. Zero leaves retention count-only.
//   - LANTERN_MUTATION_LOG_SUBSCRIBER_BUFFER  per-subscriber outbound
//     channel depth. Each Subscribe stream owns a buffered channel of this
//     size; the fan-out path uses a non-blocking send and tears the
//     subscriber down on a full channel. Too-small values turn transient
//     scheduler stalls under high write rates into permanent gap-closes
//     (see issue #258). Default 512.
type MutationLogConfig struct {
	Capacity         int
	RetainedBytes    int
	SubscriberBuffer int
}

// ReplicationConfig groups identity knobs used by HLC stamping and the
// outbound origin tag on every appended mutation.
//
//   - LANTERN_NODE_ID                    32-char hex (16 bytes); when unset
//     the Graph store owns the persisted identity. Replicated GraphOnly uses
//     explicit initialization. Receipt-enabled nodes require a matching value.
//   - LANTERN_TOMBSTONE_TTL              max retention window for delete
//     tombstones and the upper bound on caller-supplied Expiration on
//     Add*/Put* RPCs. Default 1 year (8760h). Set to a value larger than
//     the longest plausible cross-cluster delivery delay to avoid late
//     writes resurrecting deleted entries.
type ReplicationConfig struct {
	NodeID         hlc.NodeID
	TombstoneTTL   time.Duration
	nodeIDExplicit bool
	replicated     bool
}

// NewMutationLogConfig returns the MutationLogConfig slice of Config.
func NewMutationLogConfig(c *Config) MutationLogConfig { return c.MutationLog }

// NewReplicationConfig returns the ReplicationConfig slice of Config.
func NewReplicationConfig(c *Config) ReplicationConfig { return c.Replication }

// loadMutationLogConfig reads MutationLogConfig from the environment. Called
// from NewConfig so all env reads remain colocated.
func loadMutationLogConfig(reader *envconfig.Reader) MutationLogConfig {
	return MutationLogConfig{
		Capacity:         envconfig.MutationLogCapacity.Read(reader),
		RetainedBytes:    envconfig.MutationLogRetainedBytes.Read(reader),
		SubscriberBuffer: envconfig.MutationLogSubscriberBuffer.Read(reader),
	}
}

func (c MutationLogConfig) validateRetainedBytes() error {
	if c.RetainedBytes != 0 && c.RetainedBytes < tarpstorage.GraphMaxRecordBytes {
		return fmt.Errorf("%s must be zero or at least %d", envconfig.MutationLogRetainedBytes.Key(), tarpstorage.GraphMaxRecordBytes)
	}
	return nil
}

// loadReplicationConfig reads ReplicationConfig from the environment. Called
// from NewConfig so all env reads remain colocated.
func loadReplicationConfig(reader *envconfig.Reader, peerPlane PeerPlaneConfig) ReplicationConfig {
	ttl := envconfig.TombstoneTTL.Read(reader) // 1 year
	var id hlc.NodeID
	raw := strings.TrimSpace(envconfig.NodeID.Read(reader))
	cfg := ReplicationConfig{
		TombstoneTTL: ttl, nodeIDExplicit: raw != "",
		replicated: peerPlane.ListenAddress != "" && !peerPlane.Identity.fixedSingleton(),
	}
	if raw != "" {
		b, err := hex.DecodeString(strings.TrimPrefix(raw, "0x"))
		if err == nil && len(b) == len(id) {
			copy(cfg.NodeID[:], b)
		}
		if cfg.NodeID == (hlc.NodeID{}) {
			reader.Malformed(envconfig.NodeID.Key(), raw, "must be 32 hex characters and nonzero")
		}
	}
	return cfg
}
