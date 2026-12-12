package provider

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anaregdesign/lantern/server/decisiontrace"
)

func TestInitializeSecurityWithDataAuthorPreflightsBeforeOpeningOwners(t *testing.T) {
	options := provisioningTestOptions(t)
	env := []string{"LANTERN_AUTH_MODE=oidc", "LANTERN_SECURITY_CONFIG_JSON=" + os.Getenv("LANTERN_SECURITY_CONFIG_JSON")}
	if err := ProvisionSecurity(t.Context(), options, env); err != nil {
		t.Fatal(err)
	}
	root := filepath.Dir(options.OperatorDirectory)
	target, custody := filepath.Join(root, "graph"), filepath.Join(root, "author.json")
	env = append(env, "LANTERN_DATA_DIR="+target, "LANTERN_DATA_AUTHOR_CUSTODY_FILE="+custody,
		"LANTERN_RECEIPT_MODE=restart", "LANTERN_RECEIPT_EPOCH="+strings.Repeat("41", 16),
		"LANTERN_RECEIPT_RETENTION=1h", "LANTERN_RECEIPT_MAX_BYTES=1048576", "LANTERN_RECEIPT_MAX_ENTRIES=16")
	cfg, err := LoadSecurityConfig(env)
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := prepareSecurityReceiptAuthor(cfg)
	if err != nil || prepared.target != target || prepared.custody != custody ||
		prepared.identity.Domain != cfg.ProvisionedPeer.Identity.ExpectedDomain.Digest() ||
		prepared.identity.Member == [16]byte{} || prepared.identity.Key == [32]byte{} ||
		prepared.policy.MaxEntries != 16 || prepared.policy.MaxBytes != 1048576 || !prepared.policy.ClockHighWater.IsZero() {
		t.Fatal("preflight did not resolve the exact passive author inputs", prepared, err)
	}
	assertRefused := func(t *testing.T, changed SecurityConfig) {
		t.Helper()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if counts, err := InitializeSecurityWithDataAuthor(ctx, changed); err == nil || errors.Is(err, context.Canceled) ||
			counts != (decisiontrace.AcquisitionCounts{}) {
			t.Fatal("invalid preparation was not refused before acquisition", counts, err)
		}
		for _, path := range []string{target, custody, cfg.StateDirectory, cfg.ProvisionedPeer.Identity.StateFile} {
			if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("refused preparation created state", path, err)
			}
		}
	}
	for _, override := range []string{
		"LANTERN_RECEIPT_MODE=fresh",
		"LANTERN_DATA_DIR=relative",
		"LANTERN_DATA_AUTHOR_CUSTODY_FILE=" + filepath.Join(cfg.PersistenceRoot, "author.json"),
		"LANTERN_DATA_AUTHOR_GENESIS_ROSTER_FILE=" + filepath.Join(root, "roster.json"),
		"LANTERN_RECEIPT_MAX_BYTES=bad",
		"LANTERN_NODE_ID=" + strings.Repeat("55", 16),
		"LANTERN_BACKUP_RESTORE_REQUIRED=true",
	} {
		name, _, _ := strings.Cut(override, "=")
		t.Run(name, func(t *testing.T) {
			// The captured environment keeps the first occurrence of each setting.
			changed, err := LoadSecurityConfig(append([]string{override}, env...))
			if err != nil {
				t.Fatal(err)
			}
			assertRefused(t, changed)
		})
	}
	t.Run("wrong workload key", func(t *testing.T) {
		wrong, _ := securityKeyFixture(t, t.TempDir())
		raw, err := os.ReadFile(wrong)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfg.ProvisionedPeer.Identity.KeyFile, raw, 0600); err != nil {
			t.Fatal(err)
		}
		assertRefused(t, cfg)
	})
}
