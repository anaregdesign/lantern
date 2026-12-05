package graphstore

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestCompareSnapshotEdgeReset(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	key := EdgeKey[string]{Tail: "a", Head: "b"}
	previous := Source{HLC: hlc.Timestamp{WallNs: 4}, Weight: 7}
	next := Source{HLC: hlc.Timestamp{WallNs: 5}, Weight: -13}
	write := func(gen uint64, w Writer, source Source) error {
		return errors.Join(
			rows.PutVertex(w, gen, "a", Vertex[string]{Value: "tail"}),
			rows.PutVertex(w, gen, "b", Vertex[string]{Value: "head"}),
			rows.PutEdge(w, gen, key, Edge{HLC: source.HLC}),
			rows.ReplaceSource(w, gen, key, SourceID{}, nil, &source),
			rows.MarkIncomingEdgeIndex(w, gen), rows.MarkSourceOrder(w, gen),
		)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		return write(gen, w, previous)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"exact", "wrong source", "live finite", "deadline equality", "elapsed deadline", "unrelated Vertex", "second Source", "missing order", "obsolete order"} {
		t.Run(mode, func(t *testing.T) {
			target, err := db.BeginGeneration()
			if err != nil {
				t.Fatal(err)
			}
			defer target.Abort()
			at := time.Unix(100, 0).UTC()
			selected := next
			switch mode {
			case "wrong source":
				selected.Weight++
			case "live finite":
				selected.Expiration = at.Add(time.Nanosecond)
			case "deadline equality":
				selected.Expiration = at
			case "elapsed deadline":
				selected.Expiration = at.Add(-time.Nanosecond)
			}
			if err := target.Apply(func(gen uint64, w Writer) error {
				return write(gen, w, selected)
			}); err != nil {
				t.Fatal(err)
			}
			if err := target.BuildTopologyStats(ctx); err != nil {
				t.Fatal(err)
			}
			if err := target.Apply(func(gen uint64, w Writer) error {
				switch mode {
				case "unrelated Vertex":
					return rows.PutVertex(w, gen, "b", Vertex[string]{Value: "another head"})
				case "second Source":
					return rows.ReplaceSource(w, gen, key, SourceID{ContribID: [24]byte{1}}, nil, &Source{HLC: next.HLC, Weight: 3})
				case "missing order", "obsolete order":
					tuple, err := rows.sourceTupleForWriter(w, gen, key, SourceID{})
					if err != nil {
						return err
					}
					if mode == "missing order" {
						order, err := tuple.OrderKey(next.HLC)
						if err != nil {
							return err
						}
						w.Delete(order)
					} else {
						order, err := tuple.OrderKey(previous.HLC)
						if err != nil {
							return err
						}
						w.Put(order, nil)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := target.InspectBase(ctx, func(active *ReadView, staged GenerationRows) error {
				wire := selected
				if mode == "wrong source" {
					wire = next
				}
				got, matched, err := rows.CompareSnapshotEdgeReset(ctx, active.Rows(), staged, key, wire)
				if err != nil || matched != (mode == "exact") || matched && !got.Equal(previous) {
					t.Fatalf("certified previous Reset = %+v/%t/%v", got, matched, err)
				}
				if mode != "wrong source" {
					counts, reset, matched, err := rows.CompareGraphSourceAppendsAndResets(ctx, staged, active.Rows(), at)
					if err != nil || matched != (mode == "exact" || mode == "live finite") || (reset != nil) != matched || len(counts) != 0 {
						t.Fatalf("discovered Reset = %v/%t/%v (Source counts %v)", reset, matched, err, counts)
					}
					if reset != nil {
						old, after, found := reset.Sources(key)
						if reset.Count() != 1 || !found || !old.Equal(previous) || !after.Equal(selected) {
							t.Fatalf("discovered different Reset: %v %+v → %+v", key, old, after)
						}
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCompareGraphSourceAppendsAndResets(t *testing.T) {
	ctx := t.Context()
	at := time.Unix(100, 0).UTC()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	first, second := EdgeKey[string]{Tail: "a", Head: "b"}, EdgeKey[string]{Tail: "b", Head: "a"}
	prior := Source{HLC: hlc.Timestamp{WallNs: 4}, Weight: 7}
	selected := Source{HLC: hlc.Timestamp{WallNs: 5}, Weight: -13}
	writeEdge := func(gen uint64, w Writer, key EdgeKey[string], source Source) error {
		return errors.Join(rows.PutEdge(w, gen, key, Edge{HLC: source.HLC}), rows.ReplaceSource(w, gen, key, SourceID{}, nil, &source))
	}
	writeGraph := func(gen uint64, w Writer, a, b Source) error {
		return errors.Join(rows.PutVertex(w, gen, "a", Vertex[string]{Value: "a"}), rows.PutVertex(w, gen, "b", Vertex[string]{Value: "b"}),
			writeEdge(gen, w, first, a), writeEdge(gen, w, second, b), rows.MarkIncomingEdgeIndex(w, gen), rows.MarkSourceOrder(w, gen))
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error { return writeGraph(gen, w, prior, prior) }); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, shape    string
		prior          bool
		append         bool
		unchanged      bool
		appendDeadline time.Time
		wantError      error
	}{
		{name: "equal", shape: "equal", prior: true},
		{name: "append only", shape: "append", prior: true, append: true},
		{name: "two exact Resets", shape: "reset"},
		{name: "Reset and finite append on another bucket", shape: "mixed", append: true, unchanged: true, appendDeadline: at.Add(time.Minute)},
		{name: "Reset and another append elapsed at equality", append: true, unchanged: true, appendDeadline: at},
		{name: "finite second Reset", shape: "reset"},
		{name: "second Reset with extra Source", append: true},
		{name: "missing second order"},
		{name: "noncanonical second order", wantError: ErrInvalidRow},
		{name: "obsolete second order"},
		{name: "unrelated retained Vertex D4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, err := db.BeginGeneration()
			if err != nil {
				t.Fatal(err)
			}
			defer target.Abort()
			a, b := selected, selected
			if tc.prior {
				a, b = prior, prior
			}
			if tc.unchanged {
				b = prior
			}
			if tc.name == "finite second Reset" {
				b.Expiration = at.Add(time.Minute)
			}
			if err := target.Apply(func(gen uint64, w Writer) error {
				if err := writeGraph(gen, w, a, b); err != nil {
					return err
				}
				if tc.append {
					extra := Source{HLC: hlc.Timestamp{WallNs: 6}, Weight: 1, Expiration: tc.appendDeadline}
					return rows.ReplaceSource(w, gen, second, SourceID{ContribID: [24]byte{1}}, nil, &extra)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := target.BuildTopologyStats(ctx); err != nil {
				t.Fatal(err)
			}
			if err := target.Apply(func(gen uint64, w Writer) error {
				switch tc.name {
				case "missing second order", "noncanonical second order", "obsolete second order":
					want := selected
					if tc.name == "obsolete second order" {
						want = prior
					}
					tuple, err := rows.sourceTupleForWriter(w, gen, second, SourceID{})
					if err != nil {
						return err
					}
					order, err := tuple.OrderKey(want.HLC)
					if err != nil {
						return err
					}
					switch tc.name {
					case "missing second order":
						w.Delete(order)
					case "noncanonical second order":
						w.Put(order, []byte{1})
					case "obsolete second order":
						w.Put(order, nil)
					}
				case "unrelated retained Vertex D4":
					return rows.PutFloor(w, gen, FloorKey[string]{Kind: VertexTombstone, Key: "other"}, Floor{HLC: selected.HLC, Expiration: at.Add(time.Minute)})
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := target.InspectBase(ctx, func(active *ReadView, staged GenerationRows) error {
				counts, resets, matched, err := rows.CompareGraphSourceAppendsAndResets(ctx, staged, active.Rows(), at)
				wantResets, wantAppends := tc.shape == "reset" || tc.shape == "mixed", tc.shape == "append" || tc.shape == "mixed"
				if !errors.Is(err, tc.wantError) || matched != (tc.shape != "") || (resets != nil) != wantResets || (len(counts) != 0) != wantAppends {
					t.Fatalf("Graph comparison = %v/%v/%t/%v, want %q", counts, resets, matched, err, tc.shape)
				}
				if wantAppends && (len(counts) != 1 || counts[second] != 1) {
					t.Fatalf("append counts = %v", counts)
				}
				if resets != nil {
					keys := []EdgeKey[string]{first}
					if tc.shape == "reset" {
						keys = append(keys, second)
					}
					if resets.Count() != len(keys) {
						t.Fatalf("Reset count = %d", resets.Count())
					}
					for _, key := range keys {
						before, after, found := resets.Sources(key)
						want := a
						if key == second {
							want = b
						}
						if !found || !before.Equal(prior) || !after.Equal(want) {
							t.Fatalf("Reset for %+v = %+v → %+v/%t", key, before, after, found)
						}
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCompareGraphResetSetLimits(t *testing.T) {
	for _, mode := range []string{"count", "encoded bytes", "mixed count", "mixed encoded bytes"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			at := time.Unix(100, 0).UTC()
			db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
			if err != nil {
				t.Fatal(err)
			}
			prior := Source{HLC: hlc.Timestamp{WallNs: 4}, Weight: 7}
			selected := Source{HLC: hlc.Timestamp{WallNs: 5}, Weight: -13}
			mixed := strings.HasPrefix(mode, "mixed")
			tail, limit := "a", MaxSnapshotSourceAppends
			if strings.HasSuffix(mode, "encoded bytes") {
				tail = strings.Repeat("a", 64<<10)
				raw, err := rows.snapshotResetRecords(1, EdgeKey[string]{Tail: tail, Head: "b-0000"}, prior)
				if err != nil {
					t.Fatal(err)
				}
				limit = MaxSnapshotSourceAppendKeyBytes / (2 * raw.keyBytes())
				if mixed {
					primary, err := rows.sourceKey(1, rowcodec.SourceFamily, EdgeKey[string]{Tail: tail, Head: "b-0001"}, SourceID{ContribID: [24]byte{1}})
					if err != nil {
						t.Fatal(err)
					}
					limit = 1 + (MaxSnapshotSourceAppendKeyBytes-2*raw.keyBytes())/snapshotSourceAppendPairBytes(len(primary))
				}
			}
			write := func(gen uint64, w Writer, replacements int) error {
				buckets := limit + 1
				if mixed {
					buckets = 2
				}
				for i := range buckets {
					key := EdgeKey[string]{Tail: tail, Head: fmt.Sprintf("b-%04d", i)}
					source := prior
					if i < replacements && (!mixed || i == 0) {
						source = selected
					}
					if err := errors.Join(rows.PutEdge(w, gen, key, Edge{HLC: source.HLC}),
						rows.ReplaceSource(w, gen, key, SourceID{}, nil, &source)); err != nil {
						return err
					}
				}
				if mixed {
					key := EdgeKey[string]{Tail: tail, Head: "b-0001"}
					for i := range replacements - 1 {
						var id SourceID
						binary.BigEndian.PutUint64(id.ContribID[:8], uint64(i+1))
						if err := rows.ReplaceSource(w, gen, key, id, nil, &selected); err != nil {
							return err
						}
					}
				}
				return nil
			}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error { return write(gen, w, 0) }); err != nil {
				t.Fatal(err)
			}
			for _, count := range []int{limit, limit + 1} {
				func() {
					target, err := db.BeginGeneration()
					if err != nil {
						t.Fatal(err)
					}
					defer target.Abort()
					if err := target.Apply(func(gen uint64, w Writer) error { return write(gen, w, count) }); err != nil {
						t.Fatal(err)
					}
					if err := target.InspectBase(ctx, func(active *ReadView, staged GenerationRows) error {
						counts, resets, matched, err := rows.CompareGraphSourceAppendsAndResets(ctx, staged, active.Rows(), at)
						wantResets, wantAppends := count, 0
						if mixed {
							wantResets, wantAppends = 1, count-1
						}
						if err != nil || matched != (count == limit) || (!matched && (resets != nil || len(counts) != 0)) ||
							(matched && (resets == nil || resets.Count() != wantResets || counts[EdgeKey[string]{Tail: tail, Head: "b-0001"}] != wantAppends)) {
							t.Fatalf("Reset limit %d, %d replacements: match=%t proof=%v err=%v", limit, count, matched, resets != nil, err)
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}()
			}
		})
	}
}
