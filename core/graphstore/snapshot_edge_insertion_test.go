package graphstore

import (
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestCompareSnapshotEdgeInsertion(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Unix(100, 0).UTC()
	existing := EdgeKey[string]{Tail: "a", Head: "c"}
	added := EdgeKey[string]{Tail: "a", Head: "b"}
	marked := EdgeKey[string]{Tail: "c", Head: "b"}
	id := SourceID{ContribID: [24]byte{1}}
	source := Source{Weight: 7, HLC: hlc.Timestamp{WallNs: 3}}
	seed := func(gen uint64, w Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, "a", Vertex[string]{Value: "a"}),
			rows.PutVertex(w, gen, "b", Vertex[string]{Value: "b"}),
			rows.PutVertex(w, gen, "c", Vertex[string]{Value: "c"}),
			rows.PutVertex(w, gen, "finite", Vertex[string]{Value: "finite", Expiration: at.Add(time.Hour)}),
			rows.PutEdge(w, gen, existing, Edge{}),
			rows.ReplaceSource(w, gen, existing, id, nil, &source),
			rows.PutFloor(w, gen, FloorKey[string]{Kind: EdgeTombstone, Tail: marked.Tail, Head: marked.Head},
				Floor{HLC: source.HLC, Expiration: at.Add(time.Hour)}),
			rows.MarkIncomingEdgeIndex(w, gen), rows.MarkSourceOrder(w, gen),
		)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error { return seed(gen, w) }); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		key    EdgeKey[string]
		source *Source
		change func(uint64, Writer) error
		match  bool
	}{
		{name: "existing tail", key: added, match: true},
		{name: "first outgoing Edge", key: EdgeKey[string]{Tail: "b", Head: "a"}, match: true},
		{name: "finite endpoint", key: EdgeKey[string]{Tail: "a", Head: "finite"}},
		{name: "self-loop", key: EdgeKey[string]{Tail: "a", Head: "a"}},
		{name: "Edge tombstone", key: marked},
		{name: "zero weight", key: added, source: &Source{HLC: source.HLC}},
		{name: "finite Source", key: added, source: &Source{Weight: 7, HLC: source.HLC, Expiration: at.Add(time.Hour)}},
		{name: "missing incoming key", key: added, change: func(gen uint64, w Writer) error {
			_, key, err := rows.edgeKeys(gen, added)
			if err == nil {
				w.Delete(key)
			}
			return err
		}},
		{name: "missing Source-order key", key: added, change: func(gen uint64, w Writer) error {
			tuple, err := rows.sourceTuple(gen, sourceFamily, added, id)
			if err != nil {
				return err
			}
			key, err := tuple.orderKey(source.HLC)
			if err == nil {
				w.Delete(key)
			}
			return err
		}},
		{name: "forged degree", key: added, change: func(gen uint64, w Writer) error {
			key, err := rows.vertexKey(gen, topologyFamily, added.Tail)
			if err == nil {
				w.Put(key, encodeTopologyCounts(0, 1))
			}
			return err
		}},
		{name: "forged totals", key: added, change: func(gen uint64, w Writer) error {
			key, err := familyPrefix(gen, topologyFamily)
			if err == nil {
				w.Put(key, encodeTopologyCounts(2, 2))
			}
			return err
		}},
		{name: "unrelated Vertex difference", key: added, change: func(gen uint64, w Writer) error {
			return rows.PutVertex(w, gen, "c", Vertex[string]{Value: "changed"})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, err := db.BeginGeneration()
			if err != nil {
				t.Fatal(err)
			}
			defer target.Abort()
			selected := source
			if tc.source != nil {
				selected = *tc.source
			}
			if err := target.Apply(func(gen uint64, w Writer) error {
				return errors.Join(seed(gen, w), rows.PutEdge(w, gen, tc.key, Edge{}),
					rows.ReplaceSource(w, gen, tc.key, id, nil, &selected))
			}); err != nil {
				t.Fatal(err)
			}
			if err := target.BuildTopologyStats(ctx); err != nil {
				t.Fatal(err)
			}
			if tc.change != nil {
				if err := target.Apply(tc.change); err != nil {
					t.Fatal(err)
				}
			}
			if err := target.InspectBase(ctx, func(active *ReadView, staged GenerationRows) error {
				plan, err := rows.CompareSnapshotEdgeInsertion(ctx, active.Rows(), staged, at)
				if err != nil || (plan != nil) != tc.match {
					t.Fatalf("insertion proof = %v/%v, want admitted %t", plan, err, tc.match)
				}
				if plan != nil {
					key, gotID, fold := plan.Descriptor()
					if key != tc.key || gotID != id || fold.Count != 1 || fold.Weight != source.Weight ||
						!fold.Earliest.IsZero() {
						t.Fatalf("insertion descriptor = %+v/%+v/%+v", key, gotID, fold)
					}
					exact := SourceEntry{ID: id, Source: source}
					if !plan.MatchesSource(tc.key, exact) {
						t.Fatal("canonical Source did not match its provenance")
					}
					other := exact
					other.Source.HLC.Logical++
					if plan.MatchesSource(tc.key, other) {
						t.Fatal("different Source HLC matched protected provenance")
					}
					other = exact
					other.ID.ContribID[0]++
					if plan.MatchesSource(tc.key, other) {
						t.Fatal("different Source ID matched protected provenance")
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
