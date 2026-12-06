package graphstore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestCompareGraphVertexReplacementShape(t *testing.T) {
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
	rows, err := NewValidatedRows(tarp.StringCodec{}, tarp.StringCodec{}, func(_ string, v string, _ time.Time) error {
		if v == "malformed" {
			return errors.New("invalid application payload")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Unix(10, 0).UTC()
	newClock := hlc.Timestamp{WallNs: 3}
	deadline := at.Add(time.Minute)
	edge := EdgeKey[string]{Tail: "a\x00", Head: "b"}
	const isolated = "ab-isolated"
	dangling := EdgeKey[string]{Tail: "dangling\x00tail", Head: "dangling-head"}
	id := SourceID{ContribID: [24]byte{1}}
	cut := FloorKey[string]{Kind: VertexBarrier, Key: edge.Tail}
	seed := func(gen uint64, w Writer, v Vertex[string], permanent string, weight float32) error {
		source := Source{HLC: hlc.Timestamp{WallNs: 2}, Weight: weight}
		return errors.Join(
			rows.PutVertex(w, gen, edge.Tail, v),
			rows.PutVertex(w, gen, edge.Head, Vertex[string]{Value: permanent}),
			rows.PutVertex(w, gen, isolated, Vertex[string]{Value: "isolated", HLC: newClock}),
			rows.PutEdge(w, gen, edge, Edge{}),
			rows.ReplaceSource(w, gen, edge, id, nil, &source),
			rows.PutEdge(w, gen, dangling, Edge{}),
			rows.ReplaceSource(w, gen, dangling, id, nil, &source),
			rows.PutFloor(w, gen, cut, Floor{HLC: hlc.Timestamp{WallNs: 1}}),
			rows.PutFloor(w, gen, FloorKey[string]{Kind: VertexBarrier, Key: "with-d3"}, Floor{HLC: newClock}),
			rows.PutFloor(w, gen, FloorKey[string]{Kind: VertexTombstone, Key: "with-d4"}, Floor{HLC: newClock, Expiration: deadline}),
			rows.MarkIncomingEdgeIndex(w, gen), rows.MarkSourceOrder(w, gen),
		)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		return seed(gen, w, Vertex[string]{Value: "old", Expiration: deadline, HLC: hlc.Timestamp{WallNs: 2}}, "zero old", 5)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	retainedDelete := Floor{HLC: hlc.Timestamp{WallNs: newClock.WallNs + 1}, Expiration: deadline}
	deleteIsolated := func(gen uint64, w Writer, f Floor) error {
		return errors.Join(rows.DeleteVertex(w, gen, isolated),
			rows.PutFloor(w, gen, FloorKey[string]{Kind: VertexTombstone, Key: isolated}, f))
	}
	for _, tc := range []struct {
		name            string
		change          func(uint64, Writer) error
		at              time.Time
		match           bool
		permanentOnly   bool
		added           int
		deadlineAfter   time.Time
		changesDeadline bool
		insertKey       string
		remove          bool
		removeFloor     Floor
		want            error
	}{
		{name: "payload and clock changes", match: true},
		{name: "permanent payload and clock changes only", match: true, permanentOnly: true, change: func(gen uint64, w Writer) error {
			return errors.Join(
				rows.PutVertex(w, gen, edge.Tail, Vertex[string]{Value: "old", Expiration: deadline, HLC: hlc.Timestamp{WallNs: 2}}),
				rows.PutVertex(w, gen, isolated, Vertex[string]{Value: "isolated", HLC: hlc.Timestamp{WallNs: 4}}),
			)
		}},
		{name: "expiration elapsed at application", at: deadline},
		{name: "renewed deadline", match: true, changesDeadline: true, deadlineAfter: deadline.Add(time.Nanosecond), change: func(gen uint64, w Writer) error {
			return rows.PutVertex(w, gen, edge.Tail, Vertex[string]{Value: "new", Expiration: deadline.Add(time.Nanosecond), HLC: newClock})
		}},
		{name: "previous deadline elapsed at sample", at: deadline, change: func(gen uint64, w Writer) error {
			return rows.PutVertex(w, gen, edge.Tail, Vertex[string]{Value: "new", Expiration: deadline.Add(time.Minute), HLC: newClock})
		}},
		{name: "replacement deadline elapsed at sample", change: func(gen uint64, w Writer) error {
			return rows.PutVertex(w, gen, edge.Tail, Vertex[string]{Value: "new", Expiration: at, HLC: newClock})
		}},
		{name: "permanent replacement deadline", match: true, changesDeadline: true, change: func(gen uint64, w Writer) error {
			return rows.PutVertex(w, gen, edge.Tail, Vertex[string]{Value: "new", HLC: newClock})
		}},
		{name: "clock membership changed", change: func(gen uint64, w Writer) error {
			return rows.PutVertex(w, gen, edge.Tail, Vertex[string]{Value: "new", Expiration: deadline})
		}},
		{name: "isolated extra Vertex before active keys", match: true, insertKey: "a", change: func(gen uint64, w Writer) error {
			return rows.PutVertex(w, gen, "a", Vertex[string]{Value: "extra", Expiration: deadline, HLC: newClock})
		}},
		{name: "isolated extra Vertex after active keys", match: true, insertKey: "c", change: func(gen uint64, w Writer) error {
			return rows.PutVertex(w, gen, "c", Vertex[string]{Value: "extra", Expiration: deadline, HLC: newClock})
		}},
		{name: "elapsed inserted Vertex", change: func(gen uint64, w Writer) error {
			return rows.PutVertex(w, gen, "c", Vertex[string]{Value: "extra", Expiration: at, HLC: newClock})
		}},
		{name: "new live tail of dangling retained Source", change: func(gen uint64, w Writer) error {
			return rows.PutVertex(w, gen, dangling.Tail, Vertex[string]{Value: "tail", HLC: newClock})
		}},
		{name: "new live head of dangling retained Source", change: func(gen uint64, w Writer) error {
			return rows.PutVertex(w, gen, dangling.Head, Vertex[string]{Value: "head", HLC: newClock})
		}},
		{name: "new Vertex with retained D3", change: func(gen uint64, w Writer) error {
			return rows.PutVertex(w, gen, "with-d3", Vertex[string]{Value: "extra"})
		}},
		{name: "new Vertex with retained D4", change: func(gen uint64, w Writer) error {
			return rows.PutVertex(w, gen, "with-d4", Vertex[string]{Value: "extra"})
		}},
		{name: "missing vertex", change: func(gen uint64, w Writer) error {
			return rows.DeleteVertex(w, gen, edge.Head)
		}},
		{name: "isolated floor-free removal", match: true, remove: true, change: func(gen uint64, w Writer) error {
			return rows.DeleteVertex(w, gen, isolated)
		}},
		{name: "isolated removal with live D4", match: true, remove: true, removeFloor: retainedDelete, change: func(gen uint64, w Writer) error {
			return deleteIsolated(gen, w, retainedDelete)
		}},
		{name: "isolated removal with stale D4 HLC", change: func(gen uint64, w Writer) error {
			return deleteIsolated(gen, w, Floor{HLC: hlc.Timestamp{WallNs: newClock.WallNs - 1}, Expiration: deadline})
		}},
		{name: "isolated removal with elapsed D4", change: func(gen uint64, w Writer) error {
			return deleteIsolated(gen, w, Floor{HLC: retainedDelete.HLC, Expiration: at})
		}},
		{name: "unrelated D4 accompanies isolated removal", change: func(gen uint64, w Writer) error {
			return errors.Join(deleteIsolated(gen, w, retainedDelete),
				rows.PutFloor(w, gen, FloorKey[string]{Kind: VertexTombstone, Key: "unrelated"}, retainedDelete))
		}},
		{name: "changed vertex identity", change: func(gen uint64, w Writer) error {
			return errors.Join(rows.DeleteVertex(w, gen, edge.Head),
				rows.PutVertex(w, gen, "aa", Vertex[string]{Value: "zero new"}))
		}},
		{name: "changed source", change: func(gen uint64, w Writer) error {
			before := Source{HLC: hlc.Timestamp{WallNs: 2}, Weight: 5}
			after := Source{HLC: before.HLC, Weight: 6}
			return rows.ReplaceSource(w, gen, edge, id, &before, &after)
		}},
		{name: "canonical Source pair accompanies Vertex replacements", added: 1, change: func(gen uint64, w Writer) error {
			added := Source{HLC: hlc.Timestamp{WallNs: 4}, Weight: 7}
			return rows.ReplaceSource(w, gen, edge, SourceID{ContribID: [24]byte{2}}, nil, &added)
		}},
		{name: "appended Source primary with no ordered pair", change: func(gen uint64, w Writer) error {
			added := Source{HLC: hlc.Timestamp{WallNs: 4}, Weight: 7}
			return rows.PutSource(w, gen, edge, SourceID{ContribID: [24]byte{2}}, added)
		}},
		{name: "changed causal floor", change: func(gen uint64, w Writer) error {
			return rows.PutFloor(w, gen, cut, Floor{HLC: hlc.Timestamp{WallNs: 2}})
		}},
		{name: "changed projection marker", change: func(gen uint64, w Writer) error {
			key, err := rowcodec.FamilyPrefix(gen, rowcodec.TopologyFamily)
			if err == nil {
				w.Delete(key)
			}
			return err
		}},
		{name: "malformed projection", want: ErrInvalidRow, change: func(gen uint64, w Writer) error {
			key, err := rows.vertexKey(gen, rowcodec.VertexMetadataFamily, edge.Tail)
			if err == nil {
				w.Put(key, rowcodec.AppendMetadata(nil, deadline, hlc.Timestamp{WallNs: 2}))
			}
			return err
		}},
		{name: "malformed changed payload", want: ErrInvalidRow, change: func(gen uint64, w Writer) error {
			key, err := rows.vertexKey(gen, rowcodec.VertexFamily, edge.Tail)
			if err == nil {
				w.Put(key, append(rowcodec.AppendMetadata(nil, deadline, newClock), "malformed"...))
			}
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, err := db.BeginGeneration()
			if err != nil {
				t.Fatal(err)
			}
			defer target.Abort()
			if err := target.Apply(func(gen uint64, w Writer) error {
				return seed(gen, w, Vertex[string]{Value: "new", Expiration: deadline, HLC: newClock}, "zero new", 5)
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
				sample := at
				if !tc.at.IsZero() {
					sample = tc.at
				}
				replacement, err := rows.CompareGraphVertexReplacementShape(ctx, active.Rows(), staged, sample)
				if (replacement != nil) != tc.match || !errors.Is(err, tc.want) {
					t.Fatalf("replacement shape = %v/%v, want match %t/%v", replacement, err, tc.match, tc.want)
				}
				if replacement.OnlyPermanentPayloadReplacements() != tc.permanentOnly {
					t.Fatalf("permanent payload classification = %t, want %t", replacement.OnlyPermanentPayloadReplacements(), tc.permanentOnly)
				}
				if replacement != nil {
					removals := replacement.VertexRemovals()
					if (removals != nil) != tc.remove {
						t.Fatalf("unexpected removal plan: %t", removals != nil)
					}
					if removals != nil {
						got := slices.Collect(removals)
						if len(got) != 1 || got[0].Key != isolated || !got[0].Expiration.IsZero() || !got[0].Clocked || got[0].Tombstone != tc.removeFloor {
							t.Fatalf("isolated Vertex removals = %+v", got)
						}
					}
					additions := replacement.VertexInsertions()
					if (additions != nil) != (tc.insertKey != "") {
						t.Fatalf("unexpected insertion plan: %t", additions != nil)
					}
					if additions != nil {
						got := slices.Collect(additions)
						if len(got) != 1 || got[0].Key != tc.insertKey || !got[0].Expiration.Equal(deadline) || !got[0].Clocked {
							t.Fatalf("isolated Vertex insertions = %+v", got)
						}
					}
					changes := replacement.ExpirationChanges()
					if (changes != nil) != tc.changesDeadline {
						t.Fatalf("unexpected expiration change plan: %t", changes != nil)
					}
					if changes != nil {
						got := slices.Collect(changes)
						if len(got) != 1 || got[0].Key != edge.Tail || !got[0].Before.Equal(deadline) || !got[0].After.Equal(tc.deadlineAfter) {
							t.Fatalf("expiration changes = %+v", got)
						}
					}
				}
				counts, combined, err := rows.CompareGraphVertexReplacementWithSourceAppends(ctx, active.Rows(), staged, sample)
				if want := tc.match || tc.added > 0; (combined != nil) != want || !errors.Is(err, tc.want) || counts[edge] != tc.added ||
					(tc.added == 0 && counts != nil) || (tc.added > 0 && len(counts) != 1) {
					t.Fatalf("replacement and append shape = %v/%v/%v, want added %d, match %t, error %v", counts, combined, err, tc.added, want, tc.want)
				}
				if tc.match {
					canceled, cancel := context.WithCancel(ctx)
					defer cancel()
					cancellableRows := *rows
					cancellableRows.validate = func(string, string, time.Time) error {
						cancel()
						return nil
					}
					if plan, err := cancellableRows.CompareGraphVertexReplacementShape(canceled, active.Rows(), staged, at); plan != nil || !errors.Is(err, context.Canceled) {
						t.Fatalf("canceled while comparing Vertex rows = %v/%v", plan, err)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if plan, err := rows.CompareGraphVertexReplacementShape(canceled, GenerationRows{}, GenerationRows{}, at); plan != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled probe = %v/%v", plan, err)
	}
	if counts, plan, err := rows.CompareGraphVertexReplacementWithSourceAppends(ctx, GenerationRows{}, GenerationRows{}, at); counts != nil || plan != nil || err != nil {
		t.Fatalf("missing combined cut = %v/%v/%v", counts, plan, err)
	}
}

func TestCompareGraphVertexReplacementAdmitsPairsBeforeDATA(t *testing.T) {
	for _, tc := range []struct {
		name   string
		family byte
		active bool
		width  string
	}{
		{"active header", rowcodec.VertexMetadataFamily, true, "invalid Vertex header size"},
		{"hidden header", rowcodec.VertexMetadataFamily, false, "invalid Vertex header size"},
		{"active attachment", rowcodec.VertexFamily, true, "indexed Vertex attachment size"},
		{"hidden attachment", rowcodec.VertexFamily, false, "indexed Vertex attachment size"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db, rows := openGraphSealTestStore(t)
			const key = "wide\x00Vertex"
			at := time.Unix(10, 0).UTC()
			before := Vertex[string]{Value: strings.Repeat("old\x00", 256<<10), Expiration: at.Add(time.Minute)}
			after := Vertex[string]{Value: strings.Repeat("new\x00", 256<<10), Expiration: at.Add(time.Hour)}
			writeActive := func(gen uint64, _ *tarp.Snapshot, w Writer) error {
				return rows.PutVertex(w, gen, key, before)
			}
			if err := db.UpdateRows(ctx, writeActive); err != nil {
				t.Fatal(err)
			}
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			malformed := []byte(strings.Repeat("wrong indexed width ", 4096) + tc.name)
			writeMalformed := func(gen uint64, w Writer) error {
				physical, err := rows.vertexKey(gen, tc.family, key)
				if err == nil {
					w.Put(physical, malformed)
				}
				return err
			}
			if tc.active {
				if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
					return writeMalformed(gen, w)
				}); err != nil {
					t.Fatal(err)
				}
			}
			writeHidden := func(gen uint64, w Writer) error {
				return rows.PutVertex(w, gen, key, after)
			}
			begin := func() *Generation {
				t.Helper()
				g, err := db.BeginGeneration()
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(g.Abort)
				if err := g.Apply(writeHidden); err != nil {
					t.Fatal(err)
				}
				return g
			}
			target := begin()
			if !tc.active {
				if err := target.Apply(writeMalformed); err != nil {
					t.Fatal(err)
				}
			}
			compare := func() (plan *GraphVertexReplacement[string], err error) {
				err = target.InspectBase(ctx, func(active *ReadView, staged GenerationRows) error {
					var err error
					plan, err = rows.CompareGraphVertexReplacementShape(ctx, active.Rows(), staged, at)
					return err
				})
				return plan, err
			}
			revision := db.CommittedRevision()
			restore := corruptDATAValue(t, db.Directory(), malformed)
			plan, refused := compare()
			restore()
			if plan != nil || !errors.Is(refused, ErrInvalidRow) || !strings.Contains(refused.Error(), tc.width) {
				t.Fatalf("malformed pair reached DATA: plan=%v err=%v", plan, refused)
			}
			if db.CommittedRevision() != revision {
				t.Fatal("refused proof changed the selected revision")
			}
			if tc.active {
				target.Abort()
				if err := db.UpdateRows(ctx, writeActive); err != nil {
					t.Fatal(err)
				}
				target = begin()
			} else if err := target.Apply(writeHidden); err != nil {
				t.Fatal(err)
			}
			if !tc.active && tc.family == rowcodec.VertexFamily {
				if err := target.Apply(func(gen uint64, w Writer) error {
					physical, err := rows.vertexKey(gen, tc.family, key)
					if err == nil {
						wrong := append(rowcodec.AppendMetadata(nil, after.Expiration, after.HLC), after.Value...)
						wrong[len(wrong)-1] ^= 1
						w.Put(physical, wrong)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
				plan, err := compare()
				if plan != nil || !errors.Is(err, ErrInvalidRow) || !strings.Contains(err.Error(), "Vertex attachment differs from its header") {
					t.Fatalf("admitted-width pair skipped DATA verification: plan=%v err=%v", plan, err)
				}
				if err := target.Apply(writeHidden); err != nil {
					t.Fatal(err)
				}
			}
			plan, err = compare()
			if err != nil || plan == nil || plan.ChangesVertexMembership() {
				t.Fatalf("corrected proof = %v/%v", plan, err)
			}
			changes := slices.Collect(plan.ExpirationChanges())
			if len(changes) != 1 || changes[0].Key != key || !changes[0].Before.Equal(before.Expiration) ||
				!changes[0].After.Equal(after.Expiration) {
				t.Fatalf("corrected proof did not retain the exact deadline edit: %v", changes)
			}
			if got, found, err := rows.GetVertex(old.Snapshot, old.Generation, key); err != nil || !found || got != before {
				t.Fatalf("old pin lost its Vertex: found=%t err=%v", found, err)
			}
		})
	}
}

func TestCompareGraphVertexReplacementDoesNotLoadUnneededAttachments(t *testing.T) {
	for _, removing := range []bool{false, true} {
		name := "elapsed insertion before active payload"
		if removing {
			name = "owned removal before hidden payload"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			db, rows := openGraphSealTestStore(t)
			const early, late = "a\x00early", "b\x00late"
			at := time.Unix(10, 0).UTC()
			floorKey := FloorKey[string]{Kind: VertexBarrier, Key: early}
			floor := Floor{HLC: hlc.Timestamp{WallNs: 1}}
			previous := Vertex[string]{Value: strings.Repeat("active wide\x00", 128<<10)}
			selected := Vertex[string]{Value: strings.Repeat("hidden wide\x00", 128<<10)}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
				if removing {
					return errors.Join(rows.PutVertex(w, gen, early, previous), rows.PutFloor(w, gen, floorKey, floor))
				}
				return rows.PutVertex(w, gen, late, previous)
			}); err != nil {
				t.Fatal(err)
			}
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			target, err := db.BeginGeneration()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(target.Abort)
			if err := target.Apply(func(gen uint64, w Writer) error {
				if removing {
					return errors.Join(rows.PutVertex(w, gen, late, selected), rows.PutFloor(w, gen, floorKey, floor))
				}
				return errors.Join(rows.PutVertex(w, gen, late, selected), rows.PutVertex(w, gen, early, Vertex[string]{
					Value: "not live on the normalized cut", Expiration: at,
				}))
			}); err != nil {
				t.Fatal(err)
			}
			compare := func() (plan *GraphVertexReplacement[string], err error) {
				err = target.InspectBase(ctx, func(active *ReadView, staged GenerationRows) error {
					plan, err = rows.CompareGraphVertexReplacementShape(ctx, active.Rows(), staged, at)
					return err
				})
				return plan, err
			}
			unneeded := previous.Value
			if removing {
				unneeded = selected.Value
			}
			restore := corruptDATAValue(t, db.Directory(), []byte(unneeded))
			plan, err := compare()
			restore()
			if plan != nil || err != nil {
				t.Fatalf("ineligible shape fetched an unrelated attachment: plan=%v err=%v", plan, err)
			}

			if err := target.Apply(func(gen uint64, w Writer) error {
				return rows.PutVertex(w, gen, early, Vertex[string]{Value: "live"})
			}); err != nil {
				t.Fatal(err)
			}
			plan, err = compare()
			if err != nil || plan == nil || !plan.ChangesVertexMembership() {
				t.Fatalf("eligible shapes could not be retried: plan=%v err=%v", plan, err)
			}
			insertions := slices.Collect(plan.VertexInsertions())
			inserted, retained := early, late
			if removing {
				inserted, retained = late, early
			}
			if len(insertions) != 1 || insertions[0].Key != inserted || !insertions[0].Expiration.IsZero() ||
				plan.VertexRemovals() != nil || db.CommittedRevision() != old.Revision {
				t.Fatalf("retry changed the selected cut or proved the wrong edit: %v", insertions)
			}
			if got, found, err := rows.GetVertex(old.Snapshot, old.Generation, retained); err != nil || !found || got != previous {
				t.Fatalf("prior pin lost the original Vertex: found=%t err=%v", found, err)
			}
		})
	}
}

func TestCompareGraphVertexReplacementDescriptorLimit(t *testing.T) {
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
	at := time.Unix(10, 0).UTC()
	seed := func(gen uint64, w Writer, changed int) error {
		for i := range maxSnapshotVertexDescriptorChanges {
			deadline := at.Add(time.Minute)
			if i < changed {
				deadline = deadline.Add(time.Hour)
			}
			if err := rows.PutVertex(w, gen, fmt.Sprintf("v%04d", i), Vertex[string]{Expiration: deadline}); err != nil {
				return err
			}
		}
		if changed == maxSnapshotVertexDescriptorChanges+1 {
			return rows.PutVertex(w, gen, "extra", Vertex[string]{Expiration: at.Add(time.Hour)})
		}
		return nil
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		return seed(gen, w, 0)
	}); err != nil {
		t.Fatal(err)
	}
	for _, changed := range []int{maxSnapshotVertexDescriptorChanges, maxSnapshotVertexDescriptorChanges + 1} {
		t.Run(fmt.Sprint(changed), func(t *testing.T) {
			target, err := db.BeginGeneration()
			if err != nil {
				t.Fatal(err)
			}
			defer target.Abort()
			if err := target.Apply(func(gen uint64, w Writer) error { return seed(gen, w, changed) }); err != nil {
				t.Fatal(err)
			}
			if err := target.InspectBase(ctx, func(active *ReadView, staged GenerationRows) error {
				plan, err := rows.CompareGraphVertexReplacementShape(ctx, active.Rows(), staged, at)
				if (plan != nil) != (changed == maxSnapshotVertexDescriptorChanges) || err != nil {
					t.Fatalf("expiration limit at %d changes = %t/%v", changed, plan != nil, err)
				}
				if plan != nil && len(slices.Collect(plan.ExpirationChanges())) != changed {
					t.Fatal("bounded plan omitted an admitted expiration change")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCompareGraphVertexReplacementWithSourceAppendsAndResets(t *testing.T) {
	ctx := t.Context()
	at := time.Unix(100, 0).UTC()
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	key := EdgeKey[string]{Tail: "tail", Head: "head"}
	before := Source{HLC: hlc.Timestamp{WallNs: 4}, Weight: 3}
	after := Source{HLC: hlc.Timestamp{WallNs: 5}, Weight: -7, Expiration: at.Add(time.Nanosecond)}
	for _, test := range []struct {
		name                           string
		incident, overflow, staleOrder bool
	}{
		{name: "disjoint renewal and insertion"},
		{name: "incident clock-only replacement", incident: true},
		{name: "clock-only changes exceed budget", overflow: true},
		{name: "unproved obsolete source order", staleOrder: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			write := func(gen uint64, w Writer, selected bool) error {
				reset, head, isolated := before, before.HLC, Vertex[string]{Value: "previous", HLC: before.HLC}
				if selected {
					reset, isolated = after, Vertex[string]{Value: "selected", HLC: after.HLC, Expiration: at.Add(time.Minute)}
					if test.incident {
						head = after.HLC
					}
					if err := rows.PutVertex(w, gen, "added", Vertex[string]{Value: "new", HLC: after.HLC}); err != nil {
						return err
					}
				}
				if test.overflow {
					clock := before.HLC
					if selected {
						clock = after.HLC
					}
					for i := 0; i <= maxSnapshotVertexDescriptorChanges; i++ {
						if err := rows.PutVertex(w, gen, fmt.Sprintf("cold/%04d", i), Vertex[string]{Value: "same", HLC: clock}); err != nil {
							return err
						}
					}
				}
				return errors.Join(
					rows.PutVertex(w, gen, "tail", Vertex[string]{Value: "tail", HLC: before.HLC}),
					rows.PutVertex(w, gen, "head", Vertex[string]{Value: "head", HLC: head}),
					rows.PutVertex(w, gen, "isolated", isolated),
					rows.PutEdge(w, gen, key, Edge{HLC: reset.HLC}),
					rows.ReplaceSource(w, gen, key, SourceID{}, nil, &reset),
					rows.MarkIncomingEdgeIndex(w, gen), rows.MarkSourceOrder(w, gen),
				)
			}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error { return write(gen, w, false) }); err != nil {
				t.Fatal(err)
			}
			target, err := db.BeginGeneration()
			if err != nil {
				t.Fatal(err)
			}
			defer target.Abort()
			if err := target.Apply(func(gen uint64, w Writer) error {
				if err := write(gen, w, true); err != nil || !test.staleOrder {
					return err
				}
				src, err := rows.sourceTupleForWriter(w, gen, key, SourceID{})
				if err != nil {
					return err
				}
				stale, err := src.OrderKey(before.HLC)
				if err != nil {
					return err
				}
				w.Put(stale, nil)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := target.InspectBase(ctx, func(active *ReadView, staged GenerationRows) error {
				counts, vertices, resets, err := rows.CompareGraphVertexReplacementWithSourceAppendsAndResets(ctx, active.Rows(), staged, at)
				want := !test.incident && !test.overflow && !test.staleOrder
				if (vertices != nil) != want || (resets != nil) != want || len(counts) != 0 || err != nil {
					t.Fatalf("mixed proof = %+v / %+v / %v / %v, want reuse=%v", vertices, resets, counts, err, want)
				}
				if want {
					oldReset, newReset, found := resets.Sources(key)
					if !found || !oldReset.Equal(before) || !newReset.Equal(after) || len(vertices.expirations) != 1 ||
						vertices.expirations[0].Key != "isolated" || len(vertices.insertions) != 1 || vertices.insertions[0].Key != "added" {
						t.Fatalf("mixed proof changed a raw Reset or Vertex witness: %+v / %+v", vertices, resets)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCompareGraphVertexReplacementShapeWithDeadlineProjection(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		missingActiveDeadline bool
		missingStagedDeadline bool
		unrelatedD4           bool
		wantReuse             bool
		wantErr               error
	}{
		{name: "paired exact removal", wantReuse: true},
		{name: "missing active companion", missingActiveDeadline: true, wantErr: ErrInvalidRow},
		{name: "missing staged removal companion", missingStagedDeadline: true, wantErr: ErrInvalidRow},
		{name: "unrelated valid D4", unrelatedD4: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			node := hlc.NodeID{1}
			db, err := Open(ctx, t.TempDir(), node)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
			if err != nil {
				t.Fatal(err)
			}
			at := time.Unix(10, 0).UTC()
			removed := FloorKey[string]{Kind: VertexTombstone, Key: "isolated\x00"}
			unchanged := FloorKey[string]{Kind: VertexTombstone, Key: "shared"}
			before := Vertex[string]{Value: "original", Expiration: at.Add(time.Hour), HLC: hlc.Timestamp{WallNs: 1, NodeID: node}}
			floor := Floor{Expiration: at.Add(time.Minute), HLC: hlc.Timestamp{WallNs: 2, NodeID: node}}
			oldFloor := floor
			oldFloor.HLC = before.HLC
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
				return errors.Join(rows.PutVertex(w, gen, removed.Key, before), rows.PutFloor(w, gen, unchanged, oldFloor))
			}); err != nil {
				t.Fatal(err)
			}
			if err := db.EnsureVertexTombstoneDeadlines(ctx); err != nil {
				t.Fatal(err)
			}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
				return rows.PutFloor(w, gen, unchanged, floor)
			}); err != nil {
				t.Fatal(err)
			}
			if tc.missingActiveDeadline {
				primary, err := rows.floorKey(db.head.active, unchanged)
				if err != nil {
					t.Fatal(err)
				}
				companion := requireTombstoneDeadlineKey(t, vertexDeadlineIndex, db.head.active, primary, floor.Expiration)
				if err := db.raw.Delete(companion); err != nil {
					t.Fatal(err)
				}
			}
			target, err := db.BeginGeneration()
			if err != nil {
				t.Fatal(err)
			}
			defer target.Abort()
			if err := target.Apply(func(gen uint64, w Writer) error {
				if tc.unrelatedD4 {
					unrelated := FloorKey[string]{Kind: VertexTombstone, Key: "unrelated"}
					if err := rows.PutFloor(w, gen, unrelated, floor); err != nil {
						return err
					}
				}
				return errors.Join(rows.PutFloor(w, gen, unchanged, floor), rows.PutFloor(w, gen, removed, floor))
			}); err != nil {
				t.Fatal(err)
			}
			if err := target.BuildVertexTombstoneDeadlines(ctx); err != nil {
				t.Fatal(err)
			}
			if tc.missingStagedDeadline {
				if err := target.Apply(func(gen uint64, w Writer) error {
					primary, err := rows.floorKey(gen, removed)
					if err != nil {
						return err
					}
					w.Delete(requireTombstoneDeadlineKey(t, vertexDeadlineIndex, gen, primary, floor.Expiration))
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := target.InspectBase(ctx, func(active *ReadView, staged GenerationRows) error {
				for _, cut := range []struct {
					rows     GenerationRows
					revision uint64
				}{{active.Rows(), 2}, {staged, 1}} {
					if revision, err := cut.rows.VertexTombstoneRevision(ctx); err != nil || revision != cut.revision {
						t.Fatalf("D4 revision on generation %d: %d/%v, want %d", cut.rows.ID(), revision, err, cut.revision)
					}
				}
				plan, err := rows.CompareGraphVertexReplacementShape(ctx, active.Rows(), staged, at)
				if (plan != nil) != tc.wantReuse || !errors.Is(err, tc.wantErr) {
					t.Fatalf("replacement = %v/%v, want reusable=%t error=%v", plan, err, tc.wantReuse, tc.wantErr)
				}
				if plan != nil {
					want := SnapshotVertexRemoval[string]{Key: removed.Key, Expiration: before.Expiration, Clocked: true, Tombstone: floor}
					if got := slices.Collect(plan.VertexRemovals()); !slices.Equal(got, []SnapshotVertexRemoval[string]{want}) {
						t.Fatalf("removals = %+v, want %+v", got, want)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
