package graphcache

import (
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestEdgeStartupCensusRejectsSelectedFloorDrift(t *testing.T) {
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
	deadline := at.Add(time.Minute)
	stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
	key := graphstore.EdgeKey[string]{Tail: "t", Head: "present"}
	barrierOnly := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: key.Tail, Head: "barrier"}
	tombstoneOnly := graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: key.Tail, Head: "tombstone"}
	barrier := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: key.Tail, Head: key.Head}
	tombstone := graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: key.Tail, Head: key.Head}
	oldD4 := graphstore.Floor{HLC: stamp(3), Expiration: deadline}
	update := func(f func(uint64, graphstore.Writer) error) {
		t.Helper()
		if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
			return f(gen, writer)
		}); err != nil {
			t.Fatal(err)
		}
	}
	update(func(gen uint64, w graphstore.Writer) error {
		return errors.Join(
			putTestResetEdge(rows, w, gen, key, graphstore.Edge{HLC: stamp(4)}, graphstore.Source{HLC: stamp(4), Weight: 5}),
			rows.PutFloor(w, gen, barrierOnly, graphstore.Floor{HLC: stamp(2)}),
			rows.PutFloor(w, gen, tombstoneOnly, oldD4),
			rows.PutFloor(w, gen, barrier, graphstore.Floor{HLC: stamp(2)}),
			rows.PutFloor(w, gen, tombstone, oldD4),
			rows.MarkSourceOrder(w, gen),
		)
	})
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](time.Hour)
	graph.applicationClock = func() time.Time { return at }
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return graph.RestoreGraphOnlyStorageForServing(ctx, rows, view)
	}); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	writeBarrier := func(ts hlc.Timestamp) {
		t.Helper()
		update(func(gen uint64, w graphstore.Writer) error {
			return rows.PutFloor(w, gen, barrier, graphstore.Floor{HLC: ts})
		})
	}
	writeBarrier(stamp(5))
	if err := graph.CertifyStorageEdgeTombstones(ctx); !errors.Is(err, graphstore.ErrInvalidRow) || graph.appliedEdgeTombstoneWitness().Certified() {
		t.Fatalf("startup certified a same-count D3 change: %v", err)
	}
	writeBarrier(stamp(2))
	graph.edgeCausalIdentityCount++
	if err := graph.CertifyStorageEdgeTombstones(ctx); !errors.Is(err, graphstore.ErrInvalidRow) || graph.appliedEdgeTombstoneWitness().Certified() {
		t.Fatalf("startup certified an inconsistent causal count: %v", err)
	}
	graph.edgeCausalIdentityCount--
	if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	if got := graph.CausalMetadataStats(); got.EdgeEntries != 3 || !got.OldestEdgeRetentionDeadline.Equal(deadline) {
		t.Fatalf("recovered causal census = %+v", got)
	}
}

func TestCertifiedEdgeTombstoneExpiryPreservesCausalUnion(t *testing.T) {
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
	now := time.Unix(100, 0).UTC()
	deadline := now.Add(time.Minute)
	stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n, NodeID: db.NodeID()} }
	retained := graphstore.EdgeKey[string]{Tail: "a", Head: "retained"}
	elapsed := EdgeKey[string]{Tail: "a", Head: "elapsed"}
	fresh := EdgeKey[string]{Tail: "a", Head: "fresh"}
	if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		if err := errors.Join(
			rows.PutVertex(w, g, retained.Tail, graphstore.Vertex[string]{Value: "owner"}),
			rows.PutVertex(w, g, retained.Head, graphstore.Vertex[string]{Value: "endpoint"}),
			putTestResetEdge(rows, w, g, retained, graphstore.Edge{HLC: stamp(5)}, graphstore.Source{
				HLC: stamp(5), Weight: 7, Expiration: deadline,
			}),
			rows.PutFloor(w, g, graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: retained.Tail, Head: retained.Head},
				graphstore.Floor{HLC: stamp(3)}),
			rows.PutFloor(w, g, graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: retained.Tail, Head: retained.Head},
				graphstore.Floor{HLC: stamp(4), Expiration: deadline}),
			rows.PutFloor(w, g, graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: elapsed.Tail, Head: elapsed.Head},
				graphstore.Floor{HLC: stamp(4), Expiration: deadline}),
		); err != nil {
			return err
		}
		return rows.MarkSourceOrder(w, g)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](time.Hour)
	graph.applicationClock = func() time.Time { return now }
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return graph.RestoreGraphOnlyStorageForServing(ctx, rows, view)
	}); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	graph.SetCausalMetadataLimits(CausalMetadataLimits{MaxEdgeEntries: 2})
	if got := graph.CausalMetadataStats(); got.EdgeEntries != 2 || !got.OldestEdgeRetentionDeadline.Equal(deadline) {
		t.Fatalf("the overlapping header, D3 and D4 did not share one slot: %+v", got)
	}
	if tx, err := graph.PrepareStoredEdgeDelete(ctx, []EdgeKey[string]{EdgeKey[string](retained)}, stamp(6), deadline.Add(time.Hour), true); err != nil {
		t.Fatalf("stored admission charged a retained Edge again: %v", err)
	} else {
		tx.Abort()
	}
	if tx, err := graph.PrepareStoredEdgeDelete(ctx, []EdgeKey[string]{fresh}, stamp(6), deadline.Add(time.Hour), true); err == nil {
		tx.Abort()
		t.Fatal("stored admission admitted an extra Edge above capacity")
	} else {
		var capacity *CausalMetadataCapacityError
		if !errors.As(err, &capacity) || capacity.Current != 2 || capacity.Requested != 1 {
			t.Fatalf("capacity rejection = %v", err)
		}
	}

	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	beforeWitness := graph.AppliedTombstoneWitnesses().Edge
	now = deadline
	for turn := 0; ; turn++ {
		result, err := graph.reclaimOnlineStorageTurn(ctx, storageMaintenance{run: func(run func() error) error { return run() }}, now, onlineExpiryTurnPages)
		if err != nil || turn > 12 {
			t.Fatalf("GC turn=%d result=%+v error=%v", turn, result, err)
		}
		if !result.more {
			break
		}
	}
	if got := graph.CausalMetadataStats(); got.EdgeEntries != 1 || !got.OldestEdgeRetentionDeadline.IsZero() {
		t.Fatalf("expiry did not retain exactly the reclaimed bucket's causal slot: %+v", got)
	}
	if after := graph.AppliedTombstoneWitnesses().Edge; !after.Certified() || beforeWitness == after {
		t.Fatalf("the applied Edge witness did not acknowledge expiry: %+v", after)
	}
	if got := graph.edgeTombstoneDeadlines.Len(); got != 0 {
		t.Fatalf("expiry retained %d applied Edge tombstones", got)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		floors, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), retained)
		if err != nil || floors.Barrier != stamp(5) || floors.Tombstone != (graphstore.Floor{}) {
			t.Fatalf("stored Edge watermark did not become the surviving barrier: %+v/%v", floors, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if floors, err := rows.ReadEdgeCausalFloors(ctx, old.Rows(), retained); err != nil ||
		floors.Barrier != stamp(3) || floors.Tombstone.HLC != stamp(4) || !floors.Tombstone.Expiration.Equal(deadline) {
		t.Fatalf("the old read pin lost its causal preimage: %+v/%v", floors, err)
	}
	if tx, err := graph.PrepareStoredEdgeDelete(ctx, []EdgeKey[string]{fresh}, stamp(6), deadline.Add(time.Hour), true); err != nil {
		t.Fatalf("an expired identity did not return its slot: %v", err)
	} else {
		tx.Abort()
	}
}
