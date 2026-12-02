package graphcache

import (
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestVertexPutTransactionAbortRestoresExactState(t *testing.T) {
	c := newVertexTransactionTestCache()
	live := time.Now().Add(time.Hour)
	if _, err := c.PutVerticesWithExpirationHLCOutcomesChecked(
		[]VertexItem[string, string]{
			{Key: "replace", Value: "before searchable", Expiration: live},
			{Key: "expire", Value: "retained searchable", Expiration: live},
		},
		hlc.Timestamp{WallNs: 10},
		nil,
	); err != nil {
		t.Fatal(err)
	}
	if !c.ApplyVertexCausalBarrierHLC("floor", hlc.Timestamp{WallNs: 10}) {
		t.Fatal("seed floor-only Vertex")
	}
	c.AddEdgeWithExpiration("replace", "head", 1, live)
	before := captureVertexTransactionState(c)
	beforeVertices, beforeEdges, beforeDict := c.vertices, c.edges, c.dict
	beforePrefix, beforeSearch := c.prefixIndex, c.searchIndex

	tx, err := c.BeginVertexPut(
		[]VertexItem[string, string]{
			{Key: "replace", Value: "after searchable", Expiration: live},
			{Key: "new", Value: "new searchable", Expiration: live},
			{Key: "floor", Value: "resurrected", Expiration: live},
			{Key: "expire", Value: "gone", Expiration: time.Now().Add(-time.Hour)},
		},
		hlc.Timestamp{WallNs: 20},
		false,
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, clocked := c.vertexHLC["expire"]; clocked || !c.vertexHasFloorsLocked("expire") {
		t.Error("staged expired Vertex must retain only its floor")
	}
	if _, clocked := c.vertexHLC["floor"]; !clocked || c.vertexHasFloorsLocked("floor") {
		t.Error("staged resurrected Vertex must retain only its watermark")
	}
	if got := c.vertexCausalIdentityCount; got != 4 {
		t.Errorf("staged Vertex causal identities = %d, want 4", got)
	}
	tx.Abort()
	tx.Abort()

	if c.vertices != beforeVertices || c.edges != beforeEdges || c.dict != beforeDict ||
		c.prefixIndex != beforePrefix || c.searchIndex != beforeSearch {
		t.Fatal("Abort did not restore original state owners")
	}
	if after := captureVertexTransactionState(c); !equalVertexTransactionAbortState(after, before) {
		t.Fatalf("Put Abort drift: before=%+v after=%+v", before, after)
	}
	if got := c.SearchVertices("before", 10, ""); len(got) == 0 || got[0].ID != "replace" {
		t.Fatalf("Put Abort search state = %+v, want replace ranked first", got)
	}
}

func TestVertexDeleteTransactionAbortRestoresExactState(t *testing.T) {
	c := newVertexTransactionTestCache()
	expiration := time.Now().Add(time.Hour)
	if _, err := c.PutVerticesWithExpirationHLCOutcomesChecked(
		[]VertexItem[string, string]{
			{Key: "one", Value: "alpha", Expiration: expiration},
			{Key: "two", Value: "beta", Expiration: expiration},
		},
		hlc.Timestamp{WallNs: 10},
		nil,
	); err != nil {
		t.Fatal(err)
	}
	c.AddEdgeWithExpiration("one", "two", 1, expiration)
	before := captureVertexTransactionState(c)
	beforeVertices, beforeEdges, beforeDict := c.vertices, c.edges, c.dict
	beforePrefix, beforeSearch := c.prefixIndex, c.searchIndex

	tx, err := c.BeginVertexDelete(
		[]string{"one", "absent", "one"}, hlc.Timestamp{WallNs: 20}, expiration,
	)
	if err != nil {
		t.Fatal(err)
	}
	tx.Abort()
	tx.Abort()

	if c.vertices != beforeVertices || c.edges != beforeEdges || c.dict != beforeDict ||
		c.prefixIndex != beforePrefix || c.searchIndex != beforeSearch {
		t.Fatal("Abort did not restore original state owners")
	}
	if after := captureVertexTransactionState(c); !equalVertexTransactionAbortState(after, before) {
		t.Fatalf("Delete Abort drift: before=%+v after=%+v", before, after)
	}
	if weight, ok := c.GetWeight("one", "two"); !ok || weight != 1 {
		t.Fatalf("Abort changed incident edge = %v/%v", weight, ok)
	}
	if got := c.SearchVertices("alpha", 10, ""); len(got) != 1 || got[0].ID != "one" {
		t.Fatalf("Delete Abort search state = %+v, want one", got)
	}
}

func TestVertexPutTransactionAbortRestoresExpiredPhysicalSlot(t *testing.T) {
	c := newVertexTransactionTestCache()
	key := "expired-physical"
	expired := time.Now().Add(-time.Hour)
	c.mu.Lock()
	c.vertices.PutWithExpiration(key, "old", expired)
	c.dict.intern(key)
	c.prefixIndex.insert(key)
	c.mu.Unlock()
	before := captureVertexTransactionState(c)

	tx, err := c.BeginVertexPut(
		[]VertexItem[string, string]{{Key: key, Value: "new", Expiration: time.Now().Add(time.Hour)}},
		hlc.Timestamp{WallNs: 20}, true,
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	tx.Abort()

	value, expiration, present := c.vertices.PeekWithExpiration(key)
	if !present || value != "old" || !expiration.Equal(expired) {
		t.Fatalf("restored physical slot = %q/%v/%v, want old/%v/true", value, expiration, present, expired)
	}
	if after := captureVertexTransactionState(c); !equalVertexTransactionAbortState(after, before) {
		t.Fatalf("expired physical Abort drift: before=%+v after=%+v", before, after)
	}
}

func TestVertexPutTransactionAbortRestoresDictionaryFreeCells(t *testing.T) {
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	expiration := time.Now().Add(time.Hour)
	if err := c.PutVerticesWithExpirationChecked([]VertexItem[string, string]{
		{Key: "free-a", Value: "a", Expiration: expiration},
		{Key: "free-b", Value: "b", Expiration: expiration},
		{Key: "keep", Value: "keep", Expiration: expiration},
	}); err != nil {
		t.Fatal(err)
	}
	if deleted := c.DeleteVertices([]string{"free-a", "free-b"}); deleted != 2 {
		t.Fatalf("seed DeleteVertices = %d, want 2", deleted)
	}
	before := captureVertexTransactionState(c)

	tx, err := c.BeginVertexPut(
		[]VertexItem[string, string]{
			{Key: "new-a", Value: "a", Expiration: expiration},
			{Key: "new-b", Value: "b", Expiration: expiration},
			{Key: "keep", Value: "expired", Expiration: time.Now().Add(-time.Hour)},
		},
		hlc.Timestamp{WallNs: 20},
		false,
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	tx.Abort()

	if after := captureVertexTransactionState(c); !reflect.DeepEqual(after, before) {
		t.Fatalf("dictionary free-cell Abort drift: before=%+v after=%+v", before, after)
	}
}

func TestVertexPutTransactionAbortRestoresCausalDeadlineHeap(t *testing.T) {
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	now := time.Now()
	if _, err := c.DeleteVerticesHLCChecked(
		[]string{"later"}, hlc.Timestamp{WallNs: 10}, now.Add(2*time.Hour),
	); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DeleteVerticesHLCChecked(
		[]string{"earliest"}, hlc.Timestamp{WallNs: 10}, now.Add(time.Hour),
	); err != nil {
		t.Fatal(err)
	}
	before := captureVertexTransactionState(c)

	tx, err := c.BeginVertexPut(
		[]VertexItem[string, string]{{Key: "earliest", Value: "live", Expiration: now.Add(3 * time.Hour)}},
		hlc.Timestamp{WallNs: 20},
		false,
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	tx.Abort()

	if after := captureVertexTransactionState(c); !reflect.DeepEqual(after, before) {
		t.Fatalf("causal deadline Abort drift: before=%+v after=%+v", before, after)
	}
}

func TestVertexDeleteTransactionAbortRestoresEqualHLCTombstoneDeadline(t *testing.T) {
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	ts := hlc.Timestamp{WallNs: 20}
	earlier := time.Now().Add(time.Hour)
	if _, err := c.DeleteVerticesHLCChecked([]string{"key"}, ts, earlier); err != nil {
		t.Fatal(err)
	}
	before := captureVertexTransactionState(c)

	tx, err := c.BeginVertexDelete([]string{"key"}, ts, earlier.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	tx.Abort()

	if after := captureVertexTransactionState(c); !reflect.DeepEqual(after, before) {
		t.Fatalf("equal-HLC Delete Abort drift: before=%+v after=%+v", before, after)
	}
}

func TestVertexTransactionPanicRestoresStateAndLocks(t *testing.T) {
	c := newVertexTransactionTestCache()
	expiration := time.Now().Add(time.Hour)
	if err := c.PutVertexWithExpiration("victim", "searchable", expiration); err != nil {
		t.Fatal(err)
	}
	c.dict.mu.Lock()
	delete(c.dict.forward, "victim")
	c.dict.mu.Unlock()
	before := captureVertexTransactionState(c)

	var recovered any
	func() {
		defer func() { recovered = recover() }()
		_, _ = c.BeginVertexDelete(
			[]string{"victim"}, hlc.Timestamp{WallNs: 20}, expiration,
		)
	}()
	if recovered == nil {
		t.Fatal("malformed dictionary did not panic during staged apply")
	}
	if after := captureVertexTransactionState(c); !equalVertexTransactionAbortState(after, before) {
		t.Fatalf("panic rollback drift: before=%+v after=%+v", before, after)
	}
	if !c.mu.TryLock() {
		t.Fatal("panic left GraphCache lock held")
	}
	c.mu.Unlock()
	if !c.publicationGate.TryLock() {
		t.Fatal("panic left publication gate held")
	}
	c.publicationGate.Unlock()
	if !c.searchCommitMu.TryLock() {
		t.Fatal("panic left search commit lock held")
	}
	c.searchCommitMu.Unlock()
}

func TestStagedVertexPutPreservesColdClockMembershipAcrossAbort(t *testing.T) {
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
	now := time.Now().UTC()
	deadline := now.Add(time.Hour)
	old, next := hlc.Timestamp{WallNs: 10}, hlc.Timestamp{WallNs: 20}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, "live", graphstore.Vertex[string]{Value: "original live", HLC: old, Expiration: deadline}),
			rows.PutVertex(w, gen, "born", graphstore.Vertex[string]{Value: "original born", HLC: old, Expiration: deadline}),
			rows.PutVertex(w, gen, "implicit", graphstore.Vertex[string]{Value: "original implicit", Expiration: deadline}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	readGraph := func() *GraphCache[string, string] {
		t.Helper()
		c := NewGraphCacheWithStaging[string, string](0)
		c.applicationClock = func() time.Time { return now }
		cut, err := db.Read()
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(c.RestoreStorage(ctx, rows, cut), cut.Close()); err != nil {
			t.Fatal(err)
		}
		return c
	}
	c := readGraph()
	delete(c.vertexHLC, "live")
	delete(c.vertexHLC, "born")
	initial := c.CausalMetadataStats()
	items := []VertexItem[string, string]{
		{Key: "live", Value: "first", Expiration: deadline},
		{Key: "born", Value: "masked", Expiration: now},
		{Key: "live", Value: "last", Expiration: deadline},
		{Key: "implicit", Value: "first clock", Expiration: deadline},
	}
	keys := StorageKeys[string]{Vertices: []string{"live", "born", "implicit"}}
	change := func(reject error) {
		t.Helper()
		tx, err := c.BeginVertexPutContext(ctx, items, next, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Abort()
		live := PutOutcomeAppliedAndLive
		if outcomes := tx.Result().Outcomes; !slices.Equal(outcomes, []PutOutcome{live, PutOutcomeExpired, live, live}) {
			t.Fatalf("outcomes = %v", outcomes)
		}
		if c.vertexCausalIdentityCount != initial.VertexEntries+1 || c.vertexCausalHighWater != initial.VertexEntries+1 || c.vertexCausalBarriers["born"] != next {
			t.Fatalf("staged count/high-water/barrier = %d/%d/%v", c.vertexCausalIdentityCount, c.vertexCausalHighWater, c.vertexCausalBarriers["born"])
		}
		err = db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := tx.StoreRows(ctx, rows, snap, w, gen, keys); err != nil {
				return err
			}
			return reject
		})
		if !errors.Is(err, reject) {
			t.Fatalf("WAL = %v, want %v", err, reject)
		}
		if err == nil {
			tx.StorageVerticesPublished(keys)
			tx.Commit()
		}
	}
	change(errors.New("definite publication rejection"))
	if stats := c.CausalMetadataStats(); stats != initial || len(c.vertexHLC) != 0 {
		t.Fatalf("rollback changed sparse state or accounting: %+v clocks=%v", stats, c.vertexHLC)
	}
	for _, key := range []string{"live", "born", "implicit"} {
		if got, _, present, cold := c.vertices.PeekResident(key); !present || !cold || got != "" {
			t.Fatalf("rolled back %q = %q/%t/%t", key, got, present, cold)
		}
	}
	change(nil)
	reopened := readGraph()
	if got, found, err := reopened.ReadVertex("live"); err != nil || !found || got != "last" || reopened.vertexCausalBarriers["born"] != next {
		t.Fatalf("published graph %q/%t/%v barrier=%v", got, found, err, reopened.vertexCausalBarriers["born"])
	}
	if stats := c.CausalMetadataStats(); stats != reopened.CausalMetadataStats() {
		t.Fatalf("published accounting = %+v, reopened = %+v", stats, reopened.CausalMetadataStats())
	}
}

func TestStagesUseColdAndWarmAuthorityInAppliedView(t *testing.T) {
	c, cold, warm := newColdSnapshotTestGraph(t)
	now := time.Now().UTC()
	original := c.CausalMetadataStats()
	keys := []string{cold.Key, warm.Key, cold.Key}
	items := []VertexItem[string, string]{
		{Key: cold.Key, Value: "too old"},
		{Key: warm.Key, Value: "too old"},
	}
	put, err := c.BeginVertexPutInAppliedViewContext(t.Context(), items, hlc.Timestamp{WallNs: cold.HLC.WallNs - 1}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	outcomes := put.Result().Outcomes
	put.Abort()
	if !slices.Equal(outcomes, []PutOutcome{PutOutcomeSuperseded, PutOutcomeSuperseded}) {
		t.Fatalf("stale applied Put outcomes = %v", outcomes)
	}
	remove, err := c.BeginVertexDeleteInAppliedViewContext(t.Context(), keys, hlc.Timestamp{WallNs: warm.HLC.WallNs + 1}, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	deleted, entries := remove.Result(), c.vertexCausalIdentityCount
	remove.Abort()
	want := DeleteOutcomes{{Accepted: true, Existed: true}, {Accepted: true, Existed: true}, {Accepted: true}}
	if !slices.Equal(deleted, want) || entries != original.VertexEntries {
		t.Fatalf("applied Delete = %v, entries = %d, want %v and %d", deleted, entries, want, original.VertexEntries)
	}
	restored := vertexByKey(c.SnapshotVertices())
	if c.CausalMetadataStats() != original || restored[cold.Key] != cold || restored[warm.Key] != warm {
		t.Fatalf("aborted applied stages changed state: %+v", restored)
	}
}
