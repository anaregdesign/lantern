package graphcache

import (
	"context"

	"github.com/anaregdesign/lantern/core/graphcache/internal/queryscope"
	"github.com/anaregdesign/lantern/core/graphcache/internal/radix"
)

// KeyRange is a half-open binary interval in the index's projected keyspace.
// An empty upper bound extends to positive infinity.
type KeyRange = queryscope.KeyRange

// RangeCursor resumes a scan from a projected key in scan order.
type RangeCursor = queryscope.RangeCursor

// QueryView restricts vertex candidates and both edge endpoints.
// The view owns detached, immutable ranges.
type QueryView = queryscope.View

// NewQueryView validates and detaches the supplied vertex and edge ranges.
func NewQueryView(vertices, edges []KeyRange) (*QueryView, error) {
	return queryscope.NewView(vertices, edges)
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
