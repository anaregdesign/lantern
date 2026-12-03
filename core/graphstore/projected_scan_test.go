package graphstore

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestProjectedScansRetainPinnedGenerationAcrossPublish(t *testing.T) {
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
	write := func(id uint64, w Writer, value string) error {
		return errors.Join(
			rows.PutVertex(w, id, "tail", Vertex[string]{Value: value}),
			rows.PutVertex(w, id, value, Vertex[string]{Value: value}),
			rows.PutEdge(w, id, EdgeKey[string]{Tail: "tail", Head: value}, Edge{}),
		)
	}
	if err := db.Update(func(id uint64, _ *tarp.Snapshot, w *tarp.WriteBatch) error {
		return write(id, w, "old")
	}); err != nil {
		t.Fatal(err)
	}
	next, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	if err := next.Apply(func(id uint64, w Writer) error { return write(id, w, "new") }); err != nil {
		t.Fatal(err)
	}
	check := func(cut GenerationRows, want string) {
		t.Helper()
		var vertices, charged, heads []string
		for v, err := range rows.LiveVertexRange(ctx, cut, "tail", "tal", nil, false, false, time.Time{}) {
			if err != nil {
				t.Fatal(err)
			}
			vertices = append(vertices, v.Vertex.Value)
		}
		for v, err := range rows.LiveVertexRangeWithReadCharge(ctx, cut, "tail", "tal", nil, false, time.Time{},
			func(key string, header VertexHeader) error {
				if key != "tail" || header.PayloadBytes != uint64(len(want)) {
					t.Fatalf("charged cut %d chose header %q/%+v", cut.ID(), key, header)
				}
				return nil
			}) {
			if err != nil {
				t.Fatal(err)
			}
			charged = append(charged, v.Vertex.Value)
		}
		for head, err := range rows.EdgeHeadsRange(ctx, cut, "tail", "", "", nil) {
			if err != nil {
				t.Fatal(err)
			}
			heads = append(heads, head)
		}
		if !slices.Equal(vertices, []string{want}) || !slices.Equal(charged, vertices) || !slices.Equal(heads, []string{want}) {
			t.Fatalf("generation %d yielded vertices %v, charged vertices %v and heads %v, want %s", cut.ID(), vertices, charged, heads, want)
		}
	}
	pins := func(id uint64) int {
		db.pinMu.Lock()
		defer db.pinMu.Unlock()
		return db.pins[id].count
	}
	var old GenerationRows
	if err := db.WithReadView(func(view *ReadView) error {
		old = view.Rows()
		check(old, "old")
		published := make(chan error, 1)
		go func() { published <- next.Publish(ctx, nil) }()
		if err := <-published; err != nil {
			return err
		}
		check(old, "old")
		if n := pins(old.ID()); n != 1 {
			t.Fatalf("old generation retained %d pins, want one", n)
		}
		return db.WithReadView(func(current *ReadView) error {
			check(current.Rows(), "new")
			if n := pins(current.Rows().ID()); n != 1 {
				t.Fatalf("new generation retained %d pins, want one", n)
			}
			return nil
		})
	}); err != nil {
		t.Fatal(err)
	}
	if n := pins(old.ID()); n != 0 {
		t.Fatalf("old generation retained %d pins, want zero", n)
	}
	var readErr error
	for _, readErr = range rows.VertexKeysRange(ctx, old, "", "", nil, false) {
		break
	}
	if !errors.Is(readErr, tarp.ErrClosed) {
		t.Fatalf("closed scan returned %v", readErr)
	}
}

func TestProjectedChargedScanRejectsUnpairedVertex(t *testing.T) {
	for _, missing := range []struct {
		name   string
		family byte
	}{
		{name: "Attachment", family: rowcodec.VertexFamily},
		{name: "Header", family: rowcodec.VertexMetadataFamily},
	} {
		t.Run(missing.name, func(t *testing.T) {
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
			const key = "entry"
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer Writer) error {
				if err := rows.PutVertex(writer, gen, key, Vertex[string]{Value: "value"}); err != nil {
					return err
				}
				physical, err := rows.vertexKey(gen, missing.family, key)
				if err != nil {
					return err
				}
				writer.Delete(physical)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := db.WithReadView(func(view *ReadView) error {
				charge := func(string, VertexHeader) error {
					t.Fatal("the charge callback accepted an unpaired Vertex")
					return nil
				}
				for row, err := range rows.LiveVertexRangeWithReadCharge(ctx, view.Rows(), "", "", nil, false, time.Time{}, charge) {
					if row.Key != "" || !errors.Is(err, ErrInvalidRow) {
						t.Fatalf("unpaired Vertex = %v/%v", row, err)
					}
					return nil
				}
				t.Fatal("scan ignored an unpaired Vertex")
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
