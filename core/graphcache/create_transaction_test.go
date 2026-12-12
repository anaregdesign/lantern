package graphcache

import (
	"context"
	"errors"
	"math"
	"reflect"
	"slices"
	"sort"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestEdgeCreateTransaction(t *testing.T) {
	now := time.Now()
	ts := hlc.Timestamp{WallNs: now.UnixNano(), Logical: 1, NodeID: hlc.NodeID{1}}
	fixture := func() *GraphCache[string, string] {
		c := NewGraphCacheWithStaging[string, string](time.Hour)
		EnablePrefixIndex(c)
		c.applicationClock = func() time.Time { return now }
		for _, key := range []string{"a", "b", "c", "d"} {
			c.PutVertexWithExpiration(key, "value-"+key, now.Add(time.Hour))
		}
		return c
	}
	t.Run("aligned duplicates and existing endpoints only", func(t *testing.T) {
		c := fixture()
		before := c.SnapshotGraph()
		tx, err := c.BeginEdgeCreate(t.Context(), []EdgeItem[string]{{Tail: "a", Head: "b", Weight: 2}, {Tail: "a", Head: "b", Weight: 9}, {Tail: "a", Head: "missing", Weight: 2}, {Tail: "missing", Head: "missing2", Weight: 2, Expiration: now}}, ts, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Abort()
		result := tx.Result()
		if !reflect.DeepEqual(result, []CreateOutcome{CreateOutcomeCreatedAndLive, CreateOutcomeEdgeExists, CreateOutcomeEndpointNotLive, CreateOutcomeExpired}) {
			t.Fatal(result)
		}
		result[0] = CreateOutcomeExpired
		if tx.Result()[0] != CreateOutcomeCreatedAndLive {
			t.Fatal("result aliases authoritative state")
		}
		tx.Commit()
		tx.Abort()
		assertTransactionPanics(t, tx.Commit)
		if weight, live := c.GetWeight("a", "b"); !live || weight != 2 {
			t.Fatal("duplicate overwrote original creation", weight, live)
		}
		after := c.SnapshotGraph()
		sort.Slice(before.Vertices, func(i, j int) bool { return before.Vertices[i].Key < before.Vertices[j].Key })
		sort.Slice(after.Vertices, func(i, j int) bool { return after.Vertices[i].Key < after.Vertices[j].Key })
		if !reflect.DeepEqual(after.Vertices, before.Vertices) {
			t.Fatal("Create changed endpoint value, TTL or HLC")
		}
		if c.vertices.Has("missing") || c.vertices.Has("missing2") {
			t.Fatal("Create fabricated an endpoint")
		}
	})
	t.Run("collision preserves contributions including zero aggregate", func(t *testing.T) {
		c := fixture()
		c.AddEdgeWithExpirationContrib("a", "b", 3, now.Add(time.Hour), ContribID{1})
		c.AddEdgeWithExpirationContrib("a", "b", -3, now.Add(time.Hour), ContribID{2})
		before := captureStagedDeleteState(c)
		tx, err := c.BeginEdgeCreate(t.Context(), []EdgeItem[string]{{Tail: "a", Head: "b", Weight: 9, Expiration: now.Add(2 * time.Hour)}}, ts, 0)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(tx.Result(), []CreateOutcome{CreateOutcomeEdgeExists}) {
			t.Fatal(tx.Result())
		}
		tx.Commit()
		if !reflect.DeepEqual(captureStagedDeleteState(c), before) {
			t.Fatal("collision altered a live contribution or TTL")
		}
	})
	t.Run("abort restores expired bucket and every index", func(t *testing.T) {
		c := fixture()
		c.AddEdgeWithExpirationContrib("a", "b", 7, now.Add(time.Minute), ContribID{1})
		now = now.Add(2 * time.Minute)
		before := captureStagedDeleteState(c)
		tx, err := c.BeginEdgeCreate(t.Context(), []EdgeItem[string]{{Tail: "a", Head: "b", Weight: 2}, {Tail: "c", Head: "d", Weight: 3}}, ts, 0)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(tx.Result(), []CreateOutcome{CreateOutcomeCreatedAndLive, CreateOutcomeCreatedAndLive}) {
			t.Fatal(tx.Result())
		}
		tx.Abort()
		tx.Abort()
		assertTransactionPanics(t, tx.Commit)
		if after := captureStagedDeleteState(c); !reflect.DeepEqual(after, before) {
			t.Fatalf("abort drift: before=%+v after=%+v", before, after)
		}
	})
	t.Run("final application time controls TTL", func(t *testing.T) {
		c := fixture()
		cut := now.Add(time.Second)
		c.PutVertexWithExpiration("b", "existing", cut)
		samples := 0
		c.applicationClock = func() time.Time { samples++; return cut }
		tx, err := c.BeginEdgeCreate(t.Context(), []EdgeItem[string]{{Tail: "a", Head: "b", Weight: 2}, {Tail: "a", Head: "c", Weight: 2, Expiration: cut}}, ts, 0)
		if err != nil {
			t.Fatal(err)
		}
		if samples != 1 || !reflect.DeepEqual(tx.Result(), []CreateOutcome{CreateOutcomeEndpointNotLive, CreateOutcomeExpired}) {
			t.Fatal(samples, tx.Result())
		}
		tx.Commit()
		if _, live := c.GetWeight("a", "b"); live {
			t.Fatal("expired endpoint was resurrected")
		}
	})
	t.Run("stale causal floor fails before any effects", func(t *testing.T) {
		c := fixture()
		c.DeleteEdgeHLC("c", "d", hlc.Timestamp{WallNs: ts.WallNs + 1, NodeID: ts.NodeID}, now.Add(time.Hour))
		before := captureStagedDeleteState(c)
		if _, err := c.BeginEdgeCreate(t.Context(), []EdgeItem[string]{{Tail: "a", Head: "b", Weight: 1}, {Tail: "c", Head: "d", Weight: 1}}, ts, 0); err == nil {
			t.Fatal("stale conditional creation admitted")
		}
		if !reflect.DeepEqual(captureStagedDeleteState(c), before) {
			t.Fatal("stale batch partially created an earlier Edge")
		}
	})
	t.Run("creation with prefix indexing", func(t *testing.T) {
		c := NewGraphCacheWithStaging[string, string](time.Hour)
		EnablePrefixIndex(c)
		for _, key := range []string{"a", "b"} {
			c.PutVertex(key, key)
		}
		tx, err := c.BeginEdgeCreate(t.Context(), []EdgeItem[string]{{Tail: "a", Head: "b", Weight: 1}}, ts, 0)
		if err != nil {
			t.Fatal(err)
		}
		tx.Commit()
		if value, _ := c.GetWeight("a", "b"); value != 1 {
			t.Fatal(value)
		}
	})
	t.Run("invalid input is rejected before mutation", func(t *testing.T) {
		c := fixture()
		for _, item := range []EdgeItem[string]{{Weight: 0}, {Weight: float32(math.NaN())}, {Weight: float32(math.Inf(1))}, {Weight: 1, ContribID: ContribID{1}}} {
			item.Tail, item.Head = "a", "b"
			if _, err := c.BeginEdgeCreate(t.Context(), []EdgeItem[string]{item}, ts, 0); err == nil {
				t.Fatal("invalid Create input accepted", item)
			}
		}
		if c.edges.edgeCount != 0 {
			t.Fatal("invalid creation changed Edge stats")
		}
		if _, err := NewGraphCache[string, string](time.Hour).BeginEdgeCreate(t.Context(), nil, ts, 0); err == nil {
			t.Fatal("unstaged graph admitted conditional publication")
		}
	})
}

func TestEdgeCreateTransactionNilClose(t *testing.T) {
	var tx *EdgeCreateTransaction[string, string]
	tx.Abort()
	assertTransactionPanics(t, tx.Commit)
}

func TestEdgeCreateTransactionSerializesDeleteAndConcurrentCreate(t *testing.T) {
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	c.PutVertex("a", "a")
	c.PutVertex("b", "b")
	var wg sync.WaitGroup
	var mu sync.Mutex
	created := 0
	for range 16 {
		wg.Go(func() {
			tx, err := c.BeginEdgeCreate(t.Context(), []EdgeItem[string]{{Tail: "a", Head: "b", Weight: 1}}, hlc.Timestamp{}, 0)
			if err != nil {
				t.Error(err)
				return
			}
			result := tx.Result()
			tx.Commit()
			if result[0] == CreateOutcomeCreatedAndLive {
				mu.Lock()
				created++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if created != 1 {
		t.Fatal("local atomic absence admitted multiple creations", created)
	}
	if !c.DeleteVertex("b") {
		t.Fatal("endpoint Delete failed")
	}
	tx, err := c.BeginEdgeCreate(t.Context(), []EdgeItem[string]{{Tail: "a", Head: "b", Weight: 2}}, hlc.Timestamp{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if tx.Result()[0] != CreateOutcomeEndpointNotLive {
		t.Fatal("Delete did not fence Create", tx.Result())
	}
	tx.Commit()
	if c.vertices.Has("b") {
		t.Fatal("Create resurrected a deleted endpoint")
	}
}

func BenchmarkEdgeCreateTransaction(b *testing.B) {
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	EnablePrefixIndex(c)
	c.PutVertex("a", "a")
	c.PutVertex("b", "b")
	item := []EdgeItem[string]{{Tail: "a", Head: "b", Weight: 1}}
	b.ReportAllocs()
	for b.Loop() {
		tx, err := c.BeginEdgeCreate(b.Context(), item, hlc.Timestamp{}, 0)
		if err != nil {
			b.Fatal(err)
		}
		tx.Commit()
		c.DeleteEdge("a", "b")
	}
}

func TestEdgeCreateReplayPreservesAbsenceAndFloors(t *testing.T) {
	now := time.Now()
	ts := hlc.Timestamp{WallNs: now.UnixNano(), NodeID: hlc.NodeID{1}}
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	c.applicationClock = func() time.Time { return now }
	c.PutVertex("a", "a")
	c.PutVertex("b", "b")
	c.DeleteEdgeHLC("a", "b", hlc.Timestamp{WallNs: ts.WallNs + 1, NodeID: ts.NodeID}, now.Add(time.Hour))
	tx, err := c.BeginEdgeCreateReplay(t.Context(), []EdgeItem[string]{{Tail: "a", Head: "b", Weight: 2}, {Tail: "a", Head: "missing", Weight: 2}, {Tail: "a", Head: "b", Weight: 2, Expiration: now}}, ts)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(tx.Result(), CreateOutcomeCreatedAndLive) {
		t.Fatal("replay resurrected rejected/expired/newer-deleted item")
	}
	tx.Commit()
	if _, found := c.GetVertex("missing"); found {
		t.Fatal("replay fabricated endpoint")
	}
	c.AddEdge("b", "a", 3)
	if _, err := c.BeginEdgeCreateReplay(t.Context(), []EdgeItem[string]{{Tail: "b", Head: "a", Weight: 9}}, ts); err == nil {
		t.Fatal("accepted replay overwrote live collision")
	}
	if weight, _ := c.GetWeight("b", "a"); weight != 3 {
		t.Fatal(weight)
	}
}

func TestEdgeCreateWithSparseStoredEndpoints(t *testing.T) {
	for _, mode := range []string{"local", "replay"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			at := time.Unix(100, 0)
			node := hlc.NodeID{1}
			ts := hlc.Timestamp{WallNs: at.UnixNano(), Logical: 1, NodeID: node}
			dir := t.TempDir()
			db, err := graphstore.Open(ctx, dir, node)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if db != nil {
					if err := db.Close(); err != nil {
						t.Error(err)
					}
				}
			})
			rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
			if err != nil {
				t.Fatal(err)
			}
			seeds := map[string]graphstore.Vertex[string]{
				"tail":   {Value: "original tail", HLC: hlc.Timestamp{WallNs: 8}},
				"head":   {Value: "original head", HLC: hlc.Timestamp{WallNs: 9}},
				"unused": {Value: "still isolated", HLC: hlc.Timestamp{WallNs: 10}},
			}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				for key, seed := range seeds {
					if err := rows.PutVertex(w, gen, key, seed); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := rows.BuildSourceOrder(ctx, db); err != nil {
				t.Fatal(err)
			}
			restore := func() *GraphCache[string, string] {
				t.Helper()
				graph := NewGraphCacheWithStaging[string, string](0)
				graph.applicationClock = func() time.Time { return at }
				EnableStorageKeyPrefixIndex(graph)
				if err := db.WithReadView(func(view *graphstore.ReadView) error {
					return graph.restoreActiveStorage(ctx, rows, view, restoreStorageSparseStartup)
				}); err != nil {
					t.Fatal(err)
				}
				if err := graph.CompleteStorageRecovery(ctx); err != nil {
					t.Fatal(err)
				}
				return graph
			}
			graph := restore()
			checkProjection := func(wantResident, wantEdges int) {
				t.Helper()
				if graph.VertexCount() != len(seeds) || graph.vertices.Count() != wantResident ||
					graph.EdgeCount() != wantEdges || graph.dict.len() != wantResident || graph.VertexHLCCount() != 0 {
					t.Fatalf("applied Vertices=%d resident=%d dictionary=%d Edges=%d resident clocks=%d",
						graph.VertexCount(), graph.vertices.Count(), graph.dict.len(), graph.EdgeCount(), graph.VertexHLCCount())
				}
			}
			checkProjection(0, 0)
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if old != nil {
					if err := old.Close(); err != nil {
						t.Error(err)
					}
				}
			})
			items := []EdgeItem[string]{
				{Tail: "tail", Head: "head", Weight: 2},
				{Tail: "head", Head: "head", Weight: 3},
				{Tail: "unused", Head: "tail", Weight: 4, Expiration: at},
				{Tail: "absent", Head: "unused", Weight: 5},
			}
			want := []CreateOutcome{CreateOutcomeCreatedAndLive, CreateOutcomeCreatedAndLive, CreateOutcomeExpired, CreateOutcomeEndpointNotLive}
			scope := StorageKeys[string]{SkipImplicitVertices: true}
			for _, item := range items {
				scope.Edges = append(scope.Edges, EdgeKey[string]{Tail: item.Tail, Head: item.Head})
			}
			begin := func() *EdgeCreateTransaction[string, string] {
				t.Helper()
				makeTx := func(ctx context.Context, items []EdgeItem[string], stamp hlc.Timestamp) (*EdgeCreateTransaction[string, string], error) {
					return graph.BeginEdgeCreate(ctx, items, stamp, 0)
				}
				if mode == "replay" {
					makeTx = graph.BeginEdgeCreateReplay
				}
				tx, err := makeTx(ctx, items, ts)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(tx.Abort)
				if got := tx.Result(); !slices.Equal(got, want) {
					t.Fatalf("Create outcomes = %v, want %v", got, want)
				}
				if graph.vertexCountLocked() != len(seeds) || graph.vertices.Count() != 2 {
					t.Fatal("Create duplicated physical membership or promoted a rejected endpoint")
				}
				for _, key := range []string{"tail", "head"} {
					if _, expiration, present, cold := graph.vertices.PeekResident(key); !present || !cold || !expiration.IsZero() {
						t.Fatalf("accepted endpoint %q did not become a permanent cold descriptor", key)
					}
				}
				return tx
			}
			rejected := errors.New("reject staged Create")
			publish := func(tx *EdgeCreateTransaction[string, string], reject error) error {
				return db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
					if err := tx.StoreRows(ctx, rows, snap, w, gen, scope); err != nil {
						return err
					}
					return reject
				})
			}
			tx := begin()
			if err := publish(tx, rejected); !errors.Is(err, rejected) {
				t.Fatalf("staged rejection = %v", err)
			}
			tx.Abort()
			checkProjection(0, 0)
			if view, err := db.Read(); err != nil {
				t.Fatal(err)
			} else {
				if view.Revision != old.Revision {
					t.Errorf("staged rejection advanced revision from %d to %d", old.Revision, view.Revision)
				}
				if err := view.Close(); err != nil {
					t.Fatal(err)
				}
			}
			tx = begin()
			if err := publish(tx, nil); err != nil {
				t.Fatal(err)
			}
			graph.StoragePublished(scope)
			tx.Commit()
			checkProjection(2, 2)

			rawBefore := make(map[string]graphstore.Vertex[[]byte], len(seeds))
			for key := range seeds {
				got, found, err := rows.GetVertexBytes(old.Snapshot, old.Generation, key)
				if err != nil || !found {
					t.Fatalf("old Vertex %q absent: %v", key, err)
				}
				rawBefore[key] = got
			}
			checkDurable := func(view *graphstore.ReadView, committed bool) {
				t.Helper()
				for key := range seeds {
					raw, found, err := rows.GetVertexBytes(view.Snapshot, view.Generation, key)
					if err != nil || !found || !reflect.DeepEqual(raw, rawBefore[key]) {
						t.Fatalf("Vertex %q diverged from old cut: %+v/%t/%v", key, raw, found, err)
					}
				}
				for i, item := range items {
					key := graphstore.EdgeKey[string](scope.Edges[i])
					requireFound := committed && want[i] == CreateOutcomeCreatedAndLive
					source, found, err := rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{})
					if err != nil || found != requireFound || found && (source.HLC != ts || source.Weight != item.Weight || !source.Expiration.IsZero()) {
						t.Fatalf("stored Source %v = %+v/%t/%v, want accepted=%t", key, source, found, err, requireFound)
					}
				}
			}
			checkDurable(old, false)
			if err := old.Close(); err != nil {
				t.Fatal(err)
			}
			old = nil
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			db = nil
			db, err = graphstore.OpenExisting(ctx, dir, node)
			if err != nil {
				t.Fatal(err)
			}
			graph = restore()
			checkProjection(2, 2)
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				checkDurable(view, true)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			for key, seed := range seeds {
				if got, found := graph.GetVertex(key); !found || got != seed.Value {
					t.Fatalf("reopened Vertex %q = %q/%t", key, got, found)
				}
			}
		})
	}
}

func TestEdgeCreateUsesCertifiedAbsenceAndCausalFloors(t *testing.T) {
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
	stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
	now := time.Unix(100, 0).UTC()
	oldSource := graphstore.Source{HLC: stamp(2), Weight: 2, Expiration: now.Add(time.Minute)}
	retained := graphstore.EdgeKey[string]{Tail: "tail", Head: "retained"}
	occupied := graphstore.EdgeKey[string]{Tail: "tail", Head: "occupied"}
	barrier := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: retained.Tail, Head: retained.Head}
	d4 := graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: retained.Tail, Head: "D4 only"}
	d4Floor := graphstore.Floor{HLC: stamp(7), Expiration: now.Add(time.Hour)}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for _, endpoint := range []string{"tail", "retained", "occupied", "D4 only"} {
			if err := rows.PutVertex(w, gen, endpoint, graphstore.Vertex[string]{Value: endpoint}); err != nil {
				return err
			}
		}
		return errors.Join(
			putTestResetEdge(rows, w, gen, retained, graphstore.Edge{HLC: stamp(2)}, oldSource),
			putTestResetEdge(rows, w, gen, occupied, graphstore.Edge{HLC: stamp(4)}, graphstore.Source{HLC: stamp(4), Weight: 1}),
			rows.ReplaceSource(w, gen, occupied, graphstore.SourceID{ContribID: ContribID{1}}, nil, &graphstore.Source{HLC: stamp(5), Weight: -1}),
			rows.PutFloor(w, gen, barrier, graphstore.Floor{HLC: stamp(6)}),
			rows.PutFloor(w, gen, d4, d4Floor),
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
	if err := graph.RestoreStorageForServing(ctx, rows, old); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	now = oldSource.Expiration
	graph.edgeCausalBarriers = nil
	graph.edgeTombstoneDeadlines = indexedCausalDeadlineHeap[EdgeKey[string], hlc.Timestamp]{}
	for _, head := range []string{retained.Head, d4.Head} {
		items := []EdgeItem[string]{{Tail: "tail", Head: head, Weight: 3}}
		if tx, err := graph.BeginEdgeCreate(t.Context(), items, stamp(5), 0); err == nil {
			tx.Abort()
			t.Fatalf("stale Create ignored a durable floor for %q", head)
		}
		tx, err := graph.BeginEdgeCreateReplay(t.Context(), items, stamp(5))
		if err != nil {
			t.Fatal(err)
		}
		if got := tx.Result(); !slices.Equal(got, []CreateOutcome{CreateOutcomeEdgeExists}) {
			tx.Abort()
			t.Fatalf("replayed stale Create returned %v for %q", got, head)
		}
		tx.Abort()
	}

	stats := graph.CausalMetadataStats()
	graph.SetCausalMetadataLimits(CausalMetadataLimits{MaxEdgeEntries: stats.EdgeEntries})
	stats = graph.CausalMetadataStats()
	oldBucket := graph.edges.bucket(retained.Tail, retained.Head)
	d4Only := EdgeKey[string]{Tail: d4.Tail, Head: d4.Head}
	edges := []EdgeItem[string]{{Tail: retained.Tail, Head: retained.Head, Weight: 3}, {Tail: occupied.Tail, Head: occupied.Head, Weight: 4}, {Tail: d4Only.Tail, Head: d4Only.Head, Weight: 5}}
	scope := StorageKeys[string]{Edges: []EdgeKey[string]{retained, occupied, d4Only}, SkipImplicitVertices: true}
	begin := func() *EdgeCreateTransaction[string, string] {
		t.Helper()
		tx, err := graph.BeginEdgeCreate(t.Context(), edges, stamp(9), 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tx.Abort)
		if got := tx.Result(); !slices.Equal(got, []CreateOutcome{CreateOutcomeCreatedAndLive, CreateOutcomeEdgeExists, CreateOutcomeCreatedAndLive}) {
			t.Fatalf("Create across elapsed and zero aggregate Edges = %v", got)
		}
		return tx
	}
	publish := func(tx *EdgeCreateTransaction[string, string]) error {
		return db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, writer graphstore.Writer) error {
			return tx.StoreRows(ctx, rows, snap, writer, gen, scope)
		})
	}
	tx := begin()
	changed := oldSource
	changed.Expiration = now.Add(time.Minute)
	replaceSource := func(before, after graphstore.Source) {
		t.Helper()
		if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
			return rows.ReplaceSource(writer, gen, retained, graphstore.SourceID{}, &before, &after)
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Only the Source changed. The persisted header, D3, D4 and
	// all resident floor counters still agree with the admitted cut.
	replaceSource(oldSource, changed)
	var refused *tarp.OpError
	if err := publish(tx); !errors.Is(err, graphstore.ErrGenerationChanged) || !errors.As(err, &refused) || refused.Outcome != tarp.NotApplied {
		t.Fatalf("Create on a changed Source cut = %v", err)
	}
	tx.Abort()
	if graph.edges.bucket(retained.Tail, retained.Head) != oldBucket || graph.CausalMetadataStats() != stats {
		t.Fatal("refused Create did not restore its exact local bucket and usage")
	}
	replaceSource(changed, oldSource)
	tx = begin()
	if err := publish(tx); err != nil {
		t.Fatal(err)
	}
	graph.StoragePublished(StorageKeys[string]{Edges: []EdgeKey[string]{retained, d4Only}, SkipImplicitVertices: true})
	tx.Commit()
	if got := graph.CausalMetadataStats(); got != stats {
		t.Fatalf("accepted Create duplicated a retained causal identity: %+v, want %+v", got, stats)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		cut, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), retained)
		if err != nil || cut.Barrier != stamp(6) {
			t.Fatalf("Create modified its retained D3: %+v/%v", cut, err)
		}
		cut, err = rows.ReadEdgeCausalFloors(ctx, view.Rows(), d4Only)
		if err != nil || cut.Tombstone != d4Floor {
			t.Fatalf("Create modified its retained D4: %+v/%v", cut, err)
		}
		got, found, err := rows.GetSource(view.Snapshot, view.Generation, retained, graphstore.SourceID{})
		if err != nil || !found || got != (graphstore.Source{HLC: stamp(9), Weight: 3}) {
			t.Fatalf("new Source = %+v/%t/%v", got, found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got, found, err := rows.GetSource(old.Snapshot, old.Generation, retained, graphstore.SourceID{}); err != nil || !found || got != oldSource {
		t.Fatalf("Create changed the original pinned Source: %+v/%t/%v", got, found, err)
	}
}

func TestStoredEdgeCreateDefersDetachedSourceReclaim(t *testing.T) {
	for _, refuse := range []bool{true, false} {
		name := "after selection"
		if refuse {
			name = "before writer refusal"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				checkStoredEdgeCreateAgainstDetachedSourceReclaim(t, refuse)
			})
		})
	}
}

func checkStoredEdgeCreateAgainstDetachedSourceReclaim(t *testing.T, refuse bool) {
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
	creating := EdgeKey[string]{Tail: "data:new-tail", Head: "data:new-head"}
	retiring := EdgeKey[string]{Tail: "data:retiring-tail", Head: "data:retiring-head"}
	const pairs = 130
	source := graphstore.Source{Weight: 2, HLC: hlc.Timestamp{WallNs: 1}}
	header := graphstore.Edge{HLC: source.HLC, LastOrdinal: pairs}
	at := time.Unix(200, 0)
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for _, key := range [...]string{creating.Tail, creating.Head, retiring.Tail, retiring.Head} {
			if err := rows.PutVertex(w, gen, key, graphstore.Vertex[string]{Value: key}); err != nil {
				return err
			}
		}
		if err := rows.StageEdgeSources(ctx, w, graphstore.EdgeKey[string](retiring), nil, &header, func(edit *graphstore.EdgeSourceEdits) error {
			for i := uint64(1); i <= pairs; i++ {
				if err := edit.Replace(graphstore.SourceID{Ordinal: i}, nil, &source); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
		return rows.MarkSourceOrder(w, gen)
	}); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(db.EnsureTombstoneDeadlines(ctx), rows.EnsureIncomingEdgeIndex(ctx, db), db.EnsureTopologyStats(ctx)); err != nil {
		t.Fatal(err)
	}
	graph := recoverTestReceiptTopology(t, db, rows, func() time.Time { return at })
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })

	remove, err := graph.PrepareStoredEdgeDelete(ctx, []EdgeKey[string]{retiring}, hlc.Timestamp{WallNs: 2}, at.Add(time.Hour), false)
	if err != nil || remove == nil {
		t.Fatalf("prepare stored Delete: %v/%v", remove, err)
	}
	func() {
		defer remove.Abort()
		remove.Apply()
		expected := graph.AppliedTombstoneWitnesses()
		witness, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			return remove.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{Edges: []EdgeKey[string]{retiring}, SkipImplicitVertices: true})
		}, nil, expected)
		if err != nil {
			t.Fatal(err)
		}
		remove.StorageEdgesPublished()
		if err := graph.StorageEdgeTombstonesPublished(expected.Edge, witness.Edge); err != nil {
			t.Fatal(err)
		}
		remove.Commit()
	}()
	pending := func() uint64 { return db.StorageObservation().GraphSourceRetirementPendingPairs }
	if got := pending(); got != pairs {
		t.Fatalf("selected Delete left %d detached Source pairs, want %d", got, pairs)
	}
	before := db.CommittedRevision()
	startReclaim := func() {
		db.StartMaintenance()
		synctest.Wait()
	}
	stamp := hlc.Timestamp{WallNs: 3}
	begin := func() *EdgeCreateTransaction[string, string] {
		t.Helper()
		tx, err := graph.BeginEdgeCreate(t.Context(), []EdgeItem[string]{{Tail: creating.Tail, Head: creating.Head, Weight: 3}}, stamp, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tx.Abort)
		if !slices.Equal(tx.Result(), []CreateOutcome{CreateOutcomeCreatedAndLive}) {
			t.Fatalf("Create outcome: %v", tx.Result())
		}
		return tx
	}
	tx := begin()
	keys := StorageKeys[string]{Edges: []EdgeKey[string]{creating}, SkipImplicitVertices: true}
	refusal := errors.New("definite refusal after preparing Create rows")
	write := func(tx *EdgeCreateTransaction[string, string], refuse bool) (graphstore.TombstoneWitnesses, graphstore.TombstoneWitnesses, error) {
		expected := graph.AppliedTombstoneWitnesses()
		selected, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := tx.StoreRows(ctx, rows, snap, w, gen, keys); err != nil {
				return err
			}
			if refuse {
				return refusal
			}
			return nil
		}, nil, expected)
		return expected, selected, err
	}
	if refuse {
		startReclaim()
		if _, _, err := write(tx, true); !errors.Is(err, refusal) {
			t.Fatalf("after a reclaim turn, wanted the refusal from the real writer; revision %d -> %d, pending %d: %v", before, db.CommittedRevision(), pending(), err)
		}
		if db.CommittedRevision() != before || pending() != pairs {
			t.Fatal("definite refusal changed the selected cut or selected Source cleanup")
		}
		tx.Abort()
		synctest.Wait()
		if pending() != 0 || db.CommittedRevision() <= before {
			t.Fatal("aborted Create did not release detached Source reclaim")
		}
		before = db.CommittedRevision()
		tx = begin()
	}
	expected, selected, err := write(tx, false)
	if err != nil {
		t.Fatal(err)
	}
	if !refuse {
		startReclaim()
	}
	graph.StoragePublished(keys)
	if err := graph.StorageEdgeWritePublished(expected.Edge, selected.Edge, keys); err != nil {
		t.Fatal(err)
	}
	if err := tx.StorageCreateEdgesSettled(ctx); err != nil {
		t.Fatalf("reclaim turn between selection and settlement: revision %d -> %d, pending %d: %v", before, db.CommittedRevision(), pending(), err)
	}
	if db.CommittedRevision() != before+1 || !refuse && pending() != pairs {
		t.Fatal("detached reclaim changed the selected Create cut before settlement")
	}
	tx.Commit()
	synctest.Wait()
	if pending() != 0 || !refuse && db.CommittedRevision() <= before+1 {
		t.Fatal("committed Create did not release detached Source reclaim")
	}
	if got, found, err := rows.GetSelectedSource(ctx, old, graphstore.EdgeKey[string](retiring), graphstore.SourceID{Ordinal: pairs}); err != nil || !found || !got.Equal(source) {
		t.Fatalf("retired Source changed on old pin: %+v/%t/%v", got, found, err)
	}
	if _, present, err := rows.GetEdge(old.Snapshot, old.Generation, graphstore.EdgeKey[string](creating)); err != nil || present {
		t.Fatalf("old pin acquired Create: %t/%v", present, err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		got, found, err := rows.GetSelectedSource(ctx, view, graphstore.EdgeKey[string](creating), graphstore.SourceID{})
		if err != nil || !found || !got.Equal(graphstore.Source{Weight: 3, HLC: stamp}) {
			t.Fatalf("selected Create Source: %+v/%t/%v", got, found, err)
		}
		return view.Rows().VerifyGraphMetadata(ctx)
	}); err != nil {
		t.Fatal(err)
	}
}

func TestEdgeCreateOnCertifiedDurableOnlyHeaders(t *testing.T) {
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
	at := time.Unix(100, 0)
	deadline := at.Add(time.Hour)
	stamp := func(wall int64) hlc.Timestamp { return hlc.Timestamp{WallNs: wall, NodeID: db.NodeID()} }
	occupied := EdgeKey[string]{Tail: "tail", Head: "occupied"}
	elapsed := EdgeKey[string]{Tail: "tail", Head: "elapsed"}
	empty := EdgeKey[string]{Tail: "tail", Head: "empty"}
	absent := EdgeKey[string]{Tail: "tail", Head: "new"}
	const elapsedAdds = 130
	original := graphstore.Source{Weight: 5, HLC: stamp(2), Expiration: deadline}
	resetID := graphstore.SourceID{}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for _, key := range []string{occupied.Tail, occupied.Head, elapsed.Head, empty.Head, absent.Head} {
			if err := rows.PutVertex(w, gen, key, graphstore.Vertex[string]{Value: key, HLC: stamp(1)}); err != nil {
				return err
			}
		}
		return errors.Join(
			putTestResetEdge(rows, w, gen, occupied, graphstore.Edge{HLC: stamp(2)}, graphstore.Source{HLC: stamp(2), Weight: 1}),
			rows.ReplaceSource(w, gen, occupied, graphstore.SourceID{ContribID: ContribID{1}}, nil, &graphstore.Source{HLC: stamp(3), Weight: -1}),
			rows.StageEdgeSources(ctx, w, elapsed, nil, &graphstore.Edge{HLC: stamp(2), LastOrdinal: elapsedAdds}, func(edits *graphstore.EdgeSourceEdits) error {
				if err := edits.Replace(resetID, nil, &original); err != nil {
					return err
				}
				add := original
				add.HLC = stamp(3)
				for ordinal := uint64(1); ordinal <= elapsedAdds; ordinal++ {
					if err := edits.Replace(graphstore.SourceID{Ordinal: ordinal}, nil, &add); err != nil {
						return err
					}
				}
				return nil
			}),
			putTestResetEdge(rows, w, gen, empty, graphstore.Edge{HLC: stamp(2)}, original),
			rows.MarkIncomingEdgeIndex(w, gen), rows.MarkSourceOrder(w, gen),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(db.EnsureTopologyStats(ctx), db.EnsureTombstoneDeadlines(ctx)); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](0)
	graph.applicationClock = func() time.Time { return at }
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return graph.RestoreGraphOnlyStorageWithConnectedOmission(ctx, rows, view)
	}); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(graph.CertifyStorageVertexTombstones(ctx), graph.CertifyStorageEdgeTombstones(ctx)); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		prepareTestUnprojectedEdges(t, graph, view, occupied, elapsed, empty)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// A selected header can remain after its last Source is removed, or
	// while its elapsed physical Source waits for reclamation.
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return rows.ReplaceSource(w, gen, empty, resetID, &original, nil)
	}); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	at = deadline
	durableBefore := graph.storage.unprojectedEdgeCount
	items := []EdgeItem[string]{
		{Tail: occupied.Tail, Head: occupied.Head, Weight: 9},
		{Tail: elapsed.Tail, Head: elapsed.Head, Weight: 6, Expiration: at.Add(time.Minute)},
		{Tail: empty.Tail, Head: empty.Head, Weight: 7},
		{Tail: absent.Tail, Head: absent.Head, Weight: 8},
		{Tail: empty.Tail, Head: empty.Head, Weight: 10},
		{Tail: occupied.Tail, Head: "missing", Weight: 1},
		{Tail: elapsed.Tail, Head: elapsed.Head, Weight: 2, Expiration: at},
	}
	want := []CreateOutcome{
		CreateOutcomeEdgeExists, CreateOutcomeCreatedAndLive, CreateOutcomeCreatedAndLive, CreateOutcomeCreatedAndLive,
		CreateOutcomeEdgeExists, CreateOutcomeEndpointNotLive, CreateOutcomeExpired,
	}
	collision, err := graph.BeginEdgeCreate(ctx, items[:1], stamp(9), 1)
	if err != nil {
		t.Fatal(err)
	}
	got := collision.Result()
	collision.Abort()
	if !slices.Equal(got, want[:1]) {
		t.Fatalf("single verified Source did not establish a live collision: %v", got)
	}
	if tx, err := graph.BeginEdgeCreate(ctx, items[:2], stamp(9), elapsedAdds+1); tx != nil || !errors.Is(err, ErrEdgeCreateSourceWork) {
		t.Fatalf("Create admitted Source work beyond the shared limit: %v/%v", tx, err)
	}
	if db.CommittedRevision() != old.Revision || graph.StorageError() != nil || graph.ResidentEdgeCount() != 0 {
		t.Fatal("Source work refusal changed or fenced the predecessor")
	}
	if replay, err := graph.BeginEdgeCreateReplay(t.Context(), items[:1], stamp(9)); err == nil || replay != nil || graph.StorageError() != nil {
		t.Fatalf("accepted-effect replay failed to reject a live durable collision: %v/%v/%v", replay, err, graph.StorageError())
	}
	begin := func() *EdgeCreateTransaction[string, string] {
		t.Helper()
		tx, err := graph.BeginEdgeCreate(t.Context(), items, stamp(9), 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tx.Abort)
		if !slices.Equal(tx.Result(), want) {
			t.Fatalf("durable Create outcomes = %v, want %v", tx.Result(), want)
		}
		if len(tx.retirements) != 1 || tx.retirements[elapsed] == nil {
			t.Fatal("Create did not plan retirement of the entire elapsed Source incarnation")
		}
		if graph.edges.count() != 3 || graph.storage.unprojectedEdgeCount != durableBefore-2 || graph.edgeCountLocked() != durableBefore+1 {
			t.Fatal("Create did not transfer exactly the two replaced header credits")
		}
		return tx
	}
	accepted := StorageKeys[string]{Edges: []EdgeKey[string]{elapsed, empty, absent}, SkipImplicitVertices: true}
	refused := errors.New("refuse Create writer")
	tx := begin()
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		if err := tx.StoreRows(ctx, rows, snap, w, gen, accepted); err != nil {
			return err
		}
		return refused
	}); !errors.Is(err, refused) {
		t.Fatalf("Create writer refusal = %v", err)
	}
	tx.Abort()
	if graph.edges.count() != 0 || graph.storage.unprojectedEdgeCount != durableBefore || graph.dict.len() != 0 {
		t.Fatal("refused Create changed original occupancy or dictionary")
	}
	if got := db.StorageObservation().GraphSourceRetirementPendingPairs; got != 0 {
		t.Fatalf("refused Create retained %d Source pairs", got)
	}

	tx = begin()
	expected := graph.AppliedTombstoneWitnesses()
	published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return tx.StoreRows(ctx, rows, snap, w, gen, accepted)
	}, nil, expected)
	if err != nil {
		t.Fatal(err)
	}
	graph.StoragePublished(accepted)
	if err := graph.StorageEdgeWritePublished(expected.Edge, published.Edge, accepted); err != nil {
		t.Fatal(err)
	}
	if err := tx.StorageCreateEdgesSettled(ctx); err != nil {
		t.Fatal(err)
	}
	if got := db.StorageObservation().GraphSourceRetirementPendingPairs; got != elapsedAdds+1 {
		t.Fatalf("selected Create retained %d Source pairs, want %d", got, elapsedAdds+1)
	}
	tx.Commit()
	if graph.edges.count() != 0 || graph.storage.unprojectedEdgeCount != durableBefore+1 ||
		graph.EdgeCount() != durableBefore+1 || graph.dict.len() != 0 {
		t.Fatal("selected Create rehydrated the durable topology")
	}
	if got, found, err := rows.GetSource(old.Snapshot, old.Generation, elapsed, resetID); err != nil || !found || !got.Equal(original) {
		t.Fatalf("Create changed the old pinned Source = %+v/%t/%v", got, found, err)
	}
	if got, found, err := rows.GetSource(old.Snapshot, old.Generation, empty, resetID); err != nil || found {
		t.Fatalf("Create changed the old pinned empty header = %+v/%t/%v", got, found, err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		for i, key := range accepted.Edges {
			item := items[i+1]
			source, present, err := rows.GetSource(view.Snapshot, view.Generation, key, resetID)
			want := graphstore.Source{Weight: item.Weight, HLC: stamp(9), Expiration: item.Expiration}
			if err != nil || !present || !source.Equal(want) {
				t.Fatalf("selected Create Source %v = %+v/%t/%v", key, source, present, err)
			}
		}
		return view.Rows().VerifyGraphMetadata(ctx)
	}); err != nil {
		t.Fatal(err)
	}
}
