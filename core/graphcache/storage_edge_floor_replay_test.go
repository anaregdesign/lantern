package graphcache

import (
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestDenseGraphOnlyReplayRetainsEdgeFloorScratchThroughSelectorRefusal(t *testing.T) {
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
	stamp := func(wall int64) hlc.Timestamp { return hlc.Timestamp{WallNs: wall} }
	key := func(head string) graphstore.EdgeKey[string] {
		return graphstore.EdgeKey[string]{Tail: "tail", Head: head}
	}
	floorKey := func(kind graphstore.FloorKind, head string) graphstore.FloorKey[string] {
		return graphstore.FloorKey[string]{Kind: kind, Tail: key(head).Tail, Head: head}
	}
	now := time.Now().UTC()
	first, later := now.Add(time.Hour), now.Add(2*time.Hour)
	oldD4 := graphstore.Floor{HLC: stamp(1), Expiration: later}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		if err := rows.PutVertex(w, gen, "tail", graphstore.Vertex[string]{}); err != nil {
			return err
		}
		for _, bucket := range []struct {
			head string
			HLC  hlc.Timestamp
		}{{"overlap", stamp(3)}, {"zero header", hlc.Timestamp{}}} {
			if err := errors.Join(
				rows.PutVertex(w, gen, bucket.head, graphstore.Vertex[string]{}),
				rows.PutEdge(w, gen, key(bucket.head), graphstore.Edge{HLC: bucket.HLC, LastOrdinal: 1}),
				rows.ReplaceSource(w, gen, key(bucket.head), graphstore.SourceID{Ordinal: 1}, nil, &graphstore.Source{Weight: 1}),
			); err != nil {
				return err
			}
		}
		return errors.Join(
			rows.MarkSourceOrder(w, gen),
			rows.PutFloor(w, gen, floorKey(graphstore.EdgeBarrier, "delete"), graphstore.Floor{HLC: stamp(2)}),
			rows.PutFloor(w, gen, floorKey(graphstore.EdgeBarrier, "overlap"), graphstore.Floor{HLC: stamp(3)}),
			rows.PutFloor(w, gen, floorKey(graphstore.EdgeTombstone, "barrier"), oldD4),
			rows.PutFloor(w, gen, floorKey(graphstore.EdgeTombstone, "elapsed"), graphstore.Floor{HLC: stamp(1), Expiration: first}),
			rows.PutFloor(w, gen, floorKey(graphstore.EdgeTombstone, "overlap"), oldD4),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](time.Hour)
	graph.applicationClock = func() time.Time { return now }
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return graph.restoreActiveStorage(ctx, rows, view, restoreStorageStartup|restoreStorageOmitEdgeBarriersStartup)
	}); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(graph.CertifyStorageEdgeTombstones(ctx), graph.CertifyStorageVertexTombstones(ctx)); err != nil {
		t.Fatal(err)
	}
	if !graph.storage.omitsSettledEdgeBarriers || graph.edgeCausalBarriers != nil {
		t.Fatal("private startup retained D3 membership")
	}
	_, effects, err := graph.PutEdgesCapturingStorageEffects(ctx, []EdgeItem[string]{
		{Tail: key("unrelated").Tail, Head: "unrelated", CausalBarrier: true},
	}, stamp(5), nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.BeginStorageGraphSnapshotReplay(ctx); !errors.Is(err, graphstore.ErrGenerationChanged) ||
		graph.storage.edgeFloorReplay != nil || graph.StorageError() != nil {
		t.Fatalf("dense replay crossed an unresolved Edge writer: %v", err)
	}
	keys := StorageKeys[string]{Edges: []EdgeKey[string]{key("unrelated")}, EdgeRemovals: effects.Removals, SkipImplicitVertices: true}
	expected := graph.AppliedTombstoneWitnesses()
	published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return graph.StoreRows(ctx, rows, snap, w, gen, keys)
	}, nil, expected)
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.StorageEdgeWritePublished(expected.Edge, published.Edge, keys); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	if err := graph.BeginStorageGraphSnapshotReplay(ctx); err != nil {
		t.Fatal(err)
	}
	replay := graph.storage.edgeFloorReplay
	if replay == nil {
		t.Fatal("dense replay did not acquire a certified Edge scratch")
	}
	graph.edgeTombstoneDeadlines.remove(key("barrier"))
	if matched, err := graph.MatchesStorageGeneration(ctx, rows, old); err != nil || !matched {
		t.Fatalf("an exact replay cut requires the resident Edge maps: %t/%v", matched, err)
	}
	graph.ApplySnapshotEdgeTombstoneHLC(key("delete").Tail, "delete", stamp(4), later)
	if !graph.ApplyEdgeCausalBarrierHLC(key("barrier").Tail, "barrier", stamp(3)) || graph.StorageError() != nil {
		t.Fatalf("could not replay Edge barrier: %v", graph.StorageError())
	}
	if graph.AddEdgeWithExpirationContribHLC(key("unrelated").Tail, "unrelated", 2, time.Time{}, ContribID{1}, stamp(4)) {
		t.Fatal("a lower Add bypassed the unrelated retained barrier")
	}
	if matched, err := graph.MatchesStorageGeneration(ctx, rows, old); err != nil || matched {
		t.Fatalf("the old cut matched newer replay floors: %t/%v", matched, err)
	}
	now = first
	writeImage := func() (*graphstore.Generation, time.Time) {
		t.Helper()
		target, err := db.BeginGeneration()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(target.Abort)
		at, err := graph.WriteGraphOnlyReplayStorageGeneration(ctx, rows, target)
		if err != nil || !at.Equal(first) {
			t.Fatalf("export sample = %v/%v, want %v", at, err, first)
		}
		return target, at
	}
	prepare := func() (*graphstore.Generation, *SelectedStorageRebuild[string, string]) {
		t.Helper()
		target, at := writeImage()
		if err := target.BuildTombstoneDeadlines(ctx); err != nil {
			t.Fatal(err)
		}
		projection, err := graph.PrepareGraphOnlyReplayVertexProjection(ctx, target, at)
		if err != nil {
			t.Fatal(err)
		}
		stage, err := projection.Begin(graph, target)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(stage.Abort)
		return target, stage
	}
	// A different HLC at the same key preserves the staged census and
	// minimum. The replay still has to refuse the inconsistent image.
	wrong, at := writeImage()
	if err := wrong.Apply(func(gen uint64, w graphstore.Writer) error {
		return rows.PutFloor(w, gen, floorKey(graphstore.EdgeBarrier, "overlap"), graphstore.Floor{HLC: stamp(4)})
	}); err != nil {
		t.Fatal(err)
	}
	if err := wrong.BuildTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	if projection, err := graph.PrepareGraphOnlyReplayVertexProjection(ctx, wrong, at); projection != nil || !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("changed Edge D3 survived exact preparation: %v/%v", projection, err)
	}
	wrong.Abort()
	before := graph.CausalMetadataStats()
	target, stage := prepare()
	refused := errors.New("definite selector refusal")
	if view, selected, err := target.PublishAndPinSealedGraph(ctx, func(uint64, uint64, *tarp.Snapshot) error { return refused }); view != nil || selected || !errors.Is(err, refused) {
		t.Fatalf("first selection = %v/%t/%v", view, selected, err)
	}
	stage.Abort()
	if after := graph.CausalMetadataStats(); after != before {
		t.Fatalf("refused selector changed applied causal accounting: %+v, want %+v", after, before)
	}
	if err := graph.BeginStorageGraphSnapshotReplay(ctx); err != nil || graph.storage.edgeFloorReplay != replay {
		t.Fatalf("exact retry lost its original scratch: %v", err)
	}
	if got, err := replay.Floors(ctx, key("delete")); got.Barrier != (hlc.Timestamp{}) ||
		got.Tombstone.HLC != stamp(4) || !got.Tombstone.Expiration.Equal(later) || err != nil {
		t.Fatalf("refused replay lost its D3 clear or D4 postimage: %+v/%v", got, err)
	}
	if !graph.ApplyEdgeCausalBarrierHLC(key("barrier").Tail, "barrier", stamp(6)) {
		t.Fatalf("retry could not raise an existing replay floor: %v", graph.StorageError())
	}
	stale, err := stage.replayVertices.Begin(graph, target)
	if stale != nil {
		stale.Abort()
	}
	if stale != nil || !errors.Is(err, graphstore.ErrGenerationChanged) {
		t.Fatalf("a sealed export survived a same-count scratch edit: %v/%v", stale, err)
	}
	if !graph.ApplyEdgeCausalBarrierHLC(key("second replay").Tail, "second replay", stamp(6)) {
		t.Fatalf("retry could not accept an independent Edge edit: %v", graph.StorageError())
	}
	target.Abort()
	if err := db.Reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := replay.Floors(ctx, key("second replay")); err != nil || got.Barrier != stamp(6) {
		t.Fatalf("reclaim lost the accepted scratch edit: %+v/%v", got, err)
	}
	// Selected accounting must not depend on finding the elapsed D4 as the
	// resident heap minimum. Its original row is still in scratch and old.
	graph.edgeTombstoneDeadlines.remove(key("elapsed"))
	if _, barriers := graph.CausalBarrierCounts(); barriers != 4 {
		t.Fatalf("replay barrier accounting = %d, want 4", barriers)
	}
	if got := graph.CausalMetadataStats().OldestEdgeRetentionDeadline; !got.Equal(first) {
		t.Fatalf("replay minimum followed the resident heap: %v, want retained deadline %v", got, first)
	}
	target, stage = prepare()
	expected = graph.AppliedTombstoneWitnesses()
	view, published, selected, err := target.PublishAndPinSealedGraphWithTombstoneWitnesses(ctx, nil, expected)
	if err != nil || !selected {
		t.Fatalf("dense replay selector = %t/%v", selected, err)
	}
	if err := stage.CompletePinnedWithTombstoneWitnesses(ctx, view, nil, expected, published); err != nil {
		t.Fatal(err)
	}
	if !graph.storage.omitsSettledEdgeBarriers || !graph.storage.readsSettledEdgeBarrierPoints ||
		graph.edgeCausalBarriers != nil || graph.AppliedTombstoneWitnesses() != published {
		t.Fatal("selection failed to acknowledge map-free D3 ownership")
	}
	for _, tt := range []struct {
		head string
		want hlc.Timestamp
	}{{"delete", hlc.Timestamp{}}, {"barrier", stamp(6)}, {"second replay", stamp(6)}, {"unrelated", stamp(5)}} {
		graph.mu.Lock()
		state := graph.edgeCausalStateLocked(key(tt.head).Tail, tt.head)
		graph.mu.Unlock()
		if state.unavailable || state.barrier != tt.want {
			t.Fatalf("selected %s D3 = %+v, want %v", tt.head, state, tt.want)
		}
	}
	if _, err := replay.Floors(ctx, key("barrier")); !errors.Is(err, graphstore.ErrGenerationClosed) || graph.storage.edgeFloorReplay != nil {
		t.Fatalf("selection retained the scratch: %v", err)
	}
	want := graphstore.EdgeFloorCensus{Barriers: 4, Tombstones: 2, OldestDeadline: later}
	if got := graph.storage.edgeFloors.Load().census; got != want || graph.edgeTombstoneDeadlines.Len() != 2 {
		t.Fatalf("selected or resident census = %+v/%d, want %+v", got, graph.edgeTombstoneDeadlines.Len(), want)
	}
	wantBytes := edgeTombstoneEstimatedBytes(key("delete")) + edgeTombstoneEstimatedBytes(key("overlap"))
	for _, head := range []string{"barrier", "delete", "overlap", "second replay", "unrelated"} {
		wantBytes += causalEdgeEstimatedBytes(key(head))
	}
	if got := graph.CausalMetadataStats(); got.EdgeEntries != 5 || got.EdgeEstimatedBytes != wantBytes || !got.OldestEdgeRetentionDeadline.Equal(later) {
		t.Fatalf("selected Edge accounting = %+v, want 5 identities, %d bytes and %v", got, wantBytes, later)
	}
	if got, err := rows.ReadEdgeCausalFloors(ctx, old.Rows(), key("barrier")); got.Barrier != (hlc.Timestamp{}) ||
		!got.Tombstone.Expiration.Equal(later) || got.Tombstone.HLC != oldD4.HLC || err != nil {
		t.Fatalf("retry changed the old selected pin: %+v/%v", got, err)
	}
	if got, err := old.EdgeFloorCensus(ctx); err != nil || got != (graphstore.EdgeFloorCensus{Barriers: 3, Tombstones: 3, OldestDeadline: first}) {
		t.Fatalf("old pin Edge census = %+v/%v", got, err)
	}
}

func TestDenseGraphOnlyReplaySingleEdgeEffectsUseScratch(t *testing.T) {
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
	stamp := func(wall int64) hlc.Timestamp { return hlc.Timestamp{WallNs: wall} }
	now := time.Now().UTC()
	elapsed := graphstore.Floor{HLC: stamp(9), Expiration: now.Add(time.Minute)}
	retained := graphstore.Floor{HLC: stamp(3), Expiration: now.Add(time.Hour)}
	source := ContribID{1}
	cases := []struct {
		head      string
		watermark hlc.Timestamp
		tombstone graphstore.Floor
	}{
		{"put", stamp(1), retained},
		{"born expired", stamp(1), retained},
		{"equal delete", stamp(1), retained},
		{"elapsed higher delete", stamp(1), elapsed},
		{"last source", stamp(6), retained},
		{"floorless last source", hlc.Timestamp{}, graphstore.Floor{}},
		{"untouched", stamp(1), retained},
		{"elapsed untouched Source", stamp(1), retained},
	}
	key := func(head string) graphstore.EdgeKey[string] {
		return graphstore.EdgeKey[string]{Tail: "tail", Head: head}
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		if err := rows.PutVertex(w, gen, "tail", graphstore.Vertex[string]{}); err != nil {
			return err
		}
		for _, tc := range cases {
			edge := key(tc.head)
			value := graphstore.Source{HLC: stamp(7), Weight: 3}
			if tc.head == "elapsed untouched Source" {
				value.Expiration = elapsed.Expiration
			}
			if err := errors.Join(
				rows.PutVertex(w, gen, edge.Head, graphstore.Vertex[string]{}),
				rows.PutEdge(w, gen, edge, graphstore.Edge{HLC: tc.watermark}),
				rows.ReplaceSource(w, gen, edge, graphstore.SourceID{ContribID: source}, nil, &value),
			); err != nil {
				return err
			}
			if tc.tombstone.HLC != (hlc.Timestamp{}) {
				if err := errors.Join(
					rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: edge.Tail, Head: edge.Head},
						graphstore.Floor{HLC: stamp(2)}),
					rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: edge.Tail, Head: edge.Head}, tc.tombstone),
				); err != nil {
					return err
				}
			}
		}
		return rows.MarkSourceOrder(w, gen)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](time.Hour)
	graph.applicationClock = func() time.Time { return now }
	if err := db.WithReadView(func(view *graphstore.ReadView) error { return graph.RestoreStorage(ctx, rows, view) }); err != nil {
		t.Fatal(err)
	}
	if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	if err := graph.BeginStorageGraphSnapshotReplay(ctx); err != nil {
		t.Fatal(err)
	}
	replay := graph.storage.edgeFloorReplay
	graph.edgeCausalBarriers = nil
	graph.edgeTombstoneDeadlines = indexedCausalDeadlineHeap[EdgeKey[string], hlc.Timestamp]{}
	now = elapsed.Expiration.Add(time.Second)
	if !graph.PutEdgeWithExpirationHLC("tail", "put", 5, time.Time{}, stamp(5)) {
		t.Fatalf("live replay Put = %v", graph.StorageError())
	}
	outcomes := graph.PutEdgesWithExpirationHLCOutcomes([]EdgeItem[string]{
		{Tail: "tail", Head: "born expired", Expiration: now, NoEndpointCreation: true},
	}, stamp(5))
	if len(outcomes) != 1 || outcomes[0] != PutOutcomeExpired {
		t.Fatalf("protected replay Put = %v", outcomes)
	}
	shorter := retained
	shorter.Expiration = now.Add(10 * time.Minute)
	graph.ApplySnapshotEdgeTombstoneHLC("tail", "equal delete", retained.HLC, shorter.Expiration)
	graph.ApplySnapshotEdgeTombstoneHLC("tail", "equal delete", retained.HLC, retained.Expiration)
	graph.ApplySnapshotEdgeTombstoneHLC("tail", "elapsed higher delete", stamp(5), retained.Expiration)
	if err := graph.ApplySnapshotEdgeContributionTombstoneHLC(EdgeContributionKey[string]{
		Tail: "tail", Head: "last source", ContribID: source,
	}, stamp(8), retained.Expiration); err != nil {
		t.Fatal(err)
	}
	if err := graph.ApplySnapshotEdgeContributionTombstoneHLC(EdgeContributionKey[string]{
		Tail: "tail", Head: "floorless last source", ContribID: source,
	}, stamp(8), retained.Expiration); err != nil {
		t.Fatal(err)
	}
	different := ContribID{2}
	if graph.AddEdgeWithExpirationContribHLC("tail", "untouched", 11, time.Time{}, different, stamp(1)) {
		t.Fatal("an older Add changed an untouched base Edge")
	}
	if !graph.AddEdgeWithExpirationContribHLC("tail", "new", 11, time.Time{}, different, stamp(10)) {
		t.Fatal("fixture did not create the replay-only Edge")
	}
	if err := graph.StorageError(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		head string
		want graphstore.EdgeCausalFloors
	}{
		{"put", graphstore.EdgeCausalFloors{}},
		{"born expired", graphstore.EdgeCausalFloors{Barrier: stamp(5)}},
		{"equal delete", graphstore.EdgeCausalFloors{Tombstone: shorter}},
		{"elapsed higher delete", graphstore.EdgeCausalFloors{Tombstone: elapsed}},
		{"last source", graphstore.EdgeCausalFloors{Barrier: stamp(6), Tombstone: retained}},
		{"floorless last source", graphstore.EdgeCausalFloors{}},
	} {
		if got, err := replay.Floors(ctx, key(tc.head)); err != nil || got != tc.want {
			t.Fatalf("%s scratch floor = %+v/%v, want %+v", tc.head, got, err, tc.want)
		}
	}
	if graph.edges.bucket("tail", "last source") != nil {
		t.Fatal("the exact C2 did not retire the last Source")
	}
	if err := db.Update(func(gen uint64, _ *tarp.Snapshot, w *tarp.WriteBatch) error {
		w.Put(append(graphstore.ServicePrefix(gen), 42), []byte("advanced during replay"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if _, err := graph.WriteGraphOnlyReplayStorageGeneration(ctx, rows, target); err != nil {
		t.Fatal(err)
	}
	if err := target.Inspect(ctx, func(_, staged graphstore.GenerationRows) error {
		recovery := rows.Recovery(staged)
		floors, err := recovery.EdgeCausalFloors(ctx, key("elapsed higher delete"))
		if err != nil || floors != (graphstore.EdgeCausalFloors{}) {
			t.Fatalf("normalized hidden image kept the elapsed D4: %+v/%v", floors, err)
		}
		for _, tc := range []struct {
			head   string
			header graphstore.Edge
			id     graphstore.SourceID
			weight float32
		}{
			{"untouched", graphstore.Edge{HLC: stamp(1)}, graphstore.SourceID{ContribID: source}, 3},
			{"elapsed higher delete", graphstore.Edge{}, graphstore.SourceID{ContribID: source}, 3},
			{"elapsed untouched Source", graphstore.Edge{HLC: stamp(1)}, graphstore.SourceID{ContribID: source}, 0},
			{"put", graphstore.Edge{HLC: stamp(5)}, graphstore.SourceID{}, 5},
			{"put", graphstore.Edge{HLC: stamp(5)}, graphstore.SourceID{ContribID: source}, 3},
			{"new", graphstore.Edge{}, graphstore.SourceID{ContribID: different}, 11},
		} {
			if got, found, err := recovery.GetEdge(key(tc.head)); err != nil || !found || got != tc.header {
				t.Fatalf("exported %q header = %+v/%t/%v, want %+v", tc.head, got, found, err, tc.header)
			}
			got, found, err := recovery.GetSource(key(tc.head), tc.id)
			if err != nil || found != (tc.weight != 0) || got.Weight != tc.weight {
				t.Fatalf("exported %q Source = %+v/%t/%v, want weight %g", tc.head, got, found, err, tc.weight)
			}
		}
		for _, head := range []string{"last source", "floorless last source"} {
			if _, found, err := recovery.GetEdge(key(head)); err != nil || found {
				t.Fatalf("retired %q exported = %t/%v", head, found, err)
			}
			if _, found, err := rows.Recovery(old.Rows()).GetEdge(key(head)); err != nil || !found {
				t.Fatalf("old pin lost retired %q = %t/%v", head, found, err)
			}
		}
		return ctx.Err()
	}); err != nil {
		t.Fatal(err)
	}
	before := edgeBucketHeader(graph.edges.bucket("tail", "put"))
	replay.Close()
	if graph.PutEdgeWithExpirationHLC("tail", "put", 13, time.Time{}, stamp(10)) ||
		!errors.Is(graph.StorageError(), graphstore.ErrGenerationClosed) ||
		edgeBucketHeader(graph.edges.bucket("tail", "put")) != before {
		t.Fatal("replay continued through the resident projection after losing its scratch")
	}
}

func TestGraphOnlyReplayExportRefusesMissingEdgeWithoutRetirement(t *testing.T) {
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
	original := graphstore.Edge{HLC: hlc.Timestamp{WallNs: 1}, LastOrdinal: 1}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutEdge(w, gen, key, original),
			rows.ReplaceSource(w, gen, key, graphstore.SourceID{Ordinal: 1}, nil, &graphstore.Source{Weight: 4}),
			rows.MarkSourceOrder(w, gen),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](time.Hour)
	if err := db.WithReadView(func(view *graphstore.ReadView) error { return graph.RestoreStorage(ctx, rows, view) }); err != nil {
		t.Fatal(err)
	}
	if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	if err := graph.BeginStorageGraphSnapshotReplay(ctx); err != nil {
		t.Fatal(err)
	}
	graph.mu.Lock()
	graph.removeEdgeBucketLocked(key.Tail, key.Head)
	graph.mu.Unlock()
	revision := db.CommittedRevision()
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if _, err := graph.WriteGraphOnlyReplayStorageGeneration(ctx, rows, target); !errors.Is(err, graphstore.ErrInvalidRow) ||
		!errors.Is(graph.StorageError(), graphstore.ErrInvalidRow) || db.CommittedRevision() != revision {
		t.Fatalf("unowned absence reported success or advanced the selector: %v/%v", err, graph.StorageError())
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		got, found, err := rows.Recovery(view.Rows()).GetEdge(key)
		if err != nil || !found || got != original {
			t.Fatalf("active header after refusal = %+v/%t/%v", got, found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestGraphOnlyDurableEdgeFloorReplayOwnsExactSourceSuffix(t *testing.T) {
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
	now := at
	expiry, deadline := at.Add(time.Minute), at.Add(time.Hour)
	stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
	key := func(head string) EdgeKey[string] { return EdgeKey[string]{Tail: "tail", Head: head} }
	edited, removed, untouched, aging := key("edited"), key("removed"), key("untouched"), key("aging")
	keepID, elapsedID := graphstore.SourceID{ContribID: ContribID{1}}, graphstore.SourceID{ContribID: ContribID{2}}
	initial := graphstore.Edge{HLC: stamp(1), LastOrdinal: 17}
	kept := graphstore.Source{HLC: stamp(8), Weight: 11}
	keptFloorKey := EdgeContributionKey[string]{Tail: "tail", Head: "unchanged-floor", ContribID: ContribID{10}}
	expiredFloorKey := EdgeContributionKey[string]{Tail: "tail", Head: "elapsed-floor", ContribID: ContribID{11}}
	keptFloor := graphstore.Floor{HLC: stamp(5), Expiration: deadline}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for _, vertex := range []string{edited.Tail, edited.Head, removed.Head, untouched.Head, aging.Head} {
			if err := rows.PutVertex(w, gen, vertex, graphstore.Vertex[string]{Value: vertex}); err != nil {
				return err
			}
		}
		for _, edge := range []EdgeKey[string]{edited, removed, untouched, aging} {
			if err := rows.PutEdge(w, gen, edge, initial); err != nil {
				return err
			}
		}
		return errors.Join(
			rows.PutVertex(w, gen, "elapsed-vertex", graphstore.Vertex[string]{Value: "prior", HLC: stamp(7), Expiration: expiry}),
			rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: "elapsed-vertex"}, graphstore.Floor{HLC: stamp(6)}),
			rows.PutVertex(w, gen, "live-vertex", graphstore.Vertex[string]{Value: "retained", HLC: stamp(3), Expiration: deadline}),
			rows.PutFloor(w, gen, contributionDeleteFloor(keptFloorKey), keptFloor),
			rows.PutFloor(w, gen, contributionDeleteFloor(expiredFloorKey), graphstore.Floor{HLC: stamp(6), Expiration: expiry}),
			rows.ReplaceSource(w, gen, edited, graphstore.SourceID{ContribID: ContribID{3}}, nil, &graphstore.Source{HLC: stamp(5), Weight: 7}),
			rows.ReplaceSource(w, gen, edited, elapsedID, nil, &graphstore.Source{HLC: stamp(9), Weight: 9, Expiration: expiry}),
			rows.ReplaceSource(w, gen, edited, graphstore.SourceID{Ordinal: 12}, nil, &graphstore.Source{HLC: stamp(10), Weight: 19}),
			rows.ReplaceSource(w, gen, edited, keepID, nil, &kept),
			rows.ReplaceSource(w, gen, removed, keepID, nil, &graphstore.Source{HLC: stamp(4), Weight: 4}),
			rows.ReplaceSource(w, gen, untouched, keepID, nil, &graphstore.Source{HLC: stamp(6), Weight: 13}),
			rows.ReplaceSource(w, gen, aging, elapsedID, nil, &graphstore.Source{HLC: stamp(6), Weight: 15, Expiration: expiry}),
			rows.MarkIncomingEdgeIndex(w, gen), rows.MarkSourceOrder(w, gen),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(db.EnsureTopologyStats(ctx), db.EnsureTombstoneDeadlines(ctx)); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](0)
	graph.applicationClock = func() time.Time { return now }
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	if err := graph.RestoreGraphOnlyStorageWithConnectedOmission(ctx, rows, old); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(graph.CertifyStorageVertexTombstones(ctx), graph.CertifyStorageEdgeTombstones(ctx), graph.CertifyStorageContributionTombstones(ctx)); err != nil {
		t.Fatal(err)
	}
	prepareTestUnprojectedEdges(t, graph, old, edited, removed, untouched, aging)
	if err := graph.BeginStorageGraphSnapshotReplay(ctx); !errors.Is(err, graphstore.ErrGenerationChanged) {
		t.Fatalf("unqualified mutable replay = %v", err)
	}
	vertices := graph.vertices
	retained := vertices.Count()
	if err := graph.BeginStorageGraphSnapshotFloorReplay(ctx); err != nil {
		t.Fatal(err)
	}
	if graph.vertices != vertices || graph.vertices.Count() != retained || retained >= graph.VertexCount() {
		t.Fatal("Edge-only floor replay materialized its Vertex base")
	}
	if graph.edgeContributionTombstones.Len() != 0 || graph.contributionTombstoneCountLocked() != 2 {
		t.Fatal("Edge-only floor replay materialized its Contribution D4 base")
	}
	vertexReplay, err := graph.BeginStoredSnapshotVertexReplay(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := vertexReplay.Put("live-vertex", "invalid", deadline, stamp(10)); !errors.Is(err, graphstore.ErrGenerationChanged) {
		t.Fatalf("floor-only replay accepted a Vertex Put: %v", err)
	}
	if err := vertexReplay.ApplyBarrier("live-vertex", stamp(10)); !errors.Is(err, graphstore.ErrGenerationChanged) {
		t.Fatalf("floor-only replay accepted a Vertex D3: %v", err)
	}
	if err := vertexReplay.ApplyTombstone("live-vertex", stamp(10), deadline); !errors.Is(err, graphstore.ErrGenerationChanged) {
		t.Fatalf("floor-only replay accepted a Vertex D4: %v", err)
	}
	if err := vertexReplay.Close(); err != nil {
		t.Fatal(err)
	}
	if graph.AddEdgeWithExpirationContribHLC(untouched.Tail, untouched.Head, 99, time.Time{}, ContribID{4}, stamp(11)) {
		t.Fatal("floor-only replay accepted an Add")
	}
	c2 := EdgeContributionKey[string]{Tail: untouched.Tail, Head: untouched.Head, ContribID: keepID.ContribID}
	if err := graph.ApplySnapshotEdgeContributionTombstoneHLC(c2, stamp(11), deadline); !errors.Is(err, graphstore.ErrGenerationChanged) {
		t.Fatalf("floor-only replay accepted a Contribution D4: %v", err)
	}
	if !graph.ApplyEdgeCausalBarrierHLC(edited.Tail, edited.Head, stamp(5)) ||
		!graph.ApplyEdgeCausalBarrierHLC(removed.Tail, removed.Head, stamp(5)) {
		t.Fatalf("could not apply the Edge barriers: %v", graph.StorageError())
	}
	now = expiry
	graph.ApplySnapshotEdgeTombstoneHLC(edited.Tail, edited.Head, stamp(6), deadline)
	if err := graph.StorageError(); err != nil {
		t.Fatal(err)
	}
	if graph.edges.count() != 1 || graph.storage.unprojectedEdgeCount != 2 {
		t.Fatalf("edited Edge partition = %d projected, %d durable", graph.edges.count(), graph.storage.unprojectedEdgeCount)
	}
	bucket := graph.edges.bucket(edited.Tail, edited.Head)
	if !bucket.cold || bucket.values != nil || bucket.fold.Count != 1 {
		t.Fatal("repeated floor hydrated the retained Source suffix")
	}
	export := func() *graphstore.Generation {
		t.Helper()
		target, err := db.BeginGeneration()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(target.Abort)
		if sampled, err := graph.WriteGraphOnlyReplayStorageGeneration(ctx, rows, target); err != nil || !sampled.Equal(now) {
			t.Fatalf("floor-only export = %v/%v", sampled, err)
		}
		if err := target.BuildTombstoneDeadlines(ctx); err != nil {
			t.Fatal(err)
		}
		return target
	}
	tampered := export()
	if err := tampered.Apply(func(gen uint64, w graphstore.Writer) error {
		wrong := kept
		wrong.Weight++
		return rows.ReplaceSource(w, gen, edited, keepID, &kept, &wrong)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := graph.PrepareGraphOnlyReplayVertexProjection(ctx, tampered, now); !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("same-count Source substitution = %v", err)
	}
	tampered.Abort()
	tampered = export()
	if err := tampered.Apply(func(gen uint64, w graphstore.Writer) error {
		wrong := keptFloor
		wrong.HLC = stamp(9)
		return rows.PutFloor(w, gen, contributionDeleteFloor(keptFloorKey), wrong)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := graph.PrepareGraphOnlyReplayVertexProjection(ctx, tampered, now); !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("same-count Contribution D4 substitution = %v", err)
	}
	tampered.Abort()
	target := export()
	projection, err := graph.PrepareGraphOnlyReplayVertexProjection(ctx, target, now)
	if err != nil {
		t.Fatal(err)
	}
	previous := graph.AppliedTombstoneWitnesses()
	begin := func() *SelectedStorageRebuild[string, string] {
		t.Helper()
		stage, err := projection.Begin(graph, target)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(stage.Abort)
		return stage
	}
	stage := begin()
	refused := errors.New("test: refuse scoped replay")
	view, _, selected, err := target.PublishAndPinSealedGraphWithTombstoneWitnesses(ctx,
		func(_, _ uint64, _ *tarp.Snapshot) error { return refused }, previous)
	stage.Abort()
	if view != nil || selected || !errors.Is(err, refused) || graph.storage.unprojectedEdgeCount != 2 ||
		graph.vertices != vertices || graph.VertexCount() != 7 || graph.contributionTombstoneCountLocked() != 2 {
		t.Fatalf("refused scoped replay changed ownership: %v/%t/%v", view, selected, err)
	}
	stage = begin()
	view, published, selected, err := target.PublishAndPinSealedGraphWithTombstoneWitnesses(ctx, nil, previous)
	if err != nil || !selected {
		t.Fatalf("scoped selection = %t/%v", selected, err)
	}
	lineage := view.Lineage()
	if err := stage.CompletePinnedWithTombstoneWitnesses(ctx, view, nil, previous, published); err != nil {
		t.Fatal(err)
	}
	if graph.storage.settledEdgeHeaderLineage != lineage || graph.EdgeCount() != 3 || graph.edges.count() != 1 {
		t.Fatal("selected scope did not rebind the checked partition")
	}
	if graph.edgeContributionTombstones.Len() != 0 || graph.contributionTombstoneCountLocked() != 1 ||
		!graph.contributionTombstoneMinimumLocked().Equal(deadline) ||
		graph.edgeContributionTombstoneBytes != edgeContributionEstimatedBytes(keptFloorKey) {
		t.Fatal("selected scope did not install the durable Contribution D4 census")
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		tail := rows.Recovery(view.Rows())
		if _, found, err := rows.GetVertex(view.Snapshot, view.Generation, "elapsed-vertex"); err != nil || found {
			t.Fatalf("elapsed Vertex survived its exact export deadline = %t/%v", found, err)
		}
		key := graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: "elapsed-vertex"}
		if floor, found, err := tail.GetFloor(key); err != nil || !found || floor.HLC != stamp(7) {
			t.Fatalf("selected Vertex D3 = %+v/%t/%v", floor, found, err)
		}
		if vertex, found, err := rows.GetVertex(view.Snapshot, view.Generation, "live-vertex"); err != nil ||
			!found || vertex.Value != "retained" || vertex.HLC != stamp(3) || !vertex.Expiration.Equal(deadline) {
			t.Fatalf("untouched Vertex = %+v/%t/%v", vertex, found, err)
		}
		if watermark, err := graphstore.VertexExpiryWatermark(ctx, view.Snapshot, view.Generation); err != nil || !watermark.Equal(expiry) {
			t.Fatalf("selected Vertex expiry watermark = %v/%v", watermark, err)
		}
		if floor, found, err := tail.GetFloor(contributionDeleteFloor(keptFloorKey)); err != nil ||
			!found || floor.HLC != keptFloor.HLC || !floor.Expiration.Equal(keptFloor.Expiration) {
			t.Fatalf("untouched Contribution D4 = %+v/%t/%v", floor, found, err)
		}
		if _, found, err := tail.GetFloor(contributionDeleteFloor(expiredFloorKey)); err != nil || found {
			t.Fatalf("elapsed Contribution D4 survived its exact export deadline = %t/%v", found, err)
		}
		if header, found, err := tail.GetEdge(edited); err != nil || !found || header != (graphstore.Edge{LastOrdinal: 17}) {
			t.Fatalf("selected suffix header = %+v/%t/%v", header, found, err)
		}
		if value, found, err := tail.GetSource(untouched, keepID); err != nil || !found || value.Weight != 13 {
			t.Fatalf("untouched durable Source = %+v/%t/%v", value, found, err)
		}
		if header, found, err := tail.GetEdge(aging); err != nil || !found || header != initial {
			t.Fatalf("aging header = %+v/%t/%v", header, found, err)
		}
		if _, found, err := tail.GetSource(aging, elapsedID); err != nil || found {
			t.Fatalf("elapsed Source survived its exact export deadline = %t/%v", found, err)
		}
		if _, found, err := tail.GetEdge(removed); err != nil || found {
			t.Fatalf("selected retirement retained an Edge = %t/%v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, found, err := rows.Recovery(old.Rows()).GetSource(edited, elapsedID); err != nil || !found {
		t.Fatalf("old pin lost an original Source = %t/%v", found, err)
	}
	if vertex, found, err := rows.GetVertex(old.Snapshot, old.Generation, "elapsed-vertex"); err != nil || !found || vertex.Value != "prior" {
		t.Fatalf("old pin lost an original Vertex = %+v/%t/%v", vertex, found, err)
	}
	if _, found, err := rows.Recovery(old.Rows()).GetFloor(contributionDeleteFloor(expiredFloorKey)); err != nil || !found {
		t.Fatalf("old pin lost an original Contribution D4 = %t/%v", found, err)
	}
}
