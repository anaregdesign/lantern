package graphcache

import (
	"encoding/binary"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestVertexGraphSnapshotSeedsColdEdgesThroughDanglingAndExpiry(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	node := hlc.NodeID{1}
	db, err := graphstore.Open(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(100, 0)
	loadedAt := now.Add(-time.Second)
	stamp := func(wall int64) hlc.Timestamp { return hlc.Timestamp{WallNs: wall, NodeID: node} }
	edge := EdgeKey[string]{Tail: "tail", Head: "head"}
	dangling := EdgeKey[string]{Tail: "missing", Head: "head"}
	floor := graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: dangling.Tail, Head: dangling.Head}
	wantFloor := graphstore.Floor{HLC: stamp(4), Expiration: now.Add(time.Hour)}
	header := graphstore.Edge{HLC: stamp(3)}
	reset := graphstore.Source{HLC: header.HLC, Weight: 2}
	sourceID := func(i int) graphstore.SourceID {
		id := graphstore.SourceID{ContribID: ContribID{1}}
		binary.BigEndian.PutUint64(id.ContribID[16:], uint64(i))
		return id
	}
	const sources = 600
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for i := 0; i < sources; i++ {
			source := graphstore.Source{HLC: stamp(10), Weight: 1, Expiration: now.Add(time.Hour)}
			if i == 0 {
				source.Expiration = now
			}
			if err := rows.ReplaceSource(w, gen, edge, sourceID(i), nil, &source); err != nil {
				return err
			}
		}
		return errors.Join(
			putTestResetEdge(rows, w, gen, edge, header, reset),
			rows.PutEdge(w, gen, dangling, graphstore.Edge{}),
			rows.ReplaceSource(w, gen, dangling, sourceID(0), nil, &graphstore.Source{HLC: stamp(6), Weight: 9}),
			rows.PutVertex(w, gen, "head", graphstore.Vertex[string]{Value: "head", HLC: stamp(1)}),
			rows.PutVertex(w, gen, "tail", graphstore.Vertex[string]{Value: "tail", HLC: stamp(1)}),
			rows.PutFloor(w, gen, floor, wantFloor),
			rows.MarkIncomingEdgeIndex(w, gen), rows.MarkSourceOrder(w, gen),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	restore := func(pin *graphstore.ReadView) *GraphCache[string, string] {
		c := NewGraphCacheWithStaging[string, string](0)
		c.RetainDanglingEdgeHistory()
		c.applicationClock = func() time.Time { return loadedAt }
		if err := c.RestoreStorage(ctx, rows, pin); err != nil {
			t.Fatal(err)
		}
		return c
	}
	live, replay := restore(old), restore(old)
	loadedAt = now
	proof, err := live.CertifyColdVertexSnapshotBase(ctx, rows, old)
	if err != nil || proof == nil {
		t.Fatalf("cold Edge seed proof = %v/%v", proof, err)
	}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	stage, eligible, err := BeginVertexGraphSnapshot(ctx, rows, target, now, proof)
	if err != nil || !eligible {
		t.Fatalf("mixed target eligible=%t: %v", eligible, err)
	}
	defer stage.Close()
	if err := stage.Seed(live); err != nil {
		t.Fatal(err)
	}
	if err := stage.VertexCausalBarrier(SnapshotVertexCausalBarrier[string]{Key: "tail", HLC: stamp(20)}); err != nil {
		t.Fatal(err)
	}
	replay.ApplyVertexCausalBarrierHLC("tail", stamp(20))
	deleteDeadline := now.Add(time.Minute)
	if err := stage.VertexTombstone(SnapshotVertexTombstone[string]{Key: "head", HLC: stamp(21), Expiration: deleteDeadline}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := replay.deleteVerticesHLC([]string{"head"}, stamp(21), deleteDeadline, false, true, false, nil); err != nil {
		t.Fatal(err)
	}
	if err := stage.Finish(); err != nil {
		t.Fatal(err)
	}
	expectedDB, err := graphstore.Open(ctx, t.TempDir(), node)
	if err != nil {
		t.Fatal(err)
	}
	defer expectedDB.Close()
	expected, err := expectedDB.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer expected.Abort()
	if err := replay.WriteStorageGeneration(ctx, rows, expected); err != nil {
		t.Fatal(err)
	}
	assertVertexSnapshotRowsMatch(t, target, expected)
	if err := target.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, present, err := rows.GetVertex(old.Snapshot, old.Generation, "tail"); err != nil || !present {
		t.Fatalf("old endpoint = present %t, err %v", present, err)
	}
	if _, present, err := rows.GetSource(old.Snapshot, old.Generation, edge, sourceID(0)); err != nil || !present {
		t.Fatalf("old elapsed Source = present %t, err %v", present, err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := graphstore.Open(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	db = reopened
	if err := db.WithReadView(func(pin *graphstore.ReadView) error {
		c := restore(pin)
		if _, live := c.GetVertex("tail"); live {
			t.Fatal("removed endpoint returned after reopen")
		}
		d4 := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: "head"}
		marker, present, err := rows.Recovery(pin.Rows()).GetFloor(d4)
		if err != nil || !present || marker.HLC != stamp(21) || !marker.Expiration.Equal(deleteDeadline) {
			t.Fatalf("received endpoint D4 after reopen = %+v/%t/%v", marker, present, err)
		}
		for _, key := range []EdgeKey[string]{edge, dangling} {
			if c.edges.bucket(key.Tail, key.Head) == nil {
				t.Fatalf("reopen dropped protected dangling Edge %+v", key)
			}
		}
		if _, present, err := rows.GetSource(pin.Snapshot, pin.Generation, edge, sourceID(0)); err != nil || present {
			t.Fatalf("elapsed Source in reopened cut = %t/%v", present, err)
		}
		if kept, present, err := rows.GetSource(pin.Snapshot, pin.Generation, edge, sourceID(sources-1)); err != nil || !present ||
			kept.HLC != stamp(10) || !kept.Expiration.Equal(now.Add(time.Hour)) {
			t.Fatalf("retained Source in reopened cut = %+v/%t/%v", kept, present, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestVertexGraphSnapshotMatchesCausalReplayOnSeededCut(t *testing.T) {
	ctx := t.Context()
	open := func() *graphstore.DB {
		db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	db := open()
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(100, 0)
	loadedAt := now.Add(-time.Second)
	deadline := now.Add(time.Hour)
	stamp := func(wall int64) hlc.Timestamp { return hlc.Timestamp{WallNs: wall, NodeID: hlc.NodeID{2}} }
	vertex := func(key, value string, wall int64, exp time.Time) SnapshotVertex[string, string] {
		return SnapshotVertex[string, string]{Key: key, Value: value, HLC: stamp(wall), Expiration: exp}
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for _, v := range []SnapshotVertex[string, string]{
			vertex("born-expired", "prior", 10, deadline),
			vertex("decayed", "elapsed", 15, now),
			vertex("equal", "prior", 20, deadline),
			vertex("higher", "retained", 30, deadline),
			vertex("max-floor", "elapsed", 16, now),
			{Key: "no-stamp", Value: "elapsed", Expiration: now},
		} {
			if err := rows.PutVertex(w, gen, v.Key, graphstore.Vertex[string]{Value: v.Value, HLC: v.HLC, Expiration: v.Expiration}); err != nil {
				return err
			}
		}
		for _, key := range []string{"dormant", "max-floor"} {
			if err := rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: key},
				graphstore.Floor{HLC: stamp(17)}); err != nil {
				return err
			}
		}
		for _, entry := range []struct {
			key string
			exp time.Time
		}{{"expired-d4", now}, {"live-d4", deadline}, {"replaced-d4", deadline}, {"shortened-d4", deadline}} {
			if err := rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: entry.key},
				graphstore.Floor{HLC: stamp(40), Expiration: entry.exp}); err != nil {
				return err
			}
		}
		return errors.Join(rows.MarkIncomingEdgeIndex(w, gen), rows.MarkSourceOrder(w, gen))
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	restore := func() *GraphCache[string, string] {
		c := NewGraphCacheWithStaging[string, string](time.Hour)
		c.applicationClock = func() time.Time { return loadedAt }
		if err := c.RestoreStorage(ctx, rows, old); err != nil {
			t.Fatal(err)
		}
		return c
	}
	live, replay := restore(), restore()
	loadedAt = now
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	stage, eligible, err := BeginVertexGraphSnapshot(ctx, rows, target, now, nil)
	if err != nil || !eligible {
		t.Fatalf("seeded target eligible=%t: %v", eligible, err)
	}
	defer stage.Close()
	if err := stage.Seed(live); err != nil {
		t.Fatal(err)
	}
	for _, floor := range []SnapshotVertexCausalBarrier[string]{
		{Key: "barrier-only", HLC: stamp(60)},
		{Key: "decayed", HLC: stamp(16)},
		{Key: "dormant", HLC: stamp(16)},
		{Key: "equal", HLC: stamp(20)},
		{Key: "higher", HLC: stamp(29)},
		{Key: "live-d4", HLC: stamp(39)},
		{Key: "replaced-d4", HLC: stamp(40)},
	} {
		if err := stage.VertexCausalBarrier(floor); err != nil {
			t.Fatal(err)
		}
		replay.ApplyVertexCausalBarrierHLC(floor.Key, floor.HLC)
	}
	for _, marker := range []SnapshotVertexTombstone[string]{
		{Key: "expired-d4", HLC: stamp(35), Expiration: deadline},
		{Key: "higher", HLC: stamp(100), Expiration: now},
		{Key: "replaced-d4", HLC: stamp(40), Expiration: deadline},
		{Key: "shortened-d4", HLC: stamp(40), Expiration: now.Add(time.Minute)},
	} {
		if err := stage.VertexTombstone(marker); err != nil {
			t.Fatal(err)
		}
		if now.Before(marker.Expiration) {
			// Supply the same fixed sample as ApplySnapshotVertexTombstoneHLC.
			if _, _, err := replay.deleteVerticesHLC([]string{marker.Key}, marker.HLC, marker.Expiration, false, true, false, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, v := range []SnapshotVertex[string, string]{
		vertex("born-expired", "expired incoming", 22, now),
		vertex("decayed", "too old", 14, deadline),
		vertex("equal", "incoming", 20, deadline.Add(time.Minute)),
		vertex("expired-d4", "admitted", 20, deadline),
		vertex("higher", "too old", 20, deadline),
		vertex("live-d4", "too old", 20, deadline),
		vertex("replaced-d4", "admitted", 40, deadline),
		{Key: "zero-stamp", Value: "accepted local-history row"},
	} {
		if err := stage.Vertex(v); err != nil {
			t.Fatal(err)
		}
		replay.PutVertexWithExpirationHLC(v.Key, v.Value, v.Expiration, v.HLC)
	}
	if err := stage.Finish(); err != nil {
		t.Fatal(err)
	}
	want, err := open().BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer want.Abort()
	if err := replay.WriteStorageGeneration(ctx, rows, want); err != nil {
		t.Fatal(err)
	}
	assertVertexSnapshotRowsMatch(t, target, want)
	if matches, err := live.MatchesStorageGeneration(ctx, rows, old); !matches || err != nil {
		t.Fatalf("staging changed the serving graph: matches=%t, err=%v", matches, err)
	}
	if err := target.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	v, found, err := rows.GetVertex(old.Snapshot, old.Generation, "decayed")
	if err != nil || !found || v.Value != "elapsed" || v.HLC != stamp(15) {
		t.Fatalf("old pinned Vertex after selection = %+v/%t/%v", v, found, err)
	}
}

func assertVertexSnapshotRowsMatch(t *testing.T, target, want *graphstore.Generation) {
	t.Helper()
	ctx := t.Context()
	records := func(generation *graphstore.Generation) map[string]string {
		out := make(map[string]string)
		if err := generation.Inspect(ctx, func(_, staged graphstore.GenerationRows) error {
			if err := staged.VerifyGraphMetadata(ctx); err != nil {
				return err
			}
			for row, err := range staged.Records(ctx) {
				if err != nil {
					return err
				}
				out[string(row.Key)] = string(row.Value)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if got, expected := records(target), records(want); !reflect.DeepEqual(got, expected) {
		for key, row := range got {
			if expected[key] != row {
				t.Errorf("hidden row %x = %x, want %x", key, row, expected[key])
			}
		}
		for key, row := range expected {
			if _, found := got[key]; !found {
				t.Errorf("missing hidden row %x = %x", key, row)
			}
		}
		t.FailNow()
	}
}
