package graphstore

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestEdgeTombstoneDeadlineProvesRetainedBucketAndBarrier(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n, NodeID: db.NodeID()} }
	at := time.Unix(-1, 3).UTC()
	edge := func(head string) EdgeKey[string] { return EdgeKey[string]{Tail: "tail\x00", Head: head} }
	floorKey := func(key EdgeKey[string], kind FloorKind) FloorKey[string] {
		return FloorKey[string]{Kind: kind, Tail: key.Tail, Head: key.Head}
	}
	a, b := edge("a"), edge("b")
	original := Floor{HLC: stamp(1), Expiration: at}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		for i := range 2 * expiryChunkRows {
			key := floorKey(edge(fmt.Sprintf("future-%d", i)), EdgeTombstone)
			if err := rows.PutFloor(w, gen, key, Floor{HLC: stamp(1), Expiration: at.Add(time.Hour)}); err != nil {
				return err
			}
		}
		return errors.Join(
			rows.PutFloor(w, gen, floorKey(a, EdgeTombstone), original),
			rows.PutFloor(w, gen, floorKey(b, EdgeTombstone), original),
			rows.PutEdge(w, gen, b, Edge{HLC: stamp(2)}),
			rows.PutFloor(w, gen, floorKey(b, EdgeBarrier), Floor{HLC: stamp(3)}),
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
	defer func() { _ = pinned.Close() }()
	expected, err := pinned.EdgeTombstoneWitness(ctx)
	if err != nil || !expected.Certified() {
		t.Fatalf("startup witness=%+v/%v", expected, err)
	}
	for _, tc := range []struct {
		exclude func(EdgeKey[string]) bool
		want    time.Time
	}{
		{func(key EdgeKey[string]) bool { return key == a }, at},
		{func(key EdgeKey[string]) bool { return key == a || key == b }, at.Add(time.Hour)},
	} {
		got, certified, err := rows.OldestEdgeTombstoneDeadlineExcluding(ctx, pinned.Rows(), tc.exclude)
		if err != nil || !certified || !got.Equal(tc.want) {
			t.Fatalf("pinned minimum with masked edges = %v/%t/%v, want %v", got, certified, err, tc.want)
		}
	}
	cut, err := rows.ReadEdgeCausalFloors(ctx, pinned.Rows(), b)
	if err != nil || cut.Barrier != stamp(3) || cut.Tombstone.HLC != stamp(1) || !cut.Tombstone.Expiration.Equal(at) {
		t.Fatalf("pinned Edge causal preimage=%+v/%v", cut, err)
	}
	cursor := ExpiryCursor{generation: pinned.Generation, family: slices.Index(expiryFamilies[:], byte(EdgeTombstone))}
	plan, err := rows.DiscoverExpiryChunk(ctx, db, at, cursor)
	if err != nil || plan.scanned != 2 || len(plan.rows) != 2 {
		t.Fatalf("due-only discovery visited %d and retained %d: %v", plan.scanned, len(plan.rows), err)
	}
	renewed := Floor{HLC: stamp(4), Expiration: at.Add(time.Hour)}
	published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		return rows.PutFloor(w, gen, floorKey(a, EdgeTombstone), renewed)
	}, nil, TombstoneWitnesses{Edge: expected})
	if err != nil || !published.Edge.Certified() || published.Edge == expected {
		t.Fatalf("renewal witness stayed unchanged: %+v/%v", published, err)
	}
	called := false
	if _, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(uint64, *tarp.Snapshot, Writer) error {
		called = true
		return nil
	}, nil, TombstoneWitnesses{Edge: expected}); !errors.Is(err, ErrInvalidRow) || called {
		t.Fatalf("stale Edge witness reached writer: called=%t, err=%v", called, err)
	}
	_, effects, reclaimed, err := rows.ReclaimExpiredChunkWithTombstoneWitnesses(ctx, db, at, plan, published)
	if err != nil || len(effects.Floors) != 1 || reclaimed.Edge == published.Edge {
		t.Fatalf("exact reclaim effects=%+v witness=%+v error=%v", effects.Floors, reclaimed, err)
	}
	effect := effects.Floors[0]
	if effect.Key != floorKey(b, EdgeTombstone) || !effect.RetainedEdgePresent ||
		effect.RetainedEdge != (Edge{HLC: stamp(2)}) || effect.RetainedEdgeBarrier != stamp(3) {
		t.Fatalf("reclaim did not prove both remaining Edge floors: %+v", effect)
	}
	if plan, err := rows.DiscoverExpiryChunk(ctx, db, at, cursor); err != nil || plan.scanned != 0 || plan.Pending() {
		t.Fatalf("future Edge floor required a visit: count=%d error=%v", plan.scanned, err)
	}
	if floor, err := rows.ReadEdgeCausalFloors(ctx, pinned.Rows(), a); err != nil || floor.Tombstone.HLC != stamp(1) || !floor.Tombstone.Expiration.Equal(at) {
		t.Fatalf("older pin lost its Edge floor: %+v/%v", floor, err)
	}
}

func TestVerifiedEdgeTombstonesRejectMissingCompanionOnCurrentCut(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	edge := EdgeKey[string]{Tail: "tail", Head: "head"}
	key := FloorKey[string]{Kind: EdgeTombstone, Tail: edge.Tail, Head: edge.Head}
	floor := Floor{HLC: hlc.Timestamp{WallNs: 1}, Expiration: time.Unix(10, 0)}
	header := Edge{HLC: hlc.Timestamp{WallNs: 2}, LastOrdinal: 3}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		return errors.Join(rows.PutEdge(w, gen, edge, header), rows.PutFloor(w, gen, key, floor))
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
	defer func() { _ = old.Close() }()
	plan, err := rows.DiscoverExpiryChunk(ctx, db, floor.Expiration, ExpiryCursor{
		generation: old.Generation, family: slices.Index(expiryFamilies[:], rowcodec.EdgeFamily),
	})
	if err != nil || !plan.Pending() {
		t.Fatalf("empty Edge discovery = %+v/%v", plan, err)
	}
	raw, err := rows.floorKey(old.Generation, key)
	if err != nil {
		t.Fatal(err)
	}
	companion := requireTombstoneDeadlineKey(t, edgeDeadlineIndex, old.Generation, raw, floor.Expiration)
	if err := db.raw.Delete(companion); err != nil {
		t.Fatal(err)
	}
	if _, effects, err := rows.ReclaimExpiredChunk(ctx, db, floor.Expiration, plan); !errors.Is(err, ErrInvalidRow) || len(effects.Edges) != 0 {
		t.Fatalf("bucket reclamation accepted a missing D4 companion: %+v/%v", effects, err)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w Writer) error {
		_, err := rows.StageEdgeRetirement(ctx, snap, w, gen, edge, header)
		return err
	}); !errors.Is(err, ErrInvalidRow) {
		t.Fatalf("structural retirement accepted a missing D4 companion: %v", err)
	}
	if err := db.WithReadView(func(view *ReadView) error {
		got, found, err := rows.GetEdge(view.Snapshot, view.Generation, edge)
		if err != nil || !found || got != header {
			t.Fatalf("rejected retirement moved the header: %+v/%t/%v", got, found, err)
		}
		if _, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), edge); !errors.Is(err, ErrInvalidRow) {
			t.Fatalf("point preimage accepted missing Edge companion: %v", err)
		}
		for _, err := range rows.EdgeCausalRecords(ctx, view.Rows()) {
			if !errors.Is(err, ErrInvalidRow) {
				t.Fatalf("Edge causal census accepted missing companion: %v", err)
			}
		}
		for _, err := range rows.VerifiedEdgeTombstones(ctx, view.Rows()) {
			if !errors.Is(err, ErrInvalidRow) {
				t.Fatalf("stream accepted missing Edge companion: %v", err)
			}
			return nil
		}
		t.Fatal("stream silently skipped the incomplete Edge floor")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var count int
	for row, err := range rows.VerifiedEdgeTombstones(ctx, old.Rows()) {
		if err != nil || row.Key != key || row.Floor.HLC != floor.HLC || !row.Floor.Expiration.Equal(floor.Expiration) {
			t.Fatalf("old stream preimage=%+v/%v", row, err)
		}
		count++
	}
	if count != 1 {
		t.Fatalf("old stream emitted %d rows", count)
	}
	companion = requireTombstoneDeadlineKey(t, edgeDeadlineIndex, old.Generation, raw, floor.Expiration.Add(time.Second))
	if err := db.raw.Put(companion, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *ReadView) error {
		masked := false
		deadline, certified, err := rows.OldestEdgeTombstoneDeadlineExcluding(ctx, view.Rows(), func(candidate EdgeKey[string]) bool {
			masked = true
			return candidate == edge
		})
		if !errors.Is(err, ErrInvalidRow) || !certified || !deadline.IsZero() || masked {
			t.Fatalf("mismatched Edge deadline reached the mask: %v/%t/%v, called=%t", deadline, certified, err, masked)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
