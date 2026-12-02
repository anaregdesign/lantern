package graphcache

import (
	"encoding/binary"
	"errors"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestInitialGraphSnapshotMatchesFloorFreeReplay(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	now := time.Unix(100, 0)
	first := now.Add(time.Minute)
	later := now.Add(time.Hour)
	stage, eligible, err := BeginInitialGraphSnapshot(ctx, rows, target, now)
	if !eligible || err != nil {
		t.Fatalf("empty graph eligible=%t: %v", eligible, err)
	}
	oracle := NewGraphCacheWithStaging[string, string](time.Hour)
	oracle.applicationClock = func() time.Time { return now }
	stamp := func(wall int64) hlc.Timestamp { return hlc.Timestamp{WallNs: wall, NodeID: hlc.NodeID{2}} }
	for _, v := range []SnapshotVertex[string, string]{
		{Key: "explicit", Value: "existing", HLC: stamp(1), Expiration: later},
		{Key: "forever", Value: "permanent"},
	} {
		if err := stage.Vertex(v); err != nil {
			t.Fatal(err)
		}
		if !oracle.PutVertexWithExpirationHLC(v.Key, v.Value, v.Expiration, v.HLC) {
			t.Fatalf("oracle rejected initial Vertex %q", v.Key)
		}
	}
	type fixtureEdge struct {
		key      EdgeKey[string]
		edgeOnly bool
		sources  []SnapshotContribution
	}
	implicit := EdgeKey[string]{Tail: "explicit", Head: "implicit"}
	roundTrip := EdgeKey[string]{Tail: "implicit", Head: "other"}
	protected := EdgeKey[string]{Tail: "dangling", Head: "forever"}
	large := []SnapshotContribution{
		// The first wire Source creates the endpoint. The later reset
		// sorts first canonically, but cannot extend that endpoint.
		{ContribID: ContribID{1}, HLC: stamp(4), Weight: 1, Expiration: first},
		{HLC: stamp(3), Weight: 1 << 25, Expiration: later},
	}
	for i := range 600 {
		id := ContribID{2}
		binary.BigEndian.PutUint32(id[20:], uint32(i))
		weight := float32(1)
		if i == 0 {
			weight = -(1 << 25)
		}
		large = append(large, SnapshotContribution{ContribID: id, HLC: stamp(7), Weight: weight, Expiration: later})
	}
	edges := []fixtureEdge{
		{key: implicit, sources: large},
		{key: roundTrip, sources: []SnapshotContribution{{HLC: stamp(5), Weight: 9, Expiration: later}}},
		{key: protected, edgeOnly: true, sources: []SnapshotContribution{
			{DerivedAggregate: true, Weight: float32(math.Inf(1))},
			{ContribID: ContribID{3}, HLC: stamp(5), Weight: 2, Expiration: later},
		}},
	}
	for _, e := range edges {
		if err := stage.Edge(e.key, e.edgeOnly, func(yield func(SnapshotContribution) error) error {
			for _, source := range e.sources {
				if err := yield(source); err != nil {
					return err
				}
				item := EdgeItem[string]{Tail: e.key.Tail, Head: e.key.Head, Weight: source.Weight,
					Expiration: source.Expiration, ContribID: source.ContribID, DerivedAggregate: source.DerivedAggregate, NoEndpointCreation: e.edgeOnly}
				if source.ContribID.IsZero() {
					if oracle.PutEdgesWithExpirationHLCOutcomes([]EdgeItem[string]{item}, source.HLC)[0] != PutOutcomeAppliedAndLive {
						t.Fatal("oracle rejected reset")
					}
				} else if !oracle.AddEdgesWithExpirationContribHLC([]EdgeItem[string]{item}, source.HLC)[0].Accepted {
					t.Fatal("oracle rejected Add")
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := stage.Finish(); err != nil {
		t.Fatal(err)
	}
	if err := target.Inspect(ctx, func(active, staged graphstore.GenerationRows) error {
		empty, err := active.EmptyGraph(ctx)
		if !empty || err != nil {
			t.Fatalf("active graph changed during staging: empty=%t %v", empty, err)
		}
		if err := staged.VerifyGraphMetadata(ctx); err != nil {
			return err
		}
		var vertices int
		for row, err := range rows.Recovery(staged).Vertices(ctx) {
			if err != nil {
				return err
			}
			want, expires, present := oracle.vertices.PeekWithExpiration(row.Key)
			if !present || row.Vertex.Value != want || !row.Vertex.Expiration.Equal(expires) || row.Vertex.HLC != oracle.vertexHLC[row.Key] {
				t.Fatalf("Vertex %q got=%+v want=%q/%v/%t", row.Key, row.Vertex, want, expires, present)
			}
			vertices++
		}
		if vertices != oracle.vertices.Count() {
			t.Fatalf("staged Vertices = %d, want %d", vertices, oracle.vertices.Count())
		}
		for _, e := range edges {
			bucket := oracle.edges.bucket(e.key.Tail, e.key.Head)
			wantHeader, want := storageEdge(bucket)
			h := graphstore.EdgeEntry[string]{Key: graphstore.EdgeKey[string](e.key), Edge: wantHeader}
			summary, err := rows.LiveSourceSummary(ctx, staged, h, now, true)
			if err != nil || math.Float32bits(summary.Weight) != math.Float32bits(bucket.fold.Weight) || summary.Count != len(want) {
				t.Fatalf("Edge %v summary=%+v/%v want=%g/%d", e.key, summary, err, bucket.fold.Weight, len(want))
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := target.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if empty, err := old.Rows().EmptyGraph(ctx); err != nil || !empty {
		t.Fatalf("old pinned graph changed: empty=%t/%v", empty, err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		v, found, err := rows.GetVertex(view.Snapshot, view.Generation, "implicit")
		if err != nil || !found || !v.Expiration.Equal(first) {
			t.Fatalf("published first-Source endpoint TTL = %+v/%t/%v", v, found, err)
		}
		for _, e := range edges {
			wantHeader, want := storageEdge(oracle.edges.bucket(e.key.Tail, e.key.Head))
			header, found, err := rows.GetEdge(view.Snapshot, view.Generation, e.key)
			if err != nil || !found || header != wantHeader {
				t.Fatalf("Edge %v header=%+v/%t/%v want=%+v", e.key, header, found, err, wantHeader)
			}
			for id, source := range want {
				got, found, err := rows.GetSource(view.Snapshot, view.Generation, e.key, id)
				if err != nil || !found || !got.Equal(source) {
					t.Fatalf("Edge %v Source got=%+v/%t/%v want=%+v", e.key, got, found, err, source)
				}
			}
		}
		summary, present, err := rows.GetTopologyStats(view.Snapshot, view.Generation)
		if err != nil || !present || summary.Edges != 3 {
			t.Fatalf("published topology = %+v/%t/%v", summary, present, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestInitialGraphSnapshotNonemptyAndNoncanonicalCuts(t *testing.T) {
	ctx := t.Context()
	now := time.Unix(100, 0)
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	stage, eligible, err := BeginInitialGraphSnapshot(ctx, rows, target, now)
	if err != nil || !eligible {
		t.Fatalf("empty graph declined: %t/%v", eligible, err)
	}
	item := SnapshotVertex[string, string]{Key: "a"}
	if err := stage.Vertex(item); err != nil {
		t.Fatal(err)
	}
	if err := stage.Vertex(item); !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("duplicate Vertex: %v", err)
	}
	if err := stage.Finish(); !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("invalid stage finished: %v", err)
	}
	target.Abort()
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, b graphstore.Writer) error {
		return rows.PutFloor(b, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: "deleted"},
			graphstore.Floor{HLC: hlc.Timestamp{WallNs: 1, NodeID: hlc.NodeID{4}}})
	}); err != nil {
		t.Fatal(err)
	}
	target, err = db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if stage, eligible, err := BeginInitialGraphSnapshot(ctx, rows, target, now); stage != nil || eligible || err != nil {
		t.Fatalf("retained causal floor overwritten: eligible=%t stage=%v err=%v", eligible, stage, err)
	}
}

func TestInitialGraphSnapshotMatchesCausalBarrierReplay(t *testing.T) {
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
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	now := time.Unix(100, 0)
	first, later := now.Add(time.Minute), now.Add(time.Hour)
	stage, eligible, err := BeginInitialGraphSnapshot(ctx, rows, target, now)
	if !eligible || err != nil {
		t.Fatalf("empty graph eligible=%t: %v", eligible, err)
	}
	oracle := NewGraphCacheWithStaging[string, string](time.Hour)
	oracle.applicationClock = func() time.Time { return now }
	stamp := func(wall int64) hlc.Timestamp { return hlc.Timestamp{WallNs: wall, NodeID: hlc.NodeID{2}} }
	for _, key := range []string{"dormant-vertex", "equal-vertex", "newer-vertex", "old-vertex", "protected-vertex"} {
		floor := SnapshotVertexCausalBarrier[string]{Key: key, HLC: stamp(100)}
		if err := stage.VertexCausalBarrier(floor); err != nil {
			t.Fatal(err)
		}
		if !oracle.ApplyVertexCausalBarrierHLC(floor.Key, floor.HLC) {
			t.Fatalf("oracle rejected Vertex barrier %+v", floor)
		}
	}
	barrier := func(tail, head string, wall int64) SnapshotEdgeCausalBarrier[string] {
		return SnapshotEdgeCausalBarrier[string]{Tail: tail, Head: head, HLC: stamp(wall)}
	}
	for _, floor := range []SnapshotEdgeCausalBarrier[string]{
		barrier("add-only", "head", 20),
		barrier("dormant", "head", 30),
		barrier("equal-reset", "head", 10),
		barrier("newer-reset", "head", 50),
		barrier("old-reset", "head", 40),
		barrier("protected", "missing", 60),
		barrier("rejected", "missing", 70),
	} {
		if err := stage.EdgeCausalBarrier(floor); err != nil {
			t.Fatal(err)
		}
		if !oracle.ApplyEdgeCausalBarrierHLC(floor.Tail, floor.Head, floor.HLC) {
			t.Fatalf("oracle rejected Edge barrier %+v", floor)
		}
	}
	for _, vertex := range []SnapshotVertex[string, string]{
		{Key: "equal-vertex", Value: "equal payload", HLC: stamp(100), Expiration: later},
		{Key: "newer-vertex", Value: "newer payload", HLC: stamp(101), Expiration: later},
		{Key: "old-vertex", Value: "superseded payload", HLC: stamp(99), Expiration: later},
		{Key: "protected-vertex", Value: "superseded payload", HLC: stamp(99), Expiration: later},
	} {
		if err := stage.Vertex(vertex); err != nil {
			t.Fatal(err)
		}
		oracle.PutVertexWithExpirationHLC(vertex.Key, vertex.Value, vertex.Expiration, vertex.HLC)
	}
	add := func(id byte, wall int64, expiration time.Time) SnapshotContribution {
		return SnapshotContribution{ContribID: ContribID{id}, HLC: stamp(wall), Weight: float32(id), Expiration: expiration}
	}
	reset := func(wall int64) SnapshotContribution {
		return SnapshotContribution{HLC: stamp(wall), Weight: 3, Expiration: later}
	}
	for _, e := range []struct {
		tail, head string
		protected  bool
		sources    []SnapshotContribution
	}{
		{"add-only", "head", false, []SnapshotContribution{add(1, 19, later), add(2, 20, later), add(3, 21, first), add(4, 22, later)}},
		{"equal-reset", "head", false, []SnapshotContribution{add(5, 11, first), reset(10), add(6, 12, later)}},
		{"newer-reset", "head", false, []SnapshotContribution{reset(55), add(7, 60, later)}},
		{"old-reset", "head", false, []SnapshotContribution{reset(39), add(8, 42, later)}},
		{"protected", "missing", true, []SnapshotContribution{add(9, 61, later)}},
		{"rejected", "missing", false, []SnapshotContribution{add(10, 69, first), add(11, 70, later)}},
		{"old-vertex", "implicit-neighbor", false, []SnapshotContribution{add(12, 110, first), add(13, 111, later)}},
		{"protected-vertex", "no-endpoint", true, []SnapshotContribution{add(14, 110, first)}},
	} {
		key := EdgeKey[string]{Tail: e.tail, Head: e.head}
		if err := stage.Edge(key, e.protected, func(yield func(SnapshotContribution) error) error {
			for _, source := range e.sources {
				if err := yield(source); err != nil {
					return err
				}
				item := EdgeItem[string]{Tail: key.Tail, Head: key.Head, Weight: source.Weight,
					Expiration: source.Expiration, ContribID: source.ContribID, NoEndpointCreation: e.protected}
				if source.ContribID.IsZero() {
					oracle.PutEdgesWithExpirationHLCOutcomes([]EdgeItem[string]{item}, source.HLC)
				} else {
					oracle.AddEdgesWithExpirationContribHLC([]EdgeItem[string]{item}, source.HLC)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := stage.Finish(); err != nil {
		t.Fatal(err)
	}
	want, err := open().BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer want.Abort()
	if err := oracle.WriteStorageGeneration(ctx, rows, want); err != nil {
		t.Fatal(err)
	}
	records := func(generation *graphstore.Generation) map[string]string {
		t.Helper()
		physical := make(map[string]string)
		if err := generation.Inspect(ctx, func(active, staged graphstore.GenerationRows) error {
			empty, err := active.EmptyGraph(ctx)
			if !empty || err != nil {
				t.Fatalf("active graph changed during staging: empty=%t/%v", empty, err)
			}
			if err := staged.VerifyGraphMetadata(ctx); err != nil {
				return err
			}
			for row, err := range staged.Records(ctx) {
				if err != nil {
					return err
				}
				physical[string(row.Key)] = string(row.Value)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return physical
	}
	if got, expected := records(target), records(want); !reflect.DeepEqual(got, expected) {
		for key, value := range got {
			if expected[key] != value {
				t.Errorf("unexpected hidden row %x = %x, want %x", key, value, expected[key])
			}
		}
		for key, value := range expected {
			if _, exists := got[key]; !exists {
				t.Errorf("missing hidden row %x = %x", key, value)
			}
		}
		t.FailNow()
	}
	if err := target.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if empty, err := old.Rows().EmptyGraph(ctx); err != nil || !empty {
		t.Fatalf("published causal barriers changed the old pinned cut: empty=%t/%v", empty, err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		value, found, err := rows.GetVertex(view.Snapshot, view.Generation, "old-vertex")
		if err != nil || !found || value.Value != "" || !value.Expiration.Equal(first) || value.HLC != (hlc.Timestamp{}) {
			t.Fatalf("Vertex recreated by first accepted Edge Source = %+v/%t/%v", value, found, err)
		}
		for _, key := range []string{"old-vertex", "dormant-vertex", "protected-vertex"} {
			floor, present, err := rows.Recovery(view.Rows()).GetFloor(graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: key})
			if err != nil || !present || floor.HLC != stamp(100) {
				t.Fatalf("retained Vertex barrier %q = %+v/%t/%v", key, floor, present, err)
			}
		}
		for _, key := range []string{"protected-vertex", "no-endpoint", "dormant-vertex"} {
			if value, present, err := rows.GetVertex(view.Snapshot, view.Generation, key); err != nil || present {
				t.Fatalf("unexpected Vertex %q = %+v/%t/%v", key, value, present, err)
			}
		}
		for _, key := range []string{"equal-vertex", "newer-vertex"} {
			floor, present, err := rows.Recovery(view.Rows()).GetFloor(graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: key})
			if err != nil || present {
				t.Fatalf("consumed Vertex barrier %q = %+v/%t/%v", key, floor, present, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
