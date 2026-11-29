package graphcache

import (
	"reflect"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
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
		c.EnablePrefixIndex(func(key string) string { return key })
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
