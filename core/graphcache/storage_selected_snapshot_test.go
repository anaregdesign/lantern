package graphcache

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestSelectedGraphOnlyStorageKeepsConnectedOmission(t *testing.T) {
	for _, tc := range []struct {
		name          string
		detached      bool
		replay        bool
		wrongWitness  bool
		legacyWitness bool
		elapsedVertex bool
		omitBarriers  bool
	}{
		{name: "replacement"},
		{name: "replacement_omits_d3", omitBarriers: true},
		{name: "replacement_legacy_restores_d3", omitBarriers: true, legacyWitness: true},
		{name: "replacement_normalizes_d3", omitBarriers: true, elapsedVertex: true},
		{name: "sealed_detached_omits_d3", detached: true, omitBarriers: true},
		{name: "sealed_detached_wrong_edge_cut", detached: true, omitBarriers: true, wrongWitness: true},
		{name: "sealed_detached_normalizes_d3", detached: true, omitBarriers: true, elapsedVertex: true},
		{name: "replay", replay: true},
		{name: "replay_requires_d3_witness", replay: true, omitBarriers: true, legacyWitness: true},
		{name: "replacement_legacy", legacyWitness: true},
		{name: "replacement_wrong_edge_cut", wrongWitness: true},
		{name: "replacement_normalizes_expiry", elapsedVertex: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			node := hlc.NodeID{1}
			db, err := graphstore.Open(ctx, t.TempDir(), node)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := db.Close(); err != nil {
					t.Error(err)
				}
			})
			rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
			if err != nil {
				t.Fatal(err)
			}
			at := time.Now().UTC()
			pair := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
			elapsedPair := graphstore.EdgeKey[string]{Tail: pair.Head, Head: pair.Tail}
			barrierOnly := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: "barrier", Head: "only"}
			stamp := hlc.Timestamp{WallNs: 1, NodeID: node}
			original := graphstore.Vertex[string]{Value: "old", HLC: stamp}
			head := graphstore.Vertex[string]{Value: "head", HLC: stamp, Expiration: at.Add(time.Hour)}
			writeGraph := func(w graphstore.Writer, gen uint64, tail graphstore.Vertex[string]) error {
				return errors.Join(
					rows.PutVertex(w, gen, pair.Tail, tail),
					rows.PutVertex(w, gen, pair.Head, head),
					putTestResetEdge(rows, w, gen, pair, graphstore.Edge{HLC: stamp}, graphstore.Source{HLC: stamp, Weight: 3}),
					rows.PutFloor(w, gen, barrierOnly, graphstore.Floor{HLC: stamp}),
					rows.MarkSourceOrder(w, gen),
					rows.MarkIncomingEdgeIndex(w, gen),
				)
			}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				return writeGraph(w, gen, original)
			}); err != nil {
				t.Fatal(err)
			}
			if err := db.EnsureTopologyStats(ctx); err != nil {
				t.Fatal(err)
			}
			if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
				t.Fatal(err)
			}
			graph := NewGraphCacheWithStaging[string, string](0)
			graph.applicationClock = func() time.Time { return at }
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := old.Close(); err != nil {
					t.Error(err)
				}
			})
			mode := restoreStorageSparseStartup | restoreStorageOmitFinite | restoreStorageOmitConnectedStartup
			if tc.omitBarriers {
				mode |= restoreStorageOmitEdgeBarriersStartup
			}
			if err := graph.restoreActiveStorage(ctx, rows, old, mode); err != nil {
				t.Fatal(err)
			}
			if err := graph.CompleteStorageRecovery(ctx); err != nil {
				t.Fatal(err)
			}
			if err := graph.CertifyStorageVertexTombstones(ctx); err != nil {
				t.Fatal(err)
			}
			if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
				t.Fatal(err)
			}
			if tc.omitBarriers {
				if !graph.storage.omitsSettledEdgeBarriers || graph.edgeCausalBarriers != nil {
					t.Fatal("private startup retained Edge D3 membership")
				}
			} else {
				graph.storage.readsSettledEdgeBarrierPoints = true
			}
			if graph.vertices.Count() != 1 {
				t.Fatal("certified startup retained the permanent descriptor")
			}
			previous := graph.AppliedTombstoneWitnesses()
			target, err := db.BeginGeneration()
			if err != nil {
				t.Fatal(err)
			}
			defer target.Abort()
			updated := graphstore.Vertex[string]{Value: "new", HLC: hlc.Timestamp{WallNs: 2, NodeID: node}}
			var begin func() (*SelectedStorageRebuild[string, string], error)
			if tc.replay {
				if err := graph.BeginStorageGraphSnapshotReplay(ctx); err != nil {
					t.Fatal(err)
				}
				replay, err := graph.BeginStoredSnapshotVertexReplay(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if err := errors.Join(replay.Put(pair.Tail, updated.Value, updated.Expiration, updated.HLC), replay.Close()); err != nil {
					t.Fatal(err)
				}
				cutoff, err := graph.WriteGraphOnlyReplayStorageGeneration(ctx, rows, target)
				if err != nil {
					t.Fatal(err)
				}
				if err := target.BuildTombstoneDeadlines(ctx); err != nil {
					t.Fatal(err)
				}
				projection, err := graph.PrepareGraphOnlyReplayVertexProjection(ctx, target, cutoff)
				if err != nil {
					t.Fatal(err)
				}
				begin = func() (*SelectedStorageRebuild[string, string], error) {
					return projection.Begin(graph, target)
				}
			} else {
				base, err := graph.CertifyColdVertexSnapshotBase(ctx, rows, old)
				if err != nil || base == nil {
					t.Fatalf("old connected projection is not qualified: %v", err)
				}
				if err := target.Apply(func(gen uint64, w graphstore.Writer) error {
					if err := writeGraph(w, gen, updated); err != nil {
						return err
					}
					if tc.omitBarriers {
						if err := rows.PutFloor(w, gen, barrierOnly, graphstore.Floor{HLC: updated.HLC}); err != nil {
							return err
						}
					}
					if tc.elapsedVertex {
						return errors.Join(
							rows.PutVertex(w, gen, "zz-elapsed", graphstore.Vertex[string]{Value: "expired", HLC: stamp, Expiration: at}),
							putTestResetEdge(rows, w, gen, elapsedPair, graphstore.Edge{HLC: stamp}, graphstore.Source{HLC: stamp, Weight: 1, Expiration: at}),
						)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if err := target.BuildTopologyStats(ctx); err != nil {
					t.Fatal(err)
				}
				if err := target.BuildTombstoneDeadlines(ctx); err != nil {
					t.Fatal(err)
				}
				if tc.detached {
					projection, err := graph.PrepareSealedGraphOnlyDetachedProjection(ctx, rows, target, at)
					if err != nil || projection == nil {
						t.Fatalf("prepare sealed detached projection = %v/%v", projection, err)
					}
					if tc.elapsedVertex {
						if projection.edge != nil || projection.candidate.edgeCausalBarriers == nil {
							t.Fatal("detached TTL normalization must retain the applied D3 postimage")
						}
					} else if projection.edge == nil || projection.candidate.edgeCausalBarriers != nil ||
						projection.candidate.edgeCausalIdentityCount != 2 {
						t.Fatalf("detached candidate resident D3 = %v, identities = %d",
							projection.candidate.edgeCausalBarriers, projection.candidate.edgeCausalIdentityCount)
					}
					begin = func() (*SelectedStorageRebuild[string, string], error) {
						return projection.Begin(graph, target)
					}
				} else {
					if err := rows.SealStagedGraph(ctx, target, at); err != nil {
						t.Fatal(err)
					}
					begin = func() (*SelectedStorageRebuild[string, string], error) {
						return graph.BeginSelectedGraphOnlyStorageRebuild(base, target, at)
					}
				}
			}
			before := graph.vertices
			edgeScratch := graph.storage.edgeFloorReplay
			stage, err := begin()
			if err != nil {
				t.Fatal(err)
			}
			refused := errors.New("refuse selected marker")
			view, _, selected, err := target.PublishAndPinSealedGraphWithTombstoneWitnesses(ctx,
				func(_, _ uint64, _ *tarp.Snapshot) error { return refused }, previous)
			stage.Abort()
			if view != nil || selected || !errors.Is(err, refused) || graph.vertices != before || graph.StorageError() != nil ||
				!graph.storage.readsSettledEdgeBarrierPoints || graph.storage.omitsSettledEdgeBarriers != tc.omitBarriers ||
				tc.omitBarriers && graph.edgeCausalBarriers != nil {
				t.Fatalf("refused selector altered projection: %v/%t/%v", view, selected, err)
			}
			stage, err = begin()
			if err != nil {
				t.Fatal(err)
			}
			defer stage.Abort()
			view, published, selected, err := target.PublishAndPinSealedGraphWithTombstoneWitnesses(ctx, nil, previous)
			if err != nil || !selected {
				t.Fatalf("select graph: %t/%v", selected, err)
			}
			// An unrelated service revision after selection must not replace
			// the immutable Graph cut used by this completion.
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				w.Put(append(graphstore.ServicePrefix(gen), 42), []byte("later"))
				return nil
			}); err != nil || db.CommittedRevision() <= view.Revision {
				t.Fatalf("advance service revision after selector: %v", err)
			}
			var selectedErr error
			switch {
			case tc.wrongWitness:
				published.Edge = previous.Edge
				selectedErr = stage.CompletePinnedWithTombstoneWitnesses(ctx, view, nil, previous, published)
			case tc.legacyWitness:
				selectedErr = stage.CompletePinned(ctx, view, nil)
			default:
				selectedErr = stage.CompletePinnedWithTombstoneWitnesses(ctx, view, nil, previous, published)
			}
			if vertex, found, err := rows.GetVertex(old.Snapshot, old.Generation, pair.Tail); err != nil || !found || vertex != original {
				t.Fatalf("old pinned cut = %+v/%t/%v", vertex, found, err)
			}
			if tc.wrongWitness || tc.replay && tc.omitBarriers && tc.legacyWitness {
				if !errors.Is(selectedErr, graphstore.ErrInvalidRow) || graph.StorageError() == nil || graph.vertices != before ||
					graph.storage.edgeFloorReplay != edgeScratch || graph.AppliedTombstoneWitnesses() != previous {
					t.Fatalf("unproved selected Edge cut changed its predecessor: %v/%v", selectedErr, graph.StorageError())
				}
				return
			}
			if selectedErr != nil {
				t.Fatal(selectedErr)
			}
			_, _, resident, _ := graph.vertices.PeekResident(pair.Tail)
			_, deadline, finite, cold := graph.vertices.PeekResident(pair.Head)
			if resident != (tc.legacyWitness || tc.elapsedVertex || tc.detached) || !finite || !cold || !deadline.Equal(head.Expiration) ||
				!graph.storage.omitsPermanentConnectedVertices || graph.VertexCount() != 2 || graph.EdgeCount() != 1 {
				t.Fatalf("selected projection: permanent resident=%t finite=%t/%t/%v vertices=%d edges=%d",
					resident, finite, cold, deadline, graph.VertexCount(), graph.EdgeCount())
			}
			if value, found, err := graph.ReadVertex(pair.Tail); err != nil || !found || value != updated.Value {
				t.Fatalf("selected Vertex = %q/%t/%v", value, found, err)
			}
			if weight, found := graph.GetWeight(pair.Tail, pair.Head); !found || weight != 3 {
				t.Fatalf("selected Edge = %v/%t", weight, found)
			}
			if !tc.legacyWitness && graph.AppliedTombstoneWitnesses() != published {
				t.Fatal("Graph locks released before acknowledging the selected witnesses")
			}
			wantPointReads := !tc.replay && !tc.legacyWitness && !tc.elapsedVertex
			if graph.storage.readsSettledEdgeBarrierPoints != wantPointReads {
				t.Fatalf("selected D3 point election = %t, want %t", graph.storage.readsSettledEdgeBarrierPoints, wantPointReads)
			}
			wantOmittedBarriers := tc.omitBarriers && wantPointReads
			if graph.storage.omitsSettledEdgeBarriers != wantOmittedBarriers ||
				tc.omitBarriers && (graph.edgeCausalBarriers == nil) != wantOmittedBarriers {
				t.Fatalf("selected D3 ownership changed: omitted=%t map=%v", graph.storage.omitsSettledEdgeBarriers, graph.edgeCausalBarriers)
			}
			if wantPointReads || tc.omitBarriers {
				key := EdgeKey[string]{Tail: barrierOnly.Tail, Head: barrierOnly.Head}
				wantStamp := stamp
				if tc.omitBarriers {
					wantStamp = updated.HLC
				} else {
					delete(graph.edgeCausalBarriers, key)
				}
				graph.mu.Lock()
				state := graph.edgeCausalStateLocked(key.Tail, key.Head)
				graph.mu.Unlock()
				if state.unavailable || state.barrier != wantStamp {
					t.Fatalf("replacement lost the applied D3 point: %+v, want %v", state, wantStamp)
				}
				if floor, found, err := rows.GetFloor(old.Snapshot, old.Generation, barrierOnly); err != nil || !found || floor.HLC != stamp {
					t.Fatalf("old pin lost its original D3: %+v/%t/%v", floor, found, err)
				}
			}
			if tc.elapsedVertex {
				graph.mu.Lock()
				state := graph.edgeCausalStateLocked(elapsedPair.Tail, elapsedPair.Head)
				graph.mu.Unlock()
				if state.unavailable || state.barrier != stamp {
					t.Fatalf("normalized replacement lost the applied Edge floor: %+v", state)
				}
			}
		})
	}
}

func TestSealedDetachedGraphOnlyPreservesDurableTopology(t *testing.T) {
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
	at := time.Now().UTC()
	stamp := hlc.Timestamp{WallNs: 1, NodeID: db.NodeID()}
	selectedStamp := hlc.Timestamp{WallNs: 2, NodeID: db.NodeID()}
	kept := graphstore.EdgeKey[string]{Tail: "tail", Head: "finite"}
	added := graphstore.EdgeKey[string]{Tail: "finite", Head: "tail"}
	d4 := graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: kept.Tail, Head: kept.Head}
	d3 := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: "elapsed", Head: "owner"}
	vertexD3 := graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: "past-vertex"}
	write := func(gen uint64, w graphstore.Writer, value string) error {
		return errors.Join(
			rows.PutVertex(w, gen, "tail", graphstore.Vertex[string]{Value: value, HLC: stamp}),
			rows.PutVertex(w, gen, "finite", graphstore.Vertex[string]{Value: "finite", Expiration: at.Add(time.Hour)}),
			putTestResetEdge(rows, w, gen, kept, graphstore.Edge{HLC: stamp}, graphstore.Source{HLC: stamp, Weight: 7}),
			rows.PutFloor(w, gen, d4, graphstore.Floor{HLC: stamp, Expiration: at.Add(time.Hour)}),
			rows.MarkSourceOrder(w, gen), rows.MarkIncomingEdgeIndex(w, gen),
		)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error { return write(gen, w, "old") }); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(db.EnsureTopologyStats(ctx), db.EnsureTombstoneDeadlines(ctx)); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	graph := NewGraphCacheWithStaging[string, string](0)
	graph.applicationClock = func() time.Time { return at }
	if err := graph.EnableDurableContributionTombstoneRecovery(); err != nil {
		t.Fatal(err)
	}
	if err := graph.RestoreGraphOnlyStorageWithConnectedOmission(ctx, rows, old); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(graph.CertifyStorageVertexTombstones(ctx), graph.CertifyStorageContributionTombstones(ctx), graph.CertifyStorageEdgeTombstones(ctx)); err != nil {
		t.Fatal(err)
	}
	if !graph.UsesSettledUnprojectedEdgeHeaders() || graph.EdgeCount() != 1 {
		t.Fatal("startup did not elect durable topology")
	}
	previous := graph.AppliedTombstoneWitnesses()
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if err := target.Apply(func(gen uint64, w graphstore.Writer) error {
		return errors.Join(write(gen, w, "selected"),
			rows.PutFloor(w, gen, d3, graphstore.Floor{HLC: selectedStamp}),
			rows.PutFloor(w, gen, vertexD3, graphstore.Floor{HLC: selectedStamp}),
			putTestResetEdge(rows, w, gen, added, graphstore.Edge{HLC: selectedStamp}, graphstore.Source{HLC: selectedStamp, Weight: 13}))
	}); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(target.BuildTopologyStats(ctx), target.BuildTombstoneDeadlines(ctx)); err != nil {
		t.Fatal(err)
	}
	projection, err := graph.PrepareSealedGraphOnlyDetachedProjection(ctx, rows, target, at)
	if err != nil || projection == nil || projection.topology == nil {
		t.Fatalf("prepare durable sealed projection = %v/%v", projection, err)
	}
	candidate := projection.Candidate()
	if candidate.edges.count() != 0 || candidate.storage.unprojectedEdgeCount != 2 || candidate.storage.settledEdgeHeaderLineage != 0 ||
		candidate.edgeCausalBarriers != nil || candidate.edgeTombstoneDeadlines.Len() != 0 {
		t.Fatal("prepared projection retained Edge rows or acquired a serving lineage")
	}
	if len(candidate.vertexCausalBarriers) != 0 || candidate.vertexBarrierCount != 1 {
		t.Fatalf("prepared projection materialized Vertex D3: %d resident, %d selected", len(candidate.vertexCausalBarriers), candidate.vertexBarrierCount)
	}
	if unqualified, err := graph.BeginRestoredStorageGenerationInstall(candidate, target); unqualified != nil || !errors.Is(err, graphstore.ErrGenerationChanged) {
		t.Fatalf("generic detached install accepted a durable-only candidate: %v/%v", unqualified, err)
	}
	stage, err := projection.Begin(graph, target)
	if err != nil {
		t.Fatal(err)
	}
	refused := errors.New("refuse sealed detached selection")
	view, _, selected, err := target.PublishAndPinSealedGraphWithTombstoneWitnesses(ctx,
		func(_, _ uint64, _ *tarp.Snapshot) error { return refused }, previous)
	stage.Abort()
	if view != nil || selected || !errors.Is(err, refused) || graph.EdgeCount() != 1 ||
		graph.storage.settledEdgeHeaderLineage != old.Lineage() || graph.AppliedTombstoneWitnesses() != previous {
		t.Fatalf("refused selector changed the old cut: %v/%t/%v", view, selected, err)
	}
	stage, err = projection.Begin(graph, target)
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Abort()
	view, published, selected, err := target.PublishAndPinSealedGraphWithTombstoneWitnesses(ctx, nil, previous)
	if err != nil || !selected {
		t.Fatalf("select sealed detached Graph = %t/%v", selected, err)
	}
	lineage := view.Lineage()
	if err := stage.CompletePinnedWithTombstoneWitnesses(ctx, view, nil, previous, published); err != nil {
		t.Fatal(err)
	}
	if !graph.UsesSettledUnprojectedEdgeHeaders() || graph.storage.settledEdgeHeaderLineage != lineage || lineage == old.Lineage() ||
		graph.EdgeCount() != 2 || graph.edges.count() != 0 || graph.edgeCausalBarriers != nil || graph.edgeTombstoneDeadlines.Len() != 0 ||
		graph.AppliedTombstoneWitnesses() != published {
		t.Fatal("selected ownership lost its durable topology or floor witnesses")
	}
	if count, _ := graph.CausalBarrierCounts(); count != 1 || len(graph.vertexCausalBarriers) != 0 {
		t.Fatalf("selected projection lost durable Vertex D3: %d resident, %d selected", len(graph.vertexCausalBarriers), count)
	}
	if _, _, found, cold := graph.vertices.PeekResident("finite"); found || cold {
		t.Fatal("selected topology lost the finite connected descriptor")
	}
	if weight, found := graph.GetWeight(added.Tail, added.Head); !found || weight != 13 {
		t.Fatalf("new durable Edge = %g/%t", weight, found)
	}
	if _, found, err := rows.GetFloor(old.Snapshot, old.Generation, d3); err != nil || found {
		t.Fatalf("old pin contains the selected D3 = %t/%v", found, err)
	}
	if value, found, err := rows.GetVertex(old.Snapshot, old.Generation, "tail"); err != nil || !found || value.Value != "old" {
		t.Fatalf("old pin Vertex = %v/%t/%v", value, found, err)
	}
}

func TestSelectedStorageRebuildCertifiesPartitionedTopology(t *testing.T) {
	for _, test := range []struct {
		name                string
		normalize           bool
		normalizedSeal      bool
		wireOrder           bool
		receipt             bool
		missingContribution bool
		vertexBarriers      int
	}{
		{name: "sealed", vertexBarriers: 256},
		{name: "rejects_elapsed_graph", normalize: true, vertexBarriers: 2},
		{name: "wire_order_payload", wireOrder: true},
		{name: "receipt_sealed_retained_sources", receipt: true, wireOrder: true, vertexBarriers: 256},
		{name: "receipt_rejects_elapsed_graph", receipt: true, normalize: true, vertexBarriers: 2},
		{name: "receipt_normalized_at_rebuild", receipt: true, normalizedSeal: true, vertexBarriers: 2},
		{name: "receipt_rejects_proof_from_before_vertex_expiry", receipt: true, normalizedSeal: true, normalize: true, vertexBarriers: 2},
		{name: "receipt_refuses_incomplete_predecessor_witness", receipt: true, missingContribution: true},
	} {
		t.Run(test.name, func(t *testing.T) {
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
			at := time.Now().UTC()
			stamp := hlc.Timestamp{WallNs: 1, NodeID: db.NodeID()}
			first := graphstore.EdgeKey[string]{Tail: "tail", Head: "finite"}
			second := graphstore.EdgeKey[string]{Tail: "other", Head: "tail"}
			deadline := at.Add(time.Hour)
			removed := []ContribID{{2}, {3}}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				if err := errors.Join(
					rows.PutVertex(w, gen, "tail", graphstore.Vertex[string]{Value: "old", HLC: stamp}),
					rows.PutVertex(w, gen, "other", graphstore.Vertex[string]{Value: "other"}),
					rows.PutVertex(w, gen, "finite", graphstore.Vertex[string]{Value: "finite", Expiration: at.Add(time.Hour)}),
					putTestResetEdge(rows, w, gen, first, graphstore.Edge{HLC: stamp}, graphstore.Source{Weight: 7, HLC: stamp}),
					putTestResetEdge(rows, w, gen, second, graphstore.Edge{HLC: stamp}, graphstore.Source{Weight: 3, HLC: stamp}),
					rows.MarkSourceOrder(w, gen),
					rows.MarkIncomingEdgeIndex(w, gen),
				); err != nil {
					return err
				}
				if test.wireOrder {
					for i, id := range removed {
						source := graphstore.Source{Weight: 5, HLC: hlc.Timestamp{WallNs: int64(11 + i), NodeID: db.NodeID()}, Expiration: deadline}
						if err := rows.ReplaceSource(w, gen, first, graphstore.SourceID{ContribID: id}, nil, &source); err != nil {
							return err
						}
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(db.EnsureTopologyStats(ctx), db.EnsureTombstoneDeadlines(ctx)); err != nil {
				t.Fatal(err)
			}
			graph := NewGraphCacheWithStaging[string, string](0)
			graph.applicationClock = func() time.Time { return at }
			if test.receipt && !test.missingContribution {
				if err := graph.EnableDurableContributionTombstoneRecovery(); err != nil {
					t.Fatal(err)
				}
			}
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			if test.receipt && !test.missingContribution {
				err = graph.RestoreGraphOnlyStorageWithConnectedOmission(ctx, rows, old)
			} else {
				// Exercise a detached predecessor that is still allowed to
				// elect finite connected omission during selected rebuild.
				err = graph.restoreConnectedStorage(ctx, rows, old, restoreStorageOmitFiniteConnected)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := graph.CompleteStorageRecovery(ctx); err != nil {
				t.Fatal(err)
			}
			if err := graph.CertifyStorageVertexTombstones(ctx); err != nil {
				t.Fatal(err)
			}
			if test.receipt && !test.missingContribution {
				if err := graph.CertifyStorageContributionTombstones(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
				t.Fatal(err)
			}
			omitted := []EdgeKey[string]{first}
			if test.receipt && !test.missingContribution {
				omitted = append(omitted, second)
				if !graph.UsesSettledUnprojectedEdgeHeaders() || graph.edges.count() != 0 {
					t.Fatal("startup did not verify the existing durable-only topology")
				}
			} else {
				if test.wireOrder {
					omitted = append(omitted, second)
				}
				prepareTestUnprojectedEdges(t, graph, old, omitted...)
			}
			certify := func() *ColdVertexSnapshotBase {
				t.Helper()
				certificate, err := graph.CertifyColdVertexSnapshotBase(ctx, rows, old)
				if err != nil {
					t.Fatal(err)
				}
				return certificate
			}
			graph.storage.unprojectedEdgeCount++
			if certify() != nil {
				t.Fatal("incorrect occupancy certified a cold Snapshot seed")
			}
			graph.storage.unprojectedEdgeCount--
			graph.storage.settledEdgeHeaderLineage++
			if certify() != nil {
				t.Fatal("mismatched lineage certified a cold Snapshot seed")
			}
			graph.storage.settledEdgeHeaderLineage--
			graph.storage.pendingExistingEdgeAppends = map[EdgeKey[string]]pendingExistingEdgeAppend{first: {}}
			if certify() != nil {
				t.Fatal("unqualified pending owner certified a cold Snapshot seed")
			}
			graph.storage.pendingExistingEdgeAppends = nil
			if err := graph.BeginStorageGraphSnapshotReplay(ctx); !errors.Is(err, graphstore.ErrGenerationChanged) {
				t.Fatalf("unqualified replay over a partitioned projection: %v", err)
			}
			certificate := certify()
			if !certificate.CanRebuildSelectedProjection(old) || certificate.CanReuseDescriptors(old) {
				t.Fatal("partitioned storage should certify rebuild only")
			}
			target, err := db.BeginGeneration()
			if err != nil {
				t.Fatal(err)
			}
			defer target.Abort()
			beginMerge := BeginVertexGraphSnapshot[string, string]
			if test.wireOrder {
				beginMerge = BeginVertexGraphSnapshotInWireOrder[string, string]
			}
			seed, eligible, err := beginMerge(ctx, rows, target, at, certificate)
			if err != nil || !eligible {
				t.Fatalf("certified Snapshot seed = %t/%v", eligible, err)
			}
			if err := seed.Seed(graph); err != nil {
				t.Fatal(err)
			}
			var lastBarrier string
			for i := range test.vertexBarriers {
				lastBarrier = fmt.Sprintf("retained-d3-%04d", i)
				if err := seed.VertexCausalBarrier(SnapshotVertexCausalBarrier[string]{Key: lastBarrier, HLC: stamp}); err != nil {
					t.Fatal(err)
				}
			}
			next := hlc.Timestamp{WallNs: 9, NodeID: db.NodeID()}
			stale := hlc.Timestamp{WallNs: 7, NodeID: db.NodeID()}
			reset := hlc.Timestamp{WallNs: 8, NodeID: db.NodeID()}
			add := hlc.Timestamp{WallNs: 10, NodeID: db.NodeID()}
			contribution := ContribID{1}
			if test.wireOrder {
				for _, floor := range []hlc.Timestamp{next, stale} {
					if err := seed.EdgeCausalBarrier(SnapshotEdgeCausalBarrier[string]{Tail: first.Tail, Head: first.Head, HLC: floor}); err != nil {
						t.Fatal(err)
					}
				}
			}
			if test.vertexBarriers != 0 {
				if err := seed.VertexTombstone(SnapshotVertexTombstone[string]{Key: "removed-vertex", HLC: stamp, Expiration: deadline}); err != nil {
					t.Fatal(err)
				}
			}
			if test.wireOrder {
				// The second marker ends the first Edge's C2 group. A
				// later frame revisits that Edge's hidden predecessor.
				for _, key := range []EdgeContributionKey[string]{
					{Tail: first.Tail, Head: first.Head, ContribID: removed[0]},
					{Tail: "absent", Head: "absent", ContribID: ContribID{4}},
					{Tail: first.Tail, Head: first.Head, ContribID: removed[1]},
				} {
					tombstone := SnapshotEdgeContributionTombstone[string]{
						EdgeContributionKey: key, HLC: hlc.Timestamp{WallNs: 20, NodeID: db.NodeID()}, Expiration: deadline,
					}
					if err := seed.EdgeContributionTombstone(tombstone); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := seed.Vertex(SnapshotVertex[string, string]{Key: "tail", Value: "selected", HLC: next}); err != nil {
				t.Fatal(err)
			}
			if test.wireOrder {
				if err := seed.Vertex(SnapshotVertex[string, string]{Key: "other", Value: "updated", HLC: reset}); err != nil {
					t.Fatal(err)
				}
				if err := seed.Vertex(SnapshotVertex[string, string]{Key: "tail", Value: "stale", HLC: stale}); err != nil {
					t.Fatal(err)
				}
				if err := seed.Edge(first, true, func(emit func(SnapshotContribution) error) error {
					if err := emit(SnapshotContribution{Weight: 11, HLC: reset}); err != nil {
						return err
					}
					return emit(SnapshotContribution{Weight: 13, ContribID: contribution, HLC: add, Expiration: deadline})
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := seed.Finish(); err != nil {
				t.Fatal(err)
			}
			if test.normalize {
				if err := target.Apply(func(gen uint64, w graphstore.Writer) error {
					return rows.PutVertex(w, gen, "elapsed", graphstore.Vertex[string]{Value: "expired", HLC: stamp, Expiration: at})
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := target.BuildTombstoneDeadlines(ctx); err != nil {
				t.Fatal(err)
			}
			seal, sealAt := rows.SealNormalizedStagedGraph, at
			if test.normalize {
				if test.normalizedSeal {
					sealAt = at.Add(-time.Second)
				} else {
					seal = rows.SealStagedGraph
				}
			}
			if err := seal(ctx, target, sealAt); err != nil {
				t.Fatal(err)
			}
			beginSelected := func() (*SelectedStorageRebuild[string, string], error) {
				if test.receipt {
					return graph.BeginSelectedReceiptStorageRebuild(NewGraphCacheWithStaging[string, string](0), certificate, target, at)
				}
				return graph.BeginSelectedGraphOnlyStorageRebuild(certificate, target, at)
			}
			if test.normalize {
				stage, err := beginSelected()
				if stage != nil {
					stage.Abort()
				}
				if stage != nil || !errors.Is(err, graphstore.ErrGenerationGraphUnverified) || db.CommittedRevision() != old.Revision ||
					graph.storage.settledEdgeHeaderLineage != old.Lineage() || graph.storage.unprojectedEdgeCount != len(omitted) {
					t.Fatalf("uncertified normalization reached selection or changed the active topology: %v/%v", stage, err)
				}
				return
			}
			if test.missingContribution {
				stage, err := beginSelected()
				if stage != nil {
					stage.Abort()
				}
				if stage != nil || !errors.Is(err, graphstore.ErrGenerationChanged) || db.CommittedRevision() != old.Revision {
					t.Fatalf("incomplete Receipt predecessor left unpublished custody: %v/%v", stage, err)
				}
				return
			}
			graph.storage.unprojectedEdgeCount++
			unqualified, err := beginSelected()
			if unqualified != nil {
				unqualified.Abort()
			}
			if unqualified != nil || !errors.Is(err, graphstore.ErrGenerationChanged) {
				t.Fatalf("sealed replacement accepted a changed predecessor partition: %v/%v", unqualified, err)
			}
			graph.storage.unprojectedEdgeCount--
			previous := graph.AppliedTombstoneWitnesses()
			begin := func() *SelectedStorageRebuild[string, string] {
				t.Helper()
				stage, err := beginSelected()
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(stage.Abort)
				return stage
			}
			stage := begin()
			refused := errors.New("refuse partitioned selection")
			view, _, selected, err := target.PublishAndPinSealedGraphWithTombstoneWitnesses(ctx,
				func(_, _ uint64, _ *tarp.Snapshot) error { return refused }, previous)
			stage.Abort()
			if view != nil || selected || !errors.Is(err, refused) || graph.storage.unprojectedEdgeCount != len(omitted) ||
				graph.edges.count() != 2-len(omitted) || graph.storage.settledEdgeHeaderLineage != old.Lineage() {
				t.Fatalf("refused selector changed the predecessor partition: %v/%t/%v", view, selected, err)
			}
			stage = begin()
			view, published, selected, err := target.PublishAndPinSealedGraphWithTombstoneWitnesses(ctx, nil, previous)
			if err != nil || !selected {
				t.Fatalf("select partitioned Graph = %t/%v", selected, err)
			}
			lineage := view.Lineage()
			if err := stage.CompletePinnedWithTombstoneWitnesses(ctx, view, nil, previous, published); err != nil {
				t.Fatal(err)
			}
			wantVertexBarriers := test.vertexBarriers
			if !graph.storage.readsSettledVertexBarriers() || len(stage.candidate.vertexCausalBarriers) != 0 {
				t.Fatalf("selected recovery materialized %d durable Vertex floors", len(stage.candidate.vertexCausalBarriers))
			}
			if count, _ := graph.CausalBarrierCounts(); count != wantVertexBarriers {
				t.Fatalf("selected Vertex barriers = %d, want %d", count, wantVertexBarriers)
			}
			wantVertexEntries := wantVertexBarriers + 1 // "tail" carries a live HLC.
			if test.vertexBarriers != 0 {
				wantVertexEntries++ // "removed-vertex" carries D4.
			}
			if test.wireOrder {
				wantVertexEntries++ // "other" carries a live HLC.
			}
			if stats := graph.CausalMetadataStats(); stats.VertexEntries != wantVertexEntries {
				t.Fatalf("selected Vertex causal identities = %d, want %d", stats.VertexEntries, wantVertexEntries)
			}
			if graph.AppliedTombstoneWitnesses() != published {
				t.Fatal("selected recovery lost its tombstone witnesses")
			}
			if graph.edges.count() != 0 || graph.storage.unprojectedEdgeCount != 2 ||
				graph.storage.settledEdgeHeaderLineage != lineage || graph.EdgeCount() != 2 {
				t.Fatalf("selected partition = resident %d, durable-only %d, lineage %d, logical %d", graph.edges.count(),
					graph.storage.unprojectedEdgeCount, graph.storage.settledEdgeHeaderLineage, graph.EdgeCount())
			}
			if test.receipt && (!graph.durableContributionTombstones.active || graph.edgeContributionTombstones.Len() != 0) {
				t.Fatal("selected Receipt cut materialized its certified Contribution floors")
			}
			if _, _, found, _ := graph.vertices.PeekResident("finite"); found != test.receipt {
				t.Fatal("selected topology lost the finite connected endpoint slot")
			}
			if _, found := graph.dict.lookup("finite"); found {
				t.Fatal("durable-only headers retained dictionary occupancy")
			}
			if oldValue, found, err := rows.GetVertex(old.Snapshot, old.Generation, "tail"); err != nil || !found || oldValue.Value != "old" {
				t.Fatalf("old pin changed = %+v/%t/%v", oldValue, found, err)
			}
			if original, found, err := rows.GetSource(old.Snapshot, old.Generation, first, graphstore.SourceID{}); err != nil || !found || original.Weight != 7 {
				t.Fatalf("old Source changed = %+v/%t/%v", original, found, err)
			}
			staleCertificate, err := graph.CertifyColdVertexSnapshotBase(ctx, rows, old)
			if staleCertificate != nil || err != nil {
				t.Fatalf("old pin certified the new selected projection: %v/%v", staleCertificate, err)
			}
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				if lastBarrier != "" {
					floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: lastBarrier})
					if err != nil || !found || floor.HLC != stamp {
						t.Fatalf("selected Vertex floor = %+v/%t/%v", floor, found, err)
					}
				}
				untouched, found, err := rows.GetSource(view.Snapshot, view.Generation, second, graphstore.SourceID{})
				if err != nil || !found || untouched.Weight != 3 {
					t.Fatalf("selected seed lost untouched Source = %+v/%t/%v", untouched, found, err)
				}
				if test.wireOrder {
					row, found, err := rows.GetSource(view.Snapshot, view.Generation, first, graphstore.SourceID{ContribID: contribution})
					if err != nil || !found || !(graphstore.Source{Weight: 13, HLC: add, Expiration: deadline}).Equal(row) {
						t.Fatalf("selected replay lost accepted Add = %+v/%t/%v", row, found, err)
					}
					if row, found, err := rows.GetSource(view.Snapshot, view.Generation, first, graphstore.SourceID{}); err != nil || found {
						t.Fatalf("selected replay installed superseded reset = %+v/%t/%v", row, found, err)
					}
					for _, id := range removed {
						if row, found, err := rows.GetSource(view.Snapshot, view.Generation, first, graphstore.SourceID{ContribID: id}); err != nil || found {
							t.Fatalf("selected replay retained a removed Source = %+v/%t/%v", row, found, err)
						}
					}
					if row, found, err := rows.GetVertex(view.Snapshot, view.Generation, "tail"); err != nil || !found || row.HLC != next || row.Value != "selected" {
						t.Fatalf("selected replay installed superseded Vertex = %+v/%t/%v", row, found, err)
					}
				}
				rebound, err := graph.CertifyColdVertexSnapshotBase(ctx, rows, view)
				if err != nil || !rebound.CanRebuildSelectedProjection(view) || rebound.CanReuseDescriptors(view) {
					t.Fatalf("selected partition could not certify its next seed: %v/%v", rebound, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

type selectedSnapshotVertexKeys struct {
	tarp.StringCodec
	elapsedDecodeError error
}

func (c *selectedSnapshotVertexKeys) Decode(raw []byte) (string, error) {
	if c.elapsedDecodeError != nil && string(raw) == "elapsed" {
		return "", c.elapsedDecodeError
	}
	return c.StringCodec.Decode(raw)
}

func TestSelectedStorageRebuildPreservesOptedInEdgeDeadlineOwnership(t *testing.T) {
	for _, tc := range []struct {
		name          string
		receipt       bool
		sparse        bool
		compatibility bool
		unwitnessed   bool
		elapsedEdgeD4 bool
		elapsedVertex bool
		wrongWitness  bool
		cancelled     bool
		omitBarriers  bool
		elapsedDecode bool
		laterPin      bool
	}{
		{name: "GraphOnly"},
		{name: "DenseReceipt", receipt: true},
		{name: "DenseReceiptOmitsBothEdgeFloors", receipt: true, omitBarriers: true},
		{name: "SparseReceipt", receipt: true, sparse: true},
		{name: "DefaultResidency", compatibility: true},
		{name: "UnwitnessedLegacyCompletion", unwitnessed: true, compatibility: true},
		{name: "RejectUnwitnessedOptIn", unwitnessed: true},
		{name: "NormalizeElapsedEdgeD4", elapsedEdgeD4: true},
		{name: "NormalizeElapsedEdgeD4WithD3", elapsedEdgeD4: true, omitBarriers: true},
		{name: "NormalizeElapsedVertex", elapsedVertex: true},
		{name: "RejectWrongEdgeWitness", receipt: true, wrongWitness: true},
		{name: "CancelledSelectedCompletion", cancelled: true},
		{name: "UnreadableVertexExpiryLookahead", elapsedVertex: true, elapsedDecode: true},
		{name: "RejectLaterPinOfSelectedGeneration", laterPin: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			node := hlc.NodeID{1}
			db, err := graphstore.Open(ctx, t.TempDir(), node)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := db.Close(); err != nil {
					t.Error(err)
				}
			})
			keys := &selectedSnapshotVertexKeys{}
			rows, err := graphstore.NewRows[string, string](keys, tarp.StringCodec{})
			if err != nil {
				t.Fatal(err)
			}
			at := time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC)
			earlier := hlc.Timestamp{WallNs: 1, NodeID: node}
			later := hlc.Timestamp{WallNs: 2, NodeID: node}
			tombstone := func(tail, head string) graphstore.FloorKey[string] {
				return graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: tail, Head: head}
			}
			oldKey := tombstone("old", "head")
			oldFloor := graphstore.Floor{HLC: earlier, Expiration: at.Add(time.Hour)}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				return errors.Join(rows.PutFloor(w, gen, oldKey, oldFloor), rows.MarkSourceOrder(w, gen), rows.MarkIncomingEdgeIndex(w, gen))
			}); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(db.EnsureTopologyStats(ctx), db.EnsureTombstoneDeadlines(ctx)); err != nil {
				t.Fatal(err)
			}
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := old.Close(); err != nil {
					t.Error(err)
				}
			})
			graph := NewGraphCacheWithStaging[string, string](0)
			graph.applicationClock = func() time.Time { return at }
			mode := restoreStorageStartup
			if tc.sparse {
				mode = restoreStorageSparseStartup
			}
			optedIn := !tc.compatibility
			if optedIn {
				mode |= restoreStorageOmitEdgeDeadlinesStartup
			}
			if tc.omitBarriers {
				mode |= restoreStorageOmitEdgeBarriersStartup
			}
			if err := graph.restoreActiveStorage(ctx, rows, old, mode); err != nil {
				t.Fatal(err)
			}
			if err := graph.CompleteStorageRecovery(ctx); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(graph.CertifyStorageVertexTombstones(ctx), graph.CertifyStorageEdgeTombstones(ctx)); err != nil {
				t.Fatal(err)
			}
			base, err := graph.CertifyColdVertexSnapshotBase(ctx, rows, old)
			if err != nil || base == nil || graph.storage.omitsSettledEdgeTombstoneDeadlines != optedIn {
				t.Fatalf("old cut is not qualified: base=%v omitted=%t err=%v", base, graph.storage.omitsSettledEdgeTombstoneDeadlines, err)
			}
			previous := graph.AppliedTombstoneWitnesses()
			before := graph.edges

			target, err := db.BeginGeneration()
			if err != nil {
				t.Fatal(err)
			}
			defer target.Abort()
			bucket := EdgeKey[string]{Tail: "tail", Head: "head"}
			bucketD4 := tombstone(bucket.Tail, bucket.Head)
			isolatedD4 := tombstone("removed", "edge")
			bucketFloor := graphstore.Floor{HLC: earlier, Expiration: at.Add(2 * time.Hour)}
			isolatedFloor := graphstore.Floor{HLC: later, Expiration: at.Add(3 * time.Hour)}
			if tc.elapsedEdgeD4 {
				bucketFloor.Expiration = at
			}
			if err := target.Apply(func(gen uint64, w graphstore.Writer) error {
				err := errors.Join(
					rows.PutVertex(w, gen, bucket.Tail, graphstore.Vertex[string]{Value: "tail"}),
					rows.PutVertex(w, gen, bucket.Head, graphstore.Vertex[string]{Value: "head"}),
					rows.PutVertex(w, gen, "isolated", graphstore.Vertex[string]{Value: "isolated"}),
					putTestResetEdge(rows, w, gen, bucket, graphstore.Edge{HLC: later}, graphstore.Source{HLC: later, Weight: 3}),
					rows.PutFloor(w, gen, bucketD4, bucketFloor),
					rows.PutFloor(w, gen, isolatedD4, isolatedFloor),
					rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: isolatedD4.Tail, Head: isolatedD4.Head}, graphstore.Floor{HLC: earlier}),
					rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: "barrier", Head: "only"}, graphstore.Floor{HLC: earlier}),
					rows.MarkSourceOrder(w, gen),
					rows.MarkIncomingEdgeIndex(w, gen),
				)
				if err != nil || !tc.elapsedVertex {
					return err
				}
				return rows.PutVertex(w, gen, "elapsed", graphstore.Vertex[string]{Value: "elapsed", HLC: earlier, Expiration: at})
			}); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(target.BuildTopologyStats(ctx), target.BuildTombstoneDeadlines(ctx)); err != nil {
				t.Fatal(err)
			}
			if err := rows.SealStagedGraph(ctx, target, at); err != nil {
				t.Fatal(err)
			}
			begin := func() (*SelectedStorageRebuild[string, string], error) {
				if tc.receipt {
					return graph.BeginSelectedReceiptStorageRebuild(graph.NewStorageSnapshotCandidate(), base, target, at)
				}
				return graph.BeginSelectedGraphOnlyStorageRebuild(base, target, at)
			}
			stage, err := begin()
			if err != nil {
				t.Fatal(err)
			}
			refusal := errors.New("refused selector")
			view, _, selected, err := target.PublishAndPinSealedGraphWithTombstoneWitnesses(ctx,
				func(_, _ uint64, _ *tarp.Snapshot) error { return refusal }, previous)
			stage.Abort()
			if view != nil || selected || !errors.Is(err, refusal) || graph.edges != before ||
				graph.AppliedTombstoneWitnesses() != previous || graph.storage.omitsSettledEdgeTombstoneDeadlines != optedIn {
				t.Fatalf("refused selector changed old custody: view=%v selected=%t err=%v", view, selected, err)
			}

			stage, err = begin()
			if err != nil {
				t.Fatal(err)
			}
			defer stage.Abort()
			view, published, selected, err := target.PublishAndPinSealedGraphWithTombstoneWitnesses(ctx, nil, previous)
			if err != nil || !selected {
				t.Fatalf("select Graph: %t/%v", selected, err)
			}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				w.Put(append(graphstore.ServicePrefix(gen), 42), []byte("later"))
				return nil
			}); err != nil || db.CommittedRevision() <= view.Revision {
				t.Fatalf("advance Service revision after selector: %v", err)
			}
			lookaheadErr := errors.New("elapsed Vertex identity is unreadable")
			switch {
			case tc.elapsedDecode:
				// The exact cut already sealed with this identity readable.
				// Fault the expiry lookahead before the new cache binds storage.
				keys.elapsedDecodeError = lookaheadErr
				err = stage.CompletePinnedWithTombstoneWitnesses(ctx, view, nil, previous, published)
				keys.elapsedDecodeError = nil
			case tc.laterPin:
				later, readErr := db.Read()
				if readErr != nil {
					t.Fatal(readErr)
				}
				defer later.Close()
				if later.Generation != view.Generation || later.Revision <= view.Revision {
					t.Fatal("fixture did not advance the same selected generation")
				}
				if closeErr := view.Close(); closeErr != nil {
					t.Fatal(closeErr)
				}
				err = stage.CompletePinnedWithTombstoneWitnesses(ctx, later, nil, previous, published)
			case tc.cancelled:
				cancelled, cancel := context.WithCancel(ctx)
				cancel()
				err = stage.CompletePinnedWithTombstoneWitnesses(cancelled, view, nil, previous, published)
			case tc.wrongWitness:
				published.Edge = previous.Edge
				err = stage.CompletePinnedWithTombstoneWitnesses(ctx, view, nil, previous, published)
			case tc.unwitnessed:
				err = stage.CompletePinned(ctx, view, nil)
			default:
				err = stage.CompletePinnedWithTombstoneWitnesses(ctx, view, nil, previous, published)
			}
			if floor, found, readErr := rows.GetFloor(old.Snapshot, old.Generation, oldKey); readErr != nil || !found || (floor.HLC != oldFloor.HLC || !floor.Expiration.Equal(oldFloor.Expiration)) {
				t.Fatalf("old pinned D4 = %+v/%t/%v", floor, found, readErr)
			}
			if pins := db.StorageObservation().GraphReadViews; pins != 1 {
				t.Fatalf("selected completion retained %d pins, want only the old caller pin", pins)
			}
			if tc.wrongWitness || tc.unwitnessed && optedIn || tc.cancelled || tc.elapsedDecode || tc.laterPin {
				wantErr := graphstore.ErrInvalidRow
				switch {
				case tc.cancelled:
					wantErr = context.Canceled
				case tc.elapsedDecode:
					wantErr = lookaheadErr
				case tc.laterPin:
					wantErr = graphstore.ErrGenerationChanged
				}
				if !errors.Is(err, wantErr) || !errors.Is(graph.StorageError(), wantErr) || graph.edges != before ||
					graph.AppliedTombstoneWitnesses() != previous || stage.candidate.storage != nil {
					t.Fatalf("failed selected completion did not fence before rebuilding: %v/%v", err, graph.StorageError())
				}
				selectedCut, err := db.Read()
				if err != nil {
					t.Fatal(err)
				}
				recovered := NewGraphCacheWithStaging[string, string](0)
				recovered.applicationClock = func() time.Time { return at }
				if err := errors.Join(recovered.restoreActiveStorage(ctx, rows, selectedCut, mode), selectedCut.Close()); err != nil {
					t.Fatal(err)
				}
				if err := recovered.CompleteStorageRecovery(ctx); err != nil {
					t.Fatal(err)
				}
				if err := recovered.CertifyStorageEdgeTombstones(ctx); err != nil ||
					!recovered.storage.omitsSettledEdgeTombstoneDeadlines || recovered.edgeCausalIdentityCount != 3 {
					t.Fatalf("confirmed selection did not recover its D4 cut: identities=%d err=%v", recovered.edgeCausalIdentityCount, err)
				}
				if tc.elapsedDecode {
					if err := db.WithReadView(func(view *graphstore.ReadView) error {
						floor, found, err := rows.GetFloor(view.Snapshot, view.Generation,
							graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: "elapsed"})
						if err != nil || !found || floor.HLC != earlier {
							t.Fatalf("reopen did not normalize the selected expired Vertex: %+v/%t/%v", floor, found, err)
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}
				return
			}
			if err != nil || graph.StorageError() != nil {
				t.Fatalf("complete selected Graph: %v/%v", err, graph.StorageError())
			}
			wantOmitted := optedIn && !tc.unwitnessed && !tc.elapsedEdgeD4 && !tc.elapsedVertex
			if graph.storage.requestsSettledEdgeTombstoneDeadlineOmission != optedIn ||
				graph.storage.omitsSettledEdgeTombstoneDeadlines != wantOmitted {
				t.Fatalf("selected policy=%t omission=%t, want %t/%t",
					graph.storage.requestsSettledEdgeTombstoneDeadlineOmission, graph.storage.omitsSettledEdgeTombstoneDeadlines, optedIn, wantOmitted)
			}
			wantOmittedD3 := tc.omitBarriers && wantOmitted
			if graph.storage.omitsSettledEdgeBarriers != wantOmittedD3 || (graph.edgeCausalBarriers == nil) != wantOmittedD3 {
				t.Fatalf("selected D3 omission=%t map=%v, want omission=%t", graph.storage.omitsSettledEdgeBarriers, graph.edgeCausalBarriers, wantOmittedD3)
			}
			if wantOmittedD3 {
				_, count := graph.CausalBarrierCounts()
				if count != 2 || stage.candidate.edgeCausalBarriers != nil {
					t.Fatalf("private selected D3 census=%d, map=%v", count, stage.candidate.edgeCausalBarriers)
				}
			}
			heap := graph.edgeTombstoneDeadlines
			if wantOmitted {
				if heap.entries != nil || heap.positions != nil || heap.peak != 0 {
					t.Fatal("selected rebuild materialized the opted-in heap")
				}
			} else {
				got, found := graph.edgeTombstoneLocked(EdgeKey[string]{Tail: isolatedD4.Tail, Head: isolatedD4.Head})
				_, retainedBucketFloor := graph.edgeTombstoneLocked(bucket)
				if !found || !got.matchesFloor(isolatedFloor) || retainedBucketFloor == tc.elapsedEdgeD4 {
					t.Fatalf("compatibility heap has wrong retained deadlines: isolated=%v/%t bucket=%t", got, found, retainedBucketFloor)
				}
			}
			if !tc.unwitnessed && graph.AppliedTombstoneWitnesses() != published {
				t.Fatal("selected D4 proof was not acknowledged")
			}
			bucketBytes := edgeTombstoneEstimatedBytes(bucket)
			if tc.elapsedEdgeD4 {
				bucketBytes = 0
			}
			if want := bucketBytes + edgeTombstoneEstimatedBytes(EdgeKey[string]{Tail: isolatedD4.Tail, Head: isolatedD4.Head}); graph.edgeCausalIdentityCount != 3 ||
				graph.edgeTombstoneDeadlineBytes != want {
				t.Fatalf("selected Edge budget identities=%d bytes=%d, want 3/%d", graph.edgeCausalIdentityCount, graph.edgeTombstoneDeadlineBytes, want)
			}
			if _, _, resident, _ := graph.vertices.PeekResident("isolated"); resident == tc.sparse || graph.VertexCount() != 3 {
				t.Fatalf("selected Vertex descriptor policy changed: resident=%t count=%d", resident, graph.VertexCount())
			}
			if value, found, err := graph.ReadVertex("isolated"); err != nil || !found || value != "isolated" {
				t.Fatalf("restored isolated Vertex = %q/%t/%v", value, found, err)
			}
			if weight, found := graph.GetWeight(bucket.Tail, bucket.Head); !found || weight != 3 {
				t.Fatalf("restored Edge = %v/%t", weight, found)
			}
			if wantOmitted {
				stats := graph.CausalMetadataStats()
				if !stats.OldestEdgeRetentionDeadline.Equal(bucketFloor.Expiration) {
					t.Fatalf("selected Edge minimum=%v, want %v", stats.OldestEdgeRetentionDeadline, bucketFloor.Expiration)
				}
			}
		})
	}
}
