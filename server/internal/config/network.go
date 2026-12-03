package config

import (
	"slices"
	"time"

	"github.com/anaregdesign/lantern/server/internal/envconfig"
)

// NetConfig groups the primary listener and public transport limits.
//
//   - LANTERN_PORT                       (default 6380)
//   - LANTERN_MAX_RECV_MSG_BYTES         (default 16 MiB; request messages)
//   - LANTERN_MAX_SEND_MSG_BYTES         (default 16 MiB; responses and the
//     certified full-mutation SubscribeResponse admission bound)
//   - LANTERN_MAX_CONCURRENT_STREAMS     (default 1024; 0 = unlimited)
//   - LANTERN_BACKUP_SNAPSHOT_MAX_LIFETIME (default 0s; no server-imposed lifetime)
type NetConfig struct {
	Port                          int
	MaxRecvMsgBytes               int
	MaxSendMsgBytes               int
	MaxConcurrentStreams          uint32
	BackupSnapshotMaxLifetime     time.Duration
	invalidBackupSnapshotLifetime bool
}

// RateLimitConfig is the process-wide token bucket policy.
//
//   - LANTERN_RATE_LIMIT_RPS             0 disables rate limiting (default 0)
//   - LANTERN_RATE_LIMIT_BURST           token bucket burst (default 2x RPS)
type RateLimitConfig struct {
	RPS   float64
	Burst int
}

func loadNetwork(reader *envconfig.Reader) NetConfig {
	backupLifetime := envconfig.BackupSnapshotMaxLifetime.Read(reader)
	return NetConfig{
		Port:                      envconfig.Port.Read(reader),
		MaxRecvMsgBytes:           envconfig.MaxRecvMsgBytes.Read(reader),
		MaxSendMsgBytes:           envconfig.MaxSendMsgBytes.Read(reader),
		MaxConcurrentStreams:      envconfig.MaxConcurrentStreams.Read(reader),
		BackupSnapshotMaxLifetime: backupLifetime,
		// A malformed explicit limit must not turn into an unlimited export.
		invalidBackupSnapshotLifetime: slices.ContainsFunc(reader.Findings(), func(finding envconfig.Finding) bool {
			return finding.Key == envconfig.BackupSnapshotMaxLifetime.Key()
		}),
	}
}

func loadRateLimit(reader *envconfig.Reader) RateLimitConfig {
	rps := envconfig.RateLimitRPS.Read(reader)
	burst := envconfig.ReadRateLimitBurst(reader, rps)
	if burst <= 0 && rps > 0 {
		burst = int(2 * rps)
	}
	return RateLimitConfig{RPS: rps, Burst: burst}
}
