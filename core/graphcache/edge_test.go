package graphcache

import (
	"runtime"
	"testing"
	"time"
)

func Test_edgeCache_get(t *testing.T) {
	type args[S comparable] struct {
		tail S
		head S
	}
	type testCase[S comparable] struct {
		name  string
		c     edgeCache[S]
		args  args[S]
		want  float32
		want1 bool
	}
	tests := []testCase[string]{
		{
			name: "edgeCache_get",
			c: edgeCache[string]{
				tf: make(map[vertexID]edgeHeadSet),
			},
			args: args[string]{
				tail: "a",
				head: "b",
			},
			want: 0,
		},
	}
	for i := range tests {
		tt := &tests[i]
		t.Run(tt.name, func(t *testing.T) {
			got, _, got1 := tt.c.getDetailAt(tt.args.tail, tt.args.head, time.Now())
			if got != tt.want {
				t.Errorf("get() = %v, want %v", got, tt.want)
			}
			if got1 != tt.want1 {
				t.Errorf("get() = %v, want %v", got1, tt.want1)
			}
		})
	}
}

func Test_edgeCache_getDetail_noGoroutineForExpired(t *testing.T) {
	c := newEdgeCache[string](time.Minute, newDictionary[string]())
	c.addWithExpiration("a", "b", 1, time.Now().Add(-time.Second))

	before := runtime.NumGoroutine()
	for i := 0; i < 100; i++ {
		if _, _, ok := c.getDetailAt("a", "b", time.Now()); ok {
			t.Fatalf("expected expired edge to report ok=false on iteration %d", i)
		}
	}
	// Goroutine count must not drift upward: previously each call spawned
	// `go c.delete(...)`. Allow a small slack for runtime housekeeping.
	after := runtime.NumGoroutine()
	if after > before+2 {
		t.Fatalf("goroutine count grew: before=%d after=%d", before, after)
	}

	// The edge bucket may still be present until the next flush — that is the
	// intended trade.
	c.flush()
	if got := c.count(); got != 0 {
		t.Fatalf("flush should reclaim expired edge, count=%d", got)
	}
}
