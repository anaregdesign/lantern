package graphstore

import (
	"fmt"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestRetiredD4MonotoneAcrossExpirySelectionAndReopen(t *testing.T) {
	ctx, directory, node := t.Context(), t.TempDir(), hlc.NodeID{1}
	db, err := Open(ctx, directory, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	seen := make(map[string]FloorKey[string])
	var collision [2]FloorKey[string]
	for i := range (1 << 16) + 1 {
		key := FloorKey[string]{Kind: VertexTombstone, Key: fmt.Sprintf("vertex-%d", i)}
		cell, err := rows.retiredD4Cell(1, key)
		if err != nil {
			t.Fatal(err)
		}
		if earlier, ok := seen[cell]; ok {
			collision = [2]FloorKey[string]{earlier, key}
			break
		}
		seen[cell] = key
	}
	at := time.Unix(1000, 0)
	older, newer := hlc.Timestamp{WallNs: 1}, hlc.Timestamp{WallNs: 2}
	keys := []FloorKey[string]{
		collision[0],
		{Kind: EdgeTombstone, Tail: "tail", Head: "head"},
		{Kind: ContributionTombstone, Tail: "tail", Head: "head", ContribID: [24]byte{1}},
	}
	put := func(stamp hlc.Timestamp, identities ...FloorKey[string]) {
		t.Helper()
		if err := db.UpdateRows(ctx, func(generation uint64, _ *tarp.Snapshot, writer Writer) error {
			for _, key := range identities {
				if err := rows.PutFloor(writer, generation, key, Floor{HLC: stamp, Expiration: at}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	put(newer, keys...)
	original, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer original.Close()
	reclaim := func() {
		t.Helper()
		if err := rows.ReclaimExpired(ctx, db, at); err != nil {
			t.Fatal(err)
		}
	}
	reclaim()
	put(older, collision[1])
	reclaim()
	for _, key := range keys {
		_, found, err := rows.RetiredD4(ctx, original.Rows(), key)
		if err != nil || found {
			t.Fatalf("prior pinned cut contains retired evidence for %+v: %t/%v", key, found, err)
		}
	}
	keys = append(keys, collision[1])
	assert := func(db *DB) {
		t.Helper()
		if err := db.WithReadView(func(view *ReadView) error {
			for _, key := range keys {
				stamp, found, err := rows.RetiredD4(ctx, view.Rows(), key)
				if err != nil || !found || stamp != newer {
					t.Fatalf("retired %+v = %v/%t/%v, want %v", key, stamp, found, err, newer)
				}
				_, retained, err := rows.RetainedD4(ctx, view.Rows(), key)
				if err != nil || retained {
					t.Fatalf("timed primary still present for %+v: %t/%v", key, retained, err)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	assert(db)
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	if err := target.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	assert(db)
	if err := original.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenExisting(ctx, directory, node)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	assert(reopened)
}
