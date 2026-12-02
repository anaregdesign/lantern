package graphstore

import (
	"errors"
	"testing"
	"time"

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
	for _, mode := range []string{"exact", "wrong source", "finite", "unrelated Vertex", "second Source", "missing order", "obsolete order"} {
		t.Run(mode, func(t *testing.T) {
			target, err := db.BeginGeneration()
			if err != nil {
				t.Fatal(err)
			}
			defer target.Abort()
			selected := next
			switch mode {
			case "wrong source":
				selected.Weight++
			case "finite":
				selected.Expiration = time.Unix(10_000, 0).UTC()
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
					tuple, err := rows.sourceTuple(gen, sourceFamily, key, SourceID{})
					if err != nil {
						return err
					}
					if mode == "missing order" {
						order, err := tuple.orderKey(next.HLC)
						if err != nil {
							return err
						}
						w.Delete(order)
					} else {
						order, err := tuple.orderKey(previous.HLC)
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
				got, matched, err := rows.CompareSnapshotEdgeReset(ctx, active.Rows(), staged, key, next)
				if err != nil || matched != (mode == "exact") || matched && !got.Equal(previous) {
					t.Fatalf("certified previous Reset = %+v/%t/%v", got, matched, err)
				}
				if mode != "wrong source" {
					counts, reset, matched, err := rows.CompareGraphSourceAppendsOrReset(ctx, staged, active.Rows(), time.Unix(100, 0))
					if err != nil || matched != (mode == "exact") || (reset != nil) != matched || len(counts) != 0 {
						t.Fatalf("discovered Reset = %v/%t/%v (Source counts %v)", reset, matched, err, counts)
					}
					if reset != nil {
						edge, old, selected := reset.Sources()
						if edge != key || !old.Equal(previous) || !selected.Equal(next) {
							t.Fatalf("discovered different Reset: %v %+v → %+v", edge, old, selected)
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
