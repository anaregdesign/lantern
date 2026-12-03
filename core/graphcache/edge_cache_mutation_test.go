package graphcache

import (
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
)

func Test_edgeCache_delete(t *testing.T) {
	type args[S comparable] struct {
		tail S
		head S
	}
	type testCase[S comparable] struct {
		name string
		c    edgeCache[S]
		args args[S]
	}
	tests := []testCase[string]{
		{
			name: "edgeCache_delete",
			c: edgeCache[string]{
				tf: make(map[vertexID]edgeHeadSet),
			},
			args: args[string]{
				tail: "a",
				head: "b",
			},
		},
	}
	for i := range tests {
		tt := &tests[i]
		t.Run(tt.name, func(t *testing.T) {
			tt.c.delete(tt.args.tail, tt.args.head)
		})
	}
}

func Test_edgeCache_set(t *testing.T) {
	type args[S comparable] struct {
		tail S
		head S
		w    float32
	}
	type testCase[S comparable] struct {
		name string
		c    edgeCache[S]
		args args[S]
	}
	tests := []testCase[string]{
		{
			name: "edgeCache_set",
			c: edgeCache[string]{
				tf: make(map[vertexID]edgeHeadSet),
				df: make(map[vertexID]int),
			},
			args: args[string]{
				tail: "a",
				head: "b",
				w:    1,
			},
		},
	}
	for i := range tests {
		tt := &tests[i]
		t.Run(tt.name, func(t *testing.T) {
			tt.c.add(tt.args.tail, tt.args.head, tt.args.w)
		})
	}
}

func Test_edgeCache_setWithExpiration(t *testing.T) {
	type args[S comparable] struct {
		tail       S
		head       S
		w          float32
		expiration time.Time
	}
	type testCase[S comparable] struct {
		name string
		c    edgeCache[S]
		args args[S]
	}
	tests := []testCase[string]{
		{
			name: "edgeCache_setWithExpiration",
			c: edgeCache[string]{
				tf: make(map[vertexID]edgeHeadSet),
				df: make(map[vertexID]int),
			},
			args: args[string]{
				tail: "a",
				head: "b",
				w:    1,
			},
		},
	}
	for i := range tests {
		tt := &tests[i]
		t.Run(tt.name, func(t *testing.T) {
			tt.c.addWithExpiration(tt.args.tail, tt.args.head, tt.args.w, tt.args.expiration)
		})
	}
}

func Test_edgeCache_setWithTTL(t *testing.T) {
	type args[S comparable] struct {
		tail S
		head S
		w    float32
		ttl  time.Duration
	}
	type testCase[S comparable] struct {
		name string
		c    edgeCache[S]
		args args[S]
	}
	tests := []testCase[string]{
		{
			name: "edgeCache_setWithTTL",
			c: edgeCache[string]{
				tf: make(map[vertexID]edgeHeadSet),
				df: make(map[vertexID]int),
			},
			args: args[string]{
				tail: "a",
				head: "b",
				w:    1,
				ttl:  time.Second,
			},
		},
	}
	for i := range tests {
		tt := &tests[i]
		t.Run(tt.name, func(t *testing.T) {
			tt.c.addWithTTL(tt.args.tail, tt.args.head, tt.args.w, tt.args.ttl)
		})
	}
}

// Test_edgeCache_putWithExpiration_inPlaceReplace verifies the local PutEdge
// path replaces an existing edge in place (weight.replace) instead of
// delete+add, so the dict refcounts and df stay stable across a replace and a
// concurrent lock-free reader never sees the bucket vanish (#740).
func Test_edgeCache_putWithExpiration_inPlaceReplace(t *testing.T) {
	d := newDictionary[string]()
	c := newEdgeCache[string](time.Minute, d)
	exp := time.Now().Add(time.Hour)

	created, tailID, headID, _ := c.putWithExpiration("a", "b", 1, exp)
	if !created {
		t.Fatalf("first putWithExpiration created=false, want true")
	}
	// Replace the same edge: must reuse the bucket (created=false), the same
	// ids, leave a single contribution, and not churn dict refcounts.
	refTail := d.refcount[tailID]
	refHead := d.refcount[headID]
	created2, tailID2, headID2, _ := c.putWithExpiration("a", "b", 5, exp)
	if created2 {
		t.Fatalf("replace reported created=true, want false")
	}
	if tailID2 != tailID || headID2 != headID {
		t.Fatalf("replace returned different ids: (%d,%d) vs (%d,%d)", tailID2, headID2, tailID, headID)
	}
	if d.refcount[tailID] != refTail || d.refcount[headID] != refHead {
		t.Fatalf("replace churned dict refcounts: tail %d->%d head %d->%d",
			refTail, d.refcount[tailID], refHead, d.refcount[headID])
	}
	if got, _, ok := c.getDetailAt("a", "b", time.Now()); !ok || got != 5 {
		t.Fatalf("after replace getDetail = (%v,%v), want (5,true)", got, ok)
	}
}

// Test_edgeCache_addExistingContribByIDAt covers the id-keyed existing-edge
// append used by the GraphCache hot write path: it appends additively to a
// present bucket, reports ok=false when the bucket is absent (so the caller
// falls back to the locked slow path), honors ContribID dedup, and returns
// the post-apply live weight sum (#897).
func Test_edgeCache_addExistingContribByIDAt(t *testing.T) {
	d := newDictionary[string]()
	c := newEdgeCache[string](time.Minute, d)
	exp := time.Now().Add(time.Minute)
	now := time.Now()

	created, tailID, headID, applied, effective := c.addWithExpirationContribAt("a", "b", 2, exp, ContribID{}, now)
	if !created || !applied {
		t.Fatalf("setup add: created=%v applied=%v, want true true", created, applied)
	}
	if effective != 2 {
		t.Fatalf("setup effective = %v, want 2", effective)
	}

	t.Run("existing bucket appends additively", func(t *testing.T) {
		applied, effective, ok := c.addExistingContribByIDAt(tailID, headID, 3, exp, ContribID{}, now)
		if !ok || !applied {
			t.Fatalf("addExistingContribByIDAt = (applied=%v ok=%v), want (true true)", applied, ok)
		}
		if effective != 5 {
			t.Fatalf("effective = %v, want 5", effective)
		}
		if w, _, present := c.getDetailAt("a", "b", time.Now()); !present || w != 5 {
			t.Fatalf("weight after append = %v present=%v, want 5 true", w, present)
		}
	})

	t.Run("missing bucket returns ok=false", func(t *testing.T) {
		missing := d.intern("z")
		applied, _, ok := c.addExistingContribByIDAt(tailID, missing, 1, exp, ContribID{}, now)
		if ok || applied {
			t.Fatalf("addExistingContribByIDAt on missing bucket = (applied=%v ok=%v), want (false false)", applied, ok)
		}
	})

	t.Run("contribID dedup at edge layer reports live sum", func(t *testing.T) {
		var id ContribID
		id[0] = 0x42
		if applied, effective, ok := c.addExistingContribByIDAt(tailID, headID, 1, exp, id, now); !ok || !applied || effective != 6 {
			t.Fatalf("first contrib = (applied=%v ok=%v effective=%v), want (true true 6)", applied, ok, effective)
		}
		// Replay: deduped no-op still returns the current live sum, not a
		// stale or double-counted value.
		if applied, effective, ok := c.addExistingContribByIDAt(tailID, headID, 1, exp, id, now); !ok || applied || effective != 6 {
			t.Fatalf("replay contrib = (applied=%v ok=%v effective=%v), want (false true 6)", applied, ok, effective)
		}
	})
}

// Test_edgeCache_edgeCount is the parity property for the O(1) bucket
// counter (#838): after every mutation mix — additive creates (with and
// without dict, with and without ContribID), LWW puts, in-place put
// replaces, deletes, zero-weight flushes, and keep-predicate sweeps — the
// counter must equal a fresh O(E) walk of tf.
func Test_edgeCache_edgeCount(t *testing.T) {
	walk := func(c *edgeCache[string]) int {
		c.mu.RLock()
		defer c.mu.RUnlock()
		n := 0
		for _, heads := range c.tf {
			n += heads.count()
		}
		return n
	}
	check := func(t *testing.T, c *edgeCache[string], want int) {
		t.Helper()
		if got := c.count(); got != want {
			t.Fatalf("count() = %d, want %d", got, want)
		}
		if got := walk(c); got != c.edgeCount {
			t.Fatalf("edgeCount = %d, walk = %d", c.edgeCount, got)
		}
		tails, edges := c.corpusStats()
		if edges != want || tails != len(c.tf) {
			t.Fatalf("corpusStats = (%d, %d), want (%d, %d)", tails, edges, len(c.tf), want)
		}
	}

	t.Run("create paths and deletes agree with the walk", func(t *testing.T) {
		c := newEdgeCache[string](time.Minute, newDictionary[string]())
		exp := time.Now().Add(time.Minute)

		c.addWithExpiration("a", "b", 1, exp) // additive create
		c.addWithExpiration("a", "b", 1, exp) // existing bucket: no change
		c.putWithExpiration("a", "c", 1, exp) // put create
		c.putWithExpiration("a", "c", 2, exp) // in-place replace: no change
		c.addWithExpirationContribAt("b", "c", 1, exp, ContribID{1}, time.Now())
		c.addWithExpirationContribAt("b", "c", 1, exp, ContribID{1}, time.Now()) // deduped: no change
		c.putWithExpirationHLC("c", "a", 1, exp, hlc.Timestamp{WallNs: 1})
		check(t, c, 4)

		if removed, _, _ := c.delete("a", "b"); removed == nil {
			t.Fatal("delete(a,b) = false")
		}
		if removed, _, _ := c.delete("a", "b"); removed != nil {
			t.Fatal("double delete(a,b) = true")
		}
		check(t, c, 3)
	})

	t.Run("dict-nil test caches keep parity", func(t *testing.T) {
		// Without a dict every endpoint resolves to vertexID 0, so all edges
		// collapse into the single (0, 0) bucket — the pre-existing dict-nil
		// degenerate shape. The counter must track that reality (one bucket),
		// not the logical key pairs.
		c := newEdgeCache[string](time.Minute, nil)
		exp := time.Now().Add(time.Minute)
		c.addWithExpiration("a", "b", 1, exp)
		c.addWithExpiration("a", "c", 1, exp)
		check(t, c, 1)
	})

	t.Run("zero-weight flush and keep-predicate sweep decrement", func(t *testing.T) {
		c := newEdgeCache[string](time.Minute, newDictionary[string]())
		live := time.Now().Add(time.Minute)
		dead := time.Now().Add(-time.Minute)

		c.addWithExpiration("a", "b", 1, dead) // fully decayed
		c.addWithExpiration("a", "c", 1, live)
		c.addWithExpiration("d", "e", 1, live)
		check(t, c, 3)

		if removed := c.flush(); removed != 1 {
			t.Fatalf("flush removed %d, want 1", removed)
		}
		check(t, c, 2)

		// Sweep away everything whose tail is "d" via the keep predicate.
		dID, ok := c.dict.lookup("d")
		if !ok {
			t.Fatal("dict.lookup(d) miss")
		}
		zero, dangling, _ := c.flushFunc(func(tail, _ vertexID) bool { return tail != dID }, nil)
		if zero != 0 || dangling != 1 {
			t.Fatalf("flushFunc = (%d, %d), want (0, 1)", zero, dangling)
		}
		check(t, c, 1)
	})
}
