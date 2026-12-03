package graphcache

import (
	"encoding/binary"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestStoredContributionDeleteStagesOnlyTargetedRows(t *testing.T) {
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
	if err := c.RestoreStorage(ctx, rows, oldView); err != nil {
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
	before.reader = summaryOnlyReader{c.edges.edgeReader(pair.Tail, pair.Head).load(), t}
	keys := []EdgeContributionKey[string]{requested, missing, requested, last}
	storageKeys := StorageKeys[string]{Contributions: keys}
	prepare := func() *EdgeContributionDeleteTransaction[string, string] {
		t.Helper()
		tx, err := c.PrepareStoredEdgeContributionDelete(ctx, keys, stamp(4), deadline.Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tx.Abort)
		props := tx.Result()
		if !slices.Equal(props.Existed(), []bool{true, false, false, true}) || len(props.AcceptedIndexes()) != len(keys) {
			t.Fatalf("stored contribution Delete = %+v", props)
		}
		if got := len(tx.stage.stored.buckets[EdgeKey[string](pair)].removed); got != 1 {
			t.Fatalf("stored plan retained %d source rows for one identity", got)
		}
		tx.Apply()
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
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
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
	committed.Commit()
	if committed.stage.stored != nil {
		t.Fatal("committed contribution Delete retained its source edits")
	}
	kept := c.edges.bucket(pair.Tail, pair.Head)
	if kept == nil || !kept.cold || len(kept.values) != 0 || kept.fold.Count != siblings || kept.fold.Weight != siblings || !kept.fold.Earliest.Equal(deadline) {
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
		if _, present, err := rows.GetSource(s, g, pair, graphstore.SourceID{ContribID: requested.ContribID}); err != nil || present {
			t.Fatalf("deleted source on disk: %v, %v", present, err)
		}
		for _, key := range []EdgeContributionKey[string]{requested, missing, last} {
			floor, present, err := rows.GetFloor(s, g, contributionDeleteFloor(key))
			if err != nil || !present || floor.HLC != stamp(4) {
				t.Fatalf("durable contribution floor: %+v, %v, %v", floor, present, err)
			}
		}
		if _, present, err := rows.GetEdge(s, g, emptyPair); err != nil || present {
			t.Fatalf("empty header on disk: %v, %v", present, err)
		}
		if stats, ready, err := rows.GetTopologyStats(s, g); err != nil || !ready || stats.Edges != 1 || stats.NonemptyTails != 1 {
			t.Fatalf("committed topology: %+v, ready=%v, err=%v", stats, ready, err)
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
