package queryscope

import "testing"

func TestQueryEdgeFiltersDirectedIntersectionAndOwnership(t *testing.T) {
	all := []KeyRange{{Lower: "data:", Upper: "data;"}}
	pair := func(tail, head string) KeyPairRange {
		return KeyPairRange{Tail: KeyRange{Lower: tail, Upper: binaryPrefixEnd(tail)}, Head: KeyRange{Lower: head, Upper: binaryPrefixEnd(head)}}
	}
	filters := []EdgeRangeFilter{{Included: []KeyPairRange{pair("data:a:", "data:b:"), pair("data:c:", "data:d:")}, Excluded: []KeyPairRange{pair("data:a:private:", "data:b:")}}, {Endpoints: all}}
	view, err := NewViewWithEdgeFilters(all, all, filters)
	if err != nil {
		t.Fatal(err)
	}
	filters[0].Included[0] = pair("data:", "data:")
	filters[0].Excluded = nil
	all[0].Lower = "wrong"
	for _, tc := range []struct {
		tail, head string
		want       bool
	}{
		{"data:a:1", "data:b:1", true}, {"data:b:1", "data:a:1", false},
		{"data:a:1", "data:d:1", false}, {"data:c:1", "data:d:1", true},
		{"data:a:private:1", "data:b:1", false}, {"sys:a", "data:b:1", false},
	} {
		if got := view.Edge(tc.tail, tc.head); got != tc.want {
			t.Fatalf("%+v got %t", tc, got)
		}
	}
	empty, err := NewViewWithEdgeFilters([]KeyRange{{}}, []KeyRange{{}}, []EdgeRangeFilter{{}})
	if err != nil || empty.Edge("a", "b") {
		t.Fatal("empty inclusion broadened constraints")
	}
}

func TestQueryEdgeFiltersRejectUnboundedOrInvalidInput(t *testing.T) {
	for _, filters := range [][]EdgeRangeFilter{
		make([]EdgeRangeFilter, 17),
		{{Included: []KeyPairRange{{Tail: KeyRange{Lower: "z", Upper: "a"}}}}},
		{{Endpoints: []KeyRange{{Lower: "a", Upper: "z"}, {Lower: "b", Upper: "c"}}}},
		{{Included: make([]KeyPairRange, 8193)}},
	} {
		if _, err := NewViewWithEdgeFilters(nil, nil, filters); err == nil {
			t.Fatal("invalid range set accepted")
		}
	}
}
