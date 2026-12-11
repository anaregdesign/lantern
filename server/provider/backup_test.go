package provider

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/backup"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/envconfig"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/tarp"
	"github.com/prometheus/client_golang/prometheus"
)

// TestLoadBackupConfig covers the LANTERN_BACKUP_* resolution. The headline
// invariant (#779/#2011) is that restore-on-start selection is independent of
// production enablement and replication topology. Graph-only restores before peer
// overlay; durable mode applies its stricter fresh/restart policy at the
// runtime construction boundary rather than suppressing restore here.
func TestLoadBackupConfig(t *testing.T) {
	t.Run("DisabledByDefault", func(t *testing.T) {
		cfg := loadBackupConfig(testEnvironmentReader())
		if cfg.Enabled {
			t.Errorf("Enabled = true, want false with no LANTERN_BACKUP_ENABLED")
		}
		if cfg.RestoreOnStart {
			t.Errorf("RestoreOnStart = true, want false without a directory")
		}
	})

	for _, test := range []struct {
		name    string
		input   []string
		restore bool
	}{
		{"ProductionUnsetRestoreDefault", nil, true},
		{"ProductionFalseRestoreDefault", []string{"LANTERN_BACKUP_ENABLED=false"}, true},
		{"ProductionFalseRestoreTrue", []string{"LANTERN_BACKUP_ENABLED=false", "LANTERN_BACKUP_RESTORE_ON_START=true"}, true},
		{"ProductionFalseRestoreFalse", []string{"LANTERN_BACKUP_ENABLED=false", "LANTERN_BACKUP_RESTORE_ON_START=false"}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := append([]string{"LANTERN_BACKUP_DIR=" + t.TempDir()}, test.input...)
			config := loadBackupConfig(envconfig.NewReader(input))
			if config.Enabled || config.RestoreOnStart != test.restore {
				t.Fatalf("independent production/restore = %+v", config)
			}
		})
	}

	t.Run("EnabledRequiresDir", func(t *testing.T) {
		t.Setenv("LANTERN_BACKUP_ENABLED", "true")
		// No directory disables both production and startup restoration.
		cfg := loadBackupConfig(testEnvironmentReader())
		if cfg.Enabled {
			t.Errorf("Enabled = true, want false without LANTERN_BACKUP_DIR")
		}
		if cfg.RestoreOnStart {
			t.Errorf("RestoreOnStart = true, want false without a dir")
		}
	})

	t.Run("ActiveRestoresByDefault", func(t *testing.T) {
		t.Setenv("LANTERN_BACKUP_ENABLED", "true")
		t.Setenv("LANTERN_BACKUP_DIR", t.TempDir())
		cfg := loadBackupConfig(testEnvironmentReader())
		if !cfg.Enabled {
			t.Fatalf("Enabled = false, want true")
		}
		if !cfg.RestoreOnStart {
			t.Errorf("RestoreOnStart = false, want true by default")
		}
		if cfg.NamespaceFormat != keyspace.Version {
			t.Errorf("NamespaceFormat = %q, want production format %q", cfg.NamespaceFormat, keyspace.Version)
		}
	})

	t.Run("RestoreOnStartOptOut", func(t *testing.T) {
		t.Setenv("LANTERN_BACKUP_ENABLED", "true")
		t.Setenv("LANTERN_BACKUP_DIR", t.TempDir())
		t.Setenv("LANTERN_BACKUP_RESTORE_ON_START", "false")
		cfg := loadBackupConfig(testEnvironmentReader())
		if cfg.RestoreOnStart {
			t.Errorf("RestoreOnStart = true, want false when opted out")
		}
	})

	t.Run("RestoreIndependentOfPeers", func(t *testing.T) {
		// Regression for #779: neither a static peer list nor DNS discovery
		// may suppress restore. Restore is the baseline; peers overlay it via
		// HLC at bootstrap. Before the fix a static list suppressed restore
		// while DNS discovery slipped through ungated — both are wrong.
		t.Setenv("LANTERN_BACKUP_ENABLED", "true")
		t.Setenv("LANTERN_BACKUP_DIR", t.TempDir())
		t.Setenv("LANTERN_PEERS", "peer-a:6380,peer-b:6380")
		t.Setenv("LANTERN_PEER_DISCOVERY", "dns")
		t.Setenv("LANTERN_PEER_DNS_NAME", "lantern")
		cfg := loadBackupConfig(testEnvironmentReader())
		if !cfg.RestoreOnStart {
			t.Errorf("RestoreOnStart = false, want true regardless of peer config")
		}
	})

	t.Run("InstanceIDDefaultsToHostname", func(t *testing.T) {
		t.Setenv("LANTERN_BACKUP_ENABLED", "true")
		t.Setenv("LANTERN_BACKUP_DIR", t.TempDir())
		cfg := loadBackupConfig(testEnvironmentReader())
		if cfg.InstanceID == "" {
			t.Errorf("InstanceID empty, want a hostname fallback")
		}
	})

	t.Run("Overrides", func(t *testing.T) {
		t.Setenv("LANTERN_BACKUP_ENABLED", "true")
		t.Setenv("LANTERN_BACKUP_DIR", t.TempDir())
		t.Setenv("LANTERN_BACKUP_INTERVAL", "90s")
		t.Setenv("LANTERN_BACKUP_RETAIN", "7")
		t.Setenv("LANTERN_BACKUP_INSTANCE_ID", "node-x")
		cfg := loadBackupConfig(testEnvironmentReader())
		if cfg.Interval != 90*time.Second {
			t.Errorf("Interval = %v, want 90s", cfg.Interval)
		}
		if cfg.Retain != 7 {
			t.Errorf("Retain = %d, want 7", cfg.Retain)
		}
		if cfg.InstanceID != "node-x" {
			t.Errorf("InstanceID = %q, want node-x", cfg.InstanceID)
		}
	})
}

func TestNewBackupperSelectsCertifiedRuntimeMode(t *testing.T) {
	t.Run("graph-only namespace mismatch fails before file effects", func(t *testing.T) {
		for _, mismatch := range []string{"configuration", "service"} {
			t.Run(mismatch, func(t *testing.T) {
				receiptConfig := ReceiptConfig{Mode: ReceiptModeGraphOnly}
				runtime, primary, certified := certifiedSnapshotInstallerRuntime(t, receiptConfig)
				dir := filepath.Join(t.TempDir(), "not-created")
				cfg := backup.Config{Enabled: true, Dir: dir, Interval: time.Hour}
				if mismatch == "configuration" {
					cfg.NamespaceFormat = keyspace.Version
				} else {
					primary.WithDataNamespace()
				}
				got, err := NewBackupper(cfg, receiptConfig, runtime, primary, certified, prometheus.NewRegistry(), nil)
				if got != nil || err == nil || !strings.Contains(err.Error(), "namespace format differs") {
					t.Fatalf("mismatched backupper = %v, %v", got, err)
				}
				if _, err := os.Stat(dir); !os.IsNotExist(err) {
					t.Fatalf("namespace rejection created backup directory: %v", err)
				}
			})
		}
	})

	for _, mode := range []ReceiptMode{ReceiptModeGraphOnly, ReceiptModeFresh} {
		t.Run(string(mode), func(t *testing.T) {
			ctx := t.Context()
			cfg := ReceiptConfig{Mode: mode}
			if mode == ReceiptModeFresh {
				cfg = validReceiptProviderConfig(mode)
			}
			dir := t.TempDir()
			bootstrap, err := LoadConfig(envconfig.NewReader([]string{
				"LANTERN_DATA_DIR=" + t.TempDir(), "LANTERN_BACKUP_DIR=" + dir,
				"LANTERN_BACKUP_INSTANCE_ID=owner", "LANTERN_BACKUP_RETAIN=1",
			}))
			if err != nil {
				t.Fatal(err)
			}
			points := bootstrap.Backup
			log := MutationLogConfig{Capacity: 8, SubscriberBuffer: 2}
			replication := ReplicationConfig{NodeID: hlc.NodeID{0x61}, nodeIDExplicit: true}
			rt, closeRuntime, err := NewServingRuntime(cfg, bootstrap.Cache, SearchConfig{}, log, replication, points, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(closeRuntime)
			primary := rt.Executor().WithTombstoneTTL(time.Hour)
			cert, err := NewRuntimeCertified(rt, primary, rt.Replication(), NetConfig{})
			if err != nil {
				t.Fatal(err)
			}
			owner, err := NewBackupper(points, cfg, rt, primary, cert, prometheus.NewRegistry(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if !owner.UsesExecutor(primary) || owner.Production().Config.Enabled {
				t.Fatal("disabled provider owner did not keep the mounted primary")
			}
			security, closeSecurity, err := NewSecurityRuntime(ctx, SecurityConfig{Mode: "off"}, rt)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(closeSecurity)
			manager, err := NewManagedOperationalRuntime(ctx, security, NewOperationalBootstrapConfig(bootstrap))
			if err != nil {
				t.Fatal(err)
			}
			managed, err := NewManagedBackupRuntime(ctx, manager, owner)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := primary.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "data:before-backup"}}); err != nil {
				t.Fatal(err)
			}
			var want dataruntime.TarpBackupWitness
			if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				var err error
				want, err = rt.TarpBackupWitness(view.Snapshot, view.Generation)
				return err
			}); err != nil || want.LocalSeq != 1 || want.ReceiptEpoch != cfg.Epoch {
				t.Fatalf("source cut = %+v, %v", want, err)
			}
			stats, err := owner.BackupNow(ctx)
			if err != nil || stats.Members != 2 || stats.Bytes <= 0 {
				t.Fatalf("private backup: %+v, %v", stats, err)
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 1 || !entries[0].IsDir() || !strings.HasPrefix(entries[0].Name(), "lantern-tarp-") {
				t.Fatalf("private backup points: %v, %v", entries, err)
			}
			point := filepath.Join(dir, entries[0].Name())
			info, err := tarp.VerifyBackup(ctx, filepath.Join(point, "image"))
			if err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(filepath.Join(point, "cut.json"))
			if err != nil {
				t.Fatal(err)
			}
			var cut struct {
				Namespace       string
				DatabaseID      [16]byte
				StorageSequence uint64
				Application     dataruntime.TarpBackupWitness
			}
			if err := json.Unmarshal(raw, &cut); err != nil || cut.Namespace != keyspace.Version ||
				cut.DatabaseID != info.DatabaseID || cut.StorageSequence != info.LastUserSequence || cut.Application != want {
				t.Fatalf("published cut = %+v, want source %+v and native image %+v: %v", cut, want, info, err)
			}
			preview, err := NewManagedBackupPreviewer(managed)(ctx, 1)
			if err != nil || !preview.Complete || preview.ValidBackups != 1 || preview.PruneBackups != 0 {
				t.Fatalf("managed preview = %+v, %v", preview, err)
			}
			if mode == ReceiptModeFresh {
				if _, err := primary.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "data:acknowledged-after-backup"}}); err != nil {
					t.Fatal(err)
				}
				target := filepath.Join(t.TempDir(), "lost")
				if err := backup.RestoreGraphStoreOnStartup(ctx, target, rt.NodeID(), points); err == nil {
					t.Fatal("automatic graph-only discovery accepted a private receipt image")
				}
				cfg.Mode = ReceiptModeRestart
				cache := bootstrap.Cache
				cache.DataDir = target
				_, cleanup, err := NewServingRuntime(cfg, cache, SearchConfig{}, log, replication, points, nil)
				if cleanup != nil {
					cleanup()
				}
				if err == nil {
					t.Fatal("receipt restart accepted a discoverable backup older than an acknowledged write")
				}
				if _, err := os.Lstat(target); !os.IsNotExist(err) {
					t.Fatalf("receipt restart populated the missing target: %v", err)
				}
			}
		})
	}
}

func TestNewBackupperRejectsForeignCertification(t *testing.T) {
	receiptConfig := validReceiptProviderConfig(ReceiptModeFresh)
	runtime, primary, certified := certifiedSnapshotInstallerRuntime(t, receiptConfig)

	foreignConfig := validReceiptProviderConfig(ReceiptModeFresh)
	foreignRuntime, foreignPrimary, _ := certifiedSnapshotInstallerRuntime(t, foreignConfig)
	cfg := backup.Config{
		Enabled: true, Dir: t.TempDir(), Interval: time.Hour,
		Retain: 1, InstanceID: "receipt-owner",
	}
	for _, tc := range []struct {
		name    string
		runtime *dataruntime.ServingRuntime
		primary *dataruntime.Executor
		marker  runtimeCertified
	}{
		{"foreign runtime", foreignRuntime, primary, certified},
		{"foreign primary", runtime, foreignPrimary, certified},
		{"foreign marker", runtime, primary, runtimeCertified{valid: true, runtime: foreignRuntime, primary: foreignPrimary}},
		{"uncertified", runtime, primary, runtimeCertified{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := NewBackupper(
				cfg,
				receiptConfig,
				tc.runtime,
				tc.primary,
				tc.marker,
				prometheus.NewRegistry(),
				nil,
			); got != nil || err == nil {
				t.Fatalf("foreign backupper = %v, %v", got, err)
			}
		})
	}
}
