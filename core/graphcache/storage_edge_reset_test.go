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
		weight, _, ok := bucket.snapshotAt(at, nil)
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

func TestColdDelayedResetWithoutPayloadRetainsNewerSuffix(t *testing.T) {
	for _, tc := range []struct {
		name            string
		deleteFirst     bool
		applyLowerPut   bool
		overlapResident bool
	}{
		{name: "born-expired Put"},
		{name: "Delete", deleteFirst: true},
		{name: "expired Delete followed by an older Put", deleteFirst: true, applyLowerPut: true},
		{name: "born-expired Put followed by a same-bucket Add", overlapResident: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			db, err := graphstore.Open(ctx, dir, hlc.NodeID{1})
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
			if err != nil {
				t.Fatal(err)
			}
			key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
			storageKeys := StorageKeys[string]{Edges: []EdgeKey[string]{key}}
			stamp := func(wall int64) hlc.Timestamp { return hlc.Timestamp{WallNs: wall} }
			now := time.Unix(100, 0)
			tombDeadline := now.Add(time.Second)
			header := graphstore.Edge{HLC: stamp(2), LastOrdinal: 1}
			reset := graphstore.Source{Weight: 8, HLC: header.HLC}
			initialCut := stamp(6)
			id := func(group byte, index int) graphstore.SourceID {
				var sourceID graphstore.SourceID
				sourceID.ContribID[0] = group
				binary.BigEndian.PutUint64(sourceID.ContribID[16:], uint64(index))
				return sourceID
			}
			// The previously retired HLC 5 and 6 Sources must remain absent
			// even if a later Put can be admitted at HLC 4.
			old := graphstore.Source{Weight: 31, HLC: stamp(5)}
			equal := graphstore.Source{Weight: 37, HLC: initialCut}
			anonymous := graphstore.Source{Weight: 3}
			const suffix = 98
			keep := func(i int) graphstore.Source {
				row := graphstore.Source{Weight: 1, HLC: stamp(9)}
				switch i {
				case 0:
					row.Expiration = time.Unix(100, 0)
				case 1:
					row.Expiration = time.Unix(102, 0)
				case 2:
					row.Weight = 1 << 25
				case 4:
					row.Weight = -(1 << 25)
				}
				return row
			}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				for i := range suffix {
					source := keep(i)
					if err := rows.ReplaceSource(w, gen, key, id(2, i), nil, &source); err != nil {
						return err
					}
				}
				return errors.Join(
					putTestResetEdge(rows, w, gen, key, header, reset),
					rows.ReplaceSource(w, gen, key, id(1, 0), nil, &old),
					rows.ReplaceSource(w, gen, key, id(1, 1), nil, &equal),
					rows.ReplaceSource(w, gen, key, graphstore.SourceID{Ordinal: 1}, nil, &anonymous),
					rows.PutVertex(w, gen, key.Tail, graphstore.Vertex[string]{}),
					rows.PutVertex(w, gen, key.Head, graphstore.Vertex[string]{}),
					rows.MarkSourceOrder(w, gen),
				)
			}); err != nil {
				t.Fatal(err)
			}
			pin, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			defer pin.Close()
			c := NewGraphCacheWithStaging[string, string](time.Hour)
			c.applicationClock = func() time.Time { return now }
			if err := c.RestoreStorage(ctx, rows, pin); err != nil {
				t.Fatal(err)
			}
			putExpired := func(ts hlc.Timestamp) {
				t.Helper()
				items := []EdgeItem[string]{{Tail: key.Tail, Head: key.Head, Weight: 100_000, Expiration: now}}
				if got := c.PutEdgesWithExpirationHLCOutcomes(items, ts); !slices.Equal(got, []PutOutcome{PutOutcomeExpired}) {
					t.Fatalf("born-expired Put outcomes = %v", got)
				}
			}
			watermark := initialCut
			if tc.deleteFirst {
				if got := c.DeleteEdgesHLCDecisions(storageKeys.Edges, initialCut, tombDeadline); !slices.Equal(got, DeleteOutcomes{{Accepted: true, Existed: true}}) {
					t.Fatalf("Delete outcomes = %v", got)
				}
				watermark = hlc.Timestamp{}
			} else {
				putExpired(initialCut)
			}
			bucket := c.edges.bucket(key.Tail, key.Head)
			checkJournal := func() {
				t.Helper()
				reader, pending := bucket.reader.(*pendingStoredResetReader[string, string])
				if !pending || !bucket.cold || cap(bucket.values) != 0 || len(bucket.changes) != 1 ||
					!bucket.changes[graphstore.SourceID{}].deleted || reader.hasReset ||
					reader.after.HLC != watermark || reader.dropThrough != initialCut {
					t.Fatalf("reset retained a resident Source postimage, or an incorrect reset: %+v", reader)
				}
			}
			checkJournal()
			rejected := errors.New("owner WAL rejected")
			write := func(failure error) error {
				return db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
					if err := c.StoreRows(ctx, rows, snap, w, gen, storageKeys); err != nil {
						return err
					}
					return failure
				})
			}
			if err := write(rejected); !errors.Is(err, rejected) {
				t.Fatalf("initial append = %v", err)
			}
			now = now.Add(2 * time.Second)
			if tc.applyLowerPut {
				watermark = stamp(4)
				putExpired(watermark)
				checkJournal()
			}
			var overlapped graphstore.Source
			if tc.overlapResident {
				overlapped = graphstore.Source{Weight: 4, HLC: stamp(10)}
				if !c.AddEdgeWithExpirationContribHLC(key.Tail, key.Head, overlapped.Weight, overlapped.Expiration, id(3, 0).ContribID, overlapped.HLC) || bucket.cold {
					t.Fatal("same-bucket Add did not take the resident fallback")
				}
			}
			sum := float32(0)
			for i := 2; i < suffix; i++ {
				sum += keep(i).Weight
			}
			sum += overlapped.Weight
			if got, _, live := bucket.snapshotAt(now, c.edges.edgeReader(key.Tail, key.Head).load); !live || math.Float32bits(got) != math.Float32bits(sum) {
				t.Fatalf("applied weight %g/%t, want %g/true", got, live, sum)
			}
			if err := write(nil); err != nil {
				t.Fatalf("owner retry = %v", err)
			}
			if !tc.overlapResident {
				// A second row plan on the already committed cut must
				// recognize the intentional absence of a reset row.
				if err := write(rejected); !errors.Is(err, rejected) {
					t.Fatalf("idempotent row plan = %v", err)
				}
			}
			c.StoragePublished(storageKeys)
			inspect := func(gen uint64, snap *tarp.Snapshot) error {
				wantHeader := graphstore.Edge{HLC: watermark, LastOrdinal: 1}
				if got, found, err := rows.GetEdge(snap, gen, key); err != nil || !found || got != wantHeader {
					t.Fatalf("repaired header %+v/%t/%v, want %+v", got, found, err, wantHeader)
				}
				fk := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: key.Tail, Head: key.Head}
				got, present, err := rows.GetFloor(snap, gen, fk)
				if err != nil || present != (watermark != (hlc.Timestamp{})) || got.HLC != watermark || !got.Expiration.IsZero() {
					t.Fatalf("Put floor = %+v/%t/%v", got, present, err)
				}
				fk.Kind = graphstore.EdgeTombstone
				got, present, err = rows.GetFloor(snap, gen, fk)
				if deleted := tc.deleteFirst && !tc.applyLowerPut; err != nil || present != deleted ||
					present && (got.HLC != initialCut || !got.Expiration.Equal(tombDeadline)) {
					t.Fatalf("Delete floor = %+v/%t/%v", got, present, err)
				}
				wantRows := make(map[graphstore.SourceID]graphstore.Source)
				first := 1
				if tc.overlapResident || tc.applyLowerPut {
					first = 2
				}
				for i := first; i < suffix; i++ {
					wantRows[id(2, i)] = keep(i)
				}
				if tc.overlapResident {
					wantRows[id(3, 0)] = overlapped
				}
				for row, err := range rows.Sources(ctx, snap, gen, key) {
					if err != nil {
						return err
					}
					want, present := wantRows[row.ID]
					if !present || !row.Source.Equal(want) {
						t.Fatalf("unexpected repaired Source %+v", row)
					}
					delete(wantRows, row.ID)
				}
				if len(wantRows) != 0 {
					t.Fatalf("owner retry lost %d surviving rows", len(wantRows))
				}
				return nil
			}
			if err := db.WithCommittedSnapshot(inspect); err != nil {
				t.Fatal(err)
			}
			if row, found, err := rows.GetSource(pin.Snapshot, pin.Generation, key, graphstore.SourceID{}); err != nil || !found || !row.Equal(reset) {
				t.Fatalf("old pin lost its original reset %+v/%t/%v", row, found, err)
			}
			if row, found, err := rows.GetSource(pin.Snapshot, pin.Generation, key, id(1, 0)); err != nil || !found || !row.Equal(old) {
				t.Fatalf("old pin lost its original old Source %+v/%t/%v", row, found, err)
			}
			if err := errors.Join(pin.Close(), db.Close()); err != nil {
				t.Fatal(err)
			}
			reopened, err := graphstore.OpenExisting(ctx, dir, hlc.NodeID{1})
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			current, err := reopened.Read()
			if err != nil {
				t.Fatal(err)
			}
			defer current.Close()
			next := NewGraphCacheWithStaging[string, string](time.Hour)
			next.applicationClock = func() time.Time { return now }
			if err := next.RestoreStorage(ctx, rows, current); err != nil {
				t.Fatal(err)
			}
			if got, live := next.GetWeight(key.Tail, key.Head); !live || math.Float32bits(got) != math.Float32bits(sum) {
				t.Fatalf("reopened weight %g/%t, want %g/true", got, live, sum)
			}
		})
	}
}
