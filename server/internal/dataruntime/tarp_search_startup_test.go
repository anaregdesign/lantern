package dataruntime

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/search"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/query"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestTarpSearchStartupReopensSelectedBaseAndReplaysAcceptedSuffix(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	graphDir, indexDir := filepath.Join(dir, "graph"), filepath.Join(dir, "search")
	runtime, executor := openTarpTestRuntime(t, graphDir, 16)
	derived, err := tarpstorage.OpenSearch(context.Background(), indexDir, tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = derived.Close() })
	plan := tarpSearchStartup{
		corpus: "test", fingerprint: "test search projection/v1",
		project:        func(_ string, v *pb.Vertex) search.Document { return search.Text(v.GetString_()) },
		analyzer:       search.NewScriptAwareAnalyzer(),
		maxChangeBytes: 1 << 20, maxChangeKeys: 64,
	}
	baseID, err := runtime.tarp.openDiskSearch(ctx, derived, plan)
	if err != nil || baseID != 1 {
		t.Fatalf("empty authoritative graph did not select a base: %d, %v", baseID, err)
	}
	if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
		Key: "after-base", Value: &pb.Vertex_String_{String_: "retained"},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	if err := derived.Close(); err != nil {
		t.Fatal(err)
	}
	runtime, executor = openTarpTestRuntime(t, graphDir, 16)
	after, err := tarpstorage.OpenExistingSearch(ctx, indexDir, tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = after.Close() })
	reused, err := runtime.tarp.openDiskSearch(ctx, after, plan)
	if err != nil || reused != baseID {
		t.Fatalf("did not reuse the authoritative base: %d, %v", reused, err)
	}
	got, err := (searchReader{service: executor}).Capture(ctx, query.Spec{
		Query: "retained", Limit: 5, FullVertex: true,
	})
	if err != nil || got.BackendError != nil || len(got.Hits) != 1 ||
		got.Hits[0].GetKey() != "after-base" || got.Hits[0].GetVertex().GetString_() != "retained" {
		t.Fatalf("reopen lost accepted Search postimage: %+v, %v", got, err)
	}
}

func TestTarpSearchEmptyStartupDefersAbandonedAllocation(t *testing.T) {
	ctx := t.Context()
	runtime, _ := openTarpTestRuntime(t, t.TempDir(), 16)
	derived, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), tarp.Options{ValueCacheBudgetBytes: 128 << 10})
	if err != nil {
		t.Fatal(err)
	}
	defer derived.Close()
	abandoned, err := reserveTarpSearchBase(ctx, derived, 0)
	if err != nil {
		t.Fatal(err)
	}
	config := tarpSearchStartup{
		corpus: "test", fingerprint: "empty-startup/v1", lazyBoot: true,
		project:        func(_ string, v *pb.Vertex) search.Document { return search.Text(v.GetString_()) },
		analyzer:       search.NewScriptAwareAnalyzer(),
		maxChangeBytes: 1 << 20, maxChangeKeys: 64,
	}
	if id, err := runtime.tarp.openDiskSearch(ctx, derived, config); id != 0 || !errors.Is(err, search.ErrIndexIncomplete) {
		t.Fatalf("empty startup bypassed deferred cleanup: %d, %v", id, err)
	}
	counter, err := derived.GetContext(ctx, []byte(diskSearchBaseCounter))
	if err != nil || len(counter) != 8 || binary.BigEndian.Uint64(counter) != abandoned {
		t.Fatalf("empty startup changed the durable allocator: %x, %v", counter, err)
	}
	key := []byte(diskSearchBaseCounter)
	if err := derived.Put(key, make([]byte, 64<<10)); err != nil {
		t.Fatal(err)
	}
	before := derived.Stats()
	if id, err := runtime.tarp.openDiskSearch(ctx, derived, config); id != 0 || !errors.Is(err, errTarpSearchCut) {
		t.Errorf("lazy startup mistook a malformed counter for an allocation: %d, %v", id, err)
	}
	if id, err := reserveTarpSearchBase(ctx, derived, 0); id != 0 || !errors.Is(err, errTarpSearchCut) {
		t.Errorf("allocator accepted a malformed counter: %d, %v", id, err)
	}
	after := derived.Stats()
	if after.WriteCommits != before.WriteCommits {
		t.Fatal("malformed counter changed the sidecar")
	}
	if err := derived.Put(key, counter); err != nil {
		t.Fatal(err)
	}
	if id, err := reserveTarpSearchBase(ctx, derived, abandoned+1); err != nil || id != abandoned+2 {
		t.Fatalf("same allocator retry overwrote the selected ID: %d, %v", id, err)
	}
}

func TestTarpSearchLazyStartupProbesFirstVerifiedDocument(t *testing.T) {
	for _, tc := range []struct {
		name      string
		expired   bool
		bodyBytes int
	}{
		{name: "empty"},
		{name: "expired but retained", expired: true, bodyBytes: 1},
		{name: "wide Binary", bodyBytes: 7 << 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			runtime, executor := openTarpTestRuntime(t, t.TempDir(), 16)
			graph := runtime.GraphStore()
			derived, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), searchStorageOptions(t))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = derived.Close() })
			const key = "docs:first"
			if tc.bodyBytes != 0 {
				vertex := &pb.Vertex{Key: key, Value: &pb.Vertex_Bytes{Bytes: make([]byte, tc.bodyBytes)}}
				if tc.expired {
					deadline := time.Unix(1, 0).UTC()
					vertex.Expiration = timestamppb.New(deadline)
					rows, err := diskRows()
					if err != nil {
						t.Fatal(err)
					}
					if err := graph.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
						return rows.PutVertex(w, gen, key, graphstore.Vertex[*pb.Vertex]{Value: vertex, Expiration: deadline})
					}); err != nil {
						t.Fatal(err)
					}
				} else if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: vertex}); err != nil {
					t.Fatal(err)
				}
			}
			old, err := graph.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			var projected int
			config := tarpSearchStartup{
				corpus: "test", fingerprint: "lazy-probe/v1", lazyBoot: true,
				project: func(k string, v *pb.Vertex) search.Document {
					projected++
					if k != key || len(v.GetBytes()) != tc.bodyBytes || graph.StorageObservation().GraphReadViews != 2 {
						t.Fatal("startup did not project the verified first row on its own Graph cut")
					}
					return search.Text("alpha beta")
				},
				analyzer: search.NewScriptAwareAnalyzer(), options: []search.IndexOption{search.WithPositions()},
				maxChangeBytes: 1 << 20, maxChangeKeys: 64,
			}
			id, err := runtime.tarp.openDiskSearch(ctx, derived, config)
			if tc.bodyBytes != 0 {
				if id != 0 || !errors.Is(err, search.ErrIndexIncomplete) || projected != 1 || derived.Stats().WriteCommits != 0 {
					t.Fatalf("lazy boot did not defer the nonempty cut: %d, projected=%d, %v", id, projected, err)
				}
				if pins := graph.StorageObservation().GraphReadViews; pins != 1 {
					t.Fatalf("the rejected probe retained %d cuts, want only the old pin", pins)
				}
				config.lazyBoot = false
				id, err = runtime.tarp.openDiskSearch(ctx, derived, config)
			}
			if err != nil || id != 1 || graph.StorageObservation().GraphReadViews != 1 {
				t.Fatalf("startup did not build one base and release its own pin: %d, %v", id, err)
			}
			index := runtime.tarp.diskSearch.base.Load()
			hits, _, err := index.Search(ctx, "alpha beta", 1, nil, search.MatchOptions{}, true, search.Budget{})
			wantHit := tc.bodyBytes != 0 && !tc.expired
			if err != nil || wantHit && (len(hits) != 1 || hits[0].ID != key) || !wantHit && len(hits) != 0 {
				t.Fatalf("lazy boot changed the indexed live corpus: %v, %v", hits, err)
			}
			if _, err := readTarpSearchBaseRef(ctx, old); !errors.Is(err, tarp.ErrNotFound) {
				t.Fatalf("startup changed the older pinned selector: %v", err)
			}
		})
	}
}

func TestReserveTarpSearchBaseSkipsOnlyTheSelectedIDAndNeverWraps(t *testing.T) {
	ctx := t.Context()
	derived, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = derived.Close() })
	key := []byte(diskSearchBaseCounter)
	for _, tc := range []struct {
		name                    string
		counter, selected, want uint64
	}{
		{"collision", 0, 1, 2},
		{"selected above next", 0, math.MaxUint64, 1},
		{"selected below next", 7, 7, 8},
		{"last available", math.MaxUint64 - 1, 1, math.MaxUint64},
		{"last selected", math.MaxUint64 - 1, math.MaxUint64, 0},
		{"exhausted", math.MaxUint64, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := derived.Put(key, binary.BigEndian.AppendUint64(nil, tc.counter)); err != nil {
				t.Fatal(err)
			}
			id, err := reserveTarpSearchBase(ctx, derived, tc.selected)
			if tc.want == 0 {
				if id != 0 || !errors.Is(err, errTarpSearchCut) {
					t.Fatalf("exhausted allocation = %d, %v", id, err)
				}
			} else if id != tc.want || err != nil {
				t.Fatalf("allocated %d, %v; want %d", id, err, tc.want)
			}
			stored, err := derived.GetContext(ctx, key)
			if err != nil || len(stored) != 8 || binary.BigEndian.Uint64(stored) != max(tc.counter, tc.want) {
				t.Fatalf("stored counter = %x, %v", stored, err)
			}
		})
	}
}
