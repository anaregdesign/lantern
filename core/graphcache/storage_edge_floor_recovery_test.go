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

func TestFreshGraphOnlyCertifiesEdgeFloorsAfterApplicationInitialization(t *testing.T) {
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
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	graph := NewGraphCacheWithStaging[string, string](time.Hour)
	if err := graph.RestoreGraphOnlyStorageWithConnectedOmission(ctx, rows, old); err != nil {
		t.Fatal(err)
	}
	if err := graph.CertifyStorageEdgeTombstones(ctx); !errors.Is(err, graphstore.ErrGenerationChanged) {
		t.Fatalf("certification before application initialization: %v", err)
	}
	if err := db.WithReadView(func(active *graphstore.ReadView) error {
		order, err := rows.Recovery(active.Rows()).HasSourceOrder()
		if err == nil && (active.Revision != 0 || order) {
			t.Fatal("early certification changed the uninitialized cut")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Update(func(gen uint64, _ *tarp.Snapshot, batch *tarp.WriteBatch) error {
		batch.Put(append(graphstore.ServicePrefix(gen), 0xf0), []byte("initialized"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	if !graph.storage.omitsSettledEdgeTombstoneDeadlines || !graph.appliedEdgeTombstoneWitness().Certified() ||
		graph.edgeTombstoneDeadlines.positions != nil || !graph.storage.omitsSettledEdgeBarriers ||
		!graph.storage.readsSettledEdgeBarrierPoints || graph.edgeCausalBarriers != nil {
		t.Fatal("fresh GraphOnly certification did not elect durable D3 and D4")
	}
	if order, err := rows.Recovery(old.Rows()).HasSourceOrder(); err != nil || order {
		t.Fatalf("fresh certification changed the old pin's order marker: %t/%v", order, err)
	}
	if err := db.WithReadView(func(active *graphstore.ReadView) error {
		order, err := rows.Recovery(active.Rows()).HasSourceOrder()
		if err == nil && !order {
			t.Fatal("certified fresh cut has no Source order marker")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestPrivateStartupCertifiesSettledEdgeBarriersWithoutMap(t *testing.T) {
	for _, tc := range []struct {
		name               string
		omitDeadlines      bool
		normalizesSource   bool
		normalizesD4       bool
		normalizesVertex   bool
		missingSourceOrder bool
		missingFloorMarker bool
		driftBeforeHandoff bool
		driftAfterHandoff  bool
	}{
		{name: "certified D3 with compatible D4"},
		{name: "certified D3 and D4", omitDeadlines: true},
		{name: "terminal Source synthesizes durable D3", normalizesSource: true},
		{name: "Vertex, Source and D4 share the normalized cut", normalizesVertex: true, normalizesSource: true, normalizesD4: true, omitDeadlines: true},
		{name: "unordered original retains D3 map", missingSourceOrder: true},
		{name: "unmarked original retains D3 map", missingFloorMarker: true},
		{name: "Graph drift before handoff", driftBeforeHandoff: true},
		{name: "Graph drift before the first expiry writer", driftBeforeHandoff: true, normalizesSource: true},
		{name: "D3 drift after handoff", driftAfterHandoff: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			at := time.Unix(2000, 0).UTC()
			stamp := func(wall int64) hlc.Timestamp { return hlc.Timestamp{WallNs: wall} }
			stable := EdgeKey[string]{Tail: "tail", Head: "stable"}
			retiring := graphstore.EdgeKey[string]{Tail: "tail", Head: "elapsed"}
			barrier := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: stable.Tail, Head: stable.Head}
			tombstone := graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: stable.Tail, Head: stable.Head}
			deadline := at.Add(time.Hour)
			if tc.normalizesD4 {
				deadline = at
			}
			rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			seed, err := graphstore.Open(ctx, dir, hlc.NodeID{1})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = seed.Close() })
			if err := seed.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				if !tc.missingSourceOrder {
					if err := rows.MarkSourceOrder(w, gen); err != nil {
						return err
					}
				}
				if tc.normalizesSource {
					if err := putTestResetEdge(rows, w, gen, retiring, graphstore.Edge{HLC: stamp(7)},
						graphstore.Source{HLC: stamp(7), Weight: 1, Expiration: at}); err != nil {
						return err
					}
				}
				if tc.normalizesVertex {
					if err := rows.PutVertex(w, gen, "expired vertex", graphstore.Vertex[string]{Expiration: at, HLC: stamp(2)}); err != nil {
						return err
					}
				}
				return errors.Join(rows.PutFloor(w, gen, barrier, graphstore.Floor{HLC: stamp(10)}),
					rows.PutFloor(w, gen, tombstone, graphstore.Floor{HLC: stamp(2), Expiration: deadline}))
			}); err != nil {
				t.Fatal(err)
			}
			if !tc.missingFloorMarker {
				if err := seed.EnsureTombstoneDeadlines(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if err := seed.Close(); err != nil {
				t.Fatal(err)
			}
			db, err := graphstore.Open(ctx, dir, hlc.NodeID{1})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			original, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = original.Close() })
			graph := NewGraphCacheWithStaging[string, string](time.Hour)
			graph.applicationClock = func() time.Time { return at }
			mode := restoreStorageSparseStartup | restoreStorageOmitEdgeBarriersStartup
			if tc.omitDeadlines {
				mode |= restoreStorageOmitEdgeDeadlinesStartup
			}
			if err := graph.restoreActiveStorage(ctx, rows, original, mode); err != nil {
				t.Fatal(err)
			}
			wantOmitBarriers := !tc.missingSourceOrder && !tc.missingFloorMarker
			if wantOmitBarriers && graph.edgeCausalBarriers != nil {
				t.Fatal("private scan allocated the settled D3 map")
			}
			if graph.storage.readsSettledEdgeBarrierPoints || graph.storage.omitsSettledEdgeBarriers || graph.appliedEdgeTombstoneWitness().Certified() {
				t.Fatal("private validation preempted the certified handoff")
			}
			if wantOmitBarriers {
				if err := graph.CertifyStorageEdgeTombstones(ctx); !errors.Is(err, graphstore.ErrGenerationChanged) {
					t.Fatalf("uncompleted D3 omission was certified: %v", err)
				}
			}
			if tc.driftBeforeHandoff {
				if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
					return rows.PutVertex(w, gen, "new", graphstore.Vertex[string]{Value: "other Graph revision"})
				}); err != nil {
					t.Fatal(err)
				}
				if err := graph.CompleteStorageRecovery(ctx); !errors.Is(err, graphstore.ErrInvalidRow) || graph.edgeCausalBarriers != nil {
					t.Fatalf("a different Graph revision received the map-free handoff: %v", err)
				}
				if tc.normalizesSource {
					err := db.WithReadView(func(view *graphstore.ReadView) error {
						_, found, err := rows.GetSource(view.Snapshot, view.Generation, retiring, graphstore.SourceID{})
						if err != nil || !found {
							t.Fatalf("drift refusal allowed a Source expiry write: %t/%v", found, err)
						}
						return err
					})
					if err != nil {
						t.Fatal(err)
					}
				}
				return
			}
			if err := graph.CompleteStorageRecovery(ctx); err != nil {
				t.Fatal(err)
			}
			if wantOmitBarriers && (graph.edgeCausalBarriers != nil || graph.storage.startupEdgeFloors == nil || graph.storage.startupEdgeFloors.handoff == nil) {
				t.Fatal("completing the exact cut lost map-free handoff")
			}
			if tc.driftAfterHandoff {
				if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
					return rows.PutFloor(w, gen, barrier, graphstore.Floor{HLC: stamp(11)})
				}); err != nil {
					t.Fatal(err)
				}
				if err := graph.CertifyStorageEdgeTombstones(ctx); !errors.Is(err, graphstore.ErrInvalidRow) || graph.storage.readsSettledEdgeBarrierPoints || graph.appliedEdgeTombstoneWitness().Certified() {
					t.Fatalf("same-count replacement received the old D3 handoff: %v", err)
				}
				return
			}
			if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
				t.Fatal(err)
			}
			if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
				t.Fatal(err)
			}
			if graph.storage.omitsSettledEdgeBarriers != wantOmitBarriers || graph.storage.readsSettledEdgeBarrierPoints != wantOmitBarriers ||
				graph.storage.omitsSettledEdgeTombstoneDeadlines != tc.omitDeadlines || (graph.edgeCausalBarriers == nil) != wantOmitBarriers {
				t.Fatalf("wrong D3/D4 ownership or residency: map=%v", graph.edgeCausalBarriers)
			}
			wantBarriers := 1
			if tc.normalizesSource {
				wantBarriers++
				graph.mu.Lock()
				state := graph.edgeCausalStateLocked(retiring.Tail, retiring.Head)
				graph.mu.Unlock()
				if state.unavailable || state.barrier != stamp(7) || state.hasWatermark {
					t.Fatalf("normalized terminal header did not retain its D3: %+v", state)
				}
				oldKey := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: retiring.Tail, Head: retiring.Head}
				if _, found, err := rows.GetFloor(original.Snapshot, original.Generation, oldKey); err != nil || found {
					t.Fatalf("recovery changed the old pinned floor set: %t/%v", found, err)
				}
				if header, found, err := rows.GetEdge(original.Snapshot, original.Generation, retiring); err != nil || !found || header.HLC != stamp(7) {
					t.Fatalf("recovery changed the old pinned header: %+v/%t/%v", header, found, err)
				}
			}
			wantOldest := deadline
			if tc.normalizesD4 {
				wantOldest = time.Time{}
				if floor, found, err := rows.GetFloor(original.Snapshot, original.Generation, tombstone); err != nil || !found || !floor.Expiration.Equal(deadline) {
					t.Fatalf("recovery changed the old pinned D4: %+v/%t/%v", floor, found, err)
				}
			}
			if got := graph.CausalMetadataStats().OldestEdgeRetentionDeadline; !got.Equal(wantOldest) {
				t.Fatalf("normalized Edge minimum=%v, want %v", got, wantOldest)
			}
			if _, got := graph.CausalBarrierCounts(); got != wantBarriers {
				t.Fatalf("certified D3 census = %d, want %d", got, wantBarriers)
			}
			if graph.AddEdgeWithExpirationContribHLC(stable.Tail, stable.Head, 1, time.Time{}, ContribID{1}, stamp(9)) {
				t.Fatal("old Add crossed a D3 restored from the reopened cut")
			}
			if err := graph.materializeStartupEdgeBarriers(ctx); err != nil {
				t.Fatal(err)
			}
			if graph.storage.omitsSettledEdgeBarriers || graph.storage.readsSettledEdgeBarrierPoints || len(graph.edgeCausalBarriers) != wantBarriers || graph.edgeCausalBarriers[stable] != stamp(10) {
				t.Fatal("compatibility handoff did not materialize the exact certified D3")
			}
			if db.StorageObservation().GraphReadViews != 1 {
				t.Fatal("certification or compatibility handoff retained its own pin")
			}
			if got, found, err := rows.GetFloor(original.Snapshot, original.Generation, barrier); err != nil || !found || got.HLC != stamp(10) {
				t.Fatalf("original pin = %+v/%t/%v", got, found, err)
			}
			if wantOmitBarriers && !tc.omitDeadlines {
				if !graph.ApplyEdgeCausalBarrierHLC(stable.Tail, stable.Head, stamp(12)) || graph.edgeCausalBarriers[stable] != stamp(12) {
					t.Fatal("unqualified Edge producer did not take ownership after materialization")
				}
			}
		})
	}
}
