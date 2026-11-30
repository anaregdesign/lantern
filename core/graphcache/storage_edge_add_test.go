package graphcache

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestStoredEdgeAddPreservesFoldAndPublication(t *testing.T) {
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
	key := graphstore.EdgeKey[string]{Tail: "a", Head: "b"}
	reverse := graphstore.EdgeKey[string]{Tail: "b", Head: "a"}
	now := time.Unix(100, 0)
	stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
	deadline := now.Add(time.Minute)
	err = db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		if err := putTestResetEdge(rows, w, gen, key, graphstore.Edge{HLC: stamp(1)}, graphstore.Source{Weight: 1 << 50, HLC: stamp(1)}); err != nil {
			return err
		}
		return errors.Join(
			putTestResetEdge(rows, w, gen, reverse, graphstore.Edge{HLC: stamp(1)}, graphstore.Source{Weight: 7, HLC: stamp(1)}),
			rows.ReplaceSource(w, gen, reverse, graphstore.SourceID{ContribID: ContribID{51}}, nil, &graphstore.Source{Weight: 4, HLC: stamp(4)}),
			rows.PutVertex(w, gen, "a", graphstore.Vertex[string]{}),
			rows.PutVertex(w, gen, "b", graphstore.Vertex[string]{}),
			rows.ReplaceSource(w, gen, key, graphstore.SourceID{ContribID: ContribID{50}}, nil, &graphstore.Source{Weight: -(1 << 50), HLC: stamp(3), Expiration: deadline}),
			rows.MarkSourceOrder(w, gen),
		)
	})
	if err != nil {
		t.Fatal(err)
	}
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := view.Close(); err != nil {
			t.Error(err)
		}
	})
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	c.applicationClock = func() time.Time { return now }
	if err := c.RestoreStorage(ctx, rows, view); err != nil {
		t.Fatal(err)
	}
	item := EdgeItem[string]{Tail: "a", Head: "b", ContribID: ContribID{100}, Weight: 1}
	prepare := func(item EdgeItem[string], ts hlc.Timestamp, accepted bool, effective float32, stored bool) *EdgeAddTransaction[string, string] {
		t.Helper()
		tx, err := c.BeginStoredEdgeAdd(ctx, []EdgeItem[string]{item}, ts, &WriteAdmission{RequireLiveEndpoints: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tx.Abort)
		outcome := tx.Result()[0]
		if outcome.Accepted != accepted || math.Float32bits(outcome.Effective) != math.Float32bits(effective) || (tx.stage.storedAppend != nil) != stored {
			t.Fatalf("ts=%v id=%x: outcome=%+v, stored=%t; want %t/%v, stored=%t", ts, item.ContribID, outcome, tx.stage.storedAppend != nil, accepted, effective, stored)
		}
		return tx
	}
	// An equal-HLC source with an earlier identity folds before the large
	// negative weight. Adding its 1 to the cached zero would be incorrect.
	earlier := item
	earlier.ContribID = ContribID{42}
	before := c.edges.bucket("a", "b")
	reader := before.reader
	before.reader = summaryOnlyReader{reader, t}
	prepare(earlier, stamp(3), true, 0, true).Abort()
	// A strictly earlier HLC also sorts before the large negative Source.
	prepare(item, stamp(2), true, 0, true).Abort()
	other := EdgeItem[string]{Tail: reverse.Tail, Head: reverse.Head, Weight: 5, ContribID: ContribID{42}}
	otherBucket := c.edges.bucket(reverse.Tail, reverse.Head)
	otherReader := otherBucket.reader
	otherBucket.reader = summaryOnlyReader{otherReader, t}
	distinct := []EdgeItem[string]{other, earlier}
	tryBatch := func(items []EdgeItem[string]) *EdgeAddTransaction[string, string] {
		t.Helper()
		tx, err := c.TryStoredEdgeAppend(ctx, items, stamp(3), &WriteAdmission{RequireLiveEndpoints: true})
		if err != nil {
			t.Fatal(err)
		}
		if tx != nil {
			t.Cleanup(tx.Abort)
		}
		return tx
	}
	tx := tryBatch(distinct)
	if tx == nil || !slices.Equal(tx.Result(), []EdgeAddOutcome{{Effective: 16, Accepted: true}, {Effective: 0, Accepted: true}}) {
		t.Fatal("independent buckets did not preserve their request-order folds")
	}
	tx.Abort()
	// Both incoming IDs follow the existing equal-HLC Source (50).
	// The second public outcome includes both in canonical order.
	upper, lower := item, item
	upper.ContribID, lower.ContribID = ContribID{90}, ContribID{60}
	upper.Weight, lower.Weight = 4, 3
	lower.Expiration = deadline.Add(-time.Second)
	tx = tryBatch([]EdgeItem[string]{upper, lower})
	if tx == nil || !slices.Equal(tx.Result(), []EdgeAddOutcome{{Effective: 4, Accepted: true}, {Effective: 7, Accepted: true}}) {
		t.Fatal("inverted tail pair did not stage both prefixes")
	}
	bucket := tx.stage.storedAppend.buckets[0]
	if len(bucket.sources) != 2 || bucket.sources[0].ID.ContribID != lower.ContribID || bucket.sources[1].ID.ContribID != upper.ContribID ||
		bucket.summary.Count != 4 || !bucket.summary.Earliest.Equal(lower.Expiration) || !bucket.summary.Permanent {
		t.Fatalf("inverted pair has incorrect retained Sources or TTL: %+v", bucket)
	}
	tx.Abort()
	third := upper
	third.ContribID = ContribID{95}
	elapsed := lower
	elapsed.Expiration = now
	for _, unsupported := range [][]EdgeItem[string]{{upper, upper}, {upper, lower, upper}, {upper, elapsed}} {
		if tryBatch(unsupported) != nil {
			t.Fatalf("staged a duplicate or expired Add: %+v", unsupported)
		}
	}
	repeat := other
	repeat.ContribID = ContribID{43}
	for _, tc := range []struct {
		name  string
		items []EdgeItem[string]
		want  []float32
	}{
		{"wider tail inversion", []EdgeItem[string]{upper, lower, third}, []float32{4, 7, 11}},
		{"interleaved Sources and buckets", []EdgeItem[string]{other, upper, earlier, repeat, lower}, []float32{16, 4, 4, 21, 7}},
	} {
		tx = tryBatch(tc.items)
		if tx == nil {
			t.Fatalf("%s: did not stream the stored bucket", tc.name)
		}
		for i, out := range tx.Result() {
			if !out.Accepted || math.Float32bits(out.Effective) != math.Float32bits(tc.want[i]) {
				t.Fatalf("%s outcome %d: %+v, want accepted with weight %v", tc.name, i, out, tc.want[i])
			}
		}
		tx.Abort()
	}
	otherBucket.reader = otherReader
	before.reader = reader
	prepare(item, stamp(1), false, 0, false).Abort()
	expired := item
	expired.Expiration = now
	prepare(expired, stamp(4), true, 0, false).Abort()

	keys := StorageKeys[string]{Edges: []EdgeKey[string]{EdgeKey[string](key)}}
	write := func(tx *EdgeAddTransaction[string, string], reject error) error {
		return db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := tx.StoreRows(ctx, rows, snap, w, gen, keys); err != nil {
				return err
			}
			return reject
		})
	}
	failed := prepare(item, stamp(3), true, 1, true)
	rejected := errors.New("reject after row staging")
	if err := write(failed, rejected); !errors.Is(err, rejected) {
		t.Fatal(err)
	}
	failed.Abort()
	applied := prepare(item, stamp(3), true, 1, true)
	if err := write(applied, nil); err != nil {
		t.Fatal(err)
	}
	c.StoragePublished(keys)
	applied.Commit()
	duplicate := prepare(item, stamp(4), false, 1, false)
	if len(duplicate.stage.plans) != 0 {
		t.Fatal("duplicate hydrated a projected bucket")
	}
	duplicate.Abort()
	id := graphstore.SourceID{ContribID: item.ContribID}
	if _, present, err := rows.GetSource(view.Snapshot, view.Generation, key, id); err != nil || present {
		t.Fatalf("old read cut: present=%v err=%v", present, err)
	}
	if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		entry, present, err := rows.GetSource(snap, gen, key, id)
		if err == nil && (!present || entry.Weight != 1 || entry.HLC != stamp(3)) {
			t.Fatalf("committed Source=%+v present=%v", entry, present)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	now = deadline
	if tryBatch(distinct) != nil {
		t.Fatal("batch used a retained sum at its first Source deadline")
	}
	newItem := item
	newItem.ContribID = ContribID{101}
	prepare(newItem, stamp(5), true, 1<<50, false).Abort()

	// A definite failure keeps a cold Source journal. Reads after the first
	// pending expiry must still combine the permanent pending Source exactly
	// once, including during the durable-commit-to-journal-release boundary.
	now = deadline.Add(-time.Minute)
	short, permanent := item, item
	short.ContribID, permanent.ContribID = ContribID{110}, ContribID{120}
	short.Weight, permanent.Weight = 4, 7
	short.Expiration = now.Add(time.Second)
	pending := tryBatch([]EdgeItem[string]{permanent, short})
	if pending == nil || !slices.Equal(pending.Result(), []EdgeAddOutcome{{Effective: 8, Accepted: true}, {Effective: 12, Accepted: true}}) {
		t.Fatal("could not stage the pending Sources")
	}
	if err := write(pending, rejected); !errors.Is(err, rejected) {
		t.Fatal(err)
	}
	if err := pending.RetainStoredEdgeAppend(); err != nil {
		t.Fatal(err)
	}
	pending.Commit()
	pendingBucket := c.edges.bucket(key.Tail, key.Head)
	if !pendingBucket.cold || len(pendingBucket.values) != 0 || len(pendingBucket.changes) != 2 {
		t.Fatalf("pending Source journal is not bounded to the incoming Adds")
	}
	checkExpiry := func() {
		t.Helper()
		if weight, _, ok := pendingBucket.snapshotAt(short.Expiration); !ok || weight != 8 {
			t.Fatalf("weight at the pending Source deadline = %g, found %t", weight, ok)
		}
	}
	checkExpiry()
	checkMatch := func(want bool) {
		t.Helper()
		current, err := db.Read()
		if err != nil {
			t.Fatal(err)
		}
		defer current.Close()
		if got, err := c.MatchesStorageGeneration(ctx, rows, current); err != nil || got != want {
			t.Fatalf("generation match = %t, %v; want %t", got, err, want)
		}
	}
	checkMatch(false)
	func() {
		target, err := db.BeginGeneration()
		if err != nil {
			t.Fatal(err)
		}
		defer target.Abort()
		now = short.Expiration
		if err := c.WriteStorageGeneration(ctx, rows, target); err != nil {
			t.Fatal(err)
		}
		err = target.Inspect(ctx, func(_, staged graphstore.GenerationRows) error {
			entry := graphstore.EdgeEntry[string]{Key: key, Edge: graphstore.Edge{HLC: stamp(1)}}
			summary, err := rows.LiveSourceSummary(ctx, staged, entry, now.Add(-time.Nanosecond), true)
			if err == nil && (summary.Count != 5 || summary.Weight != 12) {
				t.Fatalf("hidden generation omitted retained pending Sources: %+v", summary)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}()
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return c.StoreRows(ctx, rows, snap, w, gen, keys)
	}); err != nil {
		t.Fatal(err)
	}
	checkExpiry()
	checkMatch(true)
	pendingID := graphstore.SourceID{ContribID: permanent.ContribID}
	expected := pendingBucket.changes[pendingID]
	wrong := expected
	wrong.source.Weight++
	pendingBucket.changes[pendingID] = wrong
	checkMatch(false)
	pendingBucket.changes[pendingID] = expected
	c.StoragePublished(keys)
	if _, pending := pendingBucket.reader.(*pendingStoredEdgeReader[string, string]); pending || len(pendingBucket.changes) != 0 {
		t.Fatal("committed repair retained the pending Sources in RAM")
	}
	checkExpiry()
}

// BenchmarkStoredSingleAdd measures planning and staging against the same
// committed bucket. Abort leaves that cut intact for the next iteration.
func BenchmarkStoredSingleAdd(b *testing.B) {
	for _, count := range []int{8, 1024} {
		b.Run(fmt.Sprintf("existing=%d", count), func(b *testing.B) {
			ctx := b.Context()
			db, err := graphstore.Open(ctx, b.TempDir(), hlc.NodeID{1})
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() {
				if err := db.Close(); err != nil {
					b.Error(err)
				}
			})
			rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
			if err != nil {
				b.Fatal(err)
			}
			key := graphstore.EdgeKey[string]{Tail: "a", Head: "b"}
			stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				if err := putTestResetEdge(rows, w, gen, key, graphstore.Edge{HLC: stamp(1)}, graphstore.Source{Weight: 3, HLC: stamp(1)}); err != nil {
					return err
				}
				for i := range count {
					var id graphstore.SourceID
					binary.BigEndian.PutUint32(id.ContribID[20:], uint32(i+1))
					if err := rows.ReplaceSource(w, gen, key, id, nil, &graphstore.Source{Weight: 1, HLC: stamp(int64(i + 3))}); err != nil {
						return err
					}
				}
				return errors.Join(rows.PutVertex(w, gen, key.Tail, graphstore.Vertex[string]{}),
					rows.PutVertex(w, gen, key.Head, graphstore.Vertex[string]{}), rows.MarkSourceOrder(w, gen))
			}); err != nil {
				b.Fatal(err)
			}
			view, err := db.Read()
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() {
				if err := view.Close(); err != nil {
					b.Error(err)
				}
			})
			c := NewGraphCacheWithStaging[string, string](time.Hour)
			if err := c.RestoreStorage(ctx, rows, view); err != nil {
				b.Fatal(err)
			}
			item := []EdgeItem[string]{{Tail: key.Tail, Head: key.Head, Weight: 2, ContribID: ContribID{0x90}}}
			keys := StorageKeys[string]{Edges: []EdgeKey[string]{EdgeKey[string](key)}}
			stage := func(b *testing.B, tx *EdgeAddTransaction[string, string], err error) {
				b.Helper()
				if err != nil {
					b.Fatal(err)
				}
				var batch tarp.WriteBatch
				if err := tx.StoreRows(ctx, rows, view.Snapshot, &batch, view.Generation, keys); err != nil {
					b.Fatal(err)
				}
				tx.Abort()
			}
			for _, tc := range []struct {
				name string
				at   int64
			}{{"append", int64(count + 3)}, {"middle", int64(count/2 + 3)}} {
				b.Run(tc.name, func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						tx, err := c.BeginStoredEdgeAdd(ctx, item, stamp(tc.at), nil)
						stage(b, tx, err)
					}
				})
			}
			items := []EdgeItem[string]{item[0], item[0], item[0]}
			items[1].ContribID[0], items[2].ContribID[0] = 0x70, 0x80
			middle := stamp(int64(count/2 + 3))
			b.Run("interleaved/stream", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					tx, err := c.BeginStoredEdgeAdd(ctx, items, middle, nil)
					stage(b, tx, err)
				}
			})
			b.Run("interleaved/resident", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					tx, err := c.BeginReplicatedEdgeAdd(items, middle)
					stage(b, tx, err)
				}
			})
		})
	}
}
