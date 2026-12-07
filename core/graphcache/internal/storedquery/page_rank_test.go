package storedquery

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graph/traversal"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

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
	if err := rows.BuildSourceOrder(ctx, db); err != nil {
		t.Fatal(err)
	}
	cut, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer cut.Close()
	reader := NewTraversal(rows, cut, time.Now(), nil, traversal.PPRWorkBudget{})
	if err := reader.loadTopology(); err != nil {
		t.Fatal(err)
	}

	for tail, keys := range heads {
		t.Run(tail, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			const solverBytes = 1000
			var reservations []uint64
			workspace := storedPPRWorkspace{
				cache:       storedPPRCache{bytesLeft: maxStoredPPRBytes},
				solverBytes: solverBytes,
				reserve: func(peak, _ uint64) error {
					reservations = append(reservations, peak)
					return nil
				},
			}
			calls := 0
			visit := func(n uint64) error {
				if int(n) != len(keys) {
					t.Fatalf("charged %d logical edges, want %d", n, len(keys))
				}
				calls++
				return nil
			}
			row, err := reader.readPageRankRow(ctx, tail, "", visit, &workspace)
			if err != nil || row.Degree != len(keys) || row.Weight != float64(len(keys)) {
				t.Fatalf("normalization: degree=%d weight=%v error=%v", row.Degree, row.Weight, err)
			}
			buffer := storedPPRNeighborBytes * min(len(keys), maxStoredPPRNeighbors)
			if want := solverBytes + uint64(storedPPRRowShellBytes+len(tail)+buffer); reservations[0] != want {
				t.Fatalf("reserve before row allocation = %d, want %d", reservations[0], want)
			}
			retained := uint64(storedPPRRowShellBytes + storedPPRCacheSlotBytes + len(tail))
			if tail == "small" {
				retained += uint64(buffer + len("abc"))
			}
			if workspace.rowBytes != 0 || workspace.cache.retainedBytes() != retained {
				t.Fatalf("promotion retained scratch %d and cache %d, want 0/%d", workspace.rowBytes, workspace.cache.retainedBytes(), retained)
			}
			previousRows, previousBytes := reader.storageRows, reader.storageBytes
			previousReservations := len(reservations)
			row, err = reader.readPageRankRow(ctx, tail, "", visit, &workspace)
			if err != nil || reader.storageRows != previousRows || reader.storageBytes != previousBytes || calls != 2 {
				t.Fatalf("cached normalizer: rows=%d bytes=%d logical visits=%d error=%v",
					reader.storageRows-previousRows, reader.storageBytes-previousBytes, calls, err)
			}
			if len(reservations) != previousReservations {
				t.Fatal("cache reuse reserved a second row")
			}
			index := 0
			for edge, err := range row.Edges {
				if err != nil || index >= len(keys) || edge.Head != keys[index] || edge.Weight != 1 {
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
			if _, err := reader.readPageRankRow(ctx, tail, "", func(uint64) error { return rejected }, &workspace); !errors.Is(err, rejected) {
				t.Fatalf("cached budget error = %v", err)
			}
			cancel()
			var replayErr error
			for _, replayErr = range row.Edges {
				break
			}
			if !errors.Is(replayErr, context.Canceled) {
				t.Fatalf("replaying after cancellation: %v", replayErr)
			}
		})
	}
	t.Run("retained state budget", func(t *testing.T) {
		reader := NewTraversal(rows, cut, time.Now(), nil, traversal.PPRWorkBudget{MaxPushes: 1})
		result, err := reader.PageRank(t.Context(), "small", "", 1, traversal.DefaultPPRAlpha, traversal.DefaultPPREpsilon)
		var exhaustion *storedTraversalBudgetError
		if result != nil || !errors.Is(err, ErrStoredTraversalBudgetExceeded) ||
			!errors.As(err, &exhaustion) || exhaustion.resource != storedTraversalVertices || exhaustion.limit != 1 {
			t.Fatalf("retained state budget: graph = %v, error = %v", result, err)
		}
	})

	visit := func(uint64) error { return nil }
	t.Run("uncached row while solver grows", func(t *testing.T) {
		var got [][2]uint64
		workspace := storedPPRWorkspace{
			cache: storedPPRCache{bytesLeft: len("small")},
			reserve: func(peak, retained uint64) error {
				got = append(got, [2]uint64{peak, retained})
				return nil
			},
		}
		if _, err := reader.readPageRankRow(ctx, "small", "", visit, &workspace); err != nil || len(workspace.cache.rows) != 0 {
			t.Fatalf("out of cache bytes: %d retained rows, %v", len(workspace.cache.rows), err)
		}
		size := uint64(storedPPRRowShellBytes + 3*storedPPRNeighborBytes + len("abc"))
		if workspace.rowBytes != size {
			t.Fatalf("uncached iterator retained %d bytes, want %d", workspace.rowBytes, size)
		}
		if err := workspace.admitSolver(40, 20, false); err != nil {
			t.Fatal(err)
		}
		base := workspace.cache.retainedBytes() + size
		if want := [2]uint64{base + 40, base + 20}; got[len(got)-1] != want {
			t.Fatalf("solver lost the row's active charge: %v, want %v", got[len(got)-1], want)
		}
		first := len(got)
		if _, err := reader.readPageRankRow(ctx, "small", "", visit, &workspace); err != nil {
			t.Fatal(err)
		}
		if want := got[0][0] + 20; got[first][0] != want {
			t.Fatalf("next row retained the previous uncached row: %d, want %d", got[first][0], want)
		}
	})
	t.Run("row cap unchanged", func(t *testing.T) {
		workspace := storedPPRWorkspace{cache: storedPPRCache{rows: make(map[string]storedPPRRow), bytesLeft: maxStoredPPRBytes}}
		for i := range maxStoredPPRRows {
			workspace.cache.rows[fmt.Sprint(i)] = storedPPRRow{}
		}
		if _, err := reader.readPageRankRow(ctx, "small", "", visit, &workspace); err != nil || len(workspace.cache.rows) != maxStoredPPRRows {
			t.Fatalf("out of cache rows: %d retained rows, %v", len(workspace.cache.rows), err)
		}
	})
	t.Run("refused allocation leaves no cached row", func(t *testing.T) {
		refused := errors.New("row workspace exhausted")
		for _, rejectAt := range []int{1, 2, 5} {
			calls := 0
			workspace := storedPPRWorkspace{
				cache: storedPPRCache{bytesLeft: maxStoredPPRBytes},
				reserve: func(uint64, uint64) error {
					calls++
					if calls == rejectAt {
						return refused
					}
					return nil
				},
			}
			if row, err := reader.readPageRankRow(ctx, "small", "", visit, &workspace); !errors.Is(err, refused) || row.Edges != nil || len(workspace.cache.rows) != 0 || calls != rejectAt {
				t.Fatalf("refusal at reservation %d returned a partial or cached row at %d: %v", rejectAt, calls, err)
			}
		}
	})
	t.Run("page rank hydration owns only selected topology", func(t *testing.T) {
		reader := NewTraversal(rows, cut, time.Now(), nil, traversal.PPRWorkBudget{})
		var held, peak, resultBytes uint64
		var hydration []uint64
		reader.WithWorkspace(func(request, retained uint64) error {
			peak = max(peak, request)
			held = retained
			return nil
		}, func(result uint64) { resultBytes = result })
		reader.WithVertexMaterialization(func(uint64) error {
			hydration = append(hydration, held)
			return nil
		}, func(uint64) {})
		got, err := reader.PageRank(ctx, "small", "", 1, traversal.DefaultPPRAlpha, traversal.DefaultPPREpsilon)
		if err != nil {
			t.Fatal(err)
		}
		if weight, found := got.Edges["small"]["a"]; !found || weight <= 0 || len(got.Vertices) != 2 {
			t.Fatalf("ranked tie changed: %v", got)
		}
		want := uint64(traversalGraphBytes + 2*traversalVertexBytes + traversalRowBytes + traversalEdgeBytes + len("small") + len("a"))
		if len(hydration) < 2 || hydration[0] != 0 || hydration[len(hydration)-1] != want || resultBytes != want || peak <= want {
			t.Fatalf("hydration = %v, peak %d, retained %d, want final %d", hydration, peak, resultBytes, want)
		}
	})
	t.Run("streamed state takes the decoded key once", func(t *testing.T) {
		reader := NewTraversal(rows, cut, time.Now(), nil, traversal.PPRWorkBudget{})
		var previous, refusedAt uint64
		refused := errors.New("streamed solver growth refused")
		seen := false
		run := func(reject bool) (*graph.Graph[string, string], error) {
			reader.WithWorkspace(func(peak, retained uint64) error {
				w := &reader.workspace
				if w.keyBytes != 0 && retained > previous && retained-previous == storedPPRStateBytes+w.keyBytes {
					seen = true
					if peak != retained+w.scratch {
						t.Fatalf("state should overlap the active seek and raw key without recharging the decoded Head: %d/%d", peak, retained)
					}
					if reject && peak > refusedAt {
						return refused
					}
					refusedAt = peak - 1
				}
				previous = retained
				return nil
			}, nil)
			got, err := reader.PageRank(ctx, "long", "", 1, traversal.DefaultPPRAlpha, traversal.DefaultPPREpsilon)
			if reader.workspace.scratch != 0 || reader.workspace.keyBytes != 0 {
				t.Fatal("PageRank did not unwind its streamed row")
			}
			return got, err
		}
		if got, err := run(false); err != nil || !seen || len(got.Vertices) != 2 || got.Edges["long"][heads["long"][0]] <= 0 {
			t.Fatalf("streamed PageRank changed its result or did not reach solver growth: %v, visited=%t", err, seen)
		}
		reader = NewTraversal(rows, cut, time.Now(), nil, traversal.PPRWorkBudget{})
		previous = 0
		if got, err := run(true); got != nil || !errors.Is(err, refused) {
			t.Fatalf("streamed solver refusal returned partial mass or the wrong error: %v", err)
		}
	})
}

func TestStoredPushWorkspaceChargesOldAndNewFIFO(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var got [][2]uint64
	work := storedPushWorkspace(ctx, func(peak, retained uint64, _ bool) error {
		got = append(got, [2]uint64{peak, retained})
		return nil
	})
	if err := errors.Join(work.ReserveState("seed"), work.ResizeQueue(0, 1), work.ReserveState("head"), work.ResizeQueue(1, 2)); err != nil {
		t.Fatal(err)
	}
	seed := uint64(storedPPRStateBytes + len("seed"))
	two := seed + storedPPRStateBytes + uint64(len("head"))
	slot := uint64(traversalKeySlotBytes)
	want := [][2]uint64{{seed, seed}, {seed + slot, seed + slot}, {two + slot, two + slot}, {two + 3*slot, two + 2*slot}}
	if !slices.Equal(got, want) {
		t.Fatalf("forward-push reservations = %v, want %v", got, want)
	}
	cancel()
	if err := work.ReserveState("next"); !errors.Is(err, context.Canceled) || len(got) != len(want) {
		t.Fatalf("canceled workspace reached the request owner: %v/%v", err, got)
	}
}
