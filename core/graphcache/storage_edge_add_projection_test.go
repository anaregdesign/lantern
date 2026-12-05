package graphcache

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestStagedOrdinaryExistingAppendTransfersExactRepair(t *testing.T) {
	ctx := t.Context()
	key := EdgeKey[string]{Tail: "a", Head: "b"}
	reverse := EdgeKey[string]{Tail: "b", Head: "a"}
	stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
	graph, db, rows := newStoredEdgeReadTestGraph(t, time.Time{}, func(rows *graphstore.Rows[string, string], gen uint64, w graphstore.Writer, _ graphstore.EdgeKey[string]) error {
		return putTestResetEdge(rows, w, gen, graphstore.EdgeKey[string](reverse), graphstore.Edge{HLC: stamp(1)}, graphstore.Source{HLC: stamp(1), Weight: 2})
	})
	if err := errors.Join(graph.CertifyStorageVertexTombstones(ctx), graph.CertifyStorageEdgeTombstones(ctx)); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		prepareTestUnprojectedEdges(t, graph, view, key, reverse)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	first := EdgeItem[string]{Tail: key.Tail, Head: key.Head, ContribID: ContribID{1}, Weight: 4}
	second := EdgeItem[string]{Tail: reverse.Tail, Head: reverse.Head, ContribID: ContribID{1}, Weight: 8}
	duplicate := first
	duplicate.Weight = 100
	items := []EdgeItem[string]{first, second, duplicate}
	newBucket := EdgeItem[string]{Tail: "b", Head: "fresh", ContribID: ContribID{3}, Weight: 1}
	protected := second
	protected.NoEndpointCreation = true
	for _, trial := range []struct {
		name  string
		items []EdgeItem[string]
		stamp hlc.Timestamp
	}{
		{name: "empty"},
		{name: "pure new bucket has its own repair route", items: []EdgeItem[string]{newBucket}, stamp: stamp(2)},
		{name: "includes a protected effect", items: []EdgeItem[string]{first, protected}, stamp: stamp(2)},
		{name: "no selected Append clock", items: items},
	} {
		t.Run(trial.name, func(t *testing.T) {
			tx, err := graph.TryStoredEdgeAppendWithOrdinaryRepair(ctx, trial.items, trial.stamp)
			if tx != nil {
				tx.Abort()
			}
			if tx != nil || err != nil || graph.edges.count() != 0 || graph.EdgeCount() != 2 || graph.StorageError() != nil {
				t.Fatalf("ineligible batch changed storage or graph: transaction=%v, error=%v, storage=%v", tx, err, graph.StorageError())
			}
		})
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if tx, err := graph.TryStoredEdgeAppendWithOrdinaryRepair(cancelled, items, stamp(2)); tx != nil || !errors.Is(err, context.Canceled) {
		if tx != nil {
			tx.Abort()
		}
		t.Fatalf("cancelled batch = %v/%v", tx, err)
	}

	tx, err := graph.TryStoredEdgeAppendWithOrdinaryRepair(ctx, items, stamp(2))
	if err != nil || tx == nil {
		t.Fatalf("stage = %v/%v", tx, err)
	}
	defer tx.Abort()
	const base = 1 << 24
	want := EdgeAddOutcomes{{Accepted: true, Effective: base + 4}, {Accepted: true, Effective: 10}, {Effective: base + 4}}
	if got := tx.Result(); !slices.Equal(got, want) || graph.edges.count() != 0 {
		t.Fatalf("staged outcome = %v, want %v on the omitted buckets", got, want)
	}
	scope := StorageKeys[string]{Edges: []EdgeKey[string]{key, reverse}}
	refusal := errors.New("definite WAL refusal")
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		if err := tx.StoreRows(ctx, rows, snap, w, gen, scope); err != nil {
			return err
		}
		return refusal
	}); !errors.Is(err, refusal) {
		t.Fatalf("initial staged writer failed before WAL refusal: %v", err)
	}
	effects, err := tx.RetainOrdinaryStoredAppend()
	if err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	if _, err := tx.RetainOrdinaryStoredAppend(); !errors.Is(err, errStorageStageClosed) {
		t.Fatalf("repeat custody transfer = %v", err)
	}
	if owner := effects.Floors.floorOwner; owner == nil || graph.storage.pendingExistingEdgeAppends[key].original.owner != owner ||
		graph.storage.pendingExistingEdgeAppends[reverse].original.owner != owner || tx.StoredEdgeAddOwner() != nil ||
		graph.edges.count() != 2 || graph.EdgeCount() != 2 {
		t.Fatal("refusal did not transfer both omitted buckets to one ordinary Original")
	}
	scope.EdgeRemovals = effects.Floors
	repair := func() error {
		before := graph.AppliedTombstoneWitnesses()
		after, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			return graph.StoreRows(ctx, rows, snap, w, gen, scope)
		}, nil, before)
		if err == nil {
			graph.StoragePublished(scope)
			return graph.StorageEdgeWritePublished(before.Edge, after.Edge, scope)
		}
		return err
	}
	// The reverse Source name was absent on the staged cut. A foreign
	// predecessor must refuse the entire Original, even across two buckets.
	foreign := graphstore.Source{HLC: stamp(3), Weight: 90}
	changePreimage := func(before, after *graphstore.Source) {
		t.Helper()
		if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
			return rows.ReplaceSource(w, gen, graphstore.EdgeKey[string](reverse), graphstore.SourceID{ContribID: second.ContribID}, before, after)
		}); err != nil {
			t.Fatal(err)
		}
	}
	changePreimage(nil, &foreign)
	if err := repair(); !errors.Is(err, errStoredEdgeAddNeedsOwner) {
		t.Fatalf("repair crossed substituted Source preimage: %v", err)
	}
	checkSource := func(item EdgeItem[string], want graphstore.Source, wantFound bool) {
		t.Helper()
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			physical := graphstore.EdgeKey[string]{Tail: item.Tail, Head: item.Head}
			found, present, err := rows.GetSource(view.Snapshot, view.Generation, physical, graphstore.SourceID{ContribID: item.ContribID})
			if err != nil || present != wantFound || present && !found.Equal(want) {
				t.Fatalf("Source for %s→%s = %v/%t/%v, want %v/%t", item.Tail, item.Head, found, present, err, want, wantFound)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	checkSource(first, graphstore.Source{}, false)
	checkSource(second, foreign, true)
	changePreimage(&foreign, nil)
	if err := repair(); err != nil {
		t.Fatal(err)
	}
	for _, item := range []EdgeItem[string]{first, second} {
		checkSource(item, graphstore.Source{HLC: stamp(2), Weight: item.Weight}, true)
	}
	if graph.edges.count() != 0 || graph.EdgeCount() != 2 || len(graph.storage.pendingExistingEdgeAppends) != 0 {
		t.Fatal("selected repair did not release both temporary buckets")
	}
}

func TestOrdinaryDormantEdgeAppendKeepsBoundedChangesAndPositions(t *testing.T) {
	key := EdgeKey[string]{Tail: "a", Head: "b"}
	physical := graphstore.EdgeKey[string](key)
	ctx := t.Context()
	const sources = 128
	stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
	c, db, rows := newStoredEdgeReadTestGraph(t, time.Time{}, func(rows *graphstore.Rows[string, string], gen uint64, w graphstore.Writer, _ graphstore.EdgeKey[string]) error {
		for i := 1; i <= sources; i++ {
			id := graphstore.SourceID{ContribID: ContribID{byte(i)}}
			if err := rows.ReplaceSource(w, gen, physical, id, nil, &graphstore.Source{HLC: stamp(2), Weight: 2}); err != nil {
				return err
			}
		}
		return nil
	})
	if err := c.CertifyStorageVertexTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.CertifyStorageEdgeTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	prepareTestUnprojectedEdges(t, c, old, key)
	now := time.Now().UTC()
	c.applicationClock = func() time.Time { return now }
	item := func(id byte, weight float32, expiration time.Time) EdgeItem[string] {
		return EdgeItem[string]{Tail: key.Tail, Head: key.Head, ContribID: ContribID{id}, Weight: weight, Expiration: expiration}
	}
	base := float32((1 << 24) + sources*2)
	duplicate := item(1, 100, time.Time{})
	rejected, _, err := c.AddEdgesCapturingStorageEffectsOnCheckedCut(ctx, []EdgeItem[string]{duplicate}, stamp(3), nil, nil)
	if err != nil || !slices.Equal(rejected, EdgeAddOutcomes{{Effective: base}}) || c.edges.bucket(key.Tail, key.Head) != nil ||
		c.storage.unprojectedEdgeCount != 1 || len(c.storage.pendingExistingEdgeAppends) != 0 {
		t.Fatalf("duplicate-only Add changed dormant custody: %v/%v", rejected, err)
	}
	input := []EdgeItem[string]{
		item(250, 8, time.Time{}), duplicate, item(251, 20, now),
		item(251, 10, time.Time{}), item(250, 100, time.Time{}),
	}
	want := EdgeAddOutcomes{
		{Accepted: true, Effective: base + 8}, {Effective: base + 8}, {Accepted: true, Effective: base + 8},
		{Accepted: true, Effective: base + 18}, {Effective: base + 18},
	}
	outcomes, effects, err := c.AddEdgesCapturingStorageEffectsOnCheckedCut(ctx, input, stamp(3), nil, nil)
	if err != nil || !slices.Equal(outcomes, want) {
		t.Fatalf("mixed ordinary Add = %v/%v, want %v", outcomes, err, want)
	}
	bucket := c.edges.bucket(key.Tail, key.Head)
	if bucket == nil {
		t.Fatal("original ordinary WAL lost its temporary descriptor")
	}
	size := len(bucket.changes)
	if !bucket.cold || len(bucket.values) != 0 || size != 2 ||
		bucket.reader.(*pendingStoredEdgeReader[string, string]).requiresOwnedStorage() ||
		c.storage.pendingExistingEdgeAppends[key].original.owner == nil || c.storage.unprojectedEdgeCount != 0 || c.EdgeCount() != 1 {
		t.Fatalf("ordinary Add retained a full postimage or lost its original owner (change count %d)", size)
	}
	keys := StorageKeys[string]{Edges: []EdgeKey[string]{key}, EdgeRemovals: effects.Floors}
	write := func(refuse error) error {
		before := c.AppliedTombstoneWitnesses()
		after, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := c.StoreRows(ctx, rows, snap, w, gen, keys); err != nil {
				return err
			}
			return refuse
		}, nil, before)
		if err != nil {
			return err
		}
		c.StoragePublished(keys)
		return c.StorageEdgeWritePublished(before.Edge, after.Edge, keys)
	}
	refused := errors.New("reject original ordinary Add")
	if err := write(refused); !errors.Is(err, refused) {
		t.Fatalf("first ordinary Add write = %v", err)
	}
	if err := write(nil); err != nil {
		t.Fatalf("original ordinary Add repair = %v", err)
	}
	if c.edges.bucket(key.Tail, key.Head) != nil || c.storage.unprojectedEdgeCount != 1 || c.EdgeCount() != 1 ||
		len(c.storage.pendingExistingEdgeAppends) != 0 {
		t.Fatal("ordinary WAL acknowledgment did not return the selected header to durable custody")
	}
	check := func(view *graphstore.ReadView, wantCount int, wantWeight float32) error {
		t.Helper()
		header, present, err := rows.GetEdge(view.Snapshot, view.Generation, physical)
		if err != nil || !present || header != (graphstore.Edge{HLC: stamp(1)}) {
			t.Fatalf("selected header = %+v/%t/%v", header, present, err)
		}
		summary, err := rows.Recovery(view.Rows()).SummarizeEdgeSources(ctx, physical, header, now)
		if err != nil || summary.Count != wantCount || summary.Weight != wantWeight {
			t.Fatalf("selected Sources = %+v/%v, want count %d weight %g", summary, err, wantCount, wantWeight)
		}
		return nil
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error { return check(view, sources+3, base+18) }); err != nil {
		t.Fatal(err)
	}
	if err := check(old, sources+1, base); err != nil {
		t.Fatal(err)
	}
}
