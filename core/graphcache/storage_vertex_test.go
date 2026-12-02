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

	if got := c.CausalMetadataStats().VertexEntries; got != 4 || c.VertexHLCCount() != 2 ||
		!c.vertexHasFloorsLocked(barrierKey) || !c.vertexHasFloorsLocked(deletedKey) {
		t.Fatalf("recovered Vertex causal entries = %d, watermarks=%d, barrier=%v, D4=%v",
			got, c.VertexHLCCount(), c.vertexCausalBarriers[barrierKey], c.vertexTombstones[deletedKey])
	}

	// Deliberately erase the mirror's admission inputs. The narrow Tarp
	// projection and floors still decide these operations.
	c.vertices.Delete(liveKey)
	c.clearVertexHLCLocked(liveKey)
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
	// Keep the scalar count but withhold the elapsed Vertex's mirrored HLC
	// for this rejected admission. The exact cut still owns its slot.
	delete(c.vertexHLC, elapsed)
	tx, err := c.BeginVertexDeleteContext(ctx, []string{renewed, barrier, elapsed, added, added, "rejected"}, newStamp, newDeadline)
	if tx != nil {
		tx.Abort()
		t.Fatal("distinct new keys did not exceed the capacity")
	}
	c.vertexHLC[elapsed] = oldStamp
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
