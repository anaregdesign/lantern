package graphcache

import (
	"encoding/binary"
	"errors"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestColdDelayedLivePutRetainsNewerSuffixAcrossFailedPublication(t *testing.T) {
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
	key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
	keys := StorageKeys[string]{Edges: []EdgeKey[string]{EdgeKey[string](key)}}
	now := time.Unix(100, 0)
	expiredAtPut, expiresBeforeRepair := now.Add(time.Second), now.Add(3*time.Second)
	stamp := func(wall int64) hlc.Timestamp { return hlc.Timestamp{WallNs: wall} }
	header := graphstore.Edge{HLC: stamp(1), LastOrdinal: 1}
	base := graphstore.Source{HLC: header.HLC, Weight: 8}
	const older = 4100
	const newer = 256
	sourceID := func(group byte, index int) graphstore.SourceID {
		var id graphstore.SourceID
		id.ContribID[0] = group
		binary.BigEndian.PutUint64(id.ContribID[16:], uint64(index))
		return id
	}
	newSource := func(i int) graphstore.Source {
		row := graphstore.Source{HLC: stamp(10), Weight: 1}
		switch i {
		case 0:
			row.Expiration = expiredAtPut
			row.Weight = 4
		case 1:
			row.Expiration = expiresBeforeRepair
			row.Weight = 3
		case 2:
			row.Weight = -(1 << 25)
		}
		return row
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for i := range older {
			if err := rows.ReplaceSource(w, gen, key, sourceID(1, i), nil, &graphstore.Source{HLC: stamp(6), Weight: 7}); err != nil {
				return err
			}
		}
		for i := range newer {
			row := newSource(i)
			if err := rows.ReplaceSource(w, gen, key, sourceID(2, i), nil, &row); err != nil {
				return err
			}
		}
		return errors.Join(
			putTestResetEdge(rows, w, gen, key, header, base),
			rows.ReplaceSource(w, gen, key, graphstore.SourceID{Ordinal: 1}, nil, &graphstore.Source{Weight: 5}),
			rows.PutVertex(w, gen, key.Tail, graphstore.Vertex[string]{}),
			rows.PutVertex(w, gen, key.Head, graphstore.Vertex[string]{}),
			rows.MarkSourceOrder(w, gen),
		)
	}); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	c.applicationClock = func() time.Time { return now }
	if err := c.RestoreStorage(ctx, rows, old); err != nil {
		t.Fatal(err)
	}
	now = expiredAtPut
	putStamp := stamp(6) // Sources at exactly this HLC must also be removed.
	put := EdgeItem[string]{Tail: key.Tail, Head: key.Head, Weight: 1 << 25, Expiration: now.Add(10 * time.Second)}
	earlier := put
	earlier.Weight = 17
	got := c.PutEdgesWithExpirationHLCOutcomes([]EdgeItem[string]{earlier, put}, putStamp)
	if !slices.Equal(got, []PutOutcome{PutOutcomeAppliedAndLive, PutOutcomeAppliedAndLive}) {
		t.Fatalf("repeated delayed Put outcomes = %v; storage=%v", got, c.StorageError())
	}
	bucket := c.edges.bucket(key.Tail, key.Head)
	if reader, ok := bucket.reader.(*pendingStoredResetReader[string, string]); !ok || !bucket.cold || len(bucket.values) != 0 || len(bucket.changes) != 1 || reader.after.HLC != putStamp {
		t.Fatal("retained newer Sources were materialized")
	}
	wantSum := func(at time.Time) float32 {
		total := put.Weight
		for i := 1; i < newer; i++ {
			source := newSource(i)
			if cache.IsLiveAt(source.Expiration, at) {
				total += source.Weight
			}
		}
		return total
	}
	checkSum := func(at time.Time) {
		t.Helper()
		weight, _, ok := bucket.snapshotAt(at)
		if !ok || math.Float32bits(weight) != math.Float32bits(wantSum(at)) {
			t.Fatalf("weight = %g, live %t at %v; want %g", weight, ok, at, wantSum(at))
		}
	}
	checkSum(now)
	rejected := errors.New("definite WAL rejection")
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		if err := c.StoreRows(ctx, rows, snap, w, gen, keys); err != nil {
			return err
		}
		return rejected
	}); !errors.Is(err, rejected) {
		t.Fatalf("initial append = %v", err)
	}
	now = expiresBeforeRepair
	checkSum(now)
	func() {
		target, err := db.BeginGeneration()
		if err != nil {
			t.Fatal(err)
		}
		defer target.Abort()
		if err := c.WriteStorageGeneration(ctx, rows, target); err != nil {
			t.Fatal(err)
		}
		if err := target.Inspect(ctx, func(_, staged graphstore.GenerationRows) error {
			summary, err := rows.LiveSourceSummary(ctx, staged, graphstore.EdgeEntry[string]{
				Key: key, Edge: graphstore.Edge{HLC: putStamp, LastOrdinal: 1},
			}, now, true)
			if err == nil && (summary.Weight != wantSum(now) || summary.Count != newer-1) {
				t.Fatalf("staged delayed Put summary = %+v", summary)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}()
	var plans int
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		plans++
		if err := c.StoreRows(ctx, rows, snap, w, gen, keys); err != nil {
			return err
		}
		// Force the oversized-row replan with bounded service data, leaving
		// enough distinct old Source/order removals to spill its graph plan.
		log := append(graphstore.ServicePrefix(gen), 1)
		for range tarp.MaxWriteBatchEntries {
			w.Put(log, []byte("exact effect"))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if plans < 2 {
		t.Fatal("fixture did not exercise the oversized row planner")
	}
	checkSum(now)
	if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		h, found, err := rows.GetEdge(snap, gen, key)
		if err != nil || !found || h != (graphstore.Edge{HLC: putStamp, LastOrdinal: 1}) {
			t.Fatalf("committed header = %+v, %t, %v", h, found, err)
		}
		var count int
		for row, err := range rows.Sources(ctx, snap, gen, key) {
			if err != nil {
				return err
			}
			switch {
			case row.ID == (graphstore.SourceID{}):
				if !row.Source.Equal(graphstore.Source{HLC: putStamp, Weight: put.Weight, Expiration: put.Expiration}) {
					t.Fatalf("reset row = %+v", row)
				}
			case row.ID.ContribID[0] == 2:
				i := int(binary.BigEndian.Uint64(row.ID.ContribID[16:]))
				if i == 0 || !row.Source.Equal(newSource(i)) {
					t.Fatalf("retained Source changed: %+v", row)
				}
			default:
				t.Fatalf("superseded Source remained: %+v", row)
			}
			count++
		}
		if count != newer {
			t.Fatalf("committed Source count = %d, want %d", count, newer)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	c.StoragePublished(keys)
	if _, dirty := bucket.reader.(*pendingStoredResetReader[string, string]); dirty || len(bucket.changes) != 0 || !bucket.cold {
		t.Fatal("committed Put retained its journal")
	}
	checkSum(now)
	if row, found, err := rows.GetSource(old.Snapshot, old.Generation, key, graphstore.SourceID{}); err != nil || !found || !row.Equal(base) {
		t.Fatalf("old pinned reset = %+v, %t, %v", row, found, err)
	}

	// An intervening ordinary edit can still request a resident postimage.
	// Its writer must reconcile all rows, including the reset's older
	// prefix and expired survivors, rather than only the Add's journal.
	put.Weight = 13
	putStamp = stamp(7)
	if got := c.PutEdgesWithExpirationHLCOutcomes([]EdgeItem[string]{put}, putStamp); !slices.Equal(got, []PutOutcome{PutOutcomeAppliedAndLive}) {
		t.Fatalf("second delayed Put outcomes = %v", got)
	}
	addID := sourceID(3, 0)
	added := EdgeItem[string]{Tail: key.Tail, Head: key.Head, Weight: 2, ContribID: addID.ContribID}
	addStamp := stamp(11)
	if got := c.AddEdgesWithExpirationContribHLC([]EdgeItem[string]{added}, addStamp); len(got) != 1 || !got[0].Accepted || bucket.cold {
		t.Fatalf("intervening Add = %+v, bucket cold=%t", got, bucket.cold)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return c.StoreRows(ctx, rows, snap, w, gen, keys)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		if row, found, err := rows.GetSource(snap, gen, key, addID); err != nil || !found || row.HLC != addStamp || row.Weight != added.Weight {
			t.Fatalf("intervening Source = %+v, %t, %v", row, found, err)
		}
		if _, found, err := rows.GetSource(snap, gen, key, sourceID(2, 1)); err != nil || found {
			t.Fatalf("Source expired before second reset survived: %t, %v", found, err)
		}
		row, found, err := rows.GetSource(snap, gen, key, graphstore.SourceID{})
		if err != nil || !found || row.HLC != putStamp || row.Weight != put.Weight {
			t.Fatalf("second reset Source = %+v, %t, %v", row, found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
