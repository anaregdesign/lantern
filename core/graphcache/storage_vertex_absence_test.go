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

func TestStoredVertexAbsenceOwnsFloorFreeDeleteAcrossAbortAndRepair(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(4000, 0).UTC()
	stamp := hlc.Timestamp{WallNs: 5, NodeID: hlc.NodeID{1}}
	d3 := graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: "barrier"}
	d4 := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: "tombstone"}
	retained := graphstore.Floor{HLC: stamp, Expiration: now.Add(time.Hour)}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, "zero", graphstore.Vertex[string]{Value: "seed"}),
			rows.PutVertex(w, gen, "keep", graphstore.Vertex[string]{Value: "cold"}),
			rows.PutFloor(w, gen, d3, graphstore.Floor{HLC: stamp}),
			rows.PutFloor(w, gen, d4, retained),
		)
	}); err != nil {
		t.Fatal(err)
	}
	initial, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = initial.Close() }()
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	c.applicationClock = func() time.Time { return now }
	if err := c.RestoreStorageForServing(ctx, rows, initial); err != nil {
		t.Fatal(err)
	}
	if err := c.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	checkCount := func(vertices, footprint int) {
		t.Helper()
		if got := c.VertexCount(); got != vertices {
			t.Fatalf("applied physical Vertex count = %d, want %d", got, vertices)
		}
		if got, _ := c.CapacityFootprint(); got != footprint {
			t.Fatalf("Vertex capacity footprint = %d, want %d", got, footprint)
		}
	}
	checkCount(2, 3)
	edge, err := c.BeginEdgeAdd([]EdgeItem[string]{{Tail: "keep", Head: "new-endpoint", Weight: 1}}, stamp, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer edge.Abort()
	if got := c.vertexCountLocked(); got != 3 {
		t.Fatalf("staged implicit endpoint count = %d, want 3", got)
	}
	edge.Abort()
	checkCount(2, 3)
	keys := StorageKeys[string]{Vertices: []string{"zero", "missing", "zero", "barrier", "tombstone"}}
	begin := func() *VertexDeleteTransaction[string, string] {
		t.Helper()
		tx, err := c.BeginStoredVertexDeleteWithoutTombstones(ctx, keys.Vertices)
		if err != nil {
			t.Fatal(err)
		}
		if got := tx.Result().Existed(); !slices.Equal(got, []bool{true, false, false, false, false}) {
			t.Fatalf("floor-free Delete slots = %v", got)
		}
		if got := c.vertexCountLocked(); got != 1 {
			t.Fatalf("applied Delete count = %d, want 1", got)
		}
		return tx
	}
	aborted := begin()
	oldOwner := aborted.StoredAbsence()
	aborted.Abort()
	checkCount(2, 3)
	if c.pendingVertexAbsenceLocked() != nil {
		t.Fatal("abort retained an unselected absence")
	}
	if value, found := c.GetVertex("zero"); !found || value != "seed" {
		t.Fatalf("abort did not restore the cold value: %q/%t", value, found)
	}
	tx := begin()
	defer tx.Abort()
	owner := tx.StoredAbsence()
	rejected := errors.New("definite pre-publication rejection")
	publish := func(writer StorageRowWriter[string, string], reject error) error {
		return db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, batch graphstore.Writer) error {
			if err := writer.StoreRows(ctx, rows, snap, batch, gen, keys); err != nil {
				return err
			}
			return reject
		})
	}
	if err := publish(tx, rejected); !errors.Is(err, rejected) {
		t.Fatalf("scoped staged rejection = %v", err)
	}
	tx.Commit()
	checkCount(1, 1)

	oldOwner.StorageVerticesPublished(keys)
	if c.pendingVertexAbsenceLocked() != owner {
		t.Fatal("stale acknowledgement cleared the original pending owner")
	}
	for _, writer := range []StorageRowWriter[string, string]{c, oldOwner} {
		if err := publish(writer, nil); !errors.Is(err, ErrStoredVertexAbsencePending) {
			t.Fatalf("foreign writer %T selected owner rows: %v", writer, err)
		}
	}
	c.mu.Lock()
	before, err := c.appliedVertexPreimagesLocked(ctx, keys.Vertices)
	c.mu.Unlock()
	if err != nil || before["zero"].present || before["barrier"].barrier.HLC != (hlc.Timestamp{}) ||
		before["tombstone"].tombstone != retained {
		t.Fatalf("applied Vertex absence preimages = %+v/%v", before, err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		c.mu.Lock()
		defer c.mu.Unlock()
		candidate := hlc.Timestamp{WallNs: stamp.WallNs + 1}
		peer, err := c.appliedStoredVertexBeforeLocked(view, "missing", candidate, StoredVertexPutWitness[string]{})
		if err != nil || peer.present || peer.ownerWritable {
			t.Fatalf("an accepted absent key became writable by a foreign peer: %+v/%v", peer, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	destination, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{2})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = destination.Close() }()
	target, err := destination.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if err := c.WriteStorageGeneration(ctx, rows, target); err != nil {
		t.Fatal(err)
	}
	if err := target.Publish(ctx, func(_, gen uint64, snap *tarp.Snapshot) error {
		assertStoredVertexAbsence(t, rows, gen, snap, d3, d4, retained)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := publish(owner, rejected); !errors.Is(err, rejected) {
		t.Fatalf("rejected repair = %v", err)
	}
	replacePrimary := func(payload string) {
		t.Helper()
		if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, batch graphstore.Writer) error {
			return rows.PutVertex(batch, gen, "zero", graphstore.Vertex[string]{Value: payload})
		}); err != nil {
			t.Fatal(err)
		}
	}
	replacePrimary("different bytes with the same metadata")
	if err := publish(owner, nil); !errors.Is(err, graphstore.ErrInvalidRow) || c.pendingVertexAbsenceLocked() != owner {
		t.Fatalf("owner accepted an unrelated physical preimage: %v", err)
	}
	replacePrimary("seed")
	if err := publish(owner, nil); err != nil {
		t.Fatal(err)
	}
	owner.StorageVerticesPublished(keys)
	owner.StorageVerticesPublished(keys)
	checkCount(1, 1)
	if c.pendingVertexAbsenceLocked() != nil || c.StorageError() != nil {
		t.Fatalf("successful scoped selection did not release its owner: %v", c.StorageError())
	}
	if err := publish(owner, nil); !errors.Is(err, ErrStoredVertexAbsencePending) {
		t.Fatalf("completed owner could append its rows again: %v", err)
	}
	if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		assertStoredVertexAbsence(t, rows, gen, snap, d3, d4, retained)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if old, found, err := rows.GetVertex(initial.Snapshot, initial.Generation, "zero"); err != nil || !found || old.Value != "seed" {
		t.Fatalf("original pin = %+v/%t/%v", old, found, err)
	}
	if !c.PutEdgeWithExpirationHLC("keep", "created", 1, time.Time{}, stamp) {
		t.Fatal("ordinary Edge Put did not create its endpoint")
	}
	checkCount(2, 2)
	if !c.DeleteEdge("keep", "created") {
		t.Fatal("expected the last Edge to be removed")
	}
	checkCount(2, 2)
	if removed := c.DeleteVertices([]string{"created", "created", "missing"}); removed != 1 {
		t.Fatalf("ordinary duplicate Delete removed %d Vertices, want 1", removed)
	}
	checkCount(1, 1)
}

func assertStoredVertexAbsence(t *testing.T, rows *graphstore.Rows[string, string], gen uint64, snap *tarp.Snapshot,
	d3, d4 graphstore.FloorKey[string], retained graphstore.Floor,
) {
	t.Helper()
	if _, found, err := rows.GetVertex(snap, gen, "zero"); err != nil || found {
		t.Fatalf("primary was not removed: %t/%v", found, err)
	}
	if _, found, err := rows.GetVertexMetadata(snap, gen, "zero"); err != nil || found {
		t.Fatalf("metadata was not removed: %t/%v", found, err)
	}
	if _, found, err := rows.GetFloor(snap, gen, d3); err != nil || found {
		t.Fatalf("D3 was not removed: %t/%v", found, err)
	}
	if got, found, err := rows.GetFloor(snap, gen, d4); err != nil || !found || got != retained {
		t.Fatalf("D4 changed: %+v/%t/%v", got, found, err)
	}
	if got, found, err := rows.GetVertex(snap, gen, "keep"); err != nil || !found || got.Value != "cold" {
		t.Fatalf("disjoint cold row changed: %+v/%t/%v", got, found, err)
	}
}
