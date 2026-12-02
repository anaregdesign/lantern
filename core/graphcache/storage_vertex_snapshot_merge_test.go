package graphcache

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestVertexGraphSnapshotMatchesCausalReplayOnSeededCut(t *testing.T) {
	ctx := t.Context()
	open := func() *graphstore.DB {
		db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := db.Close(); err != nil {
				t.Error(err)
			}
		})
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
	defer func() {
		if err := old.Close(); err != nil {
			t.Error(err)
		}
	}()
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
	defer func() {
		if err := stage.Close(); err != nil {
			t.Error(err)
		}
	}()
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

func TestVertexGraphSnapshotNormalizesMixedColdBase(t *testing.T) {
	ctx := t.Context()
	now := time.Unix(100, 0)
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	}()
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
	expiredID := graphstore.SourceID{ContribID: ContribID{1}}
	stamp := hlc.Timestamp{WallNs: 1, NodeID: hlc.NodeID{1}}
	edgeD4 := graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: "deleted", Head: "head"}
	sourceD4 := graphstore.FloorKey[string]{Kind: graphstore.ContributionTombstone, Tail: key.Tail, Head: key.Head, ContribID: ContribID{2}}
	retainedD4 := sourceD4
	retainedD4.ContribID = ContribID{3}
	elapsed := graphstore.Floor{HLC: stamp, Expiration: now}
	retained := graphstore.Floor{HLC: stamp, Expiration: now.Add(time.Minute)}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, key.Tail, graphstore.Vertex[string]{Value: "tail"}),
			rows.PutVertex(w, gen, key.Head, graphstore.Vertex[string]{Value: "head"}),
			putTestResetEdge(rows, w, gen, key, graphstore.Edge{HLC: stamp}, graphstore.Source{Weight: 3, HLC: stamp}),
			rows.ReplaceSource(w, gen, key, expiredID, nil, &graphstore.Source{Weight: 2, Expiration: now, HLC: stamp}),
			rows.PutFloor(w, gen, edgeD4, elapsed),
			rows.PutFloor(w, gen, sourceD4, elapsed),
			rows.PutFloor(w, gen, retainedD4, retained),
			rows.MarkIncomingEdgeIndex(w, gen), rows.MarkSourceOrder(w, gen),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := view.Close(); err != nil {
			t.Error(err)
		}
	}()
	c := NewGraphCacheWithStaging[string, string](0)
	c.applicationClock = func() time.Time { return now.Add(-time.Second) }
	if err := c.RestoreStorage(ctx, rows, view); err != nil {
		t.Fatal(err)
	}
	cold, err := c.CertifyColdVertexSnapshotBase(ctx, rows, view)
	if err != nil || !cold.CanReuseDescriptors(view) {
		t.Fatalf("clean cold proof = %v, %v", cold, err)
	}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if stage, ok, err := BeginVertexGraphSnapshot(ctx, rows, target, now, nil); stage != nil || ok || err != nil {
		t.Fatalf("mixed cut without its proof = %v/%t/%v", stage, ok, err)
	}
	stage, ok, err := BeginVertexGraphSnapshot(ctx, rows, target, now, cold)
	if err != nil || !ok {
		t.Fatalf("mixed cut with proof = %t/%v", ok, err)
	}
	defer func() {
		if err := stage.Close(); err != nil {
			t.Error(err)
		}
	}()
	if err := stage.Seed(c); err != nil {
		t.Fatal(err)
	}
	if err := stage.Finish(); err != nil {
		t.Fatal(err)
	}
	if err := target.Inspect(ctx, func(base, staged graphstore.GenerationRows) error {
		if equal, err := staged.EqualGraph(ctx, base); err != nil {
			return err
		} else if equal {
			t.Fatal("normalization must invalidate exact descriptor reuse")
		}
		recovery := rows.Recovery(staged)
		for _, floor := range []graphstore.FloorKey[string]{edgeD4, sourceD4, retainedD4} {
			got, found, err := recovery.GetFloor(floor)
			if want := floor == retainedD4; err != nil || found != want || (found && (got.HLC != retained.HLC || !got.Expiration.Equal(retained.Expiration))) {
				t.Errorf("staged floor %+v = %+v/%t/%v, want retained=%t", floor, got, found, err, want)
			}
		}
		var count int
		for source, err := range recovery.Sources(ctx, key) {
			if err != nil {
				return err
			}
			count++
			if source.ID == expiredID || source.Source.Weight != 3 || source.Source.HLC != stamp {
				t.Errorf("unexpected retained Source: %+v", source)
			}
		}
		if count != 1 {
			t.Errorf("staged Sources = %d, want one", count)
		}
		return staged.VerifyGraphMetadata(ctx)
	}); err != nil {
		t.Fatal(err)
	}
	if got, found, err := rows.GetSource(view.Snapshot, view.Generation, key, expiredID); err != nil || !found || got.Weight != 2 {
		t.Fatalf("original pinned Source = %+v/%t/%v", got, found, err)
	}
}
