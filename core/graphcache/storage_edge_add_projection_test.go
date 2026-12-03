package graphcache

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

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
