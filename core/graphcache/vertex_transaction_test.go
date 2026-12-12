package graphcache

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestVertexPutTransactionConditionalResultAndCommit(t *testing.T) {
	c := newVertexTransactionTestCache()
	applicationTime := time.Now()
	live := applicationTime.Add(time.Hour)
	expired := applicationTime.Add(-time.Hour)
	applicationCalls := 0
	c.applicationClock = func() time.Time {
		applicationCalls++
		return applicationTime
	}
	if err := c.PutVertexWithExpiration("existing", "original", live); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DeleteVerticesHLCChecked(
		[]string{"superseded"}, hlc.Timestamp{WallNs: 30}, live,
	); err != nil {
		t.Fatal(err)
	}
	applicationCalls = 0

	items := []VertexItem[string, string]{
		{Key: "existing", Value: "condition miss", Expiration: live},
		{Key: "duplicate", Value: "born expired", Expiration: expired},
		{Key: "duplicate", Value: "accepted searchable", Expiration: live},
		{Key: "duplicate", Value: "later duplicate", Expiration: live},
		{Key: "superseded", Value: "causally old", Expiration: live},
		{Key: "expired-only", Value: "delete-like", Expiration: expired},
	}
	tx, err := c.BeginVertexPut(items, hlc.Timestamp{WallNs: 20}, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()
	if applicationCalls != 1 {
		t.Fatalf("application clock sampled %d times, want 1", applicationCalls)
	}

	want := VertexPutStageResult{
		Outcomes: []PutOutcome{
			PutOutcomeConditionNotMet,
			PutOutcomeExpired,
			PutOutcomeAppliedAndLive,
			PutOutcomeConditionNotMet,
			PutOutcomeSuperseded,
			PutOutcomeExpired,
		},
	}
	if got := tx.Result(); !reflect.DeepEqual(got, want) {
		t.Fatalf("staged result = %+v, want %+v", got, want)
	}
	tampered := tx.Result()
	tampered.Outcomes[0] = PutOutcomeExpired

	if got := tx.Result(); !reflect.DeepEqual(got, want) {
		t.Fatalf("result alias changed transaction = %+v, want %+v", got, want)
	}

	tx.Commit()
	tx.Abort()
	if value, ok := c.GetVertex("existing"); !ok || value != "original" {
		t.Fatalf("condition miss changed existing vertex = %q/%v", value, ok)
	}
	if value, ok := c.GetVertex("duplicate"); !ok || value != "accepted searchable" {
		t.Fatalf("committed duplicate vertex = %q/%v", value, ok)
	}
	if _, ok := c.GetVertex("superseded"); ok {
		t.Fatal("causally superseded Put became visible")
	}
	if _, ok := c.GetVertex("expired-only"); ok {
		t.Fatal("born-expired Put became visible")
	}
	c.mu.RLock()
	barrier, hasBarrier := c.vertexCausalBarriers["expired-only"]
	c.mu.RUnlock()
	if !hasBarrier || barrier != (hlc.Timestamp{WallNs: 20}) {
		t.Fatalf("born-expired causal barrier = %v/%v", barrier, hasBarrier)
	}
	if got := c.SearchVertices("searchable", 10, ""); len(got) != 1 || got[0].ID != "duplicate" {
		t.Fatalf("search after commit = %+v, want duplicate", got)
	}
}

func TestVertexPutTransactionLifecycleEvidenceUsesOriginalApplicationCut(t *testing.T) {
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	now := time.Now()
	c.applicationClock = func() time.Time { return now }
	// PutVertex uses the cache's finite default TTL; this case needs permanence.
	if err := c.PutVertexWithExpiration("permanent", "before", time.Time{}); err != nil {
		t.Fatal(err)
	}
	items := []VertexItem[string, string]{
		{Key: "permanent", Value: "finite", Expiration: now.Add(time.Hour)},
		{Key: "permanent", Value: "extended", Expiration: now.Add(2 * time.Hour)},
		{Key: "permanent", Value: "shortened", Expiration: now.Add(time.Minute)},
		{Key: "expired", Expiration: now.Add(-time.Second)},
	}
	tx, err := c.BeginVertexPut(items, hlc.Timestamp{WallNs: now.UnixNano()}, false, &WriteAdmission{CaptureLifecycleReductions: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()
	if got := tx.Result().LifecycleReductions; !slices.Equal(got, []bool{true, false, true, true}) {
		t.Fatal(got)
	}
	copy := tx.Result()
	copy.LifecycleReductions[0] = false
	if !tx.Result().LifecycleReductions[0] {
		t.Fatal("effect result aliased transaction")
	}
	tx.Commit()
	miss, err := c.BeginVertexPut([]VertexItem[string, string]{{Key: "permanent", Expiration: now.Add(-time.Second)}}, hlc.Timestamp{WallNs: now.UnixNano() + 1}, true, &WriteAdmission{CaptureLifecycleReductions: true})
	if err != nil {
		t.Fatal(err)
	}
	defer miss.Abort()
	for _, reduced := range miss.Result().LifecycleReductions {
		if reduced {
			t.Fatal("condition miss invented a reduction")
		}
	}
}

func TestVertexPutTransactionUnconditionalResultAndCommit(t *testing.T) {
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	applicationTime := time.Now()
	live := applicationTime.Add(time.Hour)
	expired := applicationTime.Add(-time.Hour)
	c.applicationClock = func() time.Time { return applicationTime }
	if _, err := c.PutVerticesWithExpirationHLCOutcomesChecked(
		[]VertexItem[string, string]{{Key: "protected", Value: "original", Expiration: live}},
		hlc.Timestamp{WallNs: 30},
		nil,
	); err != nil {
		t.Fatal(err)
	}
	items := []VertexItem[string, string]{
		{Key: "duplicate", Value: "first", Expiration: live},
		{Key: "duplicate", Value: "second", Expiration: live},
		{Key: "expired", Value: "delete-like", Expiration: expired},
		{Key: "protected", Value: "causally old", Expiration: live},
	}
	tx, err := c.BeginVertexPut(items, hlc.Timestamp{WallNs: 20}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()

	want := VertexPutStageResult{
		Outcomes: []PutOutcome{
			PutOutcomeAppliedAndLive,
			PutOutcomeAppliedAndLive,
			PutOutcomeExpired,
			PutOutcomeSuperseded,
		},
	}
	if got := tx.Result(); !reflect.DeepEqual(got, want) {
		t.Fatalf("unconditional staged result = %+v, want %+v", got, want)
	}
	tx.Commit()
	if value, ok := c.GetVertex("duplicate"); !ok || value != "second" {
		t.Fatalf("unconditional duplicate vertex = %q/%v", value, ok)
	}
	if _, ok := c.GetVertex("expired"); ok {
		t.Fatal("unconditional born-expired Put became visible")
	}
	if value, ok := c.GetVertex("protected"); !ok || value != "original" {
		t.Fatalf("unconditional superseded Put changed protected vertex = %q/%v", value, ok)
	}
}

func TestVertexDeleteTransactionResultAndCommit(t *testing.T) {
	c := newVertexTransactionTestCache()
	expiration := time.Now().Add(time.Hour)
	if err := c.PutVertexWithExpiration("present", "remove searchable", expiration); err != nil {
		t.Fatal(err)
	}
	if _, err := c.PutVerticesWithExpirationHLCOutcomesChecked(
		[]VertexItem[string, string]{{Key: "protected", Value: "keep searchable", Expiration: expiration}},
		hlc.Timestamp{WallNs: 30},
		nil,
	); err != nil {
		t.Fatal(err)
	}
	keys := []string{"present", "absent", "present", "protected"}
	tx, err := c.BeginVertexDelete(keys, hlc.Timestamp{WallNs: 20}, expiration)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()

	want := DeleteOutcomes{{Accepted: true, Existed: true}, {Accepted: true}, {Accepted: true}, {}}
	if got := tx.Result(); !reflect.DeepEqual(got, want) {
		t.Fatalf("staged result = %+v, want %+v", got, want)
	}
	tampered := tx.Result()
	tampered[0].Existed = false
	tampered[0].Accepted = false
	if got := tx.Result(); !reflect.DeepEqual(got, want) {
		t.Fatalf("result alias changed transaction = %+v, want %+v", got, want)
	}

	tx.Commit()
	if _, ok := c.GetVertex("present"); ok {
		t.Fatal("committed Delete left present vertex visible")
	}
	if value, ok := c.GetVertex("protected"); !ok || value != "keep searchable" {
		t.Fatalf("superseded Delete changed protected vertex = %q/%v", value, ok)
	}
	c.mu.RLock()
	_, presentTombstone := c.vertexTombstones["present"]
	_, absentTombstone := c.vertexTombstones["absent"]
	c.mu.RUnlock()
	if !presentTombstone || !absentTombstone {
		t.Fatalf("accepted Delete tombstones = present:%v absent:%v", presentTombstone, absentTombstone)
	}
	if got := c.SearchVertices("remove", 10, ""); len(got) != 0 {
		t.Fatalf("deleted vertex remained searchable: %+v", got)
	}
}

func TestVertexDeleteTransactionEqualHLCExpirationMatchesCanonicalCommit(t *testing.T) {
	ts := hlc.Timestamp{WallNs: 20}
	now := time.Now()
	tests := []struct {
		name            string
		initial, replay time.Time
	}{
		{name: "later replay retains earlier deadline", initial: now.Add(time.Hour), replay: now.Add(2 * time.Hour)},
		{name: "zero replay retains no deadline", initial: now.Add(time.Hour), replay: time.Time{}},
		{name: "finite replay replaces zero deadline", initial: time.Time{}, replay: now.Add(time.Hour)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			canonical := NewGraphCache[string, string](time.Hour)
			if _, err := canonical.DeleteVerticesHLCChecked([]string{"key"}, ts, tt.initial); err != nil {
				t.Fatal(err)
			}
			if _, err := canonical.DeleteVerticesHLCChecked([]string{"key"}, ts, tt.replay); err != nil {
				t.Fatal(err)
			}
			want := captureVertexTransactionState(canonical)

			staged := NewGraphCacheWithStaging[string, string](time.Hour)
			if _, err := staged.DeleteVerticesHLCChecked([]string{"key"}, ts, tt.initial); err != nil {
				t.Fatal(err)
			}
			tx, err := staged.BeginVertexDelete([]string{"key"}, ts, tt.replay)
			if err != nil {
				t.Fatal(err)
			}
			tx.Commit()

			if got := captureVertexTransactionState(staged); !reflect.DeepEqual(got, want) {
				t.Fatalf("staged equal-HLC commit differs from canonical setter: got=%+v want=%+v", got, want)
			}
		})
	}
}

func TestReplicatedVertexTransactionsMayExceedLocalCausalLimit(t *testing.T) {
	expiration := time.Now().Add(time.Hour)

	t.Run("Put", func(t *testing.T) {
		c := NewGraphCacheWithStaging[string, string](time.Hour)
		c.SetCausalMetadataLimits(CausalMetadataLimits{MaxVertexEntries: 1})
		if _, err := c.PutVerticesWithExpirationHLCOutcomesChecked(
			[]VertexItem[string, string]{{Key: "first", Value: "first", Expiration: expiration}},
			hlc.Timestamp{WallNs: 10},
			nil,
		); err != nil {
			t.Fatal(err)
		}
		item := []VertexItem[string, string]{{Key: "second", Value: "second", Expiration: expiration}}
		if tx, err := c.BeginVertexPut(item, hlc.Timestamp{WallNs: 20}, false, nil); tx != nil || err == nil {
			if tx != nil {
				tx.Abort()
			}
			t.Fatalf("strict staged Put beyond causal limit = (%v, %v)", tx, err)
		}
		tx, err := c.BeginReplicatedVertexPut(item, hlc.Timestamp{WallNs: 20})
		if err != nil {
			t.Fatal(err)
		}
		if got := tx.Result().Outcomes; !slices.Equal(got, []PutOutcome{PutOutcomeAppliedAndLive}) {
			tx.Abort()
			t.Fatalf("replicated Put accepted set = %+v", got)
		}
		tx.Commit()
		if stats := c.CausalMetadataStats(); stats.VertexEntries != 2 || !stats.VertexOverLimit {
			t.Fatalf("replicated Put did not converge above limit: %+v", stats)
		}
	})

	t.Run("accepted-expired barrier", func(t *testing.T) {
		c := NewGraphCacheWithStaging[string, string](time.Hour)
		if _, err := c.PutVerticesWithExpirationHLCOutcomesChecked(
			[]VertexItem[string, string]{{Key: "key", Value: "live", Expiration: expiration}},
			hlc.Timestamp{WallNs: 10},
			nil,
		); err != nil {
			t.Fatal(err)
		}
		tx, err := c.BeginReplicatedVertexPut(
			[]VertexItem[string, string]{{Key: "key", CausalBarrier: true}},
			hlc.Timestamp{WallNs: 20},
		)
		if err != nil {
			t.Fatal(err)
		}
		if got := tx.Result(); !slices.Equal(got.Outcomes, []PutOutcome{PutOutcomeExpired}) {
			tx.Abort()
			t.Fatalf("replicated barrier result = %+v", got)
		}
		tx.Commit()
		if _, ok := c.GetVertex("key"); ok {
			t.Fatal("replicated barrier left the prior value live")
		}
		if vertices, _ := c.CausalBarrierCounts(); vertices != 1 {
			t.Fatalf("vertex barrier count = %d, want 1", vertices)
		}
	})

	t.Run("origin-accepted Put ignores receiver presence and origin lifecycle policy", func(t *testing.T) {
		c := NewGraphCacheWithStaging[string, string](time.Hour)
		if _, err := c.PutVerticesWithExpirationHLCOutcomesChecked(
			[]VertexItem[string, string]{{Key: "key", Value: "receiver", Expiration: expiration}},
			hlc.Timestamp{WallNs: 10},
			nil,
		); err != nil {
			t.Fatal(err)
		}
		tx, err := c.BeginReplicatedVertexPut(
			[]VertexItem[string, string]{{Key: "key", Value: "origin", Expiration: expiration.Add(-time.Minute)}},
			hlc.Timestamp{WallNs: 20},
		)
		if err != nil {
			t.Fatal(err)
		}
		if got := tx.Result(); !slices.Equal(got.Outcomes, []PutOutcome{PutOutcomeAppliedAndLive}) ||
			len(got.LifecycleReductions) != 0 {
			tx.Abort()
			t.Fatalf("replicated origin projection = %+v", got)
		}
		tx.Commit()
		if value, ok := c.GetVertex("key"); !ok || value != "origin" {
			t.Fatalf("replicated origin value = %q/%v", value, ok)
		}
	})

	t.Run("Delete", func(t *testing.T) {
		c := NewGraphCacheWithStaging[string, string](time.Hour)
		c.SetCausalMetadataLimits(CausalMetadataLimits{MaxVertexEntries: 1})
		if _, err := c.DeleteVerticesHLCChecked(
			[]string{"first"}, hlc.Timestamp{WallNs: 10}, expiration,
		); err != nil {
			t.Fatal(err)
		}
		if tx, err := c.BeginVertexDelete(
			[]string{"second"}, hlc.Timestamp{WallNs: 20}, expiration,
		); tx != nil || err == nil {
			if tx != nil {
				tx.Abort()
			}
			t.Fatalf("strict staged Delete beyond causal limit = (%v, %v)", tx, err)
		}
		tx, err := c.BeginReplicatedVertexDelete(
			[]string{"second"}, hlc.Timestamp{WallNs: 20}, expiration,
		)
		if err != nil {
			t.Fatal(err)
		}
		got := tx.Result()
		if !slices.Equal(got, DeleteOutcomes{{Accepted: true}}) {
			tx.Abort()
			t.Fatalf("replicated Delete result = %+v", got)
		}
		tx.Commit()
		if stats := c.CausalMetadataStats(); stats.VertexEntries != 2 || !stats.VertexOverLimit {
			t.Fatalf("replicated Delete did not converge above limit: %+v", stats)
		}
	})
}

func TestVertexPutTransactionBlocksObservers(t *testing.T) {
	c := newVertexTransactionTestCache()
	expiration := time.Now().Add(time.Hour)
	c.AddEdgeWithExpiration("tail", "head", 1, expiration)
	tx, err := c.BeginVertexPut(
		[]VertexItem[string, string]{{Key: "new", Value: "visible searchable", Expiration: expiration}},
		hlc.Timestamp{WallNs: 20}, false,
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}

	checks := []func(){
		func() { c.GetVertex("new") },
		func() { c.SnapshotReplication() },
		func() { c.SearchVertices("searchable", 1, "") },
		func() {
			c.ScanByPrefix(context.Background(), "", func(_, _, _ string) bool { return true })
		},
		func() { c.AddEdgeWithExpiration("tail", "head", 2, expiration) },
	}
	started := make(chan struct{}, len(checks))
	observed := make(chan struct{}, len(checks))
	var wg sync.WaitGroup
	for _, check := range checks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			started <- struct{}{}
			check()
			observed <- struct{}{}
		}()
	}
	for range checks {
		<-started
	}
	select {
	case <-observed:
		tx.Abort()
		t.Fatal("observer escaped the staged transaction")
	case <-time.After(30 * time.Millisecond):
	}
	tx.Commit()
	wg.Wait()
	if value, ok := c.GetVertex("new"); !ok || value != "visible searchable" {
		t.Fatalf("published vertex = %q/%v", value, ok)
	}
	if weight, ok := c.GetWeight("tail", "head"); !ok || weight != 3 {
		t.Fatalf("published existing-edge Add = %v/%v, want 3/true", weight, ok)
	}
}

func TestVertexDeleteTransactionBlocksObservers(t *testing.T) {
	c := newVertexTransactionTestCache()
	expiration := time.Now().Add(time.Hour)
	if err := c.PutVertexWithExpiration("old", "visible searchable", expiration); err != nil {
		t.Fatal(err)
	}
	tx, err := c.BeginVertexDelete(
		[]string{"old"}, hlc.Timestamp{WallNs: 20}, expiration,
	)
	if err != nil {
		t.Fatal(err)
	}

	checks := []func(){
		func() { c.GetVertex("old") },
		func() { c.SnapshotReplication() },
		func() { c.SearchVertices("searchable", 1, "") },
		func() {
			c.ScanByPrefix(context.Background(), "", func(_, _, _ string) bool { return true })
		},
	}
	started := make(chan struct{}, len(checks))
	observed := make(chan struct{}, len(checks))
	var wg sync.WaitGroup
	for _, check := range checks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			started <- struct{}{}
			check()
			observed <- struct{}{}
		}()
	}
	for range checks {
		<-started
	}
	select {
	case <-observed:
		tx.Abort()
		t.Fatal("observer escaped the staged transaction")
	case <-time.After(30 * time.Millisecond):
	}
	tx.Commit()
	wg.Wait()
	if _, ok := c.GetVertex("old"); ok {
		t.Fatal("published Delete left the vertex visible")
	}
}

func TestVertexTransactionsCloseAndInputContracts(t *testing.T) {
	plain := NewGraphCache[string, string](time.Hour)
	if tx, err := plain.BeginVertexPut(nil, hlc.Timestamp{}, false, nil); tx != nil || err == nil {
		t.Fatalf("ordinary cache BeginVertexPut = (%v, %v), want staging-gate error", tx, err)
	}
	if tx, err := plain.BeginVertexDelete(nil, hlc.Timestamp{}, time.Time{}); tx != nil || err == nil {
		t.Fatalf("ordinary cache BeginVertexDelete = (%v, %v), want staging-gate error", tx, err)
	}

	c := NewGraphCacheWithStaging[string, *int](time.Hour)
	if tx, err := c.BeginVertexPut(
		[]VertexItem[string, *int]{{Key: "barrier", CausalBarrier: true}},
		hlc.Timestamp{WallNs: 10}, false,
		nil,
	); tx != nil || err == nil {
		if tx != nil {
			tx.Abort()
		}
		t.Fatalf("local causal barrier = (%v, %v), want input error", tx, err)
	}
	put, err := c.BeginVertexPut(
		[]VertexItem[string, *int]{{Key: "nil", Value: nil, Expiration: time.Now().Add(time.Hour)}},
		hlc.Timestamp{WallNs: 10}, false,
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	put.Commit()
	if value, ok := c.GetVertex("nil"); !ok || value != nil {
		t.Fatalf("nil value = %v/%v, want nil/true", value, ok)
	}
	defer func() {
		if recovered := recover(); recovered == nil {
			t.Fatal("second Put Commit did not panic")
		}
	}()
	put.Commit()
}

func TestVertexDeleteTransactionCommitAfterAbortPanics(t *testing.T) {
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	tx, err := c.BeginVertexDelete(nil, hlc.Timestamp{}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if got := tx.Result(); got == nil {
		tx.Abort()
		t.Fatalf("empty Delete result = %+v, want detached empty slices", got)
	}
	tx.Abort()
	defer func() {
		if recovered := recover(); recovered == nil {
			t.Fatal("Delete Commit after Abort did not panic")
		}
	}()
	tx.Commit()
}

func TestVertexTransactionsWithoutEffectsCanClose(t *testing.T) {
	for _, mode := range []string{"local", "replicated"} {
		for _, input := range []string{"empty", "superseded", "condition miss"} {
			if mode == "replicated" && input == "condition miss" {
				continue // Replication does not reevaluate the origin's condition.
			}
			for _, closeWith := range []string{"commit", "abort"} {
				t.Run(mode+"/"+input+"/"+closeWith, func(t *testing.T) {
					c := newVertexTransactionTestCache()
					expiration := time.Now().Add(time.Hour)
					if _, err := c.PutVerticesWithExpirationHLCOutcomesChecked(
						[]VertexItem[string, string]{{Key: "key", Value: "original searchable", Expiration: expiration}},
						hlc.Timestamp{WallNs: 30},
						nil,
					); err != nil {
						t.Fatal(err)
					}
					before := captureVertexTransactionState(c)
					var items []VertexItem[string, string]
					var keys []string
					if input != "empty" {
						items = []VertexItem[string, string]{{Key: "key", Value: "replacement", Expiration: expiration}}
						keys = []string{"key"}
					}
					ts := hlc.Timestamp{WallNs: 20}
					if input == "condition miss" {
						ts.WallNs = 40
					}
					var put *VertexPutTransaction[string, string]
					var err error
					if mode == "replicated" {
						put, err = c.BeginReplicatedVertexPut(items, ts)
					} else {
						put, err = c.BeginVertexPut(items, ts, input == "condition miss", nil)
					}
					if err != nil {
						t.Fatal(err)
					}
					defer put.Abort()
					result := put.Result()
					if put.stage.applied || result.Outcomes == nil ||
						len(result.Outcomes) != len(items) {
						t.Fatalf("no-effect Put applied=%v result=%+v", put.stage.applied, result)
					}
					if input != "empty" {
						want := PutOutcomeSuperseded
						if input == "condition miss" {
							want = PutOutcomeConditionNotMet
						}
						if result.Outcomes[0] != want {
							t.Fatalf("no-effect Put outcome=%v, want %v", result.Outcomes[0], want)
						}
					}
					if closeWith == "commit" {
						put.Commit()
					} else {
						put.Abort()
					}
					put.Abort()
					put.Abort()
					assertTransactionPanics(t, put.Commit)
					if after := captureVertexTransactionState(c); !equalVertexTransactionAbortState(after, before) {
						t.Fatal("closing no-effect Put changed graph, search or causal state")
					}
					if input == "condition miss" {
						return
					}
					beginDelete := c.BeginVertexDelete
					if mode == "replicated" {
						beginDelete = c.BeginReplicatedVertexDelete
					}
					del, err := beginDelete(keys, ts, expiration)
					if err != nil {
						t.Fatal(err)
					}
					defer del.Abort()
					deleted := del.Result()
					if del.stage.applied || deleted == nil ||
						len(deleted) != len(keys) || len(deleted.AcceptedIndexes()) != 0 ||
						(len(keys) != 0 && deleted[0].Existed) {
						t.Fatalf("no-effect Delete applied=%v result=%+v", del.stage.applied, deleted)
					}
					if closeWith == "commit" {
						del.Commit()
					} else {
						del.Abort()
					}
					del.Abort()
					del.Abort()
					assertTransactionPanics(t, del.Commit)
					if after := captureVertexTransactionState(c); !equalVertexTransactionAbortState(after, before) {
						t.Fatal("closing no-effect Delete changed graph, search or causal state")
					}
				})
			}
		}
	}
}

func TestVertexTransactionsNilClose(t *testing.T) {
	var put *VertexPutTransaction[string, string]
	put.Abort()
	assertTransactionPanics(t, put.Commit)
	var del *VertexDeleteTransaction[string, string]
	del.Abort()
	assertTransactionPanics(t, del.Commit)
}

func TestStoredVertexPutUsesCertifiedConnectedOmission(t *testing.T) {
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
	now := time.Now()
	before := graphstore.Vertex[string]{
		Value: "original", HLC: hlc.Timestamp{WallNs: 1}, Expiration: now.Add(time.Hour),
	}
	edge := graphstore.EdgeKey[string]{Tail: "connected", Head: "neighbor"}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, edge.Tail, before),
			rows.PutVertex(w, gen, edge.Head, graphstore.Vertex[string]{Value: "neighbor", HLC: before.HLC}),
			putTestResetEdge(rows, w, gen, edge, graphstore.Edge{HLC: before.HLC}, graphstore.Source{Weight: 1, HLC: before.HLC}),
		)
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
		return c.RestoreReceiptStorageForServing(ctx, rows, view)
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	// Only the test detaches this connected slot. The Vertex count, physical
	// rows, and Edge references continue to belong to the serving cut.
	if !c.vertices.Detach(edge.Tail) {
		t.Fatal("fixture had no connected descriptor")
	}
	item := VertexItem[string, string]{Key: edge.Tail, Value: "replacement", Expiration: now.Add(2 * time.Hour)}
	stamp := hlc.Timestamp{WallNs: 2}
	if tx, err := c.BeginStoredVertexPutContext(ctx, []VertexItem[string, string]{item}, stamp, true, nil); tx != nil ||
		!errors.Is(err, ErrStoredVertexPutPreimage) || c.StorageError() != nil {
		tx.Abort()
		t.Fatalf("uncertified omission = %v, %v, fault=%v", tx, err, c.StorageError())
	}
	if err := c.CertifyStorageVertexTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	original, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := original.Close(); err != nil {
			t.Error(err)
		}
	})

	checkVertex := func(value string, resident bool) {
		t.Helper()
		got, found, err := c.ReadVertex(edge.Tail)
		_, _, present, cold := c.vertices.PeekResident(edge.Tail)
		if err != nil || !found || got != value || present != resident || (present && !cold) || c.VertexCount() != 2 {
			t.Fatalf("Vertex = %q/%t/%v, slot=%t/%t, count=%d", got, found, err, present, cold, c.VertexCount())
		}
	}
	skip, err := c.BeginStoredVertexPutContext(ctx, []VertexItem[string, string]{item}, stamp, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	outcomes := skip.Result().Outcomes
	skip.Abort()
	if !slices.Equal(outcomes, []PutOutcome{PutOutcomeConditionNotMet}) {
		t.Fatalf("conditional Put did not see the omitted live row: %v", outcomes)
	}
	checkVertex(before.Value, false)
	beforeCausal := c.CausalMetadataStats()

	begin := func() *VertexPutTransaction[string, string] {
		t.Helper()
		tx, err := c.BeginStoredVertexPutContext(ctx, []VertexItem[string, string]{
			{Key: edge.Tail, Expiration: now.Add(-time.Hour)}, item,
		}, stamp, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tx.Abort)
		if got := tx.Result().Outcomes; !slices.Equal(got, []PutOutcome{PutOutcomeExpired, PutOutcomeAppliedAndLive}) ||
			c.vertexCountLocked() != 2 {
			t.Fatalf("duplicate expiry and replacement = %v, count=%d", got, c.vertexCountLocked())
		}
		return tx
	}
	scope := StorageKeys[string]{Vertices: []string{edge.Tail, edge.Tail}}
	persist := func(tx *VertexPutTransaction[string, string], refusal error) error {
		return db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := tx.StoreRows(ctx, rows, snap, w, gen, scope); err != nil {
				return err
			}
			return refusal
		})
	}
	rejected := errors.New("reject staged Vertex WAL")
	tx := begin()
	if err := persist(tx, &tarp.OpError{Operation: "test Vertex WAL", Outcome: tarp.NotApplied, Err: rejected}); !errors.Is(err, rejected) {
		t.Fatalf("stage refused before the injected definite WAL failure: %v", err)
	}
	tx.Abort()
	checkVertex(before.Value, false)
	if stats := c.CausalMetadataStats(); stats != beforeCausal || c.VertexHLCCount() != 0 {
		t.Fatalf("rollback changed the applied causal census: before=%+v after=%+v resident=%d", beforeCausal, stats, c.VertexHLCCount())
	}

	tx = begin()
	if err := persist(tx, nil); err != nil {
		t.Fatal(err)
	}
	tx.StorageVerticesPublished(scope)
	tx.Commit()
	checkVertex(item.Value, true)
	if stats := c.CausalMetadataStats(); stats.VertexEntries != beforeCausal.VertexEntries || c.VertexHLCCount() != 0 {
		t.Fatalf("replacement changed the applied causal census: before=%+v after=%+v resident=%d", beforeCausal, stats, c.VertexHLCCount())
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		degree, err := rows.GetTopologyDegree(view.Snapshot, view.Generation, edge.Tail)
		if err != nil || degree != (graphstore.TopologyDegree{Out: 1}) {
			t.Fatalf("ordinary Put changed Edge incidence: %+v, %v", degree, err)
		}
		was, found, err := rows.GetVertex(original.Snapshot, original.Generation, edge.Tail)
		if err != nil || !found || was.Value != before.Value || was.HLC != before.HLC {
			t.Fatalf("prior pin = %+v/%t/%v", was, found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// An otherwise identical committed Vertex is insufficient when the
	// stored incidence no longer matches the applied Edge dictionary.
	if !c.vertices.Detach(edge.Tail) {
		t.Fatal("successful publication left no cold descriptor")
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		reverse := graphstore.EdgeKey[string]{Tail: edge.Head, Head: edge.Tail}
		return putTestResetEdge(rows, w, gen, reverse, graphstore.Edge{HLC: before.HLC}, graphstore.Source{Weight: 1, HLC: before.HLC})
	}); err != nil {
		t.Fatal(err)
	}
	tx, err = c.BeginStoredVertexPutContext(ctx, []VertexItem[string, string]{item}, hlc.Timestamp{WallNs: 3}, false, nil)
	if tx != nil || !errors.Is(err, graphstore.ErrInvalidRow) {
		tx.Abort()
		t.Fatalf("staged Put used unproved connected incidence: %v, %v", tx, err)
	}
}

func TestGraphOnlyStagedVertexPutRetainsOriginalConnectedPreimage(t *testing.T) {
	f := newGraphOnlyVertexFixture(t)
	ctx := t.Context()
	stamp := hlc.Timestamp{WallNs: 2}
	item := VertexItem[string, string]{Key: f.key, Value: "replacement"}
	equal := func(a, b string) bool { return a == b }
	if tx, err := f.graph.BeginVertexPutContext(ctx, []VertexItem[string, string]{item}, stamp, false, nil); tx != nil ||
		!errors.Is(err, ErrStoredVertexPutPreimage) || f.graph.StorageError() != nil {
		tx.Abort()
		t.Fatalf("unqualified Put = %v/%v", tx, err)
	}
	skip, err := f.graph.BeginGraphOnlyVertexPut(ctx, []VertexItem[string, string]{item}, stamp, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	skipped := skip.Result().Outcomes
	skip.Abort()
	if !slices.Equal(skipped, []PutOutcome{PutOutcomeConditionNotMet}) {
		t.Fatalf("if absent missed live predecessor: %v", skipped)
	}
	tx, err := f.graph.BeginGraphOnlyVertexPut(ctx, []VertexItem[string, string]{
		{Key: f.key, Expiration: time.Now().Add(-time.Hour)}, item,
	}, stamp, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()
	if got := tx.Result().Outcomes; !slices.Equal(got, []PutOutcome{PutOutcomeExpired, PutOutcomeAppliedAndLive}) ||
		f.graph.vertexCountLocked() != 2 {
		t.Fatalf("repeated Put = %v, count=%d", got, f.graph.vertexCountLocked())
	}
	keys := StorageKeys[string]{Vertices: []string{f.key, f.key}}
	refused := errors.New("definite WAL refusal after row staging")
	if err := f.db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		if err := tx.StoreRows(ctx, f.rows, snap, w, gen, keys); err != nil {
			return err
		}
		return refused
	}); !errors.Is(err, refused) {
		t.Fatalf("initial WAL = %v", err)
	}
	owner, err := tx.OwnRejectedPutEffects(ctx, []VertexItem[string, string]{item}, stamp, equal)
	if err != nil || owner == nil || !owner.HoldsLivePreimage(f.key) {
		t.Fatalf("original Put retry owner = %v/%v", owner, err)
	}
	tx.Commit()
	if err := f.db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return f.graph.storage.withBorrowedRows(snap, gen, func(view *graphstore.ReadView) error {
			handled, err := owner.StoreLiveReplacement(ctx, view, f.rows, w, f.key)
			if !handled {
				t.Fatal("original Put did not own the exact writer row")
			}
			return err
		})
	}); err != nil {
		t.Fatal(err)
	}
	if !owner.StorageLiveReplacementPublished(f.key) {
		t.Fatal("original Put did not acknowledge selection")
	}
	f.checkSelected(t, item.Value, true, graphstore.Floor{})
}

func TestGraphOnlyStagedVertexDeleteOwnsConnectedPreimage(t *testing.T) {
	for _, name := range []string{"floor_free", "causal"} {
		t.Run(name, func(t *testing.T) {
			f := newGraphOnlyVertexFixture(t)
			ctx := t.Context()
			floor := graphstore.Floor{}
			if name == "causal" {
				floor = graphstore.Floor{HLC: hlc.Timestamp{WallNs: 2}, Expiration: time.Now().Add(time.Hour)}
			}
			tx, err := f.graph.BeginGraphOnlyVertexDelete(ctx, []string{f.key, f.key}, floor.HLC, floor.Expiration)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Abort()
			if !slices.Equal(tx.Result().Existed(), []bool{true, false}) || f.graph.vertexCountLocked() != 1 {
				t.Fatalf("repeated Delete = %v, count=%d", tx.Result(), f.graph.vertexCountLocked())
			}
			keys := StorageKeys[string]{Vertices: []string{f.key, f.key}}
			refused := errors.New("definite WAL refusal after row staging")
			if err := f.db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
				if err := tx.StoreRows(ctx, f.rows, snap, w, gen, keys); err != nil {
					return err
				}
				return refused
			}); !errors.Is(err, refused) {
				t.Fatalf("initial WAL = %v", err)
			}
			owner := tx.StoredAbsence()
			if name == "causal" {
				owner, err = tx.OwnRejectedTombstones(ctx, []string{f.key}, floor)
			}
			if err != nil || owner == nil {
				t.Fatalf("original Delete retry owner = %v/%v", owner, err)
			}
			tx.Commit()
			if err := f.writeAbsence(t, owner, floor, nil); err != nil {
				t.Fatal(err)
			}
			owner.StorageVerticesPublished(keys)
			f.checkSelected(t, "", false, floor)
		})
	}
}
