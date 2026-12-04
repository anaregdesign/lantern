package dataruntime

import (
	"encoding/binary"
	"errors"
	"math"
	"path/filepath"
	"testing"

	"github.com/anaregdesign/lantern/core/search"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/query"
	"github.com/anaregdesign/tarp"
)

func TestTarpSearchStartupReopensSelectedBaseAndReplaysAcceptedSuffix(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	graphDir, indexDir := filepath.Join(dir, "graph"), filepath.Join(dir, "search")
	runtime, executor := openTarpTestRuntime(t, graphDir, 16)
	derived, err := tarp.Open(indexDir, tarp.Options{})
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
	after, err := tarp.OpenExisting(ctx, indexDir, tarp.Options{})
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
	derived, err := tarp.Open(t.TempDir(), tarp.Options{})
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
}

func TestReserveTarpSearchBaseSkipsOnlyTheSelectedIDAndNeverWraps(t *testing.T) {
	ctx := t.Context()
	derived, err := tarp.Open(t.TempDir(), tarp.Options{})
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
