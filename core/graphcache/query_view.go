package graphcache

import (
	"context"
	"errors"
	"iter"
	"sort"

	"github.com/anaregdesign/lantern/core/graphcache/internal/radix"
)

// KeyRange is a half-open binary interval in the index's projected keyspace.
// Empty Upper means positive infinity. Lower/Upper may be binary seek bounds.
type KeyRange struct {
	Lower string
	Upper string
}

// RangeCursor resumes a scan from Key in scan order. Inclusive retains that
// key when resuming a partially consumed Edge tail.
type RangeCursor struct {
	Key       string
	Inclusive bool
}

// QueryView restricts vertex candidates and both edge endpoints independently.
// Its private, detached ranges are immutable. It is a storage query primitive,
// not an authentication authority; the Server supplies an admitted view.
type QueryView struct {
	vertices []KeyRange
	edges    []KeyRange
	filters  []EdgeRangeFilter
}

func NewQueryView(vertices, edges []KeyRange) (*QueryView, error) {
	valid := func(ranges []KeyRange) bool {
		if len(ranges) > 16384 {
			return false
		}
		bytes := 0
		for i, r := range ranges {
			bytes += len(r.Lower) + len(r.Upper)
			if bytes > 8<<20 || r.Upper != "" && r.Lower >= r.Upper ||
				i > 0 && (ranges[i-1].Upper == "" || r.Lower < ranges[i-1].Upper) {
				return false
			}
		}
		return true
	}
	if !valid(vertices) || !valid(edges) {
		return nil, errors.New("invalid query ranges")
	}
	view := &QueryView{vertices: append([]KeyRange(nil), vertices...), edges: append([]KeyRange(nil), edges...)}
	return view, nil
}

func containsRange(ranges []KeyRange, key string) bool {
	i := sort.Search(len(ranges), func(i int) bool { return ranges[i].Lower > key }) - 1
	return i >= 0 && (ranges[i].Upper == "" || key < ranges[i].Upper)
}
func (v *QueryView) Vertex(projected string) bool {
	return v == nil || containsRange(v.vertices, projected)
}
func (v *QueryView) Edge(tail, head string) bool {
	if v == nil {
		return true
	}
	if !v.Vertex(tail) || !v.Vertex(head) || !containsRange(v.edges, tail) || !containsRange(v.edges, head) {
		return false
	}
	for _, filter := range v.filters {
		if !filter.contains(tail, head) {
			return false
		}
	}
	return true
}

type queryViewKey struct{}

func WithQueryView(ctx context.Context, view *QueryView) context.Context {
	if view == nil {
		panic("nil query view")
	}
	return context.WithValue(ctx, queryViewKey{}, view)
}
func queryViewFromContext(ctx context.Context) *QueryView {
	view, _ := ctx.Value(queryViewKey{}).(*QueryView)
	return view
}

// AdmittedQueryView exposes the immutable, physical candidate view to disk
// readers. A nil view is unrestricted.
func AdmittedQueryView(ctx context.Context) *QueryView { return queryViewFromContext(ctx) }

// Ranges visits the admitted projected intervals intersecting prefix in scan
// order. Edge iterators must additionally check Edge(tail, head) before
// loading either endpoint, the Edge header or its sources.
func (v *QueryView) Ranges(prefix string, edges, reverse bool) iter.Seq[KeyRange] {
	return v.RangesFrom(prefix, RangeCursor{}, edges, reverse)
}

// RangesFrom visits the same intervals as Ranges, starting at the cursor in
// scan order. An empty cursor key starts at the prefix boundary.
func (v *QueryView) RangesFrom(prefix string, cursor RangeCursor, edges, reverse bool) iter.Seq[KeyRange] {
	return func(yield func(KeyRange) bool) {
		bounds := KeyRange{Lower: prefix, Upper: binaryPrefixEnd(prefix)}
		if cursor.Key != "" {
			// A complete binary key followed by NUL is its immediate successor.
			if reverse {
				upper := cursor.Key
				if cursor.Inclusive {
					upper += "\x00"
				}
				bounds.Upper = earlierEnd(bounds.Upper, upper)
			} else {
				lower := cursor.Key
				if !cursor.Inclusive {
					lower += "\x00"
				}
				bounds.Lower = max(bounds.Lower, lower)
			}
			if bounds.Upper != "" && bounds.Lower >= bounds.Upper {
				return
			}
		}
		if v == nil {
			yield(bounds)
			return
		}
		ranges := v.vertices
		if edges {
			ranges = v.edges
		}
		ranges = overlappingRanges(ranges, bounds)
		for step := range ranges {
			i := step
			if reverse {
				i = len(ranges) - 1 - step
			}
			r := ranges[i]
			if i == 0 {
				r.Lower = max(r.Lower, bounds.Lower)
			}
			if i == len(ranges)-1 {
				r.Upper = earlierEnd(r.Upper, bounds.Upper)
			}
			if !yield(r) {
				return
			}
		}
	}
}

// NewQueryView guarantees sorted, disjoint, nonempty grants. Return the slice
// intersecting bounds, without copying grants or searching a covered end.
func overlappingRanges(ranges []KeyRange, bounds KeyRange) []KeyRange {
	if len(ranges) > 0 && ranges[0].Upper != "" && ranges[0].Upper <= bounds.Lower {
		start := sort.Search(len(ranges), func(i int) bool {
			return ranges[i].Upper == "" || ranges[i].Upper > bounds.Lower
		})
		ranges = ranges[start:]
	}
	if len(ranges) > 0 && bounds.Upper != "" && ranges[len(ranges)-1].Lower >= bounds.Upper {
		end := sort.Search(len(ranges), func(i int) bool { return ranges[i].Lower >= bounds.Upper })
		ranges = ranges[:end]
	}
	return ranges
}

func binaryPrefixEnd(prefix string) string {
	end := []byte(prefix)
	for i := len(end) - 1; i >= 0; i-- {
		if end[i] != 255 {
			end[i]++
			return string(end[:i+1])
		}
	}
	return ""
}
func earlierEnd(a, b string) string {
	if a == "" || b != "" && b < a {
		return b
	}
	return a
}

// walkVisiblePrefix seeks each disjoint visible interval. Denied subtrees are
// skipped before resolving values, collecting limits, or running callbacks.
// A nil view retains the existing single-prefix fast path and allocations.
func walkVisiblePrefix(ctx context.Context, index *radix.Tree, prefix, after string, inclusive, desc, edges bool, fn func(string) bool) {
	view := queryViewFromContext(ctx)
	if view == nil {
		if desc {
			if after == "" {
				index.WalkPrefixDesc(prefix, fn)
			} else {
				index.WalkPrefixBoundDesc(prefix, after, inclusive, fn)
			}
		} else if after == "" {
			index.WalkPrefix(prefix, fn)
		} else {
			index.WalkPrefixBound(prefix, after, inclusive, fn)
		}
		return
	}
	keepGoing := true
	visit := func(key string) bool {
		if edges && !view.Vertex(key) {
			return true
		}
		keepGoing = fn(key)
		return keepGoing
	}
	for interval := range view.RangesFrom(prefix, RangeCursor{Key: after, Inclusive: inclusive}, edges, desc) {
		index.WalkRange(interval.Lower, interval.Upper, desc, visit)
		if !keepGoing || ctx.Err() != nil {
			return
		}
	}
}

// queryProjection uses the same projection as range seeks and never interprets
// OIDC identity, Role membership, or authorization policy.
func (c *GraphCache[S, T]) queryProjection(key S) string {
	if c.prefixKeys != nil {
		return c.prefixKeys.encode(key)
	}
	projected, _ := any(key).(string)
	return projected
}
func (c *GraphCache[S, T]) queryEdgeVisible(view *QueryView, tail, head S) bool {
	return view == nil || view.Edge(c.queryProjection(tail), c.queryProjection(head))
}
