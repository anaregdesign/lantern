package graphcache

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestEdgeResetTransactionStagesBeforePublishing(t *testing.T) {
	for _, name := range []string{"GraphOnly", "Receipt", "Receipt projected terminal"} {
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
			now := time.Now()
			key := graphstore.EdgeKey[string]{Tail: "a", Head: "b"}
			other := graphstore.EdgeKey[string]{Tail: key.Tail, Head: "other"}
			oldStamp := hlc.Timestamp{WallNs: 2}
			floorStamp := hlc.Timestamp{WallNs: 1}
			first, next := now.Add(time.Hour).UTC(), now.Add(2*time.Hour).UTC()
			if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				return errors.Join(
					rows.PutVertex(w, g, key.Tail, graphstore.Vertex[string]{Value: "tail"}),
					rows.PutVertex(w, g, key.Head, graphstore.Vertex[string]{Value: "head"}),
					putTestResetEdge(rows, w, g, key, graphstore.Edge{HLC: oldStamp}, graphstore.Source{HLC: oldStamp, Weight: 3}),
					rows.PutFloor(w, g, graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: key.Tail, Head: key.Head}, graphstore.Floor{HLC: floorStamp, Expiration: first}),
					rows.PutFloor(w, g, graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: other.Tail, Head: other.Head}, graphstore.Floor{HLC: floorStamp, Expiration: next}),
					rows.MarkSourceOrder(w, g),
				)
			}); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(db.EnsureTombstoneDeadlines(ctx), rows.EnsureIncomingEdgeIndex(ctx, db), db.EnsureTopologyStats(ctx)); err != nil {
				t.Fatal(err)
			}
			var c *GraphCache[string, string]
			projectedReceipt := name == "Receipt projected terminal"
			if name == "Receipt" {
				c = recoverTestReceiptTopology(t, db, rows, func() time.Time { return now })
			} else {
				c = NewGraphCacheWithStaging[string, string](time.Hour)
				c.applicationClock = func() time.Time { return now }
				restore := c.RestoreGraphOnlyStorageForServing
				if projectedReceipt {
					if err := c.EnableDurableContributionTombstoneRecovery(); err != nil {
						t.Fatal(err)
					}
					restore = c.RestoreReceiptStorageForServing
				}
				if err := db.WithReadView(func(view *graphstore.ReadView) error {
					return restore(ctx, rows, view)
				}); err != nil {
					t.Fatal(err)
				}
				if err := c.CompleteStorageRecovery(ctx); err != nil {
					t.Fatal(err)
				}
				if err := errors.Join(c.CertifyStorageVertexTombstones(ctx), c.CertifyStorageEdgeTombstones(ctx)); err != nil {
					t.Fatal(err)
				}
				if projectedReceipt {
					if err := c.CertifyStorageContributionTombstones(ctx); err != nil {
						t.Fatal(err)
					}
				}
			}
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			if !projectedReceipt && !c.UsesSettledUnprojectedEdgeHeaders() {
				prepareTestUnprojectedEdges(t, c, old, EdgeKey[string](key))
			}
			priorBucket := c.edges.bucket(key.Tail, key.Head)
			if projectedReceipt != (priorBucket != nil) {
				t.Fatal("fixture does not have the expected Edge projection")
			}
			item := EdgeItem[string]{Tail: key.Tail, Head: key.Head, Weight: 7, NoEndpointCreation: true}
			outcome := PutOutcomeAppliedAndLive
			if projectedReceipt {
				item.Expiration = now
				outcome = PutOutcomeExpired
			}
			stamp := hlc.Timestamp{WallNs: 3}
			begin := func() *EdgeResetTransaction[string, string] {
				t.Helper()
				tx, err := c.BeginStoredLocalEdgePuts(ctx, []EdgeItem[string]{item}, stamp, &WriteAdmission{RequireLiveEndpoints: true})
				if err != nil || tx == nil || !slices.Equal(tx.Result(), []PutOutcome{outcome}) {
					t.Fatalf("begin existing Reset = %+v/%v", tx, err)
				}
				return tx
			}
			priorOccupancy := c.storage.unprojectedEdgeCount
			checkUnapplied := func() {
				t.Helper()
				if c.edges.bucket(key.Tail, key.Head) != priorBucket || c.storage.unprojectedEdgeCount != priorOccupancy ||
					priorBucket != nil && priorBucket.lastPutTimestamp() != oldStamp {
					t.Fatal("prepared Reset changed the Edge projection")
				}
			}
			write := func(tx *EdgeResetTransaction[string, string], refuse error) error {
				t.Helper()
				expected := c.AppliedTombstoneWitnesses()
				published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(g uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
					if err := tx.StoreRows(ctx, rows, snap, w, g, StorageKeys[string]{}); err != nil {
						return err
					}
					checkUnapplied()
					return refuse
				}, nil, expected)
				if err != nil {
					return err
				}
				checkUnapplied()
				return tx.StorageEdgeResetsPublished(expected.Edge, published.Edge)
			}
			func() {
				tx := begin()
				defer tx.Abort()
				before := db.CommittedRevision()
				refusal := errors.New("refuse prepared Reset")
				for range 2 {
					if err := write(tx, refusal); !errors.Is(err, refusal) || db.CommittedRevision() != before {
						t.Fatalf("refused Reset advanced its cut: %v", err)
					}
				}
				checkUnapplied()
			}()
			func() {
				tx := begin()
				defer tx.Abort()
				err := db.UpdateRows(ctx, func(g uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
					return tx.StoreRows(ctx, rows, snap, w, g+1, StorageKeys[string]{})
				})
				if !errors.Is(err, ErrStoredEdgeResetPreimage) {
					t.Fatalf("wrong writer cut was accepted: %v", err)
				}
				checkUnapplied()
			}()
			func() {
				tx := begin()
				defer tx.Abort()
				if err := write(tx, nil); err != nil {
					t.Fatal(err)
				}
				if c.edges.bucket(key.Tail, key.Head) != nil || c.storage.unprojectedEdgeCount != priorOccupancy ||
					c.storage.detachedReset(key) != nil {
					t.Fatal("publication retained the temporary Reset projection")
				}
				tx.Commit()
			}()
			if got, found := c.GetWeight(key.Tail, key.Head); found == projectedReceipt || found && got != item.Weight {
				t.Fatalf("selected Reset weight = %v/%t, terminal=%t", got, found, projectedReceipt)
			}
			if cut := c.storage.edgeFloors.Load(); cut.census.Tombstones != 1 || !cut.oldest.Equal(next) || c.StorageError() != nil {
				t.Fatalf("selected Reset did not acknowledge its new oldest deadline: %+v/%v", cut, c.StorageError())
			}
			if projectedReceipt {
				if err := db.WithReadView(func(view *graphstore.ReadView) error {
					floors, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), key)
					if err != nil || floors.Barrier != stamp {
						t.Fatalf("terminal Reset has no selected D3: %+v/%v", floors, err)
					}
					return rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, key)
				}); err != nil {
					t.Fatal(err)
				}
			}
			source, found, err := rows.GetSource(old.Snapshot, old.Generation, key, graphstore.SourceID{})
			if err != nil || !found || source.Weight != 3 {
				t.Fatalf("old pin observed a new Reset: %+v/%t/%v", source, found, err)
			}
		})
	}
}
