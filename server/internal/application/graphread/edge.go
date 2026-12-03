package graphread

import (
	"context"

	"github.com/anaregdesign/lantern/core/graph"
)

// EdgeView supplies admitted Edges from one committed read attempt.
type EdgeView interface {
	VisitEdges(ctx context.Context, keys []graph.EdgeKey[string], visit func(graph.EdgeKey[string], graph.EdgeDetail)) error
	VisitEdgePage(ctx context.Context, page EdgePage, visit func(graph.EdgeKey[string], graph.EdgeDetail)) (more bool, err error)
	CountEdges(ctx context.Context, tailPrefix, headPrefix string, limit int) (int, error)
}

// BorrowEdges manages admission, retry and release for one Edge read.
type BorrowEdges func(context.Context, func(EdgeView) error) error

// EdgePage requests a page in ascending tail and head order, strictly beyond After.
type EdgePage struct {
	TailPrefix, HeadPrefix string
	After                  graph.EdgeKey[string]
	Limit                  int
}

// GetEdges collects one result per request slot into found and missing groups.
func GetEdges[V, M any](ctx context.Context, borrow BorrowEdges, keys []graph.EdgeKey[string], present func(graph.EdgeKey[string], graph.EdgeDetail) V, absent func(graph.EdgeKey[string]) M) (found []V, missing []M, err error) {
	found = make([]V, 0, len(keys))
	err = borrow(ctx, func(view EdgeView) error {
		clear(found)
		clear(missing)
		found = found[:0]
		missing = missing[:0]
		return view.VisitEdges(ctx, keys, func(key graph.EdgeKey[string], detail graph.EdgeDetail) {
			if detail.Found {
				found = append(found, present(key, detail))
			} else {
				missing = append(missing, absent(key))
			}
		})
	})
	if err != nil {
		return nil, nil, err
	}
	return found, missing, nil
}

// ScanEdges returns a page and the position of its last Edge when another
// admitted Edge exists in the same read attempt.
func ScanEdges[V any](ctx context.Context, borrow BorrowEdges, page EdgePage, present func(graph.EdgeKey[string], graph.EdgeDetail) V) ([]V, graph.EdgeKey[string], error) {
	var edges []V
	var after graph.EdgeKey[string]
	var more bool
	err := borrow(ctx, func(view EdgeView) error {
		edges = []V{}
		after = graph.EdgeKey[string]{}
		var err error
		more, err = view.VisitEdgePage(ctx, page, func(key graph.EdgeKey[string], detail graph.EdgeDetail) {
			edges = append(edges, present(key, detail))
			after = key
		})
		return err
	})
	if err != nil {
		return nil, graph.EdgeKey[string]{}, err
	}
	if !more {
		after = graph.EdgeKey[string]{}
	}
	return edges, after, nil
}

// CountEdges counts admitted live Edges from the successful attempt. Zero
// limit counts the entire range.
func CountEdges(ctx context.Context, borrow BorrowEdges, tailPrefix, headPrefix string, limit int) (int, error) {
	var count int
	err := borrow(ctx, func(view EdgeView) error {
		var err error
		count, err = view.CountEdges(ctx, tailPrefix, headPrefix, limit)
		return err
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}
