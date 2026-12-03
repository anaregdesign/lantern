package queryscope

import "errors"

// KeyPairRange is a directed rectangle in the projected keyspace.
type KeyPairRange struct{ Tail, Head KeyRange }

// EdgeRangeFilter is a generic two-dimensional point set. A point belongs
// when both endpoints belong to Endpoints OR it belongs to an Included
// rectangle, and neither endpoint/rectangle is excluded. Multiple filters
// intersect. Empty inclusion is empty, never an unrestricted query.
type EdgeRangeFilter struct {
	Endpoints         []KeyRange
	Included          []KeyPairRange
	ExcludedEndpoints []KeyRange
	Excluded          []KeyPairRange
}

func pointInRange(r KeyRange, key string) bool {
	return key >= r.Lower && (r.Upper == "" || key < r.Upper)
}
func pointInPairs(pairs []KeyPairRange, tail, head string) bool {
	for _, pair := range pairs {
		if pointInRange(pair.Tail, tail) && pointInRange(pair.Head, head) {
			return true
		}
	}
	return false
}
func (f *EdgeRangeFilter) contains(tail, head string) bool {
	if containsRange(f.ExcludedEndpoints, tail) || containsRange(f.ExcludedEndpoints, head) || pointInPairs(f.Excluded, tail, head) {
		return false
	}
	return containsRange(f.Endpoints, tail) && containsRange(f.Endpoints, head) || pointInPairs(f.Included, tail, head)
}

// NewViewWithEdgeFilters validates and detaches endpoint and rectangle ranges.
func NewViewWithEdgeFilters(vertices, edges []KeyRange, filters []EdgeRangeFilter) (*View, error) {
	view, err := NewView(vertices, edges)
	if err != nil {
		return nil, err
	}
	if len(filters) > 16 {
		return nil, errors.New("too many edge range filters")
	}
	var budget rangeBudget
	copyRanges := func(ranges []KeyRange) ([]KeyRange, bool) {
		if !budget.validOrdered(ranges) {
			return nil, false
		}
		return append([]KeyRange(nil), ranges...), true
	}
	copyPairs := func(pairs []KeyPairRange) ([]KeyPairRange, bool) {
		for _, pair := range pairs {
			if !budget.add(pair.Tail) || !budget.add(pair.Head) {
				return nil, false
			}
		}
		return append([]KeyPairRange(nil), pairs...), true
	}
	view.filters = make([]EdgeRangeFilter, len(filters))
	for i, input := range filters {
		var ok bool
		target := &view.filters[i]
		if target.Endpoints, ok = copyRanges(input.Endpoints); !ok {
			return nil, errors.New("invalid endpoint ranges")
		}
		if target.ExcludedEndpoints, ok = copyRanges(input.ExcludedEndpoints); !ok {
			return nil, errors.New("invalid excluded endpoint ranges")
		}
		if target.Included, ok = copyPairs(input.Included); !ok {
			return nil, errors.New("invalid pair ranges")
		}
		if target.Excluded, ok = copyPairs(input.Excluded); !ok {
			return nil, errors.New("invalid excluded pair ranges")
		}
	}
	return view, nil
}
