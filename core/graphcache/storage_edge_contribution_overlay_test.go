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

func TestOrdinaryPendingAddContributionDeleteKeepsBoundedSources(t *testing.T) {
	for _, tc := range []struct {
		name               string
		surviving          int
		addRepairs         bool
		expiredPredecessor bool
		expiresAfterAdd    bool
	}{
		{name: "large committed bucket", surviving: 128},
		{name: "physically retired prior header"},
		{name: "pending ID replaces an expired selected Source", surviving: 2, expiredPredecessor: true},
		{name: "independent Source expires after Add", surviving: 2, expiresAfterAdd: true},
		{name: "original repair precedes point publication", surviving: 128, addRepairs: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			key := EdgeKey[string]{Tail: "a", Head: "b"}
			physical := graphstore.EdgeKey[string](key)
			stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
			header := graphstore.Edge{HLC: stamp(1), LastOrdinal: 7}
			reset := graphstore.Source{HLC: stamp(1), Weight: 1 << 24}
			target, masked, surviving := ContribID{1}, ContribID{250}, ContribID{251}
			now := time.Now().UTC()
			c, db, rows := newStoredEdgeReadTestGraph(t, time.Time{}, func(rows *graphstore.Rows[string, string], gen uint64, w graphstore.Writer, edge graphstore.EdgeKey[string]) error {
				if err := rows.UpdateEdge(w, gen, edge, header); err != nil {
					return err
				}
				if err := rows.ReplaceSource(w, gen, edge, graphstore.SourceID{}, &reset, nil); err != nil {
					return err
				}
				for i := 1; i <= tc.surviving+1; i++ {
					id := graphstore.SourceID{ContribID: ContribID{byte(i)}}
					if err := rows.ReplaceSource(w, gen, physical, id, nil, &graphstore.Source{HLC: stamp(2), Weight: 2}); err != nil {
						return err
					}
				}
				if tc.expiredPredecessor {
					return rows.ReplaceSource(w, gen, physical, graphstore.SourceID{ContribID: masked}, nil,
						&graphstore.Source{HLC: stamp(2), Weight: 16, Expiration: now.Add(-time.Second)})
				}
				if tc.expiresAfterAdd {
					return rows.ReplaceSource(w, gen, physical, graphstore.SourceID{ContribID: ContribID{252}}, nil,
						&graphstore.Source{HLC: stamp(2), Weight: 16, Expiration: now.Add(time.Hour)})
				}
				return nil
			})
			if err := c.CertifyStorageVertexTombstones(ctx); err != nil {
				t.Fatal(err)
			}
			if err := c.CertifyStorageEdgeTombstones(ctx); err != nil {
				t.Fatal(err)
			}
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			prepareTestUnprojectedEdges(t, c, old, key)
			c.applicationClock = func() time.Time { return now }
			initial := []EdgeItem[string]{
				{Tail: key.Tail, Head: key.Head, ContribID: masked, Weight: 8},
				{Tail: key.Tail, Head: key.Head, ContribID: surviving, Weight: 7},
			}
			outcomes, effects, err := c.AddEdgesCapturingStorageEffectsOnDisjointCut(ctx, initial, stamp(3), nil)
			if err != nil || len(outcomes) != 2 || !outcomes[0].Accepted || !outcomes[1].Accepted {
				t.Fatalf("ordinary Add = %v/%v", outcomes, err)
			}
			bucket := c.edges.bucket(key.Tail, key.Head)
			original := c.storage.pendingExistingEdgeAppends[key].original.owner
			addKeys := StorageKeys[string]{Edges: []EdgeKey[string]{key}, EdgeRemovals: effects.Floors}
			writeAdd := func() error {
				t.Helper()
				before := c.AppliedTombstoneWitnesses()
				after, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
					return c.StoreRows(ctx, rows, snap, w, gen, addKeys)
				}, nil, before)
				if err != nil {
					return err
				}
				c.StoragePublished(addKeys)
				return c.StorageEdgeWritePublished(before.Edge, after.Edge, addKeys)
			}
			deletes := []EdgeContributionKey[string]{
				{Tail: key.Tail, Head: key.Head, ContribID: masked},
				{Tail: key.Tail, Head: key.Head, ContribID: target},
				{Tail: key.Tail, Head: key.Head, ContribID: target},
			}
			if tc.expiresAfterAdd {
				now = now.Add(2 * time.Hour)
			}
			decisions, point, err := c.ApplyContributionDeletesCapturingRows(deletes, stamp(4), now.Add(time.Hour), false)
			if err != nil || !slices.Equal(decisions, DeleteOutcomes{{Accepted: true, Existed: true}, {Accepted: true, Existed: true}, {Accepted: true}}) {
				t.Fatalf("point Delete = %v/%v", decisions, err)
			}
			want := float32(tc.surviving*2 + 7)
			assertCold := func(changeCount int) {
				t.Helper()
				if !bucket.cold || len(bucket.values) != 0 || len(bucket.changes) != changeCount || bucket.fold.Weight != want ||
					c.storage.pendingExistingEdgeAppends[key].original.owner != original {
					t.Fatalf("C2 lost the bounded original Add: cold %t, values %d, journal %d, weight %g", bucket.cold, len(bucket.values), len(bucket.changes), bucket.fold.Weight)
				}
			}
			assertCold(3)
			publishPoint := func(refuse error) error {
				before := c.AppliedTombstoneWitnesses()
				after, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
					if err := point.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{}); err != nil {
						return err
					}
					return refuse
				}, nil, before)
				if err != nil {
					return err
				}
				if err := c.StorageContributionEdgeFloorsPublished(before.Edge, after.Edge, point); err != nil {
					return err
				}
				return c.StorageContributionTombstonesPublished(before.Contribution, after.Contribution, deletes)
			}
			if err := publishPoint(context.Canceled); !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled point attempt = %v", err)
			}
			assertCold(3)
			if tc.addRepairs {
				revision := db.CommittedRevision()
				if err := writeAdd(); !errors.Is(err, errStoredEdgeAddNeedsOwner) || c.StorageError() != nil ||
					db.CommittedRevision() != revision {
					t.Fatalf("overlapping Add repair changed the selected cut: %v (fault %v)", err, c.StorageError())
				}
				assertCold(3)
			}
			if err := publishPoint(nil); err != nil {
				t.Fatal(err)
			}
			assertCold(2)
			if retired := c.storage.pendingExistingEdgeAppends[key].retired != nil; retired != (tc.surviving == 0) {
				t.Fatalf("physical retirement = %t", retired)
			}
			if got, found := c.GetWeight(key.Tail, key.Head); !found || got != want {
				t.Fatalf("applied C2 view = %g/%t, want %g", got, found, want)
			}
			if err := writeAdd(); err != nil {
				t.Fatalf("original Add repair: %v", err)
			}
			if len(c.storage.pendingExistingEdgeAppends) != 0 || len(c.storage.pendingContributionDeletes) != 0 {
				t.Fatal("repaired WAL retained a pending owner")
			}
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				selected, found, err := rows.GetEdge(view.Snapshot, view.Generation, physical)
				if err != nil || !found || selected != header {
					t.Fatalf("repaired header = %+v/%t/%v", selected, found, err)
				}
				for _, id := range []ContribID{target, masked} {
					if _, found, err := rows.GetSource(view.Snapshot, view.Generation, physical, graphstore.SourceID{ContribID: id}); err != nil || found {
						t.Fatalf("repaired Add resurrected %x: %t/%v", id, found, err)
					}
				}
				if tc.expiresAfterAdd {
					id := graphstore.SourceID{ContribID: ContribID{252}}
					if _, found, err := rows.GetSource(view.Snapshot, view.Generation, physical, id); err != nil || found {
						t.Fatalf("original WAL kept an elapsed Source: %t/%v", found, err)
					}
				}
				summary, err := rows.Recovery(view.Rows()).SummarizeEdgeSources(ctx, physical, header, now)
				if err != nil || summary.Count != tc.surviving+1 || summary.Weight != want {
					t.Fatalf("repaired Sources = %+v/%v", summary, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if source, found, err := rows.GetSource(old.Snapshot, old.Generation, physical, graphstore.SourceID{ContribID: target}); err != nil || !found || source.Weight != 2 {
				t.Fatalf("old pin lost its Source = %+v/%t/%v", source, found, err)
			}
		})
	}
}
