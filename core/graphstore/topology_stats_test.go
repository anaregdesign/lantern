package graphstore

import (
	"errors"
	"strings"
	"testing"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/graphstore/internal/topology"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestVerifyTopologyAdmitsControlWidths(t *testing.T) {
	ctx := t.Context()
	db, err := tarp.Open(t.TempDir(), tarp.Options{ValueCacheBudgetBytes: 128 << 10})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	const gen = 1
	edge := EdgeKey[string]{Tail: "a", Head: "b"}
	_, incoming, err := rows.edgeKeys(gen, edge)
	if err != nil {
		t.Fatal(err)
	}
	prefix := func(family byte) []byte {
		t.Helper()
		key, err := rowcodec.FamilyPrefix(gen, family)
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	incomingMarker := prefix(rowcodec.IncomingEdgeFamily)
	orderMarker := prefix(rowcodec.SourceOrderFamily)
	totals := prefix(rowcodec.TopologyFamily)
	tailDegree, err := topology.Key(gen, edge.Tail)
	if err != nil {
		t.Fatal(err)
	}
	headDegree, err := topology.Key(gen, edge.Head)
	if err != nil {
		t.Fatal(err)
	}
	var batch tarp.WriteBatch
	if err := rows.PutEdge(&batch, gen, edge, Edge{}); err != nil {
		t.Fatal(err)
	}
	batch.Put(incomingMarker, nil)
	batch.Put(orderMarker, nil)
	batch.Put(totals, topology.EncodeCounts(1, 1))
	batch.Put(tailDegree, topology.EncodeCounts(0, 1))
	batch.Put(headDegree, topology.EncodeCounts(1, 0))
	if err := db.Apply(&batch); err != nil {
		t.Fatal(err)
	}
	pin := func(t *testing.T) GenerationRows {
		t.Helper()
		snap, err := db.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = snap.Close() })
		return GenerationRows{&generationCut{snapshot: snap, generation: gen}}
	}
	verify := func(cut GenerationRows) error {
		_, err := cut.VerifyTopology(ctx)
		return err
	}
	checkHealthy := func(t *testing.T, cut GenerationRows) {
		t.Helper()
		if got, err := cut.VerifyTopology(ctx); err != nil || got != (TopologyStats{NonemptyTails: 1, Edges: 1}) {
			t.Fatalf("retained topology = %+v, %v", got, err)
		}
		if ready, err := cut.hasSourceOrder(); err != nil || !ready {
			t.Fatalf("retained Source order = %t, %v", ready, err)
		}
	}
	old := pin(t)
	checkHealthy(t, old)
	pointReads := func() uint64 {
		s := db.Stats().ValueCache
		return s.Hits + s.Misses
	}
	for _, tc := range []struct {
		name, widthError string
		key, valid       []byte
		check            func(GenerationRows) error
		beforeWidth      uint64
	}{
		{"incoming marker", "", incomingMarker, nil, func(cut GenerationRows) error {
			_, err := rows.HasIncomingEdgeIndex(cut.snapshot, gen)
			return err
		}, 0},
		{"Source order marker", "", orderMarker, nil, func(cut GenerationRows) error {
			_, err := cut.hasSourceOrder()
			return err
		}, 0},
		{"incoming pair", "", incoming, nil, func(cut GenerationRows) error {
			return rows.CheckIncomingEdge(cut.snapshot, gen, edge)
		}, 0},
		{"certified incoming pair", "", incoming, nil, verify, 1},
		{"topology totals", "", totals, topology.EncodeCounts(1, 1), func(cut GenerationRows) error {
			_, _, err := rows.GetTopologyStats(cut.snapshot, gen)
			return err
		}, 0},
		{"point degree", "", tailDegree, topology.EncodeCounts(0, 1), func(cut GenerationRows) error {
			_, err := rows.GetTopologyDegree(cut.snapshot, gen, edge.Tail)
			return err
		}, 0},
		{"certified degree", "invalid topology degree size", tailDegree, topology.EncodeCounts(0, 1), verify, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := db.Put(tc.key, make([]byte, 64<<10)); err != nil {
				t.Fatal(err)
			}
			cut := pin(t)
			before := pointReads()
			err := tc.check(cut)
			if reads := pointReads() - before; !errors.Is(err, ErrInvalidRow) || reads != tc.beforeWidth ||
				tc.widthError != "" && !strings.Contains(err.Error(), tc.widthError) {
				t.Errorf("wrong width returned %v after %d DATA lookups, want %q after %d", err, reads, tc.widthError, tc.beforeWidth)
			}
			checkHealthy(t, old)
			if err := db.Put(tc.key, tc.valid); err != nil {
				t.Fatal(err)
			}
			checkHealthy(t, pin(t))
		})
	}

	t.Run("same-width incorrect degree", func(t *testing.T) {
		if err := db.Put(tailDegree, topology.EncodeCounts(0, 2)); err != nil {
			t.Fatal(err)
		}
		if err := verify(pin(t)); !errors.Is(err, ErrInvalidRow) {
			t.Fatalf("width-valid but inconsistent degree = %v", err)
		}
	})
}

func TestTopologyStatsCoCommitFinalBucketTransitions(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	if err := rows.EnsureIncomingEdgeIndex(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	const a, b, c = "a\x00", "東", "unreadable"
	loop := EdgeKey[string]{Tail: a, Head: a}
	ab := EdgeKey[string]{Tail: a, Head: b}
	cb := EdgeKey[string]{Tail: c, Head: b}
	ba := EdgeKey[string]{Tail: b, Head: a}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		return errors.Join(
			rows.PutEdge(w, gen, loop, Edge{}),
			putResetForTest(rows, w, gen, ab, Edge{}, Source{Weight: 1}),
			rows.PutEdge(w, gen, cb, Edge{}),
			putResetForTest(rows, w, gen, ab, Edge{}, Source{Weight: -1}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	first, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	check := func(snap *tarp.Snapshot, gen uint64, stats TopologyStats, want map[string]TopologyDegree) {
		t.Helper()
		if actual, ready, err := rows.GetTopologyStats(snap, gen); !ready || err != nil || actual != stats {
			t.Fatalf("stats = %+v, ready=%t, err=%v; want %+v", actual, ready, err, stats)
		}
		for key, want := range want {
			if actual, err := rows.GetTopologyDegree(snap, gen, key); err != nil || actual != want {
				t.Fatalf("degree %q = %+v, err=%v; want %+v", key, actual, err, want)
			}
		}
	}
	before := map[string]TopologyDegree{a: {In: 1, Out: 2}, b: {In: 2}, c: {Out: 1}, "absent": {}}
	check(first.Snapshot, first.Generation, TopologyStats{NonemptyTails: 2, Edges: 3}, before)

	reject := errors.New("prepared operation rejected")
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		if err := rows.DeleteEdge(w, gen, ab); err != nil {
			return err
		}
		return reject
	}); err != reject {
		t.Fatal(err)
	}
	if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		check(snap, gen, TopologyStats{NonemptyTails: 2, Edges: 3}, before)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	ephemeral := EdgeKey[string]{Tail: "once", Head: a}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		return errors.Join(
			rows.DeleteEdge(w, gen, loop),
			rows.PutEdge(w, gen, loop, Edge{}),
			rows.PutEdge(w, gen, ephemeral, Edge{}),
			rows.DeleteEdge(w, gen, ephemeral),
			rows.DeleteEdge(w, gen, cb),
			rows.DeleteEdge(w, gen, cb),
			rows.PutEdge(w, gen, ba, Edge{}),
			rows.UpdateEdge(w, gen, ab, Edge{LastOrdinal: 4}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		check(snap, gen, TopologyStats{NonemptyTails: 2, Edges: 3}, map[string]TopologyDegree{
			a: {In: 2, Out: 2}, b: {In: 1, Out: 1}, c: {}, "once": {},
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	check(first.Snapshot, first.Generation, TopologyStats{NonemptyTails: 2, Edges: 3}, before)
}

func TestTopologyStatsRejectsCounterUnderflow(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	key := EdgeKey[string]{Tail: "tail", Head: "head"}
	if err := db.Update(func(gen uint64, _ *tarp.Snapshot, w *tarp.WriteBatch) error {
		if err := rows.PutEdge(w, gen, key, Edge{}); err != nil {
			return err
		}
		totals, err := rowcodec.FamilyPrefix(gen, rowcodec.TopologyFamily)
		if err != nil {
			return err
		}
		w.Put(totals, topology.EncodeCounts(1, 1))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	err = db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		return rows.DeleteEdge(w, gen, key)
	})
	if !errors.Is(err, ErrInvalidRow) {
		t.Fatalf("Delete against malformed counters returned %v", err)
	}
	if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		if _, found, err := rows.GetEdge(snap, gen, key); err != nil || !found {
			t.Fatalf("Edge after rejected write: found=%t, err=%v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
