package main

import (
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"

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
