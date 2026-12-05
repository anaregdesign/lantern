package graphstore

import (
	"errors"
	"iter"
	"slices"
	"strings"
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
		for v, err := range rows.LiveVertexRangeWithReadCharge(ctx, cut, "tail", "tal", nil, false, time.Time{}, nil,
			func(key string, header VertexHeader, _ int) error {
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
				charge := func(string, VertexHeader, int) error {
					t.Fatal("the charge callback accepted an unpaired Vertex")
					return nil
				}
				for row, err := range rows.LiveVertexRangeWithReadCharge(ctx, view.Rows(), "", "", nil, false, time.Time{}, nil, charge) {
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

func TestLiveVertexKeyRangeAdmitsKeyBeforeReadingHeader(t *testing.T) {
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
	var physicalSize int
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer Writer) error {
		physical, err := rows.vertexKey(gen, rowcodec.VertexMetadataFamily, "entry")
		if err != nil {
			return err
		}
		physicalSize = len(physical)
		writer.Put(physical, make([]byte, vertexHeaderSize+1))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	refused := errors.New("key workspace unavailable")
	if err := db.WithReadView(func(view *ReadView) error {
		for _, reverse := range []bool{false, true} {
			for _, want := range []error{refused, ErrInvalidRow} {
				var entries, calls int
				for entry, err := range rows.LiveVertexKeyRangeWithReadAdmission(ctx, view.Rows(), "", "", nil, reverse, time.Time{}, func(bytes int) error {
					calls++
					if bytes != physicalSize {
						t.Fatalf("admitted %d bytes, want %d", bytes, physicalSize)
					}
					if want == refused {
						return refused
					}
					return nil
				}) {
					entries++
					if entry.Key != "" || !errors.Is(err, want) {
						t.Fatalf("reverse=%t, expected %v, got %+v/%v", reverse, want, entry, err)
					}
				}
				if entries != 1 || calls != 1 {
					t.Fatalf("expected one admitted key and one error, got %d calls and %d entries", calls, entries)
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestProjectedChargedScanRejectsAttachmentOutsideAdmittedWidth(t *testing.T) {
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
	const key, payload = "vertex", "value"
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer Writer) error {
		if err := rows.PutVertex(writer, gen, key, Vertex[string]{Value: payload}); err != nil {
			return err
		}
		attachment, err := rows.vertexKey(gen, rowcodec.VertexFamily, key)
		if err != nil {
			return err
		}
		writer.Put(attachment, make([]byte, 1<<20))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *ReadView) error {
		refusal := errors.New("no workspace for the second encoded key")
		var keys int
		for row, err := range rows.LiveVertexRangeWithReadCharge(ctx, view.Rows(), "", "", nil, true, time.Time{},
			func(width int) error {
				keys++
				if width != 12+len(key) {
					t.Fatalf("physical key width = %d", width)
				}
				if keys == 2 {
					return refusal
				}
				return nil
			}, func(string, VertexHeader, int) error {
				t.Fatal("value admission ran before both encoded keys were admitted")
				return nil
			}) {
			if row.Key != "" || err != refusal {
				t.Fatalf("refused key produced %q, %v", row.Key, err)
			}
		}
		if keys != 2 {
			t.Fatalf("admitted %d keys", keys)
		}
		var charged, outcomes int
		for row, err := range rows.LiveVertexRangeWithReadCharge(ctx, view.Rows(), "", "", nil, false, time.Time{}, nil,
			func(got string, header VertexHeader, _ int) error {
				charged++
				if got != key || header.PayloadBytes != uint64(len(payload)) {
					t.Fatalf("admission = %q/%d", got, header.PayloadBytes)
				}
				return nil
			}) {
			outcomes++
			if row.Key != "" || !errors.Is(err, ErrInvalidRow) || !strings.Contains(err.Error(), "indexed Vertex attachment size") {
				t.Fatalf("range returned %q, %v", row.Key, err)
			}
		}
		if charged != 1 || outcomes != 1 {
			t.Fatalf("range called admission %d times and yielded %d outcomes", charged, outcomes)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestProjectedScanResumesEscapedKeysAndDistinctTailsOnPinnedCut(t *testing.T) {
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
	const encodedBoundary = "a\x00"
	at := time.Unix(20, 0)
	vertices := []string{"a", encodedBoundary, encodedBoundary + "x", "aa", "b"}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, out Writer) error {
		for _, key := range vertices {
			vertex := Vertex[string]{Value: key}
			if key == "aa" {
				vertex.Expiration = at
			}
			if err := rows.PutVertex(out, gen, key, vertex); err != nil {
				return err
			}
		}
		for _, key := range []EdgeKey[string]{
			{Tail: "a", Head: "b"}, {Tail: encodedBoundary, Head: "a"},
			{Tail: encodedBoundary, Head: encodedBoundary}, {Tail: encodedBoundary, Head: "aa"},
			{Tail: encodedBoundary + "x", Head: "b"}, {Tail: "aa", Head: "b"}, {Tail: "b", Head: "a"},
		} {
			if err := rows.PutEdge(out, gen, key, Edge{}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	after := encodedBoundary
	expect := func(name string, seq iter.Seq2[string, error], want []string) {
		t.Helper()
		var got []string
		for key, err := range seq {
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			got = append(got, key)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%s = %q, want %q", name, got, want)
		}
	}
	expect("forward vertex resume", rows.VertexKeysRange(ctx, old.Rows(), "a", "b", &after, false),
		[]string{encodedBoundary + "x", "aa"})
	expect("reverse vertex resume", rows.VertexKeysRange(ctx, old.Rows(), "a", "b", &after, true), []string{"a"})
	var live []string
	for row, err := range rows.LiveVertexRangeWithReadCharge(ctx, old.Rows(), "a", "b", &after, false, at, nil,
		func(key string, header VertexHeader, width int) error {
			if width != 12+len(tarp.EncodeOrderedStringPrefix(key)) || header.PayloadBytes != uint64(len(key)) {
				t.Fatalf("full range charged %q with header %+v and encoded width %d", key, header, width)
			}
			return nil
		}) {
		if err != nil {
			t.Fatal(err)
		}
		live = append(live, row.Key)
	}
	if !slices.Equal(live, []string{encodedBoundary + "x"}) {
		t.Fatalf("live range returned %q", live)
	}
	for row, err := range rows.LiveVertexRange(ctx, old.Rows(), "a", "b", &after, true, true, at) {
		if err != nil || row.Key != "a" || row.Vertex.Value != "" {
			t.Fatalf("keys-only live reverse row = %+v, %v", row, err)
		}
		break
	}
	expect("inclusive tail resume", rows.EdgeTailsRange(ctx, old.Rows(), encodedBoundary, "b"),
		[]string{encodedBoundary, encodedBoundary + "x", "aa"})
	expect("same-tail head resume", rows.EdgeHeadsRange(ctx, old.Rows(), encodedBoundary, "a", "b", &after), []string{"aa"})
	expectAdmittedHeads := func() {
		t.Helper()
		var widths []int
		expect("admitted same-tail head resume", rows.EdgeHeadsRangeWithReadAdmission(ctx, old.Rows(), encodedBoundary, "a", "b", &after, func(width int) error {
			widths = append(widths, width)
			return nil
		}), []string{"aa"})
		// Family header, escaped Tail and Head, and two string terminators.
		width := 10 + len(tarp.EncodeOrderedStringPrefix(encodedBoundary)) + len("aa") + 4
		if !slices.Equal(widths, []int{width}) {
			t.Fatalf("admitted key widths = %v, want [%d]", widths, width)
		}
	}
	expectAdmittedHeads()
	for key, err := range rows.EdgeTailsRange(ctx, old.Rows(), "a", "b") {
		if key != "a" || err != nil {
			t.Fatalf("first distinct tail = %q, %v", key, err)
		}
		break
	}

	if err := db.Update(func(gen uint64, _ *tarp.Snapshot, out *tarp.WriteBatch) error {
		prefix, err := rowcodec.FamilyPrefix(gen, rowcodec.EdgeFamily)
		if err != nil {
			return err
		}
		out.Put(append(prefix, 'a'), []byte("truncated edge tuple"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	expect("old cut survives invalid postimage", rows.EdgeTailsRange(ctx, old.Rows(), "a", "b"),
		[]string{"a", encodedBoundary, encodedBoundary + "x", "aa"})
	expectAdmittedHeads()
	if err := db.WithReadView(func(current *ReadView) error {
		for key, err := range rows.EdgeTailsRange(ctx, current.Rows(), "a", "b") {
			if key != "" || !errors.Is(err, ErrInvalidRow) {
				t.Fatalf("malformed first tail = %q, %v", key, err)
			}
			return nil
		}
		t.Fatal("current scan skipped the malformed tail")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	for _, scan := range []iter.Seq2[string, error]{
		rows.EdgeTailsRange(ctx, old.Rows(), "a", "b"),
		rows.EdgeHeadsRange(ctx, old.Rows(), encodedBoundary, "a", "b", &after),
	} {
		var err error
		for _, err = range scan {
			break
		}
		if !errors.Is(err, tarp.ErrClosed) {
			t.Fatalf("closed projection returned %v", err)
		}
	}
}

func TestProjectedEdgeHeadAdmissionPrecedesTupleDecode(t *testing.T) {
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
	const tail = "tail\x00"
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, out Writer) error {
		return rows.PutEdge(out, gen, EdgeKey[string]{Tail: tail, Head: "a"}, Edge{})
	}); err != nil {
		t.Fatal(err)
	}
	var malformedWidth int
	if err := db.Update(func(gen uint64, _ *tarp.Snapshot, out *tarp.WriteBatch) error {
		prefix, err := rows.vertexKey(gen, rowcodec.EdgeFamily, tail)
		if err != nil {
			return err
		}
		// Inside the requested head interval, but missing its terminator.
		malformed := append(prefix, 'b')
		malformedWidth = len(malformed)
		out.Put(malformed, nil)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *ReadView) error {
		refused := errors.New("edge head workspace unavailable")
		admissions, attempts := 0, 0
		for head, err := range rows.EdgeHeadsRangeWithReadAdmission(ctx, view.Rows(), tail, "b", "c", nil, func(width int) error {
			admissions++
			if width != malformedWidth {
				t.Fatalf("admitted width = %d, want %d", width, malformedWidth)
			}
			return refused
		}) {
			attempts++
			if head != "" || err != refused {
				t.Fatalf("head admission = %q, %v", head, err)
			}
		}
		if admissions != 1 || attempts != 1 {
			t.Fatalf("head range after refusal = %d admissions, %d results", admissions, attempts)
		}
		for head, err := range rows.EdgeHeadsRange(ctx, view.Rows(), tail, "b", "c", nil) {
			if head != "" || !errors.Is(err, ErrInvalidRow) {
				t.Fatalf("uncharged malformed head = %q, %v", head, err)
			}
			return nil
		}
		t.Fatal("uncharged scan missed the malformed head")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestProjectedEdgeTailAdmissionPrecedesTupleDecode(t *testing.T) {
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
	const tail = "tail"
	var width int
	if err := db.Update(func(gen uint64, _ *tarp.Snapshot, w *tarp.WriteBatch) error {
		prefix, err := rows.vertexKey(gen, rowcodec.EdgeFamily, tail)
		if err != nil {
			return err
		}
		// This pivot has a complete Tail and a long unterminated Head.
		key := append(prefix, strings.Repeat("h", 52<<10)...)
		width = len(key)
		w.Put(key, nil)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *ReadView) error {
		refused := errors.New("tail workspace unavailable")
		for _, tc := range []struct {
			reject, want error
		}{{refused, refused}, {nil, ErrInvalidRow}} {
			admissions, results := 0, 0
			for got, err := range rows.EdgeTailsRangeWithReadAdmission(ctx, view.Rows(), tail, "taim", func(encoded int) error {
				admissions++
				if encoded != width {
					t.Fatalf("admitted pivot width = %d, want %d", encoded, width)
				}
				return tc.reject
			}) {
				results++
				if got != "" || !errors.Is(err, tc.want) {
					t.Fatalf("tail pivot after admission = %q/%v, want %v", got, err, tc.want)
				}
			}
			if admissions != 1 || results != 1 {
				t.Fatalf("invalid tail pivot yielded %d admissions and %d results", admissions, results)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
