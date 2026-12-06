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
		{name: "staged C2 crosses settled and pending Source expiry", surviving: 2, expiresAfterAdd: true},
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
			expiringAppend := graphstore.SourceID{ContribID: ContribID{253}}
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
			if tc.expiresAfterAdd {
				if err := c.CertifyStorageContributionTombstones(ctx); err != nil {
					t.Fatal(err)
				}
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
			if tc.expiresAfterAdd {
				initial = append(initial, EdgeItem[string]{
					Tail: key.Tail, Head: key.Head, ContribID: expiringAppend.ContribID, Weight: 32, Expiration: now.Add(time.Hour),
				})
			}
			outcomes, effects, err := c.AddEdgesCapturingStorageEffectsOnCheckedCut(ctx, initial, stamp(3), nil, nil)
			if err != nil || len(outcomes) != len(initial) || slices.ContainsFunc(outcomes, func(result EdgeAddOutcome) bool { return !result.Accepted }) {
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
			var stage *EdgeContributionDeleteTransaction[string, string]
			var point *AppliedContributionDeletes[string, string]
			var decisions DeleteOutcomes
			journalExtra := 0
			if tc.expiresAfterAdd {
				owners := map[EdgeKey[string]]AppliedEdgeRemovals[string]{key: effects.Floors}
				prepare := func() *EdgeContributionDeleteTransaction[string, string] {
					t.Helper()
					tx, err := c.PrepareStoredEdgeContributionDeleteOverPending(ctx, deletes, stamp(4), now.Add(time.Hour), false, owners, false)
					if err != nil || tx == nil {
						t.Fatalf("expired Source did not qualify the staged C2: %v", err)
					}
					t.Cleanup(tx.Abort)
					return tx
				}
				reader := bucket.reader.(*pendingStoredEdgeReader[string, string])
				beforeFold := bucket.fold
				beforeEntry := bucket.changes[expiringAppend]
				aborted := prepare()
				aborted.Apply()
				if !reader.ordinaryEdit.cutoff.Equal(now) || !bucket.changes[expiringAppend].deleted {
					t.Fatal("staged fold lost the pending Source expiry")
				}
				aborted.Abort()
				if !reader.ordinaryEdit.cutoff.IsZero() || bucket.changes[expiringAppend] != beforeEntry ||
					bucket.fold != beforeFold || len(bucket.changes) != len(initial) ||
					c.storage.pendingContributionDeletes[key] != 0 {
					t.Fatal("aborted fold changed the original cutoff, Source journal, or C2 custody")
				}
				stage = prepare()
				decisions = stage.Result()
				stage.Apply()
				journalExtra = 1
			} else {
				decisions, point, err = c.ApplyContributionDeletesCapturingRows(deletes, stamp(4), now.Add(time.Hour), false)
			}
			if err != nil || !slices.Equal(decisions, DeleteOutcomes{{Accepted: true, Existed: true}, {Accepted: true, Existed: true}, {Accepted: true}}) {
				t.Fatalf("point Delete = %v/%v", decisions, err)
			}
			want := float32(tc.surviving*2 + 7)
			assertCold := func(changeCount int) {
				t.Helper()
				if !bucket.cold || len(bucket.values) != 0 || len(bucket.changes) != changeCount+journalExtra || bucket.fold.Weight != want ||
					c.storage.pendingExistingEdgeAppends[key].original.owner != original {
					t.Fatalf("C2 lost the bounded original Add: cold %t, values %d, journal %d, weight %g", bucket.cold, len(bucket.values), len(bucket.changes), bucket.fold.Weight)
				}
			}
			assertCold(3)
			publishPoint := func(refuse error) error {
				before := c.AppliedTombstoneWitnesses()
				after, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
					var writer StorageRowWriter[string, string] = point
					if stage != nil {
						writer = stage
					}
					if err := writer.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{}); err != nil {
						return err
					}
					return refuse
				}, nil, before)
				if err != nil {
					return err
				}
				if stage != nil {
					if err := stage.StoragePendingContributionEdgesPublished(before.Edge, after.Edge); err != nil {
						return err
					}
					if err := stage.StorageContributionTombstonesPublished(before.Contribution, after.Contribution, deletes); err != nil {
						return err
					}
					stage.Commit()
					return nil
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
					for _, id := range []graphstore.SourceID{id, expiringAppend} {
						if _, found, err := rows.GetSource(view.Snapshot, view.Generation, physical, id); err != nil || found {
							t.Fatalf("original WAL kept elapsed Source %v: %t/%v", id, found, err)
						}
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

func TestTerminalContributionDeleteAcknowledgesOriginalAddWithoutGraphRows(t *testing.T) {
	for _, tc := range []struct {
		name         string
		priorRetired bool
		elapsed      bool
	}{
		{name: "last physical and pending Source"},
		{name: "physically retired by the prior C2", priorRetired: true},
		{name: "unselected elapsed Source retains physical ownership", elapsed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			key := EdgeKey[string]{Tail: "a", Head: "b"}
			physical := graphstore.EdgeKey[string](key)
			stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
			target, pending, elapsed := ContribID{1}, ContribID{2}, ContribID{3}
			now := time.Now().UTC()
			c, db, rows := newStoredEdgeReadTestGraph(t, time.Time{}, func(rows *graphstore.Rows[string, string], gen uint64, w graphstore.Writer, edge graphstore.EdgeKey[string]) error {
				if err := rows.ReplaceSource(w, gen, edge, graphstore.SourceID{}, &graphstore.Source{HLC: stamp(1), Weight: 1 << 24}, nil); err != nil {
					return err
				}
				if err := rows.ReplaceSource(w, gen, edge, graphstore.SourceID{ContribID: target}, nil, &graphstore.Source{HLC: stamp(2), Weight: 2}); err != nil {
					return err
				}
				if tc.elapsed {
					return rows.ReplaceSource(w, gen, edge, graphstore.SourceID{ContribID: elapsed}, nil,
						&graphstore.Source{HLC: stamp(2), Weight: 5, Expiration: now.Add(time.Hour)})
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
			outcomes, add, err := c.AddEdgesCapturingStorageEffectsOnCheckedCut(ctx, []EdgeItem[string]{
				{Tail: key.Tail, Head: key.Head, ContribID: pending, Weight: 7},
			}, stamp(3), nil, nil)
			want := float32(9)
			if tc.elapsed {
				want += 5
			}
			if err != nil || !slices.Equal(outcomes, EdgeAddOutcomes{{Accepted: true, Effective: want}}) {
				t.Fatalf("original Add = %v/%v", outcomes, err)
			}
			if tc.elapsed {
				now = now.Add(2 * time.Hour)
			}
			bucket := c.edges.bucket(key.Tail, key.Head)
			original := c.storage.pendingExistingEdgeAppends[key].original.owner
			addKeys := StorageKeys[string]{Edges: []EdgeKey[string]{key}, EdgeRemovals: add.Floors}
			keys := func(ids ...ContribID) []EdgeContributionKey[string] {
				var result []EdgeContributionKey[string]
				for _, id := range ids {
					result = append(result, EdgeContributionKey[string]{Tail: key.Tail, Head: key.Head, ContribID: id})
				}
				return result
			}
			applyPoint := func(keys []EdgeContributionKey[string], at int64) *AppliedContributionDeletes[string, string] {
				t.Helper()
				out, owner, err := c.ApplyContributionDeletesCapturingRows(keys, stamp(at), now.Add(time.Hour), false)
				if err != nil || len(out) != len(keys) {
					t.Fatalf("point Delete = %v/%v", out, err)
				}
				for _, slot := range out {
					if !slot.Accepted || !slot.Existed {
						t.Fatalf("point Delete lost a live target: %v", out)
					}
				}
				return owner
			}
			stagePoint := func(owner *AppliedContributionDeletes[string, string], refuse error) (graphstore.TombstoneWitnesses, graphstore.TombstoneWitnesses, error) {
				before := c.AppliedTombstoneWitnesses()
				after, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
					if err := owner.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{}); err != nil {
						return err
					}
					return refuse
				}, nil, before)
				return before, after, err
			}
			ackPoint := func(owner *AppliedContributionDeletes[string, string], keys []EdgeContributionKey[string], before, after graphstore.TombstoneWitnesses) {
				t.Helper()
				if err := c.StorageContributionEdgeFloorsPublished(before.Edge, after.Edge, owner); err != nil {
					t.Fatal(err)
				}
				if err := c.StorageContributionTombstonesPublished(before.Contribution, after.Contribution, keys); err != nil {
					t.Fatal(err)
				}
			}
			deletes := keys(target, pending)
			if tc.priorRetired {
				prior := applyPoint(keys(target), 4)
				before, after, err := stagePoint(prior, nil)
				if err != nil {
					t.Fatal(err)
				}
				ackPoint(prior, keys(target), before, after)
				deletes = keys(pending)
			}
			point := applyPoint(deletes, 5)
			pendingAppend := c.storage.pendingExistingEdgeAppends[key]
			if tc.elapsed {
				if pendingAppend.terminal != nil || len(point.terminalAppends) != 0 || c.EdgeCount() != 0 {
					t.Fatal("an untargeted elapsed Source qualified terminal WAL release")
				}
				before, after, err := stagePoint(point, nil)
				if err != nil {
					t.Fatal(err)
				}
				ackPoint(point, deletes, before, after)
				if err := db.WithReadView(func(view *graphstore.ReadView) error {
					if _, present, err := rows.GetEdge(view.Snapshot, view.Generation, physical); err != nil || !present {
						t.Fatalf("C2 removed a header still owned by an elapsed Source: %t/%v", present, err)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				return
			}
			if pendingAppend.terminal == nil || pendingAppend.original.owner != original || c.EdgeCount() != 0 ||
				bucket.reader != nil || len(bucket.values)+len(bucket.changes) != 0 || c.storage.unprojectedEdgeCount != 0 {
				t.Fatal("terminal C2 retained Source payloads, occupancy, or lost the original owner")
			}
			writeAdd := func() (graphstore.TombstoneWitnesses, graphstore.TombstoneWitnesses, error) {
				before := c.AppliedTombstoneWitnesses()
				after, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, _ graphstore.Writer) error {
					return c.StoreRows(ctx, rows, snap, terminalAppendNoRows{t}, gen, addKeys)
				}, nil, before)
				return before, after, err
			}
			assertRefused := func() {
				t.Helper()
				revision := db.CommittedRevision()
				err := db.WithReadView(func(view *graphstore.ReadView) error {
					return c.StoreRows(ctx, rows, view.Snapshot, terminalAppendNoRows{t}, view.Generation, addKeys)
				})
				if !errors.Is(err, errStoredEdgeAddNeedsOwner) || db.CommittedRevision() != revision || c.StorageError() != nil {
					t.Fatalf("original Add escaped a C2 without ACK: %v (fault %v)", err, c.StorageError())
				}
			}
			if _, _, err := stagePoint(point, context.Canceled); !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled point commit = %v", err)
			}
			assertRefused()
			before, after, err := stagePoint(point, nil)
			if err != nil {
				t.Fatal(err)
			}
			assertRefused()
			if _, _, err := writeAdd(); err == nil || c.StorageError() != nil {
				t.Fatalf("writer admitted an Edge witness that C2 had yet to acknowledge: %v", err)
			}
			ackPoint(point, deletes, before, after)
			if !pendingAppend.terminal.acknowledged {
				t.Fatal("exact C2 committed without releasing the original Add")
			}
			before, after, err = writeAdd()
			if err != nil || before != after {
				t.Fatalf("original Add changed the C2 witness: %v", err)
			}
			c.StoragePublished(addKeys)
			if err := c.StorageEdgeWritePublished(before.Edge, after.Edge, addKeys); err != nil {
				t.Fatal(err)
			}
			if c.EdgeCount() != 0 || len(c.storage.pendingExistingEdgeAppends)+len(c.storage.pendingEdgeTopology.edits) != 0 {
				t.Fatal("original Add restored Edge occupancy or left a pending owner")
			}
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				return rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, physical)
			}); err != nil {
				t.Fatal(err)
			}
			if source, found, err := rows.GetSource(old.Snapshot, old.Generation, physical, graphstore.SourceID{ContribID: target}); err != nil || !found || source.Weight != 2 {
				t.Fatalf("old pin lost its Source = %+v/%t/%v", source, found, err)
			}
		})
	}
}

type terminalAppendNoRows struct{ t *testing.T }

func (w terminalAppendNoRows) Put([]byte, []byte) {
	w.t.Fatal("terminal Add attempted to Put a Graph row")
}
func (w terminalAppendNoRows) Delete([]byte) {
	w.t.Fatal("terminal Add attempted to Delete a Graph row")
}
