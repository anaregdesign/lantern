package graphstore

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"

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
	if err != nil || !selection.found || selection.header.incarnation != oldPin.Revision || selection.header.revision != oldPin.Revision {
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
	if changed.header.incarnation != selection.header.incarnation || changed.header.revision <= selection.header.revision {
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
		if err != nil || current.header.incarnation <= changed.header.incarnation {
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
	raw, err := tarp.Open(dir, tarp.Options{TargetSegmentBytes: 1 << 20, MaxRecordBytes: 256 << 10})
	if err != nil {
		t.Fatal(err)
	}
	db, err := openDB(ctx, raw, dir, hlc.NodeID{1}, 0, true)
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
			return edits.Replace(SourceID{}, nil, &Source{Weight: 4})
		}); err != nil {
			return err
		}
		// Force a real second preparation, then coalesce these duplicate
		// records into one before Tarp selects the result.
		for range 9 {
			writer.Put(append(ServicePrefix(gen), 100), value)
		}
		return nil
	})
	if err != nil || !slices.Equal(incarnations, []uint64{1, 1}) || len(cuts) != 2 || cuts[0] != cuts[1] {
		t.Fatalf("second prepare chose another Source scope: %v, %v", incarnations, err)
	}
	if err := borrowed.Replace(SourceID{}, nil, &Source{Weight: 8}); !errors.Is(err, ErrInvalidRow) {
		t.Fatalf("borrowed scope remained writable after preparation: %v", err)
	}
	if err := db.WithReadView(func(view *ReadView) error {
		selected, err := rows.SelectedEdgeSources(ctx, view, key)
		if err != nil || !selected.found || selected.header.incarnation != 1 {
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
