package graphcache

import (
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
}

func (w *corruptVertexRowWriter) Put(key, value []byte) {
	w.puts++
	if w.puts == w.corruptAt { // PutVertex writes primary bytes followed by metadata.
		value = nil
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
		c.prefixIndex.walkPrefix("", func(key string) bool {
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
