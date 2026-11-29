package graphcache

import (
	"errors"
	"math"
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
	now := time.Unix(100, 0)
	stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
	deadline := now.Add(time.Minute)
	err = db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		if err := putTestResetEdge(rows, w, gen, key, graphstore.Edge{HLC: stamp(1)}, graphstore.Source{Weight: 1 << 50, HLC: stamp(1)}); err != nil {
			return err
		}
		return errors.Join(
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
	prepare(earlier, stamp(3), true, 0, false).Abort()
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
	newItem := item
	newItem.ContribID = ContribID{101}
	prepare(newItem, stamp(5), true, 1<<50, false).Abort()
}
