package graphstore

import (
	"encoding/binary"
	"errors"
	"maps"
	"strings"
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
	longKey := EdgeKey[string]{Tail: strings.Repeat("z", 64<<10), Head: "b"}
	prefix, err := rows.edgeKey(1, sourceFamily, longKey)
	if err != nil {
		t.Fatal(err)
	}
	byteBoundCount := MaxSnapshotSourceAppendKeyBytes / snapshotSourceAppendPairBytes(len(prefix)+sourceIdentitySize)
	id := SourceID{ContribID: [24]byte{1}}
	source := Source{Weight: 7, HLC: hlc.Timestamp{WallNs: 3}}
	seed := func(gen uint64, w Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, "a", Vertex[string]{Value: "a"}),
			rows.PutVertex(w, gen, "b", Vertex[string]{Value: "b"}),
			rows.PutVertex(w, gen, "c", Vertex[string]{Value: "c"}),
			rows.PutVertex(w, gen, longKey.Tail, Vertex[string]{Value: "long key"}),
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
		name         string
		key          EdgeKey[string]
		source       *Source
		cancellation bool
		sourceCount  int
		change       func(uint64, Writer) error
		match        bool
	}{
		{name: "existing tail", key: added, match: true},
		{name: "first outgoing Edge", key: EdgeKey[string]{Tail: "b", Head: "a"}, match: true},
		{name: "canonical float32 fold", key: added, cancellation: true, match: true},
		{name: "bounded Sources", key: added, sourceCount: MaxSnapshotSourceAppends, match: true},
		{name: "Source count exceeded", key: added, sourceCount: MaxSnapshotSourceAppends + 1},
		{name: "bounded encoded Source keys", key: longKey, sourceCount: byteBoundCount, match: true},
		{name: "encoded Source keys exceeded", key: longKey, sourceCount: byteBoundCount + 1},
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
		{name: "second new bucket", key: added, change: func(gen uint64, w Writer) error {
			return rows.PutEdge(w, gen, EdgeKey[string]{Tail: "b", Head: "c"}, Edge{})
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
			exact := map[[24]byte]Source{id.ContribID: selected}
			wantWeight := selected.Weight
			if tc.cancellation {
				// ID order loses the small value. Canonical HLC order keeps it.
				exact[id.ContribID] = Source{Weight: 1, HLC: hlc.Timestamp{WallNs: 6}}
				exact[[24]byte{2}] = Source{Weight: 1 << 30, HLC: hlc.Timestamp{WallNs: 4}}
				exact[[24]byte{3}] = Source{Weight: -(1 << 30), HLC: hlc.Timestamp{WallNs: 5}}
				wantWeight = 1
			}
			if tc.sourceCount != 0 {
				clear(exact)
				for n := range tc.sourceCount {
					var id [24]byte
					binary.BigEndian.PutUint64(id[16:], uint64(n+1))
					exact[id] = source
				}
				wantWeight = float32(tc.sourceCount) * source.Weight
			}
			if err := target.Apply(func(gen uint64, w Writer) error {
				if err := errors.Join(seed(gen, w), rows.PutEdge(w, gen, tc.key, Edge{})); err != nil {
					return err
				}
				for id, row := range exact {
					if err := rows.ReplaceSource(w, gen, tc.key, SourceID{ContribID: id}, nil, &row); err != nil {
						return err
					}
				}
				return nil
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
					key, fold := plan.Descriptor()
					if key != tc.key || fold.Count != len(exact) || fold.Weight != wantWeight ||
						!fold.Earliest.IsZero() {
						t.Fatalf("insertion descriptor = %+v/%+v", key, fold)
					}
					if !plan.MatchesSources(tc.key, exact) {
						t.Fatal("canonical Sources did not match their provenance")
					}
					other := maps.Clone(exact)
					for id, row := range exact {
						row.HLC.Logical++
						other[id] = row
						if plan.MatchesSources(tc.key, other) {
							t.Fatal("different Source HLC matched protected provenance")
						}
						delete(other, id)
						if plan.MatchesSources(tc.key, other) {
							t.Fatal("partial Source set matched protected provenance")
						}
						break
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
