package graphread

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/anaregdesign/lantern/core/graph"
)

type edgeTestView struct {
	details  map[graph.EdgeKey[string]]graph.EdgeDetail
	keys     []graph.EdgeKey[string]
	more     bool
	lastPage EdgePage
}

func (v *edgeTestView) VisitEdges(_ context.Context, keys []graph.EdgeKey[string], visit func(graph.EdgeKey[string], graph.EdgeDetail)) error {
	for _, key := range keys {
		visit(key, v.details[key])
	}
	return nil
}

func (v *edgeTestView) VisitEdgePage(_ context.Context, page EdgePage, visit func(graph.EdgeKey[string], graph.EdgeDetail)) (bool, error) {
	v.lastPage = page
	for _, key := range v.keys {
		visit(key, v.details[key])
	}
	return v.more, nil
}

func (v *edgeTestView) CountEdges(_ context.Context, _, _ string, limit int) (int, error) {
	if limit > 0 {
		return min(len(v.keys), limit), nil
	}
	return len(v.keys), nil
}

func TestGetEdgesKeepsDuplicateSlotsFromTheAdmittedAttempt(t *testing.T) {
	live := graph.EdgeKey[string]{Tail: "a", Head: "b"}
	gone := graph.EdgeKey[string]{Tail: "a", Head: "c"}
	borrow := func(_ context.Context, read func(EdgeView) error) error {
		if err := read(&edgeTestView{details: map[graph.EdgeKey[string]]graph.EdgeDetail{
			gone: {Found: true, Weight: 10},
		}}); err != nil {
			return err
		}
		return read(&edgeTestView{details: map[graph.EdgeKey[string]]graph.EdgeDetail{
			live: {Found: true, Weight: -2},
		}})
	}
	present := func(_ graph.EdgeKey[string], detail graph.EdgeDetail) float32 { return detail.Weight }
	absent := func(key graph.EdgeKey[string]) graph.EdgeKey[string] { return key }
	got, missing, err := GetEdges(t.Context(), borrow, []graph.EdgeKey[string]{live, gone, live}, present, absent)
	if err != nil || !slices.Equal(got, []float32{-2, -2}) || !slices.Equal(missing, []graph.EdgeKey[string]{gone}) {
		t.Fatalf("found=%v missing=%v err=%v", got, missing, err)
	}
}

func TestScanEdgesUsesOnlyTheAdmittedContinuation(t *testing.T) {
	first := graph.EdgeKey[string]{Tail: "a", Head: "b"}
	last := graph.EdgeKey[string]{Tail: "a", Head: "c"}
	page := EdgePage{TailPrefix: "a", HeadPrefix: "", After: first, Limit: 1 << 20}
	present := func(key graph.EdgeKey[string], _ graph.EdgeDetail) graph.EdgeKey[string] { return key }
	for _, tc := range []struct {
		name string
		view edgeTestView
		next graph.EdgeKey[string]
	}{
		{name: "terminal", view: edgeTestView{keys: []graph.EdgeKey[string]{last}}},
		{name: "more", view: edgeTestView{keys: []graph.EdgeKey[string]{last}, more: true}, next: last},
		{name: "empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			borrow := func(_ context.Context, read func(EdgeView) error) error {
				if err := read(&edgeTestView{keys: []graph.EdgeKey[string]{first}, more: true}); err != nil {
					return err
				}
				return read(&tc.view)
			}
			got, next, err := ScanEdges(t.Context(), borrow, page, present)
			if err != nil || !slices.Equal(got, tc.view.keys) || next != tc.next || tc.view.lastPage != page {
				t.Fatalf("page=%+v edges=%v next=%+v err=%v", tc.view.lastPage, got, next, err)
			}
			if cap(got) > 2*len(got) {
				t.Fatalf("edge page retained capacity %d for %d returned edges", cap(got), len(got))
			}
		})
	}
}

func TestScanEdgesDiscardsThePageWhenPublicationFails(t *testing.T) {
	key := graph.EdgeKey[string]{Tail: "a", Head: "b"}
	fault := errors.New("publication failed")
	borrow := func(_ context.Context, read func(EdgeView) error) error {
		_ = read(&edgeTestView{keys: []graph.EdgeKey[string]{key}, more: true})
		return fault
	}
	present := func(key graph.EdgeKey[string], _ graph.EdgeDetail) graph.EdgeKey[string] { return key }
	got, next, err := ScanEdges(t.Context(), borrow, EdgePage{Limit: 1}, present)
	if !errors.Is(err, fault) || got != nil || next != (graph.EdgeKey[string]{}) {
		t.Fatalf("edges=%v next=%+v err=%v", got, next, err)
	}
}

func TestCountEdgesUsesOnlyTheAdmittedAttempt(t *testing.T) {
	first := graph.EdgeKey[string]{Tail: "a", Head: "b"}
	last := graph.EdgeKey[string]{Tail: "a", Head: "c"}
	fault := errors.New("publication failed")
	for _, readErr := range []error{nil, fault} {
		borrow := func(_ context.Context, read func(EdgeView) error) error {
			if err := read(&edgeTestView{keys: []graph.EdgeKey[string]{first, last}}); err != nil {
				return err
			}
			if err := read(&edgeTestView{keys: []graph.EdgeKey[string]{last}}); err != nil {
				return err
			}
			return readErr
		}
		want := 1
		if readErr != nil {
			want = 0
		}
		if n, err := CountEdges(t.Context(), borrow, "a", "", 2); n != want || !errors.Is(err, readErr) {
			t.Fatalf("count = %d, %v, want %d, %v", n, err, want, readErr)
		}
	}
}
