package graphcache

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/search"
	"github.com/anaregdesign/tarp"
)

func TestGraphMutationCommitAndAbort(t *testing.T) {
	for _, commit := range []bool{false, true} {
		t.Run(map[bool]string{false: "abort", true: "commit"}[commit], func(t *testing.T) {
			c := newVertexTransactionTestCache()
			now := time.Now()
			c.applicationClock = func() time.Time { return now }
			if err := c.PutVertex("collection", "collection"); err != nil {
				t.Fatal(err)
			}
			if err := c.PutVertex("reuse", "discard"); err != nil {
				t.Fatal(err)
			}
			c.DeleteVertices([]string{"reuse"})
			before := captureVertexTransactionState(c)
			tx, err := c.BeginGraphMutation(context.Background(), []VertexItem[string, string]{{Key: "item", Value: "searchable", Expiration: now.Add(time.Hour)}}, []EdgeItem[string]{{Tail: "collection", Head: "item", Weight: 2, ContribID: ContribID{1}}, {Tail: "collection", Head: "item", Weight: 3, ContribID: ContribID{2}}}, hlc.Timestamp{WallNs: 20}, 0, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Abort()
			result := tx.Result()
			if !reflect.DeepEqual(result.Vertices.Outcomes, []PutOutcome{PutOutcomeAppliedAndLive}) || !reflect.DeepEqual(result.Edges, []EdgeAddOutcome{{Effective: 2, Accepted: true}, {Effective: 5, Accepted: true}}) {
				t.Fatal(result)
			}
			if commit {
				tx.Commit()
			}
			tx.Abort()
			tx.Abort()
			assertTransactionPanics(t, tx.Commit)
			if !commit {
				after := captureVertexTransactionState(c)
				// Index generation/diagnostic counters are monotonic, while its
				// current graph/document representation must be exactly restored.
				if !equalVertexTransactionAbortState(before, after) {
					t.Fatalf("abort state drift: before=%+v after=%+v", before, after)
				}
				if got := c.SearchVertices("searchable", 10, "item"); len(got) != 0 {
					t.Fatal(got)
				}
			} else {
				if got, ok := c.GetWeight("collection", "item"); !ok || got != 5 {
					t.Fatal(got, ok)
				}
				if got := c.SearchVertices("searchable", 10, "item"); len(got) != 1 {
					t.Fatal(got)
				}
			}
		})
	}
}

func TestStoredGraphMutationStagesAddAlongsideItsVertexPut(t *testing.T) {
	ctx := t.Context()
	key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
	now := time.Now().UTC()
	rows, cut := coldEdgePutRows(t, key, 128, now.Add(time.Hour))
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	c.applicationClock = func() time.Time { return now }
	if err := c.RestoreStorage(ctx, rows, cut); err != nil {
		t.Fatal(err)
	}
	stamp := hlc.Timestamp{WallNs: 4}
	id := ContribID{0x91}
	tx, err := c.BeginGraphMutation(ctx, []VertexItem[string, string]{
		{Key: key.Tail, Value: "new tail"}, {Key: key.Head, Value: "new head"},
	}, []EdgeItem[string]{{Tail: key.Tail, Head: key.Head, Weight: 2, ContribID: id}}, stamp, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()
	if tx.edge.storedAppend == nil || !slices.Equal(tx.Result().Edges, []EdgeAddOutcome{{Effective: 150, Accepted: true}}) {
		t.Fatalf("mixed mutation did not plan the durable source: %+v", tx.Result())
	}
	keys := StorageKeys[string]{Vertices: []string{key.Tail, key.Head}, Edges: []EdgeKey[string]{EdgeKey[string](key)}}
	if err := cut.Database().UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return tx.StoreRows(ctx, rows, snap, w, gen, keys)
	}); err != nil {
		t.Fatal(err)
	}
	c.StoragePublished(keys)
	tx.Commit()
	if err := cut.Database().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		for key, want := range map[string]string{key.Tail: "new tail", key.Head: "new head"} {
			if row, found, err := rows.GetVertex(snap, gen, key); err != nil || !found || row.Value != want || row.HLC != stamp {
				t.Fatalf("mixed Vertex %q = %+v, found %t, err %v", key, row, found, err)
			}
		}
		if row, found, err := rows.GetSource(snap, gen, key, graphstore.SourceID{ContribID: id}); err != nil || !found || row.Weight != 2 || row.HLC != stamp {
			t.Fatalf("mixed Source = %+v, found %t, err %v", row, found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestStoredGraphMutationCountsRetainedSources(t *testing.T) {
	for _, test := range []struct {
		name        string
		adds        int
		unprojected bool
	}{
		{name: "Receipt serving", adds: 4},
		{name: "durable-only Edge", adds: GraphMutationMaxBucketRows - 1, unprojected: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			now := time.Now().UTC()
			key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
			rows, initial := coldEdgePutRows(t, key, test.adds, now.Add(time.Minute))
			db := initial.Database()
			deadline := now.Add(time.Hour)
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				v := graphstore.Vertex[string]{Value: "old", Expiration: deadline}
				return errors.Join(rows.PutVertex(w, gen, key.Tail, v), rows.PutVertex(w, gen, key.Head, v))
			}); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(rows.EnsureIncomingEdgeIndex(ctx, db), db.EnsureTopologyStats(ctx), db.EnsureTombstoneDeadlines(ctx)); err != nil {
				t.Fatal(err)
			}
			c := NewGraphCacheWithStaging[string, string](time.Hour)
			c.applicationClock = func() time.Time { return now }
			c.RetainDanglingEdgeHistory()
			if err := c.EnableDurableContributionTombstoneRecovery(); err != nil {
				t.Fatal(err)
			}
			restore := c.RestoreReceiptStorageForServing
			if test.unprojected {
				restore = c.RestoreGraphOnlyStorageWithConnectedOmission
			}
			if err := db.WithReadView(func(view *graphstore.ReadView) error { return restore(ctx, rows, view) }); err != nil {
				t.Fatal(err)
			}
			if err := c.CompleteStorageRecovery(ctx); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(c.CertifyStorageVertexTombstones(ctx), c.CertifyStorageContributionTombstones(ctx), c.CertifyStorageEdgeTombstones(ctx)); err != nil {
				t.Fatal(err)
			}
			if c.UsesSettledUnprojectedEdgeHeaders() != test.unprojected {
				t.Fatal("unexpected Edge projection")
			}
			now = now.Add(time.Minute)
			vertices := []VertexItem[string, string]{{Key: key.Head, Value: "new", Expiration: deadline}}
			edges := []EdgeItem[string]{
				{Tail: key.Tail, Head: key.Head, Weight: 2, ContribID: ContribID{1}},
				{Tail: key.Tail, Head: key.Head, Weight: 3, ContribID: ContribID{2}},
			}
			// Keep the row threshold assertion independent of host scheduling.
			// The actual mixed entry below owns the ordinary wall-time gates.
			counter := stagedGraphMutation[string, string]{ctx: ctx, deadline: time.Now().Add(time.Second), stored: true, edges: edges}
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				count, err := counter.countRetainedSourcesLocked(c, view)
				if test.unprojected {
					if !errors.Is(err, ErrGraphMutationBudget) {
						t.Fatalf("expiry hid a physical Source above the cap: %d/%v", count, err)
					}
				} else if err != nil || count != test.adds+2 {
					t.Fatalf("duplicate Edge slots or elapsed Sources changed the count: %d/%v", count, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			revision := db.CommittedRevision()
			tx, err := c.BeginStoredGraphMutation(ctx, vertices, edges, hlc.Timestamp{WallNs: 4}, 0, nil)
			if test.unprojected {
				if tx != nil {
					tx.Abort()
					t.Fatal("over-budget mutation reached hidden application")
				}
				if !errors.Is(err, ErrGraphMutationBudget) || c.StorageError() != nil || db.CommittedRevision() != revision {
					t.Fatalf("budget refusal changed publication: %v/%v, revision %d", err, c.StorageError(), db.CommittedRevision())
				}
				if value, found, err := c.ReadVertex(key.Head); err != nil || !found || value != "old" || c.EdgeCount() != 1 {
					t.Fatalf("budget refusal changed the graph: Vertex %q/%t/%v, Edges %d", value, found, err, c.EdgeCount())
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Abort()
			want := []EdgeAddOutcome{{Effective: 23, Accepted: true}, {Effective: 26, Accepted: true}}
			if got := tx.Result().Edges; !slices.Equal(got, want) {
				t.Fatalf("mixed duplicate-bucket result = %+v, want %+v", got, want)
			}
			keys := StorageKeys[string]{Vertices: []string{key.Head}, Edges: []EdgeKey[string]{EdgeKey[string](key)}, SkipImplicitVertices: true}
			if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
				return tx.StoreRows(ctx, rows, snap, w, gen, keys)
			}); err != nil {
				t.Fatal(err)
			}
			tx.StorageVerticesPublished(keys)
			c.StoragePublished(keys)
			tx.Commit()
			if got, exists := c.GetWeight(key.Tail, key.Head); !exists || got != 26 || db.CommittedRevision() != revision+1 {
				t.Fatalf("bounded mixed publication = %v/%t, revision %d", got, exists, db.CommittedRevision())
			}
		})
	}
}

func TestStoredGraphMutationUntouchedEndpointUsesAppliedCut(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
	}{
		{name: "cold endpoint plus staged insertion"},
		{name: "warm endpoint overrides elapsed committed row"},
		{name: "exact deadline", want: ErrEdgeEndpointNotLive},
		{name: "pending absence masks committed endpoint", want: ErrEdgeEndpointNotLive},
		{name: "missing committed metadata", want: graphstore.ErrInvalidRow},
		{name: "changed committed deadline", want: graphstore.ErrInvalidRow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			deadline := now.Add(time.Hour)
			prior := graphstore.Vertex[string]{Value: "untouched", Expiration: deadline}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				return errors.Join(rows.PutVertex(w, gen, "tail", prior), rows.MarkSourceOrder(w, gen))
			}); err != nil {
				t.Fatal(err)
			}
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = old.Close() }()
			c := NewGraphCacheWithStaging[string, string](time.Hour)
			c.applicationClock = func() time.Time { return now }
			if err := c.RestoreStorageForServing(ctx, rows, old); err != nil {
				t.Fatal(err)
			}
			if err := c.CompleteStorageRecovery(ctx); err != nil {
				t.Fatal(err)
			}
			switch tc.name {
			case "warm endpoint overrides elapsed committed row":
				if !c.PutVertexWithExpirationHLC("tail", "warm", deadline.Add(time.Hour), hlc.Timestamp{WallNs: 1}) {
					t.Fatal("could not install the applied warm endpoint")
				}
				now = deadline
			case "exact deadline":
				now = deadline
			case "pending absence masks committed endpoint":
				deletion, err := c.BeginStoredVertexDeleteWithoutTombstones(ctx, []string{"tail"})
				if err != nil {
					t.Fatal(err)
				}
				deletion.Commit()
				if c.pendingVertexAbsenceLocked("tail") != deletion.StoredAbsence() {
					t.Fatal("staged Delete did not retain its unacknowledged owner")
				}
			case "missing committed metadata", "changed committed deadline":
				if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
					if tc.name == "missing committed metadata" {
						return rows.DeleteVertex(w, gen, "tail")
					}
					changed := prior
					changed.Expiration = deadline.Add(time.Hour)
					return rows.PutVertex(w, gen, "tail", changed)
				}); err != nil {
					t.Fatal(err)
				}
			}

			stamp, id := hlc.Timestamp{WallNs: 2}, ContribID{1}
			edge := EdgeKey[string]{Tail: "tail", Head: "new"}
			tx, err := c.BeginGraphMutation(ctx, []VertexItem[string, string]{{Key: edge.Head, Value: "staged"}}, []EdgeItem[string]{
				{Tail: edge.Tail, Head: edge.Head, Weight: 2, ContribID: id},
			}, stamp, 0, nil)
			if !errors.Is(err, tc.want) || (tx == nil) != (tc.want != nil) {
				if tx != nil {
					tx.Abort()
				}
				t.Fatalf("mixed stage error = %v, want %v", err, tc.want)
			}
			if tx == nil {
				if _, _, present, _ := c.vertices.PeekResident(edge.Head); present || c.edges.bucket(edge.Tail, edge.Head) != nil {
					t.Fatal("endpoint refusal left a partial mixed graph")
				}
				if wantFence := errors.Is(tc.want, graphstore.ErrInvalidRow); (c.StorageError() != nil) != wantFence {
					t.Fatalf("storage fault = %v, want fence %t", c.StorageError(), wantFence)
				}
				return
			}
			defer tx.Abort()
			if tx.edge.storedAppend == nil || !slices.Equal(tx.Result().Edges, []EdgeAddOutcome{{Effective: 2, Accepted: true}}) {
				t.Fatalf("mixed stage did not retain its bounded Source plan: %+v", tx.Result())
			}
			if tc.name == "warm endpoint overrides elapsed committed row" {
				return
			}
			keys := StorageKeys[string]{Vertices: []string{edge.Head}, Edges: []EdgeKey[string]{edge}}
			if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
				return tx.StoreRows(ctx, rows, snap, w, gen, keys)
			}); err != nil {
				t.Fatal(err)
			}
			tx.StorageVerticesPublished(keys)
			tx.Commit()
			if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
				tail, found, err := rows.GetVertex(snap, gen, edge.Tail)
				if err != nil || !found || tail.Value != prior.Value || !tail.Expiration.Equal(prior.Expiration) || tail.HLC != prior.HLC {
					t.Fatalf("mixed stage rewrote untouched endpoint: %+v, found %t, err %v", tail, found, err)
				}
				row, found, err := rows.GetSource(snap, gen, graphstore.EdgeKey[string](edge), graphstore.SourceID{ContribID: id})
				if err != nil || !found || row.Weight != 2 || row.HLC != stamp {
					t.Fatalf("mixed Source = %+v, found %t, err %v", row, found, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// This context cancels exactly after the new Vertex becomes hidden. It checks
// the underlying slot directly, without reentering the graph visibility lock.
type graphMutationCancelAfterApply struct {
	context.Context
	cache *GraphCache[string, string]
}

func (ctx graphMutationCancelAfterApply) Err() error {
	if _, _, present := ctx.cache.vertices.PeekWithExpiration("new"); present {
		return context.Canceled
	}
	return nil
}

func TestGraphMutationCancelAfterHiddenApplyRollsBackUnion(t *testing.T) {
	c := newVertexTransactionTestCache()
	if err := c.PutVertex("collection", "original"); err != nil {
		t.Fatal(err)
	}
	before := captureVertexTransactionState(c)
	ctx := graphMutationCancelAfterApply{Context: context.Background(), cache: c}
	tx, err := c.BeginGraphMutation(ctx,
		[]VertexItem[string, string]{{Key: "new", Value: "hidden"}},
		[]EdgeItem[string]{{Tail: "collection", Head: "new", Weight: 2, ContribID: ContribID{1}}},
		hlc.Timestamp{WallNs: 1}, 0, nil)
	if tx != nil || !errors.Is(err, context.Canceled) {
		t.Fatal(tx, err)
	}
	after := captureVertexTransactionState(c)
	if !equalVertexTransactionAbortState(before, after) {
		t.Fatal("hidden cancellation did not undo the complete graph and dictionary")
	}
	if c.SearchVertices("hidden", 10, "new") != nil {
		t.Fatal("hidden search document survived cancellation")
	}
}

func TestGraphMutationPreWALBudgetsAbortHiddenState(t *testing.T) {
	for _, exclusive := range []bool{false, true} {
		c := NewGraphCacheWithStaging[string, string](time.Hour)
		tx, err := c.BeginGraphMutation(t.Context(), []VertexItem[string, string]{{Key: "a", Value: "value"}}, []EdgeItem[string]{{Tail: "a", Head: "a", Weight: 1, ContribID: ContribID{1}}}, hlc.Timestamp{WallNs: 1}, 0, nil)
		if err != nil {
			t.Fatal(err)
		}
		if exclusive {
			tx.mixed.lockedAt = time.Now().Add(-graphMutationLockBudget - time.Second)
		} else {
			tx.mixed.deadline = time.Now().Add(-time.Second)
		}
		err = tx.CheckBeforeWAL()
		tx.Abort()
		if !errors.Is(err, ErrGraphMutationBudget) || len(c.SnapshotVertices()) != 0 || len(c.SnapshotEdges()) != 0 {
			t.Fatal("expired hidden stage escaped", err)
		}
	}
}

func TestGraphMutationSearchReplacementIsBounded(t *testing.T) {
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	extract := func(_ string, value string) search.Document {
		c.mu.Lock()
		c.searchIndex = newSearchIndex[string](true, search.SearchAnalysisLimits{}, strings.Compare)
		c.mu.Unlock()
		return search.Text(value)
	}
	c.EnableSearchIndex(extract, strings.Compare)
	tx, err := c.BeginGraphMutation(context.Background(),
		[]VertexItem[string, string]{{Key: "a", Value: "a"}, {Key: "b", Value: "b"}},
		[]EdgeItem[string]{{Tail: "a", Head: "b", Weight: 1, ContribID: ContribID{1}}},
		hlc.Timestamp{WallNs: 1}, 0, nil)
	if tx != nil {
		tx.Abort()
	}
	if tx != nil || !errors.Is(err, ErrGraphMutationBudget) {
		t.Fatal(tx, err)
	}
	if len(c.SnapshotVertices()) != 0 || len(c.SnapshotEdges()) != 0 {
		t.Fatal("repreparation published a partial graph")
	}
}

func TestGraphMutationEndpointFailureLeavesWholeCallUnchanged(t *testing.T) {
	for _, expired := range []bool{false, true} {
		c := newVertexTransactionTestCache()
		now := time.Now()
		c.applicationClock = func() time.Time { return now }
		if err := c.PutVertex("collection", "kept"); err != nil {
			t.Fatal(err)
		}
		before := captureVertexTransactionState(c)
		item := VertexItem[string, string]{Key: "item", Value: "unpublished"}
		head := "missing"
		if expired {
			item.Expiration = now.Add(-time.Second)
			head = "item"
		}
		tx, err := c.BeginGraphMutation(context.Background(), []VertexItem[string, string]{item}, []EdgeItem[string]{{Tail: "collection", Head: head, Weight: 1, ContribID: ContribID{1}}}, hlc.Timestamp{WallNs: 20}, 0, nil)
		if tx != nil || !errors.Is(err, ErrEdgeEndpointNotLive) {
			t.Fatal(tx, err)
		}
		if after := captureVertexTransactionState(c); !reflect.DeepEqual(before, after) {
			t.Fatal("rejected call changed graph")
		}
	}
}

func TestGraphMutationProjectionConvergesAndDoesNotRevive(t *testing.T) {
	for _, order := range [][]int{{0, 1}, {1, 0}} {
		c := NewGraphCacheWithStaging[string, string](time.Hour)
		c.RetainDanglingEdgeHistory()
		if err := c.PutVertex("collection", "live"); err != nil {
			t.Fatal(err)
		}
		for _, i := range order {
			tx, err := c.BeginReplicatedGraphMutation(context.Background(), []VertexItem[string, string]{{Key: "item", Value: []string{"old", "winner"}[i]}}, []EdgeItem[string]{{Tail: "collection", Head: "item", Weight: 1, ContribID: ContribID{byte(i + 1)}}}, hlc.Timestamp{WallNs: int64(i + 1)}, 0)
			if err != nil {
				t.Fatal(err)
			}
			if i == 0 && order[0] == 1 && slices.Contains(tx.Result().Vertices.Outcomes, PutOutcomeAppliedAndLive) {
				t.Fatal("losing Vertex was accepted")
			}
			tx.Commit()
		}
		if got, _ := c.GetVertex("item"); got != "winner" {
			t.Fatal(got)
		}
		if got, _ := c.GetWeight("collection", "item"); got != 2 {
			t.Fatal(got)
		}
		// A relay's locally losing Vertex must not suppress the origin Add.
		tx, err := c.BeginReplicatedGraphMutation(context.Background(), nil, []EdgeItem[string]{{Tail: "absent", Head: "item", Weight: 1, ContribID: ContribID{3}}}, hlc.Timestamp{WallNs: 3}, 0)
		if err != nil {
			t.Fatal(err)
		}
		tx.Commit()
		if _, ok := c.GetVertex("absent"); ok {
			t.Fatal("trusted Add revived an endpoint")
		}
	}
	// Negative control: rejecting an entire older call after a newer Vertex
	// loses contribution 1 in one order, while accepting both retains it.
	wholeCall := func(order []int) int {
		latest, total := 0, 0
		for _, v := range order {
			if v > latest {
				latest = v
				total++
			}
		}
		return total
	}
	if wholeCall([]int{1, 2}) == wholeCall([]int{2, 1}) {
		t.Fatal("whole-call rejection counterexample lost")
	}
}

func TestGraphMutationPreparationReentryAndBounds(t *testing.T) {
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	EnablePrefixIndex(c)
	c.EnableSearchIndex(func(_ string, value string) search.Document { c.GetVertex("observe"); return search.Text(value) }, strings.Compare)
	vertices := []VertexItem[string, string]{{Key: "a", Value: "searchable"}, {Key: "b", Value: "target"}}
	edges := []EdgeItem[string]{{Tail: "a", Head: "b", Weight: 1, ContribID: ContribID{1}}}
	tx, err := c.BeginGraphMutation(context.Background(), vertices, edges, hlc.Timestamp{WallNs: 1}, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if tx, err := c.BeginGraphMutation(ctx, vertices, edges, hlc.Timestamp{WallNs: 2}, 0, nil); tx != nil || !errors.Is(err, context.Canceled) {
		t.Fatal(tx, err)
	}
	for _, bad := range [][]VertexItem[string, string]{nil, {vertices[0], vertices[0]}, make([]VertexItem[string, string], GraphMutationMaxItems)} {
		if tx, err := c.BeginGraphMutation(context.Background(), bad, edges, hlc.Timestamp{WallNs: 2}, 0, nil); tx != nil || !errors.Is(err, ErrGraphMutationShape) {
			t.Fatal(tx, err)
		}
	}
	// Retained expired rows count before clone or opportunistic pruning.
	c.mu.Lock()
	bucket := c.edges.bucket("a", "b")
	bucket.mu.Lock()
	bucket.values = make([]weightValue, GraphMutationMaxBucketRows+1)
	bucket.mu.Unlock()
	c.mu.Unlock()
	if tx, err := c.BeginGraphMutation(context.Background(), vertices, edges, hlc.Timestamp{WallNs: 2}, 0, nil); tx != nil || !errors.Is(err, ErrGraphMutationBudget) {
		t.Fatal(tx, err)
	}
}

func TestStoredGraphMutationRechecksOmittedEndpointAtPublication(t *testing.T) {
	ctx := t.Context()
	node := hlc.NodeID{1}
	db, err := graphstore.Open(ctx, t.TempDir(), node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	vertex := graphstore.Vertex[string]{Value: "before", HLC: hlc.Timestamp{WallNs: 1, NodeID: node}}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
		return errors.Join(rows.PutVertex(writer, gen, "tail", vertex), rows.MarkSourceOrder(writer, gen))
	}); err != nil {
		t.Fatal(err)
	}
	c := NewGraphCacheWithStaging[string, string](0)
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return c.RestoreReceiptStorageForServing(ctx, rows, view)
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if _, _, present, _ := c.vertices.PeekResident("tail"); present {
		t.Fatal("isolated endpoint has a descriptor")
	}
	pair := EdgeKey[string]{Tail: "tail", Head: "head"}
	tx, err := c.BeginStoredGraphMutation(ctx,
		[]VertexItem[string, string]{{Key: pair.Head, Value: "new"}},
		[]EdgeItem[string]{{Tail: pair.Tail, Head: pair.Head, Weight: 2, ContribID: ContribID{1}}},
		hlc.Timestamp{WallNs: 2, NodeID: node}, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tx.Abort)
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
		// Keep the admitted canonical header while removing its attachment key.
		return rows.PutVertex(&dropMixedVertexAttachment{Writer: writer}, gen, pair.Tail, vertex)
	}); err != nil {
		t.Fatal(err)
	}
	keys := StorageKeys[string]{Vertices: []string{pair.Head}, Edges: []EdgeKey[string]{pair}, SkipImplicitVertices: true}
	err = db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, writer graphstore.Writer) error {
		return tx.StoreRows(ctx, rows, snap, writer, gen, keys)
	})
	if !errors.Is(err, ErrStoredVertexWriterPreimage) || !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("missing attachment accepted at publication: %v", err)
	}
	tx.Abort()
	if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		if _, found, err := rows.GetEdge(snap, gen, graphstore.EdgeKey[string](pair)); found || err != nil {
			t.Fatalf("refused mutation left Edge: present=%t, error=%v", found, err)
		}
		if _, found, err := rows.GetVertexMetadata(snap, gen, pair.Head); found || err != nil {
			t.Fatalf("refused mutation left Vertex: present=%t, error=%v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

type dropMixedVertexAttachment struct {
	graphstore.Writer
	writes int
}

func (w *dropMixedVertexAttachment) Put(key, value []byte) {
	w.writes++
	if w.writes == 1 { // The typed writer emits the attachment before its header.
		w.Delete(key)
		return
	}
	w.Writer.Put(key, value)
}

func TestSparseStoredGraphMutationKeepsTerminalEndpointAbsent(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	id := hlc.NodeID{1}
	db, err := graphstore.Open(ctx, dir, id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	const tail, head = "omitted-tail", "omitted-head"
	now := time.Now().UTC()
	prior := graphstore.Vertex[string]{Value: strings.Repeat("old", 1024), Expiration: now.Add(time.Hour), HLC: hlc.Timestamp{WallNs: 5, NodeID: id}}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(rows.PutVertex(w, gen, tail, prior), rows.PutVertex(w, gen, head, prior), rows.MarkSourceOrder(w, gen))
	}); err != nil {
		t.Fatal(err)
	}
	restore := func(db *graphstore.DB) *GraphCache[string, string] {
		t.Helper()
		c := NewGraphCacheWithStaging[string, string](0)
		c.applicationClock = func() time.Time { return now }
		c.RetainDanglingEdgeHistory()
		EnableStorageKeyPrefixIndex(c)
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			return c.RestoreGraphOnlyStorageForServing(ctx, rows, view)
		}); err != nil {
			t.Fatal(err)
		}
		if err := c.CompleteStorageRecovery(ctx); err != nil {
			t.Fatal(err)
		}
		return c
	}
	c := restore(db)
	assertBefore := func() {
		t.Helper()
		if c.VertexCount() != 2 || c.vertices.Count() != 0 || c.EdgeCount() != 0 || c.StorageError() != nil {
			t.Fatalf("unpublished mixed mutation changed sparse graph: %d/%d/%d/%v",
				c.VertexCount(), c.vertices.Count(), c.EdgeCount(), c.StorageError())
		}
		if value, found, err := c.ReadVertex(head); err != nil || !found || value != prior.Value {
			t.Fatalf("old finite Vertex = %q/%t/%v", value, found, err)
		}
	}
	assertBefore()
	stamp := hlc.Timestamp{WallNs: 9, NodeID: id}
	vertices := []VertexItem[string, string]{{Key: head, Value: "expired-at-apply", Expiration: now}}
	sourceID := ContribID{3}
	edges := []EdgeItem[string]{{Tail: tail, Head: head, Weight: 2, ContribID: sourceID}}
	if tx, err := c.BeginStoredGraphMutation(ctx, vertices, edges, stamp, 0, nil); tx != nil || !errors.Is(err, ErrEdgeEndpointNotLive) {
		if tx != nil {
			tx.Abort()
		}
		t.Fatalf("local Add admitted equality-expired final endpoint: %v/%v", tx, err)
	}
	if tx, err := c.BeginStoredReplicatedGraphMutation(ctx, vertices, edges, stamp, GraphMutationMaxScratchBytes-1024); tx != nil || !errors.Is(err, ErrGraphMutationBudget) {
		if tx != nil {
			tx.Abort()
		}
		t.Fatalf("mixed omitted preimages escaped scratch limit: %v/%v", tx, err)
	}
	assertBefore()
	begin := func() *GraphMutationTransaction[string, string] {
		t.Helper()
		tx, err := c.BeginStoredReplicatedGraphMutation(ctx, vertices, edges, stamp, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tx.Abort)
		result := tx.Result()
		if !slices.Equal(result.Vertices.Outcomes, []PutOutcome{PutOutcomeExpired}) ||
			!slices.Equal(result.Edges, []EdgeAddOutcome{{Effective: 2, Accepted: true}}) ||
			!slices.Equal(tx.edge.promotedEndpoints, []string{tail}) {
			t.Fatalf("receiver restored a removed endpoint or lost its Source: %+v, promoted %v", result, tx.edge.promotedEndpoints)
		}
		return tx
	}
	begin().Abort()
	assertBefore()
	tx := begin()
	pair := EdgeKey[string]{Tail: tail, Head: head}
	keys := StorageKeys[string]{Vertices: []string{head}, Edges: []EdgeKey[string]{pair}, SkipImplicitVertices: true}
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return tx.StoreRows(ctx, rows, snap, w, gen, keys)
	}); err != nil {
		t.Fatal(err)
	}
	tx.StorageVerticesPublished(keys)
	tx.Commit()
	assertSelected := func() {
		t.Helper()
		if c.VertexCount() != 1 || c.vertices.Count() != 1 || c.EdgeCount() != 1 {
			t.Fatalf("mixed physical Vertex/resident Vertex/retained Edge counts = %d/%d/%d", c.VertexCount(), c.vertices.Count(), c.EdgeCount())
		}
		if _, found, err := c.ReadVertex(head); err != nil || found {
			t.Fatalf("terminal endpoint became readable: %t/%v", found, err)
		}
		if _, found := c.GetWeight(tail, head); found {
			t.Fatal("dangling peer Source became a public Edge")
		}
	}
	assertSelected()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = graphstore.Open(ctx, dir, id)
	if err != nil {
		t.Fatal(err)
	}
	c = restore(db)
	assertSelected()
	if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		unchanged, found, err := rows.GetVertex(snap, gen, tail)
		if err != nil || !found || unchanged.Value != prior.Value || unchanged.HLC != prior.HLC || !unchanged.Expiration.Equal(prior.Expiration) {
			t.Fatalf("untouched promoted endpoint = %+v/%t/%v", unchanged, found, err)
		}
		floor, found, err := rows.GetFloor(snap, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: head})
		if err != nil || !found || floor.HLC != stamp {
			t.Fatalf("reopened D3 = %+v/%t/%v", floor, found, err)
		}
		source, found, err := rows.GetSource(snap, gen, graphstore.EdgeKey[string](pair), graphstore.SourceID{ContribID: sourceID})
		if err != nil || !found || source.HLC != stamp || source.Weight != 2 {
			t.Fatalf("reopened dangling Source = %+v/%t/%v", source, found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestStoredMixedChecksOmittedFiniteEndpoint(t *testing.T) {
	for _, test := range []struct {
		name            string
		peer, graphOnly bool
	}{
		{name: "Receipt local"},
		{name: "Receipt peer", peer: true},
		{name: "GraphOnly local", graphOnly: true},
		{name: "GraphOnly peer", graphOnly: true, peer: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, node := t.Context(), hlc.NodeID{1}
			db, err := graphstore.Open(ctx, t.TempDir(), node)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
			if err != nil {
				t.Fatal(err)
			}
			now := time.Unix(1700000000, 0).UTC()
			prior := graphstore.Vertex[string]{Value: "finite", HLC: hlc.Timestamp{WallNs: 1, NodeID: node}, Expiration: now.Add(time.Hour)}
			anchor := graphstore.EdgeKey[string]{Tail: "finite", Head: "permanent"}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				return errors.Join(rows.PutVertex(w, gen, anchor.Tail, prior), rows.PutVertex(w, gen, anchor.Head, graphstore.Vertex[string]{}),
					putTestResetEdge(rows, w, gen, anchor, graphstore.Edge{HLC: prior.HLC}, graphstore.Source{HLC: prior.HLC, Weight: 5}))
			}); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(db.EnsureTombstoneDeadlines(ctx), rows.EnsureSourceOrder(ctx, db), rows.EnsureIncomingEdgeIndex(ctx, db), db.EnsureTopologyStats(ctx)); err != nil {
				t.Fatal(err)
			}
			var graph *GraphCache[string, string]
			if test.graphOnly {
				graph = NewGraphCacheWithStaging[string, string](0)
				graph.applicationClock = func() time.Time { return now }
				graph.RetainDanglingEdgeHistory()
				if err := graph.EnableDurableContributionTombstoneRecovery(); err != nil {
					t.Fatal(err)
				}
				if err := db.WithReadView(func(view *graphstore.ReadView) error {
					return graph.RestoreGraphOnlyStorageWithConnectedOmission(ctx, rows, view)
				}); err != nil {
					t.Fatal(err)
				}
				if err := graph.CompleteStorageRecovery(ctx); err != nil {
					t.Fatal(err)
				}
				if err := errors.Join(graph.CertifyStorageVertexTombstones(ctx), graph.CertifyStorageContributionTombstones(ctx), graph.CertifyStorageEdgeTombstones(ctx)); err != nil {
					t.Fatal(err)
				}
				if _, _, found, _ := graph.vertices.PeekResident(anchor.Tail); found || !graph.UsesSettledUnprojectedEdgeHeaders() {
					t.Fatal("GraphOnly did not omit the finite Vertex on its certified startup cut")
				}
			} else {
				graph = recoverTestReceiptTopology(t, db, rows, func() time.Time { return now })
				if _, _, found, _ := graph.vertices.PeekResident(anchor.Tail); found {
					t.Fatal("certified Receipt restore retained the finite connected descriptor")
				}
			}
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			stamp := hlc.Timestamp{WallNs: 2, NodeID: node}
			pair := EdgeKey[string]{Tail: anchor.Head, Head: anchor.Tail}
			id := ContribID{8}
			vertices := []VertexItem[string, string]{{Key: "independent", Value: "replacement"}}
			edges := []EdgeItem[string]{{Tail: pair.Tail, Head: pair.Head, Weight: 7, ContribID: id}}
			begin := func() *GraphMutationTransaction[string, string] {
				t.Helper()
				var tx *GraphMutationTransaction[string, string]
				var err error
				if test.peer {
					tx, err = graph.BeginStoredReplicatedGraphMutation(ctx, vertices, edges, stamp, 0)
				} else {
					tx, err = graph.BeginStoredGraphMutation(ctx, vertices, edges, stamp, 0, nil)
				}
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(tx.Abort)
				got := tx.Result()
				preimage := tx.vertex.stage.checkedVertexBefore[anchor.Tail]
				if !slices.Equal(got.Vertices.Outcomes, []PutOutcome{PutOutcomeAppliedAndLive}) ||
					!slices.Equal(got.Edges, []EdgeAddOutcome{{Accepted: true, Effective: 7}}) ||
					!preimage.checkDegree || preimage.degree.Out != 1 || preimage.receiptHeader == nil ||
					len(tx.edge.promotedEndpoints) != 0 {
					t.Fatalf("mixed result or finite preimage = %+v, %+v, %v", got, preimage, tx.edge.promotedEndpoints)
				}
				return tx
			}
			keys := StorageKeys[string]{Vertices: []string{"independent"}, Edges: []EdgeKey[string]{pair}, SkipImplicitVertices: true}
			tx := begin()
			refusal := errors.New("refuse mixed WAL")
			if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
				if err := tx.StoreRows(ctx, rows, snap, w, gen, keys); err != nil {
					return err
				}
				return refusal
			}); !errors.Is(err, refusal) {
				t.Fatalf("refused mixed write = %v", err)
			}
			tx.Abort()
			if _, _, found, _ := graph.vertices.PeekResident(anchor.Tail); found || graph.VertexCount() != 2 || graph.EdgeCount() != 1 {
				t.Fatal("refusal changed the applied cut or retained a finite descriptor")
			}
			writeFinite := func(value string) {
				t.Helper()
				row := prior
				row.Value = value
				if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
					return rows.PutVertex(w, gen, anchor.Tail, row)
				}); err != nil {
					t.Fatal(err)
				}
			}
			tx = begin()
			writeFinite("updated finite payload")
			if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
				return tx.StoreRows(ctx, rows, snap, w, gen, keys)
			}); !errors.Is(err, ErrStoredVertexWriterPreimage) {
				t.Fatalf("mixed writer accepted a changed finite payload with the original metadata: %v", err)
			}
			tx.Abort()
			writeFinite(prior.Value)
			tx = begin()
			expected := graph.AppliedTombstoneWitnesses()
			committed, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
				return tx.StoreRows(ctx, rows, snap, w, gen, keys)
			}, nil, expected)
			if err != nil {
				t.Fatal(err)
			}
			tx.StorageVerticesPublished(keys)
			graph.StoragePublished(keys)
			if err := errors.Join(graph.StorageVertexTombstonesPublished(expected.Vertex, committed.Vertex),
				graph.StorageEdgeWritePublished(expected.Edge, committed.Edge, keys),
				graph.StorageContributionTombstonesPublished(expected.Contribution, committed.Contribution, nil)); err != nil {
				t.Fatal(err)
			}
			if err := tx.StorageNewEdgesSettled(ctx); err != nil {
				t.Fatal(err)
			}
			tx.Commit()
			if _, _, found, _ := graph.vertices.PeekResident(anchor.Tail); found || graph.VertexCount() != 3 || graph.EdgeCount() != 2 {
				t.Fatal("mixed acknowledgement lost the applied census or retained a finite descriptor")
			}
			if _, found, err := rows.GetEdge(old.Snapshot, old.Generation, graphstore.EdgeKey[string](pair)); err != nil || found {
				t.Fatalf("old read pin acquired the new Edge: %t/%v", found, err)
			}
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				row, found, err := rows.GetVertex(view.Snapshot, view.Generation, anchor.Tail)
				if err != nil || !found || row != prior {
					t.Fatalf("selected finite Vertex = %+v/%t/%v", row, found, err)
				}
				source, found, err := rows.GetSource(view.Snapshot, view.Generation, graphstore.EdgeKey[string](pair), graphstore.SourceID{ContribID: id})
				if err != nil || !found || source.Weight != 7 || source.HLC != stamp {
					t.Fatalf("selected Source = %+v/%t/%v", source, found, err)
				}
				return view.Rows().VerifyGraphMetadata(ctx)
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestStoredMixedMutationChecksPermanentConnectedVertices(t *testing.T) {
	for _, test := range []struct {
		name       string
		replicated bool
		durable    bool
	}{
		{name: "local"},
		{name: "peer", replicated: true},
		{name: "local durable topology", durable: true},
		{name: "peer durable topology", replicated: true, durable: true},
	} {
		run := func(t *testing.T) {
			ctx := t.Context()
			node, dir := hlc.NodeID{1}, t.TempDir()
			db, err := graphstore.Open(ctx, dir, node)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
			if err != nil {
				t.Fatal(err)
			}
			const putKey, endpoint, large, finite = "replace", "untouched", "large", "finite"
			now := time.Now()
			prior := graphstore.Vertex[string]{Value: "original", HLC: hlc.Timestamp{WallNs: 1, NodeID: node}}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				for _, key := range []string{putKey, endpoint, large, finite} {
					row := prior
					switch key {
					case large:
						row.Value = strings.Repeat("x", 1<<20)
					case finite:
						row.Expiration = now.Add(time.Hour)
					}
					if err := rows.PutVertex(w, gen, key, row); err != nil {
						return err
					}
					if key != finite {
						pair := graphstore.EdgeKey[string]{Tail: key, Head: finite}
						if err := putTestResetEdge(rows, w, gen, pair, graphstore.Edge{HLC: prior.HLC},
							graphstore.Source{Weight: 1, HLC: prior.HLC}); err != nil {
							return err
						}
					}
				}
				return rows.MarkSourceOrder(w, gen)
			}); err != nil {
				t.Fatal(err)
			}
			if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
				t.Fatal(err)
			}
			if test.durable {
				if err := errors.Join(rows.EnsureIncomingEdgeIndex(ctx, db), db.EnsureTopologyStats(ctx)); err != nil {
					t.Fatal(err)
				}
			}
			restore := func() *GraphCache[string, string] {
				t.Helper()
				graph := NewGraphCacheWithStaging[string, string](0)
				graph.RetainDanglingEdgeHistory()
				restore := graph.RestoreReceiptStorageForServing
				if test.durable {
					if err := graph.EnableDurableContributionTombstoneRecovery(); err != nil {
						t.Fatal(err)
					}
					restore = graph.RestoreGraphOnlyStorageWithConnectedOmission
				}
				if err := db.WithReadView(func(view *graphstore.ReadView) error {
					return restore(ctx, rows, view)
				}); err != nil {
					t.Fatal(err)
				}
				if err := graph.CompleteStorageRecovery(ctx); err != nil {
					t.Fatal(err)
				}
				if err := errors.Join(graph.CertifyStorageVertexTombstones(ctx), graph.CertifyStorageContributionTombstones(ctx),
					graph.CertifyStorageEdgeTombstones(ctx)); err != nil {
					t.Fatal(err)
				}
				if graph.UsesSettledUnprojectedEdgeHeaders() != test.durable {
					t.Fatal("unexpected settled topology profile")
				}
				return graph
			}
			graph := restore()
			for _, key := range []string{putKey, endpoint} {
				if removed := graph.vertices.Detach(key); removed == test.durable {
					t.Fatalf("unexpected connected descriptor %q at startup", key)
				}
			}
			if _, _, _, cold := graph.vertices.PeekResident(large); cold == test.durable {
				t.Fatal("unexpected connected predecessor descriptor")
			}
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			stamp := hlc.Timestamp{WallNs: 2, NodeID: node}
			vertices := []VertexItem[string, string]{{Key: putKey, Value: "replacement"}}
			edges := []EdgeItem[string]{
				{Tail: putKey, Head: endpoint, Weight: 2, ContribID: ContribID{2}},
				{Tail: putKey, Head: endpoint, Weight: 3, ContribID: ContribID{1}},
				{Tail: large, Head: finite, Weight: 4, ContribID: ContribID{3}},
			}
			begin := func() *GraphMutationTransaction[string, string] {
				t.Helper()
				// Exercise the existing scratch owner near its budget. Charging
				// the retained large payload would make this stage fail.
				const owned = GraphMutationMaxScratchBytes - 64<<10
				var tx *GraphMutationTransaction[string, string]
				var err error
				if test.replicated {
					tx, err = graph.BeginStoredReplicatedGraphMutation(ctx, vertices, edges, stamp, owned)
				} else {
					tx, err = graph.BeginStoredGraphMutation(ctx, vertices, edges, stamp, owned, nil)
				}
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(tx.Abort)
				got := tx.Result()
				if !slices.Equal(got.Vertices.Outcomes, []PutOutcome{PutOutcomeAppliedAndLive}) ||
					!slices.Equal(got.Edges, []EdgeAddOutcome{{Effective: 2, Accepted: true}, {Effective: 5, Accepted: true}, {Effective: 5, Accepted: true}}) {
					t.Fatalf("mixed result = %+v", got)
				}
				proof := tx.vertex.stage.checkedVertexBefore
				wantProofs := 2
				if test.durable {
					wantProofs += 2
					preimage := proof[finite]
					if !preimage.checkDegree || preimage.degree != (graphstore.TopologyDegree{In: 3}) || preimage.receiptHeader == nil {
						t.Fatalf("omitted finite endpoint lacks exact physical proof: %+v", preimage)
					}
				}
				if len(proof) != wantProofs || proof[putKey].degree.Out != 1 || proof[endpoint].degree.Out != 1 ||
					len(tx.edge.promotedEndpoints) != 0 || graph.vertexCountLocked() != 4 {
					t.Fatalf("mixed custody: proofs=%v, promotions=%v, count=%d", proof, tx.edge.promotedEndpoints, graph.vertexCountLocked())
				}
				return tx
			}
			pair := EdgeKey[string]{Tail: putKey, Head: endpoint}
			keys := StorageKeys[string]{Vertices: []string{putKey}, Edges: []EdgeKey[string]{pair, {Tail: large, Head: finite}}, SkipImplicitVertices: true}
			publish := func(tx *GraphMutationTransaction[string, string], refusal error) error {
				return db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
					if err := tx.StoreRows(ctx, rows, snap, w, gen, keys); err != nil {
						return err
					}
					return refusal
				})
			}
			checkHiddenRollback := func() {
				t.Helper()
				if graph.VertexCount() != 4 || graph.EdgeCount() != 3 || graph.StorageError() != nil {
					t.Fatalf("mixed rollback left state: V=%d E=%d err=%v", graph.VertexCount(), graph.EdgeCount(), graph.StorageError())
				}
				for _, key := range []string{putKey, endpoint} {
					if _, _, found, _ := graph.vertices.PeekResident(key); found {
						t.Fatalf("rolled-back descriptor %q remained resident", key)
					}
				}
			}
			tx := begin()
			refusal := errors.New("definite mixed WAL rejection")
			if err := publish(tx, refusal); !errors.Is(err, refusal) {
				t.Fatalf("definite WAL rejection = %v", err)
			}
			tx.Abort()
			checkHiddenRollback()

			tx = begin()
			writeEndpoint := func(value string) {
				t.Helper()
				row := prior
				row.Value = value
				if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
					return rows.PutVertex(w, gen, endpoint, row)
				}); err != nil {
					t.Fatal(err)
				}
			}
			writeEndpoint("new bytes, same metadata")
			if err := publish(tx, nil); !errors.Is(err, ErrStoredVertexWriterPreimage) {
				t.Fatalf("changed untouched endpoint admitted by mixed writer: %v", err)
			}
			tx.Abort()
			checkHiddenRollback()
			writeEndpoint(prior.Value)

			tx = begin()
			expected := graph.AppliedTombstoneWitnesses()
			committed, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
				return tx.StoreRows(ctx, rows, snap, w, gen, keys)
			}, nil, expected)
			if err != nil {
				t.Fatal(err)
			}
			tx.StorageVerticesPublished(keys)
			graph.StoragePublished(keys)
			if err := errors.Join(graph.StorageVertexTombstonesPublished(expected.Vertex, committed.Vertex),
				graph.StorageEdgeWritePublished(expected.Edge, committed.Edge, keys),
				graph.StorageContributionTombstonesPublished(expected.Contribution, committed.Contribution, nil)); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(tx.StorageVerticesSettled(ctx, keys.Vertices), tx.StorageNewEdgesSettled(ctx)); err != nil {
				t.Fatal(err)
			}
			tx.Commit()
			if _, _, present, _ := graph.vertices.PeekResident(endpoint); present {
				t.Fatal("untouched connected endpoint acquired a descriptor")
			}
			if test.durable {
				if graph.edges.count() != 0 || graph.EdgeCount() != 4 {
					t.Fatal("acknowledged mixed Add left a resident Edge or lost occupancy")
				}
				if _, _, present, _ := graph.vertices.PeekResident(putKey); present {
					t.Fatal("acknowledged permanent Put left a connected descriptor")
				}
			}
			original, found, err := rows.GetVertex(old.Snapshot, old.Generation, putKey)
			if err != nil || !found || original != prior {
				t.Fatalf("old pin Vertex = %+v/%t/%v", original, found, err)
			}
			if _, found, err := rows.GetEdge(old.Snapshot, old.Generation, graphstore.EdgeKey[string](pair)); err != nil || found {
				t.Fatalf("old pin contains mixed Edge: %t/%v", found, err)
			}
			if err := old.Close(); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			db, err = graphstore.Open(ctx, dir, node)
			if err != nil {
				t.Fatal(err)
			}
			graph = restore()
			if value, found, err := graph.ReadVertex(putKey); err != nil || !found || value != "replacement" {
				t.Fatalf("reopened Vertex = %q/%t/%v", value, found, err)
			}
			if weight, found := graph.GetWeight(pair.Tail, pair.Head); !found || weight != 5 || graph.EdgeCount() != 4 {
				t.Fatalf("reopened mixed Edge = %v/%t, count=%d", weight, found, graph.EdgeCount())
			}
			if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
				meta, found, err := rows.GetVertexMetadata(snap, gen, finite)
				if err != nil || !found || !meta.Expiration.Equal(now.Add(time.Hour)) {
					t.Fatalf("untouched finite endpoint TTL = %+v/%t/%v", meta, found, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		t.Run(test.name, func(t *testing.T) {
			// Exercise the scratch and topology bounds without wall-clock
			// scheduling delays consuming the mixed lock budget.
			synctest.Test(t, run)
		})
	}
}
