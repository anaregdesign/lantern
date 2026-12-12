package graphcache

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestVertexGraphSnapshotMergesElapsedEdgeSources(t *testing.T) {
	ctx := t.Context()
	open := func() *graphstore.DB {
		t.Helper()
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
	deadline := now.Add(time.Hour)
	stamp := func(wall int64) hlc.Timestamp { return hlc.Timestamp{WallNs: wall, NodeID: hlc.NodeID{2}} }
	key := func(tail string) EdgeKey[string] { return EdgeKey[string]{Tail: tail, Head: tail + "-head"} }
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for _, tail := range []string{"remove", "add-after", "existing-suffix", "newer-local", "elapsed-duplicate", "elapsed-reused"} {
			clock := stamp(5)
			if tail == "newer-local" {
				clock = stamp(40)
			}
			header := graphstore.Edge{HLC: clock, LastOrdinal: 9}
			if err := putTestResetEdge(rows, w, gen, key(tail), header,
				graphstore.Source{Weight: 9, HLC: clock, Expiration: deadline}); err != nil {
				return err
			}
		}
		return errors.Join(
			rows.ReplaceSource(w, gen, key("existing-suffix"), graphstore.SourceID{ContribID: ContribID{1}}, nil,
				&graphstore.Source{Weight: 3, HLC: stamp(20), Expiration: deadline}),
			rows.ReplaceSource(w, gen, key("elapsed-duplicate"), graphstore.SourceID{ContribID: ContribID{3}}, nil,
				&graphstore.Source{Weight: 4, HLC: stamp(20), Expiration: deadline}),
			rows.ReplaceSource(w, gen, key("elapsed-reused"), graphstore.SourceID{ContribID: ContribID{3}}, nil,
				&graphstore.Source{Weight: 6, HLC: stamp(7), Expiration: deadline}),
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
	restore := func() *GraphCache[string, string] {
		t.Helper()
		c := NewGraphCacheWithStaging[string, string](0)
		c.RetainDanglingEdgeHistory()
		c.applicationClock = func() time.Time { return now }
		if err := c.RestoreStorage(ctx, rows, old); err != nil {
			t.Fatal(err)
		}
		return c
	}
	live, replay := restore(), restore()
	proof, err := live.CertifyColdVertexSnapshotBase(ctx, rows, old)
	if err != nil || proof == nil {
		t.Fatalf("cold elapsed Source proof = %v/%v", proof, err)
	}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	stage, eligible, err := BeginVertexGraphSnapshot(ctx, rows, target, now, proof)
	if err != nil || !eligible {
		t.Fatalf("elapsed Source base eligible=%t: %v", eligible, err)
	}
	defer func() {
		if err := stage.Close(); err != nil {
			t.Error(err)
		}
	}()
	if err := stage.Seed(live); err != nil {
		t.Fatal(err)
	}
	reset := SnapshotContribution{Weight: 5, HLC: stamp(10), Expiration: now}
	add := SnapshotContribution{Weight: 7, HLC: stamp(50), Expiration: deadline, ContribID: ContribID{2}}
	elapsed := SnapshotContribution{Weight: 11, HLC: stamp(55), Expiration: now, ContribID: ContribID{3}}
	replayRow := func(k EdgeKey[string], protected bool, row SnapshotContribution) {
		item := EdgeItem[string]{Tail: k.Tail, Head: k.Head, Weight: row.Weight,
			Expiration: row.Expiration, ContribID: row.ContribID, NoEndpointCreation: protected}
		if row.ContribID.IsZero() {
			replay.PutEdgesWithExpirationHLCOutcomes([]EdgeItem[string]{item}, row.HLC)
		} else {
			replay.AddEdgesWithExpirationContribHLC([]EdgeItem[string]{item}, row.HLC)
		}
	}
	for _, frame := range []struct {
		tail      string
		protected bool
		sources   []SnapshotContribution
	}{
		{"remove", false, []SnapshotContribution{reset}},
		{"add-after", false, []SnapshotContribution{reset, add}},
		{"add-before", false, []SnapshotContribution{add, reset}},
		{"existing-suffix", true, []SnapshotContribution{reset, add}},
		{"newer-local", true, []SnapshotContribution{reset, add}},
		{"elapsed-empty", false, []SnapshotContribution{elapsed}},
		{"elapsed-before-live", false, []SnapshotContribution{elapsed, add}},
		{"elapsed-before-reset", false, []SnapshotContribution{elapsed, reset}},
		{"elapsed-after-reset", false, []SnapshotContribution{reset, elapsed}},
		{"elapsed-duplicate", false, []SnapshotContribution{elapsed}},
		{"elapsed-reused", false, []SnapshotContribution{reset, elapsed}},
	} {
		k := key(frame.tail)
		if err := stage.Edge(k, frame.protected, func(visit func(SnapshotContribution) error) error {
			for _, row := range frame.sources {
				if err := visit(row); err != nil {
					return err
				}
				replayRow(k, frame.protected, row)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	large := key("large-elapsed-frame")
	if err := stage.Edge(large, false, func(visit func(SnapshotContribution) error) error {
		for i := range 8192 {
			row := elapsed
			binary.BigEndian.PutUint64(row.ContribID[16:], uint64(i))
			if err := visit(row); err != nil {
				return err
			}
			replayRow(large, false, row)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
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
}

func TestVertexGraphSnapshotMidFrameResetPreservesWireCausality(t *testing.T) {
	ctx := t.Context()
	open := func() *graphstore.DB {
		t.Helper()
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
	firstTTL, resetTTL, laterTTL := now.Add(time.Minute), now.Add(time.Hour), now.Add(2*time.Hour)
	stamp := func(wall int64) hlc.Timestamp { return hlc.Timestamp{WallNs: wall, NodeID: hlc.NodeID{2}} }
	key := func(tail string) EdgeKey[string] { return EdgeKey[string]{Tail: tail, Head: tail + "-head"} }
	reused := graphstore.SourceID{ContribID: ContribID{1}}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for _, edge := range []EdgeKey[string]{key("before"), key("after")} {
			if err := rows.PutEdge(w, gen, edge, graphstore.Edge{}); err != nil {
				return err
			}
			if err := rows.ReplaceSource(w, gen, edge, reused, nil, &graphstore.Source{Weight: 1, HLC: stamp(5), Expiration: laterTTL}); err != nil {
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
		t.Helper()
		c := NewGraphCacheWithStaging[string, string](0)
		c.RetainDanglingEdgeHistory()
		c.applicationClock = func() time.Time { return now }
		if err := c.RestoreStorage(ctx, rows, old); err != nil {
			t.Fatal(err)
		}
		return c
	}
	live, replay := restore(), restore()
	proof, err := live.CertifyColdVertexSnapshotBase(ctx, rows, old)
	if err != nil || proof == nil {
		t.Fatalf("cold mid-frame reset proof = %v/%v", proof, err)
	}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	stage, eligible, err := BeginVertexGraphSnapshot(ctx, rows, target, now, proof)
	if err != nil || !eligible {
		t.Fatalf("mid-frame reset base eligible=%t: %v", eligible, err)
	}
	defer func() {
		if err := stage.Close(); err != nil {
			t.Error(err)
		}
	}()
	if err := stage.Seed(live); err != nil {
		t.Fatal(err)
	}
	reset := SnapshotContribution{Weight: 5, HLC: stamp(10), Expiration: resetTTL}
	duplicate := SnapshotContribution{Weight: 11, HLC: stamp(20), Expiration: now.Add(time.Second), ContribID: reused.ContribID}
	first := SnapshotContribution{Weight: 7, HLC: stamp(21), Expiration: firstTTL, ContribID: ContribID{2}}
	last := SnapshotContribution{Weight: 13, HLC: stamp(22), Expiration: laterTTL, ContribID: ContribID{3}}
	for _, frame := range []struct {
		key     EdgeKey[string]
		sources []SnapshotContribution
	}{
		{key("before"), []SnapshotContribution{duplicate, first, reset, last}},
		{key("after"), []SnapshotContribution{first, reset, duplicate, last}},
	} {
		if err := stage.Edge(frame.key, false, func(visit func(SnapshotContribution) error) error {
			for _, row := range frame.sources {
				if err := visit(row); err != nil {
					return err
				}
				if row.ContribID.IsZero() {
					replay.PutEdgeWithExpirationHLC(frame.key.Tail, frame.key.Head, row.Weight, row.Expiration, row.HLC)
				} else {
					replay.AddEdgesWithExpirationContribHLC([]EdgeItem[string]{{Tail: frame.key.Tail, Head: frame.key.Head,
						Weight: row.Weight, Expiration: row.Expiration, ContribID: row.ContribID}}, row.HLC)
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
	if err := replay.WriteStorageGeneration(ctx, rows, want); err != nil {
		t.Fatal(err)
	}
	assertVertexSnapshotRowsMatch(t, target, want)
	if err := target.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		for _, test := range []struct {
			tail  string
			found bool
		}{{"before", false}, {"after", true}} {
			vertex, found, err := rows.GetVertex(snap, gen, test.tail)
			if err != nil || !found || !vertex.Expiration.Equal(firstTTL) {
				t.Fatalf("endpoint %q changed first accepted TTL: %+v/%t/%v", test.tail, vertex, found, err)
			}
			row, found, err := rows.GetSource(snap, gen, key(test.tail), reused)
			if err != nil || found != test.found || found && (row.HLC != duplicate.HLC || row.Weight != duplicate.Weight) {
				t.Fatalf("source reuse on %q: %+v/%t/%v", test.tail, row, found, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestVertexGraphSnapshotMergesDerivedAggregateBits(t *testing.T) {
	ctx := t.Context()
	open := func() *graphstore.DB {
		t.Helper()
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
	stamp := func(wall int64) hlc.Timestamp { return hlc.Timestamp{WallNs: wall, NodeID: hlc.NodeID{2}} }
	key := func(tail string) EdgeKey[string] { return EdgeKey[string]{Tail: tail, Head: "head"} }
	local := ContribID{1}
	remote := ContribID{2}
	expiration := now.Add(time.Hour)
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		row := &graphstore.Source{Weight: 1, HLC: stamp(20), Expiration: expiration}
		return errors.Join(
			putTestResetEdge(rows, w, gen, key("plus"), graphstore.Edge{}, graphstore.Source{Weight: 2, Expiration: expiration}),
			rows.ReplaceSource(w, gen, key("plus"), graphstore.SourceID{ContribID: local}, nil, row),
			rows.PutEdge(w, gen, key("nan"), graphstore.Edge{}),
			rows.ReplaceSource(w, gen, key("nan"), graphstore.SourceID{ContribID: local}, nil, row),
			putTestResetEdge(rows, w, gen, key("fenced"), graphstore.Edge{HLC: stamp(30)},
				graphstore.Source{Weight: 9, HLC: stamp(30), Expiration: expiration}),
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
	restore := func() *GraphCache[string, string] {
		t.Helper()
		c := NewGraphCacheWithStaging[string, string](0)
		c.RetainDanglingEdgeHistory()
		c.applicationClock = func() time.Time { return now }
		if err := c.RestoreStorage(ctx, rows, old); err != nil {
			t.Fatal(err)
		}
		return c
	}
	live, replay := restore(), restore()
	proof, err := live.CertifyColdVertexSnapshotBase(ctx, rows, old)
	if err != nil || proof == nil {
		t.Fatalf("cold aggregate proof = %v/%v", proof, err)
	}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	stage, eligible, err := BeginVertexGraphSnapshot(ctx, rows, target, now, proof)
	if err != nil || !eligible {
		t.Fatalf("derived aggregate base eligible=%t: %v", eligible, err)
	}
	defer func() {
		if err := stage.Close(); err != nil {
			t.Error(err)
		}
	}()
	if err := stage.Seed(live); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		tail      string
		bits      uint32
		protected bool
	}{
		{"plus", 0x7f800000, false},
		{"minus", 0xff800000, true},
		{"nan", 0x7fc12345, false},
		{"fenced", 0xffc54321, true},
	} {
		weight := math.Float32frombits(test.bits)
		deadline := now.Add(time.Minute)
		if err := stage.Edge(key(test.tail), test.protected, func(visit func(SnapshotContribution) error) error {
			if err := visit(SnapshotContribution{Weight: weight, Expiration: deadline, DerivedAggregate: true}); err != nil {
				return err
			}
			if test.protected {
				replay.PutEdgesWithExpirationHLCOutcomes([]EdgeItem[string]{{Tail: test.tail, Head: "head", Weight: weight,
					Expiration: deadline, DerivedAggregate: true, NoEndpointCreation: true}}, hlc.Timestamp{})
			} else {
				replay.PutEdgeDerivedAggregateWithExpirationHLC(test.tail, "head", weight, deadline, hlc.Timestamp{})
			}
			add := SnapshotContribution{Weight: 3, HLC: stamp(40), ContribID: remote, Expiration: expiration}
			if err := visit(add); err != nil {
				return err
			}
			replay.AddEdgesWithExpirationContribHLC([]EdgeItem[string]{{Tail: test.tail, Head: "head", Weight: add.Weight,
				Expiration: add.Expiration, ContribID: add.ContribID, NoEndpointCreation: test.protected}}, add.HLC)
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
	if err := replay.WriteStorageGeneration(ctx, rows, want); err != nil {
		t.Fatal(err)
	}
	assertVertexSnapshotRowsMatch(t, target, want)
}

func TestVertexGraphSnapshotMergesOrdinaryEdgeEndpoints(t *testing.T) {
	ctx := t.Context()
	open := func() *graphstore.DB {
		t.Helper()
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
	short, long := now.Add(time.Minute), now.Add(time.Hour)
	stamp := func(wall int64) hlc.Timestamp { return hlc.Timestamp{WallNs: wall, NodeID: hlc.NodeID{2}} }
	key := func(tail, head string) EdgeKey[string] { return EdgeKey[string]{Tail: tail, Head: head} }
	blocked := key("suppressed", "never-created")
	skipFirst := key("skip-first", "first-accepted")
	sourceID := ContribID{1}
	vkey := func(kind graphstore.FloorKind, name string) graphstore.FloorKey[string] {
		return graphstore.FloorKey[string]{Kind: kind, Key: name}
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for _, vertex := range []struct {
			name string
			wall int64
			exp  time.Time
		}{
			{"explicit", 10, long}, {"revived", 40, now},
			{"suppressed", 80, now}, {"swept-high", 60, now}, {"swept-low", 70, now},
		} {
			if err := rows.PutVertex(w, gen, vertex.name, graphstore.Vertex[string]{
				Value: "explicit:" + vertex.name, HLC: stamp(vertex.wall), Expiration: vertex.exp,
			}); err != nil {
				return err
			}
		}
		return errors.Join(
			rows.PutEdge(w, gen, blocked, graphstore.Edge{}),
			rows.ReplaceSource(w, gen, blocked, graphstore.SourceID{ContribID: sourceID}, nil,
				&graphstore.Source{Weight: 3, HLC: stamp(100), Expiration: long}),
			rows.PutEdge(w, gen, skipFirst, graphstore.Edge{}),
			rows.ReplaceSource(w, gen, skipFirst, graphstore.SourceID{ContribID: sourceID}, nil,
				&graphstore.Source{Weight: 3, HLC: stamp(100), Expiration: long}),
			rows.PutFloor(w, gen, vkey(graphstore.VertexBarrier, "revived"), graphstore.Floor{HLC: stamp(30)}),
			rows.PutFloor(w, gen, vkey(graphstore.VertexBarrier, "swept-high"), graphstore.Floor{HLC: stamp(90)}),
			rows.PutFloor(w, gen, vkey(graphstore.VertexBarrier, "swept-low"), graphstore.Floor{HLC: stamp(10)}),
			rows.PutFloor(w, gen, vkey(graphstore.VertexTombstone, "revived"), graphstore.Floor{HLC: stamp(20), Expiration: long}),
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
	restore := func() *GraphCache[string, string] {
		t.Helper()
		c := NewGraphCacheWithStaging[string, string](0)
		c.RetainDanglingEdgeHistory()
		c.applicationClock = func() time.Time { return now.Add(-time.Second) }
		if err := c.RestoreStorage(ctx, rows, old); err != nil {
			t.Fatal(err)
		}
		c.applicationClock = func() time.Time { return now }
		return c
	}
	live, replay := restore(), restore()
	proof, err := live.CertifyColdVertexSnapshotBase(ctx, rows, old)
	if err != nil || proof == nil {
		t.Fatalf("cold ordinary Edge proof = %v/%v", proof, err)
	}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	stage, eligible, err := BeginVertexGraphSnapshot(ctx, rows, target, now, proof)
	if err != nil || !eligible {
		t.Fatalf("ordinary Edge base eligible=%t: %v", eligible, err)
	}
	defer func() {
		if err := stage.Close(); err != nil {
			t.Error(err)
		}
	}()
	if err := stage.Seed(live); err != nil {
		t.Fatal(err)
	}
	barrier := SnapshotVertexCausalBarrier[string]{Key: "barred-endpoint", HLC: stamp(95)}
	if err := stage.VertexCausalBarrier(barrier); err != nil {
		t.Fatal(err)
	}
	replay.ApplyVertexCausalBarrierHLC(barrier.Key, barrier.HLC)
	add := func(edge EdgeKey[string], expirations ...time.Time) {
		t.Helper()
		if err := stage.Edge(edge, false, func(visit func(SnapshotContribution) error) error {
			for i, expiration := range expirations {
				row := SnapshotContribution{Weight: 5, HLC: stamp(int64(101 + i)), Expiration: expiration, ContribID: ContribID{byte(i + 1)}}
				if err := visit(row); err != nil {
					return err
				}
				replay.AddEdgesWithExpirationContribHLC([]EdgeItem[string]{{Tail: edge.Tail, Head: edge.Head,
					Weight: row.Weight, Expiration: row.Expiration, ContribID: row.ContribID}}, row.HLC)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	add(blocked, long)
	add(skipFirst, short, long)
	add(key("revived", "explicit"), short, long)
	add(key("competing", "revived"), long)
	add(key("self", "self"), short)
	add(key("barred-endpoint", "explicit"), short)
	for i := range snapshotEndpointKeys {
		add(key(fmt.Sprint("tail-", i), fmt.Sprint("head-", i)), long)
	}
	add(key("revived", "later"), time.Time{})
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
	stageExpectedSnapshotExpiryWatermark(t, want, now)
	assertVertexSnapshotRowsMatch(t, target, want)
	if err := target.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if vertex, found, err := rows.GetVertex(old.Snapshot, old.Generation, "revived"); err != nil || !found ||
		vertex.Value != "explicit:revived" || !vertex.Expiration.Equal(now) || vertex.HLC != stamp(40) {
		t.Fatalf("old cut changed elapsed Vertex = %+v/%t/%v", vertex, found, err)
	}
	if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		for _, test := range []struct {
			name  string
			value string
			h     hlc.Timestamp
			dead  time.Time
		}{{"revived", "", stamp(40), short}, {"self", "", hlc.Timestamp{}, short}, {"first-accepted", "", hlc.Timestamp{}, long},
			{"barred-endpoint", "", hlc.Timestamp{}, short}, {"explicit", "explicit:explicit", stamp(10), long}} {
			vertex, found, err := rows.GetVertex(snap, gen, test.name)
			if err != nil || !found || vertex.Value != test.value || vertex.HLC != test.h || !vertex.Expiration.Equal(test.dead) {
				t.Fatalf("endpoint %q = %+v/%t/%v", test.name, vertex, found, err)
			}
		}
		for _, name := range []string{"suppressed", "never-created", "swept-high", "swept-low"} {
			if _, found, err := rows.GetVertex(snap, gen, name); err != nil || found {
				t.Fatalf("hidden endpoint %q became live: %t/%v", name, found, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestVertexGraphSnapshotMergesContributionTombstoneGroups(t *testing.T) {
	ctx := t.Context()
	open := func() *graphstore.DB {
		t.Helper()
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
	now := time.Now().Add(-time.Minute)
	expires := now.Add(time.Hour)
	stamp := func(wall int64) hlc.Timestamp { return hlc.Timestamp{WallNs: wall, NodeID: hlc.NodeID{2}} }
	id := func(n int) ContribID {
		out := ContribID{1}
		binary.BigEndian.PutUint64(out[16:], uint64(n))
		return out
	}
	edge := func(tail string) EdgeKey[string] { return EdgeKey[string]{Tail: tail, Head: "head"} }
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for _, init := range []struct {
			tail  string
			count int
		}{{"edge-deleted", 1}, {"elapsed-incoming", 1}, {"group", 260}, {"keep-one", 2}} {
			if err := rows.PutEdge(w, gen, edge(init.tail), graphstore.Edge{HLC: stamp(7)}); err != nil {
				return err
			}
			for i := range init.count {
				if err := rows.ReplaceSource(w, gen, edge(init.tail), graphstore.SourceID{ContribID: id(i)}, nil,
					&graphstore.Source{Weight: float32(i + 1), HLC: stamp(30), Expiration: expires}); err != nil {
					return err
				}
			}
		}
		for _, tail := range []string{"elapsed-prior", "equal-retains", "equal-shortens", "stronger"} {
			deadline := expires
			if tail == "elapsed-prior" {
				deadline = now
			}
			key := graphstore.FloorKey[string]{Kind: graphstore.ContributionTombstone, Tail: tail, Head: "head", ContribID: id(0)}
			if err := rows.PutFloor(w, gen, key, graphstore.Floor{HLC: stamp(55), Expiration: deadline}); err != nil {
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
		t.Helper()
		c := NewGraphCacheWithStaging[string, string](0)
		c.RetainDanglingEdgeHistory()
		c.applicationClock = func() time.Time { return now.Add(-time.Second) }
		if err := c.RestoreStorage(ctx, rows, old); err != nil {
			t.Fatal(err)
		}
		c.applicationClock = func() time.Time { return now }
		return c
	}
	live, replay := restore(), restore()
	proof, err := live.CertifyColdVertexSnapshotBase(ctx, rows, old)
	if err != nil || proof == nil {
		t.Fatalf("cold Contribution D4 proof = %v/%v", proof, err)
	}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	stage, eligible, err := BeginVertexGraphSnapshot(ctx, rows, target, now, proof)
	if err != nil || !eligible {
		t.Fatalf("Contribution D4 base eligible=%t: %v", eligible, err)
	}
	defer func() {
		if err := stage.Close(); err != nil {
			t.Error(err)
		}
	}()
	if err := stage.Seed(live); err != nil {
		t.Fatal(err)
	}
	edgeDelete := SnapshotEdgeTombstone[string]{Tail: "edge-deleted", Head: "head", HLC: stamp(15), Expiration: expires}
	if err := stage.EdgeTombstone(edgeDelete); err != nil {
		t.Fatal(err)
	}
	replay.ApplySnapshotEdgeTombstoneHLC(edgeDelete.Tail, edgeDelete.Head, edgeDelete.HLC, edgeDelete.Expiration)
	for _, test := range []struct {
		tail  string
		count int
		wall  int64
		exp   time.Time
	}{
		{"edge-deleted", 1, 1, expires},
		{"elapsed-incoming", 1, 80, now},
		{"elapsed-prior", 1, 10, expires},
		{"equal-retains", 1, 55, expires.Add(time.Hour)},
		{"equal-shortens", 1, 55, expires.Add(-time.Minute)},
		{"group", 260, 1, expires},
		{"keep-one", 1, 1, expires},
		{"stronger", 1, 10, expires.Add(time.Hour)},
	} {
		for i := range test.count {
			key := EdgeContributionKey[string]{Tail: test.tail, Head: "head", ContribID: id(i)}
			marker := SnapshotEdgeContributionTombstone[string]{EdgeContributionKey: key, HLC: stamp(test.wall), Expiration: test.exp}
			if err := stage.EdgeContributionTombstone(marker); err != nil {
				t.Fatal(err)
			}
			if err := replay.ApplySnapshotEdgeContributionTombstoneHLC(key, marker.HLC, marker.Expiration); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := stage.Edge(edge("group"), true, func(visit func(SnapshotContribution) error) error {
		for i, wall := range []int64{7, 8} {
			row := SnapshotContribution{Weight: 3, HLC: stamp(wall), Expiration: expires, ContribID: ContribID{3, byte(i)}}
			if err := visit(row); err != nil {
				return err
			}
			replay.AddEdgesWithExpirationContribHLC([]EdgeItem[string]{{Tail: "group", Head: "head",
				Weight: row.Weight, Expiration: row.Expiration, ContribID: row.ContribID, NoEndpointCreation: true}}, row.HLC)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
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
	stageExpectedSnapshotRetirements(t, rows, want,
		snapshotRetirement{key: graphstore.FloorKey[string]{Kind: graphstore.ContributionTombstone, Tail: "elapsed-prior", Head: "head", ContribID: id(0)}, stamp: stamp(55)},
		snapshotRetirement{key: graphstore.FloorKey[string]{Kind: graphstore.ContributionTombstone, Tail: "elapsed-incoming", Head: "head", ContribID: id(0)}, stamp: stamp(80)},
	)
	assertVertexSnapshotRowsMatch(t, target, want)
}

func TestVertexGraphSnapshotMergesEdgeTombstoneWitnesses(t *testing.T) {
	ctx := t.Context()
	open := func() *graphstore.DB {
		t.Helper()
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
	now := time.Now().Add(-time.Minute)
	expires := now.Add(time.Hour)
	stamp := func(wall int64) hlc.Timestamp { return hlc.Timestamp{WallNs: wall, NodeID: hlc.NodeID{2}} }
	edge := func(tail string) EdgeKey[string] { return EdgeKey[string]{Tail: tail, Head: "head"} }
	floor := func(kind graphstore.FloorKind, tail string) graphstore.FloorKey[string] {
		return graphstore.FloorKey[string]{Kind: kind, Tail: tail, Head: "head"}
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for _, init := range []struct {
			tail string
			wall int64
		}{{"elapsed-incoming", 3}, {"elapsed-prior", 4}, {"keep-suffix", 7}, {"newer-reset", 15}} {
			row := graphstore.Source{Weight: 1, HLC: stamp(init.wall), Expiration: expires}
			if err := putTestResetEdge(rows, w, gen, edge(init.tail), graphstore.Edge{HLC: row.HLC}, row); err != nil {
				return err
			}
		}
		for i := range 600 {
			id := graphstore.SourceID{ContribID: ContribID{1}}
			binary.BigEndian.PutUint64(id.ContribID[16:], uint64(i))
			if err := rows.ReplaceSource(w, gen, edge("keep-suffix"), id, nil,
				&graphstore.Source{Weight: 2, HLC: stamp(9), Expiration: expires}); err != nil {
				return err
			}
		}
		return errors.Join(
			rows.ReplaceSource(w, gen, edge("keep-suffix"), graphstore.SourceID{ContribID: ContribID{2}}, nil,
				&graphstore.Source{Weight: 3, HLC: stamp(30), Expiration: expires}),
			rows.PutFloor(w, gen, floor(graphstore.EdgeTombstone, "elapsed-prior"), graphstore.Floor{HLC: stamp(99), Expiration: now}),
			rows.PutFloor(w, gen, floor(graphstore.EdgeTombstone, "equal-shortens"), graphstore.Floor{HLC: stamp(20), Expiration: expires}),
			rows.PutFloor(w, gen, floor(graphstore.EdgeTombstone, "equal-retains"), graphstore.Floor{HLC: stamp(20), Expiration: expires}),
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
	restore := func() *GraphCache[string, string] {
		t.Helper()
		c := NewGraphCacheWithStaging[string, string](0)
		c.RetainDanglingEdgeHistory()
		c.applicationClock = func() time.Time { return now.Add(-time.Second) }
		if err := c.RestoreStorage(ctx, rows, old); err != nil {
			t.Fatal(err)
		}
		c.applicationClock = func() time.Time { return now }
		return c
	}
	live, replay := restore(), restore()
	proof, err := live.CertifyColdVertexSnapshotBase(ctx, rows, old)
	if err != nil || proof == nil {
		t.Fatalf("cold Edge D4 proof = %v/%v", proof, err)
	}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	stage, eligible, err := BeginVertexGraphSnapshot(ctx, rows, target, now, proof)
	if err != nil || !eligible {
		t.Fatalf("Edge D4 base eligible=%t: %v", eligible, err)
	}
	defer func() {
		if err := stage.Close(); err != nil {
			t.Error(err)
		}
	}()
	if err := stage.Seed(live); err != nil {
		t.Fatal(err)
	}
	for _, init := range []struct {
		tail string
		wall int64
	}{{"barrier-newer", 12}, {"equal-barrier", 12}, {"keep-suffix", 8}} {
		barrier := SnapshotEdgeCausalBarrier[string]{Tail: init.tail, Head: "head", HLC: stamp(init.wall)}
		if err := stage.EdgeCausalBarrier(barrier); err != nil {
			t.Fatal(err)
		}
		replay.ApplyEdgeCausalBarrierHLC(barrier.Tail, barrier.Head, barrier.HLC)
	}
	for _, test := range []struct {
		tail string
		wall int64
		exp  time.Time
	}{
		{"barrier-newer", 10, expires},
		{"elapsed-incoming", 30, now},
		{"elapsed-prior", 10, expires},
		{"equal-barrier", 12, expires},
		{"equal-retains", 20, expires.Add(time.Hour)},
		{"equal-shortens", 20, expires.Add(-time.Minute)},
		{"keep-suffix", 12, expires},
		{"newer-reset", 10, expires},
	} {
		marker := SnapshotEdgeTombstone[string]{Tail: test.tail, Head: "head", HLC: stamp(test.wall), Expiration: test.exp}
		if err := stage.EdgeTombstone(marker); err != nil {
			t.Fatal(err)
		}
		replay.ApplySnapshotEdgeTombstoneHLC(marker.Tail, marker.Head, marker.HLC, marker.Expiration)
	}
	if err := stage.Edge(edge("keep-suffix"), true, func(visit func(SnapshotContribution) error) error {
		for i, wall := range []int64{12, 13} {
			id := ContribID{3, byte(i)}
			row := SnapshotContribution{Weight: 4, HLC: stamp(wall), Expiration: expires, ContribID: id}
			if err := visit(row); err != nil {
				return err
			}
			replay.AddEdgesWithExpirationContribHLC([]EdgeItem[string]{{Tail: "keep-suffix", Head: "head",
				Weight: row.Weight, Expiration: row.Expiration, ContribID: row.ContribID, NoEndpointCreation: true}}, row.HLC)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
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
	stageExpectedSnapshotRetirements(t, rows, want,
		snapshotRetirement{key: floor(graphstore.EdgeTombstone, "elapsed-prior"), stamp: stamp(99)},
		snapshotRetirement{key: floor(graphstore.EdgeTombstone, "elapsed-incoming"), stamp: stamp(30)},
	)
	assertVertexSnapshotRowsMatch(t, target, want)
}

func TestVertexGraphSnapshotMergesProtectedResetAndEdgeBarriers(t *testing.T) {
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
	exp := now.Add(time.Hour)
	stamp := func(wall int64) hlc.Timestamp { return hlc.Timestamp{WallNs: wall, NodeID: hlc.NodeID{2}} }
	edge := func(tail string) EdgeKey[string] { return EdgeKey[string]{Tail: tail, Head: "head"} }
	reset := func(wall int64) graphstore.Source {
		return graphstore.Source{Weight: 7, HLC: stamp(wall), Expiration: exp}
	}
	id := func(n int) graphstore.SourceID {
		out := graphstore.SourceID{ContribID: ContribID{1}}
		binary.BigEndian.PutUint64(out.ContribID[16:], uint64(n))
		return out
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for _, tail := range []string{"barrier-keep", "barrier-remove", "equal-reset", "newer-local", "reset-only"} {
			wall := int64(3)
			if tail == "newer-local" {
				wall = 20
			}
			row := reset(wall)
			if err := putTestResetEdge(rows, w, gen, edge(tail), graphstore.Edge{HLC: row.HLC}, row); err != nil {
				return err
			}
		}
		for i := range 600 {
			// Reset first retires these exact identities before some are
			// reused in the current frame.
			if err := rows.ReplaceSource(w, gen, edge("reset-only"), id(i),
				nil, &graphstore.Source{Weight: 2, HLC: stamp(5), Expiration: exp}); err != nil {
				return err
			}
		}
		keep := &graphstore.Source{Weight: 11, HLC: stamp(30), Expiration: exp}
		return errors.Join(
			rows.ReplaceSource(w, gen, edge("barrier-keep"), id(3), nil, keep),
			rows.ReplaceSource(w, gen, edge("equal-reset"), id(3), nil, keep),
			rows.ReplaceSource(w, gen, edge("reset-only"), id(601), nil, keep),
			rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: "tombstone", Head: "head"},
				graphstore.Floor{HLC: stamp(25), Expiration: exp}),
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
	restore := func() *GraphCache[string, string] {
		c := NewGraphCacheWithStaging[string, string](0)
		c.RetainDanglingEdgeHistory()
		c.applicationClock = func() time.Time { return now }
		if err := c.RestoreStorage(ctx, rows, old); err != nil {
			t.Fatal(err)
		}
		return c
	}
	live, replay := restore(), restore()
	proof, err := live.CertifyColdVertexSnapshotBase(ctx, rows, old)
	if err != nil || proof == nil {
		t.Fatalf("cold reset proof = %v/%v", proof, err)
	}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	stage, eligible, err := BeginVertexGraphSnapshot(ctx, rows, target, now, proof)
	if err != nil || !eligible {
		t.Fatalf("reset base eligible=%t: %v", eligible, err)
	}
	defer func() {
		if err := stage.Close(); err != nil {
			t.Error(err)
		}
	}()
	if err := stage.Seed(live); err != nil {
		t.Fatal(err)
	}
	for _, tail := range []string{"barrier-keep", "barrier-remove", "equal-reset", "newer-local", "tombstone"} {
		barrier := SnapshotEdgeCausalBarrier[string]{Tail: tail, Head: "head", HLC: stamp(10)}
		if err := stage.EdgeCausalBarrier(barrier); err != nil {
			t.Fatal(err)
		}
		replay.ApplyEdgeCausalBarrierHLC(barrier.Tail, barrier.Head, barrier.HLC)
	}
	contribution := func(wall int64, weight float32, id ContribID) SnapshotContribution {
		return SnapshotContribution{ContribID: id, HLC: stamp(wall), Weight: weight, Expiration: exp}
	}
	for _, frame := range []struct {
		key     EdgeKey[string]
		sources []SnapshotContribution
	}{
		{edge("equal-reset"), []SnapshotContribution{contribution(10, 13, ContribID{}), contribution(31, 99, id(3).ContribID)}},
		{edge("newer-local"), []SnapshotContribution{contribution(15, 17, ContribID{}), contribution(18, 19, id(3).ContribID), contribution(21, 23, id(4).ContribID)}},
		{edge("reset-only"), []SnapshotContribution{contribution(10, 29, ContribID{}), contribution(13, 31, id(0).ContribID), contribution(31, 99, id(601).ContribID)}},
		{edge("tombstone"), []SnapshotContribution{contribution(25, 37, ContribID{}), contribution(26, 41, id(1).ContribID)}},
	} {
		if err := stage.Edge(frame.key, true, func(visit func(SnapshotContribution) error) error {
			for _, row := range frame.sources {
				if err := visit(row); err != nil {
					return err
				}
				item := EdgeItem[string]{Tail: frame.key.Tail, Head: frame.key.Head, ContribID: row.ContribID,
					Weight: row.Weight, Expiration: row.Expiration, NoEndpointCreation: true}
				if row.ContribID.IsZero() {
					replay.PutEdgesWithExpirationHLCOutcomes([]EdgeItem[string]{item}, row.HLC)
				} else {
					replay.AddEdgesWithExpirationContribHLC([]EdgeItem[string]{item}, row.HLC)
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
	if err := replay.WriteStorageGeneration(ctx, rows, want); err != nil {
		t.Fatal(err)
	}
	assertVertexSnapshotRowsMatch(t, target, want)
	if err := target.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if header, found, err := rows.GetEdge(old.Snapshot, old.Generation, edge("barrier-remove")); err != nil || !found || header.HLC != stamp(3) {
		t.Fatalf("old pin lost replaced reset = %+v/%t/%v", header, found, err)
	}
}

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
		if err := stage.Edge(frame.key, true, func(visit func(SnapshotContribution) error) error {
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
