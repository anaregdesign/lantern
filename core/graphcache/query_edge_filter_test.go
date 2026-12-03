package graphcache

import (
	"context"
	"reflect"
	"testing"
	"time"
)

func TestQueryEdgeFiltersScanPageDeleteAndSnapshot(t *testing.T) {
	for _, indexed := range []bool{false, true} {
		c := NewGraphCache[string, string](time.Hour)
		EnablePrefixIndex(c)
		if !indexed {
			c.disableHeadIndexForTesting()
		}
		for _, pair := range [][2]string{{"a:1", "b:1"}, {"a:1", "b:2"}, {"a:1", "b:private:1"}, {"b:1", "a:1"}, {"a:1", "a:2"}} {
			c.AddEdge(pair[0], pair[1], 1)
		}
		all := []KeyRange{{}}
		view, err := NewQueryViewWithEdgeFilters(all, all, []EdgeRangeFilter{{Included: []KeyPairRange{{Tail: KeyRange{Lower: "a:", Upper: "a;"}, Head: KeyRange{Lower: "b:", Upper: "b;"}}}, Excluded: []KeyPairRange{{Tail: KeyRange{Lower: "a:", Upper: "a;"}, Head: KeyRange{Lower: "b:private:", Upper: "b:private;"}}}}})
		if err != nil {
			t.Fatal(err)
		}
		ctx := WithQueryView(context.Background(), view)
		var rows [][2]string
		afterTail, afterHead := "", ""
		for {
			more, ok := c.ScanEdgesByPrefixPage(ctx, "", "", afterTail, afterHead, 1, func(_, tail, _, head string, _ float32, _ time.Time) bool {
				rows = append(rows, [2]string{tail, head})
				afterTail, afterHead = tail, head
				return true
			})
			if !ok {
				t.Fatal("pair scan incomplete", indexed)
			}
			if !more {
				break
			}
		}
		if !reflect.DeepEqual(rows, [][2]string{{"a:1", "b:1"}, {"a:1", "b:2"}}) {
			t.Fatal("pair scan/page exposed reversed or denied edges", indexed, rows)
		}
		snapshot, err := c.SnapshotGraphContext(ctx)
		if err != nil || len(snapshot.Edges) != 2 {
			t.Fatal("pair snapshot bypass", indexed, snapshot, err)
		}
		if count := c.DeleteEdgesByPrefix(ctx, "a:", "", 0); count != 2 {
			t.Fatal("pair delete selected wrong victims", indexed, count)
		}
		if _, live := c.GetWeight("b:1", "a:1"); !live {
			t.Fatal("pair delete removed reversed edge")
		}
		if _, live := c.GetWeight("a:1", "b:private:1"); !live {
			t.Fatal("pair delete removed denied edge")
		}
	}
}
