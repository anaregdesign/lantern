package lru

import (
	"math"
	"testing"
)

func TestCacheLimitsAndRecency(t *testing.T) {
	c := New[string, int](3, 8)
	if !c.Put("a", 1, 3) || !c.Put("b", 2, 3) || !c.Put("c", 3, 2) {
		t.Fatal("initial entries did not fit")
	}
	if value, ok := c.Get("a"); !ok || value != 1 {
		t.Fatalf("get a = %d, %v", value, ok)
	}
	if !c.Put("d", 4, 4) {
		t.Fatal("candidate should fit after eviction")
	}
	for _, key := range []string{"b", "c"} {
		if _, ok := c.Get(key); ok {
			t.Errorf("retained least-recently-used key %q", key)
		}
	}
	if got := c.Stats(); got != (Stats{Entries: 2, Bytes: 7, Hits: 1, Misses: 2, Evictions: 2}) {
		t.Fatalf("stats = %+v", got)
	}

	c = New[string, int](2, 100)
	c.Put("a", 1, 1)
	c.Put("b", 2, 1)
	c.Put("c", 3, 1)
	if _, ok := c.Get("a"); ok {
		t.Fatal("entry limit did not evict the oldest key")
	}
}

func TestCacheReplaceAndInvalidate(t *testing.T) {
	c := New[string, *int](2, 10)
	before, after := 1, 2
	c.Put("a", &before, 4)
	c.Put("b", nil, 6)
	held, _ := c.Get("a")
	if !c.Put("a", &after, 4) || c.Stats().Evictions != 0 {
		t.Fatal("replacing a within its charge evicted b")
	}
	if v, ok := c.Get("a"); !ok || v != &after || held != &before {
		t.Fatal("replacement changed the borrowed value")
	}
	if c.Put("a", &before, 11) || c.Put("new", nil, 11) {
		t.Fatal("oversized writes were admitted")
	}
	if _, ok := c.Get("a"); ok {
		t.Fatal("oversized replacement left a stale value")
	}
	if v, ok := c.Get("b"); !ok || v != nil {
		t.Fatal("oversized writes displaced an unrelated nil value")
	}
	if !c.Delete("b") || c.Delete("b") {
		t.Fatal("expected one successful invalidation")
	}
	if got := c.Stats(); got.Entries != 0 || got.Bytes != 0 || got.Rejected != 2 || got.Invalidations != 2 {
		t.Fatalf("stats = %+v", got)
	}
}

func TestCacheBudgetNeverWraps(t *testing.T) {
	c := New[string, string](2, math.MaxUint64)
	c.Put("huge", "old", math.MaxUint64)
	c.Put("small", "new", 1)
	if v, ok := c.Get("small"); !ok || v != "new" {
		t.Fatal("latest record was not retained")
	}
	if got := c.Stats(); got.Bytes != 1 || got.Entries != 1 || got.Evictions != 1 {
		t.Fatalf("stats = %+v", got)
	}
	var disabled Cache[string, string]
	if disabled.Put("key", "value", 0) {
		t.Fatal("zero cache retained an entry")
	}
	if v, ok := disabled.Get("key"); ok || v != "" {
		t.Fatalf("zero cache get = %q, %v", v, ok)
	}
}

func TestCacheInspectionAndBatchInvalidation(t *testing.T) {
	c := New[string, int](3, 10)
	c.Put("a", 1, 1)
	c.Put("b", 2, 1)
	if got, found := c.Peek("a"); !found || got != 1 {
		t.Fatalf("peek = %d, %v", got, found)
	}
	c.Put("c", 3, 1)
	c.Put("d", 4, 1)
	if _, found := c.Peek("a"); found {
		t.Fatal("peek changed recency")
	}
	c.DeleteIf(func(_ string, value int) bool { return value%2 == 0 })
	if got := c.Stats(); got != (Stats{Entries: 1, Bytes: 1, Evictions: 1, Invalidations: 2}) {
		t.Fatalf("stats = %+v", got)
	}
	if value, ok := c.Get("c"); !ok || value != 3 {
		t.Fatalf("get remaining = %d, %v", value, ok)
	}
}
