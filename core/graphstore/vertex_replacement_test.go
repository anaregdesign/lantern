package graphstore

import (
	"context"
	"errors"
	"testing"
	"time"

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
	id := SourceID{ContribID: [24]byte{1}}
	cut := FloorKey[string]{Kind: VertexBarrier, Key: edge.Tail}
	seed := func(gen uint64, w Writer, v Vertex[string], permanent string, weight float32) error {
		source := Source{HLC: hlc.Timestamp{WallNs: 2}, Weight: weight}
		return errors.Join(
			rows.PutVertex(w, gen, edge.Tail, v),
			rows.PutVertex(w, gen, edge.Head, Vertex[string]{Value: permanent}),
			rows.PutEdge(w, gen, edge, Edge{}),
			rows.ReplaceSource(w, gen, edge, id, nil, &source),
			rows.PutFloor(w, gen, cut, Floor{HLC: hlc.Timestamp{WallNs: 1}}),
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
	for _, tc := range []struct {
		name   string
		change func(uint64, Writer) error
		at     time.Time
		match  bool
		added  int
		want   error
	}{
		{name: "payload and clock changes", match: true},
		{name: "expiration elapsed at application", at: deadline},
		{name: "changed deadline", change: func(gen uint64, w Writer) error {
			return rows.PutVertex(w, gen, edge.Tail, Vertex[string]{Value: "new", Expiration: deadline.Add(time.Nanosecond), HLC: newClock})
		}},
		{name: "clock membership changed", change: func(gen uint64, w Writer) error {
			return rows.PutVertex(w, gen, edge.Tail, Vertex[string]{Value: "new", Expiration: deadline})
		}},
		{name: "extra vertex", change: func(gen uint64, w Writer) error {
			return rows.PutVertex(w, gen, "c", Vertex[string]{Value: "extra"})
		}},
		{name: "missing vertex", change: func(gen uint64, w Writer) error {
			return rows.DeleteVertex(w, gen, edge.Head)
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
			key, err := familyPrefix(gen, topologyFamily)
			if err == nil {
				w.Delete(key)
			}
			return err
		}},
		{name: "malformed projection", want: ErrInvalidRow, change: func(gen uint64, w Writer) error {
			key, err := rows.vertexKey(gen, vertexMetadataFamily, edge.Tail)
			if err == nil {
				w.Put(key, appendMetadata(nil, deadline, hlc.Timestamp{WallNs: 2}))
			}
			return err
		}},
		{name: "malformed changed payload", want: ErrInvalidRow, change: func(gen uint64, w Writer) error {
			key, err := rows.vertexKey(gen, vertexFamily, edge.Tail)
			if err == nil {
				w.Put(key, append(appendMetadata(nil, deadline, newClock), "malformed"...))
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
				match, err := rows.CompareGraphVertexReplacementShape(ctx, active.Rows(), staged, sample)
				if match != tc.match || !errors.Is(err, tc.want) {
					t.Fatalf("replacement shape = %t/%v, want %t/%v", match, err, tc.match, tc.want)
				}
				counts, match, err := rows.CompareGraphVertexReplacementWithSourceAppends(ctx, active.Rows(), staged, sample)
				if want := tc.match || tc.added > 0; match != want || !errors.Is(err, tc.want) || counts[edge] != tc.added ||
					(tc.added == 0 && counts != nil) || (tc.added > 0 && len(counts) != 1) {
					t.Fatalf("replacement and append shape = %v/%t/%v, want added %d, match %t, error %v", counts, match, err, tc.added, want, tc.want)
				}
				if tc.match {
					canceled, cancel := context.WithCancel(ctx)
					defer cancel()
					cancellableRows := *rows
					cancellableRows.validate = func(string, string, time.Time) error {
						cancel()
						return nil
					}
					if match, err := cancellableRows.CompareGraphVertexReplacementShape(canceled, active.Rows(), staged, at); match || !errors.Is(err, context.Canceled) {
						t.Fatalf("canceled while comparing Vertex rows = %t/%v", match, err)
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
	if match, err := rows.CompareGraphVertexReplacementShape(canceled, GenerationRows{}, GenerationRows{}, at); match || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled probe = %t/%v", match, err)
	}
	if counts, match, err := rows.CompareGraphVertexReplacementWithSourceAppends(ctx, GenerationRows{}, GenerationRows{}, at); counts != nil || match || err != nil {
		t.Fatalf("missing combined cut = %v/%t/%v", counts, match, err)
	}
}
