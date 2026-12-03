package graphcache

import (
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestCertifiedEdgeBarrierPoint(t *testing.T) {
	stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
	now := time.Unix(2000, 0).UTC()
	deadline := now.Add(time.Hour)
	key := func(head string) EdgeKey[string] { return EdgeKey[string]{Tail: "tail", Head: head} }
	stable, raised, cleared, missing := key("stable"), key("raised"), key("cleared"), key("missing")
	retiring := graphstore.EdgeKey[string](key("retiring"))
	retiringID := ContribID{3}
	setupWithMode := func(t *testing.T, mode storageRestoreMode) (*GraphCache[string, string], *graphstore.DB, *graphstore.Rows[string, string]) {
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
		if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
			for edge, barrier := range map[EdgeKey[string]]hlc.Timestamp{stable: stamp(10), raised: stamp(5), cleared: stamp(4)} {
				k := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: edge.Tail, Head: edge.Head}
				if err := rows.PutFloor(w, gen, k, graphstore.Floor{HLC: barrier}); err != nil {
					return err
				}
			}
			k := graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: stable.Tail, Head: stable.Head}
			return errors.Join(
				rows.MarkSourceOrder(w, gen), rows.PutFloor(w, gen, k, graphstore.Floor{HLC: stamp(2), Expiration: deadline}),
				rows.PutVertex(w, gen, retiring.Tail, graphstore.Vertex[string]{}),
				rows.PutVertex(w, gen, retiring.Head, graphstore.Vertex[string]{}),
				rows.PutEdge(w, gen, retiring, graphstore.Edge{HLC: stamp(5)}),
				rows.ReplaceSource(w, gen, retiring, graphstore.SourceID{ContribID: retiringID}, nil, &graphstore.Source{Weight: 1, HLC: stamp(6)}),
			)
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
			t.Fatal(err)
		}
		graph := NewGraphCacheWithStaging[string, string](time.Hour)
		graph.applicationClock = func() time.Time { return now }
		if err := db.WithReadView(func(view *graphstore.ReadView) error { return graph.restoreActiveStorage(ctx, rows, view, mode) }); err != nil {
			t.Fatal(err)
		}
		if mode.startup() {
			if err := graph.CompleteStorageRecovery(ctx); err != nil {
				t.Fatal(err)
			}
		}
		if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
			t.Fatal(err)
		}
		return graph, db, rows
	}
	setup := func(t *testing.T) (*GraphCache[string, string], *graphstore.DB, *graphstore.Rows[string, string]) {
		t.Helper()
		return setupWithMode(t, restoreStorageDefault)
	}
	state := func(graph *GraphCache[string, string], key EdgeKey[string]) causalState {
		graph.mu.Lock()
		defer graph.mu.Unlock()
		return graph.edgeCausalStateLocked(key.Tail, key.Head)
	}
	elect := func(graph *GraphCache[string, string]) {
		graph.mu.Lock()
		defer graph.mu.Unlock()
		graph.storage.readsSettledEdgeBarrierPoints = true
	}

	t.Run("acknowledged cut and independently owned edits", func(t *testing.T) {
		ctx := t.Context()
		graph, db, rows := setup(t)
		old, err := db.Read()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = old.Close() })
		checkPoint := func(view *graphstore.ReadView, edge EdgeKey[string], want hlc.Timestamp, wantErr error) {
			t.Helper()
			graph.mu.Lock()
			defer graph.mu.Unlock()
			got, err := graph.appliedEdgeBarrierFromCutLocked(ctx, view, edge)
			if got != want || !errors.Is(err, wantErr) {
				t.Fatalf("%v D3 = %v/%v, want %v/%v", edge, got, err, want, wantErr)
			}
		}
		checkCurrent := func(edge EdgeKey[string], want hlc.Timestamp, wantErr error) {
			t.Helper()
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				checkPoint(view, edge, want, wantErr)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		// An unelected bound cache still uses the compatibility projection.
		delete(graph.edgeCausalBarriers, stable)
		if got := state(graph, stable); got.unavailable || got.barrier != (hlc.Timestamp{}) {
			t.Fatalf("default state consulted durable D3: %+v", got)
		}
		elect(graph)
		if got := state(graph, stable); got.unavailable || got.barrier != stamp(10) ||
			!got.tombstone.matchesFloor(graphstore.Floor{HLC: stamp(2), Expiration: deadline}) {
			t.Fatalf("exact state changed the D4 floor or missed D3: %+v", got)
		}
		checkPoint(old, missing, hlc.Timestamp{}, nil)
		if graph.AddEdgeWithExpirationContribHLC(stable.Tail, stable.Head, 1, time.Time{}, ContribID{1}, stamp(9)) {
			t.Fatal("raw Add passed the retained D3 with an absent compatibility entry")
		}
		if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
			w.Put(append(graphstore.ServicePrefix(gen), 0xab), []byte("unrelated service row"))
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		checkCurrent(stable, stamp(10), nil)
		checkPoint(old, stable, stamp(10), nil)

		putOutcomes, put, err := graph.PutEdgesCapturingStorageEffects(ctx, []EdgeItem[string]{
			{Tail: raised.Tail, Head: raised.Head, CausalBarrier: true},
		}, stamp(11), nil, true)
		if err != nil || len(putOutcomes) != 1 || putOutcomes[0] != PutOutcomeExpired {
			t.Fatalf("stage D3 replacement: %v/%v", putOutcomes, err)
		}
		deleteOutcomes, removed, err := graph.DeleteEdgesCapturingRemovals(ctx, []EdgeKey[string]{cleared}, stamp(12), deadline, true)
		if err != nil || len(deleteOutcomes) != 1 || !deleteOutcomes[0].Accepted {
			t.Fatalf("stage D3 removal: %v/%v", deleteOutcomes, err)
		}
		delete(graph.edgeCausalBarriers, raised)
		graph.edgeCausalBarriers[cleared] = stamp(4)
		checkPoint(old, raised, stamp(11), nil)
		checkPoint(old, cleared, hlc.Timestamp{}, nil)
		checkPoint(old, stable, stamp(10), nil)

		putKeys := StorageKeys[string]{Edges: []EdgeKey[string]{raised}, EdgeRemovals: put.Removals, SkipImplicitVertices: true}
		deleteKeys := StorageKeys[string]{Edges: []EdgeKey[string]{cleared}, EdgeRemovals: removed, SkipImplicitVertices: true}
		write := func(keys StorageKeys[string], reject error) (graphstore.TombstoneWitnesses, graphstore.TombstoneWitnesses, error) {
			expected := graph.AppliedTombstoneWitnesses()
			published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
				if err := graph.StoreRows(ctx, rows, snap, w, gen, keys); err != nil {
					return err
				}
				return reject
			}, nil, expected)
			return expected, published, err
		}
		refused := errors.New("definite WAL refusal")
		if _, _, err := write(putKeys, refused); !errors.Is(err, refused) {
			t.Fatalf("refused D3 publication: %v", err)
		}
		checkCurrent(raised, stamp(11), nil)
		checkCurrent(cleared, hlc.Timestamp{}, nil)

		expected, published, err := write(putKeys, nil)
		if err != nil || expected.Edge == published.Edge {
			t.Fatalf("same-count D3 replacement publication: %v", err)
		}
		checkPoint(old, raised, stamp(11), nil)
		checkCurrent(raised, hlc.Timestamp{}, graphstore.ErrGenerationChanged)
		if got := state(graph, raised); !got.unavailable || graph.StorageError() != nil {
			t.Fatalf("unacknowledged cut was served or fenced: %+v/%v", got, graph.StorageError())
		}
		if err := graph.StorageEdgeWritePublished(expected.Edge, published.Edge, putKeys); err != nil {
			t.Fatal(err)
		}
		if graph.storage.hasPendingEdgeFloor(raised) || !graph.storage.hasPendingEdgeFloor(cleared) {
			t.Fatal("D3 acknowledgement released an unrelated original owner")
		}
		checkPoint(old, raised, hlc.Timestamp{}, graphstore.ErrGenerationChanged)
		checkCurrent(raised, stamp(11), nil)
		checkCurrent(cleared, hlc.Timestamp{}, nil)

		expected, published, err = write(deleteKeys, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := graph.StorageEdgeWritePublished(expected.Edge, published.Edge, deleteKeys); err != nil {
			t.Fatal(err)
		}
		if graph.storage.pendingEdgeFloors != nil {
			t.Fatal("published D3 owner remained pending")
		}
		checkCurrent(cleared, hlc.Timestamp{}, nil)

		_, contribution, err := graph.ApplyContributionDeletesCapturingRows([]EdgeContributionKey[string]{
			{Tail: cleared.Tail, Head: cleared.Head, ContribID: ContribID{2}},
		}, stamp(13), deadline, true)
		if err != nil || contribution == nil || !graph.storage.hasContributionEdgeDependencyLocked(cleared) {
			t.Fatalf("stage overlapping Contribution owner: %v", err)
		}
		checkCurrent(cleared, hlc.Timestamp{}, errStoredEdgeAddNeedsOwner)
		checkCurrent(stable, stamp(10), nil)
		if got := state(graph, cleared); !got.unavailable || graph.StorageError() != nil {
			t.Fatalf("overlapping Contribution owner was served or fenced: %+v/%v", got, graph.StorageError())
		}
	})

	t.Run("unowned compatibility write", func(t *testing.T) {
		graph, _, _ := setup(t)
		elect(graph)
		if !graph.ApplyEdgeCausalBarrierHLC(stable.Tail, stable.Head, stamp(20)) {
			t.Fatal("the established raw compatibility writer was refused")
		}
		if got := state(graph, stable); got.unavailable || got.barrier != stamp(20) || graph.storage.readsSettledEdgeBarrierPoints {
			t.Fatalf("the raw reader missed an unowned newer compatibility floor: %+v", got)
		}
	})

	t.Run("unowned compatibility removal", func(t *testing.T) {
		graph, _, _ := setup(t)
		elect(graph)
		outcomes := graph.DeleteEdgesHLCDecisions([]EdgeKey[string]{stable}, stamp(20), deadline)
		if len(outcomes) != 1 || !outcomes[0].Accepted {
			t.Fatalf("the established raw compatibility Delete was refused: %v", outcomes)
		}
		if got := state(graph, stable); got.unavailable || got.barrier != (hlc.Timestamp{}) || graph.storage.readsSettledEdgeBarrierPoints {
			t.Fatalf("the raw reader missed an unowned D3 removal: %+v", got)
		}
	})

	t.Run("unowned Contribution retirement", func(t *testing.T) {
		graph, _, _ := setup(t)
		elect(graph)
		outcomes, err := graph.DeleteEdgeContributionsHLCDecisions([]EdgeContributionKey[string]{
			{Tail: retiring.Tail, Head: retiring.Head, ContribID: retiringID},
		}, stamp(20), deadline)
		if err != nil || len(outcomes) != 1 || !outcomes[0].Existed {
			t.Fatalf("the established raw compatibility Contribution Delete was refused: %v/%v", outcomes, err)
		}
		if got := state(graph, EdgeKey[string](retiring)); got.unavailable || got.barrier != stamp(5) || graph.storage.readsSettledEdgeBarrierPoints {
			t.Fatalf("the raw reader missed an unowned D3 retirement: %+v", got)
		}
	})

	t.Run("no settled map rejects raw producers before apply", func(t *testing.T) {
		ctx := t.Context()
		graph, _, _ := setupWithMode(t, restoreStorageStartup|restoreStorageOmitEdgeBarriersStartup)
		graph.SetCausalMetadataLimits(CausalMetadataLimits{MaxEdgeEntries: graph.CausalMetadataStats().EdgeEntries})
		before := graph.CausalMetadataStats()
		witness := graph.AppliedTombstoneWitnesses()
		edge := EdgeKey[string](retiring)
		items := []EdgeItem[string]{{Tail: edge.Tail, Head: edge.Head, Weight: 3, Expiration: deadline}}
		keys := []EdgeKey[string]{edge}
		if graph.ApplyEdgeCausalBarrierHLC(missing.Tail, missing.Head, stamp(20)) ||
			graph.PutEdgeWithExpirationHLC(edge.Tail, edge.Head, 7, deadline, stamp(20)) ||
			graph.DeleteEdge(edge.Tail, edge.Head) || graph.DeleteEdgeHLC(edge.Tail, edge.Head, stamp(20), deadline) || graph.DeleteEdges(keys) != 0 {
			t.Fatal("a legacy point producer applied with no settled D3 map")
		}
		graph.PutEdgeWithExpiration(edge.Tail, edge.Head, 8, deadline)
		if out, err := graph.PutEdgesWithExpirationOutcomesChecked(items, nil); !errors.Is(err, errStoredEdgeAddNeedsOwner) || len(out) != 1 || out[0] != 0 {
			t.Fatalf("raw Put = %v/%v", out, err)
		}
		if out, err := graph.PutEdgesWithExpirationHLCOutcomesChecked(items, stamp(20), nil); !errors.Is(err, errStoredEdgeAddNeedsOwner) || len(out) != 1 || out[0] != 0 {
			t.Fatalf("raw causal Put = %v/%v", out, err)
		}
		if out, err := graph.DeleteEdgesHLCDecisionsChecked(keys, stamp(20), deadline); !errors.Is(err, errStoredEdgeAddNeedsOwner) || out != nil {
			t.Fatalf("raw causal Delete = %v/%v", out, err)
		}
		if out, err := graph.DeleteEdgeContributionsHLCDecisions([]EdgeContributionKey[string]{
			{Tail: edge.Tail, Head: edge.Head, ContribID: retiringID},
		}, stamp(20), deadline); !errors.Is(err, errStoredEdgeAddNeedsOwner) || out != nil {
			t.Fatalf("raw Contribution Delete = %v/%v", out, err)
		}
		preflight := func([]EdgeKey[string]) error {
			t.Fatal("a legacy prefix producer reached its publication callback")
			return nil
		}
		if out, err := graph.DeleteEdgesByPrefixHLCCheckedKeysWithPreflight(ctx, edge.Tail, "", 1, stamp(20), deadline, preflight); !errors.Is(err, errStoredEdgeAddNeedsOwner) || out != nil {
			t.Fatalf("raw causal prefix Delete = %v/%v", out, err)
		}
		if out, err := graph.DeleteEdgesByPrefixKeysWithPreflight(ctx, edge.Tail, "", 1, preflight); !errors.Is(err, errStoredEdgeAddNeedsOwner) || out != nil {
			t.Fatalf("raw floor-free prefix Delete = %v/%v", out, err)
		}
		if _, _, _, err := graph.flushWatchTick(ctx, deadline); !errors.Is(err, errStoredEdgeAddNeedsOwner) {
			t.Fatalf("raw maintenance entered without a D3 owner: %v", err)
		}
		graph.mu.Lock()
		if graph.setEdgeCausalBarrierLocked(missing, stamp(21)) {
			t.Error("legacy setter allocated a D3 slot")
		}
		graph.clearEdgeCausalBarrierLocked(stable.Tail, stable.Head)
		capacityErr := graph.checkEdgeCausalCapacityLocked(keys)
		graph.mu.Unlock()
		if !errors.Is(capacityErr, errStoredEdgeAddNeedsOwner) || graph.CausalMetadataStats() != before ||
			graph.AppliedTombstoneWitnesses() != witness || graph.edgeCausalBarriers != nil || graph.StorageError() != nil {
			t.Fatalf("raw refusal changed map, accounting, witness or storage health: %v", capacityErr)
		}
		if weight, found := graph.GetWeight(edge.Tail, edge.Head); !found || weight != 1 {
			t.Fatalf("unowned attempts changed the original live bucket: %v/%t", weight, found)
		}
		if got := state(graph, stable); got.unavailable || got.barrier != stamp(10) {
			t.Fatalf("raw producers forgot the untouched durable D3: %+v", got)
		}
	})

	t.Run("explicit replay scratch owns D3 and its capacity", func(t *testing.T) {
		ctx := t.Context()
		graph, _, _ := setupWithMode(t, restoreStorageStartup|restoreStorageOmitEdgeBarriersStartup)
		graph.SetCausalMetadataLimits(CausalMetadataLimits{MaxEdgeEntries: graph.CausalMetadataStats().EdgeEntries})
		if err := graph.CertifyStorageVertexTombstones(ctx); err != nil {
			t.Fatal(err)
		}
		if err := graph.BeginStorageGraphSnapshotReplay(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			graph.mu.Lock()
			defer graph.mu.Unlock()
			graph.releaseVertexFloorReplayLocked()
			graph.releaseEdgeFloorReplayLocked()
		})
		checkedBarrier := func(edge EdgeKey[string]) ([]PutOutcome, error) {
			return graph.PutEdgesWithExpirationHLCOutcomesChecked([]EdgeItem[string]{
				{Tail: edge.Tail, Head: edge.Head, CausalBarrier: true},
			}, stamp(20), nil)
		}
		if out, err := checkedBarrier(stable); err != nil || len(out) != 1 || out[0] != PutOutcomeExpired {
			t.Fatalf("replay did not find the previously counted D3: %v/%v", out, err)
		}
		var capacity *CausalMetadataCapacityError
		if _, err := checkedBarrier(missing); !errors.As(err, &capacity) {
			t.Fatalf("replay admitted an extra D3 identity: %v", err)
		}
		if !graph.ApplyEdgeCausalBarrierHLC(raised.Tail, raised.Head, stamp(21)) || graph.edgeCausalBarriers != nil {
			t.Fatal("explicit replay bypassed scratch for a raw Snapshot barrier")
		}
		if got := state(graph, stable); got.unavailable || got.barrier != stamp(20) {
			t.Fatalf("replay lost an independent scratch barrier: %+v", got)
		}
		if got := state(graph, cleared); got.unavailable || got.barrier != stamp(4) {
			t.Fatalf("replay lost an untouched durable barrier: %+v", got)
		}
		if out, err := graph.DeleteEdgeContributionsHLCDecisions([]EdgeContributionKey[string]{
			{Tail: retiring.Tail, Head: retiring.Head, ContribID: retiringID},
		}, stamp(22), deadline); err != nil || len(out) != 1 || !out[0].Existed {
			t.Fatalf("explicit Contribution replay lost its bucket owner: %v/%v", out, err)
		}
		if got := state(graph, EdgeKey[string](retiring)); got.unavailable || got.barrier != stamp(5) || graph.edgeCausalBarriers != nil {
			t.Fatalf("replay did not transfer the terminal header to scratch: %+v", got)
		}
	})

	t.Run("misidentified predecessor", func(t *testing.T) {
		graph, _, _ := setup(t)
		elect(graph)
		_, _, err := graph.PutEdgesCapturingStorageEffects(t.Context(), []EdgeItem[string]{
			{Tail: raised.Tail, Head: raised.Head, CausalBarrier: true},
		}, stamp(11), nil, true)
		if err != nil {
			t.Fatal(err)
		}
		edit, found := graph.storage.pendingEdgeFloors[raised]
		if !found {
			t.Fatal("missing original pending D3 owner")
		}
		edit.before.barrier = stamp(6)
		graph.storage.pendingEdgeFloors[raised] = edit
		if got := state(graph, raised); !got.unavailable || !errors.Is(graph.StorageError(), graphstore.ErrInvalidRow) {
			t.Fatalf("mismatched original D3 preimage survived: %+v/%v", got, graph.StorageError())
		}
	})

	t.Run("generation export with all accepted D3 owners", func(t *testing.T) {
		ctx := t.Context()
		graph, db, rows := setup(t)
		elect(graph)
		introduced := key("a-first")
		updates := []EdgeItem[string]{
			{Tail: raised.Tail, Head: raised.Head, CausalBarrier: true},
			{Tail: introduced.Tail, Head: introduced.Head, CausalBarrier: true},
		}
		if out, _, err := graph.PutEdgesCapturingStorageEffects(ctx, updates, stamp(11), nil, true); err != nil || len(out) != 2 || out[0] != PutOutcomeExpired || out[1] != PutOutcomeExpired {
			t.Fatalf("stage explicit barriers: %v/%v", out, err)
		}
		if out, _, err := graph.DeleteEdgesCapturingRemovals(ctx, []EdgeKey[string]{cleared}, stamp(12), deadline, true); err != nil || len(out) != 1 || !out[0].Accepted {
			t.Fatalf("stage barrier removal: %v/%v", out, err)
		}
		out, owner, err := graph.ApplyContributionDeletesCapturingRows([]EdgeContributionKey[string]{
			{Tail: retiring.Tail, Head: retiring.Head, ContribID: retiringID},
			{Tail: cleared.Tail, Head: cleared.Head, ContribID: retiringID},
		}, stamp(13), deadline, true)
		if err != nil || len(out) != 2 || !out[0].Existed || !out[1].Accepted || owner == nil || graph.EdgeCount() != 0 {
			t.Fatalf("stage terminal Contribution retirement: %v/%v", out, err)
		}
		if len(graph.storage.pendingEdgeFloors) != 3 || len(graph.storage.contributionEdgeRetirements) != 1 {
			t.Fatal("test requires all applied D3 owners while physical predecessors remain")
		}
		graph.edgeCausalBarriers = nil
		target, err := db.BeginGeneration()
		if err != nil {
			t.Fatal(err)
		}
		defer target.Abort()
		if err := graph.WriteStorageGeneration(ctx, rows, target); err != nil {
			t.Fatal(err)
		}
		if err := target.BuildTombstoneDeadlines(ctx); err != nil {
			t.Fatal(err)
		}
		if err := rows.SealStagedGraph(ctx, target, now); err != nil {
			t.Fatal(err)
		}
		if err := target.Inspect(ctx, func(active, staged graphstore.GenerationRows) error {
			wantSet := map[string]hlc.Timestamp{introduced.Head: stamp(11), raised.Head: stamp(11), retiring.Head: stamp(5), stable.Head: stamp(10)}
			for row, err := range rows.VerifiedEdgeBarriers(ctx, staged, nil) {
				if err != nil {
					return err
				}
				if want, found := wantSet[row.Key.Head]; !found || row.Floor.HLC != want {
					t.Fatalf("staged unexpected D3: %+v", row)
				}
				delete(wantSet, row.Key.Head)
			}
			if len(wantSet) != 0 {
				t.Fatalf("missing staged D3: %v", wantSet)
			}
			floor, found, err := rows.Recovery(active).GetFloor(graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: cleared.Tail, Head: cleared.Head})
			if err != nil || !found || floor.HLC != stamp(4) {
				t.Fatalf("staging wrote the active predecessor: %+v/%t/%v", floor, found, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if graph.edgeCausalBarriers != nil || len(graph.storage.pendingEdgeFloors) != 3 || len(graph.storage.contributionEdgeRetirements) != 1 {
			t.Fatal("generation staging changed the original owners or hydrated D3")
		}
	})
}
