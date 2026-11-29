package dataruntime

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestTarpSearchReclaimBatchesWholeCoveredSequences(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var ref tarpSearchBaseRef
	ref.ID, ref.Source.Epoch, ref.Source.Sequence = 1, 1, 4
	ref.Source.Watermark = time.Unix(1, 0).UTC()
	err = db.Update(func(gen uint64, _ *tarp.Snapshot, batch *tarp.WriteBatch) error {
		cut := tarpSearchCut{epoch: 1, first: 1}
		for range 5 {
			var err error
			cut, err = stageTarpSearchChanges(batch, gen, cut, [32]byte{}, []string{"key"})
			if err != nil {
				return err
			}
			if cut.last == ref.Source.Sequence {
				ref.Source.Digest = cut.digest
			}
		}
		selected, err := json.Marshal(ref)
		if err != nil {
			return err
		}
		batch.Put(tarpServiceKey(gen, tarpSearchBase), selected)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	before, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer before.Close()
	for _, tc := range []struct {
		rows  int
		next  uint64
		count int
	}{
		{1, 0, 0}, // one sequence has both a footer and a payload
		{2, 2, 2},
		{3, 2, 2}, // defer all of the partially fitting second sequence
		{8, 5, 8},
	} {
		var batch tarp.WriteBatch
		next, err := stageTarpSearchReclaim(ctx, before.Snapshot, &batch, before.Generation, 1, 4, tc.rows)
		if next != tc.next || batch.Len() != tc.count || (err != nil) != (tc.next == 0) {
			t.Fatalf("maxRows=%d: next=%d, rows=%d, err=%v", tc.rows, next, batch.Len(), err)
		}
	}
	if err := reclaimTarpSearchChanges(ctx, db, ref); err != nil {
		t.Fatal(err)
	}
	after, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer after.Close()
	cut, err := readTarpSearchCut(ctx, after.Snapshot, after.Generation)
	if err != nil || cut.first != 5 || cut.last != 5 || after.Revision != before.Revision+1 {
		t.Fatalf("frontier=%+v, revisions=%d→%d, err=%v", cut, before.Revision, after.Revision, err)
	}
	for seq := uint64(1); seq <= 5; seq++ {
		for chunk := range uint32(2) {
			key := tarpSearchChangeKey(before.Generation, seq, chunk)
			if _, err := before.Snapshot.Get(key); err != nil {
				t.Fatalf("pinned sequence %d chunk %d: %v", seq, chunk, err)
			}
			_, err := after.Snapshot.Get(key)
			if seq <= 4 && !errors.Is(err, tarp.ErrNotFound) || seq == 5 && err != nil {
				t.Fatalf("published sequence %d chunk %d: %v", seq, chunk, err)
			}
		}
	}
}
