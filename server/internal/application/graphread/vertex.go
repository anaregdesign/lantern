// Package graphread assembles bounded graph reads over borrowed committed views.
package graphread

import "context"

// VertexView supplies the reads available within one admitted attempt. Values and
// keys passed to visitors are owned by the caller and remain usable after the
// view is released. A live Vertex can have a nil value and is still found.
type VertexView[V any] interface {
	VisitVertices(ctx context.Context, keys []string, visit func(key string, value V, found bool)) error
	VisitVertexKeys(ctx context.Context, page KeyPage, visit func(key string)) (more bool, err error)
	VisitVertexPage(ctx context.Context, page KeyPage, visit func(key string, value V)) (more bool, err error)
	CountVertices(ctx context.Context, prefix string, limit uint64) (uint64, error)
}

// BorrowVertices executes a read against an admitted view. It may repeat the callback
// with a new view if publication overlaps an attempt. It owns admission and
// releases the view before returning. The callback must not keep the view.
type BorrowVertices[V any] func(context.Context, func(VertexView[V]) error) error

// KeyPage requests up to Limit admitted live Vertices strictly beyond After in
// the requested direction. An empty After starts at the beginning of the range.
type KeyPage struct {
	Prefix  string
	After   string
	Limit   int
	Reverse bool
}

// GetVertices collects found values and missing keys from the successful attempt.
// present converts the detached value at a live key into the result shape.
func GetVertices[V any](ctx context.Context, borrow BorrowVertices[V], keys []string, present func(string, V) V) (found []V, missing []string, err error) {
	found = make([]V, 0, len(keys))
	err = borrow(ctx, func(view VertexView[V]) error {
		clear(found)
		clear(missing)
		found = found[:0]
		missing = missing[:0]
		return view.VisitVertices(ctx, keys, func(key string, value V, foundKey bool) {
			if foundKey {
				found = append(found, present(key, value))
			} else {
				missing = append(missing, key)
			}
		})
	})
	if err != nil {
		return nil, nil, err
	}
	return found, missing, nil
}

// ScanVertexKeys collects one page and returns the continuation key only when the
// same attempt observed another admitted live key. Callers encode the cursor.
func ScanVertexKeys[V any](ctx context.Context, borrow BorrowVertices[V], page KeyPage) (keys []string, nextAfter string, err error) {
	keys = make([]string, 0, page.Limit)
	var more bool
	err = borrow(ctx, func(view VertexView[V]) error {
		clear(keys)
		keys = keys[:0]
		var readErr error
		more, readErr = view.VisitVertexKeys(ctx, page, func(key string) {
			keys = append(keys, key)
		})
		return readErr
	})
	if err != nil {
		return nil, "", err
	}
	if more && len(keys) != 0 {
		nextAfter = keys[len(keys)-1]
	}
	return keys, nextAfter, nil
}

// ScanVertices collects detached values and the continuation from one read attempt.
func ScanVertices[V any](ctx context.Context, borrow BorrowVertices[V], page KeyPage, present func(string, V) V) ([]V, string, error) {
	vertices := make([]V, 0, page.Limit)
	var after string
	var more bool
	err := borrow(ctx, func(view VertexView[V]) error {
		clear(vertices)
		vertices = vertices[:0]
		after = ""
		var err error
		more, err = view.VisitVertexPage(ctx, page, func(key string, value V) {
			vertices = append(vertices, present(key, value))
			after = key
		})
		return err
	})
	if err != nil {
		return nil, "", err
	}
	if !more {
		after = ""
	}
	return vertices, after, nil
}

// CountVertices counts admitted live Vertices. Zero means the entire range.
func CountVertices[V any](ctx context.Context, borrow BorrowVertices[V], prefix string, limit uint64) (uint64, error) {
	var count uint64
	err := borrow(ctx, func(view VertexView[V]) error {
		var err error
		count, err = view.CountVertices(ctx, prefix, limit)
		return err
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}
