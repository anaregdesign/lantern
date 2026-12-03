package graphcache

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestPrivateStartupEdgeFloorCensusAndExpiryBeforeHydration(t *testing.T) {
	for _, tc := range []struct {
		name                string
		omitDeadlines       bool
		driftBeforeRecovery bool
		driftAfterRecovery  bool
		unrelatedGraphDrift bool
	}{
		{name: "exact compatibility recovery"},
		{name: "compatibility same-count durable drift", driftBeforeRecovery: true},
		{name: "exact recovery without a D4 heap", omitDeadlines: true},
		{name: "same-count durable drift before heap-free recovery", omitDeadlines: true, driftBeforeRecovery: true},
		{name: "same-count D4 drift at certification", omitDeadlines: true, driftAfterRecovery: true},
		{name: "unchanged Edge witness on another selected cut", omitDeadlines: true, unrelatedGraphDrift: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
			if err != nil {
				t.Fatal(err)
			}
			at := time.Unix(100, 0).UTC()
			later := at.Add(time.Hour)
			stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
			key := func(head string) graphstore.EdgeKey[string] {
				return graphstore.EdgeKey[string]{Tail: "tail", Head: head}
			}
			floor := func(kind graphstore.FloorKind, head string) graphstore.FloorKey[string] {
				return graphstore.FloorKey[string]{Kind: kind, Tail: "tail", Head: head}
			}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				return errors.Join(
					putTestResetEdge(rows, w, gen, key("retire"), graphstore.Edge{HLC: stamp(5)}, graphstore.Source{HLC: stamp(5), Weight: 1, Expiration: at}),
					putTestResetEdge(rows, w, gen, key("live"), graphstore.Edge{HLC: stamp(4)}, graphstore.Source{HLC: stamp(4), Weight: 1}),
					putTestResetEdge(rows, w, gen, key("zero"), graphstore.Edge{}, graphstore.Source{Weight: 1}),
					putTestResetEdge(rows, w, gen, key("zero retired"), graphstore.Edge{}, graphstore.Source{Weight: 1, Expiration: at}),
					rows.PutFloor(w, gen, floor(graphstore.EdgeBarrier, "retire"), graphstore.Floor{HLC: stamp(2)}),
					rows.PutFloor(w, gen, floor(graphstore.EdgeBarrier, "barrier only"), graphstore.Floor{HLC: stamp(2)}),
					rows.PutFloor(w, gen, floor(graphstore.EdgeTombstone, "retire"), graphstore.Floor{HLC: stamp(1), Expiration: later}),
					rows.PutFloor(w, gen, floor(graphstore.EdgeTombstone, "elapsed only"), graphstore.Floor{HLC: stamp(3), Expiration: at}),
					rows.MarkSourceOrder(w, gen),
				)
			}); err != nil {
				t.Fatal(err)
			}
			if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
				t.Fatal(err)
			}
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			graph := NewGraphCacheWithStaging[string, string](time.Hour)
			graph.applicationClock = func() time.Time { return at }
			restore := graph.RestoreStorageForServing
			if tc.omitDeadlines {
				restore = func(ctx context.Context, rows *graphstore.Rows[string, string], view *graphstore.ReadView) error {
					return graph.restoreActiveStorage(ctx, rows, view, restoreStorageSparseStartup|restoreStorageOmitEdgeDeadlinesStartup)
				}
			}
			if err := restore(ctx, rows, old); err != nil {
				t.Fatal(err)
			}
			if graph.storage.startupEdgeFloors == nil || graph.edgeCausalBarriers != nil || graph.edgeTombstoneDeadlines.Len() != 0 ||
				!graph.storage.recoveryExpired {
				t.Fatal("private validation hydrated settled Edge floors or lost startup expiry")
			}
			wantedBytes := edgeTombstoneEstimatedBytes(key("retire"))
			for _, head := range []string{"live", "retire", "barrier only"} {
				wantedBytes += causalEdgeEstimatedBytes(key(head))
			}
			stats := graph.CausalMetadataStats()
			if stats.EdgeEntries != 3 || stats.EdgeEstimatedBytes != wantedBytes || !stats.OldestEdgeRetentionDeadline.Equal(later) {
				t.Fatalf("normalized startup census = %+v", stats)
			}
			if err := graph.CertifyStorageEdgeTombstones(ctx); !errors.Is(err, graphstore.ErrGenerationChanged) {
				t.Fatalf("uncompleted startup certification = %v", err)
			}
			if tc.driftBeforeRecovery {
				if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
					return rows.PutFloor(w, gen, floor(graphstore.EdgeBarrier, "barrier only"), graphstore.Floor{HLC: stamp(6)})
				}); err != nil {
					t.Fatal(err)
				}
				if err := graph.CompleteStorageRecovery(ctx); !errors.Is(err, graphstore.ErrInvalidRow) || graph.StorageError() == nil ||
					graph.edgeCausalBarriers != nil || graph.edgeTombstoneDeadlines.Len() != 0 {
					t.Fatalf("drifted private recovery reached handoff: %v", err)
				}
				return
			}
			if err := graph.CompleteStorageRecovery(ctx); err != nil {
				t.Fatal(err)
			}
			assertHeapAbsent := func() {
				t.Helper()
				heap := graph.edgeTombstoneDeadlines
				if cap(heap.entries) != 0 || heap.positions != nil || heap.peak != 0 {
					t.Fatal("private recovery allocated a settled Edge deadline entry")
				}
			}
			if graph.edgeCausalBarriers[key("retire")] != stamp(5) || graph.edgeCausalBarriers[key("barrier only")] != stamp(2) {
				t.Fatal("completed startup lost the normalized D3 compatibility rows")
			}
			if tc.omitDeadlines {
				assertHeapAbsent()
				if graph.storage.startupEdgeFloors == nil || graph.storage.startupEdgeFloors.handoff == nil || graph.appliedEdgeTombstoneWitness().Certified() || graph.storage.omitsSettledEdgeTombstoneDeadlines {
					t.Fatal("completed startup granted an Edge witness before certification")
				}
			} else if graph.storage.startupEdgeFloors != nil || graph.edgeTombstoneDeadlines.Len() != 1 {
				t.Fatal("default startup did not install the normalized compatibility rows")
			}
			if got := graph.CausalMetadataStats(); got != stats {
				t.Fatalf("private handoff changed Edge accounting: %+v, want %+v", got, stats)
			}
			if tc.driftAfterRecovery || tc.unrelatedGraphDrift {
				before := graph.storage.startupEdgeFloors.witness
				if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
					if tc.unrelatedGraphDrift {
						return rows.PutVertex(w, gen, "later", graphstore.Vertex[string]{Value: "selected after private recovery"})
					}
					return rows.PutFloor(w, gen, floor(graphstore.EdgeTombstone, "retire"), graphstore.Floor{HLC: stamp(6), Expiration: later})
				}); err != nil {
					t.Fatal(err)
				}
				if err := db.WithReadView(func(view *graphstore.ReadView) error {
					got, err := view.EdgeTombstoneWitness(ctx)
					if (got == before) != tc.unrelatedGraphDrift {
						t.Errorf("fixture witness changed = %t, want %t", got != before, !tc.unrelatedGraphDrift)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if err := graph.CertifyStorageEdgeTombstones(ctx); !errors.Is(err, graphstore.ErrInvalidRow) || graph.appliedEdgeTombstoneWitness().Certified() || graph.storage.omitsSettledEdgeTombstoneDeadlines {
					t.Fatalf("a different cut received the private Edge witness: %v", err)
				}
				assertHeapAbsent()
				return
			}
			if tc.omitDeadlines {
				// An unrelated staging generation can be allocated and
				// reclaimed before the runtime admits Graph writes.
				stage, err := db.BeginGeneration()
				if err != nil {
					t.Fatal(err)
				}
				stage.Abort()
				if err := db.Reclaim(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
				t.Fatal(err)
			}
			if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
				t.Fatal(err)
			}
			if graph.storage.startupEdgeFloors != nil || !graph.appliedEdgeTombstoneWitness().Certified() || graph.storage.omitsSettledEdgeTombstoneDeadlines != tc.omitDeadlines {
				t.Fatal("certification did not install the applied witness and release the private proof")
			}
			if tc.omitDeadlines {
				assertHeapAbsent()
			}
			if got := graph.CausalMetadataStats(); got != stats {
				t.Fatalf("handoff changed private Edge accounting: %+v, want %+v", got, stats)
			}
			if got, err := old.EdgeFloorCensus(ctx); err != nil || got != (graphstore.EdgeFloorCensus{Barriers: 2, Tombstones: 2, OldestDeadline: at}) {
				t.Fatalf("old pin changed across startup expiry: %+v/%v", got, err)
			}
			if got, err := rows.ReadEdgeCausalFloors(ctx, old.Rows(), key("retire")); err != nil || got.Barrier != stamp(2) {
				t.Fatalf("old pin lost the original D3: %+v/%v", got, err)
			}
		})
	}
}

func TestPrivateStartupEdgeDeadlineOmissionRequiresCertifiedInput(t *testing.T) {
	for _, tc := range []struct {
		name       string
		edgeFloors bool
	}{
		{name: "missing Edge witness"},
		{name: "missing Source order", edgeFloors: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
			if err != nil {
				t.Fatal(err)
			}
			if tc.edgeFloors {
				err = db.EnsureTombstoneDeadlines(ctx)
			} else {
				err = db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error { return rows.MarkSourceOrder(w, gen) })
			}
			if err != nil {
				t.Fatal(err)
			}
			graph := NewGraphCacheWithStaging[string, string](time.Hour)
			err = db.WithReadView(func(view *graphstore.ReadView) error {
				return graph.restoreActiveStorage(ctx, rows, view, restoreStorageStartup|restoreStorageOmitEdgeDeadlinesStartup)
			})
			if !errors.Is(err, graphstore.ErrInvalidRow) || graph.appliedEdgeTombstoneWitness().Certified() || graph.edgeTombstoneDeadlines.positions != nil {
				t.Fatalf("uncertified private recovery selected a deadline owner: %v", err)
			}
		})
	}
}
