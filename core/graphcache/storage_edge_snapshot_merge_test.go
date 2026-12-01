package graphcache

import (
	"encoding/binary"
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestVertexGraphSnapshotMergesProtectedEdgeAddsAcrossColdAndDanglingState(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	node := hlc.NodeID{1}
	db, err := graphstore.Open(ctx, dir, node)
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
	now := time.Unix(100, 0)
	loadedAt := now.Add(-time.Second)
	stamp := func(wall int64) hlc.Timestamp { return hlc.Timestamp{WallNs: wall, NodeID: node} }
	edge := EdgeKey[string]{Tail: "tail", Head: "head"}
	dangling := EdgeKey[string]{Tail: "missing", Head: "head"}
	blocked := EdgeKey[string]{Tail: "blocked", Head: "head"}
	newEdge := EdgeKey[string]{Tail: "new-tail", Head: "new-head"}
	floor := graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: dangling.Tail, Head: dangling.Head}
	wantFloor := graphstore.Floor{HLC: stamp(4), Expiration: now.Add(time.Hour)}
	header := graphstore.Edge{HLC: stamp(3)}
	reset := graphstore.Source{HLC: header.HLC, Weight: 2}
	sourceID := func(i int) graphstore.SourceID {
		id := graphstore.SourceID{ContribID: ContribID{1}}
		binary.BigEndian.PutUint64(id.ContribID[16:], uint64(i))
		return id
	}
	contributionD4 := graphstore.FloorKey[string]{Kind: graphstore.ContributionTombstone,
		Tail: edge.Tail, Head: edge.Head, ContribID: sourceID(800).ContribID}
	blockingFloor := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: blocked.Tail, Head: blocked.Head}
	const sources = 600
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for i := 0; i < sources; i++ {
			source := graphstore.Source{HLC: stamp(10), Weight: 1, Expiration: now.Add(time.Hour)}
			if i == 0 || i == 2 {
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
			rows.PutFloor(w, gen, contributionD4, graphstore.Floor{HLC: stamp(10), Expiration: now.Add(time.Hour)}),
			rows.PutFloor(w, gen, blockingFloor, graphstore.Floor{HLC: stamp(20)}),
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
	defer func() {
		if err := old.Close(); err != nil {
			t.Error(err)
		}
	}()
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
	defer func() {
		if err := stage.Close(); err != nil {
			t.Error(err)
		}
	}()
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
	add := func(id int, wall int64, weight float32) SnapshotContribution {
		return SnapshotContribution{ContribID: sourceID(id).ContribID, HLC: stamp(wall), Weight: weight, Expiration: now.Add(time.Hour)}
	}
	for _, frame := range []struct {
		key     EdgeKey[string]
		sources []SnapshotContribution
	}{
		{edge, []SnapshotContribution{add(0, 14, 7), add(1, 15, 99), add(700, 3, 12), add(800, 30, 13)}},
		{dangling, []SnapshotContribution{add(2, 4, 17), add(3, 5, 19)}},
		{blocked, []SnapshotContribution{add(4, 20, 23)}},
		{newEdge, []SnapshotContribution{add(5, 25, 29)}},
	} {
		if err := stage.ProtectedEdgeAdds(frame.key, true, func(visit func(SnapshotContribution) error) error {
			for _, src := range frame.sources {
				if err := visit(src); err != nil {
					return err
				}
				replay.AddEdgesWithExpirationContribHLC([]EdgeItem[string]{{
					Tail: frame.key.Tail, Head: frame.key.Head, ContribID: src.ContribID, Weight: src.Weight,
					Expiration: src.Expiration, NoEndpointCreation: true,
				}}, src.HLC)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := stage.Finish(); err != nil {
		t.Fatal(err)
	}
	expectedDB, err := graphstore.Open(ctx, t.TempDir(), node)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := expectedDB.Close(); err != nil {
			t.Error(err)
		}
	}()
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
		for _, key := range []EdgeKey[string]{edge, dangling, newEdge} {
			if c.edges.bucket(key.Tail, key.Head) == nil {
				t.Fatalf("reopen dropped protected dangling Edge %+v", key)
			}
		}
		if _, present, err := rows.GetSource(pin.Snapshot, pin.Generation, edge, sourceID(2)); err != nil || present {
			t.Fatalf("elapsed Source in reopened cut = %t/%v", present, err)
		}
		if row, present, err := rows.GetSource(pin.Snapshot, pin.Generation, edge, sourceID(0)); err != nil || !present ||
			row.HLC != stamp(14) || row.Weight != 7 {
			t.Fatalf("renewed Source in reopened cut = %+v/%t/%v", row, present, err)
		}
		if row, present, err := rows.GetSource(pin.Snapshot, pin.Generation, edge, sourceID(1)); err != nil || !present ||
			row.HLC != stamp(10) || row.Weight != 1 {
			t.Fatalf("duplicate changed retained Source = %+v/%t/%v", row, present, err)
		}
		for _, key := range []string{"missing", newEdge.Tail, newEdge.Head} {
			if _, present, err := rows.GetVertex(pin.Snapshot, pin.Generation, key); err != nil || present {
				t.Fatalf("protected Add created Vertex %q = %t/%v", key, present, err)
			}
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
