package graphcache

import (
	"encoding/binary"
	"errors"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestStoredEdgeDeleteStreamsSurvivorsAndReleasesRejectedEdit(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
	now := time.Unix(100, 0)
	pair := graphstore.EdgeKey[string]{Tail: "a", Head: "b"}
	const sources = 1024
	deadline := now.Add(time.Second)
	err = db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		if err := putTestResetEdge(rows, w, g, pair, graphstore.Edge{HLC: stamp(1), LastOrdinal: 1}, graphstore.Source{Weight: 12, HLC: stamp(1)}); err != nil {
			return err
		}
		if err := rows.ReplaceSource(w, g, pair, graphstore.SourceID{Ordinal: 1}, nil, &graphstore.Source{Weight: 10}); err != nil {
			return err
		}
		for i := range sources {
			var id graphstore.SourceID
			binary.BigEndian.PutUint32(id.ContribID[20:], uint32(i+1))
			source := graphstore.Source{Weight: 1, HLC: stamp(2)} // old or equal
			switch i {
			case 0:
				source.HLC = stamp(3)
				source.Weight = 1 << 50
			case 1:
				source.HLC = stamp(4)
				source.Weight = -(1 << 50)
			case 2:
				source.HLC = stamp(4)
				source.Weight = 7
			case 3:
				source.HLC = stamp(6)
				source.Expiration = deadline
			}
			if err := rows.ReplaceSource(w, g, pair, id, nil, &source); err != nil {
				return err
			}
		}
		return rows.MarkSourceOrder(w, g)
	})
	if err != nil {
		t.Fatal(err)
	}
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = view.Close() }()
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	c.applicationClock = func() time.Time { return now }
	if err := c.RestoreStorage(ctx, rows, view); err != nil {
		t.Fatal(err)
	}
	key := EdgeKey[string](pair)
	absent := EdgeKey[string]{Tail: "a", Head: "missing"}
	keys := []EdgeKey[string]{key, absent, key, absent}
	now = deadline
	ram, err := c.PrepareEdgeDelete(keys, stamp(2), now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	want := ram.Result()
	wantBits := math.Float32bits(ram.stage.plans[0].after.fold.Weight)
	ram.Abort()
	before := c.edges.bucket(key.Tail, key.Head)
	before.reader = summaryOnlyReader{c.edges.edgeReader(key.Tail, key.Head).load(), t}
	prepare := func() *EdgeDeleteTransaction[string, string] {
		t.Helper()
		tx, err := c.PrepareStoredEdgeDelete(ctx, keys, stamp(2), now.Add(time.Hour), true)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tx.Abort)
		if !reflect.DeepEqual(tx.Result(), want) || len(tx.stage.stored.edits) != 1 || math.Float32bits(tx.stage.stored.edits[key].Remaining().Weight) != wantBits {
			t.Fatalf("stored result %+v, want %+v; edits %+v", tx.Result(), want, tx.stage.stored)
		}
		tx.Apply()
		return tx
	}
	write := func(tx *EdgeDeleteTransaction[string, string], rejection error) error {
		return db.UpdateRows(ctx, func(g uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := tx.StoreRows(ctx, rows, snap, w, g, StorageKeys[string]{Edges: keys}); err != nil {
				return err
			}
			return rejection
		})
	}
	failed := prepare()
	rejected := errors.New("definite rejection")
	if err := write(failed, rejected); !errors.Is(err, rejected) {
		t.Fatal(err)
	}
	failed.Abort()
	if failed.stage.stored != nil || c.edges.bucket(key.Tail, key.Head) != before {
		t.Fatal("aborted source edit remained installed")
	}
	committed := prepare()
	if err := write(committed, nil); err != nil {
		t.Fatal(err)
	}
	c.StoragePublished(StorageKeys[string]{Edges: keys})
	committed.Commit()
	if committed.stage.stored != nil {
		t.Fatal("published edit retained operation workspace")
	}
	if _, found, err := rows.GetSource(view.Snapshot, view.Generation, pair, graphstore.SourceID{}); err != nil || !found {
		t.Fatalf("pinned reset source found=%v, err=%v", found, err)
	}
	if err := db.WithCommittedSnapshot(func(g uint64, snap *tarp.Snapshot) error {
		header, present, err := rows.GetEdge(snap, g, pair)
		if err != nil {
			return err
		}
		if !present || header != (graphstore.Edge{LastOrdinal: 1}) {
			t.Fatalf("retained header %+v, present=%v", header, present)
		}
		summary, err := rows.SummarizeEdgeSources(ctx, snap, g, pair, header, now, nil)
		if err == nil && (summary.Count != 3 || summary.Retained.Count != 3 || summary.Weight != 7 || math.Float32bits(summary.Weight) != wantBits) {
			t.Fatalf("retained source fold %+v", summary)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
