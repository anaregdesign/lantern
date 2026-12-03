package graphread

import (
	"context"
	"errors"
	"go/parser"
	"go/token"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
)

type testView struct {
	values    map[string]*string
	keys      []string
	more      bool
	lastPage  KeyPage
	lastBatch []string
	count     uint64
}

func (v *testView) VisitVertices(_ context.Context, keys []string, visit func(string, *string, bool)) error {
	v.lastBatch = slices.Clone(keys)
	for _, key := range keys {
		value, found := v.values[key]
		visit(key, value, found)
	}
	return nil
}

func (v *testView) VisitVertexKeys(_ context.Context, page KeyPage, visit func(string)) (bool, error) {
	v.lastPage = page
	for _, key := range v.keys {
		visit(key)
	}
	return v.more, nil
}

func (v *testView) VisitVertexPage(_ context.Context, page KeyPage, visit func(string, *string)) (bool, error) {
	v.lastPage = page
	for _, key := range v.keys {
		visit(key, v.values[key])
	}
	return v.more, nil
}

func (v *testView) CountVertices(_ context.Context, _ string, limit uint64) (uint64, error) {
	if limit != 0 {
		return min(v.count, limit), nil
	}
	return v.count, nil
}

func TestGetVerticesUsesOnlyTheAdmittedAttempt(t *testing.T) {
	before, after, third := "before", "after", "third"
	old := &testView{values: map[string]*string{"key": &before, "gone": &before}}
	final := &testView{values: map[string]*string{"key": &after, "nil": nil, "third": &third}}
	var copies int
	borrow := func(_ context.Context, read func(VertexView[*string]) error) error {
		if err := read(old); err != nil {
			return err
		}
		if err := read(final); err != nil {
			return err
		}
		if copies != 0 {
			t.Fatal("repeated values materialized before the winning attempt was admitted")
		}
		return nil
	}
	keys := []string{"key", "gone", "key", "nil", "third", "nil", "gone"}
	found, missing, err := GetVertices(t.Context(), borrow, keys, presentString, func(value *string) (*string, error) {
		copies++
		return copyString(value)
	})
	if err != nil || len(found) != 5 || *found[0] != "after" || *found[1] != "after" || *found[2] != "nil" ||
		*found[3] != "third" || *found[4] != "nil" || !slices.Equal(missing, []string{"gone", "gone"}) {
		t.Fatalf("read returned %v, %v, %v", found, missing, err)
	}
	*found[0], *found[2] = "changed", "changed"
	if *found[1] != "after" || *found[4] != "nil" || copies != 2 {
		t.Fatalf("read lost per-position ownership: %q, %q, %d copies", *found[1], *found[4], copies)
	}
	wantKeys := []string{"key", "gone", "nil", "third"}
	if !slices.Equal(old.lastBatch, wantKeys) || !slices.Equal(final.lastBatch, wantKeys) {
		t.Fatalf("attempts read %v and %v, want one read per key", old.lastBatch, final.lastBatch)
	}
}

func copyString(value *string) (*string, error) {
	if value == nil {
		return nil, nil
	}
	copied := *value
	return &copied, nil
}

func TestScanVertexKeysUsesOnlyTheAdmittedAttempt(t *testing.T) {
	page := KeyPage{Prefix: "p:", After: "p:e", Limit: 1 << 20, Reverse: true}
	for _, tc := range []struct {
		name string
		view testView
		next string
	}{
		{name: "final page", view: testView{keys: []string{"p:a"}}},
		{name: "another page", view: testView{keys: []string{"p:b", "p:a"}, more: true}, next: "p:a"},
		{name: "empty page"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			borrow := func(_ context.Context, read func(VertexView[*string]) error) error {
				if err := read(&testView{keys: []string{"p:d", "p:c"}, more: true}); err != nil {
					return err
				}
				return read(&tc.view)
			}
			keys, next, err := ScanVertexKeys(t.Context(), borrow, page)
			if err != nil || !slices.Equal(keys, tc.view.keys) || next != tc.next || tc.view.lastPage != page {
				t.Fatalf("page %v returned %v, %q, %v", tc.view.lastPage, keys, next, err)
			}
			if cap(keys) > 2*len(keys) {
				t.Fatalf("key page retained capacity %d for %d returned keys", cap(keys), len(keys))
			}
		})
	}
}

func TestReadDiscardsResultsWhenTheCutFails(t *testing.T) {
	fault := errors.New("publication failed")
	borrow := func(_ context.Context, read func(VertexView[*string]) error) error {
		_ = read(&testView{values: map[string]*string{"key": nil}, keys: []string{"key"}, more: true})
		return fault
	}
	if found, missing, err := GetVertices(t.Context(), borrow, []string{"key", "key"}, presentString, copyString); found != nil || missing != nil || !errors.Is(err, fault) {
		t.Fatalf("get returned results after a failed cut: %v, %v, %v", found, missing, err)
	}
	if keys, next, err := ScanVertexKeys(t.Context(), borrow, KeyPage{Limit: 1}); keys != nil || next != "" || !errors.Is(err, fault) {
		t.Fatalf("scan returned a page after a failed cut: %v, %q, %v", keys, next, err)
	}
	if values, next, err := ScanVertices(t.Context(), borrow, KeyPage{Limit: 1}, presentString); values != nil || next != "" || !errors.Is(err, fault) {
		t.Fatalf("value scan returned a page after a failed cut: %v, %q, %v", values, next, err)
	}
	if count, err := CountVertices(t.Context(), borrow, "", 0); count != 0 || !errors.Is(err, fault) {
		t.Fatalf("count returned %d after failure: %v", count, err)
	}
}

func presentString(key string, value *string) *string {
	if value == nil {
		return &key
	}
	return value
}

func TestScanAndCountVerticesUseOnlyTheAdmittedAttempt(t *testing.T) {
	before, after := "before", "after"
	old := &testView{keys: []string{"p:c", "p:b"}, count: 2, more: true, values: map[string]*string{"p:c": &before}}
	final := &testView{keys: []string{"p:a"}, count: 1, values: map[string]*string{"p:a": &after}}
	borrow := func(_ context.Context, read func(VertexView[*string]) error) error {
		if err := read(old); err != nil {
			return err
		}
		return read(final)
	}
	page := KeyPage{Prefix: "p:", After: "p:d", Limit: 1 << 20, Reverse: true}
	values, next, err := ScanVertices(t.Context(), borrow, page, presentString)
	if err != nil || len(values) != 1 || *values[0] != after || next != "" || final.lastPage != page {
		t.Fatalf("value scan returned %v, %q, %v", values, next, err)
	}
	if cap(values) > 2*len(values) {
		t.Fatalf("value page retained capacity %d for %d returned vertices", cap(values), len(values))
	}
	if count, err := CountVertices(t.Context(), borrow, page.Prefix, 10); count != 1 || err != nil {
		t.Fatalf("count returned %d, %v", count, err)
	}
}

func TestProductionImports(t *testing.T) {
	files, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		name := file.Name()
		if file.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, spec := range parsed.Imports {
			path, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			first, _, _ := strings.Cut(path, "/")
			if strings.Contains(first, ".") && path != "github.com/anaregdesign/lantern/core/graph" {
				t.Errorf("%s imports %q outside the read contract's allowed dependencies", name, path)
			}
		}
	}
}
