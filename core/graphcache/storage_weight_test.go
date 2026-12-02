package graphcache

import (
	"encoding/binary"
	"fmt"
	"math"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func coldEdgePutRows(t testing.TB, key graphstore.EdgeKey[string], adds int, deadline time.Time) (*graphstore.Rows[string, string], *graphstore.ReadView) {
	t.Helper()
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
	stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, batch graphstore.Writer) error {
		if err := putTestResetEdge(rows, batch, gen, key, graphstore.Edge{HLC: stamp(1), LastOrdinal: 5}, graphstore.Source{HLC: stamp(1), Weight: 11}); err != nil {
			return err
		}
		if adds > 0 {
			if err := rows.ReplaceSource(batch, gen, key, graphstore.SourceID{Ordinal: 5}, nil, &graphstore.Source{Weight: 7}); err != nil {
				return err
			}
		}
		for i := range adds {
			var id graphstore.SourceID
			binary.BigEndian.PutUint32(id.ContribID[20:], uint32(i+1))
			source := graphstore.Source{HLC: stamp(2), Weight: 1}
			if i == 0 {
				source = graphstore.Source{HLC: stamp(3), Weight: 3, Expiration: deadline}
			}
			if err := rows.ReplaceSource(batch, gen, key, id, nil, &source); err != nil {
				return err
			}
		}
		return rows.MarkSourceOrder(batch, gen)
	}); err != nil {
		t.Fatal(err)
	}
	cut, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cut.Close() })
	return rows, cut
}

func TestColdEdgePutMatchesResidentReset(t *testing.T) {
	ctx := t.Context()
	key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
	now := time.Now().UTC()
	deadline := now.Add(time.Hour)
	stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
	rows, cut := coldEdgePutRows(t, key, 1024, deadline)
	restore := func(t *testing.T) *GraphCache[string, string] {
		t.Helper()
		c := NewGraphCacheWithStaging[string, string](time.Hour)
		c.applicationClock = func() time.Time { return now }
		if err := c.RestoreStorage(ctx, rows, cut); err != nil {
			t.Fatal(err)
		}
		return c
	}
	for _, tc := range []struct {
		name        string
		reset       int64
		complete    bool
		protected   bool
		wantSources int
	}{
		{"after every Source", 4, true, false, 1},
		{"protected endpoints", 4, true, true, 1},
		{"equal to latest Add", 3, false, false, 1},
		{"newer Add survives", 2, false, false, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resident, stored := restore(t), restore(t)
			ordinary, cold := resident.edges.bucket(key.Tail, key.Head), stored.edges.bucket(key.Tail, key.Head)
			if !ordinary.editLocked(now, resident.edges.edgeReader(key.Tail, key.Head).load) {
				t.Fatal("resident oracle failed to load")
			}
			if tc.complete {
				cold.reader = summaryOnlyReader{stored.edges.edgeReader(key.Tail, key.Head).load(), t}
			}
			item := EdgeItem[string]{Tail: key.Tail, Head: key.Head, Weight: -2, Expiration: deadline,
				NoEndpointCreation: tc.protected, DerivedAggregate: true}
			apply := func(c *GraphCache[string, string]) []PutOutcome {
				return c.PutEdgesWithExpirationHLCOutcomes([]EdgeItem[string]{item}, stamp(tc.reset))
			}
			if want, got := apply(resident), apply(stored); !slices.Equal(got, want) || !slices.Equal(got, []PutOutcome{PutOutcomeAppliedAndLive}) {
				t.Fatalf("stored outcomes %v, resident %v", got, want)
			}
			wantHeader, want := storageEdge(ordinary)
			header, got := storageEdge(cold)
			if cold.cold {
				sources, err := cold.reader.values()
				if err != nil {
					t.Fatal(err)
				}
				for _, source := range sources {
					row := source.sourceEntry()
					got[row.ID] = row.Source
				}
			}
			if header != wantHeader || header.LastOrdinal != 5 || len(got) != tc.wantSources || !reflect.DeepEqual(got, want) || cold.fold.Weight != ordinary.fold.Weight {
				t.Fatalf("stored postimage = %+v %v, sum %v; resident = %+v %v, sum %v", header, got, cold.fold.Weight, wantHeader, want, ordinary.fold.Weight)
			}
			if tc.wantSources == 1 {
				if cold.cold || cold.changes != nil || cap(cold.values) > tc.wantSources {
					t.Fatalf("complete reset kept discarded Sources: cold=%t changes=%d capacity=%d", cold.cold, len(cold.changes), cap(cold.values))
				}
			} else if !cold.cold || len(cold.changes) != 1 || cap(cold.values) != 0 {
				t.Fatalf("delayed reset hydrated retained Sources: cold=%t changes=%d capacity=%d", cold.cold, len(cold.changes), cap(cold.values))
			}
			for _, endpoint := range []string{key.Tail, key.Head} {
				if present := stored.vertices.HasAt(endpoint, now); present == tc.protected {
					t.Fatalf("endpoint %s present=%t, protected=%t", endpoint, present, tc.protected)
				}
			}
		})
	}
}

func TestStoredWeightFoldAcrossEditAndPublication(t *testing.T) {
	ctx := t.Context()
	key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
	at := time.Now().UTC()
	deadline := at.Add(time.Hour)
	rows, cut := coldEdgePutRows(t, key, 2, deadline)
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	c.applicationClock = func() time.Time { return at }
	if err := c.RestoreStorage(ctx, rows, cut); err != nil {
		t.Fatal(err)
	}
	bucket := c.edges.bucket(key.Tail, key.Head)
	if !bucket.cold || bucket.reader != nil || bucket.fold.Count != 4 || bucket.fold.Weight != 22 {
		t.Fatalf("initial retained fold = %+v", bucket.fold)
	}
	applied, value := bucket.addWithExpirationContribHLCAt(5, deadline.Add(time.Hour), ContribID{0x42}, hlc.Timestamp{WallNs: 4}, at, c.edges.edgeReader(key.Tail, key.Head).load)
	if !applied || value != 27 || bucket.cold || len(bucket.values) != 5 || bucket.fold.Count != 4 {
		t.Fatalf("resident Add = %v/%t, cold=%t values=%d fold=%+v", value, applied, bucket.cold, len(bucket.values), bucket.fold)
	}
	keys := StorageKeys[string]{Edges: []EdgeKey[string]{key}}
	if err := cut.Database().UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, batch graphstore.Writer) error {
		return c.StoreRows(ctx, rows, snap, batch, gen, keys)
	}); err != nil {
		t.Fatal(err)
	}
	c.StoragePublished(keys)
	if !bucket.cold || bucket.reader != nil || bucket.values != nil || bucket.changes != nil || bucket.fold.Count != 5 ||
		!bucket.fold.Earliest.Equal(deadline) || !bucket.fold.Latest.Equal(deadline.Add(time.Hour)) ||
		!bucket.fold.Explicit || !bucket.fold.Permanent || bucket.fold.Weight != 27 {
		t.Fatalf("published retained fold = %+v", bucket.fold)
	}
	// The ordinary point-read path already has the cached fold before the
	// first deadline. Borrowing the typed key must allocate nothing there.
	if allocs := testing.AllocsPerRun(100, func() {
		if weight, _, live := c.edges.getDetailAt(key.Tail, key.Head, at); !live || weight != 27 {
			t.Fatalf("cached point read = %v/%t", weight, live)
		}
	}); allocs != 0 {
		t.Fatalf("cached cold point read allocates %g objects", allocs)
	}
	summary, err := bucket.coldSummaryLocked(deadline, c.edges.edgeReader(key.Tail, key.Head).load)
	if err != nil || summary.Count != 4 || summary.Weight != 24 || bucket.fold.Count != 5 || bucket.fold.Weight != 27 {
		t.Fatalf("cold expiry observation = %+v/%v, retained fold = %+v", summary, err, bucket.fold)
	}
}

func TestStoredWeightFoldPreservesAcceptedFloatBits(t *testing.T) {
	at := time.Now().UTC()
	deadline := at.Add(time.Hour)
	for _, bits := range []uint32{0x80000000, 0x7fc12345, 0x7f800000} {
		w := newWeight()
		w.replace(math.Float32frombits(bits), deadline)
		bindWeight(w)
		cold, err := w.coldSummaryLocked(at, nil)
		if err != nil || math.Float32bits(cold.Weight) != bits || cold.Count != 1 ||
			!cold.Earliest.Equal(deadline) || !cold.Latest.Equal(deadline) {
			t.Fatalf("publish weight %08x as %08x with fold %+v: %v", bits, math.Float32bits(cold.Weight), cold, err)
		}
	}
}

// BenchmarkColdEdgePut stages the Graph rows of the same reset against an
// unchanged committed cut. Each iteration starts with a cold descriptor.
func BenchmarkColdEdgePut(b *testing.B) {
	for _, adds := range []int{0, 2, 64, 1024} {
		b.Run(fmt.Sprintf("explicitAdds=%d", adds), func(b *testing.B) {
			ctx := b.Context()
			key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
			now := time.Now().UTC()
			rows, cut := coldEdgePutRows(b, key, adds, now.Add(time.Hour))
			c := NewGraphCacheWithStaging[string, string](time.Hour)
			c.applicationClock = func() time.Time { return now }
			if err := c.RestoreStorage(ctx, rows, cut); err != nil {
				b.Fatal(err)
			}
			tail, head, _ := c.edges.lookupIDs(key.Tail, key.Head)
			before := c.edges.tf[tail].get(head)
			header := graphstore.Edge{HLC: before.lastHLC, LastOrdinal: before.lastOrdinal}
			item := []EdgeItem[string]{{Tail: key.Tail, Head: key.Head, Weight: 9}}
			keys := StorageKeys[string]{Edges: []EdgeKey[string]{EdgeKey[string](key)}}
			stamp := hlc.Timestamp{WallNs: 4}
			b.ReportAllocs()
			for b.Loop() {
				c.edges.replaceBucketLocked(tail, head, projectStoredBucket(header, before.fold))
				outcomes := c.PutEdgesWithExpirationHLCOutcomes(item, stamp)
				if outcomes[0] != PutOutcomeAppliedAndLive {
					b.Fatal(outcomes)
				}
				var batch tarp.WriteBatch
				if err := c.StoreRows(ctx, rows, cut.Snapshot, &batch, cut.Generation, keys); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
