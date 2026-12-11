package graphstore

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"slices"
	"testing"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/graphstore/internal/rowrun"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestCheckedRowsCertifyAndFenceExactCommittedTarget(t *testing.T) {
	ctx := t.Context()
	dir, node := t.TempDir(), hlc.NodeID{1}
	db, err := Open(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	key := append(ServicePrefix(1), 1)
	want := []byte("selected in Tarp")
	custodyFailure := errors.New("custody settlement interrupted")
	before, target := RowWriteCut{Generation: 1}, RowWriteCut{Generation: 1, Revision: 1}
	checked, acknowledged := false, false
	hooks := RowWriteHooks{
		Check: func(old, next RowWriteCut, snap *tarp.Snapshot) error {
			_, err := snap.Get(key)
			if old != before || next != target || !errors.Is(err, tarp.ErrNotFound) {
				t.Fatalf("preselection = %v to %v, row lookup %v", old, next, err)
			}
			checked = true
			return nil
		},
		Acknowledge: func(selected RowWriteCut, snap *tarp.Snapshot) error {
			if db.mu.TryLock() {
				db.mu.Unlock()
				t.Fatal("custody acknowledgment ran outside the GraphStore gate")
			}
			value, err := snap.Get(key)
			if !checked || selected != target || !bytes.Equal(value, want) || err != nil {
				t.Fatalf("acknowledgment saw %v and %q: %v", selected, value, err)
			}
			acknowledged = true
			return custodyFailure
		},
	}
	_, err = db.UpdateRowsChecked(ctx, func(_ uint64, _ *tarp.Snapshot, rows Writer) error {
		rows.Put(key, want)
		return nil
	}, nil, TombstoneWitnesses{}, 0, hooks)
	var outcome *tarp.OpError
	if !acknowledged || !errors.As(err, &outcome) || outcome.Outcome != tarp.Committed || !errors.Is(err, custodyFailure) {
		t.Fatalf("selected write was allowed to look unapplied: %v", err)
	}
	if view, err := db.Read(); !errors.Is(err, tarp.ErrUnhealthy) {
		if view != nil {
			_ = view.Close()
		}
		t.Fatalf("unsettled commit opened a new GraphStore cut: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenExisting(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	pin, err := reopened.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()
	if got, err := pin.Snapshot.Get(key); pin.Generation != target.Generation || pin.Revision != target.Revision ||
		err != nil || !bytes.Equal(got, want) {
		t.Fatalf("cold GraphStore lost exact committed target: %v, %q, %v", pin.Revision, got, err)
	}
}

func TestStagedCapacityRequiresDefiniteNativeLimit(t *testing.T) {
	limit := &tarp.BatchLimitError{Kind: tarp.BatchInputCountLimit, Actual: 2, Limit: 1}
	rejected := &tarp.OpError{Phase: "input", Outcome: tarp.NotApplied, Err: limit}
	segmentLimit := &tarp.OpError{Phase: "prepare", Outcome: tarp.NotApplied, Err: tarp.ErrTooLarge}
	if !definiteStagedRowCapacity(rejected) || !definiteStagedRowCapacity(segmentLimit) {
		t.Fatal("definite staged limits did not classify as capacity refusal")
	}
	for _, err := range []error{
		&tarp.OpError{Phase: "input", Outcome: tarp.Unknown, Err: limit},
		&tarp.OpError{Phase: "prepare", Outcome: tarp.Committed, Err: tarp.ErrTooLarge},
		&tarp.OpError{Phase: "prepare", Outcome: tarp.NotApplied, Err: tarp.ErrBusy},
		&tarp.OpError{Phase: "prepare", Outcome: tarp.NotApplied, Err: tarp.ErrNoSpace},
		&tarp.OpError{Phase: "prepare", Outcome: tarp.NotApplied, Err: context.Canceled},
		&tarp.OpError{Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.Join(tarp.ErrTooLarge, tarp.ErrCommitUncertain)},
		errors.Join(rejected, errors.New("cleanup failed")),
	} {
		if definiteStagedRowCapacity(err) {
			t.Fatalf("inexact result classified as capacity refusal: %v", err)
		}
	}
}

func TestOversizedActiveWriteRefusesWithoutReplacingGeneration(t *testing.T) {
	ctx, dir, node := t.Context(), t.TempDir(), hlc.NodeID{1}
	options := tarp.Options{MaxRecordBytes: 256, TargetSegmentBytes: 512}
	raw, err := tarp.Open(dir, options)
	if err != nil {
		t.Fatal(err)
	}
	db, err := openDB(ctx, raw, dir, node, options, true)
	if err != nil {
		t.Fatal(errors.Join(err, raw.Close()))
	}
	defer db.Close()
	key := func(gen uint64, index uint32) []byte {
		return binary.BigEndian.AppendUint32(append(ServicePrefix(gen), 1), index)
	}
	put := func(value string) error {
		return db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, rows Writer) error {
			rows.Put(key(gen, 0), []byte(value))
			return nil
		})
	}
	if err := put("predecessor"); err != nil {
		t.Fatal(err)
	}
	pin, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()
	value := bytes.Repeat([]byte{0x5a}, 180)
	err = db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, rows Writer) error {
		rows.Put(key(gen, 0), []byte("unselected candidate"))
		// Each of these valid rows fits an empty segment, but two cannot
		// share one. Cross the native staged segment limit on a small disk.
		for i := uint32(1); i <= uint32(tarp.MaxStagedApplySegments)+16; i++ {
			rows.Put(key(gen, i), value)
		}
		return nil
	})
	var outcome *tarp.OpError
	if !errors.Is(err, ErrRowUpdateCapacity) || !errors.As(err, &outcome) ||
		outcome.Phase != "prepare" || outcome.Outcome != tarp.NotApplied {
		t.Fatalf("oversized active write did not return a distinct native capacity refusal: %v", err)
	}
	if err := db.WithReadView(func(view *ReadView) error {
		if view.Generation != pin.Generation || view.Revision != pin.Revision ||
			db.StorageObservation().GraphSnapshotGenerationReservations != 0 {
			t.Fatalf("refused write moved or allocated a generation: %d/%d", view.Generation, view.Revision)
		}
		if got, err := view.Snapshot.Get(key(view.Generation, 0)); err != nil || string(got) != "predecessor" {
			t.Fatalf("refused write changed the preimage: %q %v", got, err)
		}
		if _, err := view.Snapshot.Get(key(view.Generation, 1)); !errors.Is(err, tarp.ErrNotFound) {
			t.Fatalf("refused write exposed a staged row: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := put("smaller retry"); err != nil {
		t.Fatalf("usable predecessor refused a smaller write: %v", err)
	}
	if got, err := pin.Snapshot.Get(key(pin.Generation, 0)); err != nil || string(got) != "predecessor" {
		t.Fatalf("old pin did not retain its predecessor: %q %v", got, err)
	}
}

func TestStagedInputMeasuresEncodedBytesAndFiles(t *testing.T) {
	mutations := func(yield func(tarp.StagedMutation, error) bool) {
		if !yield(tarp.StagedMutation{Key: []byte("write"), Value: []byte("value")}, nil) {
			return
		}
		yield(tarp.StagedMutation{Key: []byte("delete"), Value: []byte("ignored"), Delete: true}, nil)
	}
	const want = 2*48 + len("write") + len("value") + len("delete")
	for _, tc := range []struct {
		target, segments uint64
	}{
		{stagedSegmentHeaderBytes + uint64(want), 1},
		{stagedSegmentHeaderBytes + uint64(want) - 1, 2},
	} {
		if got, err := measureStagedInput(mutations, tc.target); err != nil || got.bytes != uint64(want) || got.segments != tc.segments {
			t.Fatalf("encoded staged shape = %+v, %v; want %d bytes in %d segments", got, err, want, tc.segments)
		}
	}
	sourceFailure := errors.New("staged row plan failed on rewind")
	if got, err := measureStagedInput(func(yield func(tarp.StagedMutation, error) bool) {
		yield(tarp.StagedMutation{}, sourceFailure)
	}, 1024); got != (stagedShape{}) || err != sourceFailure {
		t.Fatalf("sizing a broken plan = %+v, %v", got, err)
	}
}

func TestStagedRowsReplayDeleteDecisionsWithoutThePreimage(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const groups = stagedDeleteBlockSize + 512
	key := func(gen uint64, i uint32) []byte {
		return binary.BigEndian.AppendUint32(append(ServicePrefix(gen), 1), i)
	}
	stored := []byte("stored")
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		for i := range uint32(groups) {
			w.Put(key(gen, 3*i), stored)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer view.Close()
	plan := newRowUpdate(ctx, view.Generation, db.planDir, &db.rowRunFiles)
	defer func() {
		if err := plan.sorter.Close(); err != nil {
			t.Error(err)
		}
	}()
	for i := range uint32(groups) {
		plan.Delete(key(view.Generation, 3*i))
		absent := key(view.Generation, 3*i+1)
		plan.Put(absent, stored)
		plan.Delete(absent)
		plan.Put(key(view.Generation, 3*i+2), stored)
	}
	if err := errors.Join(plan.err, plan.sorter.Seal()); err != nil {
		t.Fatal(err)
	}
	if !plan.sorter.Spilled() {
		t.Fatal("fixture did not spill the sorted run")
	}
	manifestEdit := tarp.StagedMutation{Key: []byte(manifestKey), Value: db.head.encode()}
	source := plan.sorter.Rows()
	prepared := prepareStagedRows(ctx, view.Snapshot, source, manifestEdit, db.segmentTarget)
	if prepared.terminal != nil || prepared.rows != 3*groups || prepared.deleteCount != groups || len(prepared.deletes) != 2 {
		t.Fatalf("unexpected bounded Delete plan: %d rows, %d retained Deletes, %d blocks, %v",
			prepared.rows, prepared.deleteCount, len(prepared.deletes), prepared.terminal)
	}
	if err := view.Close(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		count := 0
		for got, err := range prepared.mutations(source, manifestEdit) {
			if err != nil {
				t.Fatal(err)
			}
			want := manifestEdit
			if count > 0 {
				group := uint32((count - 1) / 2)
				if count%2 == 1 {
					want = tarp.StagedMutation{Key: key(view.Generation, 3*group), Delete: true}
				} else {
					want = tarp.StagedMutation{Key: key(view.Generation, 3*group+2), Value: stored}
				}
			}
			if !bytes.Equal(got.Key, want.Key) || !bytes.Equal(got.Value, want.Value) || got.Delete != want.Delete {
				t.Fatalf("staged record %d = %+v, want %+v", count, got, want)
			}
			count++
		}
		if count != 1+2*groups {
			t.Fatalf("staged stream had %d records", count)
		}
	}
}

func TestStagedRowsReplaysTheExactPrefixBeforeRefusal(t *testing.T) {
	ctx := t.Context()
	manifestEdit := tarp.StagedMutation{Key: []byte(manifestKey), Value: []byte("manifest")}
	key := "S-row"
	failure := errors.New("staged sorter read failed")
	source := func(yield func(rowrun.Edit, error) bool) {
		if yield(rowrun.Edit{Key: key}, nil) {
			yield(rowrun.Edit{}, failure)
		}
	}
	prepared := prepareStagedRows(ctx, nil, source, manifestEdit, 1024)
	var got []string
	for row, err := range prepared.mutations(source, manifestEdit) {
		if err != nil {
			if err != failure {
				t.Fatal(err)
			}
			got = append(got, "failure")
			continue
		}
		got = append(got, string(row.Key))
	}
	if !slices.Equal(got, []string{manifestKey, key, "failure"}) {
		t.Fatalf("staged error replayed with another prefix: %v", got)
	}
}

func TestStagedInputRefusesOversizedPlan(t *testing.T) {
	for _, test := range []struct {
		name string
		row  tarp.StagedMutation
		n    int
		kind tarp.BatchLimitKind
	}{
		{name: "record count", row: tarp.StagedMutation{Key: []byte("key")}, n: tarp.MaxStagedApplyEntries + 1, kind: tarp.BatchInputCountLimit},
		{name: "encoded bytes", row: tarp.StagedMutation{Key: []byte("key"), Value: make([]byte, 1<<20)}, n: tarp.MaxStagedApplyBytes/(1<<20) + 1, kind: tarp.BatchRecordBytesLimit},
	} {
		t.Run(test.name, func(t *testing.T) {
			stream := func(yield func(tarp.StagedMutation, error) bool) {
				for range test.n {
					if !yield(test.row, nil) {
						return
					}
				}
			}
			got, err := measureStagedInput(stream, 2<<20)
			var op *tarp.OpError
			var limit *tarp.BatchLimitError
			if got != (stagedShape{}) || !errors.As(err, &op) || op.Outcome != tarp.NotApplied || op.Phase != "input" ||
				!errors.As(err, &limit) || limit.Kind != test.kind {
				t.Fatalf("oversized input returned %+v, %v", got, err)
			}
			tagged := classifyStagedSourceCopyLimit(err, true)
			if !errors.Is(tagged, ErrSourceRetirementStagedLimit) || !errors.Is(tagged, err) {
				t.Fatalf("exact staged envelope lost its copied Source or Tarp cause: %v", tagged)
			}
			if classifyStagedSourceCopyLimit(err, false) != err {
				t.Fatal("a selector with no copied survivors was allowed to promote")
			}

			// Staged preparation must stop at the first refused input even
			// if the sealed run continues, then replay that same limit.
			source := func(yield func(rowrun.Edit, error) bool) {
				for i := range test.n + 1 {
					key := binary.BigEndian.AppendUint32([]byte{'S'}, uint32(i))
					if !yield(rowrun.Edit{Key: string(key), Value: test.row.Value}, nil) {
						return
					}
				}
			}
			manifestEdit := tarp.StagedMutation{Key: []byte(manifestKey), Value: []byte("manifest")}
			prepared := prepareStagedRows(t.Context(), nil, source, manifestEdit, 2<<20)
			if !errors.As(prepared.terminal, &limit) || limit.Kind != test.kind || prepared.rows >= uint64(test.n+1) {
				t.Fatalf("preparation did not bound the replay prefix: %d rows, %v", prepared.rows, prepared.terminal)
			}
			_, err = measureStagedInput(prepared.mutations(source, manifestEdit), 2<<20)
			if !errors.As(err, &op) || op.Phase != "input" || op.Outcome != tarp.NotApplied ||
				!errors.As(err, &limit) || limit.Kind != test.kind || !definiteStagedRowCapacity(err) {
				t.Fatalf("prepared prefix changed the staged limit outcome: %v", err)
			}
		})
	}
}

func TestStagedSourceCopyLimitRejectsInexactOrLateFailures(t *testing.T) {
	count := &tarp.BatchLimitError{Kind: tarp.BatchInputCountLimit, Limit: tarp.MaxStagedApplyEntries, Actual: tarp.MaxStagedApplyEntries + 1}
	limit := &tarp.OpError{Phase: "input", Outcome: tarp.NotApplied, Err: count}
	for _, err := range []error{
		&tarp.OpError{Phase: "input", Outcome: tarp.NotApplied, Err: &tarp.BatchLimitError{Kind: tarp.BatchRecordBytesLimit, Limit: 1024, Actual: 1025}},
		&tarp.OpError{Phase: "input", Outcome: tarp.NotApplied, Err: &tarp.BatchLimitError{Kind: tarp.BatchEntrySizeLimit}},
		&tarp.OpError{Phase: "prepare", Outcome: tarp.NotApplied, Err: tarp.ErrTooLarge},
		&tarp.OpError{Phase: "workspace", Outcome: tarp.NotApplied, Err: ErrRowRunScratchBudget},
		&tarp.OpError{Phase: "input", Outcome: tarp.NotApplied, Err: errors.Join(count, tarp.ErrUnhealthy)},
		&tarp.OpError{Phase: "input", Outcome: tarp.Unknown, Err: count},
		&tarp.OpError{Phase: "input", Outcome: tarp.Committed, Err: count},
		errors.Join(limit, errors.New("sorter close failed")),
	} {
		if classifyStagedSourceCopyLimit(err, true) != err {
			t.Errorf("unsafe Source candidate promotion for %v", err)
		}
	}
}

func TestOversizedUpdateSurvivesReopenAsOneRevision(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db, err := Open(ctx, dir, hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	// The staged input crosses this reduced binary stack many times.
	// A small test budget proves that exhausting the stack still makes
	// progress through the actual ordinary-to-staged publication.
	const runLevels, openFiles = 2, 6
	db.rowRunFiles = rowrun.NewWorkspace(runLevels, openFiles)
	key := func(gen uint64, family byte, index uint32) []byte {
		return binary.BigEndian.AppendUint32(append(ServicePrefix(gen), family), index)
	}
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	kept := EdgeKey[string]{Tail: "kept", Head: "東"}
	removed := EdgeKey[string]{Tail: "removed", Head: "東"}
	added := EdgeKey[string]{Tail: "added\x00", Head: "東"}
	err = db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		w.Put(key(gen, 1, 0), []byte("kept"))
		w.Put(key(gen, 1, 1), []byte("deleted"))
		return errors.Join(rows.PutEdge(w, gen, kept, Edge{}), rows.PutEdge(w, gen, removed, Edge{}), rows.MarkIncomingEdgeIndex(w, gen))
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	allocated := db.head.allocated
	graphInput := db.graphInput
	err = db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		w.Delete(key(gen, 1, 1))
		for i := range uint32(tarp.MaxWriteBatchEntries) {
			w.Put(key(gen, 2, i), binary.BigEndian.AppendUint32(nil, i))
		}
		return errors.Join(rows.DeleteEdge(w, gen, removed), rows.PutEdge(w, gen, added, Edge{}))
	})
	if err != nil {
		t.Fatal(err)
	}
	if db.head.allocated != allocated || db.graphInput <= graphInput {
		t.Fatalf("staged update allocation = %d and graph input = %d", db.head.allocated, db.graphInput)
	}
	if got := db.StorageObservation(); got.GraphReadViews != 1 || got.GraphRetiredReadViews != 0 || got.GraphRetiredPinnedGenerations != 0 {
		t.Fatalf("same-generation staged Apply retired the pinned revision: %+v", got)
	}
	if got := db.StorageObservation(); got.GraphRowRunOpenFiles != 0 || got.GraphRowRunEncodedBytes != 0 ||
		got.GraphRowRunPeakOpenFiles < runLevels || got.GraphRowRunPeakOpenFiles > openFiles {
		t.Fatalf("staged publication exceeded or leaked the capped row-run workspace: %+v", got)
	}
	if v, err := old.Snapshot.Get(key(old.Generation, 1, 1)); err != nil || string(v) != "deleted" {
		t.Fatal("original cut changed", err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = OpenExisting(ctx, dir, hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer view.Close()
	if view.Revision != old.Revision+1 || view.Generation != old.Generation {
		t.Fatal("invalid published revision or generation", view.Revision, view.Generation)
	}
	if v, err := view.Snapshot.Get(key(view.Generation, 1, 0)); err != nil || string(v) != "kept" {
		t.Fatal("lost unchanged row", err)
	}
	if _, err := view.Snapshot.Get(key(view.Generation, 1, 1)); !errors.Is(err, tarp.ErrNotFound) {
		t.Fatal("deleted row survived", err)
	}
	n := 0
	lo, hi := tarp.PrefixRange(append(ServicePrefix(view.Generation), 2))
	for v, err := range view.Snapshot.ScanRange(ctx, lo, hi) {
		if err != nil || len(v.Value) != 4 || binary.BigEndian.Uint32(v.Value) != uint32(n) {
			t.Fatal("invalid row", n, err)
		}
		n++
	}
	if n != tarp.MaxWriteBatchEntries {
		t.Fatal("incomplete update", n)
	}
	if ready, err := rows.HasIncomingEdgeIndex(view.Snapshot, view.Generation); !ready || err != nil {
		t.Fatalf("incoming readiness = %v, %v", ready, err)
	}
	var incoming []EdgeKey[string]
	for pair, err := range rows.IncomingEdges(ctx, view.Snapshot, view.Generation, "東") {
		if err != nil {
			t.Fatal(err)
		}
		incoming = append(incoming, pair)
	}
	if !slices.Equal(incoming, []EdgeKey[string]{added, kept}) {
		t.Fatalf("incoming edges = %v", incoming)
	}
	if stats, ready, err := rows.GetTopologyStats(view.Snapshot, view.Generation); err != nil || !ready || stats != (TopologyStats{NonemptyTails: 2, Edges: 2}) {
		t.Fatalf("topology totals = %+v, ready=%t, err=%v", stats, ready, err)
	}
	for key, want := range map[string]TopologyDegree{"東": {In: 2}, "kept": {Out: 1}, "added\x00": {Out: 1}, "removed": {}} {
		if got, err := rows.GetTopologyDegree(view.Snapshot, view.Generation, key); err != nil || got != want {
			t.Fatalf("degree %q = %+v, err=%v; want %+v", key, got, err, want)
		}
	}
}

func TestUpdateRowsSegmentBoundary(t *testing.T) {
	for _, tc := range []struct {
		name       string
		coalesce   bool
		secondSize int
	}{
		{"ExactFit", false, 64},
		{"OneByteOver", false, 65},
		{"CoalescedExactFit", true, 64},
		{"CoalescedOneByteOver", true, 65},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			node := hlc.NodeID{1}
			// Two 10-byte keys with 63/64-byte values and the application
			// head fit this segment exactly.
			options := tarp.Options{MaxRecordBytes: 256, TargetSegmentBytes: 400}
			raw, err := tarp.Open(dir, options)
			if err != nil {
				t.Fatal(err)
			}
			db, err := openDB(t.Context(), raw, dir, node, options, true)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			defer old.Close()
			first := bytes.Repeat([]byte("a"), 63)
			second := bytes.Repeat([]byte("b"), tc.secondSize)
			_, err = db.UpdateRowsWithScratchBudget(t.Context(), func(gen uint64, _ *tarp.Snapshot, w Writer) error {
				a := append(ServicePrefix(gen), 1)
				if tc.coalesce {
					// Force re-planning by input count, then fold to the same two keys.
					for range tarp.MaxWriteBatchEntries {
						w.Delete(a)
					}
				}
				w.Put(a, first)
				w.Put(append(ServicePrefix(gen), 2), second)
				return nil
			}, nil, TombstoneWitnesses{}, 1)
			if err != nil {
				t.Fatal(err)
			}
			if got := db.StorageObservation(); got.GraphRowRunPeakOpenFiles != 0 || got.GraphRowRunPeakEncodedBytes != 0 {
				t.Fatalf("ordinary or resident coalesced plan consumed scratch: %+v", got)
			}
			if _, err := old.Snapshot.Get(append(ServicePrefix(old.Generation), 1)); !errors.Is(err, tarp.ErrNotFound) {
				t.Fatalf("old snapshot contains updated row: %v", err)
			}
			if err := old.Close(); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := OpenExisting(t.Context(), dir, node)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			view, err := reopened.Read()
			if err != nil {
				t.Fatal(err)
			}
			defer view.Close()
			if view.Revision != 1 || view.Generation != old.Generation {
				t.Fatalf("reopened revision %d generation %d", view.Revision, view.Generation)
			}
			for i, want := range [][]byte{first, second} {
				got, err := view.Snapshot.Get(append(ServicePrefix(view.Generation), byte(i+1)))
				if err != nil || !bytes.Equal(got, want) {
					t.Fatalf("row %d after reopen: %x, %v", i, got, err)
				}
			}
		})
	}
}

func TestUpdateRowsCoalescesAbsentDeletesWithinSameGeneration(t *testing.T) {
	ctx := t.Context()
	node := hlc.NodeID{1}
	dir := t.TempDir()
	options := tarp.Options{MaxRecordBytes: 256, TargetSegmentBytes: 400}
	raw, err := tarp.Open(dir, options)
	if err != nil {
		t.Fatal(err)
	}
	db, err := openDB(t.Context(), raw, dir, node, options, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	key := func(generation uint64, id byte) []byte {
		return append(ServicePrefix(generation), id)
	}
	if err := db.UpdateRows(ctx, func(generation uint64, _ *tarp.Snapshot, b Writer) error {
		b.Put(key(generation, 0), []byte("change"))
		b.Put(key(generation, 1), []byte("keep"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	preparations := 0
	if err := db.UpdateRows(ctx, func(generation uint64, _ *tarp.Snapshot, b Writer) error {
		preparations++
		b.Put(key(generation, 0), []byte("changed"))
		for i := byte(2); i < 20; i++ {
			b.Delete(key(generation, i))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	after, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer after.Close()
	if preparations != 2 || after.Generation != old.Generation || after.Revision != old.Revision+1 {
		t.Fatalf("unnecessary replacement or wrong commit: preparations=%d generation=%d revision=%d", preparations, after.Generation, after.Revision)
	}
	for _, check := range []struct {
		view *ReadView
		id   byte
		want string
	}{
		{old, 0, "change"}, {after, 0, "changed"}, {after, 1, "keep"},
	} {
		value, err := check.view.Snapshot.Get(key(check.view.Generation, check.id))
		if err != nil || string(value) != check.want {
			t.Fatalf("id %d: got %q, %v; want %q", check.id, value, err, check.want)
		}
	}
}

func TestRowWritesPreserveLineageUntilExplicitPublication(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	key := func(gen uint64, i uint32) []byte {
		return binary.BigEndian.AppendUint32(append(ServicePrefix(gen), 1), i)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		w.Put(key(gen, 1), []byte("old"))
		w.Put(key(gen, 2), []byte("carry"))
		w.Put(key(gen, 3), []byte("remove"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	checkRetired := func(views, generations uint64) {
		t.Helper()
		got := db.StorageObservation()
		if got.GraphRetiredReadViews != views || got.GraphRetiredPinnedGenerations != generations || (got.GraphOldestRetiredPinAge != 0) != (views != 0) {
			t.Fatalf("retired physical pins = %d views, %d generations, age %v; want %d views in %d generations",
				got.GraphRetiredReadViews, got.GraphRetiredPinnedGenerations, got.GraphOldestRetiredPinAge, views, generations)
		}
	}
	checkRetired(0, 0)
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, rows Writer) error {
		for i := uint32(4); i <= 4096+4; i++ {
			rows.Put(key(gen, i), []byte("added"))
		}
		rows.Put(key(gen, 1), []byte("new"))
		rows.Delete(key(gen, 3))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	written, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer written.Close()
	if written.Generation != old.Generation || written.Lineage() == 0 || written.Lineage() != old.Lineage() || written.Revision != old.Revision+1 {
		t.Fatalf("write lost lineage: old (%d,%d,%d) new (%d,%d,%d)", old.Generation, old.Revision, old.Lineage(), written.Generation, written.Revision, written.Lineage())
	}
	checkRetired(0, 0)
	if err := db.Reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.raw.Get(generationMarker(old.Generation)); err != nil {
		t.Fatal("reclamation removed the still-pinned physical generation", err)
	}
	checkRetired(0, 0)
	for i, want := range map[uint32]string{1: "new", 2: "carry", 4096 + 4: "added"} {
		got, err := written.Snapshot.Get(key(written.Generation, i))
		if err != nil || string(got) != want {
			t.Fatalf("written row %d = %q %v, want %q", i, got, err, want)
		}
	}
	if _, err := written.Snapshot.Get(key(written.Generation, 3)); !errors.Is(err, tarp.ErrNotFound) {
		t.Fatalf("deleted row survived: %v", err)
	}
	if got, err := old.Snapshot.Get(key(old.Generation, 1)); err != nil || string(got) != "old" {
		t.Fatalf("old pin was changed: %q %v", got, err)
	}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	wantReject := errors.New("invalid install")
	if err := target.Publish(ctx, func(uint64, uint64, *tarp.Snapshot) error { return wantReject }); !errors.Is(err, wantReject) {
		t.Fatal(err)
	}
	checkRetired(0, 0)
	if err := db.WithReadView(func(view *ReadView) error {
		if view.Lineage() != written.Lineage() {
			t.Fatalf("rejected publication changed lineage: %d", view.Lineage())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := target.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	checkRetired(2, 1)
	if err := db.WithReadView(func(view *ReadView) error {
		if view.Lineage() != target.ID() || view.Lineage() == written.Lineage() || written.Lineage() != old.Lineage() {
			t.Fatalf("explicit publication did not change lineage: old %d, written %d, new %d", old.Lineage(), written.Lineage(), view.Lineage())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	checkRetired(1, 1)
	if err := written.Close(); err != nil {
		t.Fatal(err)
	}
	checkRetired(0, 0)
}

func TestStagedRowsPreserveLargestLegalRowAndSmallTail(t *testing.T) {
	ctx, dir, node := t.Context(), t.TempDir(), hlc.NodeID{1}
	db, err := Open(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	key := func(gen uint64, index uint32) []byte {
		return binary.BigEndian.AppendUint32(append(ServicePrefix(gen), 1), index)
	}
	const tail = 513
	large := bytes.Repeat([]byte{0xa5}, maxRecordBytes-len(key(1, 0))-48)
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer Writer) error {
		// Force the largest legal record through the spill path. The
		// duplicate absent Deletes coalesce away.
		absent := key(gen, tail+1)
		for range tarp.MaxWriteBatchEntries {
			writer.Delete(absent)
		}
		writer.Put(key(gen, 0), large)
		for i := uint32(1); i <= tail; i++ {
			writer.Put(key(gen, i), []byte("small"))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := db.StorageObservation(); got.GraphRowRunPeakEncodedBytes < uint64(len(large)) || got.GraphRowRunOpenFiles != 0 {
		t.Fatalf("largest legal record did not complete its spill: %+v", got)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })

	if err := db.UpdateServiceRows(ctx, func(gen uint64, _ *tarp.Snapshot, rows Writer) error {
		rows.Put(append(ServicePrefix(gen), 0x6f), []byte("publication witness"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	assertRows := func(view *ReadView) {
		t.Helper()
		got, err := view.Snapshot.Get(key(view.Generation, 0))
		if err != nil || !bytes.Equal(got, large) {
			t.Fatalf("largest row in generation %d: %d bytes, %v", view.Generation, len(got), err)
		}
		for i := uint32(1); i <= tail; i++ {
			got, err := view.Snapshot.Get(key(view.Generation, i))
			if err != nil || string(got) != "small" {
				t.Fatalf("small row %d in generation %d: %q, %v", i, view.Generation, got, err)
			}
		}
	}
	var selected uint64
	if err := db.WithReadView(func(view *ReadView) error {
		selected = view.Generation
		if selected != old.Generation || view.Revision != old.Revision+1 || view.Lineage() != old.Lineage() {
			t.Fatal("ordinary write changed logical lineage or selected the wrong cut")
		}
		assertRows(view)
		got, err := view.Rows().ServiceRecord(0x6f)
		if err != nil || string(got) != "publication witness" {
			t.Fatalf("intervening service row = %q, %v", got, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	assertRows(old)
	if _, err := old.Rows().ServiceRecord(0x6f); !errors.Is(err, tarp.ErrNotFound) {
		t.Fatalf("old pin exposed the later service row: %v", err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenExisting(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	db = reopened
	if err := db.WithReadView(func(view *ReadView) error {
		if view.Generation != selected || view.Revision != old.Revision+1 {
			t.Fatal("Full reopen moved the selected cut")
		}
		assertRows(view)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestCanceledSpillLeavesCommittedRowsUnchanged(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	baselineKey := func(gen uint64) []byte { return append(ServicePrefix(gen), 1) }
	write := func(value string) error {
		return db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
			w.Put(baselineKey(gen), []byte(value))
			return nil
		})
	}
	if err := write("committed"); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	request, cancel := context.WithCancel(ctx)
	defer cancel()
	err = db.UpdateRows(request, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		absent := append(ServicePrefix(gen), 2)
		for range tarp.MaxWriteBatchEntries {
			w.Delete(absent)
		}
		w.Put(baselineKey(gen), []byte("unpublished"))
		for i := range uint32(4096 + 1) {
			w.Put(binary.BigEndian.AppendUint32(append(ServicePrefix(gen), 3), i), nil)
		}
		if plan, ok := w.(*rowUpdate); ok {
			if plan.err != nil || !plan.sorter.Spilled() {
				t.Fatalf("expected scratch before cancellation: %v", plan.err)
			}
			if found := db.StorageObservation(); found.GraphRowRunOpenFiles != 1 || found.GraphRowRunEncodedBytes == 0 {
				t.Fatalf("live ordinary update scratch was not observed: %+v", found)
			}
			cancel()
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation returned %v", err)
	}
	if found := db.StorageObservation(); found.GraphRowRunOpenFiles != 0 || found.GraphRowRunEncodedBytes != 0 ||
		found.GraphRowRunPeakOpenFiles == 0 || found.GraphRowRunPeakEncodedBytes == 0 {
		t.Fatalf("canceled update did not release its scratch: %+v", found)
	}
	if err := db.WithReadView(func(view *ReadView) error {
		if view.Generation != old.Generation || view.Revision != old.Revision || view.Lineage() != old.Lineage() {
			t.Fatalf("canceled update selected a different cut: %+v", view)
		}
		got, err := view.Snapshot.Get(baselineKey(view.Generation))
		if err != nil || string(got) != "committed" {
			t.Fatalf("canceled update published a row: %q, %v", got, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := write("retry"); err != nil {
		t.Fatal(err)
	}
}

func TestSourceRetirementIntentRejectsDifferentDescriptorOnRepeat(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	options := tarp.Options{TargetSegmentBytes: 1 << 20, MaxRecordBytes: 256 << 10}
	raw, err := tarp.Open(dir, options)
	if err != nil {
		t.Fatal(err)
	}
	db, err := openDB(ctx, raw, dir, hlc.NodeID{1}, options, true)
	if err != nil {
		_ = raw.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	payload := bytes.Repeat([]byte{1}, 160<<10)
	prepares := byte(0)
	err = db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, b Writer) error {
		prepares++
		for range 9 {
			b.Put(append(ServicePrefix(gen), 100), payload)
		}
		writer := b.(sourceRetirementWriter)
		debt := sourceRetirementDebt{
			edge:        rowcodec.EdgeTuple{Header: rowcodec.Header{Domain: rowcodec.GraphDomain, Generation: gen, Family: rowcodec.EdgeFamily}, Tail: "tail", Head: "head"},
			incarnation: 1, lastOrdinal: uint64(prepares), pairs: 1, encodedBytes: 1,
		}
		return writer.stageSourceRetirementDebt(debt)
	})
	if !errors.Is(err, ErrInvalidManifest) || prepares != 2 || db.CommittedRevision() != 0 || db.head.sourceRetirement != 0 {
		t.Fatalf("different descriptor published through repeated preparation: tries=%d head=%+v err=%v", prepares, db.head, err)
	}
	assertSourceRetirementObservation(t, db, 0, 0)
}

func TestSourceRetirementWriterAppendsOnOneCut(t *testing.T) {
	ctx, dir, node := t.Context(), t.TempDir(), hlc.NodeID{1}
	options := tarp.Options{TargetSegmentBytes: 1 << 20, MaxRecordBytes: 256 << 10}
	raw, err := tarp.Open(dir, options)
	if err != nil {
		t.Fatal(err)
	}
	db, err := openDB(ctx, raw, dir, node, options, true)
	if err != nil {
		_ = raw.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	edges := [...]EdgeKey[string]{
		{Tail: "a", Head: "b"}, {Tail: "a", Head: "b\x00"}, {Tail: "c", Head: "d"}, {Tail: "e", Head: "f"},
	}
	id := SourceID{Ordinal: 1}
	source := Source{Weight: 7, HLC: hlc.Timestamp{WallNs: 1, NodeID: node}}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		for _, edge := range edges {
			if err := rows.PutEdge(w, gen, edge, Edge{LastOrdinal: 1}); err != nil {
				return err
			}
			if err := rows.ReplaceSource(w, gen, edge, id, nil, &source); err != nil {
				return err
			}
		}
		return rows.MarkSourceOrder(w, gen)
	}); err != nil {
		t.Fatal(err)
	}
	before, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = before.Close() })
	var debts [len(edges)]sourceRetirementDebt
	var oldRows [len(edges)][]byte
	for i, edge := range edges {
		selection, err := rows.SelectedEdgeSources(ctx, before, edge)
		if err != nil || !selection.found || selection.header.sourcePairs != 1 {
			t.Fatalf("seeded Source scope %d = %+v/%v", i, selection, err)
		}
		tuple, err := selection.sourceTuple(id)
		if err != nil {
			t.Fatal(err)
		}
		primary, err := tuple.PrimaryKey()
		if err != nil {
			t.Fatal(err)
		}
		order, err := tuple.OrderKey(source.HLC)
		if err != nil {
			t.Fatal(err)
		}
		debts[i] = sourceRetirementDebt{
			edge: selection.pair, incarnation: selection.header.incarnation, lastOrdinal: 1,
			pairs: 1, encodedBytes: uint64(len(primary) + len(order) + sourceSize),
		}
		oldRows[i] = primary
	}
	assertLedger := func(indices ...int) {
		t.Helper()
		want := make([]sourceRetirementDebt, 0, len(indices))
		var bytes uint64
		for _, i := range indices {
			want = append(want, debts[i])
			bytes += debts[i].encodedBytes
		}
		if err := db.WithReadView(func(view *ReadView) error {
			ledger, err := readSourceRetirementLedger(ctx, view.Snapshot, db.head)
			if err != nil {
				return err
			}
			var recorded []sourceRetirementDebt
			for record, err := range ledger.records(ctx, view.Snapshot) {
				if err != nil {
					return err
				}
				recorded = append(recorded, record.debt)
			}
			if !slices.Equal(recorded, want) {
				t.Fatalf("scopes = %+v, want %+v", recorded, want)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		assertSourceRetirementObservation(t, db, uint64(len(indices)), bytes)
	}
	publish := func(prepares int, padding []byte, indices ...int) error {
		called := 0
		err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
			called++
			if padding != nil {
				for i := range 9 {
					w.Put(append(ServicePrefix(gen), byte(100+i)), padding)
				}
			}
			writer := w.(sourceRetirementWriter)
			for position := range indices {
				if called > 1 {
					position = len(indices) - 1 - position
				}
				i := indices[position]
				if err := writer.stageSourceRetirementDebt(debts[i]); err != nil {
					return err
				}
				if err := rows.DeleteEdge(w, gen, edges[i]); err != nil {
					return err
				}
			}
			return nil
		})
		if called != prepares {
			t.Fatalf("prepares %d, want %d, error %v", called, prepares, err)
		}
		return err
	}
	if err := publish(1, nil, 1, 1); !errors.Is(err, ErrInvalidManifest) || db.CommittedRevision() != before.Revision {
		t.Fatalf("transaction duplicate published: head=%+v err=%v", db.head, err)
	}
	if err := publish(1, nil, 1, 0); err != nil {
		t.Fatal(err)
	}
	assertLedger(0, 1)
	retiredRevision := db.CommittedRevision()
	if err := publish(1, nil, 2, 0); !errors.Is(err, ErrInvalidManifest) || db.CommittedRevision() != retiredRevision {
		t.Fatalf("committed duplicate published: head=%+v err=%v", db.head, err)
	}
	assertLedger(0, 1)
	if err := publish(2, bytes.Repeat([]byte{1}, 160<<10), 2, 3); err != nil {
		t.Fatal(err)
	}
	assertLedger(0, 1, 2, 3)
	if db.head.active != before.Generation {
		t.Fatal("staged retirement changed its owning generation")
	}
	for i, edge := range edges {
		if _, err := before.Snapshot.Get(oldRows[i]); err != nil {
			t.Fatalf("old pin lost Source %d: %v", i, err)
		}
		if err := db.WithReadView(func(view *ReadView) error {
			selection, err := rows.SelectedEdgeSources(ctx, view, edge)
			if err == nil && selection.found {
				t.Fatalf("retired Edge %d remains selected", i)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	generation, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer generation.Abort()
	if err := generation.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	latest := db.CommittedRevision()
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		debt := debts[0]
		debt.edge.Header.Generation = gen
		return w.(sourceRetirementWriter).stageSourceRetirementDebt(debt)
	}); !errors.Is(err, ErrSourceRetirementPending) || db.CommittedRevision() != latest {
		t.Fatalf("prior generation lost custody: head=%+v err=%v", db.head, err)
	}
	assertLedger(0, 1, 2, 3)
}
