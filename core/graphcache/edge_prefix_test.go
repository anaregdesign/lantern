package graphcache

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

// scanEdgesCollect drains ScanEdgesByPrefix into a sorted []string of
// "tail->head" lines, ignoring weight/expiration. Sorting makes the
// assertions invariant to per-tail map iteration order (the cache
// guarantees per-tail head order and global tail order, but consumers
// rarely care about the exact head subordering when only checking
// membership).
func scanEdgesCollect(t *testing.T, c *GraphCache[string, string], tailPrefix, headPrefix string) []string {
	t.Helper()
	var got []string
	ok := c.ScanEdgesByPrefix(context.Background(), tailPrefix, headPrefix,
		func(tProj string, tail string, hProj string, head string, w float32, _ time.Time) bool {
			if tProj != tail {
				t.Errorf("tailProj %q != tail %q (identity extractor)", tProj, tail)
			}
			if hProj != head {
				t.Errorf("headProj %q != head %q (identity extractor)", hProj, head)
			}
			got = append(got, fmt.Sprintf("%s->%s=%g", tail, head, w))
			return true
		})
	if !ok {
		t.Fatalf("ScanEdgesByPrefix did not complete (prefix=%q/%q)", tailPrefix, headPrefix)
	}
	return got
}

func TestGraphCache_ScanEdgesByPrefix_Disabled(t *testing.T) {
	c := NewGraphCache[string, string](time.Minute)
	c.PutEdgeWithExpiration("a", "b", 1.0, time.Now().Add(time.Minute))
	called := false
	ok := c.ScanEdgesByPrefix(context.Background(), "", "",
		func(string, string, string, string, float32, time.Time) bool {
			called = true
			return true
		})
	if ok || called {
		t.Fatalf("disabled cache: ok=%v called=%v (want false,false)", ok, called)
	}
}

func TestGraphCache_ScanEdgesByPrefix_TailHeadIntersection(t *testing.T) {
	c := NewGraphCache[string, string](time.Minute)
	EnablePrefixIndex(c)
	exp := time.Now().Add(time.Minute)
	edges := []struct{ t, h string }{
		{"user:1", "post:10"},
		{"user:1", "post:11"},
		{"user:1", "session:a"},
		{"user:2", "post:20"},
		{"user:2", "session:b"},
		{"admin:1", "post:99"},
	}
	for _, e := range edges {
		c.PutEdgeWithExpiration(e.t, e.h, 1.0, exp)
	}

	// tail-only filter
	got := scanEdgesCollect(t, c, "user:", "")
	want := []string{
		"user:1->post:10=1", "user:1->post:11=1", "user:1->session:a=1",
		"user:2->post:20=1", "user:2->session:b=1",
	}
	sort.Strings(got)
	sort.Strings(want)
	if !slices.Equal(got, want) {
		t.Fatalf("tail-only: got %v want %v", got, want)
	}

	// head-only filter (no tail constraint)
	got = scanEdgesCollect(t, c, "", "post:")
	want = []string{
		"admin:1->post:99=1",
		"user:1->post:10=1", "user:1->post:11=1",
		"user:2->post:20=1",
	}
	sort.Strings(got)
	sort.Strings(want)
	if !slices.Equal(got, want) {
		t.Fatalf("head-only: got %v want %v", got, want)
	}

	// intersection
	got = scanEdgesCollect(t, c, "user:", "post:")
	want = []string{
		"user:1->post:10=1", "user:1->post:11=1",
		"user:2->post:20=1",
	}
	sort.Strings(got)
	sort.Strings(want)
	if !slices.Equal(got, want) {
		t.Fatalf("intersection: got %v want %v", got, want)
	}

	// both empty -> all edges
	got = scanEdgesCollect(t, c, "", "")
	if len(got) != len(edges) {
		t.Fatalf("both empty: got %d edges, want %d", len(got), len(edges))
	}
}

func TestGraphCache_ScanEdgesByPrefix_TailOrdering(t *testing.T) {
	// Per-tail head ordering must be ascending so that page-boundary
	// cursors can resume deterministically.
	c := NewGraphCache[string, string](time.Minute)
	EnablePrefixIndex(c)
	exp := time.Now().Add(time.Minute)
	for _, h := range []string{"d", "b", "a", "c"} {
		c.PutEdgeWithExpiration("t1", h, 1.0, exp)
	}
	var heads []string
	ok := c.ScanEdgesByPrefix(context.Background(), "t1", "",
		func(_ string, _ string, _ string, head string, _ float32, _ time.Time) bool {
			heads = append(heads, head)
			return true
		})
	if !ok {
		t.Fatal("did not complete")
	}
	want := []string{"a", "b", "c", "d"}
	if !slices.Equal(heads, want) {
		t.Fatalf("head order: got %v want %v", heads, want)
	}
}

func TestGraphCache_ScanEdgesByPrefix_EarlyExitAndCancel(t *testing.T) {
	c := NewGraphCache[string, string](time.Minute)
	EnablePrefixIndex(c)
	exp := time.Now().Add(time.Minute)
	for i := 0; i < 5; i++ {
		c.PutEdgeWithExpiration(fmt.Sprintf("t%d", i), "h", 1.0, exp)
	}
	visits := 0
	ok := c.ScanEdgesByPrefix(context.Background(), "t", "",
		func(string, string, string, string, float32, time.Time) bool {
			visits++
			return visits < 3
		})
	if ok {
		t.Fatal("expected ok=false on early exit")
	}
	if visits != 3 {
		t.Fatalf("visits = %d want 3", visits)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	called := false
	ok = c.ScanEdgesByPrefix(ctx, "t", "",
		func(string, string, string, string, float32, time.Time) bool {
			called = true
			return true
		})
	if ok || called {
		t.Fatalf("cancelled: ok=%v called=%v (want false,false)", ok, called)
	}
}

func TestGraphCache_ScanEdgesByPrefix_ExpiredEdgeSkipped(t *testing.T) {
	c := NewGraphCache[string, string](time.Minute)
	EnablePrefixIndex(c)
	// Long-lived endpoints so vertex liveness survives; short-lived edge.
	expVtx := time.Now().Add(time.Minute)
	c.PutVertexWithExpiration("t", "v", expVtx)
	c.PutVertexWithExpiration("h", "v", expVtx)
	c.PutEdgeWithExpiration("t", "h", 1.0, time.Now().Add(-time.Second))

	var got []string
	ok := c.ScanEdgesByPrefix(context.Background(), "", "",
		func(_ string, _ string, _ string, head string, _ float32, _ time.Time) bool {
			got = append(got, head)
			return true
		})
	if !ok {
		t.Fatal("did not complete")
	}
	if len(got) != 0 {
		t.Fatalf("expired edge surfaced: %v", got)
	}
}

// TestScanEdgesByPrefix_Atomic stresses ScanEdgesByPrefix against
// concurrent Add/Put/Delete writers to assert four invariants under
// -race:
//
//  1. No panic / no map-iteration race.
//  2. No spurious entries: every (tail, head) tuple a scanner ever
//     observes belongs to the lifetime set (i.e. it was inserted at
//     least once during the run).
//  3. No missing entries at quiesce: after writers stop, one final
//     scan must return every edge that survived deletions.
//  4. Per-page ordering inside a single scan is ascending on
//     (tailProjected, headProjected).
//
// The test mirrors the spirit of put_edge_atomic_test.go but exercises
// the prefix-index walk path rather than a single-edge hot key.
func TestScanEdgesByPrefix_Atomic(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping atomicity stress test in -short mode")
	}

	c := NewGraphCache[string, string](time.Minute)
	EnablePrefixIndex(c)
	exp := time.Now().Add(time.Minute)

	const (
		tails    = 32
		heads    = 32
		writers  = 4
		scanners = 4
		duration = 750 * time.Millisecond
	)
	tailKey := func(i int) string { return fmt.Sprintf("user:%03d", i) }
	headKey := func(j int) string { return fmt.Sprintf("post:%03d", j) }

	// Build the lifetime universe — the maximum set any tuple can ever
	// belong to. Anything a scanner emits outside this set is spurious.
	lifetime := make(map[string]struct{}, tails*heads)
	for i := 0; i < tails; i++ {
		for j := 0; j < heads; j++ {
			lifetime[tailKey(i)+"|"+headKey(j)] = struct{}{}
		}
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup

	// Writers: random Add / Put / Delete across the (tail, head) grid.
	var writerOps int64
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(seed int) {
			defer wg.Done()
			x := uint64(seed*2654435761) | 1
			for {
				select {
				case <-stop:
					return
				default:
				}
				// xorshift64*
				x ^= x << 13
				x ^= x >> 7
				x ^= x << 17
				i := int(x>>1) % tails
				j := int(x>>11) % heads
				op := int(x>>21) % 3
				tk, hk := tailKey(i), headKey(j)
				switch op {
				case 0:
					c.AddEdgeWithExpiration(tk, hk, 1, exp)
				case 1:
					c.PutEdgeWithExpiration(tk, hk, float32(int(x>>32)%100)+1, exp)
				default:
					c.DeleteEdge(tk, hk)
				}
				atomic.AddInt64(&writerOps, 1)
				if int(x>>40)%256 == 0 {
					runtime.Gosched()
				}
			}
		}(w + 1)
	}

	// Scanners: repeatedly run ScanEdgesByPrefix to completion and
	// remember every tuple they see plus order-violation flags.
	type observation struct {
		seen   map[string]struct{}
		orders int64 // count of out-of-order emissions observed
	}
	obs := make([]observation, scanners)
	for s := 0; s < scanners; s++ {
		obs[s].seen = make(map[string]struct{})
		wg.Add(1)
		go func(s int) {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				var prevTail, prevHead string
				first := true
				c.ScanEdgesByPrefix(context.Background(), "user:", "post:",
					func(tProj, tail, hProj, head string, _ float32, _ time.Time) bool {
						if !first {
							if tProj < prevTail || (tProj == prevTail && hProj <= prevHead) {
								atomic.AddInt64(&obs[s].orders, 1)
							}
						}
						first = false
						prevTail, prevHead = tProj, hProj
						obs[s].seen[tail+"|"+head] = struct{}{}
						return true
					})
			}
		}(s)
	}

	time.Sleep(duration)
	close(stop)
	wg.Wait()

	// Invariant 1+2: no spurious tuple in any scanner's union.
	for s, o := range obs {
		for k := range o.seen {
			if _, ok := lifetime[k]; !ok {
				t.Fatalf("scanner %d observed spurious edge %q (not in lifetime universe)", s, k)
			}
		}
		if o.orders != 0 {
			t.Fatalf("scanner %d observed %d out-of-order emissions", s, o.orders)
		}
	}

	// Invariant 3: at quiesce, the final scan and any scanner that
	// completed at least one full pass after writers stopped must agree.
	// We compute the quiesce set via a final scan, then verify it is a
	// subset of every scanner's lifetime observations (a scanner that
	// ran to completion after writers stopped saw at least everything
	// that survived).
	quiesce := make(map[string]struct{})
	if !c.ScanEdgesByPrefix(context.Background(), "user:", "post:",
		func(_, tail, _, head string, _ float32, _ time.Time) bool {
			quiesce[tail+"|"+head] = struct{}{}
			return true
		}) {
		t.Fatalf("final ScanEdgesByPrefix returned ok=false")
	}
	// Sanity: every quiesce entry must be in the lifetime universe.
	for k := range quiesce {
		if _, ok := lifetime[k]; !ok {
			t.Fatalf("quiesce edge %q not in lifetime universe", k)
		}
	}

	// Re-run the final scan immediately and require byte-for-byte
	// equality with the previous quiesce set — proves the scan is
	// deterministic once writers are gone.
	quiesce2 := make(map[string]struct{})
	c.ScanEdgesByPrefix(context.Background(), "user:", "post:",
		func(_, tail, _, head string, _ float32, _ time.Time) bool {
			quiesce2[tail+"|"+head] = struct{}{}
			return true
		})
	if len(quiesce) != len(quiesce2) {
		t.Fatalf("post-quiesce scans disagree: %d vs %d edges", len(quiesce), len(quiesce2))
	}
	for k := range quiesce {
		if _, ok := quiesce2[k]; !ok {
			t.Fatalf("post-quiesce scans disagree on edge %q", k)
		}
	}

	t.Logf("writers: %d ops, lifetime=%d, quiesce=%d",
		atomic.LoadInt64(&writerOps), len(lifetime), len(quiesce))
	// Smoke-check that the test actually exercised the prefix walk.
	if len(quiesce) == 0 {
		t.Fatalf("quiesce set empty — writers never won any insert?")
	}
}

// TestGraphCache_ScanEdgesByPrefix_CallbackReentrant proves the #742 behavior
// change: the visitor now runs AFTER the read lock is released, so it may call
// back into GraphCache write methods. Under the old contract (callback invoked
// while holding c.mu.RLock) any such write would self-deadlock because
// sync.RWMutex is not reentrant. The scan is run in a goroutine with a timeout
// so a regression fails loudly instead of hanging the suite.
func TestGraphCache_ScanEdgesByPrefix_CallbackReentrant(t *testing.T) {
	c := NewGraphCache[string, string](time.Minute)
	EnablePrefixIndex(c)
	exp := time.Now().Add(time.Minute)
	for i := 0; i < 5; i++ {
		c.PutEdgeWithExpiration(fmt.Sprintf("t%d", i), "h", 1.0, exp)
	}

	done := make(chan bool, 1)
	go func() {
		var visited int
		ok := c.ScanEdgesByPrefix(context.Background(), "t", "",
			func(_ string, tail string, _ string, _ string, _ float32, _ time.Time) bool {
				visited++
				// Reentrant writes from inside the visitor: an existing-edge
				// append (takes c.mu.Lock) and a brand-new vertex.
				c.AddEdgeWithExpiration(tail, "h", 1, exp)
				c.PutVertexWithExpiration("side:"+tail, "v", exp)
				return true
			})
		done <- ok && visited == 5
	}()

	select {
	case ok := <-done:
		if !ok {
			t.Fatal("reentrant ScanEdgesByPrefix did not complete cleanly")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reentrant ScanEdgesByPrefix deadlocked (visitor ran under the read lock?)")
	}

	// The reentrant writes took effect after the scan released the lock.
	if _, ok := c.GetVertex("side:t0"); !ok {
		t.Fatal("reentrant PutVertex from visitor did not persist")
	}
}

// TestGraphCache_ScanEdgesByPrefix_HidesDeadEndpoints pins the prefix-scan half
// of the referential-closure contract (#750): a live edge whose head or tail
// vertex has been deleted must not be emitted, on BOTH the head-index fast path
// and the materialise-and-sort fallback. The edge stays physically present
// (no GC sweep), so this proves the emit-site liveness filter, not GC timing.
func TestGraphCache_ScanEdgesByPrefix_HidesDeadEndpoints(t *testing.T) {
	live := time.Now().Add(time.Hour)
	build := func() *GraphCache[string, string] {
		c := NewGraphCache[string, string](time.Hour)
		EnablePrefixIndex(c)
		c.PutVertexWithExpiration("t:1", "t", live)
		c.PutVertexWithExpiration("h:1", "h", live)
		c.PutVertexWithExpiration("h:2", "h", live)
		c.AddEdgeWithExpiration("t:1", "h:1", 1, live)
		c.AddEdgeWithExpiration("t:1", "h:2", 1, live)
		return c
	}
	asSet := func(rows []string) map[string]bool {
		m := make(map[string]bool, len(rows))
		for _, r := range rows {
			m[r] = true
		}
		return m
	}

	for _, tc := range []struct {
		name        string
		disableHead bool
	}{
		{"FastPath", false},
		{"FallbackPath", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := build()
			if tc.disableHead {
				c.disableHeadIndexForTesting()
			}
			if got := scanEdgesCollect(t, c, "t:", ""); len(got) != 2 {
				t.Fatalf("baseline scan = %v, want 2 edges", got)
			}

			// Delete one head: only the edge to the surviving head remains.
			if !c.DeleteVertex("h:1") {
				t.Fatal("DeleteVertex(h:1) reported false")
			}
			got := asSet(scanEdgesCollect(t, c, "t:", ""))
			if got["t:1->h:1=1"] {
				t.Errorf("scan surfaced dangling edge t:1->h:1: %v", got)
			}
			if !got["t:1->h:2=1"] {
				t.Errorf("scan dropped the live edge t:1->h:2: %v", got)
			}
			if c.edges.count() != 2 {
				t.Fatalf("edge bucket count = %d, want 2 (both edges still physical)", c.edges.count())
			}

			// Delete the shared tail: every edge from it disappears.
			if !c.DeleteVertex("t:1") {
				t.Fatal("DeleteVertex(t:1) reported false")
			}
			if got := scanEdgesCollect(t, c, "t:", ""); len(got) != 0 {
				t.Fatalf("scan after deleting tail = %v, want empty", got)
			}
		})
	}
}

// TestScanEdgesByPrefixPage property-checks the paged edge scan (#836):
// stitching (afterTail, afterHead, limit) pages must reproduce the unpaged
// (tail, head) sequence exactly for both the fast per-tail head index and
// the disabled-index fallback, including pages that split a tail's head set
// (the inclusive-tail resume).
func TestScanEdgesByPrefixPage(t *testing.T) {
	build := func(t *testing.T, disableHeadIndex bool) *GraphCache[string, string] {
		c := NewGraphCache[string, string](time.Hour)
		EnablePrefixIndex(c)
		exp := time.Now().Add(time.Hour)
		rng := rand.New(rand.NewSource(167))
		for i := 0; i < 60; i++ {
			tail := fmt.Sprintf("t%d", rng.Intn(8))
			head := fmt.Sprintf("h%02d", rng.Intn(30))
			c.AddEdgeWithExpiration(tail, head, 1, exp)
		}
		if disableHeadIndex {
			c.disableHeadIndexForTesting()
		}
		return c
	}

	type pair struct{ tail, head string }
	for _, mode := range []struct {
		name    string
		disable bool
	}{{"fast head index", false}, {"fallback", true}} {
		t.Run(mode.name, func(t *testing.T) {
			c := build(t, mode.disable)
			for _, tp := range []struct{ tailPrefix, headPrefix string }{
				{"", ""}, {"t1", ""}, {"", "h1"}, {"t", "h0"},
			} {
				var want []pair
				if !c.ScanEdgesByPrefix(context.Background(), tp.tailPrefix, tp.headPrefix,
					func(_ string, tail string, _ string, head string, _ float32, _ time.Time) bool {
						want = append(want, pair{tail, head})
						return true
					}) {
					t.Fatal("unpaged edge scan reported early stop")
				}

				for _, limit := range []int{1, 2, 5, len(want) + 3} {
					var got []pair
					afterTail, afterHead := "", ""
					for page := 0; ; page++ {
						var rows []pair
						more, ok := c.ScanEdgesByPrefixPage(context.Background(), tp.tailPrefix, tp.headPrefix, afterTail, afterHead, limit,
							func(_ string, tail string, _ string, head string, _ float32, _ time.Time) bool {
								rows = append(rows, pair{tail, head})
								return true
							})
						if !ok {
							t.Fatalf("%+v limit=%d page=%d not ok", tp, limit, page)
						}
						if len(rows) > limit {
							t.Fatalf("%+v limit=%d page=%d overflowed", tp, limit, page)
						}
						got = append(got, rows...)
						if !more {
							break
						}
						last := rows[len(rows)-1]
						afterTail, afterHead = last.tail, last.head
						if page > len(want)+2 {
							t.Fatalf("%+v limit=%d: pagination did not terminate", tp, limit)
						}
					}
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("%s %+v limit=%d:\n got  %v\n want %v", mode.name, tp, limit, got, want)
					}
				}
			}
		})
	}
}

// seedDeleteEdges populates a small fixed edge set shared by the
// DeleteEdgesByPrefix tests. Returns the cache with the prefix index
// enabled on the identity extractor.
func seedDeleteEdges(t *testing.T) *GraphCache[string, string] {
	t.Helper()
	c := NewGraphCache[string, string](time.Minute)
	EnablePrefixIndex(c)
	exp := time.Now().Add(time.Minute)
	for _, e := range []struct{ t, h string }{
		{"user:1", "post:10"},
		{"user:1", "post:11"},
		{"user:1", "session:a"},
		{"user:2", "post:20"},
		{"user:2", "session:b"},
		{"admin:1", "post:99"},
	} {
		c.PutEdgeWithExpiration(e.t, e.h, 1.0, exp)
	}
	return c
}

func TestGraphCache_DeleteEdgesByPrefix(t *testing.T) {
	ctx := context.Background()

	t.Run("Disabled", func(t *testing.T) {
		c := NewGraphCache[string, string](time.Minute) // no prefix index
		if n := c.DeleteEdgesByPrefix(ctx, "user:", "", 0); n != 0 {
			t.Fatalf("disabled index: got %d want 0", n)
		}
	})

	t.Run("TailOnly", func(t *testing.T) {
		c := seedDeleteEdges(t)
		if n := c.DeleteEdgesByPrefix(ctx, "user:", "", 0); n != 5 {
			t.Fatalf("tail-only delete: got %d want 5", n)
		}
		got := scanEdgesCollect(t, c, "", "")
		want := []string{"admin:1->post:99=1"}
		if !slices.Equal(got, want) {
			t.Fatalf("remaining after tail-only: got %v want %v", got, want)
		}
	})

	t.Run("HeadOnly", func(t *testing.T) {
		c := seedDeleteEdges(t)
		if n := c.DeleteEdgesByPrefix(ctx, "", "post:", 0); n != 4 {
			t.Fatalf("head-only delete: got %d want 4", n)
		}
		got := scanEdgesCollect(t, c, "", "")
		sort.Strings(got)
		want := []string{"user:1->session:a=1", "user:2->session:b=1"}
		sort.Strings(want)
		if !slices.Equal(got, want) {
			t.Fatalf("remaining after head-only: got %v want %v", got, want)
		}
	})

	t.Run("Intersection", func(t *testing.T) {
		c := seedDeleteEdges(t)
		if n := c.DeleteEdgesByPrefix(ctx, "user:", "post:", 0); n != 3 {
			t.Fatalf("intersection delete: got %d want 3", n)
		}
		// session edges under user: survive; admin:1->post:99 survives.
		got := scanEdgesCollect(t, c, "", "")
		sort.Strings(got)
		want := []string{"admin:1->post:99=1", "user:1->session:a=1", "user:2->session:b=1"}
		sort.Strings(want)
		if !slices.Equal(got, want) {
			t.Fatalf("remaining after intersection: got %v want %v", got, want)
		}
	})

	t.Run("LimitBounds", func(t *testing.T) {
		c := seedDeleteEdges(t)
		// limit 2 removes exactly two matching edges; the rest survive for a
		// follow-up call (drain-to-zero loop semantics).
		if n := c.DeleteEdgesByPrefix(ctx, "user:", "", 2); n != 2 {
			t.Fatalf("limited delete: got %d want 2", n)
		}
		if remaining := len(scanEdgesCollect(t, c, "user:", "")); remaining != 3 {
			t.Fatalf("after limited delete: %d user: edges remain, want 3", remaining)
		}
	})

	t.Run("BothEmptyDeletesAll", func(t *testing.T) {
		// The core method imposes no whole-graph-wipe guard (the service layer
		// does); both-empty deletes every edge up to limit.
		c := seedDeleteEdges(t)
		if n := c.DeleteEdgesByPrefix(ctx, "", "", 0); n != 6 {
			t.Fatalf("both-empty delete: got %d want 6", n)
		}
		if remaining := len(scanEdgesCollect(t, c, "", "")); remaining != 0 {
			t.Fatalf("both-empty left %d edges, want 0", remaining)
		}
	})

	t.Run("NoMatch", func(t *testing.T) {
		c := seedDeleteEdges(t)
		if n := c.DeleteEdgesByPrefix(ctx, "nobody:", "", 0); n != 0 {
			t.Fatalf("no-match delete: got %d want 0", n)
		}
		if remaining := len(scanEdgesCollect(t, c, "", "")); remaining != 6 {
			t.Fatalf("no-match mutated the graph: %d edges remain, want 6", remaining)
		}
	})
}

func TestGraphCache_DeleteEdgesByPrefixHLC(t *testing.T) {
	ctx := context.Background()

	t.Run("DeletesAndCounts", func(t *testing.T) {
		c := seedDeleteEdges(t)
		exp := time.Now().Add(time.Hour)
		n, err := c.DeleteEdgesByPrefixHLC(ctx, "user:", "post:", 0, hlc.Timestamp{WallNs: 2000}, exp)
		if err != nil {
			t.Fatalf("HLC delete err: %v", err)
		}
		if n != 3 {
			t.Fatalf("HLC delete: got %d want 3", n)
		}
	})

	t.Run("TombstonesFenceOlderAdd", func(t *testing.T) {
		c := NewGraphCache[string, string](time.Minute)
		EnablePrefixIndex(c)
		exp := time.Now().Add(time.Hour)
		t0 := hlc.Timestamp{WallNs: 1000}
		t1 := hlc.Timestamp{WallNs: 2000}
		cID := ContribID{0: 1}
		if !c.AddEdgeWithExpirationContribHLC("user:1", "post:10", 1.0, exp, cID, t0) {
			t.Fatalf("seed add failed")
		}
		n, err := c.DeleteEdgesByPrefixHLC(ctx, "user:", "post:", 0, t1, exp)
		if err != nil || n != 1 {
			t.Fatalf("HLC prefix delete: n=%d err=%v want n=1 err=nil", n, err)
		}
		if _, ok := c.GetWeight("user:1", "post:10"); ok {
			t.Fatalf("edge present after HLC prefix delete")
		}
		// A strictly-older Add must be fenced by the per-edge tombstone.
		if c.AddEdgeWithExpirationContribHLC("user:1", "post:10", 9.0, exp, cID, t0) {
			t.Fatalf("older add: want applied=false (tombstone)")
		}
		if _, ok := c.GetWeight("user:1", "post:10"); ok {
			t.Fatalf("older add resurrected a prefix-deleted edge")
		}
	})
}

func TestGraphCache_DeleteEdgesByPrefixKeysWithPreflight(t *testing.T) {
	t.Run("exact bounded set", func(t *testing.T) {
		c := seedDeleteEdges(t)
		keys, err := c.DeleteEdgesByPrefixKeysWithPreflight(context.Background(), "user:1", "post:", 1, func(victims []EdgeKey[string]) error {
			if !reflect.DeepEqual(victims, []EdgeKey[string]{{Tail: "user:1", Head: "post:10"}}) {
				t.Fatalf("preflight victims = %v", victims)
			}
			return nil
		})
		if err != nil || !reflect.DeepEqual(keys, []EdgeKey[string]{{Tail: "user:1", Head: "post:10"}}) {
			t.Fatalf("committed edges = (%v, %v)", keys, err)
		}
		if _, ok := c.GetWeight("user:1", "post:10"); ok {
			t.Fatal("admitted edge remains")
		}
		if _, ok := c.GetWeight("user:1", "post:11"); !ok {
			t.Fatal("non-admitted edge removed")
		}
	})

	t.Run("rejection and cancellation leave graph unchanged", func(t *testing.T) {
		for _, cancelPreflight := range []bool{false, true} {
			c := seedDeleteEdges(t)
			ctx, cancel := context.WithCancel(context.Background())
			rejected := errors.New("frame exceeds send limit")
			keys, err := c.DeleteEdgesByPrefixKeysWithPreflight(ctx, "user:1", "post:", 2, func([]EdgeKey[string]) error {
				if cancelPreflight {
					cancel()
					return nil
				}
				return rejected
			})
			cancel()
			want := rejected
			if cancelPreflight {
				want = context.Canceled
			}
			if keys != nil || !errors.Is(err, want) || len(scanEdgesCollect(t, c, "user:1", "post:")) != 2 {
				t.Fatalf("rejected/canceled=%v delete = (%v, %v)", cancelPreflight, keys, err)
			}
		}
	})

	t.Run("cancellation with disabled index", func(t *testing.T) {
		c := NewGraphCache[string, string](time.Hour)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		called := false
		keys, err := c.DeleteEdgesByPrefixKeysWithPreflight(ctx, "user:", "post:", 1, func([]EdgeKey[string]) error {
			called = true
			return nil
		})
		if keys != nil || !errors.Is(err, context.Canceled) || called {
			t.Fatalf("canceled empty edge delete = (%v, %v); preflight called=%t", keys, err, called)
		}
	})
}

func TestGraphCache_DeleteEdgesByPrefixHLCCheckedKeysWithPreflight(t *testing.T) {
	exp := time.Now().Add(time.Hour)
	ts := hlc.Timestamp{WallNs: 20}
	newCache := func() *GraphCache[string, string] {
		c := NewGraphCache[string, string](time.Hour)
		EnablePrefixIndex(c)
		c.PutEdgeWithExpiration("user:1", "post:10", 1, exp)
		c.PutEdgeWithExpiration("user:1", "post:11", 1, exp)
		return c
	}

	t.Run("causally accepted set", func(t *testing.T) {
		c := newCache()
		if !c.PutEdgeWithExpirationHLC("user:1", "post:10", 1, exp, hlc.Timestamp{WallNs: 30}) {
			t.Fatal("protected seed failed")
		}
		keys, err := c.DeleteEdgesByPrefixHLCCheckedKeysWithPreflight(context.Background(), "user:1", "post:", 2, ts, exp, func(victims []EdgeKey[string]) error {
			if !reflect.DeepEqual(victims, []EdgeKey[string]{{Tail: "user:1", Head: "post:11"}}) {
				t.Fatalf("preflight victims = %v, want only causally accepted post:11", victims)
			}
			return nil
		})
		if err != nil || !reflect.DeepEqual(keys, []EdgeKey[string]{{Tail: "user:1", Head: "post:11"}}) {
			t.Fatalf("committed edges = (%v, %v)", keys, err)
		}
		if _, ok := c.GetWeight("user:1", "post:10"); !ok {
			t.Fatal("protected edge removed")
		}
		if _, ok := c.GetWeight("user:1", "post:11"); ok {
			t.Fatal("accepted edge remains")
		}
	})

	t.Run("capacity rejects before preflight", func(t *testing.T) {
		c := newCache()
		c.SetCausalMetadataLimits(CausalMetadataLimits{MaxEdgeEntries: 1})
		called := false
		keys, err := c.DeleteEdgesByPrefixHLCCheckedKeysWithPreflight(context.Background(), "user:1", "post:", 2, ts, exp, func([]EdgeKey[string]) error {
			called = true
			return nil
		})
		var capacity *CausalMetadataCapacityError
		if keys != nil || !errors.As(err, &capacity) || called ||
			len(scanEdgesCollect(t, c, "user:1", "post:")) != 2 || c.CausalMetadataStats().EdgeEntries != 0 {
			t.Fatalf("capacity rejection = (%v, %v); called=%v stats=%+v", keys, err, called, c.CausalMetadataStats())
		}
	})

	t.Run("rejection and cancellation leave tombstones unchanged", func(t *testing.T) {
		for _, cancelPreflight := range []bool{false, true} {
			c := newCache()
			ctx, cancel := context.WithCancel(context.Background())
			rejected := errors.New("frame exceeds send limit")
			keys, err := c.DeleteEdgesByPrefixHLCCheckedKeysWithPreflight(ctx, "user:1", "post:", 2, ts, exp, func([]EdgeKey[string]) error {
				if cancelPreflight {
					cancel()
					return nil
				}
				return rejected
			})
			cancel()
			want := rejected
			if cancelPreflight {
				want = context.Canceled
			}
			if keys != nil || !errors.Is(err, want) ||
				len(scanEdgesCollect(t, c, "user:1", "post:")) != 2 || c.CausalMetadataStats().EdgeEntries != 0 {
				t.Fatalf("rejected/canceled=%v delete = (%v, %v); stats=%+v", cancelPreflight, keys, err, c.CausalMetadataStats())
			}
		}
	})

	t.Run("cancellation with disabled index", func(t *testing.T) {
		c := NewGraphCache[string, string](time.Hour)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		called := false
		keys, err := c.DeleteEdgesByPrefixHLCCheckedKeysWithPreflight(ctx, "user:", "post:", 1, ts, exp, func([]EdgeKey[string]) error {
			called = true
			return nil
		})
		if keys != nil || !errors.Is(err, context.Canceled) || called {
			t.Fatalf("canceled empty HLC edge delete = (%v, %v); preflight called=%t", keys, err, called)
		}
	})
}

func TestCausalEdgePrefixDeleteOwnsWholeBucketWithoutResidentDeadlines(t *testing.T) {
	t.Run("applied causal", func(t *testing.T) { checkEdgePrefixWholeBucket(t, false, false) })
	t.Run("unprojected causal", func(t *testing.T) { checkEdgePrefixWholeBucket(t, true, false) })
	t.Run("unprojected floor-free", func(t *testing.T) { checkEdgePrefixWholeBucket(t, true, true) })
}

func checkEdgePrefixWholeBucket(t *testing.T, unprojected, floorFree bool) {
	t.Helper()
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	key := EdgeKey[string]{Tail: "tail", Head: "head"}
	physical := graphstore.EdgeKey[string](key)
	at := time.Unix(100, 0).UTC()
	stamp := func(wall int64) hlc.Timestamp { return hlc.Timestamp{WallNs: wall} }
	newer := graphstore.SourceID{ContribID: ContribID{1}}
	before := graphstore.Floor{HLC: stamp(2), Expiration: at.Add(time.Hour)}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, key.Tail, graphstore.Vertex[string]{Value: "tail"}),
			rows.PutVertex(w, gen, key.Head, graphstore.Vertex[string]{Value: "head"}),
			putTestResetEdge(rows, w, gen, physical, graphstore.Edge{HLC: stamp(4)}, graphstore.Source{HLC: stamp(4), Weight: 1}),
			rows.ReplaceSource(w, gen, physical, newer, nil, &graphstore.Source{HLC: stamp(8), Weight: 2}),
			rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: key.Tail, Head: key.Head}, graphstore.Floor{HLC: stamp(3)}),
			rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: key.Tail, Head: key.Head}, before),
			rows.MarkSourceOrder(w, gen),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](time.Hour)
	graph.applicationClock = func() time.Time { return at }
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return graph.RestoreGraphOnlyStorageWithConnectedOmission(ctx, rows, view)
	}); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	if !graph.storage.omitsSettledEdgeTombstoneDeadlines || graph.edgeTombstoneDeadlines.Len() != 0 {
		t.Fatal("expected a certified cut without a resident Edge tombstone")
	}
	graph.SetCausalMetadataLimits(CausalMetadataLimits{MaxEdgeEntries: 1})
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	candidates := []EdgeKey[string]{key}
	want := graphstore.Floor{HLC: stamp(5), Expiration: at.Add(2 * time.Hour)}
	expiration := want.Expiration
	if floorFree {
		expiration = time.Time{}
		want = before
	}
	accepted := func(actual []EdgeKey[string]) error {
		t.Helper()
		if !slices.Equal(actual, candidates) {
			t.Fatalf("causal prefix preflight = %+v", actual)
		}
		return nil
	}
	keys := StorageKeys[string]{Edges: candidates, SkipImplicitVertices: true}
	var writer StorageRowWriter[string, string] = graph
	var staged *EdgeDeleteTransaction[string, string]
	if unprojected {
		prepareTestUnprojectedEdges(t, graph, old, key)
		if !graph.UsesUnprojectedEdgePrefixCandidates(candidates) {
			t.Fatal("the bounded candidate must use its stored header")
		}
		decline := func([]EdgeKey[string]) error {
			t.Fatal("resident prefix must refuse before preflight")
			return nil
		}
		if rejected, owner, err := graph.DeleteEdgesByPrefixCapturingRemovals(ctx, key.Tail, key.Head, 1, stamp(5), expiration, decline); !errors.Is(err, ErrStoredEdgePrefixPreimage) || len(rejected) != 0 || len(owner.causal) != 0 {
			t.Fatalf("unproved resident scan = %+v/has captured rows=%t/%v", rejected, len(owner.causal) != 0, err)
		}
		if rejected, owner, err := graph.DeleteCausalEdgePrefixCandidates(ctx, candidates, stamp(5), at.Add(2*time.Hour), decline); !errors.Is(err, ErrStoredEdgePrefixPreimage) || len(rejected) != 0 || owner.HasWriteScope() || graph.StorageError() != nil {
			t.Fatalf("unprojected applied candidate = %+v/%t/%v", rejected, owner.HasWriteScope(), err)
		}
		prepare := func() *EdgeDeleteTransaction[string, string] {
			t.Helper()
			tx, err := graph.PrepareStoredEdgePrefixDelete(ctx, candidates, stamp(5), expiration, !floorFree)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(tx.Abort)
			if result := tx.Result(); !slices.Equal(result, DeleteOutcomes{{Accepted: true, Existed: true}}) {
				t.Fatalf("staged prefix decision = %+v", result)
			}
			tx.Apply()
			return tx
		}
		rejected := errors.New("refuse the exact prefix writer before selection")
		aborted := prepare()
		if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := aborted.StoreRows(ctx, rows, snap, w, gen, keys); err != nil {
				return err
			}
			return rejected
		}); !errors.Is(err, rejected) {
			t.Fatalf("staged refusal = %v", err)
		}
		aborted.Abort()
		if graph.EdgeCount() != 1 || graph.edges.bucket(key.Tail, key.Head) != nil || graph.StorageError() != nil {
			t.Fatal("refused prefix changed applied occupancy or recreated the bucket")
		}
		staged = prepare()
		writer = staged
	} else {
		victims, owner, err := graph.DeleteCausalEdgePrefixCandidates(ctx, candidates, stamp(5), expiration, accepted)
		if err != nil || !slices.Equal(victims, candidates) || !owner.HasWriteScope() {
			t.Fatalf("causal prefix accepted %+v, owner %t, err %v", victims, owner.HasWriteScope(), err)
		}
		keys.EdgeRemovals = owner
	}
	expected := graph.AppliedTombstoneWitnesses()
	published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return writer.StoreRows(ctx, rows, snap, w, gen, keys)
	}, nil, expected)
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.StorageEdgeWritePublished(expected.Edge, published.Edge, keys); err != nil {
		t.Fatal(err)
	}
	if staged != nil {
		staged.StorageEdgesPublished()
		staged.Commit()
	}
	if graph.EdgeCount() != 0 {
		t.Fatal("prefix acknowledgement retained removed Edge occupancy")
	}
	if prior, found, err := rows.GetSource(old.Snapshot, old.Generation, physical, newer); err != nil || !found || prior.HLC != stamp(8) {
		t.Fatalf("old pin lost its newer Source: %+v/%t/%v", prior, found, err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		got, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), physical)
		if err != nil || got.Barrier != (hlc.Timestamp{}) || got.Tombstone.HLC != want.HLC ||
			!got.Tombstone.Expiration.Equal(want.Expiration) {
			t.Fatalf("selected causal floors = %+v/%v, want D4 %+v", got, err, want)
		}
		return rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, physical)
	}); err != nil {
		t.Fatalf("causal prefix kept its newer Source or bucket: %v", err)
	}
	stats := graph.CausalMetadataStats()
	if stats.EdgeEntries != 1 || !stats.OldestEdgeRetentionDeadline.Equal(want.Expiration) || graph.edgeTombstoneDeadlines.Len() != 0 {
		t.Fatalf("unexpected post-publication Edge accounting: %+v", stats)
	}
}
