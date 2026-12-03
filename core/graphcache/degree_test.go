package graphcache

import (
	"context"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

// degreeKeys projects a []DegreeEntry into its key sequence so ordering
// assertions read cleanly.
func degreeKeys(entries []DegreeEntry[string]) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.Key
	}
	return out
}

// newDegreeGraph builds a small fixed graph whose per-direction degrees are all
// distinct, so top-k ordering is unambiguous. Vertices n:a..n:d are the ranking
// candidates under prefix "n:"; x:1/x:2 sit outside the prefix and exercise
// out-edges leaving the namespace and in-edges entering it.
//
//	OUT (count/weight)          IN (count/weight)         BOTH (count/weight)
//	n:a 3 / 7                   n:a 1 / 1                 n:a 4 / 8
//	n:b 1 / 1                   n:b 1 / 1                 n:b 2 / 2
//	n:c 0 / 0                   n:c 3 / 11                n:c 3 / 11
//	n:d 0 / 0                   n:d 0 / 0                 n:d 0 / 0
func newDegreeGraph(t *testing.T) *GraphCache[string, string] {
	t.Helper()
	c := NewGraphCache[string, string](time.Minute)
	EnablePrefixIndex(c)
	exp := time.Now().Add(time.Minute)
	for _, k := range []string{"n:a", "n:b", "n:c", "n:d", "x:1", "x:2"} {
		c.PutVertexWithExpiration(k, "v", exp)
	}
	edges := []struct {
		tail, head string
		w          float32
	}{
		{"n:a", "n:b", 1},
		{"n:a", "n:c", 2},
		{"n:a", "x:1", 4},
		{"n:b", "n:c", 1},
		{"x:2", "n:c", 8},
		{"x:2", "n:a", 1},
	}
	for _, e := range edges {
		c.PutEdgeWithExpiration(e.tail, e.head, e.w, exp)
	}
	return c
}

func TestGraphCache_TopVerticesByDegree(t *testing.T) {
	t.Run("OutByCount", func(t *testing.T) {
		c := newDegreeGraph(t)
		got := c.TopVerticesByDegree("n:", 2, DegreeOut, false)
		if want := []string{"n:a", "n:b"}; !slices.Equal(degreeKeys(got), want) {
			t.Fatalf("keys = %v, want %v", degreeKeys(got), want)
		}
		if got[0].Degree != 3 || got[0].WeightedDegree != 7 {
			t.Errorf("n:a = {%d,%g}, want {3,7}", got[0].Degree, got[0].WeightedDegree)
		}
		if got[1].Degree != 1 || got[1].WeightedDegree != 1 {
			t.Errorf("n:b = {%d,%g}, want {1,1}", got[1].Degree, got[1].WeightedDegree)
		}
	})

	t.Run("OutByWeight", func(t *testing.T) {
		c := newDegreeGraph(t)
		got := c.TopVerticesByDegree("n:", 2, DegreeOut, true)
		if want := []string{"n:a", "n:b"}; !slices.Equal(degreeKeys(got), want) {
			t.Fatalf("keys = %v, want %v", degreeKeys(got), want)
		}
		if got[0].WeightedDegree != 7 {
			t.Errorf("n:a weighted = %g, want 7", got[0].WeightedDegree)
		}
	})

	t.Run("InByCount", func(t *testing.T) {
		c := newDegreeGraph(t)
		got := c.TopVerticesByDegree("n:", 1, DegreeIn, false)
		if len(got) != 1 || got[0].Key != "n:c" || got[0].Degree != 3 {
			t.Fatalf("in top-1 = %+v, want n:c degree 3", got)
		}
		if got[0].WeightedDegree != 11 {
			t.Errorf("n:c weighted in = %g, want 11", got[0].WeightedDegree)
		}
	})

	t.Run("InByWeight", func(t *testing.T) {
		c := newDegreeGraph(t)
		got := c.TopVerticesByDegree("n:", 1, DegreeIn, true)
		if len(got) != 1 || got[0].Key != "n:c" || got[0].WeightedDegree != 11 {
			t.Fatalf("in top-1 weighted = %+v, want n:c weight 11", got)
		}
	})

	t.Run("BothByCount", func(t *testing.T) {
		c := newDegreeGraph(t)
		got := c.TopVerticesByDegree("n:", 3, DegreeBoth, false)
		if want := []string{"n:a", "n:c", "n:b"}; !slices.Equal(degreeKeys(got), want) {
			t.Fatalf("keys = %v, want %v", degreeKeys(got), want)
		}
		if got[0].Degree != 4 || got[1].Degree != 3 || got[2].Degree != 2 {
			t.Errorf("degrees = %d,%d,%d, want 4,3,2", got[0].Degree, got[1].Degree, got[2].Degree)
		}
	})

	t.Run("BothByWeight", func(t *testing.T) {
		c := newDegreeGraph(t)
		got := c.TopVerticesByDegree("n:", 2, DegreeBoth, true)
		if want := []string{"n:c", "n:a"}; !slices.Equal(degreeKeys(got), want) {
			t.Fatalf("keys = %v, want %v", degreeKeys(got), want)
		}
		if got[0].WeightedDegree != 11 || got[1].WeightedDegree != 8 {
			t.Errorf("weights = %g,%g, want 11,8", got[0].WeightedDegree, got[1].WeightedDegree)
		}
	})

	t.Run("KClampZeroReturnsNil", func(t *testing.T) {
		c := newDegreeGraph(t)
		if got := c.TopVerticesByDegree("n:", 0, DegreeOut, false); got != nil {
			t.Errorf("k=0 = %v, want nil", got)
		}
	})

	t.Run("ZeroDegreeCandidatesSurfaceOnlyWhenRoomRemains", func(t *testing.T) {
		c := newDegreeGraph(t)
		got := c.TopVerticesByDegree("n:", 4, DegreeOut, false)
		if len(got) != 4 {
			t.Fatalf("k=4 returned %d entries, want 4", len(got))
		}
		if want := []string{"n:a", "n:b", "n:c", "n:d"}; !slices.Equal(degreeKeys(got), want) {
			t.Errorf("keys = %v, want %v", degreeKeys(got), want)
		}
		if got[2].Degree != 0 || got[3].Degree != 0 {
			t.Errorf("tail degrees = %d,%d, want 0,0", got[2].Degree, got[3].Degree)
		}
	})

	t.Run("PrefixIsolation", func(t *testing.T) {
		c := newDegreeGraph(t)
		got := c.TopVerticesByDegree("n:", 10, DegreeBoth, false)
		for _, e := range got {
			if e.Key == "x:1" || e.Key == "x:2" {
				t.Errorf("prefix n: leaked out-of-namespace vertex %q", e.Key)
			}
		}
	})

	t.Run("DisabledIndexReturnsNil", func(t *testing.T) {
		c := NewGraphCache[string, string](time.Minute)
		c.PutVertex("n:a", "v")
		c.AddEdge("n:a", "n:b", 1)
		if got := c.TopVerticesByDegree("n:", 5, DegreeOut, false); got != nil {
			t.Errorf("disabled prefix index = %v, want nil", got)
		}
	})

	t.Run("EmptyPrefixMatchReturnsNil", func(t *testing.T) {
		c := newDegreeGraph(t)
		if got := c.TopVerticesByDegree("zzz:", 5, DegreeOut, false); got != nil {
			t.Errorf("no-match prefix = %v, want nil", got)
		}
	})
}

type degreeTestKey string

func (degreeTestKey) String() string { return "same display name" }

func TestGraphCache_DegreeTieUsesOriginalKeyBytes(t *testing.T) {
	c := NewGraphCache[degreeTestKey, string](0)
	EnablePrefixIndex(c)
	for _, key := range []degreeTestKey{"v:猫", "v:b", "v:a\x00", "v:a"} {
		if err := c.PutVertexWithExpiration(key, "v", time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	got := c.TopVerticesByDegree("v:", 2, DegreeOut, true)
	if len(got) != 2 || got[0].Key != "v:a" || got[1].Key != "v:a\x00" {
		t.Fatalf("tied keys = %#v", got)
	}
}

func TestDegreeRankingNumericBoundaries(t *testing.T) {
	// Counts above 2^53 have distinct integer ranks even when they round to
	// the same float64. Recovered non-finite weights also have a stable order.
	candidates := []DegreeEntry[string]{
		{Key: "b", Degree: 1<<53 + 1, WeightedDegree: math.NaN()},
		{Key: "c", Degree: 1 << 53, WeightedDegree: math.Inf(-1)},
		{Key: "a", Degree: 1 << 53, WeightedDegree: math.NaN()},
		{Key: "d", Degree: 0, WeightedDegree: math.Inf(1)},
	}
	for _, tc := range []struct {
		weighted bool
		want     []string
	}{{false, []string{"b", "a", "c"}}, {true, []string{"d", "c", "a"}}} {
		ranking := degreeRanking[string]{limit: 3, weighted: tc.weighted, keyBytes: func(key string) string { return key }}
		for _, entry := range candidates {
			ranking.add(entry)
		}
		if got := degreeKeys(ranking.sorted()); !slices.Equal(got, tc.want) {
			t.Errorf("weighted=%t: keys = %v, want %v", tc.weighted, got, tc.want)
		}
	}
}

// TestGraphCache_TopVerticesByDegree_LiveVisibility pins the #750 rule: an edge
// whose endpoint vertex is no longer live stops contributing to either
// endpoint's degree, and a dead vertex is not itself a candidate.
func TestGraphCache_TopVerticesByDegree_LiveVisibility(t *testing.T) {
	c := newDegreeGraph(t)

	// Baseline: n:a out-degree counts all three of its out-edges.
	if got := c.TopVerticesByDegree("n:", 1, DegreeOut, false); len(got) != 1 || got[0].Degree != 3 {
		t.Fatalf("baseline out top-1 = %+v, want n:a degree 3", got)
	}

	// Delete n:b: it is both a head of n:a and a tail into n:c. n:a's edge to
	// the now-dead head must stop counting (out-degree 3 -> 2), n:c's in-edge
	// from the dead tail must stop counting (in-degree 3 -> 2), and n:b itself
	// must drop out of the candidate set.
	c.DeleteVertex("n:b")

	out := c.TopVerticesByDegree("n:", 1, DegreeOut, false)
	if len(out) != 1 || out[0].Key != "n:a" || out[0].Degree != 2 {
		t.Errorf("after delete, out top-1 = %+v, want n:a degree 2", out)
	}
	in := c.TopVerticesByDegree("n:", 1, DegreeIn, false)
	if len(in) != 1 || in[0].Key != "n:c" || in[0].Degree != 2 {
		t.Errorf("after delete, in top-1 = %+v, want n:c degree 2", in)
	}
	for _, e := range c.TopVerticesByDegree("n:", 10, DegreeBoth, false) {
		if e.Key == "n:b" {
			t.Errorf("deleted vertex n:b is still a ranking candidate")
		}
	}
}

// Concurrent ranking and writes must make progress and return bounded results.
func TestGraphCache_TopVerticesByDegree_ConcurrentWrites(t *testing.T) {
	c := NewGraphCache[string, string](time.Minute)
	EnablePrefixIndex(c)
	exp := time.Now().Add(time.Hour)
	for i := 0; i < 64; i++ {
		c.PutVertexWithExpiration("user:"+strconv.Itoa(i), "v", exp)
	}
	c.PutVertexWithExpiration("hub", "v", exp)

	var stop atomic.Bool
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { // writer: churn edges into the candidates
		defer wg.Done()
		for i := 0; !stop.Load(); i++ {
			head := "user:" + strconv.Itoa(i%64)
			c.AddEdgesWithExpiration([]EdgeItem[string]{{Tail: "hub", Head: head, Weight: 1, Expiration: exp}})
		}
	}()
	go func() { // deleter
		defer wg.Done()
		for i := 0; !stop.Load(); i++ {
			c.DeleteEdge("hub", "user:"+strconv.Itoa(i%64))
		}
	}()

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		for _, dir := range []DegreeDirection{DegreeOut, DegreeIn, DegreeBoth} {
			got := c.TopVerticesByDegree("user:", 10, dir, true)
			if len(got) > 10 {
				t.Errorf("dir %v: %d entries, want <= 10", dir, len(got))
			}
			for _, e := range got {
				if !strings.HasPrefix(e.Key, "user:") {
					t.Errorf("dir %v: entry %q escaped the prefix", dir, e.Key)
				}
			}
		}
	}
	stop.Store(true)
	wg.Wait()
}

// The IN walk scans all retained pairs but folds only candidate-incident
// weights and stores one accumulator per candidate.
func BenchmarkTopVerticesByDegree_InNarrowPrefix(b *testing.B) {
	c := NewGraphCache[string, string](time.Minute)
	EnablePrefixIndex(c)
	exp := time.Now().Add(time.Hour)
	// 100k edges NOT touching the ranked prefix + a 50-vertex target namespace.
	for i := 0; i < 100_000; i++ {
		c.AddEdgesWithExpiration([]EdgeItem[string]{{Tail: "noise:" + strconv.Itoa(i), Head: "sink", Weight: 1, Expiration: exp}})
	}
	for i := 0; i < 50; i++ {
		k := "user:" + strconv.Itoa(i)
		c.PutVertexWithExpiration(k, "v", exp)
		c.AddEdgesWithExpiration([]EdgeItem[string]{{Tail: "seed", Head: k, Weight: 1, Expiration: exp}})
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c.TopVerticesByDegree("user:", 10, DegreeIn, true)
	}
}

func BenchmarkDegreeWeightProfiles(b *testing.B) {
	for _, profile := range []struct {
		name          string
		nodes, fanout int
		mixed         bool
	}{
		{"Low", 8, 2, false},
		{"Broad", 512, 16, false},
		{"BroadMixedExponents", 512, 16, true},
	} {
		b.Run(profile.name, func(b *testing.B) {
			c := NewGraphCache[string, string](time.Hour)
			EnablePrefixIndex(c)
			for i := range profile.nodes {
				if err := c.PutVertexWithExpiration("v:"+strconv.Itoa(i), "v", time.Time{}); err != nil {
					b.Fatal(err)
				}
			}
			for i := range profile.nodes {
				for j := range profile.fanout {
					w := float32(1+(i+j)%15) / 8
					if profile.mixed {
						w = []float32{math.MaxFloat32, 1, -math.MaxFloat32, math.SmallestNonzeroFloat32}[j%4]
					}
					c.AddEdgeWithExpiration("v:"+strconv.Itoa(i), "v:"+strconv.Itoa((i+j+1)%profile.nodes), w, time.Time{})
				}
			}
			b.ReportAllocs()
			for b.Loop() {
				c.TopVerticesByDegree("v:", 10, DegreeBoth, true)
			}
		})
	}
}

func TestDegreeCanonicalFoldMatchesStored(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	}()
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}

	ram := NewGraphCache[string, string](time.Hour)
	EnablePrefixIndex(ram)
	now := time.Now().Add(time.Minute)
	applicationNow := now.Add(-time.Hour)
	ram.applicationClock = func() time.Time { return applicationNow }
	vertices := make(map[string]time.Time)
	var edges []EdgeItem[string]
	add := func(tail, head string, weight float32, expiry time.Time) {
		vertices[tail] = time.Time{}
		vertices[head] = time.Time{}
		edges = append(edges, EdgeItem[string]{Tail: tail, Head: head, Weight: weight, Expiration: expiry})
	}
	fold3 := []float32{1e30, -1e30, 1}
	fold4 := []float32{1e30, 1, -1e30, 10}
	addDirections := func(key string, out, in []float32) {
		neighbors := []string{"a", "a\x00", "z", "猫"}
		// Seed in reverse; fold order must use original keys rather than IDs.
		for i := len(out) - 1; i >= 0; i-- {
			add(key, "out:"+neighbors[i], out[i], time.Time{})
		}
		for i := len(in) - 1; i >= 0; i-- {
			add("in:"+neighbors[i], key, in[i], time.Time{})
		}
	}
	for _, key := range []string{"rank:finite1:c", "rank:finite1:b", "rank:finite1:a"} {
		addDirections(key, fold3, fold3)
	}
	const four = "rank:finite2:a"
	addDirections(four, fold4, fold4)
	addDirections("rank:both:a", fold3, fold4)
	add("rank:self:a", "rank:self:a", 6, time.Time{})
	for _, direction := range []struct{ tail, head string }{
		{four, "out:expired"}, {"in:expired", four},
	} {
		add(direction.tail, direction.head, 500, now)
	}
	add(four, "dead", 500, time.Time{})
	add("dead", four, 500, time.Time{})
	add(four, "out:zero", 0, time.Time{})
	vertices["dead"] = now
	vertices["rank:expired"] = now
	vertices["rank:nonfinite:zero"] = time.Time{}
	for _, key := range []string{"rank:isolated:a", "rank:isolated:a\x00", "rank:isolated:猫"} {
		vertices[key] = time.Time{}
	}
	vertices["rank:isolated:expired"] = now
	for _, tc := range []struct {
		key     string
		weights []float32
	}{
		{"rank:nonfinite:positive", []float32{float32(math.Inf(1))}},
		{"rank:nonfinite:negative", []float32{float32(math.Inf(-1))}},
		{"rank:nonfinite:nan", []float32{float32(math.Inf(1)), float32(math.Inf(-1))}},
	} {
		addDirections(tc.key, tc.weights, tc.weights)
	}
	add("rank:private:a", "blocked", 17, time.Time{})
	add("blocked", "rank:private:a", 19, time.Time{})
	for key, expiry := range vertices {
		if err := ram.PutVertexWithExpiration(key, key, expiry); err != nil {
			t.Fatal(err)
		}
	}
	for _, edge := range edges {
		ram.PutEdgeWithExpiration(edge.Tail, edge.Head, edge.Weight, edge.Expiration)
	}
	applicationNow = now

	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, batch graphstore.Writer) error {
		for key, expiry := range vertices {
			if err := rows.PutVertex(batch, gen, key, graphstore.Vertex[string]{Value: key, Expiration: expiry}); err != nil {
				return err
			}
		}
		for _, edge := range edges {
			key := graphstore.EdgeKey[string]{Tail: edge.Tail, Head: edge.Head}
			if err := rows.PutEdge(batch, gen, key, graphstore.Edge{}); err != nil {
				return err
			}
			source := graphstore.Source{Weight: edge.Weight, Expiration: edge.Expiration}
			if err := rows.ReplaceSource(batch, gen, key, graphstore.SourceID{}, nil, &source); err != nil {
				return err
			}
		}
		return errors.Join(rows.MarkIncomingEdgeIndex(batch, gen), rows.MarkSourceOrder(batch, gen))
	}); err != nil {
		t.Fatal(err)
	}
	pinned, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := pinned.Close(); err != nil {
			t.Error(err)
		}
	}()
	cold := NewGraphCacheWithStaging[string, string](time.Hour)
	EnableStorageKeyPrefixIndex(cold)
	cold.applicationClock = func() time.Time { return now }
	if err := cold.RestoreStorage(ctx, rows, pinned); err != nil {
		t.Fatal(err)
	}
	allowed := []KeyRange{{Lower: "dead", Upper: "s"}}
	scope, err := NewQueryView(allowed, allowed)
	if err != nil {
		t.Fatal(err)
	}

	check := func(name, prefix string, limit int, scope *QueryView, want func(DegreeDirection, bool) []DegreeEntry[string]) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			if scope != nil {
				ctx = WithQueryView(ctx, scope)
			}
			for _, dir := range []DegreeDirection{DegreeOut, DegreeIn, DegreeBoth} {
				for _, weighted := range []bool{false, true} {
					reader := NewStoredTraversal(rows, pinned, now, scope, PPRWorkBudget{})
					stored, err := reader.Degree(ctx, prefix, limit, dir, weighted)
					if err != nil {
						t.Fatal(err)
					}
					expected := want(dir, weighted)
					if !equalDegreeBits(stored, expected) {
						t.Fatalf("direction %v, weighted %v, stored=%+v, want=%+v", dir, weighted, stored, expected)
					}
					durableFallback := cold.TopVerticesByDegreeContext(ctx, prefix, limit, dir, weighted)
					if !equalDegreeBits(durableFallback, stored) {
						t.Fatalf("direction %v, weighted %v, durable fallback=%+v, stored=%+v", dir, weighted, durableFallback, stored)
					}
					for range 24 {
						memory := ram.TopVerticesByDegreeContext(ctx, prefix, limit, dir, weighted)
						if !equalDegreeBits(memory, stored) {
							t.Fatalf("direction %v, weighted %v, RAM=%+v, stored=%+v", dir, weighted, memory, stored)
						}
					}
				}
			}
		})
	}
	check("cancellation and boundary tie", "rank:finite1:", 2, nil, func(dir DegreeDirection, _ bool) []DegreeEntry[string] {
		count := uint64(3)
		if dir == DegreeBoth {
			count = 6
		}
		return []DegreeEntry[string]{{"rank:finite1:a", count, 1}, {"rank:finite1:b", count, 1}}
	})
	check("stored rounding and expiry", "rank:finite2:", 1, scope, func(dir DegreeDirection, _ bool) []DegreeEntry[string] {
		count := uint64(4)
		if dir == DegreeBoth {
			count = 8
		}
		return []DegreeEntry[string]{{four, count, 10}}
	})
	check("out before in", "rank:both:", 1, nil, func(dir DegreeDirection, _ bool) []DegreeEntry[string] {
		entry := DegreeEntry[string]{Key: "rank:both:a", Degree: 3, WeightedDegree: 1}
		switch dir {
		case DegreeIn:
			entry.Degree, entry.WeightedDegree = 4, 10
		case DegreeBoth:
			entry.Degree, entry.WeightedDegree = 7, 10
		}
		return []DegreeEntry[string]{entry}
	})
	check("self-loop", "rank:self:", 1, nil, func(dir DegreeDirection, _ bool) []DegreeEntry[string] {
		if dir == DegreeBoth {
			return []DegreeEntry[string]{{"rank:self:a", 2, 12}}
		}
		return []DegreeEntry[string]{{"rank:self:a", 1, 6}}
	})
	check("scope filters both endpoints", "rank:private:", 1, scope, func(DegreeDirection, bool) []DegreeEntry[string] {
		return []DegreeEntry[string]{{Key: "rank:private:a"}}
	})
	check("expired candidates", "rank:expired", 1, nil, func(DegreeDirection, bool) []DegreeEntry[string] {
		return nil
	})
	check("isolated original byte order", "rank:isolated:", 4, nil, func(DegreeDirection, bool) []DegreeEntry[string] {
		return []DegreeEntry[string]{
			{Key: "rank:isolated:a"}, {Key: "rank:isolated:a\x00"}, {Key: "rank:isolated:猫"},
		}
	})
	isolatedScope, err := NewQueryView([]KeyRange{{Lower: "rank:isolated:a\x00", Upper: "rank:isolated:b"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	check("isolated scoped top-k", "rank:isolated:", 1, isolatedScope, func(DegreeDirection, bool) []DegreeEntry[string] {
		return []DegreeEntry[string]{{Key: "rank:isolated:a\x00"}}
	})
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if got := cold.TopVerticesByDegreeContext(canceled, "rank:isolated:", 2, DegreeBoth, true); got != nil {
		t.Fatalf("canceled durable fallback = %+v", got)
	}
	check("non-finite ordering", "rank:nonfinite:", 4, scope, func(dir DegreeDirection, weighted bool) []DegreeEntry[string] {
		count := uint64(1)
		if dir == DegreeBoth {
			count = 2
		}
		positive := DegreeEntry[string]{"rank:nonfinite:positive", count, math.Inf(1)}
		negative := DegreeEntry[string]{"rank:nonfinite:negative", count, math.Inf(-1)}
		nan := DegreeEntry[string]{"rank:nonfinite:nan", 2 * count, math.NaN()}
		zero := DegreeEntry[string]{Key: "rank:nonfinite:zero"}
		if weighted {
			return []DegreeEntry[string]{positive, zero, negative, nan}
		}
		return []DegreeEntry[string]{nan, negative, positive, zero}
	})
}

func equalDegreeBits(a, b []DegreeEntry[string]) bool {
	return slices.EqualFunc(a, b, func(a, b DegreeEntry[string]) bool {
		return a.Key == b.Key && a.Degree == b.Degree &&
			(math.Float64bits(a.WeightedDegree) == math.Float64bits(b.WeightedDegree) ||
				math.IsNaN(a.WeightedDegree) && math.IsNaN(b.WeightedDegree))
	})
}

type cancelDegreeContext struct {
	context.Context
	cancel context.CancelFunc
	checks int
}

func (c *cancelDegreeContext) Err() error {
	c.checks--
	if c.checks == 0 {
		c.cancel()
	}
	return c.Context.Err()
}

func TestDegreeCancellationDiscardsPartialResults(t *testing.T) {
	ram := newDegreeGraph(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	during := &cancelDegreeContext{Context: ctx, cancel: cancel, checks: 5}
	if got := ram.TopVerticesByDegreeContext(during, "n:", 3, DegreeBoth, true); got != nil || !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("canceled RAM fold = %+v, %v", got, ctx.Err())
	}
	if got := ram.TopVerticesByDegree("n:", 3, DegreeBoth, true); len(got) != 3 {
		t.Fatalf("canceled RAM fold did not release the graph cut: %+v", got)
	}
}
