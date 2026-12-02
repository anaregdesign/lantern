package graphcache

import (
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestStoredSnapshotVertexReplayUsesColdClockAndWarmEffects(t *testing.T) {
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
	old, between, incoming, newer := hlc.Timestamp{WallNs: 10}, hlc.Timestamp{WallNs: 20}, hlc.Timestamp{WallNs: 30}, hlc.Timestamp{WallNs: 40}
	seed := map[string]hlc.Timestamp{
		"newer-put": newer, "newer-d3": newer, "newer-d4": newer,
		"replace": old, "d3": old, "d4": old, "born": old, "zero": {},
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for key, stamp := range seed {
			if err := rows.PutVertex(w, gen, key, graphstore.Vertex[string]{Value: key, HLC: stamp, Expiration: deadline}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	c := NewGraphCacheWithStaging[string, string](0)
	c.applicationClock = func() time.Time { return now }
	base, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(c.RestoreStorage(ctx, rows, base), base.Close()); err != nil {
		t.Fatal(err)
	}
	for key := range seed {
		delete(c.vertexHLC, key)
	}
	replay, err := c.BeginStoredSnapshotVertexReplay(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = replay.Close() }()
	initial := replay.view
	if err := errors.Join(
		replay.ApplyBarrier("newer-d3", incoming), replay.ApplyBarrier("d3", incoming),
		replay.ApplyTombstone("newer-d4", incoming, deadline), replay.ApplyTombstone("d4", incoming, deadline),
		replay.Put("newer-put", "lower", deadline, incoming), replay.Put("d3", "blocked by barrier", deadline, between),
		replay.Put("d4", "blocked by tombstone", deadline, between), replay.Put("replace", "winner", deadline, incoming),
		replay.Put("replace", "blocked by warm", deadline, between), replay.Put("born", "expired at application", now, incoming),
		replay.Put("zero", "clocked", deadline, incoming),
	); err != nil {
		t.Fatal(err)
	}
	if replay.view != initial {
		t.Fatal("replay switched its committed cut between effects")
	}
	if row, found, err := rows.GetVertexMetadata(initial.Snapshot, initial.Generation, "replace"); err != nil || !found || row.HLC != old {
		t.Fatalf("pinned base replace=%+v/%t/%v", row, found, err)
	}
	if err := replay.Close(); err != nil {
		t.Fatal(err)
	}
	if err := replay.ApplyBarrier("replace", newer); !errors.Is(err, graphstore.ErrGenerationChanged) {
		t.Fatalf("effect after Close = %v", err)
	}
	for key, want := range map[string]string{"newer-put": "newer-put", "newer-d3": "newer-d3", "newer-d4": "newer-d4", "replace": "winner", "zero": "clocked"} {
		if got, present, err := c.ReadVertex(key); err != nil || !present || got != want {
			t.Fatalf("applied %q = %q/%t/%v, want %q", key, got, present, err, want)
		}
	}
	for _, key := range []string{"d3", "d4", "born"} {
		if got, present, err := c.ReadVertex(key); err != nil || present {
			t.Fatalf("deleted %q = %q/%t/%v", key, got, present, err)
		}
	}
	if stats := c.CausalMetadataStats(); stats.VertexEntries != len(seed) ||
		c.vertexCausalBarriers["d3"] != incoming || c.vertexCausalBarriers["born"] != incoming ||
		c.vertexTombstones["d4"].ts != incoming || !c.vertexTombstones["d4"].expiration.Equal(deadline) {
		t.Fatalf("applied stats=%+v barriers=%v tombstones=%v", stats, c.vertexCausalBarriers, c.vertexTombstones)
	}
}

func TestStandaloneBoundVertexReplayRejectsOlderColdEffects(t *testing.T) {
	c, cold, _ := newColdSnapshotTestGraph(t)
	old := hlc.Timestamp{WallNs: cold.HLC.WallNs - 1}
	if c.PutVertexWithExpirationHLC(cold.Key, "older", cold.Expiration, old) {
		t.Fatal("an older direct Put replaced the durable cold watermark")
	}
	if c.ApplyVertexCausalBarrierHLC(cold.Key, old) {
		t.Fatal("an older direct D3 replaced the durable cold watermark")
	}
	c.ApplySnapshotVertexTombstoneHLC(cold.Key, old, time.Now().Add(time.Hour))
	if err := c.StorageError(); err != nil {
		t.Fatal(err)
	}
	if got := vertexByKey(c.SnapshotVertices())[cold.Key]; got != cold {
		t.Fatalf("older direct replay changed the cold Vertex: %+v", got)
	}
}
