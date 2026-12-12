package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	"github.com/anaregdesign/lantern/server/backup"
	"github.com/anaregdesign/lantern/server/provider"
	"github.com/anaregdesign/tarp"
)

func TestRestoreGraphStoreRejectsInvalidTarpBudget(t *testing.T) {
	root := t.TempDir()
	args := []string{"--source", filepath.Join(root, "source"), "--target", filepath.Join(root, "target"),
		"--instance", "source", "--node-id", strings.Repeat("02", 16), "--cut-sha256", strings.Repeat("01", 32)}
	key := "LANTERN_GRAPH_TARP_VALUE_CACHE_BUDGET_BYTES"
	if err := restoreGraphStore(t.Context(), args, io.Discard, []string{key + "=1024"}); !errors.Is(err, tarp.ErrInvalidOptions) {
		t.Fatalf("restore-graph-store ignored undersized Graph budget: %v", err)
	}
	if err := restoreGraphStore(t.Context(), args, io.Discard, []string{key + "=invalid"}); err == nil || !strings.Contains(err.Error(), key) {
		t.Fatalf("restore-graph-store ignored malformed Graph budget: %v", err)
	}
}

func TestRestoreGraphStoreRejectsMalformedVolumeBudget(t *testing.T) {
	root := t.TempDir()
	args := []string{"--source", filepath.Join(root, "source"), "--target", filepath.Join(root, "target"),
		"--instance", "source", "--node-id", strings.Repeat("02", 16), "--cut-sha256", strings.Repeat("01", 32)}
	const key = "LANTERN_STORAGE_VOLUME_BUDGET_BYTES"
	if err := restoreGraphStore(t.Context(), args, io.Discard, []string{key + "=invalid"}); err == nil || !strings.Contains(err.Error(), key) {
		t.Fatalf("restore-graph-store ignored malformed volume budget: %v", err)
	}
}

func TestRestoreGraphStoreAdmitsDestinationWorkspace(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	graph := filepath.Join(root, "graph")
	points := filepath.Join(root, "points")
	config, err := provider.NewConfig([]string{
		"LANTERN_AUTH_MODE=off",
		"LANTERN_DATA_DIR=" + graph,
		"LANTERN_BACKUP_ENABLED=true",
		"LANTERN_BACKUP_DIR=" + points,
		"LANTERN_BACKUP_INSTANCE_ID=source",
	})
	if err != nil {
		t.Fatal(err)
	}
	runtime, stop, err := provider.NewServingRuntime(config.Receipts, provider.NewCacheConfig(config),
		config.Search, config.MutationLog, config.Replication, config.Backup, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	node := runtime.GraphStore().NodeID()
	stats, err := backup.NewGraphStore(runtime, config.Backup, nil, nil).BackupNow(ctx)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(points)
	if err != nil || len(entries) != 1 || !entries[0].IsDir() {
		t.Fatalf("published recovery point %d, dir entries %v: %v", stats.PointID, entries, err)
	}
	source := filepath.Join(points, entries[0].Name())
	cutPath := filepath.Join(source, "cut.json")
	witness, err := os.ReadFile(cutPath)
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "restored")
	args := []string{"--source", source, "--target", target, "--instance", config.Backup.InstanceID,
		"--node-id", hex.EncodeToString(node[:]), "--cut-sha256", fmt.Sprintf("%x", sha256.Sum256(witness))}
	var out strings.Builder
	const key = "LANTERN_STORAGE_VOLUME_BUDGET_BYTES"
	if err := restoreGraphStore(ctx, args, &out, []string{key + "=1"}); !errors.Is(err, scratch.ErrVolumeBudget) || out.Len() != 0 {
		t.Fatalf("oversized restore image: output %q, error %v", out.String(), err)
	}
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused restore created the target: %v", err)
	}
	if err := restoreGraphStore(ctx, args, &out, []string{key + "=67108864"}); err != nil {
		t.Fatal(err)
	}
	restored, err := graphstore.OpenExisting(ctx, target, node)
	if err != nil {
		t.Fatal(err)
	}
	if err := restored.Close(); err != nil {
		t.Fatal(err)
	}
}
