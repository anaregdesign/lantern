package config

import (
	"os"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/server/internal/envconfig"
)

func TestNetworkLoading(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		cleanEnvironment(t)
		reader := envconfig.NewReader(os.Environ())
		cfg := Load(reader, false)
		want := NetConfig{Port: 6380, MaxRecvMsgBytes: 16 << 20, MaxSendMsgBytes: 16 << 20, MaxConcurrentStreams: 1024}
		if cfg.Net != want || cfg.RateLimit.RPS != 0 || cfg.RateLimit.Burst != 0 {
			t.Fatalf("network defaults = %+v, %+v", cfg.Net, cfg.RateLimit)
		}
	})
	t.Run("overrides and rate-derived burst", func(t *testing.T) {
		cleanEnvironment(t)
		t.Setenv("LANTERN_PORT", "6381")
		t.Setenv("LANTERN_MAX_RECV_MSG_BYTES", "2048")
		t.Setenv("LANTERN_MAX_SEND_MSG_BYTES", "4096")
		t.Setenv("LANTERN_MAX_CONCURRENT_STREAMS", "0")
		t.Setenv("LANTERN_BACKUP_SNAPSHOT_MAX_LIFETIME", "2h30m")
		t.Setenv("LANTERN_RATE_LIMIT_RPS", "2.5")
		t.Setenv("LANTERN_RATE_LIMIT_BURST", "-1")
		reader := envconfig.NewReader(os.Environ())
		cfg := Load(reader, false)
		want := NetConfig{Port: 6381, MaxRecvMsgBytes: 2048, MaxSendMsgBytes: 4096, MaxConcurrentStreams: 0, BackupSnapshotMaxLifetime: 150 * time.Minute}
		if cfg.Net != want || cfg.RateLimit.RPS != 2.5 || cfg.RateLimit.Burst != 5 {
			t.Fatalf("network overrides = %+v, %+v", cfg.Net, cfg.RateLimit)
		}
	})
	t.Run("malformed values retain parser findings", func(t *testing.T) {
		cleanEnvironment(t)
		t.Setenv("LANTERN_PORT", "bad")
		t.Setenv("LANTERN_MAX_CONCURRENT_STREAMS", "4294967296")
		reader := envconfig.NewReader(os.Environ())
		cfg := Load(reader, false)
		if cfg.Net.Port != 6380 || cfg.Net.MaxConcurrentStreams != 1024 || len(reader.Findings()) != 2 {
			t.Fatalf("malformed network = %+v; findings = %+v", cfg.Net, reader.Findings())
		}
	})
}

func TestBackupSnapshotMaxLifetimeConfiguration(t *testing.T) {
	key := envconfig.BackupSnapshotMaxLifetime.Key()
	for _, value := range []string{"-1s", "2", "forever", "9223372036854775808ns"} {
		t.Run(value, func(t *testing.T) {
			cfg := Load(envconfig.NewReader([]string{key + "=" + value}), false)
			if err := cfg.Validate(); err == nil {
				t.Fatalf("invalid %s accepted: %q", key, value)
			}
		})
	}
	cfg := Load(envconfig.NewReader([]string{key + "=0s"}), false)
	if err := cfg.Validate(); err != nil || cfg.Net.BackupSnapshotMaxLifetime != 0 {
		t.Fatalf("explicit unlimited lifetime = %v, %v", cfg.Net.BackupSnapshotMaxLifetime, err)
	}
}
