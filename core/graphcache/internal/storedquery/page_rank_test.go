package storedquery

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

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
			if err != nil || row.Degree != len(keys) || row.Weight != float64(len(keys)) {
				t.Fatalf("normalization: degree=%d weight=%v error=%v", row.Degree, row.Weight, err)
			}
			previousRows, previousBytes := reader.storageRows, reader.storageBytes
			row, err = reader.readPageRankRow(ctx, tail, "", visit, &cache)
			if err != nil || reader.storageRows != previousRows || reader.storageBytes != previousBytes || calls != 2 {
				t.Fatalf("cached normalizer: rows=%d bytes=%d logical visits=%d error=%v",
					reader.storageRows-previousRows, reader.storageBytes-previousBytes, calls, err)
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
			if _, err := reader.readPageRankRow(ctx, tail, "", func(uint64) error { return rejected }, &cache); !errors.Is(err, rejected) {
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

func TestStoredPushWorkspaceChargesOldAndNewFIFO(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var got [][2]uint64
	work := storedPushWorkspace(ctx, func(peak, retained uint64) error {
		got = append(got, [2]uint64{peak, retained})
		return nil
	})
	if err := errors.Join(work.ReserveState("seed"), work.ResizeQueue(0, 1), work.ReserveState("head"), work.ResizeQueue(1, 2)); err != nil {
		t.Fatal(err)
	}
	seed := uint64(storedPPRStateBytes + len("seed"))
	two := seed + storedPPRStateBytes + uint64(len("head"))
	slot := uint64(storedPPRQueueKeyBytes)
	want := [][2]uint64{{seed, seed}, {seed + slot, seed + slot}, {two + slot, two + slot}, {two + 3*slot, two + 2*slot}}
	if !slices.Equal(got, want) {
		t.Fatalf("forward-push reservations = %v, want %v", got, want)
	}
	cancel()
	if err := work.ReserveState("next"); !errors.Is(err, context.Canceled) || len(got) != len(want) {
		t.Fatalf("canceled workspace reached the request owner: %v/%v", err, got)
	}
}
