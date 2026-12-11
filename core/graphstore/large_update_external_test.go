package graphstore_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestInterveningRowWritePreservesPendingEdgeAddOwners(t *testing.T) {
	t.Run("existing peer first", func(t *testing.T) { testInterveningRowWritePreservesPendingEdgeAddOwners(t, true, 1) })
	t.Run("new edge original first", func(t *testing.T) { testInterveningRowWritePreservesPendingEdgeAddOwners(t, false, 0) })
	t.Run("new edge peer first", func(t *testing.T) { testInterveningRowWritePreservesPendingEdgeAddOwners(t, false, 1) })
}

func testInterveningRowWritePreservesPendingEdgeAddOwners(t *testing.T, existing bool, firstOwner int) {
	t.Helper()
	ctx, dir, node := t.Context(), t.TempDir(), hlc.NodeID{1}
	db, err := graphstore.Open(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
	stamp := func(wall int64) hlc.Timestamp { return hlc.Timestamp{WallNs: wall, NodeID: node} }
	base := graphstore.Source{Weight: 5, HLC: stamp(1)}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		err := errors.Join(
			rows.PutVertex(w, gen, key.Tail, graphstore.Vertex[string]{}),
			rows.PutVertex(w, gen, key.Head, graphstore.Vertex[string]{}),
			rows.MarkSourceOrder(w, gen),
		)
		if err != nil || !existing {
			return err
		}
		return errors.Join(
			rows.PutEdge(w, gen, key, graphstore.Edge{HLC: base.HLC}),
			rows.ReplaceSource(w, gen, key, graphstore.SourceID{}, nil, &base),
		)
	}); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	cache := graphcache.NewGraphCacheWithStaging[string, string](time.Hour)
	if err := cache.RestoreStorage(ctx, rows, old); err != nil {
		t.Fatal(err)
	}
	ids := [2]graphcache.ContribID{{9}, {10}}
	var owners [2]*graphcache.StoredEdgeAddOwner[string, string]
	keys := graphcache.StorageKeys[string]{Edges: []graphcache.EdgeKey[string]{key}}
	rejected := errors.New("definitely rejected owner")
	for i, id := range ids {
		items := []graphcache.EdgeItem[string]{{
			Tail: key.Tail, Head: key.Head, ContribID: id, Weight: float32(i + 2), NoEndpointCreation: true,
		}}
		var stage *graphcache.EdgeAddTransaction[string, string]
		var err error
		if i == 0 {
			stage, err = cache.TryStoredEdgeAppend(ctx, items, stamp(2), nil)
		} else {
			stage, err = cache.TryStoredEdgeBatchAppendOverPending(ctx, items, stamp(3))
		}
		if err != nil || stage == nil {
			t.Fatalf("prepare Add %d: %v", i, err)
		}
		defer stage.Abort()
		want := float32(2)
		if existing {
			want += base.Weight
		}
		if i == 1 {
			want += 3
		}
		if got := stage.Result()[0]; got != (graphcache.EdgeAddOutcome{Effective: want, Accepted: true}) {
			t.Fatalf("Add %d outcome = %+v, want %g/accepted", i, got, want)
		}
		if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := stage.StoreRows(ctx, rows, snap, w, gen, keys); err != nil {
				return err
			}
			return rejected
		}); !errors.Is(err, rejected) {
			t.Fatalf("initial Add %d did not reach the intended rejection: %v", i, err)
		}
		if err := stage.RetainStoredEdgeAppend(true); err != nil {
			t.Fatal(err)
		}
		owners[i] = stage.StoredEdgeAddOwner()
		stage.Commit()
	}
	if err := writeInterveningServiceRow(ctx, db); err != nil {
		t.Fatal(err)
	}
	checkSources := func(view *graphstore.ReadView, expected [2]bool) {
		t.Helper()
		wantHeader := graphstore.Edge{}
		if existing {
			wantHeader.HLC = base.HLC
		}
		wantPresent := existing || expected[0] || expected[1]
		header, present, err := rows.GetEdge(view.Snapshot, view.Generation, key)
		if err != nil || present != wantPresent || present && header != wantHeader {
			t.Fatalf("Edge header = %+v/%t/%v, want %+v/%t", header, present, err, wantHeader, wantPresent)
		}
		var wasIncoming bool
		for incoming, err := range rows.IncomingEdges(ctx, view.Snapshot, view.Generation, key.Head) {
			if err != nil || incoming != key || wasIncoming {
				t.Fatalf("incoming locator = %+v/%v, duplicate=%t", incoming, err, wasIncoming)
			}
			wasIncoming = true
		}
		if wasIncoming != wantPresent {
			t.Fatalf("incoming locator exists=%t, want %t", wasIncoming, wantPresent)
		}
		for i, id := range ids {
			row, present, err := rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{ContribID: id})
			want := graphstore.Source{Weight: float32(i + 2), HLC: stamp(int64(i + 2))}
			if err != nil || present != expected[i] || present && !row.Equal(want) {
				t.Fatalf("Source %d = %+v/%t/%v, want presence %t", i, row, present, err, expected[i])
			}
		}
	}
	generation, lineage, revision := old.Generation, old.Lineage(), old.Revision
	check := func(store *graphstore.DB, expected [2]bool) {
		t.Helper()
		if err := store.WithReadView(func(view *graphstore.ReadView) error {
			if view.Generation != generation || view.Revision <= revision ||
				store == db && view.Lineage() != lineage {
				t.Fatalf("unexpected active cut %d, lineage %d, revision %d", view.Generation, view.Lineage(), view.Revision)
			}
			checkSources(view, expected)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	check(db, [2]bool{})
	var published [2]bool
	for _, i := range []int{firstOwner, 1 - firstOwner} {
		owner := owners[i]
		if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			return owner.StoreRows(ctx, rows, snap, w, gen, keys)
		}); err != nil {
			t.Fatalf("repair Add %d after later write: %v", i, err)
		}
		owner.StoragePublished()
		published[i] = true
		check(db, published)
		checkSources(old, [2]bool{})
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := graphstore.OpenExisting(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	check(reopened, [2]bool{true, true})
}

func TestInterveningRowWritePreservesImplicitEdgePutEndpoints(t *testing.T) {
	for _, name := range []string{"selected before later write", "repair after later write"} {
		t.Run(name, func(t *testing.T) {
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
			if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				return rows.MarkSourceOrder(w, g)
			}); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(db.EnsureTombstoneDeadlines(ctx), rows.EnsureIncomingEdgeIndex(ctx, db), db.EnsureTopologyStats(ctx)); err != nil {
				t.Fatal(err)
			}
			cache := graphcache.NewGraphCacheWithStaging[string, string](time.Hour)
			cache.RetainDanglingEdgeHistory()
			if err := cache.EnableDurableContributionTombstoneRecovery(); err != nil {
				t.Fatal(err)
			}
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				return cache.RestoreReceiptStorageWithConnectedOmission(ctx, rows, view)
			}); err != nil {
				t.Fatal(err)
			}
			if err := cache.CompleteStorageRecovery(ctx); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(cache.CertifyStorageVertexTombstones(ctx), cache.CertifyStorageContributionTombstones(ctx),
				cache.CertifyStorageEdgeTombstones(ctx)); err != nil {
				t.Fatal(err)
			}
			prior, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := prior.Close(); err != nil {
					t.Error(err)
				}
			}()
			key := graphcache.EdgeKey[string]{Tail: "tail", Head: "head"}
			stamp := hlc.Timestamp{WallNs: 2, NodeID: hlc.NodeID{1}}
			stage, err := cache.BeginStoredLocalEdgePuts(ctx, []graphcache.EdgeItem[string]{{Tail: key.Tail, Head: key.Head, Weight: 7}}, stamp, nil)
			if err != nil || stage == nil || stage.Result()[0] != graphcache.PutOutcomeAppliedAndLive {
				t.Fatalf("prepare Edge Put = %v, %v", stage, err)
			}
			defer stage.Abort()
			expected := cache.AppliedTombstoneWitnesses()
			write := func(writer graphcache.StorageRowWriter[string, string], refuse error) (graphstore.TombstoneWitnesses, error) {
				return db.UpdateRowsWithTombstoneWitnesses(ctx, func(g uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
					if err := writer.StoreRows(ctx, rows, snap, w, g, graphcache.StorageKeys[string]{}); err != nil {
						return err
					}
					return refuse
				}, nil, expected)
			}
			var refusal error
			if name == "repair after later write" {
				refusal = errors.New("definitely refused Edge Put")
			}
			published, err := write(stage, refusal)
			if !errors.Is(err, refusal) {
				t.Fatalf("initial Edge Put = %v, want %v", err, refusal)
			}
			var retained graphcache.StoredEdgeResetBatch[string, string]
			if refusal != nil {
				retained = stage.RetainForRepair()
				stage.Commit()
			}
			if err := writeInterveningServiceRow(ctx, db); err != nil {
				t.Fatal(err)
			}
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				if view.Generation != prior.Generation || view.Revision <= prior.Revision || view.Lineage() != prior.Lineage() {
					t.Fatalf("ordinary write changed generation or lineage, got %d/%d, prior %d/%d", view.Generation, view.Lineage(), prior.Generation, prior.Lineage())
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if refusal != nil {
				published, err = write(retained, nil)
				if err != nil {
					t.Fatalf("repair Edge Put after later write: %v", err)
				}
				err = cache.StorageRetainedEdgeResetsPublished(expected.Edge, published.Edge, retained)
			} else {
				err = stage.StorageEdgeResetsPublished(expected.Edge, published.Edge)
				if err == nil {
					stage.Commit()
				}
			}
			if err != nil || cache.StorageError() != nil {
				t.Fatalf("acknowledge Edge Put after later write: %v, storage fault %v", err, cache.StorageError())
			}
			if weight, live := cache.GetWeight(key.Tail, key.Head); weight != 7 || !live {
				t.Fatalf("selected Edge Put = %g/%t, want 7/live", weight, live)
			}
			for _, endpoint := range []string{key.Tail, key.Head} {
				if _, found, err := rows.GetVertex(prior.Snapshot, prior.Generation, endpoint); found || err != nil {
					t.Fatalf("old cut gained implicit Vertex %q: %t/%v", endpoint, found, err)
				}
				if value, found := cache.GetVertex(endpoint); !found || value != "" {
					t.Fatalf("implicit Vertex %q = %q/%t", endpoint, value, found)
				}
			}
		})
	}
}

func writeInterveningServiceRow(ctx context.Context, db *graphstore.DB) error {
	return db.UpdateServiceRows(ctx, func(gen uint64, _ *tarp.Snapshot, rows graphstore.Writer) error {
		rows.Put(append(graphstore.ServicePrefix(gen), 0x6f), []byte("intervening write"))
		return nil
	})
}
