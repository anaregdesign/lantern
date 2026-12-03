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
	values   map[string]*string
	keys     []string
	more     bool
	lastPage KeyPage
}

func (v *testView) VisitVertices(_ context.Context, keys []string, visit func(string, *string, bool)) error {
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

func TestGetVerticesUsesOnlyTheAdmittedAttempt(t *testing.T) {
	before, after := "before", "after"
	borrow := func(_ context.Context, read func(VertexView[*string]) error) error {
		if err := read(&testView{values: map[string]*string{"key": &before, "gone": &before}}); err != nil {
			return err
		}
		return read(&testView{values: map[string]*string{"key": &after, "nil": nil}})
	}
	found, missing, err := GetVertices(t.Context(), borrow, []string{"key", "gone", "nil", "key"}, func(key string, value *string) *string {
		if value == nil {
			return &key
		}
		return value
	})
	if err != nil || len(found) != 3 || *found[0] != "after" || *found[1] != "nil" || *found[2] != "after" || !slices.Equal(missing, []string{"gone"}) {
		t.Fatalf("read returned %v, %v, %v", found, missing, err)
	}
}

func TestScanVertexKeysUsesOnlyTheAdmittedAttempt(t *testing.T) {
	page := KeyPage{Prefix: "p:", After: "p:e", Limit: 2, Reverse: true}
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
		})
	}
}

func TestReadDiscardsResultsWhenTheCutFails(t *testing.T) {
	fault := errors.New("publication failed")
	borrow := func(_ context.Context, read func(VertexView[*string]) error) error {
		_ = read(&testView{values: map[string]*string{"key": nil}, keys: []string{"key"}, more: true})
		return fault
	}
	if found, missing, err := GetVertices(t.Context(), borrow, []string{"key"}, func(_ string, value *string) *string { return value }); found != nil || missing != nil || !errors.Is(err, fault) {
		t.Fatalf("get returned results after a failed cut: %v, %v, %v", found, missing, err)
	}
	if keys, next, err := ScanVertexKeys(t.Context(), borrow, KeyPage{Limit: 1}); keys != nil || next != "" || !errors.Is(err, fault) {
		t.Fatalf("scan returned a page after a failed cut: %v, %q, %v", keys, next, err)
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
