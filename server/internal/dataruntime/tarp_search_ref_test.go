package dataruntime

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestTarpSearchAdvanceRetryRequiresExactSelectorAndLineage(t *testing.T) {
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
	var pending tarpSearchAdvanceSelection
	pending.before.ID = 1
	pending.before.Source.Epoch = 1
	pending.before.Source.Watermark = time.Unix(1, 0)
	pending.before.Source.Digest = [32]byte{1}
	pending.after = pending.before
	pending.after.Source.Sequence++
	pending.after.Source.Digest = [32]byte{2}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		pending.lineage = view.Lineage()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	writeRef := func(ref tarpSearchBaseRef) []byte {
		t.Helper()
		value, err := json.Marshal(ref)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Update(func(gen uint64, _ *tarp.Snapshot, batch *tarp.WriteBatch) error {
			batch.Put(tarpServiceKey(gen, tarpSearchBase), value)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return value
	}
	check := func(wantSelected bool, wantErr error) {
		t.Helper()
		err := db.UpdateWithLineage(func(gen, lineage uint64, snap *tarp.Snapshot, _ *tarp.WriteBatch) error {
			selected, err := pending.checkGraph(ctx, gen, lineage, snap)
			if selected != wantSelected {
				t.Errorf("already selected = %v, want %v", selected, wantSelected)
			}
			return err
		})
		if !errors.Is(err, wantErr) {
			t.Fatalf("retry Graph proof error = %v, want %v", err, wantErr)
		}
	}
	exactBefore := writeRef(pending.before)
	check(false, nil)
	writeRef(pending.after)
	check(true, nil)
	newer := pending.after
	newer.Source.Sequence++
	newer.Source.Digest = [32]byte{3}
	writeRef(newer)
	check(false, errTarpSearchCut)

	// Publishing a replacement image invalidates the certificate even if
	// its current selector bytes are an exact copy of the former before cut.
	stage, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Abort()
	if err := stage.Apply(func(gen uint64, writer graphstore.Writer) error {
		writer.Put(tarpServiceKey(gen, tarpSearchBase), exactBefore)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := stage.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	check(false, errTarpSearchCut)
}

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
		next, removed, err := stageTarpSearchReclaim(ctx, before.Snapshot, &batch, before.Generation, 1, 4, tc.rows)
		if next != tc.next || batch.Len() != tc.count || removed.keys != uint64(tc.count/2) || (err != nil) != (tc.next == 0) {
			t.Fatalf("maxRows=%d: next=%d, rows=%d, err=%v", tc.rows, next, batch.Len(), err)
		}
	}
	reader := &tarpDiskSearchReader{}
	release, err := reader.holdAdmission(ctx)
	if err != nil {
		t.Fatal(err)
	}
	waitCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	observed := &searchAdmissionObservedContext{Context: waitCtx, waiting: make(chan struct{})}
	reclaimed := make(chan error, 1)
	go func() { reclaimed <- reader.reclaimChanges(observed, db, ref) }()
	select {
	case <-observed.waiting:
		cancel()
		if err := <-reclaimed; !errors.Is(err, context.Canceled) {
			t.Errorf("reclaim waiting behind a graph stage: %v", err)
		}
	case err := <-reclaimed:
		t.Errorf("reclaim wrote without Search admission: %v", err)
	case <-time.After(5 * time.Second):
		t.Error("reclaim did not reach the Search admission gate")
	}
	release()
	if got := db.CommittedRevision(); got != before.Revision {
		t.Fatalf("canceled reclamation advanced Graph revision: %d to %d", before.Revision, got)
	}
	if err := reader.reclaimChanges(ctx, db, ref); err != nil {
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
