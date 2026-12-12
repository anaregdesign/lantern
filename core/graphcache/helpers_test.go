package graphcache

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/search"
	"github.com/anaregdesign/tarp"
)

// restoreStagedTestGraph exercises dense recovery from a hidden row cut.
func (c *GraphCache[S, T]) restoreStagedTestGraph(ctx context.Context, rows *graphstore.Rows[S, T], target *graphstore.Generation, at time.Time) error {
	return c.restoreStagedStorage(ctx, rows, target, func(recovery graphstore.RecoveryRows[S, T]) error {
		return c.restoreStorageLocked(ctx, recovery, at, restoreStorageDefault)
	})
}

func assertTransactionPanics(t *testing.T, operation func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Error("invalid transaction operation did not panic")
		}
	}()
	operation()
}

func newVertexTransactionTestCache() *GraphCache[string, string] {
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	EnablePrefixIndex(c)
	c.EnableSearchIndex(
		func(_ string, value string) search.Document { return search.Text(value) },
		strings.Compare,
	)
	return c
}

type corruptVertexRowWriter struct {
	graphstore.Writer
	corruptAt, puts int
	sameWidth       bool
}

func (w *corruptVertexRowWriter) Put(key, value []byte) {
	w.puts++
	if w.puts == w.corruptAt { // PutVertex writes primary bytes followed by metadata.
		if w.sameWidth {
			value = bytes.Clone(value)
			value[len(value)-1] ^= 1
		} else {
			value = nil
		}
	}
	w.Writer.Put(key, value)
}

type vertexTransactionState struct {
	base               stagedDeleteState
	physical           map[string]stagedVertexSlot[string]
	search             search.IndexMemoryStats
	vertexPrefix       []string
	dictReverse        []string
	dictRefcounts      []uint32
	vertexDeadlines    map[string]time.Time
	vertexHLCHighWater int
	vertexHLC          map[string]hlc.Timestamp
	vertexTombstones   map[string]tombstoneEntry
	vertexBarriers     map[string]hlc.Timestamp
}

func captureVertexTransactionState(c *GraphCache[string, string]) vertexTransactionState {
	state := vertexTransactionState{
		base:     captureStagedDeleteState(c),
		physical: make(map[string]stagedVertexSlot[string]),
		search:   c.SearchIndexMemoryStats(),
	}
	c.mu.RLock()
	c.vertices.RangeAt(time.Time{}, func(key, value string, expiration time.Time) bool {
		state.physical[key] = stagedVertexSlot[string]{
			value: value, expiration: expiration, present: true,
		}
		return true
	})
	if c.vertexTombstoneDeadlines.Len() > 0 {
		state.vertexDeadlines = make(map[string]time.Time, c.vertexTombstoneDeadlines.Len())
		for key, position := range c.vertexTombstoneDeadlines.positions {
			state.vertexDeadlines[key] = c.vertexTombstoneDeadlines.entries[position].deadline
		}
	}
	state.vertexHLCHighWater = c.vertexHLCHighWater
	state.vertexHLC = mapsClone(c.vertexHLC)
	state.vertexTombstones = mapsClone(c.vertexTombstones)
	state.vertexBarriers = mapsClone(c.vertexCausalBarriers)
	c.mu.RUnlock()
	c.dict.mu.RLock()
	state.dictReverse = append([]string(nil), c.dict.reverse...)
	state.dictRefcounts = make([]uint32, len(c.dict.refcount))
	for i := range c.dict.refcount {
		state.dictRefcounts[i] = atomic.LoadUint32(&c.dict.refcount[i])
	}
	c.dict.mu.RUnlock()
	if c.prefixIndex != nil {
		c.prefixIndex.WalkPrefix("", func(key string) bool {
			state.vertexPrefix = append(state.vertexPrefix, key)
			return true
		})
	}
	return state
}

func mapsClone[K comparable, V any](source map[K]V) map[K]V {
	if source == nil {
		return nil
	}
	cloned := make(map[K]V, len(source))
	for key, value := range source {
		cloned[key] = value
	}
	return cloned
}

func equalVertexTransactionAbortState(left, right vertexTransactionState) bool {
	left.search.RetainedTermSlots = 0
	left.search.RetainedOrdinals = 0
	left.search.EstimatedRetainedBytes = 0
	left.search.RebuildCount = 0
	left.search.LastRebuildDuration = 0
	left.search.WriteLockAcquisitions = 0
	left.search.Generation = 0
	right.search.RetainedTermSlots = 0
	right.search.RetainedOrdinals = 0
	right.search.EstimatedRetainedBytes = 0
	right.search.RebuildCount = 0
	right.search.LastRebuildDuration = 0
	right.search.WriteLockAcquisitions = 0
	right.search.Generation = 0
	return reflect.DeepEqual(left, right)
}

// summaryOnlyReader flags accidental bucket hydration in operations intended
// to read bounded summaries or stream retained rows from a pinned cut.
type summaryOnlyReader struct {
	weightReader
	t *testing.T
}

func (r summaryOnlyReader) values() ([]weightValue, error) {
	r.t.Helper()
	r.t.Fatal("unexpected hydration of a cold edge bucket")
	return nil, nil
}

// putTestResetEdge seeds the metadata and the weight produced by one Put.
func putTestResetEdge[K comparable, V any](rows *graphstore.Rows[K, V], batch graphstore.Writer, gen uint64, key graphstore.EdgeKey[K], edge graphstore.Edge, reset graphstore.Source) error {
	if err := rows.PutEdge(batch, gen, key, edge); err != nil {
		return err
	}
	return rows.ReplaceSource(batch, gen, key, graphstore.SourceID{}, nil, &reset)
}

// testPhysicalSourceRow locates a fixture's uniquely valued Source in the
// selected physical cut. A raw write can then corrupt that exact row without
// wrapping and hiding the typed writer from GraphStore's Source binding.
func testPhysicalSourceRow(t *testing.T, view *graphstore.ReadView, rows *graphstore.Rows[string, string],
	key graphstore.EdgeKey[string], id graphstore.SourceID, source graphstore.Source,
) tarp.Entry {
	t.Helper()
	decoded, found, err := rows.GetSelectedSource(t.Context(), view, key, id)
	if err != nil || !found || !decoded.Equal(source) {
		t.Fatalf("Source fixture = %+v/%t/%v, want %+v", decoded, found, err, source)
	}
	var encoded testSourceValue
	if err := rows.PutSource(&encoded, view.Generation, key, id, source); err != nil {
		t.Fatal(err)
	}
	var match tarp.Entry
	for row, err := range view.Rows().Records(t.Context()) {
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Equal(row.Value, encoded) {
			if match.Key != nil {
				t.Fatal("Source fixture does not have a unique encoded value")
			}
			match = tarp.Entry{Key: bytes.Clone(row.Key), Value: bytes.Clone(row.Value)}
		}
	}
	if match.Key == nil {
		t.Fatal("selected physical Source was not found")
	}
	return match
}

type testSourceValue []byte

func (v *testSourceValue) Put(_ []byte, value []byte) { *v = bytes.Clone(value) }
func (*testSourceValue) Delete([]byte)                {}

func newColdSnapshotTestGraph(t *testing.T) (*GraphCache[string, string], SnapshotVertex[string, string], SnapshotVertex[string, string]) {
	t.Helper()
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	expiration := time.Now().UTC().Truncate(time.Millisecond).Add(time.Hour)
	cold := SnapshotVertex[string, string]{Key: "visible:cold", Value: "durable", Expiration: expiration, HLC: hlc.Timestamp{WallNs: 10}}
	warm := SnapshotVertex[string, string]{Key: "visible:warm", Value: "pending", HLC: hlc.Timestamp{WallNs: 20}}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, batch graphstore.Writer) error {
		if err := rows.PutVertex(batch, gen, cold.Key, graphstore.Vertex[string]{Value: cold.Value, Expiration: cold.Expiration, HLC: cold.HLC}); err != nil {
			return err
		}
		return rows.PutVertex(batch, gen, "hidden:cold", graphstore.Vertex[string]{Value: "hidden", HLC: cold.HLC})
	}); err != nil {
		t.Fatal(err)
	}
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := view.Close(); err != nil {
			t.Error(err)
		}
	})
	graph := NewGraphCacheWithStaging[string, string](0)
	EnablePrefixIndex(graph)
	if err := graph.RestoreStorage(ctx, rows, view); err != nil {
		t.Fatal(err)
	}
	delete(graph.vertexHLC, cold.Key)
	if !graph.PutVertexWithExpirationHLC(warm.Key, warm.Value, warm.Expiration, warm.HLC) {
		t.Fatal("failed to install applied warm Vertex")
	}
	return graph, cold, warm
}

func stageExpectedSnapshotExpiryWatermark(t *testing.T, target *graphstore.Generation, deadline time.Time) {
	t.Helper()
	ctx := t.Context()
	if err := target.InspectBase(ctx, func(base *graphstore.ReadView, _ graphstore.GenerationRows) error {
		return target.Apply(func(gen uint64, w graphstore.Writer) error {
			return graphstore.StageVertexExpiryWatermark(ctx, base.Snapshot, w, gen, deadline)
		})
	}); err != nil {
		t.Fatal(err)
	}
}

type graphOnlyVertexFixture struct {
	graph  *GraphCache[string, string]
	db     *graphstore.DB
	rows   *graphstore.Rows[string, string]
	old    *graphstore.ReadView
	before graphstore.Vertex[string]
	key    string
	other  string
}

func newGraphOnlyVertexFixture(t *testing.T) graphOnlyVertexFixture {
	t.Helper()
	return openTestGraphOnlyVertexFixture(t, false)
}

func openTestGraphOnlyVertexFixture(t *testing.T, managed bool) graphOnlyVertexFixture {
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
	before := graphstore.Vertex[string]{Value: "predecessor", HLC: hlc.Timestamp{WallNs: 1}}
	key, other := "target:connected", "untouched"
	edge := graphstore.EdgeKey[string]{Tail: key, Head: other}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(rows.PutVertex(w, gen, key, before), rows.PutVertex(w, gen, other, before),
			putTestResetEdge(rows, w, gen, edge, graphstore.Edge{HLC: before.HLC}, graphstore.Source{Weight: 1, HLC: before.HLC}))
	}); err != nil {
		t.Fatal(err)
	}
	if err := rows.BuildSourceOrder(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](time.Hour)
	EnableStorageKeyPrefixIndex(graph)
	restore := graph.RestoreGraphOnlyStorageForServing
	if managed {
		graph.RetainDanglingEdgeHistory()
		prepareTestGraphOnlyTopology(t, graph, db, rows)
		restore = graph.RestoreGraphOnlyStorageWithConnectedOmission
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return restore(ctx, rows, view)
	}); err != nil {
		t.Fatal(err)
	}
	if managed {
		completeTestGraphOnlyTopology(t, graph)
		if !graph.UsesSettledUnprojectedEdgeHeaders() || graph.ResidentEdgeCount() != 0 || graph.vertices.Count() != 0 {
			t.Fatal("managed startup must keep complete topology and permanent connected Vertices on disk")
		}
	} else {
		if err := graph.CompleteStorageRecovery(ctx); err != nil {
			t.Fatal(err)
		}
		if err := graph.CertifyStorageVertexTombstones(ctx); err != nil {
			t.Fatal(err)
		}
		if !graph.vertices.Detach(key) {
			t.Fatal("the projected fixture must start with a connected descriptor")
		}
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	return graphOnlyVertexFixture{graph: graph, db: db, rows: rows, old: old, before: before, key: key, other: other}
}

func (f graphOnlyVertexFixture) checkSelected(t *testing.T, expected string, present bool, floor graphstore.Floor) {
	t.Helper()
	old, found, err := f.rows.GetVertex(f.old.Snapshot, f.old.Generation, f.key)
	if err != nil || !found || old != f.before {
		t.Fatalf("old pinned Vertex = %+v/%t/%v", old, found, err)
	}
	err = f.db.WithReadView(func(view *graphstore.ReadView) error {
		row, found, err := f.rows.GetVertex(view.Snapshot, view.Generation, f.key)
		if err != nil || found != present || found && row.Value != expected {
			t.Fatalf("selected Vertex = %+v/%t/%v, expected %q/%t", row, found, err, expected, present)
		}
		floorKey := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: f.key}
		selectedFloor, found, err := f.rows.GetFloor(view.Snapshot, view.Generation, floorKey)
		if err != nil || found != (floor.HLC != (hlc.Timestamp{})) || !equalStoredVertexFloor(selectedFloor, floor) {
			t.Fatalf("selected D4 = %+v/%t/%v, expected %+v", selectedFloor, found, err, floor)
		}
		degree, err := f.rows.GetTopologyDegree(view.Snapshot, view.Generation, f.key)
		if err != nil || degree != (graphstore.TopologyDegree{Out: 1}) {
			t.Fatalf("settled incidence = %+v/%v", degree, err)
		}
		row, found, err = f.rows.GetVertex(view.Snapshot, view.Generation, f.other)
		if err != nil || !found || row != f.before {
			t.Fatalf("other endpoint = %+v/%t/%v", row, found, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	wantCount := 1
	if present {
		wantCount++
	}
	wantCausal := wantCount
	if floor.HLC != (hlc.Timestamp{}) {
		wantCausal++
	}
	gotCausal := f.graph.CausalMetadataStats().VertexEntries
	if f.graph.VertexCount() != wantCount || gotCausal != wantCausal || f.graph.StorageError() != nil || f.graph.hasPendingVertexAbsencesLocked() {
		t.Fatalf("settled graph: count=%d, causal=%d, fault=%v, pending=%t", f.graph.VertexCount(), gotCausal, f.graph.StorageError(), f.graph.hasPendingVertexAbsencesLocked())
	}
}

func (f graphOnlyVertexFixture) writeAbsence(t *testing.T, owner *StoredVertexAbsence[string, string], floor graphstore.Floor, refused error) error {
	t.Helper()
	ctx := t.Context()
	keys := StorageKeys[string]{Vertices: []string{f.key}}
	return f.db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		var err error
		if floor.Expiration.IsZero() {
			err = owner.StoreRows(ctx, f.rows, snap, w, gen, keys)
		} else {
			err = f.graph.storage.withBorrowedRows(snap, gen, func(view *graphstore.ReadView) error {
				return owner.StoreTerminalRows(ctx, view, f.rows, w, keys, floor)
			})
		}
		if err != nil {
			return err
		}
		return refused
	})
}

func newStoredEdgeReadTestGraph(t *testing.T, tailDeadline time.Time, extend func(*graphstore.Rows[string, string], uint64, graphstore.Writer, graphstore.EdgeKey[string]) error) (*GraphCache[string, string], *graphstore.DB, *graphstore.Rows[string, string]) {
	t.Helper()
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	key := graphstore.EdgeKey[string]{Tail: "a", Head: "b"}
	stamp := hlc.Timestamp{WallNs: 1}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		if err := errors.Join(
			rows.PutVertex(w, gen, "a", graphstore.Vertex[string]{Expiration: tailDeadline}),
			rows.PutVertex(w, gen, "b", graphstore.Vertex[string]{}),
			putTestResetEdge(rows, w, gen, key, graphstore.Edge{HLC: stamp}, graphstore.Source{HLC: stamp, Weight: 1 << 24}),
		); err != nil || extend == nil {
			return err
		}
		return extend(rows, gen, w, key)
	}); err != nil {
		t.Fatal(err)
	}
	if err := rows.BuildSourceOrder(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return c.RestoreGraphOnlyStorageForServing(ctx, rows, view)
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	return c, db, rows
}

func recoverTestReceiptTopology(t *testing.T, db *graphstore.DB, rows *graphstore.Rows[string, string], applicationClock func() time.Time) *GraphCache[string, string] {
	t.Helper()
	ctx := t.Context()
	graph := NewGraphCacheWithStaging[string, string](0)
	graph.applicationClock = applicationClock
	graph.RetainDanglingEdgeHistory()
	if err := graph.EnableDurableContributionTombstoneRecovery(); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return graph.RestoreReceiptStorageWithConnectedOmission(ctx, rows, view)
	}); err != nil {
		t.Fatal(err)
	}
	if graph.UsesSettledUnprojectedEdgeHeaders() {
		t.Fatal("Receipt restore published its private topology")
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(graph.CertifyStorageVertexTombstones(ctx), graph.CertifyStorageContributionTombstones(ctx),
		graph.CertifyStorageEdgeTombstones(ctx)); err != nil {
		t.Fatal(err)
	}
	if !graph.storage.receiptVertexHeaders || !graph.UsesSettledUnprojectedEdgeHeaders() || graph.edges.count() != 0 {
		t.Fatal("Receipt header and settled Edge topology did not qualify independently")
	}
	return graph
}

// prepareTestGraphOnlyTopology gives a directly seeded cut the same durable
// projections as a nonempty managed startup.
func prepareTestGraphOnlyTopology(t *testing.T, graph *GraphCache[string, string], db *graphstore.DB, rows *graphstore.Rows[string, string]) {
	t.Helper()
	ctx := t.Context()
	if err := rows.EnsureIncomingEdgeIndex(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	if err := graph.EnableDurableContributionTombstoneRecovery(); err != nil {
		t.Fatal(err)
	}
}

func completeTestGraphOnlyTopology(t *testing.T, graph *GraphCache[string, string]) {
	t.Helper()
	ctx := t.Context()
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if err := graph.CertifyStorageVertexTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	if err := graph.CertifyStorageContributionTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
		t.Fatal(err)
	}
}

// Start the private sparse-header fixture from a complete, acknowledged
// topology. The scalar is the exact difference from that selected cut.
func prepareTestUnprojectedEdges[S comparable, T any](t *testing.T, graph *GraphCache[S, T], view *graphstore.ReadView, keys ...EdgeKey[S]) {
	t.Helper()
	graph.mu.Lock()
	defer graph.mu.Unlock()
	store := graph.storage
	if store.settledEdgeHeaderLineage != 0 || view.Database() != store.db || view.Revision != store.db.CommittedRevision() {
		t.Fatal("fixture must start on its current materialized cut")
	}
	if err := store.checkAppliedEdgeTombstoneCut(t.Context(), view); err != nil {
		t.Fatal(err)
	}
	stats, ready, err := store.rows.GetTopologyStats(view.Snapshot, view.Generation)
	projected := graph.edges.count()
	if err != nil || !ready || stats.Edges != uint64(projected) || len(keys) > projected {
		t.Fatalf("initial fixture does not have complete topology: %+v/%t/%v, projected %d", stats, ready, err, projected)
	}
	for _, key := range keys {
		physical := graphstore.EdgeKey[S](key)
		header, found, err := store.rows.GetEdge(view.Snapshot, view.Generation, physical)
		if err != nil || !found || !graph.appliedEdgeHeaderLocked(key, graph.edges.bucket(key.Tail, key.Head)).agreesWithCommitted(header, true) {
			t.Fatalf("fixture cannot omit Edge %v: %t/%v", key, found, err)
		}
		if err := store.rows.CheckIncomingEdge(view.Snapshot, view.Generation, physical); err != nil {
			t.Fatal(err)
		}
		graph.removeEdgeBucketLocked(key.Tail, key.Head)
	}
	store.settledEdgeHeaderLineage = view.Lineage()
	store.unprojectedEdgeCount = projected - graph.edges.count()
	if !graph.usesSettledUnprojectedEdgeHeadersLocked() || store.unprojectedEdgeCount != len(keys) || graph.edgeCountLocked() != projected {
		t.Fatal("fixture changed logical occupancy when it omitted headers")
	}
}

func checkTestEdgeOccupancy(t *testing.T, graph *GraphCache[string, string], edges, capacity int) {
	t.Helper()
	gotEdges := graph.EdgeCount()
	_, gotCapacity := graph.CapacityFootprint()
	if gotEdges != edges || gotCapacity != capacity {
		t.Fatalf("Edge count and capacity = %d/%d, want %d/%d", gotEdges, gotCapacity, edges, capacity)
	}
}

func assertStoredEdgeReadDetails(t *testing.T, c *GraphCache[string, string], key EdgeKey[string], want EdgeDetail) {
	t.Helper()
	w, exp, found := c.GetEdgeDetail(key.Tail, key.Head)
	if got := (EdgeDetail{Weight: w, Expiration: exp, Found: found}); got != want {
		t.Errorf("point Edge %v = %+v, want %+v", key, got, want)
	}
	missing := EdgeKey[string]{Tail: key.Tail, Head: "missing"}
	if got := c.GetEdgeDetails([]EdgeKey[string]{key, missing, key}); got[0] != want || got[1] != (EdgeDetail{}) || got[2] != want {
		t.Errorf("plural Edge %v = %+v, want %+v in both request positions", key, got, want)
	}
	if err := c.StorageError(); err != nil {
		t.Fatalf("raw Edge read fenced healthy storage: %v", err)
	}
}
