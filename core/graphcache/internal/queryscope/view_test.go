package queryscope

import (
	"fmt"
	"slices"
	"testing"
)

func TestQueryView(t *testing.T) {
	ranges := []KeyRange{{"data:a:", "data:a:private:"}, {"data:a:private;", "data:a;"}, {"data:日本:", "data:日本;"}}
	view, err := NewView(ranges, ranges)
	if err != nil {
		t.Fatal(err)
	}
	ranges[0].Lower = "mutated"
	if !view.Vertex("data:a:1") || view.Vertex("data:a:private:1") || view.Vertex("sys:1") || !view.Edge("data:a:1", "data:日本:1") || view.Edge("data:a:1", "data:a:private:1") {
		t.Fatal("invalid detached view")
	}
	for _, invalid := range [][]KeyRange{{{"z", "a"}}, {{"a", ""}, {"z", ""}}, {{"b", "c"}, {"a", "b"}}, {{"a", "d"}, {"c", "e"}}} {
		if _, err := NewView(invalid, nil); err == nil {
			t.Fatalf("accepted invalid ranges %v", invalid)
		}
	}
}

func TestQueryViewRangesFrom(t *testing.T) {
	vertices := []KeyRange{{"", "a"}, {"a", "a\x00"}, {"a\x01", "a\xff"}, {"a\xff", "a\xff\x00"}, {"b", "c"}, {"\xff", ""}}
	edges := []KeyRange{{"a", "a\x02"}, {"a\xff", "b"}}
	view, err := NewView(vertices, edges)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, prefix, after       string
		inclusive, edges, reverse bool
		want                      []KeyRange
	}{
		{"disjoint grants", "a", "", false, false, false, vertices[1:4]},
		{"reverse grants", "a", "", false, false, true, []KeyRange{vertices[3], vertices[2], vertices[1]}},
		{"gap", "a\x00", "", false, false, false, nil},
		{"cursor at exact key", "a", "a", true, false, false, vertices[1:4]},
		{"cursor excludes exact key", "a", "a", false, false, false, vertices[2:4]},
		{"inside second grant", "a", "a\x01", false, false, false, []KeyRange{{"a\x01\x00", "a\xff"}, vertices[3]}},
		{"reverse excludes exact key", "a", "a\x01", false, false, true, vertices[1:2]},
		{"reverse includes exact key", "a", "a\x01", true, false, true, []KeyRange{{"a\x01", "a\x01\x00"}, vertices[1]}},
		{"cursor past prefix", "a", "b", true, false, false, nil},
		{"cursor before prefix", "a", "\x00", true, false, true, nil},
		{"all ff prefix", "\xff\xff", "", false, false, false, []KeyRange{{"\xff\xff", ""}}},
		{"edges choose their own grants", "a", "a\x01", true, true, false, []KeyRange{{"a\x01", "a\x02"}, edges[1]}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seq := view.RangesFrom(tc.prefix, RangeCursor{Key: tc.after, Inclusive: tc.inclusive}, tc.edges, tc.reverse)
			for range 2 {
				if got := slices.Collect(seq); !slices.Equal(got, tc.want) {
					t.Fatalf("ranges = %q, want %q", got, tc.want)
				}
			}
		})
	}
	var unrestricted *View
	if got := slices.Collect(unrestricted.RangesFrom("a", RangeCursor{Key: "a"}, false, false)); !slices.Equal(got, []KeyRange{{"a\x00", "b"}}) {
		t.Fatalf("unrestricted cursor = %q", got)
	}
}

func BenchmarkQueryViewRanges(b *testing.B) {
	grants := make([]KeyRange, 16384)
	for i := range grants {
		prefix := fmt.Sprintf("grant/%05d/", i)
		grants[i] = KeyRange{prefix + "a", prefix + "z"}
	}
	view, err := NewView(grants, nil)
	if err != nil {
		b.Fatal(err)
	}
	for _, tc := range []struct {
		name, prefix string
		want         int
	}{
		{"narrow", "grant/08192/", 1},
		{"broad", "grant/", len(grants)},
	} {
		for _, reverse := range []bool{false, true} {
			b.Run(fmt.Sprintf("%s/reverse=%t", tc.name, reverse), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					var n int
					for range view.Ranges(tc.prefix, false, reverse) {
						n++
					}
					if n != tc.want {
						b.Fatalf("visited %d intervals, want %d", n, tc.want)
					}
				}
			})
		}
	}
}
