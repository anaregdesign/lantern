package graphcache

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestSnapshotGraphContext(t *testing.T) {
	c := NewGraphCache[string, string](time.Minute)
	EnablePrefixIndex(c)
	c.PutVertex("visible:1", "allowed")
	c.PutVertex("hidden:1", "secret")
	c.PutVertex("visible:2", "other")
	c.AddEdgesWithExpiration([]EdgeItem[string]{{Tail: "visible:1", Head: "visible:2", Weight: 1}, {Tail: "visible:1", Head: "hidden:1", Weight: 100}})
	view, _ := NewQueryView([]KeyRange{{Lower: "visible:", Upper: "visible;"}}, []KeyRange{{Lower: "visible:", Upper: "visible;"}})
	snapshot, err := c.SnapshotGraphContext(WithQueryView(context.Background(), view))
	if err != nil || len(snapshot.Vertices) != 2 || len(snapshot.Edges) != 1 || snapshot.Edges[0].Head != "visible:2" {
		t.Fatalf("snapshot %+v error %v", snapshot, err)
	}
	ctx, cancel := context.WithCancel(WithQueryView(context.Background(), view))
	cancel()
	if snapshot, err = c.SnapshotGraphContext(ctx); !errors.Is(err, context.Canceled) || len(snapshot.Vertices) != 0 || len(snapshot.Edges) != 0 {
		t.Fatal("cancelled capture returned data", err)
	}
	if len(c.SnapshotGraph().Vertices) != 3 {
		t.Fatal("public query view changed private snapshot")
	}
}

func TestSnapshotGraphContextReadsColdVertexClockWithItsValue(t *testing.T) {
	graph, cold, warm := newColdSnapshotTestGraph(t)
	scope, err := NewQueryView([]KeyRange{{Lower: "visible:", Upper: "visible;"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := graph.SnapshotGraphContext(WithQueryView(t.Context(), scope))
	if err != nil {
		t.Fatal(err)
	}
	got := vertexByKey(snapshot.Vertices)
	if len(got) != 2 || got[cold.Key] != cold || got[warm.Key] != warm {
		t.Fatalf("scoped vertices = %+v, want exact cold %+v and warm %+v", got, cold, warm)
	}
}
