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

func TestOmittedVertexReadsAndExactLocalStages(t *testing.T) {
	t.Run("permanent", func(t *testing.T) { testOmittedVertexReadsAndExactLocalStages(t, false) })
	t.Run("finite", func(t *testing.T) { testOmittedVertexReadsAndExactLocalStages(t, true) })
}

func testOmittedVertexReadsAndExactLocalStages(t *testing.T, finite bool) {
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
	clock := func(wall int64) hlc.Timestamp { return hlc.Timestamp{WallNs: wall} }
	original := map[string]graphstore.Vertex[string]{
		"live": {Value: "old live", HLC: clock(1)},
		"d4":   {Value: "old D4", HLC: clock(2)},
		"zero": {Value: "old zero"},
	}
	now := time.Now()
	deadline := now.Add(time.Hour)
	if finite {
		for key, row := range original {
			row.Expiration = deadline
			original[key] = row
		}
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for key, row := range original {
			if err := rows.PutVertex(w, gen, key, row); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](0)
	graph.applicationClock = func() time.Time { return now }
	if err := db.WithReadView(func(view *graphstore.ReadView) error { return graph.RestoreStorageForServing(ctx, rows, view) }); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	graph.storage.omitsPermanentIsolatedVertices = true
	graph.storage.omitsFiniteIsolatedVertices = finite
	for key := range original {
		if !graph.vertices.Detach(key) {
			t.Fatalf("expected cold slot for %q", key)
		}
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	checkPoint := func(key, want string, present bool) {
		t.Helper()
		got, found, err := graph.ReadVertex(key)
		if err != nil || found != present || got != want {
			t.Fatalf("point %q = %q/%t/%v", key, got, found, err)
		}
	}
	checkBatch := func(keys, want []string) {
		t.Helper()
		var got []string
		if err := graph.VisitVertices(ctx, keys, func(_ string, v string, present bool) {
			if !present {
				v = "<absent>"
			}
			got = append(got, v)
		}); err != nil || !slices.Equal(got, want) {
			t.Fatalf("batch %q = %q/%v", keys, got, err)
		}
	}
	checkPoint("live", "old live", true)
	checkBatch([]string{"zero", "missing", "live", "zero"}, []string{"old zero", "<absent>", "old live", "old zero"})
	if finite {
		for _, sample := range []struct {
			at   time.Time
			live bool
		}{{deadline.Add(-time.Nanosecond), true}, {deadline, false}} {
			graph.mu.RLock()
			err := graph.visitStoredVerticesLocked(ctx, []string{"live", "zero"}, sample.at, func(key, value string, found bool) {
				if found != sample.live || found && value != original[key].Value {
					t.Errorf("omitted Vertex %q at %v = %q/%t, expected live=%t", key, sample.at, value, found, sample.live)
				}
			})
			graph.mu.RUnlock()
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	item := VertexItem[string, string]{Key: "live", Value: "new live"}
	skip, err := graph.BeginVertexPutContext(ctx, []VertexItem[string, string]{item}, clock(3), true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if out := skip.Result().Outcomes; !slices.Equal(out, []PutOutcome{PutOutcomeConditionNotMet}) {
		t.Fatalf("ifAbsent did not see checked live primary: %v", out)
	}
	skip.Abort()
	if finite {
		started := now
		now = deadline
		resurrect, err := graph.BeginVertexPutContext(ctx, []VertexItem[string, string]{item}, clock(3), true, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(resurrect.Abort)
		if out := resurrect.Result().Outcomes; !slices.Equal(out, []PutOutcome{PutOutcomeAppliedAndLive}) || graph.vertexCountLocked() != 3 {
			t.Fatalf("ifAbsent at deadline = %v/%d, want replacement of existing physical row", out, graph.vertexCountLocked())
		}
		resurrect.Abort()
		now = started
		checkPoint("live", "old live", true)
	}
	applyPut := func() *VertexPutTransaction[string, string] {
		t.Helper()
		tx, err := graph.BeginVertexPutContext(ctx, []VertexItem[string, string]{{Key: "live", Expiration: now.Add(-time.Second)}, item}, clock(3), false, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tx.Abort)
		if out := tx.Result().Outcomes; !slices.Equal(out, []PutOutcome{PutOutcomeExpired, PutOutcomeAppliedAndLive}) ||
			graph.vertexCountLocked() != 3 {
			t.Fatalf("duplicate D3 then live recounted its old primary: %v", out)
		}
		return tx
	}
	put := applyPut()
	put.Abort()
	if graph.vertices.Count() != 0 || graph.VertexCount() != 3 {
		t.Fatal("rollback left a descriptor or altered the retained census")
	}
	checkPoint("live", "old live", true)
	put = applyPut()
	putScope := StorageKeys[string]{Vertices: []string{"live", "live"}}
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return put.StoreRows(ctx, rows, snap, w, gen, putScope)
	}); err != nil {
		t.Fatal(err)
	}
	put.StorageVerticesPublished(putScope)
	put.Commit()
	checkPoint("live", "new live", true)

	for _, key := range []string{"zero", "d4"} {
		floor := graphstore.Floor{}
		duplicates := []string{key, key}
		var stage *VertexDeleteTransaction[string, string]
		if key == "zero" {
			stage, err = graph.BeginStoredVertexDeleteWithoutTombstones(ctx, duplicates)
		} else {
			floor = graphstore.Floor{HLC: clock(4), Expiration: now.Add(time.Hour)}
			stage, err = graph.BeginVertexDeleteContext(ctx, duplicates, floor.HLC, floor.Expiration)
		}
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(stage.Abort)
		if out := stage.Result(); !slices.Equal(out, DeleteOutcomes{{Accepted: true, Existed: true}, {Accepted: true}}) {
			t.Fatalf("duplicate logical Delete results for %q = %v", key, out)
		}
		rejected := errors.New("reject exact staged Vertex removal")
		scope := StorageKeys[string]{Vertices: duplicates}
		if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := stage.StoreRows(ctx, rows, snap, w, gen, scope); err != nil {
				return err
			}
			return rejected
		}); !errors.Is(err, rejected) {
			t.Fatalf("staged rejection for %q = %v", key, err)
		}
		owner := stage.StoredAbsence()
		if key == "d4" {
			owner, err = stage.OwnRejectedTombstones(ctx, []string{key}, floor)
		}
		if err != nil || owner == nil {
			t.Fatalf("negative custody for %q = %v/%v", key, owner, err)
		}
		stage.Commit()
		checkPoint(key, "", false)
		checkBatch([]string{key, "live", key}, []string{"<absent>", "new live", "<absent>"})
		overlap, err := graph.BeginVertexPutContext(ctx, []VertexItem[string, string]{{Key: key, Value: "premature"}}, clock(5), false, nil)
		if overlap != nil {
			overlap.Abort()
		}
		if !errors.Is(err, ErrStoredVertexAbsencePending) {
			t.Fatalf("staged Put bypassed the pending Delete for %q: %v", key, err)
		}
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			return db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
				if key == "zero" {
					return owner.StoreRows(ctx, rows, snap, w, gen, scope)
				}
				return owner.StoreTerminalRows(ctx, view, rows, w, scope, floor)
			})
		}); err != nil {
			t.Fatal(err)
		}
		owner.StorageVerticesPublished(scope)
		checkPoint(key, "", false)
	}
	if stats := graph.CausalMetadataStats(); graph.StorageError() != nil || graph.VertexCount() != 1 ||
		graph.VertexHLCCount() != 0 || stats.VertexEntries != 2 {
		t.Fatalf("selected sparse census or causal accounting is inconsistent: %+v/%v", stats, graph.StorageError())
	}
	for key, want := range original {
		if got, present, err := rows.GetVertex(old.Snapshot, old.Generation, key); err != nil || !present ||
			got.Value != want.Value || got.HLC != want.HLC || !got.Expiration.Equal(want.Expiration) {
			t.Fatalf("old pin changed for %q: %+v/%t/%v", key, got, present, err)
		}
	}
	// The omission policy cannot treat an unrepresented finite Vertex as
	// a valid sparse positive or silently hide the inconsistent projection.
	graph.storage.omitsFiniteIsolatedVertices = false
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return rows.PutVertex(w, gen, "finite without slot", graphstore.Vertex[string]{Value: "finite", Expiration: now.Add(time.Hour)})
	}); err != nil {
		t.Fatal(err)
	}
	if _, found, err := graph.ReadVertex("finite without slot"); found || !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("ineligible missing finite slot = %t/%v", found, err)
	}
}
