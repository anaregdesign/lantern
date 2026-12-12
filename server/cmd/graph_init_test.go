package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
)

func TestInitGraphStorePublishesNewOriginOnce(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "graph")
	if err := initGraphStore(t.Context(), []string{"--target", dir}, io.Discard, []string{
		"LANTERN_NODE_ID=07070707070707070707070707070707",
	}); err != nil {
		t.Fatal(err)
	}
	graph, err := graphstore.OpenExisting(t.Context(), dir, hlc.NodeID{})
	if err != nil {
		t.Fatal(err)
	}
	node := graph.NodeID()
	if err := graph.Close(); err != nil {
		t.Fatal(err)
	}
	if node == (hlc.NodeID{}) || node == (hlc.NodeID{7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7}) {
		t.Fatalf("initialization reused the configured Origin: %x", node)
	}
	if err := initGraphStore(t.Context(), []string{"--target", dir}, io.Discard, nil); !errors.Is(err, os.ErrExist) {
		t.Fatalf("initialization over existing storage returned %v", err)
	}
	graph, err = graphstore.OpenExisting(t.Context(), dir, node)
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestInitGraphStoreRefusesNativePeerProfiles(t *testing.T) {
	for _, env := range [][]string{{"LANTERN_PEER_LISTEN_ADDR=127.0.0.1:6381"}, {"LANTERN_AUTH_MODE=oidc"}} {
		dir := filepath.Join(t.TempDir(), "graph")
		err := initGraphStore(t.Context(), []string{"--target", dir}, io.Discard, env)
		if err == nil || !strings.Contains(err.Error(), "data-author init") {
			t.Fatalf("native peer initialization did not require author enrollment: %v", err)
		}
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("refusal created standalone state in a peer profile: %v", err)
		}
	}
}
