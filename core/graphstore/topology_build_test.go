package graphstore

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/graphstore/internal/topology"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestTopologyBuildCertifiesExistingCutAndClearsPartialRows(t *testing.T) {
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
	const a, b, prefix = "", "a\x00", "a"
	c := "東" + strings.Repeat("w", 1<<20)
	if err := db.Update(func(gen uint64, _ *tarp.Snapshot, w *tarp.WriteBatch) error {
		stale, err := topology.Key(gen, "stale")
		if err != nil {
			return err
		}
		w.Put(stale, topology.EncodeCounts(2, 4))
		return errors.Join(
			rows.PutEdge(w, gen, EdgeKey[string]{Tail: a, Head: b}, Edge{}),
			rows.PutEdge(w, gen, EdgeKey[string]{Tail: b, Head: prefix}, Edge{}),
			rows.PutEdge(w, gen, EdgeKey[string]{Tail: c, Head: c}, Edge{}),
			rows.PutEdge(w, gen, EdgeKey[string]{Tail: c, Head: b}, Edge{}),
			rows.MarkIncomingEdgeIndex(w, gen),
		)
	}); err != nil {
		t.Fatal(err)
	}
	before, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer before.Close()
	cancelled, cancel := context.WithCancel(ctx)
	defer cancel()
	var wideApplied bool
	err = func() error {
		db.mu.Lock()
		defer db.mu.Unlock()
		return buildTopologyStats(cancelled, before.Snapshot, before.Generation, func(w *generationWriter) error {
			if err := db.apply(&w.batch); err != nil {
				return err
			}
			if w.bytes > 1<<20 {
				wideApplied = w.batch.Len() == 1
				cancel()
			}
			return nil
		})
	}()
	if !errors.Is(err, context.Canceled) || !wideApplied {
		t.Fatalf("interrupted build after the wide row: applied=%t, err=%v", wideApplied, err)
	}
	if err := db.WithReadView(func(partial *ReadView) error {
		if partial.Generation != before.Generation || partial.Revision != before.Revision {
			t.Fatal("partial projection changed the application cut")
		}
		if ready, err := rows.HasTopologyStats(partial.Snapshot, partial.Generation); ready || err != nil {
			t.Fatalf("partial projection certification = %t, %v", ready, err)
		}
		if partial.Snapshot.Sequence() <= before.Snapshot.Sequence() {
			t.Fatal("interruption did not leave a physically newer working cut")
		}
		if degree, err := rows.GetTopologyDegree(partial.Snapshot, partial.Generation, c); err != nil || degree != (TopologyDegree{In: 1, Out: 2}) {
			t.Fatalf("wide working degree after interruption = %+v, err=%v", degree, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	after, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer after.Close()
	if before.Generation != after.Generation || before.Revision != after.Revision {
		t.Fatalf("changed application cut: %d/%d -> %d/%d", before.Generation, before.Revision, after.Generation, after.Revision)
	}
	if ready, err := rows.HasTopologyStats(before.Snapshot, before.Generation); ready || err != nil {
		t.Fatalf("previous cut certification = %t, %v", ready, err)
	}
	for key, expected := range map[string]TopologyDegree{c: {}, "stale": {In: 2, Out: 4}} {
		if actual, err := rows.GetTopologyDegree(before.Snapshot, before.Generation, key); err != nil || actual != expected {
			t.Fatalf("old pinned degree of %q (key width %d) = %+v, err=%v; want %+v", key[:min(len(key), 8)], len(key), actual, err, expected)
		}
	}
	if stats, err := after.Rows().VerifyTopology(ctx); err != nil || stats != (TopologyStats{NonemptyTails: 3, Edges: 4}) {
		t.Fatalf("verified stats = %+v, err=%v", stats, err)
	}
	for key, expected := range map[string]TopologyDegree{a: {Out: 1}, prefix: {In: 1}, b: {In: 2, Out: 1}, c: {In: 1, Out: 2}, "stale": {}} {
		if actual, err := rows.GetTopologyDegree(after.Snapshot, after.Generation, key); err != nil || actual != expected {
			t.Fatalf("degree of %q (key width %d) = %+v, err=%v; want %+v", key[:min(len(key), 8)], len(key), actual, err, expected)
		}
	}
	if err := db.EnsureTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	repeated, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer repeated.Close()
	if repeated.Snapshot.Sequence() != after.Snapshot.Sequence() {
		t.Fatal("a repeated build wrote new rows")
	}
}

func TestTopologyBuildRejectsUnequalProjectionCount(t *testing.T) {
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
		primary, err := rows.edgeKey(gen, rowcodec.EdgeFamily, key)
		if err != nil {
			return err
		}
		w.Put(primary, encodeEdge(Edge{}))
		return rows.MarkIncomingEdgeIndex(w, gen)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTopologyStats(ctx); !errors.Is(err, ErrInvalidRow) {
		t.Fatalf("mismatched projections returned %v", err)
	}
	if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		if ready, err := rows.HasTopologyStats(snap, gen); ready || err != nil {
			t.Fatalf("incorrectly certified topology: %t, %v", ready, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
