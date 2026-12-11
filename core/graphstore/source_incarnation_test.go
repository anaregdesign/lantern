package graphstore

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestEdgeSourceIncarnationBindsActualWriterSelection(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	key := EdgeKey[string]{Tail: "a\x00", Head: "b"}
	id := SourceID{Ordinal: 1}
	edge := Edge{LastOrdinal: id.Ordinal}
	old := Source{Weight: 3}
	replacement := Source{Weight: 7}
	write := func(expected *EdgeSourceSelection, after *Edge, before, next *Source) error {
		return db.UpdateRows(ctx, func(_ uint64, _ *tarp.Snapshot, writer Writer) error {
			return rows.StageEdgeSources(ctx, writer, key, expected, after, func(edits *EdgeSourceEdits) error {
				return edits.Replace(id, before, next)
			})
		})
	}
	if err := write(nil, &edge, nil, &old); err != nil {
		t.Fatal(err)
	}
	oldPin, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = oldPin.Close() })
	selection, err := rows.SelectedEdgeSources(ctx, oldPin, key)
	if err != nil || !selection.found || selection.header.incarnation != oldPin.Revision || selection.header.revision != oldPin.Revision || selection.header.sourcePairs != 1 {
		t.Fatalf("selected scope = %+v, %v", selection, err)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer Writer) error {
		writer.Put(append(ServicePrefix(gen), 100), []byte("unrelated"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := write(&selection, &edge, &old, &replacement); err != nil {
		t.Fatalf("unrelated revision invalidated a selected Source: %v", err)
	}
	if err := write(&selection, nil, &old, nil); !errors.Is(err, ErrGenerationChanged) {
		t.Fatalf("stale selection deleted a newer Source: %v", err)
	}
	var changed EdgeSourceSelection
	if err := db.WithReadView(func(view *ReadView) error {
		var err error
		changed, err = rows.SelectedEdgeSources(ctx, view, key)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if changed.header.incarnation != selection.header.incarnation || changed.header.revision <= selection.header.revision || changed.header.sourcePairs != 1 {
		t.Fatalf("Source edit changed incarnation or reused revision: %+v, %+v", selection, changed)
	}
	if err := write(&changed, nil, &replacement, nil); err != nil {
		t.Fatal(err)
	}
	if err := write(nil, &edge, nil, &replacement); err != nil {
		t.Fatal(err)
	}
	if err := write(&changed, &edge, &replacement, &old); !errors.Is(err, ErrGenerationChanged) {
		t.Fatalf("retired owner wrote into the recreated Edge: %v", err)
	}
	if prior, found, err := rows.GetSelectedSource(ctx, oldPin, key, id); err != nil || !found || !prior.Equal(old) {
		t.Fatalf("old pin lost the original Source: %+v/%t/%v", prior, found, err)
	}
	if err := db.WithReadView(func(view *ReadView) error {
		current, err := rows.SelectedEdgeSources(ctx, view, key)
		if err != nil || current.header.incarnation <= changed.header.incarnation || current.header.sourcePairs != 1 {
			t.Fatalf("recreated Edge reused prior scope: %+v/%v", current, err)
		}
		actual, found, err := rows.GetSelectedSource(ctx, view, key, id)
		if err != nil || !found || !actual.Equal(replacement) {
			t.Fatalf("recreated Edge selected Source = %+v/%t/%v", actual, found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestEdgeSourceIncarnationUsesSameCutForBothWriterPrepares(t *testing.T) {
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
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	key := EdgeKey[string]{Tail: "tail", Head: "head"}
	var incarnations []uint64
	var cuts []*tarp.Snapshot
	var borrowed *EdgeSourceEdits
	value := bytes.Repeat([]byte("v"), 160<<10)
	err = db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, writer Writer) error {
		cuts = append(cuts, snap)
		if err := rows.StageEdgeSources(ctx, writer, key, nil, &Edge{}, func(edits *EdgeSourceEdits) error {
			borrowed = edits
			incarnations = append(incarnations, edits.incarnation)
			source := &Source{Weight: 4}
			return errors.Join(edits.Replace(SourceID{}, nil, source), edits.Replace(SourceID{}, nil, source))
		}); err != nil {
			return err
		}
		// Force a second preparation that spills, with the repeated
		// Source identity still counted once in the final plan.
		for i := range byte(28) {
			writer.Put(append(ServicePrefix(gen), 100, i), value)
		}
		return nil
	})
	if err != nil || !slices.Equal(incarnations, []uint64{1, 1}) || len(cuts) != 2 || cuts[0] != cuts[1] {
		t.Fatalf("second prepare chose another Source scope: %v, %v", incarnations, err)
	}
	workspace := db.StorageObservation()
	if workspace.GraphRowRunPeakEncodedBytes == 0 || workspace.GraphRowRunOpenFiles != 0 {
		t.Fatalf("spilled Source census did not release its plan: %+v", workspace)
	}
	if err := borrowed.Replace(SourceID{}, nil, &Source{Weight: 8}); !errors.Is(err, ErrInvalidRow) {
		t.Fatalf("borrowed scope remained writable after preparation: %v", err)
	}
	if err := db.WithReadView(func(view *ReadView) error {
		selected, err := rows.SelectedEdgeSources(ctx, view, key)
		if err != nil || !selected.found || selected.header.incarnation != 1 || selected.header.sourcePairs != 1 {
			t.Fatalf("selected coalesced scope = %+v, %v", selected, err)
		}
		prefix, err := rowcodec.SourceScopePrefix(selected.pair, rowcodec.SourceOrderFamily, 1)
		if err != nil {
			return err
		}
		count := 0
		for row, err := range view.Snapshot.ScanPrefix(ctx, prefix) {
			if err != nil {
				return err
			}
			if len(row.Value) != 0 {
				t.Fatal("derived Source order row acquired a value")
			}
			count++
		}
		if count != 1 {
			t.Fatalf("coalesced preparation selected %d order rows", count)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestEdgeSourceIncarnationRejectsForeignDatabaseSelection(t *testing.T) {
	ctx := context.Background()
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	key := EdgeKey[string]{Tail: "a", Head: "b"}
	var foreign *EdgeSourceSelection
	for range 2 {
		db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		if err := db.UpdateRows(ctx, func(_ uint64, _ *tarp.Snapshot, writer Writer) error {
			return rows.StageEdgeSources(ctx, writer, key, nil, &Edge{}, nil)
		}); err != nil {
			t.Fatal(err)
		}
		if foreign != nil {
			if err := db.UpdateRows(ctx, func(_ uint64, _ *tarp.Snapshot, writer Writer) error {
				return rows.StageEdgeSources(ctx, writer, key, foreign, nil, nil)
			}); !errors.Is(err, ErrGenerationChanged) || db.CommittedRevision() != 1 {
				t.Fatalf("foreign selection changed the writer DB: %v, revision %d", err, db.CommittedRevision())
			}
			return
		}
		if err := db.WithReadView(func(view *ReadView) error {
			selection, err := rows.SelectedEdgeSources(ctx, view, key)
			foreign = &selection
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestOrdinarySourceReadersSkipDebtAndUseSelectedIncarnation(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	key := EdgeKey[string]{Tail: "a\x00", Head: "b"}
	original := Source{Weight: 2, Expiration: time.Unix(100, 0).UTC()}
	current := Source{Weight: 13}
	write := func(source Source) error {
		return db.UpdateRows(ctx, func(generation uint64, _ *tarp.Snapshot, writer Writer) error {
			if err := rows.StageEdgeSources(ctx, writer, key, nil, &Edge{}, func(edits *EdgeSourceEdits) error {
				return edits.Replace(SourceID{}, nil, &source)
			}); err != nil {
				return err
			}
			return rows.MarkSourceOrder(writer, generation)
		})
	}
	if err := write(original); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	previous, err := rows.SelectedEdgeSources(ctx, old, key)
	if err != nil {
		t.Fatal(err)
	}
	tuple, err := previous.sourceTuple(SourceID{})
	if err != nil {
		t.Fatal(err)
	}
	primary, err := tuple.PrimaryKey()
	if err != nil {
		t.Fatal(err)
	}
	order, err := tuple.OrderKey(original.HLC)
	if err != nil {
		t.Fatal(err)
	}
	debt := sourceRetirementDebt{edge: previous.pair, incarnation: previous.header.incarnation, pairs: 1, encodedBytes: uint64(len(primary) + sourceSize + len(order))}

	// Install the selector and exact retired pair together, mirroring the
	// bounded retirement transition without requiring the discovery worker.
	func() {
		db.mu.Lock()
		defer db.mu.Unlock()
		next := db.head
		if err := next.advance(); err != nil {
			t.Fatal(err)
		}
		next.sourceRetirement = old.Generation
		var batch tarp.WriteBatch
		if err := rows.DeleteEdge(&batch, old.Generation, key); err != nil {
			t.Fatal(err)
		}
		putSourceRetirementFixture(t, &batch, old.Generation, debt)
		if err := db.commit(next, &batch); err != nil {
			t.Fatal(err)
		}
	}()
	if err := db.WithReadView(func(view *ReadView) error {
		if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, key); err != nil {
			return err
		}
		id := SourceID{ContribID: [24]byte{1}}
		stamp := hlc.Timestamp{WallNs: 1}
		follows, err := rows.SourceFollowsBucket(ctx, view, key, id, stamp)
		if err != nil || !follows {
			t.Fatalf("retired Sources blocked the first new append: %t/%v", follows, err)
		}
		fold, err := rows.SummarizeEdgeWithAdd(ctx, view, key, Edge{}, SourceEntry{ID: id, Source: Source{Weight: 23, HLC: stamp}}, time.Unix(1, 0))
		if err != nil || fold.Weight != 23 || fold.Count != 1 {
			t.Fatalf("new Edge fold included debt: %+v/%v", fold, err)
		}
		return nil
	}); err != nil {
		t.Fatalf("retired namespace blocked a logically absent Edge: %v", err)
	}
	if err := write(current); err != nil {
		t.Fatal(err)
	}
	at := time.Unix(200, 0).UTC()
	if err := db.WithReadView(func(view *ReadView) error {
		actual, found, err := rows.GetSource(view.Snapshot, view.Generation, key, SourceID{})
		if err != nil || !found || !actual.Equal(current) {
			t.Fatalf("ordinary exact Source read = %+v/%t/%v", actual, found, err)
		}
		count, err := rows.CountEdgeSourcesUpTo(ctx, view.Rows(), key, 4)
		if err != nil || count != 1 {
			t.Fatalf("selected primary count = %d, %v", count, err)
		}
		count = 0
		for edge, err := range rows.EdgeRecoverySummaries(ctx, view.Snapshot, view.Generation, at) {
			if err != nil || edge.Key != key || edge.Weight != current.Weight || edge.Retained.Count != 1 {
				t.Fatalf("recovery mixed retired and live inc: %+v, %v", edge, err)
			}
			count++
		}
		if count != 1 {
			t.Fatalf("recovery yielded %d selected Edges", count)
		}
		count = 0
		for edge, err := range rows.OrderedFoldedEdges(ctx, view.Rows(), "a", at) {
			if err != nil || edge.Key != key || edge.Detail.Weight != current.Weight {
				t.Fatalf("ordered serving read = %+v, %v", edge, err)
			}
			count++
		}
		if count != 1 {
			t.Fatalf("ordered serving read yielded %d Edges", count)
		}
		return debt.visitRows(ctx, view.Snapshot, nil)
	}); err != nil {
		t.Fatal(err)
	}
	if err := rows.ReclaimExpired(ctx, db, at); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *ReadView) error { return debt.visitRows(ctx, view.Snapshot, nil) }); err != nil {
		t.Fatalf("ordinary expiry changed retired Sources: %v", err)
	}
	if got, found, err := rows.GetSource(old.Snapshot, old.Generation, key, SourceID{}); err != nil || !found || !got.Equal(original) {
		t.Fatalf("old pin selected the wrong original Source: %+v/%t/%v", got, found, err)
	}
	// Exercise the actual generation replacement assembler. The retired
	// namespace and its locator stay with the old physical generation.
	func() {
		db.mu.Lock()
		defer db.mu.Unlock()
		snap, err := db.raw.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := snap.Close(); err != nil {
				t.Error(err)
			}
		}()
		next := db.head
		if err := next.advance(); err != nil {
			t.Fatal(err)
		}
		plan := newRowUpdate(ctx, old.Generation, db.planDir, &db.rowRunFiles)
		defer func() {
			if err := plan.sorter.Close(); err != nil {
				t.Error(err)
			}
		}()
		plan.Put(append(ServicePrefix(old.Generation), 100), []byte("replacement"))
		if err := plan.sorter.Seal(); err != nil {
			t.Fatal(err)
		}
		if err := db.replaceRows(ctx, snap, &plan, next); err != nil {
			t.Fatal(err)
		}
	}()
	if err := db.WithReadView(func(view *ReadView) error {
		if view.Generation == old.Generation || db.head.sourceRetirement != old.Generation {
			t.Fatalf("replacement moved old debt: %+v", db.head)
		}
		head, err := readManifest(t.Context(), view.Snapshot)
		if err != nil {
			return err
		}
		stillOwned, err := readSingleSourceRetirementTest(ctx, view.Snapshot, head)
		if err != nil {
			return err
		}
		if stillOwned != debt {
			t.Fatalf("replacement changed retired Source identity: %+v", stillOwned)
		}
		activePair := debt.edge
		activePair.Header.Generation = view.Generation
		oldPrefix, err := rowcodec.SourceScopePrefix(activePair, rowcodec.SourceFamily, debt.incarnation)
		if err != nil {
			return err
		}
		for _, err := range view.Snapshot.KeysPrefix(ctx, oldPrefix) {
			t.Fatalf("replacement copied an unselected Source into its active range: %v", err)
		}
		got, found, err := rows.GetSource(view.Snapshot, view.Generation, key, SourceID{})
		if err != nil || !found || !got.Equal(current) {
			t.Fatalf("replacement lost its selected Source: %+v/%t/%v", got, found, err)
		}
		return debt.visitRows(ctx, view.Snapshot, nil)
	}); err != nil {
		t.Fatal(err)
	}

}

func TestOrdinarySourceWriterKeepsIncarnationAndTouchesRevision(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	key := EdgeKey[string]{Tail: "a", Head: "b"}
	reset := Source{Weight: 2}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer Writer) error {
		return errors.Join(rows.PutEdge(writer, gen, key, Edge{}), rows.ReplaceSource(writer, gen, key, SourceID{}, nil, &reset))
	}); err != nil {
		t.Fatal(err)
	}
	firstRevision := db.CommittedRevision()
	add := SourceID{ContribID: [24]byte{1}}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer Writer) error {
		if err := rows.ReplaceSource(writer, gen, key, add, nil, &Source{Weight: 9}); err != nil {
			return err
		}
		return rows.TouchEdgeSourceRevision(ctx, writer, gen, key, Edge{})
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *ReadView) error {
		selected, err := rows.SelectedEdgeSources(ctx, view, key)
		if err != nil || selected.header.incarnation != firstRevision || selected.header.revision != view.Revision || selected.header.sourcePairs != 2 {
			t.Fatalf("ordinary writer selection = %+v, %v", selected, err)
		}
		for _, tc := range []struct {
			id     SourceID
			weight float32
		}{{SourceID{}, 2}, {add, 9}} {
			got, found, err := rows.GetSource(view.Snapshot, view.Generation, key, tc.id)
			if err != nil || !found || got.Weight != tc.weight {
				t.Fatalf("ordinary put/read for %v = %+v/%t/%v", tc.id, got, found, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	pinned, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pinned.Close() })
	if err := db.UpdateRows(ctx, func(_ uint64, _ *tarp.Snapshot, writer Writer) error {
		// An expiry page can stage an unchanged Edge once for each Source.
		// Both edits borrow the same original count.
		for _, source := range []struct {
			id  SourceID
			row Source
		}{{SourceID{}, reset}, {add, Source{Weight: 9}}} {
			if err := rows.StageEdgeSources(ctx, writer, key, nil, &Edge{}, func(edits *EdgeSourceEdits) error {
				return edits.Replace(source.id, &source.row, nil)
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	assertCount := func(view *ReadView, expected uint64) {
		t.Helper()
		selection, err := rows.SelectedEdgeSources(ctx, view, key)
		if err != nil || !selection.found || selection.header.sourcePairs != expected {
			t.Fatalf("selected Source census = %+v/%v, want %d pairs", selection, err, expected)
		}
	}
	assertCount(pinned, 2)
	if err := db.WithReadView(func(view *ReadView) error {
		assertCount(view, 0)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestHiddenBuilderSealsScopedSourcesAcrossWriterBatches(t *testing.T) {
	ctx := t.Context()
	db, rows := openGraphSealTestStore(t)
	target, err := db.BeginSnapshotGenerationContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(target.Abort)
	key := EdgeKey[string]{Tail: "a", Head: "b"}
	source := Source{Weight: 8}
	// An ordinary hidden writer can flush the Source and order rows before
	// writing their Edge header because only the sealed selector publishes.
	chunk := target.NewBatch(ctx, 1, 1<<20)
	gen := chunk.ID()
	if err := errors.Join(
		rows.ReplaceSource(chunk, gen, key, SourceID{}, nil, &source),
		rows.PutVertex(chunk, gen, key.Tail, Vertex[string]{Value: "left"}),
		rows.PutVertex(chunk, gen, key.Head, Vertex[string]{Value: "right"}),
		rows.MarkIncomingEdgeIndex(chunk, gen), rows.MarkSourceOrder(chunk, gen), chunk.Flush(),
	); err != nil {
		t.Fatal(err)
	}
	// Use the equally ordinary Generation.Apply writer for the header.
	if err := target.Apply(func(generation uint64, writer Writer) error {
		return rows.PutEdge(writer, generation, key, Edge{})
	}); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(target.BuildTopologyStats(ctx), target.BuildTombstoneDeadlines(ctx)); err != nil {
		t.Fatal(err)
	}
	at := time.Unix(100, 0).UTC()
	if err := rows.SealStagedGraph(ctx, target, at); err != nil {
		t.Fatal(err)
	}
	view, selected, err := target.PublishAndPinSealedGraph(ctx, nil)
	if err != nil || !selected {
		t.Fatalf("scoped hidden publish = %t/%v", selected, err)
	}
	t.Cleanup(func() { _ = view.Close() })
	header, err := rows.SelectedEdgeSources(ctx, view, key)
	if err != nil || !header.found || header.header.incarnation != 1 || header.header.revision != 1 || header.header.sourcePairs != 1 {
		t.Fatalf("canonical hidden Source scope = %+v/%v", header, err)
	}
	got, found, err := rows.GetSource(view.Snapshot, view.Generation, key, SourceID{})
	if err != nil || !found || !got.Equal(source) {
		t.Fatalf("sealed hidden Source = %+v/%t/%v", got, found, err)
	}
}
