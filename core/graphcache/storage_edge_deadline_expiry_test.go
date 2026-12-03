package graphcache

import (
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestUnprojectedEdgeDeadlineExpiryChecksWriterPreimageBeforeSelection(t *testing.T) {
	ctx := t.Context()
	due := time.Now().UTC().Add(time.Minute)
	key := graphstore.EdgeKey[string]{Tail: "a", Head: "b"}
	floor := graphstore.Floor{HLC: hlc.Timestamp{WallNs: 2}, Expiration: due}
	floorKey := graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: key.Tail, Head: key.Head}
	seed := func(rows *graphstore.Rows[string, string], gen uint64, w graphstore.Writer, _ graphstore.EdgeKey[string]) error {
		return rows.PutFloor(w, gen, floorKey, floor)
	}
	graph, db, rows := newStoredEdgeReadTestGraph(t, time.Time{}, seed)
	if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	before, found, err := rows.GetEdge(old.Snapshot, old.Generation, key)
	if err != nil || !found {
		t.Fatalf("original header = %+v/%t/%v", before, found, err)
	}
	revision := db.CommittedRevision()
	witnesses := graph.AppliedTombstoneWitnesses()
	func() {
		graph.mu.Lock()
		defer graph.mu.Unlock()
		graph.storage.settledEdgeHeaderLineage = old.Lineage()
		if graph.removeEdgeBucketLocked(key.Tail, key.Head) == nil {
			t.Fatal("fixture lost its settled header projection")
		}
		var cursor graphstore.ExpiryCursor
		for {
			plan, err := rows.DiscoverExpiryChunk(ctx, db, due, cursor)
			if err != nil {
				t.Fatal(err)
			}
			if plan.Pending() {
				_, effects, _, err := rows.ReclaimExpiredChunkChecked(ctx, db, due, plan, witnesses,
					func(gen uint64, snap *tarp.Snapshot, effects graphstore.ExpiryEffects[string]) error {
						if len(effects.Floors) != 1 || effects.Floors[0].Key != floorKey ||
							!effects.Floors[0].RetainedEdgePresent || effects.Floors[0].RetainedEdge != before {
							t.Fatalf("writer did not prove the original retained header: %+v", effects)
						}
						effects.Floors[0].RetainedEdge.LastOrdinal++
						_, err := graph.checkOnlineExpiryEffectsLocked(ctx, snap, gen, effects, true)
						return err
					})
				if !errors.Is(err, graphstore.ErrInvalidRow) || len(effects.Floors) != 0 || db.CommittedRevision() != revision ||
					graph.AppliedTombstoneWitnesses() != witnesses {
					t.Fatalf("invalid D4 preimage advanced its selected cut: %+v/%v", effects, err)
				}
				break
			}
			cursor = plan.Next()
			if cursor.Done() {
				t.Fatal("fixture found no expired D4")
			}
		}
	}()
	gate := storageMaintenance{run: func(commit func() error) error { return commit() }, ownsSettledGraph: true}
	if _, removed, _, err := graph.reclaimOnlineStorageWithOwner(ctx, gate, due); err != nil || removed != 0 ||
		graph.edges.bucket(key.Tail, key.Head) != nil || graph.CausalMetadataStats().EdgeEntries != 1 {
		t.Fatalf("retry of D4 alone changed its retained unprojected Edge: %d/%v", removed, err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		if got, found, err := rows.GetEdge(view.Snapshot, view.Generation, key); err != nil || !found || got != before {
			t.Fatalf("D4 expiry changed its retained header: %+v/%t/%v", got, found, err)
		}
		if got, found, err := rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{}); err != nil || !found || got.Weight != 1<<24 {
			t.Fatalf("D4 expiry changed its live Source: %+v/%t/%v", got, found, err)
		}
		if got, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), key); err != nil || got.Tombstone != (graphstore.Floor{}) {
			t.Fatalf("retry did not expire D4: %+v/%v", got, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := rows.ReadEdgeCausalFloors(ctx, old.Rows(), key); err != nil || !got.Tombstone.Expiration.Equal(due) || got.Tombstone.HLC != floor.HLC {
		t.Fatalf("old pin lost the original D4: %+v/%v", got, err)
	}
}
