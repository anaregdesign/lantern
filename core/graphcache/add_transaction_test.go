package graphcache

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestEdgeAddTransaction(t *testing.T) {
	expiration := time.Now().Add(time.Hour)
	ts := hlc.Timestamp{WallNs: time.Now().UnixNano(), Logical: 1, NodeID: hlc.NodeID{1}}
	contrib := ContribID{1}

	t.Run("commit publishes aligned results", func(t *testing.T) {
		c := NewGraphCacheWithStaging[string, string](time.Hour)
		tx, err := c.BeginEdgeAdd([]EdgeItem[string]{
			{Tail: "a", Head: "b", Weight: 2, Expiration: expiration, ContribID: contrib},
			{Tail: "a", Head: "b", Weight: 3, Expiration: expiration, ContribID: ContribID{2}},
		}, ts, nil)
		if err != nil {
			t.Fatal(err)
		}
		result := tx.Result()
		want := []EdgeAddOutcome{{Effective: 2, Accepted: true}, {Effective: 5, Accepted: true}}
		if !reflect.DeepEqual(result, want) {
			t.Fatalf("Result = %+v, want %+v", result, want)
		}
		result[0] = EdgeAddOutcome{}
		if got := tx.Result(); !reflect.DeepEqual(got, want) {
			t.Fatalf("result aliases authoritative state: %+v", got)
		}
		tx.Commit()
		tx.Abort()
		assertTransactionPanics(t, tx.Commit)
		if got, ok := c.GetWeight("a", "b"); !ok || got != 5 {
			t.Fatalf("GetWeight = %v, %v, want 5, true", got, ok)
		}
	})

	t.Run("abort restores edge and endpoint state", func(t *testing.T) {
		c := NewGraphCacheWithStaging[string, string](time.Hour)
		EnablePrefixIndex(c)
		c.PutVertexWithExpiration("keep", "value", expiration)
		c.AddEdgeWithExpirationContrib("keep", "head", 7, expiration, ContribID{9})
		before := captureStagedDeleteState(c)
		tx, err := c.BeginEdgeAdd([]EdgeItem[string]{
			{Tail: "keep", Head: "head", Weight: 2, Expiration: expiration, ContribID: contrib},
			{Tail: "new-tail", Head: "new-head", Weight: 3, Expiration: expiration, ContribID: ContribID{2}},
			{Tail: "new-tail", Head: "new-head", Weight: 4, Expiration: expiration, ContribID: ContribID{3}},
		}, ts, nil)
		if err != nil {
			t.Fatal(err)
		}
		tx.Abort()
		tx.Abort()
		assertTransactionPanics(t, tx.Commit)
		if after := captureStagedDeleteState(c); !reflect.DeepEqual(after, before) {
			t.Fatalf("transaction Abort drift: before=%+v after=%+v", before, after)
		}
	})

	t.Run("duplicate contribution is not accepted", func(t *testing.T) {
		c := NewGraphCacheWithStaging[string, string](time.Hour)
		c.AddEdgeWithExpirationContribHLC("a", "b", 4, expiration, contrib, ts)
		tx, err := c.BeginEdgeAdd([]EdgeItem[string]{
			{Tail: "a", Head: "b", Weight: 4, Expiration: expiration, ContribID: contrib},
		}, ts, nil)
		if err != nil {
			t.Fatal(err)
		}
		result := tx.Result()
		if len(result) != 1 || result[0] != (EdgeAddOutcome{Effective: 4}) {
			t.Fatalf("Result = %+v, want duplicate effective weight 4", result)
		}
		tx.Commit()
		if got, _ := c.GetWeight("a", "b"); got != 4 {
			t.Fatalf("GetWeight = %v, want 4", got)
		}
	})

	t.Run("tombstoned contribution reports the preceding accepted Add", func(t *testing.T) {
		c := NewGraphCacheWithStaging[string, string](time.Hour)
		blocked := EdgeContributionKey[string]{Tail: "a", Head: "b", ContribID: ContribID{2}}
		if _, err := c.DeleteEdgeContributionsHLCDecisionsChecked([]EdgeContributionKey[string]{blocked}, ts, expiration); err != nil {
			t.Fatal(err)
		}
		rejected := EdgeItem[string]{Tail: "a", Head: "b", Weight: 9, ContribID: blocked.ContribID}
		tx, err := c.BeginEdgeAdd([]EdgeItem[string]{
			rejected, {Tail: "a", Head: "b", Weight: 4, ContribID: contrib}, rejected,
		}, ts, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Abort()
		want := []EdgeAddOutcome{{}, {Effective: 4, Accepted: true}, {Effective: 4}}
		if got := tx.Result(); !reflect.DeepEqual(got, want) {
			t.Fatalf("Result = %+v, want %+v", got, want)
		}
	})

	t.Run("replicated Add obeys a newer Delete floor", func(t *testing.T) {
		c := NewGraphCacheWithStaging[string, string](time.Hour)
		if _, err := c.DeleteEdgesHLCChecked(
			[]EdgeKey[string]{{Tail: "a", Head: "b"}},
			hlc.Timestamp{WallNs: ts.WallNs + 1, NodeID: ts.NodeID},
			expiration,
		); err != nil {
			t.Fatal(err)
		}
		tx, err := c.BeginReplicatedEdgeAdd([]EdgeItem[string]{
			{Tail: "a", Head: "b", Weight: 4, Expiration: expiration, ContribID: contrib},
		}, ts)
		if err != nil {
			t.Fatal(err)
		}
		result := tx.Result()
		if len(result) != 1 || result[0] != (EdgeAddOutcome{}) {
			t.Fatalf("Result = %+v, want rejected effective weight 0", result)
		}
		tx.Commit()
		if _, ok := c.GetWeight("a", "b"); ok {
			t.Fatal("causally rejected Add became visible")
		}
	})

	t.Run("born-expired result is the unchanged live sum", func(t *testing.T) {
		c := NewGraphCacheWithStaging[string, string](time.Hour)
		tx, err := c.BeginEdgeAdd([]EdgeItem[string]{
			{
				Tail: "a", Head: "b", Weight: 4,
				Expiration: time.Now().Add(-time.Hour), ContribID: contrib,
			},
		}, ts, nil)
		if err != nil {
			t.Fatal(err)
		}
		result := tx.Result()
		if len(result) != 1 || result[0] != (EdgeAddOutcome{Accepted: true}) {
			t.Fatalf("Result = %+v, want accepted live effective weight 0", result)
		}
		tx.Commit()
		if _, ok := c.GetWeight("a", "b"); ok {
			t.Fatal("born-expired Add remained live")
		}
	})
}

func TestEdgeAddTransactionNilClose(t *testing.T) {
	var tx *EdgeAddTransaction[string, string]
	tx.Abort()
	assertTransactionPanics(t, tx.Commit)
}

func TestStoredEdgeAppendOnNewBucketsQualifiesTheWholeSelectedCut(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	deadline := now.Add(time.Hour)
	graph, db, rows := newStoredEdgeReadTestGraph(t, deadline, nil)
	graph.applicationClock = func() time.Time { return now }
	if err := errors.Join(graph.CertifyStorageVertexTombstones(ctx), graph.CertifyStorageEdgeTombstones(ctx)); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		prepareTestUnprojectedEdges(t, graph, view, EdgeKey[string]{Tail: "a", Head: "b"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	stamp := hlc.Timestamp{WallNs: 2}
	newBucket := EdgeItem[string]{Tail: "a", Head: "new", ContribID: ContribID{1}, Weight: 3}
	existing := EdgeItem[string]{Tail: "a", Head: "b", ContribID: ContribID{1}, Weight: 5}
	protected := EdgeItem[string]{Tail: "a", Head: "other", ContribID: ContribID{1}, Weight: 7, NoEndpointCreation: true}
	ctxCancelled, cancel := context.WithCancel(ctx)
	cancel()
	for _, trial := range []struct {
		name  string
		at    time.Time
		ctx   context.Context
		items []EdgeItem[string]
		want  error
	}{
		{name: "empty", at: now, ctx: ctx},
		{name: "includes an existing header", at: now, ctx: ctx, items: []EdgeItem[string]{newBucket, existing}},
		{name: "includes a protected effect", at: now, ctx: ctx, items: []EdgeItem[string]{newBucket, protected}},
		{name: "retained endpoint expired on the same cut", at: deadline, ctx: ctx, items: []EdgeItem[string]{newBucket}},
		{name: "cancelled", at: now, ctx: ctxCancelled, items: []EdgeItem[string]{newBucket}, want: context.Canceled},
	} {
		t.Run(trial.name, func(t *testing.T) {
			previous := now
			now = trial.at
			defer func() { now = previous }()
			tx, err := graph.TryStoredEdgeAppendOnNewBuckets(trial.ctx, trial.items, stamp)
			if tx != nil {
				tx.Abort()
			}
			if tx != nil || !errors.Is(err, trial.want) || graph.EdgeCount() != 1 || graph.edges.count() != 0 || graph.StorageError() != nil {
				t.Fatalf("declined new-bucket stage = %v/%v, want %v; storage=%v", tx, err, trial.want, graph.StorageError())
			}
		})
	}
	duplicate := newBucket
	duplicate.Weight = 88
	tx, err := graph.TryStoredEdgeAppendOnNewBuckets(ctx, []EdgeItem[string]{newBucket, duplicate}, stamp)
	if tx == nil || err != nil {
		t.Fatalf("stage on one live and one absent endpoint = %v/%v", tx, err)
	}
	defer tx.Abort()
	if got := tx.Result(); !slices.Equal(got, EdgeAddOutcomes{{Accepted: true, Effective: 3}, {Effective: 3}}) {
		t.Fatalf("new bucket result = %v", got)
	}
	refusal := errors.New("definite WAL refusal")
	scope := StorageKeys[string]{Edges: []EdgeKey[string]{{Tail: "a", Head: "new"}}}
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		if err := tx.StoreRows(ctx, rows, snap, w, gen, scope); err != nil {
			return err
		}
		return refusal
	}); !errors.Is(err, refusal) {
		t.Fatalf("new bucket WAL staging = %v", err)
	}
	tx.Abort()
	if graph.edges.count() != 0 || graph.EdgeCount() != 1 || graph.appliedVertexSlotLocked("new").kind != appliedVertexMissing {
		t.Fatal("aborting the refused stage left unacknowledged graph effects")
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, graphstore.EdgeKey[string](scope.Edges[0]))
	}); err != nil {
		t.Fatal(err)
	}
}

func TestStoredReceiptAppendWhileResetDetachedBoundsSourceProbe(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	key := graphstore.EdgeKey[string]{Tail: "a", Head: "b"}
	sourceID := func(index int) graphstore.SourceID {
		return graphstore.SourceID{ContribID: ContribID{byte(index), byte(index >> 8)}}
	}
	_, db, rows := newStoredEdgeReadTestGraph(t, now.Add(time.Hour), func(rows *graphstore.Rows[string, string], gen uint64, w graphstore.Writer, key graphstore.EdgeKey[string]) error {
		for index := 1; index <= detachedResetAddSourceProbeLimit; index++ {
			source := graphstore.Source{HLC: hlc.Timestamp{WallNs: int64(index + 1)}, Weight: 1}
			if err := rows.ReplaceSource(w, gen, key, sourceID(index), nil, &source); err != nil {
				return err
			}
		}
		return nil
	})
	graph := recoverTestReceiptTopology(t, db, rows, func() time.Time { return now })
	resetKey := graphstore.EdgeKey[string]{Tail: "reset-tail", Head: "reset-head"}
	owner := newWeight()
	graph.storage.retainDetachedReset(resetKey, owner)
	t.Cleanup(func() { graph.storage.releaseDetachedReset(resetKey, owner) })
	check := func(want error) {
		t.Helper()
		revision := db.CommittedRevision()
		tx, err := graph.TryStoredEdgeAppendOnNewBuckets(ctx,
			[]EdgeItem[string]{{Tail: key.Tail, Head: key.Head, ContribID: ContribID{0xee, 0xee}, Weight: 7}},
			hlc.Timestamp{WallNs: detachedResetAddSourceProbeLimit + 2})
		if tx != nil {
			tx.Abort()
		}
		if tx != nil || !errors.Is(err, want) || db.CommittedRevision() != revision || graph.EdgeCount() != 1 ||
			graph.edges.count() != 0 || graph.storage.detachedReset(resetKey) != owner {
			t.Fatalf("append probe changed its cut or returned the wrong refusal: %v/%v, want %v", tx, err, want)
		}
	}
	corruptPrimary := func(index int) {
		t.Helper()
		if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
			return rows.DeleteSource(w, gen, key, sourceID(index))
		}); err != nil {
			t.Fatal(err)
		}
	}
	check(ErrStoredEdgeAddAwaitingReset)
	// The reset Source at the head also occupies one slot in the probe.
	corruptPrimary(detachedResetAddSourceProbeLimit)
	check(ErrStoredEdgeAddAwaitingReset)
	if err := graph.StorageError(); err != nil {
		t.Fatal(err)
	}
	corruptPrimary(1)
	check(graphstore.ErrInvalidRow)
	if err := graph.StorageError(); !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("checked Source mismatch did not fence Graph storage: %v", err)
	}
}

func TestStagedEdgeAddRejectedHistoryAllocationIsPerEdge(t *testing.T) {
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	expiration := time.Now().Add(time.Hour)
	putFloor := hlc.Timestamp{WallNs: 100, NodeID: hlc.NodeID{1}}
	if !c.PutEdgeWithExpirationHLC("hot", "edge", 1, expiration, putFloor) {
		t.Fatal("failed to install Put floor")
	}
	for i := 0; i < 128; i++ {
		contribID := ContribID{byte(i + 1), byte(i >> 8)}
		if !c.AddEdgeWithExpirationContribHLC(
			"hot",
			"edge",
			1,
			expiration,
			contribID,
			hlc.Timestamp{WallNs: int64(101 + i), NodeID: hlc.NodeID{1}},
		) {
			t.Fatalf("history Add %d was rejected", i)
		}
	}
	measure := func(count int) float64 {
		items := make([]EdgeItem[string], count)
		for i := range items {
			items[i] = EdgeItem[string]{
				Tail: "hot", Head: "edge", Weight: 1,
				Expiration: expiration, ContribID: ContribID{0xff, byte(i)},
			}
		}
		return testing.AllocsPerRun(10, func() {
			c.mu.Lock()
			plans, results, err := c.planStagedEdgeAddLocked(
				items,
				putFloor,
				expiration.Add(-time.Minute),
				nil,
			)
			c.mu.Unlock()
			if err != nil {
				panic(err)
			}
			if len(plans) != 0 || len(results) != count {
				panic("rejected Add planning result drift")
			}
		})
	}
	single := measure(1)
	repeated := measure(256)
	if repeated > single+32 {
		t.Fatalf(
			"repeated rejected edge allocations = %.0f, single = %.0f; history was cloned per request item",
			repeated,
			single,
		)
	}
}

func TestEdgeAddTransactionEndpointConstraints(t *testing.T) {
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	expiration := time.Now().Add(time.Hour)
	item := EdgeItem[string]{Tail: "tail", Head: "head", Weight: 2, Expiration: expiration, ContribID: ContribID{1}, NoEndpointCreation: true}
	if tx, err := c.BeginEdgeAdd([]EdgeItem[string]{item}, hlc.Timestamp{}, &WriteAdmission{RequireLiveEndpoints: true}); err != ErrEdgeEndpointNotLive || tx != nil {
		t.Fatalf("missing endpoint: %v/%v", tx, err)
	}
	for _, key := range []string{"tail", "head"} {
		if err := c.PutVertexWithExpiration(key, key, expiration); err != nil {
			t.Fatal(err)
		}
	}
	before := captureStagedDeleteState(c)
	tx, err := c.BeginEdgeAdd([]EdgeItem[string]{item}, hlc.Timestamp{}, &WriteAdmission{RequireLiveEndpoints: true})
	if err != nil {
		t.Fatal(err)
	}
	tx.Abort()
	if after := captureStagedDeleteState(c); !reflect.DeepEqual(before, after) {
		t.Fatal("abort changed retained endpoint/Edge state")
	}
	// Receiver admission retains the original effect even if the input still
	// carries its originating endpoint constraint.
	c.DeleteVertices([]string{"tail", "head"})
	tx, err = c.BeginReplicatedEdgeAdd([]EdgeItem[string]{item}, hlc.Timestamp{})
	if err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	if len(c.SnapshotVertices()) != 0 || len(c.SnapshotEdges()) != 0 {
		t.Fatal("accepted replay fabricated or exposed endpoints")
	}
}
