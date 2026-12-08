package storedquery

import (
	"context"
	"errors"
	"iter"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graph/traversal"
	"github.com/anaregdesign/lantern/core/graphcache/internal/queryscope"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestStoredTraversalStorageBytesDoNotConsumeRemainingRows(t *testing.T) {
	reader := NewTraversal[struct{}](nil, nil, time.Time{}, nil, traversal.PPRWorkBudget{MaxTouchedEdges: 2})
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

func TestStoredTraversalAdmitsAdjacencyBeforeDecodingAndChargesOnce(t *testing.T) {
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
	pair := graphstore.EdgeKey[string]{Tail: "tail\x00", Head: "head\x00\x00"}
	long := strings.Repeat("x", 32)
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
		return rows.PutEdge(writer, gen, pair, graphstore.Edge{})
	}); err != nil {
		t.Fatal(err)
	}
	// Raw fixture edits exercise traversal admission on malformed physical keys.
	if err := db.Update(func(gen uint64, _ *tarp.Snapshot, writer *tarp.WriteBatch) error {
		for i, edge := range []graphstore.EdgeKey[string]{{Tail: "invalid-out", Head: long}, {Tail: long, Head: "invalid-in"}} {
			var keys edgeKeyFixture
			if err := rows.PutEdge(&keys, gen, edge, graphstore.Edge{}); err != nil {
				return err
			}
			// PutEdge emits the primary followed by the incoming projection.
			// Keep the chosen range prefix and truncate its second terminator.
			key := keys[i]
			writer.Put(key[:len(key)-1], nil)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	all := []queryscope.KeyRange{{}}
	point := func(key string) queryscope.KeyRange { return queryscope.KeyRange{Lower: key, Upper: key + "\x00"} }
	scope, err := queryscope.NewViewWithEdgeFilters(all, all, []queryscope.EdgeRangeFilter{{
		Endpoints: all,
		Excluded:  []queryscope.KeyPairRange{{Tail: point(pair.Tail), Head: point(pair.Head)}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = view.Close() })
	for _, tc := range []struct {
		name, good, bad string
		scan            func(*Traversal[string], string) iter.Seq2[graphstore.FoldedEdge[string], error]
	}{
		{"outgoing", pair.Tail, "invalid-out", func(reader *Traversal[string], tail string) iter.Seq2[graphstore.FoldedEdge[string], error] {
			return reader.outgoing(ctx, tail, "")
		}},
		{"incoming", pair.Head, "invalid-in", func(reader *Traversal[string], head string) iter.Seq2[graphstore.FoldedEdge[string], error] {
			return reader.incoming(ctx, head)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read := func(reader *Traversal[string], endpoint string) error {
				for edge, err := range tc.scan(reader, endpoint) {
					if err == nil {
						t.Fatalf("scan returned a denied or malformed Edge: %+v", edge)
					}
					return err
				}
				return nil
			}
			walk := func(remaining int) *Traversal[string] {
				reader := NewTraversal(rows, view, time.Time{}, scope, traversal.PPRWorkBudget{MaxTouchedEdges: 1})
				reader.storageBytes = maxStoredTraversalReadBytes - remaining
				return reader
			}
			logical := len(pair.Tail) + len(pair.Head)
			reader := walk(logical)
			if err := read(reader, tc.good); err != nil || reader.storageRows != 1 || reader.storageBytes != maxStoredTraversalReadBytes {
				t.Fatalf("escaped denied pair charged %d rows/%d bytes, %v", reader.storageRows, reader.storageBytes, err)
			}
			reader = walk(logical - 1)
			if err := read(reader, tc.good); !errors.Is(err, ErrStoredTraversalBudgetExceeded) || reader.storageRows != 0 || reader.storageBytes != maxStoredTraversalReadBytes-logical+1 {
				t.Fatalf("inexact width accepted a pair beyond the logical budget: %d rows/%d bytes, %v", reader.storageRows, reader.storageBytes, err)
			}
			reader = walk(1)
			if err := read(reader, tc.bad); !errors.Is(err, ErrStoredTraversalBudgetExceeded) || reader.storageRows != 0 {
				t.Fatalf("malformed key decoded beyond the byte budget: %d rows, %v", reader.storageRows, err)
			}
			reader = walk(maxStoredTraversalReadBytes)
			reader.storageRows = reader.maxStorageRows
			if err := read(reader, tc.bad); !errors.Is(err, ErrStoredTraversalBudgetExceeded) || reader.storageRows != 1 || reader.storageBytes != 0 {
				t.Fatalf("malformed key decoded beyond the row budget: %d rows/%d bytes, %v", reader.storageRows, reader.storageBytes, err)
			}
			reader = walk(maxStoredTraversalReadBytes)
			if err := read(reader, tc.bad); !errors.Is(err, graphstore.ErrInvalidRow) || reader.storageRows != 0 {
				t.Fatalf("admitted malformed key = %d rows, %v", reader.storageRows, err)
			}
			var quotes [2][]uint64
			for i, endpoint := range []string{tc.good, strings.Repeat("z", len(tc.good))} {
				reader = walk(maxStoredTraversalReadBytes)
				reader.WithWorkspace(func(peak, _ uint64) error { quotes[i] = append(quotes[i], peak); return nil }, nil)
				if err := read(reader, endpoint); err != nil || reader.storageRows != 1-i {
					t.Fatalf("workspace changed scope or folded a denied pair: %d rows, %v", reader.storageRows, err)
				}
				if reader.workspace.scratch != 0 || reader.workspace.keyBytes != 0 {
					t.Fatal("scoped scan kept read scratch")
				}
			}
			if len(quotes[0]) == 0 || !slices.Equal(quotes[0], quotes[1]) {
				t.Fatalf("scope rejection gave the denied key a different quote from absence: %v", quotes)
			}
		})
	}
}

func TestStoredTraversalRenewsScopedAllowanceAfterRetainedGrowth(t *testing.T) {
	const full, bare, allowed, denied = "full", "bare", "a-visible", "z-hidden"
	db, err := graphstore.Open(t.Context(), t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateRows(t.Context(), func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
		for _, key := range []string{full, bare, allowed, denied} {
			if err := rows.PutVertex(writer, gen, key, graphstore.Vertex[string]{Value: "live"}); err != nil {
				return err
			}
		}
		for _, pair := range []graphstore.EdgeKey[string]{
			{Tail: full, Head: allowed}, {Tail: full, Head: denied}, {Tail: bare, Head: allowed},
		} {
			if err := putTestResetEdge(rows, writer, gen, pair, graphstore.Edge{}, graphstore.Source{Weight: 1}); err != nil {
				return err
			}
		}
		return rows.MarkSourceOrder(writer, gen)
	}); err != nil {
		t.Fatal(err)
	}
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = view.Close() })
	all := []queryscope.KeyRange{{}}
	scope, err := queryscope.NewViewWithEdgeFilters(all, all, []queryscope.EdgeRangeFilter{{
		Endpoints: all,
		Excluded:  []queryscope.KeyPairRange{{Head: queryscope.KeyRange{Lower: denied, Upper: denied + "\x00"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	const held, growth uint64 = 32 << 10, 128
	refused := errors.New("scoped read allowance refused")
	type attempt struct {
		quotes []uint64
		rows   int
		err    error
	}
	run := func(t *testing.T, tail string, limit uint64, afterGrowth func(context.CancelFunc) bool) attempt {
		t.Helper()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		reader := NewTraversal(rows, view, time.Time{}, scope, traversal.PPRWorkBudget{})
		var got attempt
		reader.WithWorkspace(func(peak, _ uint64) error {
			got.quotes = append(got.quotes, peak)
			if peak > limit {
				return refused
			}
			return nil
		}, nil)
		if err := reader.reserveWork(held, held); err != nil {
			t.Fatal(err)
		}
		seen := false
		for edge, err := range reader.outgoing(ctx, tail, "") {
			if err != nil {
				got.err = err
				break
			}
			if seen || edge.Key.Head != allowed {
				t.Fatalf("unexpected visible Edge: %v", edge.Key)
			}
			seen = true
			// Retain the decoded head and a selection slot, as BFS does.
			if err := reader.workspace.admitKey(held+growth, held+growth); err != nil {
				t.Fatalf("visible selection should fit before advancing: %v", err)
			}
			if afterGrowth != nil && !afterGrowth(cancel) {
				break
			}
		}
		if !seen || reader.workspace.retained != held+growth || reader.workspace.scratch != 0 || reader.workspace.keyBytes != 0 {
			t.Fatalf("scan lost the admitted selection or kept read scratch: visible=%t, err=%v", seen, got.err)
		}
		got.rows = reader.storageRows
		return got
	}
	stop := func(context.CancelFunc) bool { return false }
	stopped := run(t, full, ^uint64(0), stop)
	limit := slices.Max(stopped.quotes) + growth
	if stopped.err != nil || run(t, full, limit-1, stop).err != nil {
		t.Fatal("consumer stop should not reserve an unread row")
	}
	for _, tail := range []string{bare, full} {
		t.Run(tail, func(t *testing.T) {
			short := run(t, tail, limit-1, nil)
			if !errors.Is(short.err, refused) || short.rows != stopped.rows {
				t.Errorf("advanced without the renewed allowance: rows=%d (before advance %d), err=%v", short.rows, stopped.rows, short.err)
			}
			exact := run(t, tail, limit, nil)
			wantRows := stopped.rows
			if tail == full {
				wantRows++ // The denied key consumes logical work but is never folded.
			}
			if exact.err != nil || exact.rows != wantRows || slices.Max(exact.quotes) != limit {
				t.Errorf("exact allowance should cover just one next decode: rows=%d (want %d), peak=%d (want %d), err=%v",
					exact.rows, wantRows, slices.Max(exact.quotes), limit, exact.err)
			}
		})
	}
	cancelled := run(t, full, limit-1, func(cancel context.CancelFunc) bool { cancel(); return true })
	if !errors.Is(cancelled.err, context.Canceled) || cancelled.rows != stopped.rows {
		t.Fatalf("cancellation after selection lost priority: rows=%d, err=%v", cancelled.rows, cancelled.err)
	}
}

type edgeKeyFixture [][]byte

func (f *edgeKeyFixture) Put(key, _ []byte) { *f = append(*f, key) }
func (*edgeKeyFixture) Delete([]byte)       { panic("unexpected Edge deletion") }

func TestStoredTraversalWorkspaceReusesTheSourceRowAllowance(t *testing.T) {
	db, err := graphstore.Open(t.Context(), t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(100, 0).UTC()
	deadline := now.Add(time.Hour)
	key := graphstore.EdgeKey[string]{Tail: "seed", Head: strings.Repeat("head\x00", 1<<10)}
	const sources = 3
	if err := db.UpdateRows(t.Context(), func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
		for _, endpoint := range []string{key.Tail, key.Head} {
			if err := rows.PutVertex(writer, gen, endpoint, graphstore.Vertex[string]{Value: "live"}); err != nil {
				return err
			}
		}
		if err := putTestResetEdge(rows, writer, gen, key, graphstore.Edge{LastOrdinal: sources},
			graphstore.Source{Weight: 100, Expiration: now}); err != nil {
			return err
		}
		for i := range uint64(sources) {
			id := graphstore.SourceID{Ordinal: i + 1}
			if err := rows.ReplaceSource(writer, gen, key, id, nil, &graphstore.Source{Weight: 2, Expiration: deadline}); err != nil {
				return err
			}
		}
		return rows.MarkSourceOrder(writer, gen)
	}); err != nil {
		t.Fatal(err)
	}
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = view.Close() })
	const held = 32 << 10
	refused := errors.New("read scratch refused")
	var rawQuote uint64
	var sourceQuotes []uint64
	run := func(capacity uint64, cancelOnSource bool) (int, int, error) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r := NewTraversal(rows, view, now, nil, traversal.PPRWorkBudget{})
		r.WithWorkspace(func(peak, retained uint64) error {
			if retained != held {
				t.Fatalf("scratch became retained work: %d", retained)
			}
			if r.storageRows == 0 {
				rawQuote = max(rawQuote, peak)
			}
			// The adjacency key, other endpoint and Edge header precede the Sources.
			if r.storageRows > 3 {
				sourceQuotes = append(sourceQuotes, peak)
				if cancelOnSource {
					cancel()
				}
			}
			if peak > capacity {
				return refused
			}
			return nil
		}, nil)
		if err := r.reserveWork(held, held); err != nil {
			t.Fatal(err)
		}
		var edges int
		var readErr error
		for edge, err := range r.outgoing(ctx, key.Tail, "") {
			if err != nil {
				readErr = err
				break
			}
			if edge.Key != key || edge.Detail.Weight != 2*sources || !edge.Detail.Expiration.Equal(deadline) {
				t.Fatalf("fold changed its key, live weight or TTL: %v/%v", edge.Detail, edge.Key == key)
			}
			edges++
		}
		if r.workspace.scratch != 0 || r.workspace.keyBytes != 0 || r.workspace.retained != held {
			t.Fatal("finished read kept a seek, Source row or borrowed key")
		}
		return r.storageRows, edges, readErr
	}
	if rows, edges, err := run(^uint64(0), false); err != nil || rows != 4+sources || edges != 1 || len(sourceQuotes) != 1+sources {
		t.Fatalf("fold did not visit every Source with one output: rows=%d, edges=%d, quotes=%v, err=%v", rows, edges, sourceQuotes, err)
	}
	sourceQuote := sourceQuotes[0]
	for _, quote := range sourceQuotes {
		if quote != sourceQuote {
			t.Fatalf("fold accumulated previously visited Sources: %v", sourceQuotes)
		}
	}
	if rows, edges, err := run(rawQuote-1, false); !errors.Is(err, refused) || rows != 0 || edges != 0 {
		t.Fatalf("reconstruction happened despite refusal: rows=%d edges=%d err=%v", rows, edges, err)
	}
	if rows, edges, err := run(sourceQuote-1, false); !errors.Is(err, refused) || rows != 4 || edges != 0 {
		t.Fatalf("Source refusal was not at the first value admission: rows=%d edges=%d err=%v", rows, edges, err)
	}
	if _, edges, err := run(sourceQuote, false); err != nil || edges != 1 {
		t.Fatalf("same cut failed with its exact Source quote: edges=%d err=%v", edges, err)
	}
	if _, edges, err := run(sourceQuote, true); !errors.Is(err, context.Canceled) || edges != 0 {
		t.Fatalf("canceled fold returned a result: edges=%d err=%v", edges, err)
	}
}

func TestStoredTraversalVertexMaterializationKeepsOnlyLiveOwnedReads(t *testing.T) {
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
	now := time.Unix(100, 0).UTC()
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(writer, gen, "old", graphstore.Vertex[string]{Value: "elapsed", Expiration: now.Add(-time.Second)}),
			rows.PutVertex(writer, gen, "new", graphstore.Vertex[string]{Value: "live", Expiration: now.Add(time.Second)}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		var reserved, retained []uint64
		reserve := func(bytes uint64) error {
			reserved = append(reserved, bytes)
			return nil
		}
		retain := func(bytes uint64) { retained = append(retained, bytes) }
		walk := NewTraversal(rows, view, now, nil, traversal.PPRWorkBudget{})
		walk.WithVertexMaterialization(reserve, retain)
		if value, found, err := walk.vertex("old"); value != "" || found || err != nil || len(reserved) != 1 || reserved[0] <= uint64(len("elapsed")) || len(retained) != 0 {
			t.Fatalf("elapsed body reservation/ownership = %q/%t/%v, reserved %v, retained %v", value, found, err, reserved, retained)
		}
		if value, found, err := walk.vertex("new"); value != "live" || !found || err != nil || len(reserved) != 2 || len(retained) != 1 || retained[0] != reserved[1] {
			t.Fatalf("live body reservation/ownership = %q/%t/%v, reserved %v, retained %v", value, found, err, reserved, retained)
		}
		reserved, retained = nil, nil
		limited := NewTraversal(rows, view, now, nil, traversal.PPRWorkBudget{MaxTouchedEdges: 1})
		limited.WithVertexMaterialization(reserve, retain)
		if _, _, err := limited.vertex("old"); err != nil {
			return err
		}
		if value, found, err := limited.vertex("new"); value != "" || found || !errors.Is(err, ErrStoredTraversalBudgetExceeded) || len(reserved) != 1 || len(retained) != 0 {
			t.Fatalf("transport allowance displaced the storage row limit: %q/%t/%v, reserved %v, retained %v", value, found, err, reserved, retained)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
