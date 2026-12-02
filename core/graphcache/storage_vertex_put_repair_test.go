package graphcache

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestStoredVertexLiveFloorClearRequiresExactPredecessor(t *testing.T) {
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
	now := time.Unix(4121, 0).UTC()
	const key = "live"
	floorKey := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: key}
	prior := graphstore.Floor{HLC: hlc.Timestamp{WallNs: 10}, Expiration: now.Add(time.Hour)}
	putFloor := func(floor graphstore.Floor) {
		t.Helper()
		if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, batch graphstore.Writer) error {
			return rows.PutFloor(batch, gen, floorKey, floor)
		}); err != nil {
			t.Fatal(err)
		}
	}
	putFloor(prior)
	graph := NewGraphCacheWithStaging[string, string](0)
	graph.applicationClock = func() time.Time { return now }
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return graph.RestoreStorageForServing(ctx, rows, view)
	}); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	live := VertexItem[string, string]{Key: key, Value: "exact WAL value"}
	stamp := hlc.Timestamp{WallNs: 20}
	tx, err := graph.BeginVertexPutContext(ctx, []VertexItem[string, string]{{Key: key, Expiration: now.Add(-time.Second)}, live}, stamp, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()
	repair, err := tx.OwnRejectedPutEffects(ctx, []VertexItem[string, string]{live}, stamp, func(a, b string) bool { return a == b })
	if err != nil || repair == nil || repair.Absence() != nil {
		t.Fatalf("live-only final ownership = %v, %v", repair, err)
	}
	tx.Commit()
	publish := func(writeCtx context.Context) error {
		return db.WithReadView(func(view *graphstore.ReadView) error {
			return db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, batch graphstore.Writer) error {
				if gen != view.Generation || snap.Sequence() != view.Snapshot.Sequence() {
					return graphstore.ErrGenerationChanged
				}
				handled, err := repair.StoreLiveReplacement(writeCtx, view, rows, batch, key)
				if !handled {
					t.Fatal("original WAL did not own the live floor clear")
				}
				return err
			})
		})
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := publish(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled repair = %v", err)
	}
	changed := prior
	changed.HLC.Logical++
	putFloor(changed)
	if err := publish(ctx); !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("different same-lineage predecessor accepted: %v", err)
	}
	if edit, found := graph.vertexTombstoneEdits[key]; !found || edit != (tombstoneEntry{}) {
		t.Fatal("rejection lost the applied prior-floor clear")
	}
	putFloor(prior)
	if err := publish(ctx); err != nil {
		t.Fatal(err)
	}
	if !repair.StorageLiveReplacementPublished(key) || graph.StorageError() != nil ||
		len(graph.vertexTombstoneEdits) != 0 || graph.VertexHLCCount() != 0 {
		t.Fatalf("validated selected postimage did not release applied state: %v", graph.StorageError())
	}
	if value, found := graph.GetVertex(key); !found || value != live.Value {
		t.Fatalf("selected live payload = %q, %t", value, found)
	}
}
