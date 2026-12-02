package graphcache

import (
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestStoreRowsKeepsImplicitEndpointsSeparateFromVertexFloorWrites(t *testing.T) {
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
	old, updated := hlc.Timestamp{WallNs: 1}, hlc.Timestamp{WallNs: 2}
	edge := EdgeKey[string]{Tail: "tail", Head: "head"}
	barrier := graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: edge.Tail}
	tombstone := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: edge.Head}
	at := time.Now()
	deadline := at.Add(time.Hour)
	wantTombstone := graphstore.Floor{HLC: old, Expiration: deadline}
	if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, b graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(b, g, edge.Tail, graphstore.Vertex[string]{Value: "original"}),
			rows.PutFloor(b, g, barrier, graphstore.Floor{HLC: old}),
			rows.PutFloor(b, g, tombstone, wantTombstone),
		)
	}); err != nil {
		t.Fatal(err)
	}
	c := NewGraphCacheWithStaging[string, string](0)
	c.applicationClock = func() time.Time { return at }
	if err := db.WithReadView(func(view *graphstore.ReadView) error { return c.RestoreStorage(ctx, rows, view) }); err != nil {
		t.Fatal(err)
	}
	// These applied floor edits belong to a later explicit Vertex write.
	c.recordVertexCausalBarrierLocked(edge.Tail, updated)
	c.clearVertexTombstoneLocked(edge.Head)
	if !c.PutEdgeWithExpirationHLC(edge.Tail, edge.Head, 7, deadline, updated) {
		t.Fatal("implicit endpoint Put did not apply")
	}
	publish := func(keys StorageKeys[string]) {
		t.Helper()
		if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			return c.StoreRows(ctx, rows, snap, w, gen, keys)
		}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(stamp hlc.Timestamp, hasTombstone bool) {
		t.Helper()
		if err := db.WithReadView(func(v *graphstore.ReadView) error {
			if floor, found, err := rows.GetFloor(v.Snapshot, v.Generation, barrier); err != nil || !found || floor.HLC != stamp {
				t.Fatalf("D3 = %+v/%t/%v, want %v", floor, found, err, stamp)
			}
			if floor, found, err := rows.GetFloor(v.Snapshot, v.Generation, tombstone); err != nil || found != hasTombstone || found &&
				(floor.HLC != wantTombstone.HLC || !floor.Expiration.Equal(wantTombstone.Expiration)) {
				t.Fatalf("D4 = %+v/%t/%v, want present %t", floor, found, err, hasTombstone)
			}
			if row, found, err := rows.GetVertex(v.Snapshot, v.Generation, edge.Head); err != nil || !found || row.Value != "" || !row.Expiration.Equal(deadline) {
				t.Fatalf("implicit endpoint = %+v/%t/%v", row, found, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	publish(StorageKeys[string]{Edges: []EdgeKey[string]{edge}})
	check(old, true)
	// A mixed publication still owns the floors of explicitly named Vertices.
	publish(StorageKeys[string]{Edges: []EdgeKey[string]{edge}, Vertices: []string{edge.Tail, edge.Head}})
	check(updated, false)
	if !c.DeleteVertex(edge.Head) {
		t.Fatal("graph-first Vertex Delete did not change the applied graph")
	}
	publish(StorageKeys[string]{Edges: []EdgeKey[string]{edge}})
	check(updated, false)
	publish(StorageKeys[string]{Vertices: []string{edge.Head}})
	if err := db.WithReadView(func(v *graphstore.ReadView) error {
		if _, found, err := rows.GetVertex(v.Snapshot, v.Generation, edge.Head); err != nil || found {
			t.Fatalf("explicit Vertex Delete did not own the endpoint row: %t/%v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
