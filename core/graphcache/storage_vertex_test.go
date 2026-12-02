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

func TestStagedVertexMutationUsesStoredPreimage(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	deadline := start.Add(2 * time.Hour)
	stored := hlc.Timestamp{WallNs: 20}
	older := hlc.Timestamp{WallNs: 10}
	newer := hlc.Timestamp{WallNs: 30}
	const liveKey, barrierKey, deletedKey, expiringKey = "live\x00", "barrier", "deleted", "expiring"
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, liveKey, graphstore.Vertex[string]{Value: "payload", Expiration: deadline, HLC: stored}),
			rows.PutVertex(w, gen, expiringKey, graphstore.Vertex[string]{Value: "retained", Expiration: start.Add(time.Second), HLC: stored}),
			rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: barrierKey}, graphstore.Floor{HLC: stored}),
			rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: deletedKey}, graphstore.Floor{HLC: stored, Expiration: deadline}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	now := start
	c.applicationClock = func() time.Time { return now }
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(c.RestoreStorage(ctx, rows, view), view.Close()); err != nil {
		t.Fatal(err)
	}
	if err := c.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}

	if got := c.CausalMetadataStats().VertexEntries; got != 4 || c.VertexHLCCount() != 0 ||
		!c.vertexHasFloorsLocked(barrierKey) || !c.vertexHasFloorsLocked(deletedKey) {
		t.Fatalf("recovered Vertex causal entries = %d, watermarks=%d, barrier=%v, D4=%v",
			got, c.VertexHLCCount(), c.vertexCausalBarriers[barrierKey], c.vertexTombstones[deletedKey])
	}

	// Deliberately erase the mirror's admission inputs. The narrow Tarp
	// projection and floors still decide these operations.
	c.vertices.Delete(liveKey)
	c.clearVertexCausalBarrierLocked(barrierKey)
	c.clearVertexTombstoneLocked(deletedKey)
	tx, err := c.BeginVertexPutContext(ctx, []VertexItem[string, string]{
		{Key: liveKey, Value: "old"},
		{Key: barrierKey, Value: "old"},
		{Key: deletedKey, Value: "old"},
	}, older, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	result := tx.Result()
	tx.Abort()
	if !slices.Equal(result.Outcomes, []PutOutcome{PutOutcomeSuperseded, PutOutcomeSuperseded, PutOutcomeSuperseded}) {
		t.Fatalf("LWW outcomes = %+v", result)
	}

	tx, err = c.BeginVertexPutContext(ctx, []VertexItem[string, string]{{Key: liveKey, Value: "conditional"}}, newer, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	result = tx.Result()
	tx.Abort()
	if !slices.Equal(result.Outcomes, []PutOutcome{PutOutcomeConditionNotMet}) {
		t.Fatalf("conditional outcomes = %+v", result)
	}
	if tx, err := c.BeginVertexPutContext(ctx, []VertexItem[string, string]{
		{Key: liveKey, Value: "shorter", Expiration: start.Add(time.Hour)},
	}, newer, false, denyEveryReduction(1)); tx != nil || !errors.Is(err, ErrLifecycleEffectDenied) {
		t.Fatalf("shortening result = %v, %v", tx, err)
	}

	// Delete's Existed result observes retained physical presence, including
	// an elapsed TTL, in original request order.
	now = start.Add(time.Minute)
	deleted, err := c.BeginVertexDeleteContext(ctx, []string{expiringKey, expiringKey, barrierKey}, newer, deadline)
	if err != nil {
		t.Fatal(err)
	}
	defer deleted.Abort()
	deletedResult := deleted.Result()
	if len(deletedResult.AcceptedIndexes()) != 3 || !slices.Equal(deletedResult.Existed(), []bool{true, false, false}) {
		t.Fatalf("Delete outcomes = %+v", deletedResult)
	}
	selected := StorageKeys[string]{Vertices: []string{expiringKey, barrierKey}}
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return deleted.StoreRows(ctx, rows, snap, w, gen, selected)
	}); err != nil {
		t.Fatal(err)
	}
	deleted.Commit()
	if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		if _, found, err := rows.GetVertexMetadata(snap, gen, expiringKey); err != nil || found {
			t.Fatalf("deleted Vertex projection: found=%t err=%v", found, err)
		}
		floor, found, err := rows.GetFloor(snap, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: expiringKey})
		if err != nil || !found || floor.HLC != newer || !floor.Expiration.Equal(deadline) {
			t.Fatalf("committed Delete floor = %+v, %t, %v", floor, found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if tx, err := c.BeginVertexPutContext(cancelled, nil, newer, false, nil); tx != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled stage = %v, %v", tx, err)
	}
	if c.StorageError() != nil {
		t.Fatalf("cancellation fenced storage: %v", c.StorageError())
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if tx, err := c.BeginVertexDeleteContext(ctx, []string{expiringKey}, newer, deadline); tx != nil || !errors.Is(err, tarp.ErrClosed) {
		t.Fatalf("failed projection read = %v, %v", tx, err)
	}
	if !errors.Is(c.StorageError(), tarp.ErrClosed) {
		t.Fatalf("storage fence lost read error: %v", c.StorageError())
	}
}

func TestStagedVertexCausalUsageAfterStorageAbortAndRecovery(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(100, 0).UTC()
	oldDeadline := now.Add(time.Minute)
	oldStamp := hlc.Timestamp{WallNs: 10}
	const renewed, barrier, elapsed, added = "renewed", "barrier", "elapsed", "added"
	oldD4 := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: renewed}
	oldBarrier := graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: barrier}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutFloor(w, gen, oldD4, graphstore.Floor{HLC: oldStamp, Expiration: oldDeadline}),
			rows.PutFloor(w, gen, oldBarrier, graphstore.Floor{HLC: oldStamp}),
			rows.PutVertex(w, gen, elapsed, graphstore.Vertex[string]{Value: "retained", Expiration: oldDeadline, HLC: oldStamp}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	recoverCache := func() *GraphCache[string, string] {
		t.Helper()
		c := NewGraphCacheWithStaging[string, string](time.Hour)
		c.applicationClock = func() time.Time { return now }
		c.SetCausalMetadataLimits(CausalMetadataLimits{MaxVertexEntries: 4})
		view, err := db.Read()
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(c.RestoreStorage(ctx, rows, view), view.Close()); err != nil {
			t.Fatal(err)
		}
		if err := c.CompleteStorageRecovery(ctx); err != nil {
			t.Fatal(err)
		}
		return c
	}
	c := recoverCache()
	now = oldDeadline
	keys := []string{renewed, barrier, elapsed, added}
	newStamp := hlc.Timestamp{WallNs: 20}
	newDeadline := now.Add(time.Hour)
	// The retained elapsed Vertex's durable HLC still owns its slot.
	if c.VertexHLCCount() != 0 {
		t.Fatal("recovery left a resident mirror of the committed HLC")
	}
	tx, err := c.BeginVertexDeleteContext(ctx, []string{renewed, barrier, elapsed, added, added, "rejected"}, newStamp, newDeadline)
	if tx != nil {
		tx.Abort()
		t.Fatal("distinct new keys did not exceed the capacity")
	}
	var capacityErr *CausalMetadataCapacityError
	if !errors.As(err, &capacityErr) || capacityErr.Current != 3 || capacityErr.Requested != 2 {
		t.Fatalf("capacity error with physically retained elapsed Vertex and D4 = %v", err)
	}
	before := c.CausalMetadataStats()
	if before.VertexEntries != 3 || before.VertexRejected != 1 || !before.OldestVertexRetentionDeadline.Equal(oldDeadline) {
		t.Fatalf("causal usage before stage = %+v", before)
	}
	stageDelete := func() *VertexDeleteTransaction[string, string] {
		t.Helper()
		tx, err := c.BeginVertexDeleteContext(ctx, keys, newStamp, newDeadline)
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}
	selected := StorageKeys[string]{Vertices: keys}
	rejected := errors.New("reject graph writer batch")
	tx = stageDelete()
	if c.vertexCausalIdentityCount != 4 || c.vertexCausalHighWater != 4 ||
		c.vertexCausalBytesHighWater <= before.VertexEstimatedBytesHighWater {
		tx.Abort()
		t.Fatal("staged Delete did not exercise identity and byte high-water rollback")
	}
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		if err := tx.StoreRows(ctx, rows, snap, w, gen, selected); err != nil {
			return err
		}
		return rejected
	}); !errors.Is(err, rejected) {
		tx.Abort()
		t.Fatalf("staged storage failure = %v, want %v", err, rejected)
	}
	tx.Abort()
	if _, mirrored := c.vertexHLC[elapsed]; mirrored {
		t.Fatal("abort unexpectedly materialized the committed watermark")
	}
	if got := c.CausalMetadataStats(); got != before {
		t.Fatalf("causal usage after abort = %+v, want %+v", got, before)
	}
	if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		for _, key := range []graphstore.FloorKey[string]{oldD4, oldBarrier} {
			floor, found, err := rows.GetFloor(snap, gen, key)
			if err != nil || !found || floor.HLC != oldStamp {
				t.Fatalf("committed floor %v after abort = %+v/%t/%v", key, floor, found, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	tx = stageDelete()
	defer tx.Abort()
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return tx.StoreRows(ctx, rows, snap, w, gen, selected)
	}); err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	got := c.CausalMetadataStats()
	want := recoverCache().CausalMetadataStats()
	if got.VertexEntries != 4 || got.VertexEntriesHighWater != 4 || got.VertexRejected != 1 ||
		got.VertexEntries != want.VertexEntries || got.VertexEstimatedBytes != want.VertexEstimatedBytes ||
		!got.OldestVertexRetentionDeadline.Equal(newDeadline) ||
		!got.OldestVertexRetentionDeadline.Equal(want.OldestVertexRetentionDeadline) {
		t.Fatalf("causal usage after retry = %+v, recovered = %+v", got, want)
	}
}

func TestStagedVertexD4DeadlineRenewalsStayBoundedAcrossReopen(t *testing.T) {
	ctx := t.Context()
	dir, node := t.TempDir(), hlc.NodeID{1}
	db, err := graphstore.Open(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(4120, 0).UTC()
	early, later := now.Add(time.Hour), now.Add(2*time.Hour)
	first := hlc.Timestamp{WallNs: 1}
	assertFloor := func(view *graphstore.ReadView, key string, stamp hlc.Timestamp, deadline time.Time) {
		t.Helper()
		floor, found, err := rows.GetFloor(view.Snapshot, view.Generation,
			graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: key})
		if err != nil || !found || floor.HLC != stamp || !floor.Expiration.Equal(deadline) {
			t.Fatalf("D4 for %q = %+v/%t/%v, want %v until %v", key, floor, found, err, stamp, deadline)
		}
	}
	recoverGraph := func(db *graphstore.DB) *GraphCache[string, string] {
		t.Helper()
		graph := NewGraphCacheWithStaging[string, string](time.Hour)
		graph.applicationClock = func() time.Time { return now }
		graph.SetCausalMetadataLimits(CausalMetadataLimits{MaxVertexEntries: 2})
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			return graph.RestoreGraphOnlyStorageForServing(ctx, rows, view)
		}); err != nil {
			t.Fatal(err)
		}
		if err := graph.CompleteStorageRecovery(ctx); err != nil {
			t.Fatal(err)
		}
		return graph
	}
	graph := recoverGraph(db)
	selectDelete := func(keys []string, stamp hlc.Timestamp, deadline time.Time, reject error) {
		t.Helper()
		stage, err := graph.BeginVertexDeleteContext(ctx, keys, stamp, deadline)
		if err != nil {
			t.Fatal(err)
		}
		defer stage.Abort()
		if got := len(stage.Result().AcceptedIndexes()); got != len(keys) {
			t.Fatalf("accepted Delete slots = %d, want %d", got, len(keys))
		}
		scope := StorageKeys[string]{Vertices: keys}
		err = db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := stage.StoreRows(ctx, rows, snap, w, gen, scope); err != nil {
				return err
			}
			return reject
		})
		if !errors.Is(err, reject) {
			t.Fatalf("D4 selection = %v, want %v", err, reject)
		}
		if reject == nil {
			stage.StorageVerticesPublished(scope)
			stage.Commit()
		}
	}
	selectDelete([]string{"early"}, first, early, nil)
	selectDelete([]string{"later"}, first, later, nil)
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	initial := graph.CausalMetadataStats()
	selectDelete([]string{"early"}, hlc.Timestamp{WallNs: 2}, later.Add(time.Hour), errors.New("reject D4 selection"))
	if got := graph.CausalMetadataStats(); got != initial {
		t.Fatalf("aborted earliest renewal changed stats to %+v, want %+v", got, initial)
	}
	stamp, deadline := first, later
	for range 9 {
		stamp.WallNs++
		deadline = deadline.Add(time.Hour)
		selectDelete(slices.Repeat([]string{"later"}, 128), stamp, deadline, nil)
	}
	if got := graph.vertexTombstoneDeadlines.Len(); got != 2 {
		t.Fatalf("D4 deadline entries = %d for two retained identities, want 2", got)
	}
	// Direct Core stages may briefly carry a D4 with no deadline. Keep its
	// applied identity, but reject the durable encoding and restore the
	// replaced finite deadline on Abort.
	untimed, err := graph.BeginVertexDeleteContext(ctx, []string{"later"}, hlc.Timestamp{WallNs: stamp.WallNs + 1}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	func() {
		defer untimed.Abort()
		if expiration, retained := graph.vertexTombstoneDeadlineLocked("later"); !retained || !expiration.IsZero() {
			t.Fatalf("untimed applied D4 = %v/%t", expiration, retained)
		}
		if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			return untimed.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{Vertices: []string{"later"}})
		}); !errors.Is(err, graphstore.ErrInvalidRow) {
			t.Fatalf("untimed D4 durable encoding = %v, want invalid row", err)
		}
	}()
	if expiration, retained := graph.vertexTombstoneDeadlineLocked("later"); !retained || !expiration.Equal(deadline) {
		t.Fatalf("D4 after untimed Abort = %v/%t, want %v", expiration, retained, deadline)
	}
	shorter := deadline.Add(-time.Minute)
	selectDelete([]string{"later"}, stamp, shorter, nil)
	selectDelete([]string{"later"}, stamp, deadline, nil) // An equal HLC cannot extend retention.
	if got := graph.CausalMetadataStats(); got != initial || got.VertexEntries != 2 ||
		!got.OldestVertexRetentionDeadline.Equal(early) {
		t.Fatalf("renewals changed fixed-size causal usage or oldest deadline: %+v, initial %+v", got, initial)
	}
	assertFloor(old, "later", first, later)
	if err := errors.Join(old.Close(), db.Close()); err != nil {
		t.Fatal(err)
	}
	reopened, err := graphstore.OpenExisting(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	if err := reopened.WithReadView(func(view *graphstore.ReadView) error {
		assertFloor(view, "early", first, early)
		assertFloor(view, "later", stamp, shorter)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	recovered := recoverGraph(reopened)
	if got := recovered.CausalMetadataStats(); got != initial || recovered.vertexTombstoneDeadlines.Len() != 2 {
		t.Fatalf("reopened causal usage = %+v, want %+v", got, initial)
	}
}

func TestOwnedVertexDeleteMovesPinnedColdWatermarkToD4(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	deadline := now.Add(time.Minute)
	old, deletion := hlc.Timestamp{WallNs: 10}, hlc.Timestamp{WallNs: 20}
	keys := []string{"clocked", "clocked", "implicit", "absent"}
	storageKeys := StorageKeys[string]{Vertices: keys}
	barrier := graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: "barrier"}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, "clocked", graphstore.Vertex[string]{Value: "original", HLC: old, Expiration: deadline}),
			rows.PutVertex(w, gen, "implicit", graphstore.Vertex[string]{Value: "zero"}),
			rows.PutFloor(w, gen, barrier, graphstore.Floor{HLC: old}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	oldCut, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := oldCut.Close(); err != nil {
			t.Error(err)
		}
	})
	c := NewGraphCacheWithStaging[string, string](0)
	c.applicationClock = func() time.Time { return now }
	if err := c.RestoreStorage(ctx, rows, oldCut); err != nil {
		t.Fatal(err)
	}
	if !c.PutVertexWithExpirationHLC("warm", "unpublished", time.Time{}, old) {
		t.Fatal("failed to apply warm postimage")
	}
	delete(c.vertexHLC, "clocked")
	now = deadline // Still physically retained, but no longer visible.
	d4 := now.Add(time.Hour)
	for _, tc := range []struct {
		keys    []string
		stamp   hlc.Timestamp
		lineage uint64
	}{
		{keys, deletion, oldCut.Lineage() + 1},
		{keys, old, oldCut.Lineage()},
		{[]string{"clocked", "barrier"}, deletion, oldCut.Lineage()},
		{[]string{"clocked", "warm"}, deletion, oldCut.Lineage()},
	} {
		if got, err := c.ApplyStoredLocalVertexDeletes(ctx, tc.keys, tc.stamp, d4, tc.lineage); got != nil || !errors.Is(err, ErrStoredVertexPutPreimage) {
			t.Fatalf("unproved Delete %v = %v/%v", tc, got, err)
		}
		if _, _, present, cold := c.vertices.PeekResident("clocked"); !present || !cold {
			t.Fatal("preimage refusal applied an earlier slot")
		}
	}
	if c.StorageError() != nil || c.CausalMetadataStats().VertexEntries != 3 {
		t.Fatalf("preimage refusal changed the graph: storage=%v stats=%+v", c.StorageError(), c.CausalMetadataStats())
	}

	outcomes, err := c.ApplyStoredLocalVertexDeletes(ctx, keys, deletion, d4, oldCut.Lineage())
	want := DeleteOutcomes{{Accepted: true, Existed: true}, {Accepted: true}, {Accepted: true, Existed: true}, {Accepted: true}}
	if err != nil || !slices.Equal(outcomes, want) {
		t.Fatalf("Delete outcomes = %v/%v, want %v", outcomes, err, want)
	}
	if stats := c.CausalMetadataStats(); stats.VertexEntries != 5 || !stats.OldestVertexRetentionDeadline.Equal(d4) {
		t.Fatalf("clock transfer counted the old identity twice: %+v", stats)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return c.StoreRows(ctx, rows, snap, w, gen, storageKeys)
	}); err != nil {
		t.Fatal(err)
	}
	current, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := current.Close(); err != nil {
			t.Error(err)
		}
	})
	if oldRow, ok, err := rows.GetVertexMetadata(oldCut.Snapshot, oldCut.Generation, "clocked"); err != nil || !ok || oldRow.HLC != old || !oldRow.Expiration.Equal(deadline) {
		t.Fatalf("old pin = %+v/%t/%v", oldRow, ok, err)
	}
	for _, key := range []string{"clocked", "implicit", "absent"} {
		if _, ok, err := rows.GetVertexMetadata(current.Snapshot, current.Generation, key); err != nil || ok {
			t.Fatalf("committed Vertex %q present=%t err=%v", key, ok, err)
		}
		floorKey := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: key}
		if floor, ok, err := rows.GetFloor(current.Snapshot, current.Generation, floorKey); err != nil || !ok || floor.HLC != deletion || !floor.Expiration.Equal(d4) {
			t.Fatalf("committed D4 %q = %+v/%t/%v", key, floor, ok, err)
		}
	}
	if _, ok, err := rows.GetVertexMetadata(current.Snapshot, current.Generation, "warm"); err != nil || ok {
		t.Fatalf("unrelated warm effect reached disk: present=%t err=%v", ok, err)
	}
}

func TestOwnedPeerVertexPutsPlanAllSlotsFromPinnedPreimages(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	deadline := now.Add(time.Hour)
	old, pending, incoming, newer := hlc.Timestamp{WallNs: 10}, hlc.Timestamp{WallNs: 20}, hlc.Timestamp{WallNs: 30}, hlc.Timestamp{WallNs: 40}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for key, stamp := range map[string]hlc.Timestamp{"clocked": old, "ahead": newer, "implicit": {}, "barriered": old, "owner": old} {
			if err := rows.PutVertex(w, gen, key, graphstore.Vertex[string]{Value: key, HLC: stamp, Expiration: deadline}); err != nil {
				return err
			}
		}
		return rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: "d4"}, graphstore.Floor{HLC: newer, Expiration: deadline})
	}); err != nil {
		t.Fatal(err)
	}
	cut, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := cut.Close(); err != nil {
			t.Error(err)
		}
	})
	c := NewGraphCacheWithStaging[string, string](0)
	c.applicationClock = func() time.Time { return now }
	if err := c.RestoreStorage(ctx, rows, cut); err != nil {
		t.Fatal(err)
	}
	if !c.PutVertexWithExpirationHLC("owner", "unacknowledged", deadline, pending) ||
		!c.PutVertexWithExpirationHLC("warm-ahead", "pending newer", deadline, newer) {
		t.Fatal("failed to apply warm pending values")
	}
	// Keep the counted identities and elide only redundant acknowledged clocks.
	for _, key := range []string{"clocked", "ahead", "barriered"} {
		delete(c.vertexHLC, key)
	}
	origStats := c.CausalMetadataStats()
	owners := map[string]StoredVertexPutWitness[string]{"owner": {
		Stamp: pending, Expiration: deadline, Matches: func(value string) bool { return value == "unacknowledged" },
	}}
	items := []VertexItem[string, string]{
		{Key: "ahead", Value: "superseded on disk", Expiration: deadline},
		{Key: "clocked", Value: "first", Expiration: deadline},
		{Key: "owner", Value: "peer", Expiration: deadline},
		{Key: "clocked", Value: "last", Expiration: deadline},
		{Key: "d4", Value: "superseded by D4", Expiration: deadline},
		{Key: "implicit", Value: "first clock", Expiration: deadline},
		{Key: "implicit", Value: "clocked now", Expiration: deadline},
		{Key: "warm-ahead", Value: "superseded by warm", Expiration: deadline},
	}
	checkRefusal := func(input []VertexItem[string, string], ts hlc.Timestamp, witnessed map[string]StoredVertexPutWitness[string], want error) {
		t.Helper()
		if _, final, err := c.ApplyStoredReplicatedVertexPuts(ctx, input, ts, cut.Lineage(), witnessed); final != nil || !errors.Is(err, want) {
			t.Fatalf("refusal for %v = %v/%v, want %v", input, final, err, want)
		}
		if _, _, present, cold := c.vertices.PeekResident("clocked"); !present || !cold || c.CausalMetadataStats() != origStats {
			t.Fatal("refusal partially applied accepted slots")
		}
	}
	checkRefusal(items, incoming, nil, ErrStoredVertexPutPreimage)
	checkRefusal(items[1:2], old, nil, ErrStoredVertexPutPreimage)
	expired := append([]VertexItem[string, string](nil), items...)
	expired[2].Expiration = now
	checkRefusal(expired, incoming, owners, ErrReplicatedVertexPutExpired)

	outcomes, final, err := c.ApplyStoredReplicatedVertexPuts(ctx, items, incoming, cut.Lineage(), owners)
	live, oldResult := PutOutcomeAppliedAndLive, PutOutcomeSuperseded
	if err != nil || !slices.Equal(outcomes, []PutOutcome{oldResult, live, live, live, oldResult, live, live, oldResult}) || !slices.Equal(final, []int{2, 3, 6}) {
		t.Fatalf("peer Put outcomes=%v final=%v err=%v", outcomes, final, err)
	}
	for key, want := range map[string]string{"clocked": "last", "ahead": "ahead", "owner": "peer", "warm-ahead": "pending newer", "implicit": "clocked now"} {
		if got, found, err := c.ReadVertex(key); err != nil || !found || got != want {
			t.Fatalf("applied %q = %q/%t/%v, want %q", key, got, found, err, want)
		}
	}
	if stats := c.CausalMetadataStats(); stats.VertexEntries != origStats.VertexEntries+1 {
		t.Fatalf("Put incorrectly counted existing cold identity: %+v, was %+v", stats, origStats)
	}

	outcomes, final, err = c.ApplyStoredReplicatedVertexPuts(ctx, []VertexItem[string, string]{{Key: "barriered", CausalBarrier: true}}, incoming, cut.Lineage(), nil)
	if err != nil || !slices.Equal(outcomes, []PutOutcome{PutOutcomeExpired}) || !slices.Equal(final, []int{0}) || c.vertexCausalBarriers["barriered"] != incoming {
		t.Fatalf("peer barrier outcomes=%v final=%v floor=%v err=%v", outcomes, final, c.vertexCausalBarriers["barriered"], err)
	}
	if stats := c.CausalMetadataStats(); stats.VertexEntries != origStats.VertexEntries+1 {
		t.Fatalf("barrier incorrectly counted existing cold identity: %+v, was %+v", stats, origStats)
	}
}

func TestCommittedVertexMutationsTransferColdClockMembership(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	short, long := now.Add(time.Second), now.Add(time.Hour)
	old, next, ahead := hlc.Timestamp{WallNs: 10}, hlc.Timestamp{WallNs: 20}, hlc.Timestamp{WallNs: 30}
	original := map[string]graphstore.Vertex[string]{
		"replace": {Value: "old", Expiration: long, HLC: old},
		"renew":   {Value: "elapsed", Expiration: short, HLC: old},
		"keep":    {Value: "newer", Expiration: long, HLC: ahead},
		"barrier": {Value: "original", Expiration: long, HLC: old},
		"delete":  {Value: "original", Expiration: long, HLC: old},
		"zero":    {Value: "implicit", Expiration: long},
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for k, v := range original {
			if err := rows.PutVertex(w, gen, k, v); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	readGraph := func() *GraphCache[string, string] {
		t.Helper()
		c := NewGraphCacheWithStaging[string, string](0)
		c.applicationClock = func() time.Time { return now }
		view, err := db.Read()
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(c.RestoreStorage(ctx, rows, view), view.Close()); err != nil {
			t.Fatal(err)
		}
		return c
	}
	c := readGraph()
	for k := range original {
		delete(c.vertexHLC, k)
	}
	now = short
	publish := func(wantCount int, selected ...string) {
		t.Helper()
		if stats := c.CausalMetadataStats(); stats.VertexEntries != wantCount {
			t.Fatalf("after %q: causal identity count = %d, want %d", selected, stats.VertexEntries, wantCount)
		}
		keys := StorageKeys[string]{Vertices: selected}
		if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			return c.StoreRows(ctx, rows, snap, w, gen, keys)
		}); err != nil {
			t.Fatal(err)
		}
		c.StoragePublished(keys)
	}
	outcomes, err := c.PutVerticesFromCommittedCut(ctx, []VertexItem[string, string]{
		{Key: "keep", Value: "superseded", Expiration: long},
		{Key: "replace", Value: "first", Expiration: long},
		{Key: "replace", Value: "last", Expiration: long},
		{Key: "zero", Value: "first clock", Expiration: long},
	}, next, false, nil)
	live := PutOutcomeAppliedAndLive
	if err != nil || !slices.Equal(outcomes, []PutOutcome{PutOutcomeSuperseded, live, live, live}) {
		t.Fatalf("ordinary outcomes = %v, %v", outcomes, err)
	}
	publish(6, "replace", "zero")

	outcomes, err = c.PutVerticesFromCommittedCut(ctx, []VertexItem[string, string]{
		{Key: "keep", Value: "condition not met", Expiration: long},
		{Key: "renew", Value: "renewed at expiry", Expiration: long},
		{Key: "renew", Value: "duplicate", Expiration: long},
	}, next, true, nil)
	if err != nil || !slices.Equal(outcomes, []PutOutcome{PutOutcomeConditionNotMet, live, PutOutcomeConditionNotMet}) {
		t.Fatalf("ifAbsent outcomes = %v, %v", outcomes, err)
	}
	publish(6, "renew")

	outcomes, err = c.ApplyVertexPutsFromCommittedCut(ctx, []VertexItem[string, string]{{Key: "barrier", CausalBarrier: true}}, next)
	if err != nil || !slices.Equal(outcomes, []PutOutcome{PutOutcomeExpired}) {
		t.Fatalf("replicated barrier outcomes = %v, %v", outcomes, err)
	}
	publish(6, "barrier")
	deleted, err := c.DeleteVerticesFromCommittedCut(ctx, []string{"delete", "keep", "delete"}, next, long, true)
	if err != nil || !slices.Equal(deleted, DeleteOutcomes{{Accepted: true, Existed: true}, {}, {Accepted: true}}) {
		t.Fatalf("Delete outcomes = %v, %v", deleted, err)
	}
	publish(6, "delete")

	reopened := readGraph()
	stats, restoredStats := c.CausalMetadataStats(), reopened.CausalMetadataStats()
	// The live deadline heap can retain a lazy entry for the duplicate
	// Delete. Reopen reconstructs one entry per retained tombstone.
	if stats.VertexEntries != restoredStats.VertexEntries || stats.VertexEntriesHighWater != restoredStats.VertexEntriesHighWater ||
		!stats.OldestVertexRetentionDeadline.Equal(restoredStats.OldestVertexRetentionDeadline) {
		t.Fatalf("applied causal accounting = %+v, reopened = %+v", stats, restoredStats)
	}
	if value, found, err := reopened.ReadVertex("replace"); err != nil || !found || value != "last" || reopened.vertexCausalBarriers["barrier"] != next || reopened.vertexTombstones["delete"].ts != next {
		t.Fatalf("reopened live=%v/%t/%v barrier=%v D4=%v", value, found, err, reopened.vertexCausalBarriers["barrier"], reopened.vertexTombstones["delete"])
	}
}

func TestAppliedVertexCutUsesDurableColdAndPendingWarmClocks(t *testing.T) {
	c, cold, warm := newColdSnapshotTestGraph(t)
	ctx := t.Context()
	keys := []string{cold.Key, warm.Key}
	old := hlc.Timestamp{WallNs: cold.HLC.WallNs - 1}
	if skip, err := c.VertexPutsSupersededByAppliedFloors(ctx, keys, old); err != nil || !skip {
		t.Fatalf("older Put preflight = %t/%v", skip, err)
	}
	if skip, err := c.VertexPutsSupersededByAppliedFloors(ctx, keys, cold.HLC); err != nil || skip {
		t.Fatalf("equal Put preflight = %t/%v", skip, err)
	}
	items := []VertexItem[string, string]{{Key: cold.Key, Value: "stale"}, {Key: warm.Key, Value: "stale"}}
	if outcomes, err := c.ApplyVertexPutsFromAppliedCut(ctx, items, old); err != nil ||
		!slices.Equal(outcomes, []PutOutcome{PutOutcomeSuperseded, PutOutcomeSuperseded}) {
		t.Fatalf("older Put outcomes = %v/%v", outcomes, err)
	}
	if got := vertexByKey(c.SnapshotVertices()); got[cold.Key] != cold || got[warm.Key] != warm {
		t.Fatalf("older effects changed the Graph: %+v", got)
	}
	initial := c.CausalMetadataStats().VertexEntries
	next := hlc.Timestamp{WallNs: warm.HLC.WallNs + 1}
	want := DeleteOutcomes{{Accepted: true, Existed: true}, {Accepted: true, Existed: true}}
	if outcomes, err := c.DeleteVerticesFromAppliedCut(ctx, keys, next, time.Now().Add(time.Hour), false); err != nil || !slices.Equal(outcomes, want) {
		t.Fatalf("newer Delete outcomes = %v/%v, want %v", outcomes, err, want)
	}
	if got := c.CausalMetadataStats().VertexEntries; got != initial {
		t.Fatalf("newer Delete counted a cold identity twice: %d, want %d", got, initial)
	}
}

func TestNoncausalColdVertexWritesRetainCommittedClocks(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	wall := time.Now().UTC()
	elapsed, deadline := wall.Add(-time.Second), wall.Add(time.Hour)
	stamp := hlc.Timestamp{WallNs: 10, NodeID: hlc.NodeID{1}}
	keys := []string{"ordinary", "conditional", "batch-conditional", "born", "add", "put", "staged"}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for _, key := range keys {
			if err := rows.PutVertex(w, gen, key, graphstore.Vertex[string]{Value: key, HLC: stamp, Expiration: elapsed}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](0)
	now := elapsed.Add(-time.Second)
	graph.applicationClock = func() time.Time { return now }
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(graph.RestoreStorage(ctx, rows, view), view.Close()); err != nil {
		t.Fatal(err)
	}
	if len(graph.vertexHLC) != 0 {
		t.Fatal("fixture retained a resident cold clock")
	}
	now = wall
	if err := graph.PutVertexWithExpiration("ordinary", "replaced", deadline); err != nil {
		t.Fatal(err)
	}
	if !graph.PutVertexWithExpirationIfAbsent("conditional", "replaced", deadline) {
		t.Fatal("elapsed Vertex blocked singular ifAbsent")
	}
	if written, skips, err := graph.PutVerticesWithExpirationIfAbsentChecked([]VertexItem[string, string]{{Key: "batch-conditional", Value: "replaced", Expiration: deadline}, {Key: "ordinary"}}); err != nil || written != 1 || !slices.Equal(skips, []string{"ordinary"}) {
		t.Fatalf("batch ifAbsent written=%d skipped=%v err=%v", written, skips, err)
	}
	if err := graph.PutVertexWithExpiration("born", "expired", elapsed); err != nil {
		t.Fatal(err)
	}
	if !graph.AddEdgeWithExpirationContrib("add", "new", 2, deadline, ContribID{1}) {
		t.Fatal("Edge Add did not revive its endpoint")
	}
	graph.PutEdgeWithExpiration("put", "new", 3, deadline)
	add := []EdgeItem[string]{{Tail: "staged", Head: "new", Weight: 5, Expiration: deadline, ContribID: ContribID{2}}}
	tx, err := graph.BeginEdgeAdd(add, stamp, nil)
	if err != nil {
		t.Fatal(err)
	}
	tx.Abort()
	if _, deadline, present, cold := graph.vertices.PeekResident("staged"); !present || !cold || !deadline.Equal(elapsed) || graph.vertexHLC["staged"] != (hlc.Timestamp{}) {
		t.Fatalf("aborted endpoint changed residency: deadline=%v present=%t cold=%t clock=%v", deadline, present, cold, graph.vertexHLC["staged"])
	}
	tx, err = graph.BeginEdgeAdd(add, stamp, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()
	tx.Commit()
	if stats := graph.CausalMetadataStats(); stats.VertexEntries != len(keys) || stats.VertexEntriesHighWater != len(keys) {
		t.Fatalf("warming duplicated causal identities: %+v", stats)
	}
	for _, key := range keys {
		if got := graph.vertexHLC[key]; got != stamp {
			t.Fatalf("warm clock for %q = %v, want %v", key, got, stamp)
		}
	}
	if _, _, present, _ := graph.vertices.PeekResident("born"); present {
		t.Fatal("born-expired unsigned Put left a payload")
	}
	if got := graph.vertexHLC["new"]; got != (hlc.Timestamp{}) {
		t.Fatalf("new implicit endpoint acquired a clock: %v", got)
	}
	changed := StorageKeys[string]{Vertices: keys, Edges: []EdgeKey[string]{{Tail: "add", Head: "new"}, {Tail: "put", Head: "new"}, {Tail: "staged", Head: "new"}}}
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return graph.StoreRows(ctx, rows, snap, w, gen, changed)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		for _, key := range keys {
			meta, found, err := rows.GetVertexMetadata(snap, gen, key)
			if err != nil || found != (key != "born") || found && (meta.HLC != stamp || !meta.Expiration.Equal(deadline)) {
				t.Fatalf("durable %q = %+v/%t/%v", key, meta, found, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Closed storage makes any unexpected pin fail. Warm and absent targets
	// still use the same in-memory writes as before.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := graph.PutVertexWithExpiration("ordinary", "still warm", deadline); err != nil {
		t.Fatal(err)
	}
	if !graph.AddEdgeWithExpirationContrib("ordinary", "another-new", 1, deadline, ContribID{3}) || graph.StorageError() != nil {
		t.Fatalf("warm/absent targets unexpectedly used storage: %v", graph.StorageError())
	}
}
