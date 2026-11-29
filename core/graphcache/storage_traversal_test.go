package graphcache

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestStoredTraversalPinnedCutAndAdmission(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(100, 0)
	deadline := now.Add(time.Minute)
	const smallest, other, denied = "v:ä\x00x", "v:東京", "v:hidden"
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for _, key := range []string{"anchor", smallest, other, denied, "v:expired", "v:isolated"} {
			expiration := time.Time{}
			if key == "v:expired" {
				expiration = now
			}
			if err := rows.PutVertex(w, gen, key, graphstore.Vertex[string]{Value: key, Expiration: expiration}); err != nil {
				return err
			}
		}
		put := func(tail, head string, weight float32) error {
			return putTestResetEdge(rows, w, gen, graphstore.EdgeKey[string]{Tail: tail, Head: head}, graphstore.Edge{}, graphstore.Source{Weight: weight, Expiration: deadline})
		}
		return errors.Join(put("anchor", smallest, -2), put("anchor", other, -2),
			put("anchor", denied, -100), put("anchor", "v:expired", -100),
			put("anchor", "v:missing", -100), put(smallest, smallest, 3), put(other, smallest, -4),
			rows.MarkIncomingEdgeIndex(w, gen))
	}); err != nil {
		t.Fatal(err)
	}
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer view.Close()
	admitted := []KeyRange{{Lower: "anchor", Upper: "anchor\x00"}, {Lower: "v:expired", Upper: "v:expired\x00"},
		{Lower: "v:isolated", Upper: "w"}}
	scope, err := NewQueryView(admitted, admitted)
	if err != nil {
		t.Fatal(err)
	}

	stage, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Abort()
	if err := stage.Publish(ctx, func(_, _ uint64, _ *tarp.Snapshot) error { return nil }); err != nil {
		t.Fatal(err)
	}

	reader := NewStoredTraversal(rows, view, now, scope, PPRWorkBudget{})
	g, expires, err := reader.Neighbor(ctx, "anchor", "v:", 2, 1, true)
	if err != nil {
		t.Fatal(err)
	}
	if w, ok := g.Edges["anchor"][smallest]; !ok || w != -2 || !expires["anchor"][smallest].Equal(deadline) {
		t.Fatalf("stable top-k from the old cut = %v, %v", g.Edges, expires)
	}
	if len(g.Vertices) != 2 || g.Vertices[smallest] != smallest || g.Edges[smallest][smallest] != 3 {
		t.Fatalf("result after the second hop = %+v", g)
	}

	reader = NewStoredTraversal(rows, view, now, scope, PPRWorkBudget{})
	degrees, err := reader.Degree(ctx, "v:", 3, DegreeOut, false)
	if err != nil || len(degrees) != 3 {
		t.Fatalf("degrees = %v, %v", degrees, err)
	}
	for _, d := range degrees {
		if d.Key == smallest {
			if d.Degree != 1 || d.WeightedDegree != 3 {
				t.Fatalf("OUT self-loop degree = %+v", d)
			}
		} else if d.Key == other {
			if d.Degree != 1 || d.WeightedDegree != -4 {
				t.Fatalf("OUT negative degree = %+v", d)
			}
		} else if d.Degree != 0 || d.WeightedDegree != 0 {
			t.Fatalf("isolated degree = %+v", d)
		}
	}
	reader = NewStoredTraversal(rows, view, now, scope, PPRWorkBudget{})
	in, err := reader.Degree(ctx, smallest, 1, DegreeIn, true)
	if err != nil || len(in) != 1 || in[0].Degree != 3 || in[0].WeightedDegree != -3 {
		t.Fatalf("IN degree = %v, %v", in, err)
	}
	reader = NewStoredTraversal(rows, view, now, scope, PPRWorkBudget{})
	both, err := reader.Degree(ctx, smallest, 1, DegreeBoth, false)
	if err != nil || len(both) != 1 || both[0].Degree != 4 || both[0].WeightedDegree != 0 {
		t.Fatalf("BOTH degree (self-loop contributes twice) = %v, %v", both, err)
	}

	// One row each for the seed, adjacency key, other endpoint metadata,
	// Edge header, reset source and returned neighbor.
	reader = NewStoredTraversal(rows, view, now, scope, PPRWorkBudget{MaxTouchedEdges: 6})
	if g, _, err := reader.Neighbor(ctx, "anchor", other, 1, 1, false); err != nil || g.Edges["anchor"][other] != -2 {
		t.Fatalf("one reset Edge at the row budget = %v, %v", g, err)
	}

	for _, tc := range []struct {
		budget   PPRWorkBudget
		resource storedTraversalLimit
		limit    int
	}{
		{PPRWorkBudget{MaxTouchedEdges: 5}, storedTraversalRows, 5},
		{PPRWorkBudget{MaxTouchedEdges: 6, MaxPushes: 1}, storedTraversalVertices, 1},
	} {
		reader = NewStoredTraversal(rows, view, now, scope, tc.budget)
		g, _, err := reader.Neighbor(ctx, "anchor", other, 1, 1, false)
		var exhaustion *storedTraversalBudgetError
		if g != nil || !errors.Is(err, ErrStoredTraversalBudgetExceeded) || !errors.As(err, &exhaustion) ||
			exhaustion.resource != tc.resource || exhaustion.limit != tc.limit || reader.storageRows != 5 {
			t.Fatalf("budget exhaustion = %v, %v, after %d rows", g, err, reader.storageRows)
		}
	}
	fresh, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	reader = NewStoredTraversal(rows, fresh, now, scope, PPRWorkBudget{})
	if err := reader.PrepareWeighting(WeightingBM25); !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("fresh generation without topology stats = %v", err)
	}
	if got, err := reader.Degree(ctx, "v:", 1, DegreeIn, false); got != nil || !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("fresh generation without incoming projection = %v, %v", got, err)
	}
	if g, _, err := reader.Neighbor(ctx, "anchor", "v:", 1, 1, false); err != nil || len(g.Vertices) != 0 {
		t.Fatalf("new generation = %v, %v", g, err)
	}
}

func TestStoredTraversalStorageBytesDoNotConsumeRemainingRows(t *testing.T) {
	reader := NewStoredTraversal[struct{}](nil, nil, time.Time{}, nil, PPRWorkBudget{MaxTouchedEdges: 2})
	if err := reader.chargeStorageRow(maxStoredTraversalReadBytes); err != nil {
		t.Fatal(err)
	}
	err := reader.chargeStorageRow(1)
	var exhaustion *storedTraversalBudgetError
	if !errors.Is(err, ErrStoredTraversalBudgetExceeded) || !errors.As(err, &exhaustion) ||
		exhaustion.resource != storedTraversalBytes || exhaustion.limit != maxStoredTraversalReadBytes {
		t.Fatalf("expected byte budget error, got %v", err)
	}
	if reader.storageRows != 1 || reader.storageBytes != maxStoredTraversalReadBytes {
		t.Fatalf("rejected row charged counters: rows=%d bytes=%d", reader.storageRows, reader.storageBytes)
	}
}

func TestStoredTraversalMatchesProtectedRAM(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	ram := NewGraphCache[string, string](0)
	EnablePrefixIndex(ram)
	now := time.Now()
	if err := ram.PutVertexWithExpiration("origin", "seed", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
		if err := rows.PutVertex(writer, gen, "origin", graphstore.Vertex[string]{Value: "seed"}); err != nil {
			return err
		}
		// A moderately wide row linked back to the seed exercises repeated pushes.
		for i := range 40 {
			key := fmt.Sprintf("head:%02d", i)
			weight := float32(i%3 + 1)
			if err := ram.PutVertexWithExpiration(key, key, time.Time{}); err != nil {
				return err
			}
			ram.PutEdgeWithExpiration("origin", key, weight, time.Time{})
			ram.PutEdgeWithExpiration(key, "origin", 1, time.Time{})
			vertex := graphstore.Vertex[string]{Value: key}
			switch i {
			case 0:
				// A live edge-created endpoint may have an empty application value.
				vertex.Value = ""
				vertex.Expiration = now.Add(time.Hour)
			case 39:
				// The retained adjacency outlives this endpoint.
				vertex.Expiration = now
			}
			ram.vertices.PutWithExpiration(key, vertex.Value, vertex.Expiration)
			if err := rows.PutVertex(writer, gen, key, vertex); err != nil {
				return err
			}
			if err := putTestResetEdge(rows, writer, gen, graphstore.EdgeKey[string]{Tail: "origin", Head: key}, graphstore.Edge{}, graphstore.Source{Weight: weight}); err != nil {
				return err
			}
			if err := putTestResetEdge(rows, writer, gen, graphstore.EdgeKey[string]{Tail: key, Head: "origin"}, graphstore.Edge{}, graphstore.Source{Weight: 1}); err != nil {
				return err
			}
		}
		// Retained edges count toward the corpus even when an endpoint is
		// outside the admitted view, missing, or the edge source has expired.
		for _, edge := range []struct {
			tail, head string
			deadline   time.Time
		}{
			{"hidden", "head:00", time.Time{}},
			{"missing", "head:01", time.Time{}},
			{"head:00", "head:01", now.Add(-time.Hour)},
		} {
			ram.edges.addWithExpirationContribAt(edge.tail, edge.head, 11, edge.deadline, ContribID{}, now.Add(-2*time.Hour))
			if err := putTestResetEdge(rows, writer, gen, graphstore.EdgeKey[string]{Tail: edge.tail, Head: edge.head}, graphstore.Edge{}, graphstore.Source{Weight: 11, Expiration: edge.deadline}); err != nil {
				return err
			}
		}
		if err := ram.PutVertexWithExpiration("hidden", "hidden", time.Time{}); err != nil {
			return err
		}
		if err := rows.PutVertex(writer, gen, "hidden", graphstore.Vertex[string]{Value: "hidden"}); err != nil {
			return err
		}
		ram.AddEdgeWithExpiration("head:01", "head:02", 1, time.Time{})
		ram.AddEdgeWithExpiration("head:01", "head:02", -1, time.Time{})
		zero := graphstore.EdgeKey[string]{Tail: "head:01", Head: "head:02"}
		if err := putTestResetEdge(rows, writer, gen, zero, graphstore.Edge{LastOrdinal: 1}, graphstore.Source{Weight: 1}); err != nil {
			return err
		}
		if err := rows.PutSource(writer, gen, zero, graphstore.SourceID{Ordinal: 1}, graphstore.Source{Weight: -1}); err != nil {
			return err
		}
		return rows.MarkIncomingEdgeIndex(writer, gen)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer view.Close()
	t.Run("DegreeTies", func(t *testing.T) {
		// head:10..19 each have one outgoing edge of weight 1 and
		// one incoming edge of weight (i%3+1). More than k candidates tie.
		allowed := []KeyRange{{Lower: "head:14", Upper: "head:2"}, {Lower: "origin", Upper: "origin\x00"}}
		restricted, err := NewQueryView(allowed, allowed)
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			name              string
			scope             *QueryView
			byCount, byWeight []string
		}{
			{"all", nil, []string{"head:10", "head:11"}, []string{"head:11", "head:14"}},
			{"restricted", restricted, []string{"head:14", "head:15"}, []string{"head:14", "head:17"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx := t.Context()
				if tc.scope != nil {
					ctx = WithQueryView(ctx, tc.scope)
				}
				for _, dir := range []DegreeDirection{DegreeIn, DegreeOut, DegreeBoth} {
					for _, weighted := range []bool{false, true} {
						want := tc.byCount
						if weighted && dir != DegreeOut {
							want = tc.byWeight
						}
						reader := NewStoredTraversal(rows, view, now, tc.scope, PPRWorkBudget{})
						stored, err := reader.Degree(ctx, "head:1", 2, dir, weighted)
						memory := ram.TopVerticesByDegreeContext(ctx, "head:1", 2, dir, weighted)
						if err != nil || !slices.Equal(degreeKeys(stored), want) || !slices.Equal(memory, stored) {
							t.Fatalf("dir=%d weighted=%t: RAM=%+v, stored=%+v err=%v, want keys %v", dir, weighted, memory, stored, err, want)
						}
					}
				}
			})
		}
	})
	admitted := []KeyRange{{Lower: "head:", Upper: "head;"}, {Lower: "origin", Upper: "origin\x00"}}
	scope, err := NewQueryView(admitted, admitted)
	if err != nil {
		t.Fatal(err)
	}
	ctx = WithQueryView(ctx, scope)
	keep := func(key string) bool { return strings.HasPrefix(key, "head:") }
	if result, err := ram.PersonalizedPageRankContext(ctx, "origin", -1, DefaultPPRAlpha, DefaultPPREpsilon, WeightingRaw, keep); result != nil || !errors.Is(err, ErrInvalidPPRResultLimit) {
		t.Fatalf("RAM PageRank with negative limit returned %v, %v", result, err)
	}
	reader := NewStoredTraversal(rows, view, now, scope, PPRWorkBudget{})
	if result, err := reader.PageRank(ctx, "origin", "head:", -1, DefaultPPRAlpha, DefaultPPREpsilon); result != nil || !errors.Is(err, ErrInvalidPPRResultLimit) {
		t.Fatalf("stored PageRank with negative limit returned %v, %v", result, err)
	}
	for _, tc := range []struct {
		name      string
		weighting EdgeWeighting
	}{{"RAW", WeightingRaw}, {"TFIDF", WeightingTFIDF}, {"BM25", WeightingBM25}} {
		t.Run(tc.name, func(t *testing.T) {
			newReader := func() *StoredTraversal[string] {
				reader := NewStoredTraversal(rows, view, now, scope, PPRWorkBudget{})
				if err := reader.PrepareWeighting(tc.weighting); err != nil {
					t.Fatal(err)
				}
				return reader
			}
			want, wantExpires, err := ram.NeighborWithExpirationsContext(ctx, "origin", 2, 10, tc.weighting, false, keep)
			if err != nil {
				t.Fatal(err)
			}
			// The public response contains only actual Edge records.
			maps.DeleteFunc(want.Edges, func(_ string, row map[string]float32) bool { return len(row) == 0 })
			maps.DeleteFunc(wantExpires, func(_ string, row map[string]time.Time) bool { return len(row) == 0 })
			got, gotExpires, err := newReader().Neighbor(ctx, "origin", "head:", 2, 10, false)
			if err != nil || !maps.Equal(want.Vertices, got.Vertices) || !maps.EqualFunc(want.Edges, got.Edges, maps.Equal) ||
				!maps.EqualFunc(wantExpires, gotExpires, func(a, b map[string]time.Time) bool { return maps.EqualFunc(a, b, time.Time.Equal) }) {
				t.Fatalf("stored BFS=%v %v err=%v, want %v %v", got, gotExpires, err, want, wantExpires)
			}
			for _, limit := range []int{0, 1, 10} {
				want, err = ram.PersonalizedPageRankContext(ctx, "origin", limit, DefaultPPRAlpha, DefaultPPREpsilon, tc.weighting, keep)
				if err != nil {
					t.Fatal(err)
				}
				got, err = newReader().PageRank(ctx, "origin", "head:", limit, DefaultPPRAlpha, DefaultPPREpsilon)
				if err != nil || !maps.Equal(want.Vertices, got.Vertices) || !maps.Equal(want.Edges["origin"], got.Edges["origin"]) {
					t.Fatalf("stored PageRank(%d)=%v err=%v, want %v", limit, got, err, want)
				}
				members := len(got.Edges["origin"])
				if members == 0 || (limit > 0 && members != limit) {
					t.Fatalf("PageRank(%d) returned %d non-seed results", limit, members)
				}
			}
			// With no prefix the sweep reuses the push rows. With "head:" it
			// has to add the otherwise excluded edges back to the seed.
			for _, filter := range []struct {
				prefix string
				keep   func(string) bool
			}{{"", nil}, {"head:", keep}} {
				want, wantExpires, err = ram.LocalCommunityContext(ctx, "origin", 10, DefaultPPRAlpha, DefaultPPREpsilon, tc.weighting, filter.keep)
				if err != nil {
					t.Fatal(err)
				}
				got, gotExpires, err = newReader().Community(ctx, "origin", filter.prefix, 10, DefaultPPRAlpha, DefaultPPREpsilon)
				if err != nil || !maps.Equal(want.Vertices, got.Vertices) || !maps.EqualFunc(want.Edges, got.Edges, maps.Equal) ||
					!maps.EqualFunc(wantExpires, gotExpires, func(a, b map[string]time.Time) bool { return maps.EqualFunc(a, b, time.Time.Equal) }) {
					t.Fatalf("stored Community prefix %q=%v %v err=%v, want %v %v", filter.prefix, got, gotExpires, err, want, wantExpires)
				}
				for key := range got.Vertices {
					if key != "origin" && got.Edges[key]["origin"] <= 0 {
						t.Fatalf("induced community omitted the edge from %s to the seed", key)
					}
				}
			}
		})
	}
	t.Run("filtered adjacency counts toward push budget", func(t *testing.T) {
		originOnly := []KeyRange{{Lower: "origin", Upper: "origin\x00"}}
		scope, err := NewQueryView(originOnly, originOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, limit := range []int{39, 40} {
			budget := PPRWorkBudget{MaxTouchedEdges: limit}
			reader := NewStoredTraversal(rows, view, now, scope, budget)
			got, err := reader.PageRank(ctx, "origin", "head:", 10, DefaultPPRAlpha, DefaultPPREpsilon)
			if limit == 39 {
				var exhausted *PPRWorkBudgetExceededError
				if got != nil || !errors.As(err, &exhausted) || exhausted.TouchedEdges != 40 || exhausted.Pushes != 0 {
					t.Fatalf("filtered adjacency at budget %d = %v, %v", limit, got, err)
				}
			} else if err != nil || len(got.Vertices) != 1 || got.Vertices["origin"] != "seed" || len(got.Edges) != 0 {
				t.Fatalf("filtered adjacency at budget %d = %v, %v", limit, got, err)
			}
		}
	})
}

// A hub and a single long head both exceed the normalization buffer. They
// reuse the sum while streaming propagation. A smaller row reuses both.
func TestStoredPageRankRowReuse(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	heads := map[string][]string{"small": {"a", "b", "c"}, "long": {strings.Repeat("v", maxStoredPPRRowBytes)}}
	for i := range maxStoredPPRNeighbors + 1 {
		heads["hub"] = append(heads["hub"], fmt.Sprintf("vertex:%03d", i))
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for tail, keys := range heads {
			for _, key := range append([]string{tail}, keys...) {
				if err := rows.PutVertex(w, gen, key, graphstore.Vertex[string]{Value: "v"}); err != nil {
					return err
				}
			}
			for _, key := range keys {
				if err := putTestResetEdge(rows, w, gen, graphstore.EdgeKey[string]{Tail: tail, Head: key}, graphstore.Edge{}, graphstore.Source{Weight: 1}); err != nil {
					return err
				}
			}
		}
		return rows.MarkIncomingEdgeIndex(w, gen)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	cut, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer cut.Close()
	reader := NewStoredTraversal(rows, cut, time.Now(), nil, PPRWorkBudget{})
	if err := reader.loadTopology(); err != nil {
		t.Fatal(err)
	}

	for tail, keys := range heads {
		t.Run(tail, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cache := storedPPRCache{rows: make(map[string]storedPPRRow), bytesLeft: maxStoredPPRBytes}
			calls := 0
			visit := func(n uint64) error {
				if int(n) != len(keys) {
					t.Fatalf("charged %d logical edges, want %d", n, len(keys))
				}
				calls++
				return nil
			}
			row, err := reader.readPageRankRow(ctx, tail, "", visit, &cache)
			if err != nil || row.degree != len(keys) || row.weight != float64(len(keys)) {
				t.Fatalf("normalization: degree=%d weight=%v error=%v", row.degree, row.weight, err)
			}
			previousRows, previousBytes := reader.storageRows, reader.storageBytes
			row, err = reader.readPageRankRow(ctx, tail, "", visit, &cache)
			if err != nil || reader.storageRows != previousRows || reader.storageBytes != previousBytes || calls != 2 {
				t.Fatalf("cached normalizer: rows=%d bytes=%d logical visits=%d error=%v",
					reader.storageRows-previousRows, reader.storageBytes-previousBytes, calls, err)
			}
			index := 0
			for edge, err := range row.edges {
				if err != nil || index >= len(keys) || edge.head != keys[index] || edge.weight != 1 {
					t.Fatalf("propagation at %d: %+v %v", index, edge, err)
				}
				index++
			}
			if index != len(keys) || (reader.storageRows == previousRows) != (tail == "small") ||
				(reader.storageBytes == previousBytes) != (tail == "small") {
				t.Fatalf("propagation: got %d neighbors, %d rows, %d bytes",
					index, reader.storageRows-previousRows, reader.storageBytes-previousBytes)
			}
			rejected := errors.New("logical budget exhausted")
			if _, err := reader.readPageRankRow(ctx, tail, "", func(uint64) error { return rejected }, &cache); !errors.Is(err, rejected) {
				t.Fatalf("cached budget error = %v", err)
			}
			cancel()
			var replayErr error
			for _, replayErr = range row.edges {
				break
			}
			if !errors.Is(replayErr, context.Canceled) {
				t.Fatalf("replaying after cancellation: %v", replayErr)
			}
		})
	}
	cache := storedPPRCache{rows: make(map[string]storedPPRRow), bytesLeft: len("small")}
	visit := func(uint64) error { return nil }
	if _, err := reader.readPageRankRow(ctx, "small", "", visit, &cache); err != nil || len(cache.rows) != 0 {
		t.Fatalf("out of cache bytes: %d retained rows, %v", len(cache.rows), err)
	}
	cache.bytesLeft = maxStoredPPRBytes
	for i := range maxStoredPPRRows {
		cache.rows[fmt.Sprint(i)] = storedPPRRow{}
	}
	if _, err := reader.readPageRankRow(ctx, "small", "", visit, &cache); err != nil || len(cache.rows) != maxStoredPPRRows {
		t.Fatalf("out of cache rows: %d retained rows, %v", len(cache.rows), err)
	}
}
