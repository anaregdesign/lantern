// Package queryscope constrains queries in the projected graph keyspace.
package queryscope

import (
	"errors"
	"iter"
	"sort"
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

// View restricts vertex candidates and both edge endpoints independently.
// Its detached ranges are immutable. It is a storage query primitive
// supplied by the caller after request admission.
type View struct {
	vertices []KeyRange
	edges    []KeyRange
	filters  []EdgeRangeFilter
}

// NewView validates and detaches the ordered vertex and edge ranges.
func NewView(vertices, edges []KeyRange) (*View, error) {
	var vertexBudget, edgeBudget rangeBudget
	if !vertexBudget.validOrdered(vertices) || !edgeBudget.validOrdered(edges) {
		return nil, errors.New("invalid query ranges")
	}
	return &View{vertices: append([]KeyRange(nil), vertices...), edges: append([]KeyRange(nil), edges...)}, nil
}

func containsRange(ranges []KeyRange, key string) bool {
	i := sort.Search(len(ranges), func(i int) bool { return ranges[i].Lower > key }) - 1
	return i >= 0 && (ranges[i].Upper == "" || key < ranges[i].Upper)
}
func (v *View) Vertex(projected string) bool {
	return v == nil || containsRange(v.vertices, projected)
}
func (v *View) Edge(tail, head string) bool {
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

// Ranges visits the admitted projected intervals intersecting prefix in scan
// order. Edge iterators must additionally check Edge(tail, head) before
// loading either endpoint, the Edge header or its sources.
func (v *View) Ranges(prefix string, edges, reverse bool) iter.Seq[KeyRange] {
	return v.RangesFrom(prefix, RangeCursor{}, edges, reverse)
}

// RangesFrom visits the same intervals as Ranges, starting at the cursor in
// scan order. An empty cursor key starts at the prefix boundary.
func (v *View) RangesFrom(prefix string, cursor RangeCursor, edges, reverse bool) iter.Seq[KeyRange] {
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

// NewView guarantees sorted, disjoint, nonempty grants. Return the slice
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

const (
	maxRangeCount = 16384
	maxRangeBytes = 8 << 20
)

type rangeBudget struct {
	count int
	bytes int
}

func (b *rangeBudget) add(interval KeyRange) bool {
	b.count++
	b.bytes += len(interval.Lower) + len(interval.Upper)
	return b.count <= maxRangeCount && b.bytes <= maxRangeBytes &&
		(interval.Upper == "" || interval.Lower < interval.Upper)
}

func (b *rangeBudget) validOrdered(ranges []KeyRange) bool {
	if len(ranges) > maxRangeCount-b.count {
		return false
	}
	for i, interval := range ranges {
		if !b.add(interval) || i > 0 && (ranges[i-1].Upper == "" || interval.Lower < ranges[i-1].Upper) {
			return false
		}
	}
	return true
}
