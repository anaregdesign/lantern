package dataruntime

import (
	"errors"
	"testing"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

func TestSnapshotProjectionSelectionBindsReservedGeneration(t *testing.T) {
	ctx := t.Context()
	open := func() *ServingRuntime {
		t.Helper()
		graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0)
		runtime, err := OpenGraphDatabase(ctx, t.TempDir(), hlc.NodeID{1}, graph, mutationlog.Options{Capacity: 4}, "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := runtime.Close(); err != nil {
				t.Error(err)
			}
		})
		return runtime
	}
	reserve := func(runtime *ServingRuntime) *graphstore.Generation {
		t.Helper()
		target, err := runtime.GraphStore().BeginGeneration()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(target.Abort)
		return target
	}

	owner, foreign := open(), open()
	var active uint64
	if err := owner.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		active = view.Generation
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	target, foreignTarget := reserve(owner), reserve(foreign)
	if target.ID() != foreignTarget.ID() {
		t.Fatal("test requires two databases with the same staging identifier")
	}
	selection := snapshotProjectionSelection{method: snapshotProjectionLiveReplay}
	selection.bind(target, active)
	if stage, err := selection.begin(t.Context(), owner); stage != nil || err != nil || !selection.matchesCuts(active, target.ID()) {
		t.Fatalf("matching reservation: stage=%v error=%v", stage, err)
	}
	if stage, err := selection.begin(t.Context(), foreign); stage != nil || !errors.Is(err, graphstore.ErrGenerationChanged) {
		t.Fatalf("foreign database with the same generation ID: stage=%v error=%v", stage, err)
	}

	target.Abort()
	later := reserve(owner)
	if selection.matchesCuts(active, later.ID()) || selection.matchesCuts(active+1, target.ID()) {
		t.Fatal("selection accepted a different staged or active generation")
	}
}
