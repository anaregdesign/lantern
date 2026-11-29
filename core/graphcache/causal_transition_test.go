package graphcache

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestCausalTransition(t *testing.T) {
	now := time.Unix(10, 0).UTC()
	at := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
	active := tombstoneEntry{ts: at(4), expiration: now.Add(time.Second)}
	expired := tombstoneEntry{ts: at(4), expiration: now}
	ops := [...]causalWrite{resetWrite, barrierWrite, addWrite, deleteWrite, contributionDeleteWrite}
	type outcomes = [len(ops)]causalEffect
	open := outcomes{installPayload, installBarrier, appendSource, installDelete, removeSource}
	stale := outcomes{supersededWrite, supersededWrite, supersededWrite, supersededWrite, removeSource}
	equal := outcomes{installPayload, installBarrier, supersededWrite, installDelete, removeSource}
	for _, tc := range []struct {
		name  string
		state causalState
		stamp hlc.Timestamp
		want  outcomes
	}{
		{"absent", causalState{}, at(3), open},
		{"live older", causalState{watermark: at(4)}, at(3), stale},
		{"live equal", causalState{watermark: at(4)}, at(4), equal},
		{"live newer", causalState{watermark: at(4)}, at(5), open},
		{"barrier older", causalState{barrier: at(4)}, at(3), stale},
		{"barrier equal", causalState{barrier: at(4)}, at(4), equal},
		{"barrier newer", causalState{barrier: at(4)}, at(5), open},
		{"deleted older", causalState{tombstone: active}, at(3), stale},
		{"deleted equal", causalState{tombstone: active}, at(4), equal},
		{"deleted newer", causalState{tombstone: active}, at(5), open},
		{"elapsed D4", causalState{tombstone: expired}, at(3), open},
		{"elapsed D4 with barrier", causalState{tombstone: expired, barrier: at(4)}, at(3), stale},
		{"target older", causalState{contribution: active}, at(3), outcomes{installPayload, installBarrier, supersededWrite, installDelete, supersededWrite}},
		{"target equal", causalState{contribution: active}, at(4), equal},
		{"target newer", causalState{contribution: active}, at(5), equal},
		{"target elapsed", causalState{contribution: expired}, at(3), open},
		{"live Add identity", causalState{sourcePresent: true}, at(3), outcomes{installPayload, installBarrier, duplicateSource, installDelete, removeSource}},
		{"unsequenced source", causalState{hasWatermark: true}, hlc.Timestamp{}, open},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for i, op := range ops {
				if got := tc.state.transition(op, tc.stamp, now); got != tc.want[i] {
					t.Errorf("operation %v: effect %v, want %v", op, got, tc.want[i])
				}
			}
		})
	}
}

func TestCausalTransitionPutUsesApplicationTime(t *testing.T) {
	// The planning wall clock has passed D4, while the admitted application
	// clock is still inside it. An earlier peer Put must leave the key absent.
	now := time.Unix(10, 0).UTC()
	c := NewGraphCache[string, string](0)
	c.applicationClock = func() time.Time { return now }
	floor := hlc.Timestamp{WallNs: 4}
	c.DeleteVertexHLC("key", floor, now.Add(time.Second))
	items := []VertexItem[string, string]{{Key: "key", Value: "a"}, {Key: "key", Value: "b", Expiration: now}}
	got := c.PutVerticesWithExpirationHLCOutcomes(items, hlc.Timestamp{WallNs: 3})
	if len(got) != 2 || got[0] != PutOutcomeSuperseded || got[1] != PutOutcomeSuperseded {
		t.Fatalf("retained Delete: %v", got)
	}
	now = now.Add(time.Second)
	got = c.PutVerticesWithExpirationHLCOutcomes(items, hlc.Timestamp{WallNs: 3})
	if len(got) != 2 || got[0] != PutOutcomeAppliedAndLive || got[1] != PutOutcomeExpired {
		t.Fatalf("elapsed Delete: %v", got)
	}
	if _, ok := c.GetVertex("key"); ok {
		t.Fatal("last expired Put left a payload")
	}
}

func TestCausalTransitionMatchesStoredVertexHistory(t *testing.T) {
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
	stamp := hlc.Timestamp{WallNs: 4}
	deadline := time.Now().Add(time.Hour)
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(rows.PutVertex(w, gen, "live", graphstore.Vertex[string]{Value: "old", HLC: stamp}),
			rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: "expired"}, graphstore.Floor{HLC: stamp}),
			rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: "deleted"}, graphstore.Floor{HLC: stamp, Expiration: deadline}))
	}); err != nil {
		t.Fatal(err)
	}
	now := deadline.Add(-time.Minute)
	ram := NewGraphCacheWithStaging[string, string](time.Hour)
	disk := NewGraphCacheWithStaging[string, string](time.Hour)
	ram.applicationClock = func() time.Time { return now }
	disk.applicationClock = ram.applicationClock
	ram.PutVertexWithExpirationHLC("live", "old", time.Time{}, stamp)
	ram.ApplyVertexCausalBarrierHLC("expired", stamp)
	ram.DeleteVertexHLC("deleted", stamp, deadline)
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(disk.RestoreStorage(ctx, rows, view), view.Close()); err != nil {
		t.Fatal(err)
	}
	if err := disk.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	items := []VertexItem[string, string]{{Key: "live", Value: "first"}, {Key: "expired", Value: "next"}, {Key: "deleted", Value: "returned"}, {Key: "live", Expiration: now}}
	check := func(c *GraphCache[string, string], ts hlc.Timestamp, ifAbsent bool) []PutOutcome {
		t.Helper()
		tx, err := c.BeginVertexPutContext(ctx, items, ts, ifAbsent, nil)
		if err != nil {
			t.Fatal(err)
		}
		got := tx.Result()
		tx.Abort()
		return got.Outcomes
	}
	for _, instant := range []time.Time{now, deadline} {
		now = instant
		for _, wall := range []int64{3, 4, 5} {
			for _, ifAbsent := range []bool{false, true} {
				ts := hlc.Timestamp{WallNs: wall}
				got, want := check(disk, ts, ifAbsent), check(ram, ts, ifAbsent)
				if !slices.Equal(got, want) {
					t.Fatalf("now %v, HLC %v, ifAbsent %v: stored %v, RAM %v", now, ts, ifAbsent, got, want)
				}
			}
		}
	}
}
