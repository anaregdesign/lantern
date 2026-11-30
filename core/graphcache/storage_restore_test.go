package graphcache

import (
	"errors"
	"math"
	"testing"
	"time"
	"unsafe"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestRestoreStorageRejectsUnownedSources(t *testing.T) {
	for _, tail := range []string{"a", "m", "z"} {
		t.Run(tail, func(t *testing.T) {
			db, err := graphstore.Open(t.Context(), t.TempDir(), hlc.NodeID{1})
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
			if err != nil {
				t.Fatal(err)
			}
			key := graphstore.EdgeKey[string]{Tail: "m", Head: "h"}
			if err := db.UpdateRows(t.Context(), func(g uint64, _ *tarp.Snapshot, b graphstore.Writer) error {
				if err := rows.PutEdge(b, g, key, graphstore.Edge{LastOrdinal: 1}); err != nil {
					return err
				}
				// a/z have no header. m has a header but its local ordinal
				// exceeds the high-water mark even though the Add expired.
				sourceKey := graphstore.EdgeKey[string]{Tail: tail, Head: "h"}
				return rows.PutSource(b, g, sourceKey, graphstore.SourceID{Ordinal: 2}, graphstore.Source{Expiration: time.Unix(1, 0)})
			}); err != nil {
				t.Fatal(err)
			}
			view, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			defer view.Close()
			c := NewGraphCacheWithStaging[string, string](time.Hour)
			if err := c.RestoreStorage(t.Context(), rows, view); !errors.Is(err, graphstore.ErrInvalidRow) {
				t.Fatalf("restore = %v, want invalid row", err)
			}
		})
	}
}

func TestRestoreStorageStreamingRetainsColdSummaries(t *testing.T) {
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
	soon, later := now.Add(time.Hour), now.Add(2*time.Hour)
	zero := graphstore.EdgeKey[string]{Tail: "tail", Head: "zero"}
	nan := graphstore.EdgeKey[string]{Tail: "tail", Head: "nan"}
	dead := graphstore.EdgeKey[string]{Tail: "tail", Head: "dead"}
	floor := hlc.Timestamp{WallNs: 14, NodeID: hlc.NodeID{2}}
	const largeOrdinal = 700
	id := graphstore.SourceID{ContribID: [24]byte{2}}
	if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, b graphstore.Writer) error {
		for _, vertex := range []string{"tail", "zero", "nan", "dead"} {
			if err := rows.PutVertex(b, g, vertex, graphstore.Vertex[string]{Value: vertex}); err != nil {
				return err
			}
		}
		return errors.Join(
			putTestResetEdge(rows, b, g, zero, graphstore.Edge{HLC: floor, LastOrdinal: largeOrdinal}, graphstore.Source{Weight: 99, Expiration: now, HLC: floor}),
			rows.PutSource(b, g, zero, id, graphstore.Source{Weight: 5, Expiration: later, HLC: hlc.Timestamp{WallNs: 17}}),
			rows.PutSource(b, g, zero, graphstore.SourceID{Ordinal: 1}, graphstore.Source{Weight: -5, Expiration: soon}),
			putTestResetEdge(rows, b, g, nan, graphstore.Edge{}, graphstore.Source{Weight: math.Float32frombits(0x7fc12345)}),
			putTestResetEdge(rows, b, g, dead, graphstore.Edge{HLC: floor, LastOrdinal: 1}, graphstore.Source{Weight: 1, Expiration: now, HLC: floor}),
			rows.PutSource(b, g, dead, graphstore.SourceID{Ordinal: 1}, graphstore.Source{Weight: 1, Expiration: now}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	for first := uint64(2); first <= largeOrdinal; first += 128 {
		if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, b graphstore.Writer) error {
			for ordinal := first; ordinal <= min(largeOrdinal, first+127); ordinal++ {
				if err := rows.PutSource(b, g, zero, graphstore.SourceID{Ordinal: ordinal}, graphstore.Source{}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	legacyView, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer legacyView.Close()
	if err := rows.BuildSourceOrder(ctx, db); err != nil {
		t.Fatal(err)
	}
	orderedView, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer orderedView.Close()
	if orderedView.Generation != legacyView.Generation || orderedView.Revision != legacyView.Revision {
		t.Fatal("backfill advanced the application cut")
	}
	restore := func(v *graphstore.ReadView) *GraphCache[string, string] {
		t.Helper()
		c := NewGraphCacheWithStaging[string, string](time.Hour)
		c.applicationClock = func() time.Time { return now }
		if err := c.RestoreStorage(ctx, rows, v); err != nil {
			t.Fatal(err)
		}
		return c
	}
	legacy, ordered := restore(legacyView), restore(orderedView)
	if legacy.storage.sourceOrderVerified.Load() || !ordered.storage.sourceOrderVerified.Load() || !ordered.storage.recoveryExpired {
		t.Fatal("legacy and ordered recovery selected the wrong path or missed expiry")
	}
	for _, k := range []graphstore.EdgeKey[string]{zero, nan} {
		want, got := legacy.edges.bucket(k.Tail, k.Head), ordered.edges.bucket(k.Tail, k.Head)
		if want == nil || got == nil || !got.cold || got.values != nil || got.reader == nil ||
			got.stored.Count != want.stored.Count || got.stored.Explicit != want.stored.Explicit || got.stored.Permanent != want.stored.Permanent ||
			got.stored.Earliest != want.stored.Earliest || got.stored.Latest != want.stored.Latest || got.lastOrdinal != want.lastOrdinal ||
			got.lastHLC != want.lastHLC || math.Float32bits(got.stored.Weight) != math.Float32bits(want.stored.Weight) {
			t.Fatalf("%+v: streaming summary %+v, legacy %+v", k, got, want)
		}
		for _, cache := range []*GraphCache[string, string]{legacy, ordered} {
			tailID, headID, ok := cache.edges.lookupIDs(k.Tail, k.Head)
			if !ok {
				t.Fatalf("missing recovered endpoints for %+v", k)
			}
			tail, _ := cache.dict.resolve(tailID)
			head, _ := cache.dict.resolve(headID)
			stored := cache.edges.bucket(k.Tail, k.Head).reader.(*storedEdgeReader[string, string])
			if unsafe.StringData(stored.key.Tail) != unsafe.StringData(tail) ||
				unsafe.StringData(stored.key.Head) != unsafe.StringData(head) {
				t.Fatalf("recovered reader retained a separate endpoint key for %+v", k)
			}
		}
	}
	mixed := ordered.edges.bucket(zero.Tail, zero.Head)
	if !mixed.stored.Permanent || mixed.stored.Weight != 0 || !mixed.stored.Explicit || mixed.stored.Count != largeOrdinal+1 || mixed.stored.Earliest != soon || mixed.stored.Latest != later {
		t.Fatalf("mixed summary %+v", mixed)
	}
	if got := ordered.edges.bucket(nan.Tail, nan.Head); math.Float32bits(got.stored.Weight) != 0x7fc12345 {
		t.Fatalf("NaN payload changed: %08x", math.Float32bits(got.stored.Weight))
	}
	if ordered.edges.bucket(dead.Tail, dead.Head) != nil || ordered.edgeCausalBarriers[dead] != floor {
		t.Fatal("expired bucket did not become a causal barrier")
	}
	if err := ordered.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if err := rows.EnsureSourceOrder(ctx, db); err != nil {
		t.Fatalf("expiry invalidated the Source projection: %v", err)
	}
	mixed.reader = summaryOnlyReader{mixed.reader, t}
	if sum, expiration, found := mixed.snapshotAt(soon); !found || sum != 5 || !expiration.IsZero() {
		t.Fatalf("cold loader TTL transition = %v, %v", sum, found)
	}
}

func TestRestoreStorageProjectionFromHiddenCut(t *testing.T) {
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
	edge := graphstore.EdgeKey[string]{Tail: "same", Head: "absent"}
	expired := time.Unix(1, 0).UTC()
	floor := hlc.Timestamp{WallNs: 1, NodeID: hlc.NodeID{1}}
	write := func(gen uint64, w graphstore.Writer, text string, weight float32) error {
		if err := rows.PutVertex(w, gen, "same", graphstore.Vertex[string]{Value: text}); err != nil {
			return err
		}
		if err := rows.PutVertex(w, gen, "expired", graphstore.Vertex[string]{Value: "elapsed", Expiration: expired, HLC: floor}); err != nil {
			return err
		}
		if err := rows.PutEdge(w, gen, edge, graphstore.Edge{LastOrdinal: 1}); err != nil {
			return err
		}
		if err := rows.ReplaceSource(w, gen, edge, graphstore.SourceID{Ordinal: 1}, nil, &graphstore.Source{Weight: weight}); err != nil {
			return err
		}
		if err := rows.MarkIncomingEdgeIndex(w, gen); err != nil {
			return err
		}
		return rows.MarkSourceOrder(w, gen)
	}
	if err := db.UpdateRows(ctx, func(id uint64, _ *tarp.Snapshot, w graphstore.Writer) error { return write(id, w, "active", 2) }); err != nil {
		t.Fatal(err)
	}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if err := target.Apply(func(id uint64, w graphstore.Writer) error { return write(id, w, "hidden", 7) }); err != nil {
		t.Fatal(err)
	}
	if err := target.BuildTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	err = target.Inspect(ctx, func(_, staged graphstore.GenerationRows) error {
		if err := staged.VerifyGraphMetadata(ctx); err != nil {
			return err
		}
		candidate := NewGraphCacheWithStaging[string, string](time.Hour)
		candidate.EnableSearchIndex(textExtract, compareStringID)
		candidate.BeginSearchIndexRecovery()
		// The projection builder has no live database, and hydrating a cold
		// value during this walk would bypass its selected generation.
		candidate.storage = &storageResidency[string, string]{rows: rows}
		candidate.vertices.SetValueLoader(func(string, time.Time) (string, error) {
			t.Fatal("hidden projection attempted to hydrate a Vertex")
			return "", nil
		})
		if err := candidate.restoreStorage(ctx, rows.Recovery(staged)); err != nil {
			return err
		}
		if results := candidate.SearchVertices("hidden", 3, ""); len(results) != 1 || results[0].ID != "same" {
			t.Fatalf("hidden Search results = %+v", results)
		}
		if results := candidate.SearchVertices("active", 3, ""); len(results) != 0 {
			t.Fatalf("active text entered hidden Search: %+v", results)
		}
		if _, _, present, cold := candidate.vertices.PeekResident("same"); !present || !cold {
			t.Fatalf("hidden Vertex descriptor present=%t cold=%t", present, cold)
		}
		if _, _, present, _ := candidate.vertices.PeekResident("expired"); present || candidate.vertexCausalBarriers["expired"] != floor || !candidate.storage.recoveryExpired {
			t.Fatal("hidden expiry floor was lost")
		}
		bucket := candidate.edges.bucket(edge.Tail, edge.Head)
		if bucket == nil || !bucket.cold || len(bucket.values) != 0 || bucket.stored.Weight != 7 || bucket.stored.Count != 1 {
			t.Fatalf("hidden Edge descriptor = %+v", bucket)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = view.Close() }()
	// Reading the staged expiry floor must not reclaim the active payload.
	v, found, err := rows.GetVertex(view.Snapshot, view.Generation, "expired")
	if err != nil || !found || v.HLC != floor {
		t.Fatalf("active expired row changed: %+v, %t, %v", v, found, err)
	}
}
