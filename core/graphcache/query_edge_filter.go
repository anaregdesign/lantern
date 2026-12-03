package graphcache

import "github.com/anaregdesign/lantern/core/graphcache/internal/queryscope"

// KeyPairRange is a directed rectangle in the projected keyspace.
type KeyPairRange = queryscope.KeyPairRange

// EdgeRangeFilter constrains directed endpoint pairs for a QueryView.
type EdgeRangeFilter = queryscope.EdgeRangeFilter

// NewQueryViewWithEdgeFilters validates and detaches the constraint ranges.
func NewQueryViewWithEdgeFilters(vertices, edges []KeyRange, filters []EdgeRangeFilter) (*QueryView, error) {
	return queryscope.NewViewWithEdgeFilters(vertices, edges, filters)
}
