package graphstore

import (
	"encoding/binary"
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/graphstore/internal/topology"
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
	mixedA := EdgeKey[string]{Tail: "b", Head: "a"}
	mixedB := EdgeKey[string]{Tail: "b", Head: "c"}
	longKey := EdgeKey[string]{Tail: strings.Repeat("z", 64<<10), Head: "b"}
	prefix, err := rows.edgeKey(1, rowcodec.SourceFamily, longKey)
	if err != nil {
		t.Fatal(err)
	}
	byteBoundCount := MaxSnapshotSourceAppendKeyBytes / snapshotSourceAppendPairBytes(len(prefix)+rowcodec.SourceIdentitySize)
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
		mixed        bool
		vertexEdit   bool
		mixedEdits   bool
		sourceCount  int
		change       func(uint64, Writer) error
		match        bool
	}{
		{name: "existing tail", key: added, match: true},
		{name: "first outgoing Edge", key: mixedA, match: true},
		{name: "shared tail and an existing Source append", key: mixedA, mixed: true, match: true},
		{name: "canonical float32 fold", key: added, cancellation: true, match: true},
		{name: "bounded Sources", key: added, sourceCount: MaxSnapshotSourceAppends, match: true},
		{name: "Source count exceeded", key: added, sourceCount: MaxSnapshotSourceAppends + 1},
		{name: "isolated Vertex and existing Source append", key: mixedA, mixed: true, vertexEdit: true, mixedEdits: true},
		{name: "shared count bound", key: added, vertexEdit: true, mixedEdits: true, sourceCount: MaxSnapshotSourceAppends - 1},
		{name: "shared count exceeded", key: added, vertexEdit: true, sourceCount: MaxSnapshotSourceAppends},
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
			tuple, err := rows.sourceTuple(gen, rowcodec.SourceFamily, added, id)
			if err != nil {
				return err
			}
			key, err := tuple.OrderKey(source.HLC)
			if err == nil {
				w.Delete(key)
			}
			return err
		}},
		{name: "forged degree", key: added, change: func(gen uint64, w Writer) error {
			key, err := rows.vertexKey(gen, rowcodec.TopologyFamily, added.Tail)
			if err == nil {
				w.Put(key, topology.EncodeCounts(0, 1))
			}
			return err
		}},
		{name: "forged totals", key: added, change: func(gen uint64, w Writer) error {
			key, err := rowcodec.FamilyPrefix(gen, rowcodec.TopologyFamily)
			if err == nil {
				w.Put(key, topology.EncodeCounts(2, 2))
			}
			return err
		}},
		{name: "mixed edits missing incoming key", key: added, vertexEdit: true, change: func(gen uint64, w Writer) error {
			_, key, err := rows.edgeKeys(gen, added)
			if err == nil {
				w.Delete(key)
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
				if tc.vertexEdit {
					if err := rows.PutVertex(w, gen, "isolated", Vertex[string]{Value: "inserted", Expiration: at.Add(time.Hour)}); err != nil {
						return err
					}
				}
				for id, row := range exact {
					if err := rows.ReplaceSource(w, gen, tc.key, SourceID{ContribID: id}, nil, &row); err != nil {
						return err
					}
				}
				if tc.mixed {
					return errors.Join(
						rows.PutEdge(w, gen, mixedB, Edge{}),
						rows.ReplaceSource(w, gen, mixedB, id, nil, &source),
						rows.ReplaceSource(w, gen, existing, SourceID{ContribID: [24]byte{9}}, nil, &source),
					)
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
			var selectorPlan *SnapshotEdgeInsertions[string]
			if err := target.InspectBase(ctx, func(active *ReadView, staged GenerationRows) error {
				plan, err := rows.CompareSnapshotEdgeInsertions(ctx, active.Rows(), staged, at)
				if err != nil || (plan != nil) != tc.match {
					t.Fatalf("insertion proof = %v/%v, want admitted %t", plan, err, tc.match)
				}
				edits, err := rows.CompareSnapshotGraphEdits(ctx, active.Rows(), staged, at)
				if want := tc.match || tc.mixedEdits; err != nil || (edits != nil) != want {
					t.Fatalf("combined Graph proof = %v/%v, want admitted %t", edits, err, want)
				}
				if tc.mixedEdits && (edits.Insertions == nil || edits.Vertices == nil || edits.Resets != nil ||
					len(edits.Vertices.insertions) != 1 || edits.Vertices.insertions[0].Key != "isolated") {
					t.Fatalf("combined Graph proof lost its isolated Vertex or Edge preimage: %+v", edits)
				}
				if tc.mixedEdits && tc.mixed {
					selectorPlan = edits.Insertions
					if err := rows.VerifySnapshotInsertedSources(ctx, staged.snapshot, staged.ID(), selectorPlan); err != nil {
						t.Fatalf("exact staged additions failed recheck: %v", err)
					}
				}
				if plan != nil {
					want := map[EdgeKey[string]]bool{tc.key: true}
					wantCount := len(exact)
					if tc.mixed {
						want[mixedB] = true
						wantCount += 2
					}
					seen := 0
					for key, fold := range plan.Buckets() {
						seen++
						if !want[key] || fold.Count != len(exact) || fold.Weight != wantWeight || !fold.Earliest.IsZero() {
							t.Fatalf("insertion descriptor = %+v/%+v", key, fold)
						}
					}
					if seen != len(want) {
						t.Fatalf("new buckets = %d, want %d", seen, len(want))
					}
					appends := plan.ExistingSourceAppends()
					if tc.mixed && (len(appends) != 1 || appends[existing] != 1) || !tc.mixed && len(appends) != 0 {
						t.Fatalf("existing Source appends = %v", appends)
					}
					matchSources := func(rows map[[24]byte]Source) bool {
						return plan.MatchesSources(want, wantCount-len(exact)+len(rows), func(key EdgeKey[string], id [24]byte) (Source, bool) {
							switch key {
							case tc.key:
								row, ok := rows[id]
								return row, ok
							case mixedB:
								return source, tc.mixed && id == [24]byte{1}
							case existing:
								return source, tc.mixed && id == [24]byte{9}
							default:
								return Source{}, false
							}
						})
					}
					if !matchSources(exact) {
						t.Fatal("canonical Sources did not match their provenance")
					}
					other := maps.Clone(exact)
					for id, row := range exact {
						row.HLC.Logical++
						other[id] = row
						if matchSources(other) {
							t.Fatal("different Source HLC matched protected provenance")
						}
						delete(other, id)
						if matchSources(other) {
							t.Fatal("partial Source set matched protected provenance")
						}
						break
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if selectorPlan == nil {
				return
			}
			appendID := SourceID{ContribID: [24]byte{9}}
			verifyRefusal := func() {
				t.Helper()
				if err := target.Publish(ctx, func(_, staged uint64, snap *tarp.Snapshot) error {
					return rows.VerifySnapshotInsertedSources(ctx, snap, staged, selectorPlan)
				}); !errors.Is(err, ErrGenerationChanged) {
					t.Fatalf("selector admitted a changed Source: %v", err)
				}
			}
			if err := target.Apply(func(gen uint64, w Writer) error {
				changed := source
				changed.Weight++
				return rows.PutSource(w, gen, existing, appendID, changed)
			}); err != nil {
				t.Fatal(err)
			}
			verifyRefusal()
			if err := target.Apply(func(gen uint64, w Writer) error {
				tuple, err := rows.sourceTuple(gen, rowcodec.SourceFamily, existing, appendID)
				if err != nil {
					return err
				}
				order, err := tuple.OrderKey(source.HLC)
				if err != nil {
					return err
				}
				w.Delete(order)
				return rows.PutSource(w, gen, existing, appendID, source)
			}); err != nil {
				t.Fatal(err)
			}
			verifyRefusal()
		})
	}
}
