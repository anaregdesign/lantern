package graphcache

import (
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestStoredEdgeHeadSetAcrossWAL(t *testing.T) {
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
	now := time.Unix(100, 0)
	populated := EdgeKey[string]{Tail: "tail", Head: "head"}
	self := EdgeKey[string]{Tail: "tail", Head: "tail"}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, populated.Tail, graphstore.Vertex[string]{Value: "tail"}),
			rows.PutVertex(w, gen, populated.Head, graphstore.Vertex[string]{Value: "head"}),
			putTestResetEdge(rows, w, gen, populated, graphstore.Edge{}, graphstore.Source{Weight: 2}),
			rows.MarkSourceOrder(w, gen),
		)
	}); err != nil {
		t.Fatal(err)
	}
	restore := func() *GraphCache[string, string] {
		t.Helper()
		c := NewGraphCacheWithStaging[string, string](0)
		c.applicationClock = func() time.Time { return now }
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			return c.RestoreStorageForServing(ctx, rows, view)
		}); err != nil {
			t.Fatal(err)
		}
		if err := c.CompleteStorageRecovery(ctx); err != nil {
			t.Fatal(err)
		}
		return c
	}
	c := restore()
	original := c.edges.bucket(populated.Tail, populated.Head)
	if heads, found := c.edges.headsOf(populated.Tail); !found || heads.single != original || original == nil {
		t.Fatal("reopen did not inline the original Edge")
	}

	rejected := errors.New("definite WAL refusal")
	selectRows := func(writer StorageRowWriter[string, string], keys []EdgeKey[string], selectedErr error) error {
		return db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := writer.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{Edges: keys, SkipImplicitVertices: true}); err != nil {
				return err
			}
			return selectedErr
		})
	}
	add, err := c.TryStoredEdgeAppend(ctx, []EdgeItem[string]{
		{Tail: self.Tail, Head: self.Head, Weight: 3, NoEndpointCreation: true, ContribID: ContribID{1}},
	}, hlc.Timestamp{WallNs: 2}, nil)
	if err != nil || add == nil {
		t.Fatalf("prepare retained self-loop = %v/%v", add, err)
	}
	t.Cleanup(add.Abort)
	if err := selectRows(add, []EdgeKey[string]{self}, rejected); !errors.Is(err, rejected) {
		t.Fatalf("reject promoted tail = %v", err)
	}
	if err := add.RetainStoredEdgeAppend(true); err != nil {
		t.Fatal(err)
	}
	owner := add.StoredEdgeAddOwner()
	add.Commit()
	heads, _ := c.edges.headsOf(self.Tail)
	pending := c.edges.bucket(self.Tail, self.Head)
	if heads.many == nil || heads.count() != 2 || pending == nil ||
		c.edges.bucket(populated.Tail, populated.Head) != original {
		t.Fatal("promotion replaced an existing bucket or lost its pending peer")
	}
	if err := selectRows(owner, []EdgeKey[string]{self}, nil); err != nil {
		t.Fatal(err)
	}
	owner.StoragePublished()
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })

	beginDelete := func(keys []EdgeKey[string]) *EdgeDeleteTransaction[string, string] {
		t.Helper()
		tx, err := c.PrepareStoredEdgeDelete(ctx, keys, hlc.Timestamp{WallNs: 3}, now.Add(time.Hour), true)
		if err != nil || tx == nil {
			t.Fatalf("prepare terminal Delete = %v/%v", tx, err)
		}
		t.Cleanup(tx.Abort)
		if len(tx.stage.stored.endpoints) == 0 || tx.stage.undo.tailsBefore != nil {
			t.Fatal("stored Delete did not use touched topology ownership")
		}
		tx.Apply()
		return tx
	}
	both := []EdgeKey[string]{populated, self}
	deletion := beginDelete(both)
	if _, found := c.edges.headsOf(self.Tail); found {
		t.Fatal("a tail with no heads remained present")
	}
	if err := selectRows(deletion, both, rejected); !errors.Is(err, rejected) {
		t.Fatalf("reject terminal tail Delete = %v", err)
	}
	deletion.Abort()
	if c.EdgeCount() != 2 || c.edges.bucket(populated.Tail, populated.Head) != original ||
		c.edges.bucket(self.Tail, self.Head) != pending {
		t.Fatal("rollback did not restore both original bucket pointers")
	}

	one := []EdgeKey[string]{populated}
	deletion = beginDelete(one)
	if err := selectRows(deletion, one, nil); err != nil {
		t.Fatal(err)
	}
	deletion.StorageEdgesPublished()
	deletion.Commit()
	heads, _ = c.edges.headsOf(self.Tail)
	if heads.many != nil || heads.single != pending || c.EdgeCount() != 1 {
		t.Fatal("successful Delete did not release its map and retain the exact survivor")
	}
	for _, key := range both {
		if _, present, err := rows.GetEdge(old.Snapshot, old.Generation, key); err != nil || !present {
			t.Fatalf("old pinned header %v = %t/%v", key, present, err)
		}
	}
	reopened := restore()
	heads, _ = reopened.edges.headsOf(self.Tail)
	if reopened.EdgeCount() != 1 || heads.many != nil || heads.single == nil {
		t.Fatal("reopen lost the singleton projection")
	}
	if weight, ok := reopened.GetWeight(self.Tail, self.Head); !ok || weight != 3 {
		t.Fatalf("reopened self-loop = %v/%t", weight, ok)
	}
}
