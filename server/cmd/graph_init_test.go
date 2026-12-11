package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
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
