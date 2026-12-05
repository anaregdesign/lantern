package graphcache

import (
	"encoding/binary"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestAppliedContributionDeletesPublishThePhysicalLastSourceOutOfOrder(t *testing.T) {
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
	key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
	now := time.Unix(100, 0).UTC()
	deadline := now.Add(20 * time.Minute)
	stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
	ids := []ContribID{{1}, {2}}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutEdge(w, gen, key, graphstore.Edge{HLC: stamp(2)}),
			rows.ReplaceSource(w, gen, key, graphstore.SourceID{ContribID: ids[0]}, nil, &graphstore.Source{Weight: 1, HLC: stamp(3)}),
			rows.ReplaceSource(w, gen, key, graphstore.SourceID{ContribID: ids[1]}, nil, &graphstore.Source{Weight: 1, HLC: stamp(4)}),
			rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: key.Tail, Head: "other"},
				graphstore.Floor{HLC: stamp(1), Expiration: deadline}),
			rows.MarkSourceOrder(w, gen),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	pinned, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pinned.Close() })
	initialSelection, err := rows.SelectedEdgeSources(ctx, pinned, key)
	if err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](time.Hour)
	graph.applicationClock = func() time.Time { return now }
	if err := graph.RestoreStorage(ctx, rows, pinned); err != nil {
		t.Fatal(err)
	}
	if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	apply := func(id ContribID, at int64) *AppliedContributionDeletes[string, string] {
		t.Helper()
		result, owner, err := graph.ApplyContributionDeletesCapturingRows([]EdgeContributionKey[string]{
			{Tail: key.Tail, Head: key.Head, ContribID: id},
		}, stamp(at), now.Add(time.Hour), false)
		if err != nil || len(result) != 1 || !result[0].Accepted || !result[0].Existed {
			t.Fatalf("applied point Delete = %+v/%v", result, err)
		}
		return owner
	}
	write := func(owner *AppliedContributionDeletes[string, string], refuse error) error {
		t.Helper()
		expected := graph.AppliedTombstoneWitnesses()
		published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := owner.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{}); err != nil {
				return err
			}
			return refuse
		}, nil, expected)
		if err != nil {
			return err
		}
		return graph.StorageContributionEdgeFloorsPublished(expected.Edge, published.Edge, owner)
	}
	first, second := apply(ids[0], 5), apply(ids[1], 6)
	if _, count := graph.CausalBarrierCounts(); count != 1 || graph.storage.pendingContributionDeletes[key] != 2 {
		t.Fatalf("applied terminal floor or dependency missing: %d/%v", count, graph.storage.pendingContributionDeletes)
	}
	refused := errors.New("definite point WAL refusal")
	if err := write(first, refused); !errors.Is(err, refused) {
		t.Fatalf("first publication = %v", err)
	}
	if err := write(second, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		selected, err := rows.SelectedEdgeSources(ctx, view, key)
		if err != nil {
			return err
		}
		header, present := selected.Header()
		if selected == initialSelection || !present || header != (graphstore.Edge{HLC: stamp(2)}) {
			t.Fatalf("nonterminal out-of-order repair did not advance the same Edge's Source selection: %+v/%t", header, present)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, count := graph.CausalBarrierCounts(); graph.storage.pendingContributionDeletes[key] != 1 || count != 1 ||
		graph.storage.edgeFloors.Load().census.Barriers != 0 {
		t.Fatalf("second writer confused applied and physical retirement: %d/%+v", count, graph.storage.edgeFloors.Load().census)
	}
	if err := write(first, nil); err != nil {
		t.Fatal(err)
	}
	if graph.storage.pendingContributionDeletes != nil || graph.storage.edgeFloors.Load().census.Barriers != 1 {
		t.Fatalf("physical retirement was not acknowledged: %+v", graph.storage.edgeFloors.Load().census)
	}
	graph.edgeCausalBarriers = nil
	graph.edgeTombstoneDeadlines = indexedCausalDeadlineHeap[EdgeKey[string], hlc.Timestamp]{}
	if _, count := graph.CausalBarrierCounts(); count != 1 || !graph.CausalMetadataStats().OldestEdgeRetentionDeadline.Equal(deadline) {
		t.Fatal("stable metrics did not use the confirmed Edge census")
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		if matches, err := graph.MatchesCleanStorageGeneration(ctx, rows, view); err != nil || !matches {
			t.Fatalf("stable Snapshot proof used resident floors: %t/%v", matches, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if floor, found, err := rows.GetFloor(pinned.Snapshot, pinned.Generation,
		graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: key.Tail, Head: key.Head}); found || floor != (graphstore.Floor{}) || err != nil {
		t.Fatalf("old pin acquired a new barrier: %+v/%t/%v", floor, found, err)
	}
}

func TestSettledContributionRetirementChecksOnlyRequestedOmittedEndpoints(t *testing.T) {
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
	masked := graphstore.EdgeKey[string]{Tail: "shared", Head: "retired"}
	shared := graphstore.EdgeKey[string]{Tail: "shared", Head: "still-live"}
	disjoint := graphstore.EdgeKey[string]{Tail: "unrelated", Head: "remote"}
	removed := graphstore.EdgeKey[string]{Tail: shared.Tail, Head: "ordinary-delete"}
	stamp := func(at int64) hlc.Timestamp { return hlc.Timestamp{WallNs: at} }
	now := time.Unix(100, 0)
	due := now.Add(time.Hour)
	initial := graphstore.Source{Weight: 1, HLC: stamp(1)}
	id := graphstore.SourceID{ContribID: ContribID{1}}
	elapsed := graphstore.Source{Weight: 2, HLC: stamp(2), Expiration: due}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for _, key := range []string{masked.Tail, masked.Head, shared.Head, disjoint.Tail, disjoint.Head, removed.Head} {
			if err := rows.PutVertex(w, gen, key, graphstore.Vertex[string]{Value: key, HLC: stamp(1)}); err != nil {
				return err
			}
		}
		return errors.Join(
			rows.PutEdge(w, gen, masked, graphstore.Edge{HLC: stamp(1)}),
			rows.ReplaceSource(w, gen, masked, id, nil, &initial),
			rows.ReplaceSource(w, gen, masked, graphstore.SourceID{ContribID: ContribID{2}}, nil, &elapsed),
			putTestResetEdge(rows, w, gen, shared, graphstore.Edge{HLC: stamp(1)}, initial),
			putTestResetEdge(rows, w, gen, disjoint, graphstore.Edge{HLC: stamp(1)}, initial),
			putTestResetEdge(rows, w, gen, removed, graphstore.Edge{HLC: stamp(1)}, initial),
			rows.MarkSourceOrder(w, gen),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](time.Hour)
	graph.RetainDanglingEdgeHistory()
	graph.applicationClock = func() time.Time { return now }
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return graph.RestoreGraphOnlyStorageForServing(ctx, rows, view)
	}); err != nil {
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
	if !graph.vertices.Detach(shared.Tail) || !graph.vertices.Detach(disjoint.Tail) {
		t.Fatal("expected connected Vertex descriptors before test omission")
	}
	now = due
	result, owner, err := graph.ApplyContributionDeletesCapturingRows([]EdgeContributionKey[string]{
		{Tail: masked.Tail, Head: masked.Head, ContribID: id.ContribID},
	}, stamp(3), now.Add(time.Hour), false)
	if err != nil || owner == nil || len(result) != 1 || !result[0].Existed {
		t.Fatalf("apply exact Contribution Delete: %v/%v", result, err)
	}
	expected := graph.AppliedTombstoneWitnesses()
	published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return owner.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{})
	}, nil, expected)
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.StorageContributionEdgeFloorsPublished(expected.Edge, published.Edge, owner); err != nil {
		t.Fatal(err)
	}
	if !graph.storage.contributionEdgeRetirements[EdgeKey[string](masked)].before.present || len(graph.storage.pendingContributionDeletes) != 0 {
		t.Fatal("the test needs a settled retirement with only expired physical Sources")
	}
	putVertex := func(key string) (*VertexPutTransaction[string, string], error) {
		return graph.BeginGraphOnlyVertexPut(ctx, []VertexItem[string, string]{{Key: key, Value: "updated"}}, stamp(4), false, nil)
	}
	tx, err := putVertex(disjoint.Tail)
	if err != nil || tx == nil {
		t.Fatalf("disjoint omitted Vertex could not acquire its exact preimage: %v/%v", tx, err)
	}
	tx.Abort()
	ordinaryKey := EdgeKey[string](removed)
	ordinary, ordinaryOwner, err := graph.DeleteEdgesCapturingRemovals(ctx, []EdgeKey[string]{ordinaryKey}, stamp(4), time.Time{}, true)
	if err != nil || len(ordinary) != 1 || !ordinary[0].Existed {
		t.Fatalf("ordinary removal next to retained C2 = %v/%v", ordinary, err)
	}
	if value, found, err := graph.ReadVertex(shared.Tail); err != nil || !found || value != shared.Tail {
		t.Fatalf("Vertex with pending ordinary removal and acknowledged C2 = %q/%t/%v", value, found, err)
	}
	ordinaryKeys := StorageKeys[string]{Edges: []EdgeKey[string]{ordinaryKey}, EdgeRemovals: ordinaryOwner, SkipImplicitVertices: true}
	expected = graph.AppliedTombstoneWitnesses()
	published, err = db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return graph.StoreRows(ctx, rows, snap, w, gen, ordinaryKeys)
	}, nil, expected)
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.StorageEdgeWritePublished(expected.Edge, published.Edge, ordinaryKeys); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		if _, found, err := rows.GetEdge(view.Snapshot, view.Generation, masked); err != nil || !found {
			t.Fatalf("ordinary acknowledgment removed the retained C2 header: %t/%v", found, err)
		}
		return rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, removed)
	}); err != nil {
		t.Fatal(err)
	}
	tx, err = putVertex(shared.Tail)
	if err != nil || tx == nil {
		t.Fatalf("overlapping omitted Vertex could not acquire its exact Put preimage: %v/%v", tx, err)
	}
	if got := tx.Result().Outcomes; len(got) != 1 || got[0] != PutOutcomeAppliedAndLive {
		t.Errorf("Put outcome at overlapping Vertex = %v", got)
	}
	tx.Abort()
	deleted, err := graph.BeginGraphOnlyVertexDelete(ctx, []string{shared.Tail}, stamp(4), time.Time{})
	if err != nil || deleted == nil {
		t.Fatalf("overlapping omitted Vertex could not acquire its exact Delete preimage: %v/%v", deleted, err)
	}
	if got := deleted.Result(); len(got) != 1 || !got[0].Accepted || !got[0].Existed {
		t.Errorf("Delete outcome at overlapping Vertex = %v", got)
	}
	deleted.Abort()
	putSharedEdge := func(protected bool) error {
		_, _, err := graph.PutEdgesCapturingStorageEffectsOnCleanCut(ctx,
			[]EdgeItem[string]{{Tail: shared.Tail, Head: shared.Head, Weight: 3, NoEndpointCreation: protected}}, stamp(4), nil, true)
		return err
	}
	for _, protected := range []bool{false, true} {
		if err := putSharedEdge(protected); !errors.Is(err, ErrStoredVertexPutPreimage) || graph.StorageError() != nil {
			t.Fatalf("protected=%t Put could not distinguish the acknowledged overlap: %v", protected, err)
		}
	}
	// An unowned physical Edge at the same endpoint cannot hide behind the
	// known retirement. This is deliberately outside the publication API.
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return putTestResetEdge(rows, w, gen, graphstore.EdgeKey[string]{Tail: shared.Tail, Head: "drift"}, graphstore.Edge{HLC: stamp(1)}, initial)
	}); err != nil {
		t.Fatal(err)
	}
	if err := putSharedEdge(true); !errors.Is(err, graphstore.ErrInvalidRow) || !errors.Is(graph.StorageError(), graphstore.ErrInvalidRow) {
		t.Fatalf("unexplained incidence did not fence the cut: %v", err)
	}
}

func TestContributionRetirementOutlivesPointWALUntilSelectionOrExpiry(t *testing.T) {
	for _, mode := range []string{"online expiry", "dense selection"} {
		t.Run(mode, func(t *testing.T) {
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
			key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
			targetID, elapsedID := graphstore.SourceID{ContribID: ContribID{1}}, graphstore.SourceID{ContribID: ContribID{2}}
			now := time.Unix(100, 0).UTC()
			at := now.Add(time.Hour)
			stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				return errors.Join(
					rows.PutVertex(w, gen, key.Tail, graphstore.Vertex[string]{Value: "tail"}),
					rows.PutVertex(w, gen, key.Head, graphstore.Vertex[string]{Value: "head"}),
					rows.PutEdge(w, gen, key, graphstore.Edge{HLC: stamp(2)}),
					rows.ReplaceSource(w, gen, key, targetID, nil, &graphstore.Source{HLC: stamp(3), Weight: 1}),
					rows.ReplaceSource(w, gen, key, elapsedID, nil, &graphstore.Source{HLC: stamp(4), Weight: 2, Expiration: at}),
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
			graph.applicationClock = func() time.Time { return now }
			if err := graph.RestoreStorage(ctx, rows, old); err != nil {
				t.Fatal(err)
			}
			if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
				t.Fatal(err)
			}
			now = at
			result, owner, err := graph.ApplyContributionDeletesCapturingRows([]EdgeContributionKey[string]{
				{Tail: key.Tail, Head: key.Head, ContribID: targetID.ContribID},
			}, stamp(5), now.Add(time.Hour), false)
			if err != nil || len(result) != 1 || !result[0].Existed || graph.EdgeCount() != 0 {
				t.Fatalf("applied last live Source = %+v/%v", result, err)
			}
			expected := graph.AppliedTombstoneWitnesses()
			published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
				return owner.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{})
			}, nil, expected)
			if err != nil {
				t.Fatal(err)
			}
			if err := graph.StorageContributionEdgeFloorsPublished(expected.Edge, published.Edge, owner); err != nil {
				t.Fatal(err)
			}
			retirement, retained := graph.storage.contributionEdgeRetirements[key]
			if !retained || !retirement.before.present || retirement.after.present || retirement.after.barrier != stamp(2) ||
				graph.storage.pendingContributionDeletes != nil || graph.storage.edgeFloors.Load().census.Barriers != 0 {
				t.Fatalf("point WAL lost its logical retirement: %+v/%t", retirement, retained)
			}
			delete(graph.edgeCausalBarriers, key)
			if _, barriers := graph.CausalBarrierCounts(); barriers != 1 {
				t.Fatalf("logical retirement depended on the resident barrier: %d", barriers)
			}
			if mode == "online expiry" {
				if _, _, _, err := graph.reclaimOnlineStorage(ctx, func(work func() error) error { return work() }, now); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := graph.BeginStorageGraphSnapshotReplay(ctx); err != nil {
					t.Fatal(err)
				}
				target, err := db.BeginGeneration()
				if err != nil {
					t.Fatal(err)
				}
				defer target.Abort()
				exported, err := graph.WriteGraphOnlyReplayStorageGeneration(ctx, rows, target)
				if err != nil {
					t.Fatal(err)
				}
				if err := target.BuildTombstoneDeadlines(ctx); err != nil {
					t.Fatal(err)
				}
				projection, err := graph.PrepareGraphOnlyReplayVertexProjection(ctx, target, exported)
				if err != nil {
					t.Fatal(err)
				}
				stage, err := projection.Begin(graph, target)
				if err != nil {
					t.Fatal(err)
				}
				defer stage.Abort()
				expected = graph.AppliedTombstoneWitnesses()
				view, published, selected, err := target.PublishAndPinSealedGraphWithTombstoneWitnesses(ctx, nil, expected)
				if err != nil || !selected {
					t.Fatalf("dense replay selector = %t/%v", selected, err)
				}
				if err := stage.CompletePinned(ctx, view, nil); err != nil {
					t.Fatal(err)
				}
				if err := graph.StorageEdgeTombstonesPublished(expected.Edge, published.Edge); err != nil {
					t.Fatal(err)
				}
			}
			if graph.storage.contributionEdgeRetirements != nil || graph.storage.edgeFloors.Load().census.Barriers != 1 {
				t.Fatal("durable retirement did not replace its accepted overlay")
			}
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, key); err != nil {
					return err
				}
				floors, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), key)
				if err != nil || floors.Barrier != stamp(2) {
					t.Fatalf("selected retirement barrier = %+v/%v", floors, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if source, found, err := rows.GetSource(old.Snapshot, old.Generation, key, elapsedID); err != nil ||
				!found || !source.Expiration.Equal(at) {
				t.Fatalf("retirement changed its older pin: %+v/%t/%v", source, found, err)
			}
		})
	}
}

func TestStoredContributionDeleteStagesOnlyTargetedRows(t *testing.T) {
	t.Run("projected", func(t *testing.T) { checkStoredContributionDeleteStagesOnlyTargetedRows(t, false, false) })
	t.Run("local unprojected", func(t *testing.T) { checkStoredContributionDeleteStagesOnlyTargetedRows(t, true, false) })
	t.Run("replicated unprojected", func(t *testing.T) { checkStoredContributionDeleteStagesOnlyTargetedRows(t, true, true) })
}

func checkStoredContributionDeleteStagesOnlyTargetedRows(t *testing.T, unprojected, replicated bool) {
	t.Helper()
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
	stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n, NodeID: hlc.NodeID{1}} }
	identity := func(i uint32) ContribID {
		var id ContribID
		binary.BigEndian.PutUint32(id[:4], i)
		return id
	}
	const siblings = 2048
	now := time.Unix(1000, 0)
	deadline := now.Add(time.Second)
	pair := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
	emptyPair := graphstore.EdgeKey[string]{Tail: "tail", Head: "last"}
	requested := EdgeContributionKey[string]{Tail: pair.Tail, Head: pair.Head, ContribID: identity(1)}
	missing := EdgeContributionKey[string]{Tail: pair.Tail, Head: pair.Head, ContribID: identity(siblings + 2)}
	last := EdgeContributionKey[string]{Tail: emptyPair.Tail, Head: emptyPair.Head, ContribID: identity(1)}
	barrierKey := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: emptyPair.Tail, Head: emptyPair.Head}
	tombstoneKey := graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: emptyPair.Tail, Head: emptyPair.Head}
	tombstone := graphstore.Floor{HLC: stamp(1), Expiration: deadline.Add(10 * time.Minute)}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		if err := errors.Join(
			rows.PutVertex(w, gen, pair.Tail, graphstore.Vertex[string]{Value: "kept"}),
			rows.PutVertex(w, gen, pair.Head, graphstore.Vertex[string]{}),
			rows.PutVertex(w, gen, emptyPair.Head, graphstore.Vertex[string]{}),
			rows.PutEdge(w, gen, pair, graphstore.Edge{}),
			rows.PutEdge(w, gen, emptyPair, graphstore.Edge{HLC: stamp(1)}),
			rows.PutFloor(w, gen, tombstoneKey, tombstone),
			rows.ReplaceSource(w, gen, pair, graphstore.SourceID{ContribID: requested.ContribID}, nil, &graphstore.Source{Weight: 9, HLC: stamp(2)}),
			rows.ReplaceSource(w, gen, emptyPair, graphstore.SourceID{ContribID: last.ContribID}, nil, &graphstore.Source{Weight: 2, HLC: stamp(2)}),
		); err != nil {
			return err
		}
		for i := uint32(2); i <= siblings+1; i++ {
			if err := rows.ReplaceSource(w, gen, pair, graphstore.SourceID{ContribID: identity(i)}, nil, &graphstore.Source{
				Weight: 1, Expiration: deadline, HLC: stamp(3),
			}); err != nil {
				return err
			}
		}
		return rows.MarkSourceOrder(w, gen)
	}); err != nil {
		t.Fatal(err)
	}
	if err := rows.EnsureIncomingEdgeIndex(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	oldView, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = oldView.Close() })
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	c.applicationClock = func() time.Time { return now }
	mode := restoreStorageSparseStartup | restoreStorageOmitFinite
	if unprojected {
		mode |= restoreStorageOmitEdgeBarriersStartup | restoreStorageOmitEdgeDeadlinesStartup
	}
	if err := c.restoreActiveStorage(ctx, rows, oldView, mode); err != nil {
		t.Fatal(err)
	}
	if err := c.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.CertifyStorageEdgeTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	initialUsage := c.CausalMetadataStats()
	if initialUsage.EdgeEntries != 1 || !initialUsage.OldestEdgeRetentionDeadline.Equal(tombstone.Expiration) {
		t.Fatalf("initial Edge usage = %+v", initialUsage)
	}
	now = deadline
	before := c.edges.bucket(pair.Tail, pair.Head)
	if unprojected {
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			prepareTestUnprojectedEdges(t, c, view, EdgeKey[string](pair), EdgeKey[string](emptyPair))
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if !c.storage.omitsSettledEdgeBarriers || !c.storage.omitsSettledEdgeTombstoneDeadlines || !c.UsesSettledUnprojectedEdgeHeaders() {
			t.Fatal("fixture did not omit the checked headers and floors")
		}
		witness := c.AppliedTombstoneWitnesses()
		absent := EdgeContributionKey[string]{Tail: pair.Tail, Head: "absent", ContribID: missing.ContribID}
		tx, err := c.TryPrepareStoredContributionDeleteOnAbsentEdges(ctx, []EdgeContributionKey[string]{absent, missing}, stamp(4), deadline.Add(time.Hour), !replicated)
		if tx != nil {
			tx.Abort()
			t.Fatal("absence-only stage admitted a mixed batch with a selected Edge")
		}
		if err != nil || c.StorageError() != nil || c.AppliedTombstoneWitnesses() != witness {
			t.Fatalf("absence-only stage changed the cut while declining: %v", err)
		}
		result, write, err := c.ApplyContributionDeletesCapturingRows([]EdgeContributionKey[string]{requested}, stamp(4), deadline.Add(time.Hour), true)
		if result != nil || write != nil || !errors.Is(err, ErrStoredContributionDeletePreimage) ||
			c.StorageError() != nil || c.AppliedTombstoneWitnesses() != witness || len(c.storage.pendingContributionDeletes) != 0 {
			t.Fatalf("unproved graph-first point Delete changed the selected cut: %+v/%v/%v", result, write, err)
		}
		before = nil
	} else {
		before.reader = summaryOnlyReader{c.edges.edgeReader(pair.Tail, pair.Head).load(), t}
	}
	keys := []EdgeContributionKey[string]{requested, missing, requested, last, last}
	storageKeys := StorageKeys[string]{Contributions: keys}
	prepareStored := c.PrepareStoredEdgeContributionDelete
	if replicated {
		prepareStored = c.PrepareStoredReplicatedEdgeContributionDelete
	}
	prepare := func() *EdgeContributionDeleteTransaction[string, string] {
		t.Helper()
		tx, err := prepareStored(ctx, keys, stamp(4), deadline.Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tx.Abort)
		props := tx.Result()
		if !slices.Equal(props.Existed(), []bool{true, false, false, true, false}) || len(props.AcceptedIndexes()) != len(keys) {
			t.Fatalf("stored contribution Delete = %+v", props)
		}
		if got := len(tx.stage.stored[EdgeKey[string](pair)]); got != 1 {
			t.Fatalf("stored plan retained %d source rows for one identity", got)
		}
		base := tx.stage.base
		if unprojected {
			kept := base.stored.edits[EdgeKey[string](pair)]
			retired := base.stored.edits[EdgeKey[string](emptyPair)]
			if !kept.unprojected || !kept.causal.after.present || !retired.unprojected || retired.causal.after.present ||
				!slices.Equal(base.stored.terminalUnprojected, []graphstore.EdgeKey[string]{emptyPair}) {
				t.Fatalf("unprojected Contribution Delete misidentified retained and terminal edits: %+v/%+v", kept, retired)
			}
		}
		head := base.topology[emptyPair.Head]
		tail := base.topology[emptyPair.Tail]
		if len(base.topology) != 2 || head.before != (graphstore.TopologyDegree{In: 1}) || head.before != head.removed ||
			tail.before != (graphstore.TopologyDegree{Out: 2}) || tail.removed != (graphstore.TopologyDegree{Out: 1}) || base.undo.tailsBefore != nil {
			t.Fatalf("terminal Source topology = %+v", base.topology)
		}
		tx.Apply()
		if unprojected && (c.edgeCountLocked() != 1 || c.storage.unprojectedEdgeCount != 1) {
			t.Fatal("terminal contribution Delete changed occupancy by more than the removed header")
		}
		if _, _, resident, _ := c.vertices.PeekResident(emptyPair.Head); !resident {
			t.Fatal("tentative Contribution Delete released its endpoint")
		}
		return tx
	}
	failed := prepare()
	// A raw D3 edit bypasses the applied owner. Even with an unchanged
	// header and Source, the prepared storage edit cannot use that cut.
	if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return rows.PutFloor(w, g, barrierKey, graphstore.Floor{HLC: stamp(3)})
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateRows(ctx, func(g uint64, s *tarp.Snapshot, w graphstore.Writer) error {
		return failed.StoreRows(ctx, rows, s, w, g, storageKeys)
	}); !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("stale Edge causal predecessor = %v", err)
	}
	if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return rows.DeleteFloor(w, g, barrierKey)
	}); err != nil {
		t.Fatal(err)
	}
	// The injected write and its explicit reversal advanced the Edge
	// witness even though the original floor rows are restored.
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		witness, err := view.EdgeTombstoneWitness(ctx)
		if err != nil {
			return err
		}
		return c.StorageEdgeTombstonesPublished(c.appliedEdgeTombstoneWitness(), witness)
	}); err != nil {
		t.Fatal(err)
	}
	survivorID := graphstore.SourceID{ContribID: identity(siblings + 3)}
	survivor := graphstore.Source{HLC: stamp(3), Weight: 17}
	if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return rows.ReplaceSource(w, g, emptyPair, survivorID, nil, &survivor)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateRows(ctx, func(g uint64, s *tarp.Snapshot, w graphstore.Writer) error {
		return failed.StoreRows(ctx, rows, s, w, g, storageKeys)
	}); !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("stale last-Source claim = %v", err)
	}
	if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return rows.ReplaceSource(w, g, emptyPair, survivorID, &survivor, nil)
	}); err != nil {
		t.Fatal(err)
	}
	adjacent := graphstore.EdgeKey[string]{Tail: emptyPair.Tail, Head: "adjacent"}
	if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return putTestResetEdge(rows, w, g, adjacent, graphstore.Edge{}, graphstore.Source{Weight: 3})
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateRows(ctx, func(g uint64, s *tarp.Snapshot, w graphstore.Writer) error {
		return failed.StoreRows(ctx, rows, s, w, g, storageKeys)
	}); !errors.Is(err, graphstore.ErrInvalidRow) || !strings.Contains(err.Error(), "Edge Delete topology preimage changed before publication") {
		t.Fatalf("stale adjacent degree = %v", err)
	}
	if err := db.UpdateRows(ctx, func(g uint64, s *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(rows.DeleteSources(ctx, s, w, g, adjacent), rows.DeleteEdge(w, g, adjacent))
	}); err != nil {
		t.Fatal(err)
	}
	// The existing writer owns the original Source, even if an unprojected
	// header and its first retained Source still match.
	targetID := graphstore.SourceID{ContribID: requested.ContribID}
	original := graphstore.Source{Weight: 9, HLC: stamp(2)}
	newer := graphstore.Source{Weight: 9, HLC: stamp(5)}
	if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return rows.ReplaceSource(w, g, pair, targetID, &original, &newer)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateRows(ctx, func(g uint64, s *tarp.Snapshot, w graphstore.Writer) error {
		return failed.StoreRows(ctx, rows, s, w, g, storageKeys)
	}); !errors.Is(err, graphstore.ErrInvalidRow) || !strings.Contains(err.Error(), "contribution Delete source changed before publication") {
		t.Fatalf("stale requested Source = %v", err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		source, found, err := rows.GetSource(view.Snapshot, view.Generation, pair, targetID)
		if err != nil || !found || !source.Equal(newer) {
			t.Fatalf("refused writer displaced the newer Source: %+v/%t/%v", source, found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return rows.ReplaceSource(w, g, pair, targetID, &newer, &original)
	}); err != nil {
		t.Fatal(err)
	}
	rejected := errors.New("reject before publication")
	if err := db.UpdateRows(ctx, func(g uint64, s *tarp.Snapshot, w graphstore.Writer) error {
		if err := failed.StoreRows(ctx, rows, s, w, g, storageKeys); err != nil {
			return err
		}
		return rejected
	}); !errors.Is(err, rejected) {
		t.Fatalf("staged rejection = %v", err)
	}
	failed.Abort()
	if failed.stage.stored != nil || c.edges.bucket(pair.Tail, pair.Head) != before || c.edgeContributionTombstones.Len() != 0 {
		t.Fatal("aborted contribution Delete changed the cache")
	}
	if usage := c.CausalMetadataStats(); usage != initialUsage {
		t.Fatalf("rejected last-Source transfer changed Edge usage: %+v, want %+v", usage, initialUsage)
	}
	if _, retained := c.edgeCausalBarriers[EdgeKey[string](emptyPair)]; retained {
		t.Fatal("rejected last-Source transfer left a D3 floor")
	}
	// Restoring the injected floor's original absence restores its rows. The
	// two physical edits advanced the witness and the fixture must acknowledge it.
	var previousSelection graphstore.EdgeSourceSelection
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		selection, err := rows.SelectedEdgeSources(ctx, view, pair)
		if err != nil {
			return err
		}
		previousSelection = selection
		witness, err := view.EdgeTombstoneWitness(ctx)
		if err != nil {
			return err
		}
		return c.StorageEdgeTombstonesPublished(c.appliedEdgeTombstoneWitness(), witness)
	}); err != nil {
		t.Fatal(err)
	}
	committed := prepare()
	expected := c.AppliedTombstoneWitnesses()
	published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(g uint64, s *tarp.Snapshot, w graphstore.Writer) error {
		return committed.StoreRows(ctx, rows, s, w, g, storageKeys)
	}, nil, expected)
	if err != nil {
		t.Fatal(err)
	}
	c.StoragePublished(storageKeys)
	if err := c.StorageEdgeTombstonesPublished(expected.Edge, published.Edge); err != nil {
		t.Fatal(err)
	}
	if err := committed.StorageContributionTombstonesPublished(expected.Contribution, published.Contribution, keys); err != nil {
		t.Fatal(err)
	}
	if _, _, resident, _ := c.vertices.PeekResident(emptyPair.Head); resident {
		t.Fatal("terminal durable Contribution Delete retained an isolated endpoint")
	}
	if _, _, resident, _ := c.vertices.PeekResident(emptyPair.Tail); !resident {
		t.Fatal("retained expired Sources lost their endpoint")
	}
	committed.Commit()
	if committed.stage.stored != nil || committed.stage.base.topology != nil {
		t.Fatal("committed contribution Delete retained its source edits")
	}
	kept := c.edges.bucket(pair.Tail, pair.Head)
	if unprojected {
		if kept != nil || c.edgeCausalBarriers != nil || c.edgeTombstoneDeadlines.entries != nil || c.edgeTombstoneDeadlines.positions != nil {
			t.Fatal("staged Contribution Delete rehydrated the retained header or settled floors")
		}
	} else if kept == nil || !kept.cold || len(kept.values) != 0 || kept.fold.Count != siblings || kept.fold.Weight != siblings || !kept.fold.Earliest.Equal(deadline) {
		t.Fatalf("unexpected retained bucket: %+v", kept)
	}
	if c.edges.bucket(emptyPair.Tail, emptyPair.Head) != nil {
		t.Fatal("empty bucket remains in the cache")
	}
	if got := c.edgeCausalIdentityCount; got != 1 {
		t.Fatalf("D3 and D4 retained %d Edge slots after retiring one bucket, want 1", got)
	}
	if old, err := readStoredEdgeCausalPreimage(ctx, rows, oldView, emptyPair); err != nil ||
		!old.present || old.header.HLC != stamp(1) || old.barrier != (hlc.Timestamp{}) || !old.tombstone.matchesFloor(tombstone) {
		t.Fatalf("old reader lost its Edge predecessor: %+v, %v", old, err)
	}
	if _, present, err := rows.GetSource(oldView.Snapshot, oldView.Generation, pair, graphstore.SourceID{ContribID: requested.ContribID}); err != nil || !present {
		t.Fatalf("old reader lost its source: %v, %v", present, err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		s, g := view.Snapshot, view.Generation
		if selected, err := rows.SelectedEdgeSources(ctx, view, pair); err != nil || selected == previousSelection {
			t.Fatalf("removing a Contribution without retiring its header did not advance the Source selection: %v", err)
		}
		if _, present, err := rows.GetSource(s, g, pair, graphstore.SourceID{ContribID: requested.ContribID}); err != nil || present {
			t.Fatalf("deleted source on disk: %v, %v", present, err)
		}
		for _, key := range []EdgeContributionKey[string]{requested, missing, last} {
			floor, present, err := rows.GetFloor(s, g, contributionDeleteFloor(key))
			if err != nil || !present || floor.HLC != stamp(4) {
				t.Fatalf("durable contribution floor: %+v, %v, %v", floor, present, err)
			}
		}
		if header, present, err := rows.GetEdge(s, g, pair); err != nil || !present || header != (graphstore.Edge{}) {
			t.Fatalf("retained header on disk: %+v/%t/%v", header, present, err)
		}
		if _, present, err := rows.GetEdge(s, g, emptyPair); err != nil || present {
			t.Fatalf("empty header on disk: %v, %v", present, err)
		}
		if stats, ready, err := rows.GetTopologyStats(s, g); err != nil || !ready || stats.Edges != 1 || stats.NonemptyTails != 1 {
			t.Fatalf("committed topology: %+v, ready=%v, err=%v", stats, ready, err)
		}
		if before, found, err := rows.GetVertexBytes(oldView.Snapshot, oldView.Generation, emptyPair.Head); err != nil || !found {
			t.Fatalf("old endpoint primary = %+v/%t/%v", before, found, err)
		} else if after, found, err := rows.GetVertexBytes(s, g, emptyPair.Head); err != nil || !found || !slices.Equal(before.Value, after.Value) {
			t.Fatalf("selected endpoint primary = %+v/%t/%v", after, found, err)
		}
		reopened := NewGraphCacheWithStaging[string, string](time.Hour)
		reopened.applicationClock = func() time.Time { return deadline.Add(-time.Nanosecond) }
		if err := reopened.RestoreGraphOnlyStorageForServing(ctx, rows, view); err != nil {
			return err
		}
		if _, _, resident, _ := reopened.vertices.PeekResident(emptyPair.Head); resident || reopened.EdgeCount() != 1 || reopened.VertexCount() != 3 {
			t.Fatal("reopen lost the retained topology or the omitted endpoint")
		}

		floor, present, err := rows.GetFloor(s, g, barrierKey)
		if err != nil || !present || floor.HLC != stamp(1) {
			t.Fatalf("last source lost its Put floor: %+v, %v, %v", floor, present, err)
		}
		floor, present, err = rows.GetFloor(s, g, tombstoneKey)
		if err != nil || !present || floor.HLC != tombstone.HLC || !floor.Expiration.Equal(tombstone.Expiration) {
			t.Fatalf("last source changed independently retained D4: %+v, %v, %v", floor, present, err)
		}
		oldTime, err := rows.EdgeAt(ctx, view.Rows(), pair, deadline.Add(-time.Nanosecond))
		if err != nil || !oldTime.Found || oldTime.Weight != siblings {
			t.Fatalf("unrelated source was physically reclaimed: %+v, %v", oldTime, err)
		}
		atDeadline, err := rows.EdgeAt(ctx, view.Rows(), pair, deadline)
		if err != nil || atDeadline.Found {
			t.Fatalf("expired siblings appeared live: %+v, %v", atDeadline, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestAppliedContributionDeleteRepairPreservesReplacementOfSameIdentity(t *testing.T) {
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
	stamp := func(wall int64) hlc.Timestamp { return hlc.Timestamp{WallNs: wall, NodeID: hlc.NodeID{1}} }
	key := EdgeContributionKey[string]{Tail: "tail", Head: "head", ContribID: ContribID{2}}
	edge := graphstore.EdgeKey[string]{Tail: key.Tail, Head: key.Head}
	id := graphstore.SourceID{ContribID: key.ContribID}
	original := graphstore.Source{Weight: 2, HLC: stamp(1)}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
		return errors.Join(
			rows.PutEdge(writer, gen, edge, graphstore.Edge{}),
			rows.ReplaceSource(writer, gen, edge, id, nil, &original),
			rows.MarkSourceOrder(writer, gen),
		)
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1000, 0)
	deadline := now.Add(time.Second)
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	c.applicationClock = func() time.Time { return now }
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return c.RestoreStorage(ctx, rows, view)
	}); err != nil {
		t.Fatal(err)
	}
	outcomes, plan, err := c.ApplyContributionDeletesCapturingRows([]EdgeContributionKey[string]{key}, stamp(2), deadline, false)
	if err != nil || !slices.Equal(outcomes, DeleteOutcomes{{Accepted: true, Existed: true}}) {
		t.Fatalf("applied Delete = %v, %v", outcomes, err)
	}
	// The Delete is applied in RAM but its durable attempt is rejected.
	// A new committed Source can reuse the identity after the D4 deadline.
	now = deadline
	replacement := graphstore.Source{Weight: 7, HLC: stamp(3)}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return rows.ReplaceSource(w, gen, edge, id, &original, &replacement)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, snapshot *tarp.Snapshot, w graphstore.Writer) error {
		return plan.StoreRows(ctx, rows, snapshot, w, gen, StorageKeys[string]{Contributions: []EdgeContributionKey[string]{key}})
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.WithCommittedSnapshot(func(gen uint64, snapshot *tarp.Snapshot) error {
		got, found, err := rows.GetSource(snapshot, gen, edge, id)
		if err != nil || !found || !got.Equal(replacement) {
			t.Fatalf("repair rewrote the replacement: %+v %t %v", got, found, err)
		}
		floor, found, err := rows.GetFloor(snapshot, gen, contributionDeleteFloor(key))
		if err != nil || !found || floor.HLC != stamp(2) || !floor.Expiration.Equal(deadline) {
			t.Fatalf("repair did not retain the originally applied deadline: %+v %t %v", floor, found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestAppliedContributionDeleteRepairRetiresExactCurrentEdgePredecessor(t *testing.T) {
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
	stamp := func(wall int64) hlc.Timestamp { return hlc.Timestamp{WallNs: wall, NodeID: db.NodeID()} }
	key := EdgeContributionKey[string]{Tail: "tail", Head: "head", ContribID: ContribID{2}}
	edge := graphstore.EdgeKey[string]{Tail: key.Tail, Head: key.Head}
	id := graphstore.SourceID{ContribID: key.ContribID}
	original := graphstore.Source{Weight: 2, HLC: stamp(8)}
	header := graphstore.Edge{HLC: stamp(1), LastOrdinal: 1}
	now := time.Unix(1000, 0)
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutEdge(w, gen, edge, header),
			rows.ReplaceSource(w, gen, edge, id, nil, &original),
			rows.MarkSourceOrder(w, gen),
		)
	}); err != nil {
		t.Fatal(err)
	}
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	c.applicationClock = func() time.Time { return now }
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return c.RestoreStorage(ctx, rows, view)
	}); err != nil {
		t.Fatal(err)
	}
	outcomes, plan, err := c.ApplyContributionDeletesCapturingRows([]EdgeContributionKey[string]{key}, stamp(9), now.Add(time.Hour), false)
	if err != nil || !slices.Equal(outcomes, DeleteOutcomes{{Accepted: true, Existed: true}}) {
		t.Fatalf("applied Delete = %v, %v", outcomes, err)
	}
	if c.edgeCausalIdentityCount != 1 || c.edgeCausalBarriers[EdgeKey[string](edge)] != header.HLC {
		t.Fatal("applied last-Source retirement failed to transfer the bucket HLC")
	}
	// A separate publication advances the Edge register and retains earlier
	// D3/D4 while preserving the original Source that this operation accepted.
	barrier := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: edge.Tail, Head: edge.Head}
	tombstone := graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: edge.Tail, Head: edge.Head}
	nextHeader := graphstore.Edge{HLC: stamp(5), LastOrdinal: 2}
	d4 := graphstore.Floor{HLC: stamp(4), Expiration: now.Add(time.Minute)}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.UpdateEdge(w, gen, edge, nextHeader),
			rows.PutFloor(w, gen, barrier, graphstore.Floor{HLC: stamp(3)}),
			rows.PutFloor(w, gen, tombstone, d4),
		)
	}); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	reject := errors.New("WAL rejected")
	write := func(rejection error) error {
		return db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := plan.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{Contributions: []EdgeContributionKey[string]{key}}); err != nil {
				return err
			}
			return rejection
		})
	}
	checkCut := func(view *graphstore.ReadView, retired bool) error {
		t.Helper()
		want := edgeCausalPreimage{present: true, header: nextHeader, barrier: stamp(3), tombstone: tombstoneEntry{ts: d4.HLC, expiration: d4.Expiration}}
		if retired {
			want.present, want.header, want.barrier = false, graphstore.Edge{}, nextHeader.HLC
		}
		got, err := readStoredEdgeCausalPreimage(ctx, rows, view, edge)
		if err != nil || !got.equal(want) {
			t.Fatalf("committed predecessor = %+v, %v, want %+v", got, err, want)
		}
		source, present, err := rows.GetSource(view.Snapshot, view.Generation, edge, id)
		if err != nil || present == retired || present && !source.Equal(original) {
			t.Fatalf("committed Source = %+v/%t/%v, retired %t", source, present, err, retired)
		}
		return nil
	}
	if err := write(reject); !errors.Is(err, reject) {
		t.Fatalf("refused repair = %v", err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error { return checkCut(view, false) }); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := write(nil); err != nil {
			t.Fatal(err)
		}
		if err := db.WithReadView(func(view *graphstore.ReadView) error { return checkCut(view, true) }); err != nil {
			t.Fatal(err)
		}
	}
	if err := checkCut(old, false); err != nil {
		t.Fatal(err)
	}
}
