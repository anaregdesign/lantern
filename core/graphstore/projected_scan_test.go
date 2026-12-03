package graphstore

import (
	"errors"
	"slices"
	"testing"
	"time"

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
		var vertices, heads []string
		for v, err := range rows.LiveVertexRange(ctx, cut, "tail", "tal", nil, false, false, time.Time{}) {
			if err != nil {
				t.Fatal(err)
			}
			vertices = append(vertices, v.Vertex.Value)
		}
		for head, err := range rows.EdgeHeadsRange(ctx, cut, "tail", "", "", nil) {
			if err != nil {
				t.Fatal(err)
			}
			heads = append(heads, head)
		}
		if !slices.Equal(vertices, []string{want}) || !slices.Equal(heads, []string{want}) {
			t.Fatalf("generation %d yielded vertices %v and heads %v, want %s", cut.ID(), vertices, heads, want)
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
