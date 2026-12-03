package graphcache

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestStorageVertexBarrierEditsKeepStageAbortAndWALRepairDistinct(t *testing.T) {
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
	old, write, other := hlc.Timestamp{WallNs: 1}, hlc.Timestamp{WallNs: 2}, hlc.Timestamp{WallNs: 3}
	at := time.Now()
	const key = "same"
	floor := func(k string) graphstore.FloorKey[string] {
		return graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: k}
	}
	tombstone := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: key}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(rows.PutFloor(w, gen, floor(key), graphstore.Floor{HLC: old}),
			rows.PutFloor(w, gen, tombstone, graphstore.Floor{HLC: old, Expiration: at.Add(time.Hour)}))
	}); err != nil {
		t.Fatal(err)
	}
	oldD4 := graphstore.Floor{HLC: old, Expiration: at.Add(time.Hour)}
	graph := NewGraphCacheWithStaging[string, string](0)
	if err := db.WithReadView(func(view *graphstore.ReadView) error { return graph.RestoreStorageForServing(ctx, rows, view) }); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	deadline, _ := graph.vertexTombstoneDeadlineLocked(key)
	if graph.vertexCausalBarriers != nil || graph.vertexBarrierEdits != nil || graph.vertexTombstones != nil ||
		graph.vertexTombstoneEdits != nil || !deadline.Equal(oldD4.Expiration) ||
		graph.CausalMetadataStats().VertexEntries != 1 {
		t.Fatal("settled D3+D4 did not share one identity")
	}
	before, err := graph.appliedVertexPreimagesLocked(ctx, []string{key})
	if err != nil || before[key].barrier.HLC != old || !before[key].tombstone.Expiration.Equal(oldD4.Expiration) ||
		before[key].tombstone.HLC != oldD4.HLC {
		t.Fatalf("settled floors did not resolve from the same cut: %+v/%v", before[key], err)
	}
	if !graph.ApplyVertexCausalBarrierHLC("other", other) {
		t.Fatal("could not retain the independent Vertex floor")
	}
	keys := StorageKeys[string]{Vertices: []string{key}}
	begin := func() *VertexPutTransaction[string, string] {
		t.Helper()
		tx, err := graph.BeginVertexPut([]VertexItem[string, string]{{Key: key, Value: "live"}}, write, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tx.Abort)
		if stamp, changed := graph.vertexBarrierEdits[key]; !changed || stamp != (hlc.Timestamp{}) {
			t.Fatalf("applied stage did not explicitly clear D3: %+v", graph.vertexBarrierEdits)
		}
		if d4, changed := graph.vertexTombstoneEdits[key]; !changed || d4 != (tombstoneEntry{}) {
			t.Fatalf("applied stage did not explicitly clear D4: %+v", graph.vertexTombstoneEdits)
		}
		return tx
	}
	publish := func(w StorageRowWriter[string, string], keys StorageKeys[string], reject error) error {
		return db.UpdateRows(ctx, func(g uint64, snap *tarp.Snapshot, batch graphstore.Writer) error {
			return errors.Join(w.StoreRows(ctx, rows, snap, batch, g, keys), reject)
		})
	}
	reject := errors.New("reject Vertex floor WAL")
	tx := begin()
	if err := publish(tx, keys, reject); !errors.Is(err, reject) {
		t.Fatalf("staged rejection = %v", err)
	}
	tx.Abort()
	deadline, _ = graph.vertexTombstoneDeadlineLocked(key)
	if len(graph.vertexBarrierEdits) != 1 || graph.vertexBarrierEdits["other"] != other || graph.vertexCausalBarriers != nil ||
		graph.vertexTombstoneEdits != nil || graph.vertexTombstones != nil ||
		!deadline.Equal(oldD4.Expiration) {
		t.Fatal("staged abort changed the settled D4 or the unrelated D3")
	}
	tx = begin()
	if err := publish(tx, keys, reject); !errors.Is(err, reject) {
		t.Fatalf("graph-first rejection = %v", err)
	}
	tx.Commit()
	graph.mu.Lock()
	graph.acknowledgeVertexFloorEditsLocked(keys.Vertices, nil) // The old cut rejects a premature floor ACK.
	graph.mu.Unlock()
	_, d3Changed := graph.vertexBarrierEdits[key]
	_, d4Changed := graph.vertexTombstoneEdits[key]
	if !d3Changed || !d4Changed {
		t.Fatal("uncommitted floor clear was acknowledged")
	}
	before, err = graph.appliedVertexPreimagesLocked(ctx, []string{key})
	if err != nil || before[key].hasFloors() {
		t.Fatalf("the old selected floors masked the pending clears: %+v/%v", before[key], err)
	}
	if err := publish(graph, keys, nil); err != nil {
		t.Fatal(err)
	}
	graph.StorageVertexRowsPublished(keys.Vertices)
	if len(graph.vertexBarrierEdits) != 1 || graph.vertexBarrierEdits["other"] != other || graph.vertexTombstoneEdits != nil ||
		graph.CausalMetadataStats().VertexEntries != 2 {
		t.Fatalf("repair did not acknowledge only its selected floor edit: %+v", graph.vertexBarrierEdits)
	}
	graph.StorageVertexFloorPublished("other", graphstore.Floor{HLC: old})
	if graph.vertexBarrierEdits["other"] != other {
		t.Fatal("an obsolete owned ACK released the later floor")
	}
	if err := publish(graph, StorageKeys[string]{Vertices: []string{"other"}}, nil); err != nil {
		t.Fatal(err)
	}
	graph.StorageVertexFloorPublished("other", graphstore.Floor{HLC: other})
	if graph.vertexBarrierEdits != nil {
		t.Fatalf("exact terminal floor ACK retained edits: %+v", graph.vertexBarrierEdits)
	}
	if err := db.WithReadView(func(v *graphstore.ReadView) error {
		for _, removed := range []graphstore.FloorKey[string]{floor(key), tombstone} {
			if _, found, err := rows.GetFloor(v.Snapshot, v.Generation, removed); err != nil || found {
				t.Fatalf("cleared floor selected: %+v/%t/%v", removed, found, err)
			}
		}
		var b tarp.WriteBatch
		if err := graph.StoreRows(ctx, rows, v.Snapshot, &b, v.Generation, StorageKeys[string]{Vertices: []string{"other"}}); err != nil {
			return err
		}
		if b.Len() != 2 { // Vertex primary and projection deletion.
			t.Fatalf("ordinary work rewrote a settled floor: %d row edits", b.Len())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	stageKeys := StorageKeys[string]{Vertices: []string{"stage-terminal"}}
	stage, err := graph.BeginReplicatedVertexPut([]VertexItem[string, string]{{Key: "stage-terminal", CausalBarrier: true}}, write)
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Abort()
	if err := publish(stage, stageKeys, nil); err != nil {
		t.Fatal(err)
	}
	stage.StorageVerticesPublished(stageKeys)
	stage.Commit()
	if graph.vertexBarrierEdits != nil || graph.vertexCausalBarriers != nil {
		t.Fatal("staged success retained a settled D3")
	}
	barriers := graph.SnapshotCausalBarriers()
	if len(barriers.Vertices) != 2 || barriers.Vertices[1] != (SnapshotVertexCausalBarrier[string]{Key: "stage-terminal", HLC: write}) {
		t.Fatalf("staged D3 unavailable from the selected cut: %+v", barriers.Vertices)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := graph.BeginStorageGraphSnapshotReplay(canceled); !errors.Is(err, context.Canceled) ||
		graph.storage.graphSnapshotReplay || graph.vertexCausalBarriers != nil {
		t.Fatal("a canceled whole-generation replay changed serving floor authority")
	}
	if err := graph.BeginStorageGraphSnapshotReplay(ctx); err != nil {
		t.Fatal(err)
	}
	if graph.vertexCausalBarriers["stage-terminal"] != write {
		t.Fatal("materialized replay lost a settled D3")
	}
	if !graph.ApplyVertexCausalBarrierHLC("replay", write) || graph.vertexBarrierEdits != nil {
		t.Fatal("whole-generation replay created ordinary WAL journal entries")
	}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if err := graph.WriteStorageGeneration(ctx, rows, target); err != nil {
		t.Fatal(err)
	}
	if err := target.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	graph.StorageGenerationPublished()
	if graph.vertexCausalBarriers != nil || graph.ApplyVertexCausalBarrierHLC("replay", old) {
		t.Fatal("selection did not release the temporary mirror or lost the replayed floor")
	}
	if !graph.ApplyVertexCausalBarrierHLC("post-replay", other) || graph.vertexBarrierEdits["post-replay"] != other {
		t.Fatal("ordinary floor journaling did not resume after durable selection")
	}
}

func TestAppliedVertexBarrierPreimagesUseCommittedFloorsAndExplicitClears(t *testing.T) {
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
	stamp, later := hlc.Timestamp{WallNs: 4}, hlc.Timestamp{WallNs: 5}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: "absent"}, graphstore.Floor{HLC: stamp}),
			rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: "cold"}, graphstore.Floor{HLC: stamp}),
			rows.PutVertex(w, gen, "cold", graphstore.Vertex[string]{Value: "before", HLC: later}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](0)
	if err := db.WithReadView(func(view *graphstore.ReadView) error { return graph.RestoreStorageForServing(ctx, rows, view) }); err != nil {
		t.Fatal(err)
	}
	if graph.vertexCausalBarriers != nil {
		t.Fatal("serving recovery retained committed D3")
	}
	if graph.PutVertexWithExpirationHLC("absent", "stale", time.Time{}, hlc.Timestamp{WallNs: 3}) {
		t.Fatal("an absent Vertex bypassed its committed D3")
	}
	graph.vertexBarrierEdits = map[string]hlc.Timestamp{"absent": {}, "pending": later}
	before, err := graph.appliedVertexPreimagesLocked(ctx, []string{"absent", "pending", "cold", "cold"})
	if err != nil {
		t.Fatal(err)
	}
	if len(before) != 3 || before["absent"].hasFloors() || before["pending"].barrier.HLC != later || before["cold"].barrier.HLC != stamp ||
		before["cold"].meta.HLC != later || !before["cold"].coldClocked {
		t.Fatalf("invalid applied D3/Vertex preimages: %+v", before)
	}
	if !takeStoredVertexClock(before, "cold") || takeStoredVertexClock(before, "cold") || before["cold"].barrier.HLC != stamp {
		t.Fatal("duplicate slot consumption lost the earlier floor witness")
	}
}

func TestServingVertexBarrierGenerationWritesExactAppliedOverlay(t *testing.T) {
	ctx := t.Context()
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
	old := hlc.Timestamp{WallNs: 10}
	put := hlc.Timestamp{WallNs: 11}
	floor := func(key string) graphstore.FloorKey[string] {
		return graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: key}
	}
	if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutFloor(w, g, floor("clear"), graphstore.Floor{HLC: old}),
			rows.PutFloor(w, g, floor("keep"), graphstore.Floor{HLC: old}),
			rows.PutFloor(w, g, floor("raise"), graphstore.Floor{HLC: old}),
			rows.PutVertex(w, g, "clear", graphstore.Vertex[string]{Value: "original", HLC: old}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	before, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := before.Close(); err != nil {
			t.Error(err)
		}
	}()
	graph := NewGraphCacheWithStaging[string, string](0)
	EnableStorageKeyPrefixIndex(graph)
	if err := graph.RestoreStorageForServing(ctx, rows, before); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if graph.vertexCausalBarriers != nil || graph.CausalMetadataStats().VertexEntries != 3 {
		t.Fatal("initial full D3 map or duplicate causal membership")
	}
	if victims, err := graph.DeleteByPrefixFromCommittedCut(ctx, "clear", 1, hlc.Timestamp{}, time.Time{}, func([]string) error { return nil }); err != nil || len(victims) != 1 {
		t.Fatalf("prefix Delete victims = %v/%v", victims, err)
	}
	if !graph.ApplyVertexCausalBarrierHLC("raise", put) || !graph.ApplyVertexCausalBarrierHLC("new", put) ||
		graph.CausalMetadataStats().VertexEntries != 3 || graph.vertexBarrierCount != 3 {
		t.Fatalf("incorrect applied causal union: %+v", graph.CausalMetadataStats())
	}
	if eq, err := graph.MatchesStorageGeneration(ctx, rows, before); err != nil || eq {
		t.Fatalf("unpublished floor edits incorrectly matched the old cut: %t/%v", eq, err)
	}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if err := graph.WriteStorageGeneration(ctx, rows, target); err != nil {
		t.Fatal(err)
	}
	if err := target.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	graph.StorageGenerationPublished()
	if graph.vertexCausalBarriers != nil || graph.vertexBarrierEdits != nil {
		t.Fatal("new active cut retained settled fields")
	}
	if prior, found, err := rows.GetFloor(before.Snapshot, before.Generation, floor("raise")); err != nil || !found || prior.HLC != old {
		t.Fatalf("pinned older floor changed: %+v/%t/%v", prior, found, err)
	}
	if err := db.WithReadView(func(v *graphstore.ReadView) error {
		for key, want := range map[string]hlc.Timestamp{"clear": {}, "raise": put, "new": put, "keep": old} {
			f, ok, err := rows.GetFloor(v.Snapshot, v.Generation, floor(key))
			if err != nil || f.HLC != want || ok != (want != (hlc.Timestamp{})) {
				t.Fatalf("selected %s = %+v/%t/%v, want %v", key, f, ok, err, want)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// corruptVertexBarrierWriter preserves the exact floor key while replacing
// its bytes, simulating independently damaged durable state.
type corruptVertexBarrierWriter struct{ graphstore.Writer }

func (w corruptVertexBarrierWriter) Put(key, _ []byte) { w.Writer.Put(key, []byte{0}) }

func TestServingVertexBarrierReplayRefusesBrokenStorage(t *testing.T) {
	old := hlc.Timestamp{WallNs: 1}
	newer := hlc.Timestamp{WallNs: 2}
	settled := testVertexBarrierKey("settled")
	for _, fault := range []string{"malformed", "missing", "closed"} {
		t.Run(fault, func(t *testing.T) {
			graph, db, rows := newServingVertexBarrierTest(t, settled, old)
			if !graph.ApplyVertexCausalBarrierHLC("pending", newer) {
				t.Fatal("could not retain the unrelated pending floor")
			}
			if fault == "closed" {
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
			} else if err := db.UpdateRows(t.Context(), func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				if fault == "missing" {
					return rows.DeleteFloor(w, gen, settled)
				}
				return errors.Join(
					rows.PutFloor(corruptVertexBarrierWriter{w}, gen, settled, graphstore.Floor{HLC: old}),
					rows.PutFloor(corruptVertexBarrierWriter{w}, gen, testVertexBarrierKey("pending"), graphstore.Floor{HLC: newer}),
				)
			}); err != nil {
				t.Fatal(err)
			}

			graph.mu.Lock()
			graph.acknowledgeVertexFloorEditsLocked([]string{"pending", "settled"}, func(key string) bool {
				return key == "pending"
			})
			graph.mu.Unlock()
			if got := graph.vertexBarrierEdits["pending"]; got != newer {
				t.Fatalf("an unreadable or absent exact postimage released the WAL owner: %v", got)
			}
			if fault == "malformed" {
				if graph.PutVertexWithExpirationHLC(settled.Key, "newer", time.Time{}, newer) ||
					!errors.Is(graph.StorageError(), graphstore.ErrInvalidRow) {
					t.Fatal("the ordinary Put did not reject an unreadable D3 preimage")
				}
			}
			err := graph.BeginStorageGraphSnapshotReplay(t.Context())
			want := graphstore.ErrInvalidRow
			if fault == "closed" {
				want = tarp.ErrClosed
			}
			if !errors.Is(err, want) || !errors.Is(graph.StorageError(), want) {
				t.Fatalf("broken read cut entered replay: err=%v, fault=%v, want=%v", err, graph.StorageError(), want)
			}
			if graph.storage.graphSnapshotReplay || graph.vertexCausalBarriers != nil ||
				graph.vertexBarrierEdits["pending"] != newer || graph.vertexBarrierCount != 2 {
				t.Fatal("failed replay installed partial floor state")
			}
			if graph.PutVertexWithExpirationHLC(settled.Key, "stale", time.Time{}, old) {
				t.Fatal("a fenced floor read admitted a subsequent Put")
			}
		})
	}
}

func TestServingVertexBarrierTraversalCancellationPreservesOverlay(t *testing.T) {
	old, newer := hlc.Timestamp{WallNs: 1}, hlc.Timestamp{WallNs: 2}
	graph, _, _ := newServingVertexBarrierTest(t, testVertexBarrierKey("settled"), old)
	if !graph.ApplyVertexCausalBarrierHLC("pending", newer) {
		t.Fatal("could not retain the pending floor")
	}
	for _, stopAt := range []string{"settled", "pending"} {
		t.Run(stopAt, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			graph.mu.RLock()
			err := graph.visitVertexBarriersLocked(ctx, nil, func(key string, _ hlc.Timestamp) error {
				if key == stopAt {
					cancel()
				}
				return ctx.Err()
			})
			graph.mu.RUnlock()
			if !errors.Is(err, context.Canceled) || graph.StorageError() != nil ||
				graph.vertexBarrierEdits["pending"] != newer {
				t.Fatalf("visitor cancellation changed authority: err=%v, fence=%v, edits=%+v", err, graph.StorageError(), graph.vertexBarrierEdits)
			}
		})
	}
	if err := graph.BeginStorageGraphSnapshotReplay(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := graph.vertexCausalBarriers; len(got) != 2 || got["settled"] != old || got["pending"] != newer {
		t.Fatalf("retry lost an applied floor: %+v", got)
	}
}

func testVertexBarrierKey(key string) graphstore.FloorKey[string] {
	return graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: key}
}

func newServingVertexBarrierTest(t *testing.T, key graphstore.FloorKey[string], stamp hlc.Timestamp) (
	*GraphCache[string, string], *graphstore.DB, *graphstore.Rows[string, string],
) {
	t.Helper()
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
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return rows.PutFloor(w, gen, key, graphstore.Floor{HLC: stamp})
	}); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](0)
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return graph.RestoreStorageForServing(ctx, rows, view)
	}); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	return graph, db, rows
}

func TestServingVertexTombstoneAcknowledgesOnlyExactDeadline(t *testing.T) {
	ctx := t.Context()
	stamp := hlc.Timestamp{WallNs: 24}
	graph, db, rows := newServingVertexBarrierTest(t, testVertexBarrierKey("independent"), stamp)
	const key = "deleted"
	deadline := time.Now().Add(time.Hour)
	shorter := deadline.Add(-time.Minute)
	graph.ApplySnapshotVertexTombstoneHLC(key, stamp, deadline)
	graph.ApplySnapshotVertexTombstoneHLC(key, stamp, shorter)
	graph.ApplySnapshotVertexTombstoneHLC(key, stamp, deadline)
	want := graphstore.Floor{HLC: stamp, Expiration: shorter}
	floor := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: key}
	before, err := graph.appliedVertexPreimagesLocked(ctx, []string{key})
	if err != nil || !graph.vertexTombstoneEdits[key].matchesFloor(want) ||
		before[key].tombstone.HLC != stamp || !before[key].tombstone.Expiration.Equal(shorter) {
		t.Fatalf("equal-HLC replay did not preserve the earliest pending deadline: %+v/%v", before[key], err)
	}
	// A later application superseded the deadline owned by the earlier WAL
	// attempt. Its selected expiry may never clear the newer applied edit.
	obsolete := graphstore.Floor{HLC: stamp, Expiration: deadline}
	graph.StorageVertexFloorPublished(key, obsolete)
	graph.mu.Lock()
	graph.installExpiryFloorLocked(graphstore.FloorExpiry[string]{
		FloorEntry: graphstore.FloorEntry[string]{Key: floor, Floor: obsolete},
	}, false)
	graph.mu.Unlock()
	retainedDeadline, _ := graph.vertexTombstoneDeadlineLocked(key)
	if graph.vertexTombstones != nil || !retainedDeadline.Equal(shorter) ||
		!graph.vertexTombstoneEdits[key].matchesFloor(want) {
		t.Fatal("a stale publication or expiry retired an independent D4 deadline")
	}
	keys := StorageKeys[string]{Vertices: []string{key}}
	if err := db.UpdateRows(ctx, func(g uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return graph.StoreRows(ctx, rows, snap, w, g, keys)
	}); err != nil {
		t.Fatal(err)
	}
	graph.StorageVertexFloorPublished(key, want)
	if graph.vertexTombstoneEdits != nil || graph.vertexTombstones != nil || graph.CausalMetadataStats().VertexEntries != 2 {
		t.Fatal("exact selected ACK lost the D4 identity or retained its HLC in memory")
	}
	applied := graph.SnapshotReplication().Tombstones
	if len(applied.Vertices) != 1 || applied.Vertices[0].Key != key || applied.Vertices[0].HLC != stamp ||
		!applied.Vertices[0].Expiration.Equal(shorter) {
		t.Fatalf("streamed D4 changed: %+v", applied.Vertices)
	}
	if err := db.WithReadView(func(v *graphstore.ReadView) error {
		got, found, err := rows.GetFloor(v.Snapshot, v.Generation, floor)
		if err != nil || !found || got.HLC != stamp || !got.Expiration.Equal(shorter) {
			t.Fatalf("selected D4 = %+v/%t/%v", got, found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestServingSettledVertexPreimageRejectsUnexpectedDurableD4(t *testing.T) {
	for _, profile := range []struct {
		name      string
		certified bool
	}{{name: "primary scan"}, {name: "certified deadline", certified: true}} {
		t.Run(profile.name, func(t *testing.T) {
			ctx := t.Context()
			stamp := hlc.Timestamp{WallNs: 1}
			// A physical D4 cannot stand in for missing applied ownership, even
			// when the primary and deadline index agree on the committed cut.
			graph, db, rows := newServingVertexBarrierTest(t, testVertexBarrierKey("affected"), stamp)
			if profile.certified {
				if err := db.EnsureVertexTombstoneDeadlines(ctx); err != nil {
					t.Fatal(err)
				}
				if err := graph.CertifyStorageVertexTombstones(ctx); err != nil {
					t.Fatal(err)
				}
			}
			floor := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: "affected"}
			if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				return rows.PutFloor(w, g, floor, graphstore.Floor{HLC: stamp, Expiration: time.Now().Add(time.Hour)})
			}); err != nil {
				t.Fatal(err)
			}
			outcomes, err := graph.PutVerticesFromCommittedCut(ctx, []VertexItem[string, string]{
				{Key: floor.Key, Value: "unowned"},
			}, hlc.Timestamp{WallNs: 2}, false, nil)
			if !errors.Is(err, graphstore.ErrInvalidRow) || !errors.Is(graph.StorageError(), graphstore.ErrInvalidRow) ||
				graph.vertexTombstoneEdits != nil || len(outcomes) != 1 || outcomes[0] != 0 {
				t.Fatalf("unexpected durable D4 was treated as applied absence: outcomes=%v, err=%v, fault=%v", outcomes, err, graph.StorageError())
			}
		})
	}
}
