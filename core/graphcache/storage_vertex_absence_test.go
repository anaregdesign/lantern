package graphcache

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestStoredVertexAbsenceRegistrationRejectsOverlapAtomically(t *testing.T) {
	graph := NewGraphCacheWithStaging[string, string](0)
	graph.storage = &storageResidency[string, string]{}
	makeOwner := func(keys ...string) *StoredVertexAbsence[string, string] {
		owner := &StoredVertexAbsence[string, string]{cache: graph, storage: graph.storage, before: make(map[string]storedVertexPhysicalRow)}
		for _, key := range keys {
			owner.before[key] = storedVertexPhysicalRow{}
		}
		return owner
	}
	first := makeOwner("first", "shared")
	second := makeOwner("second")
	overlap := makeOwner("shared", "unclaimed")
	for _, owner := range []*StoredVertexAbsence[string, string]{first, second} {
		if err := owner.registerLocked(); err != nil || !owner.registeredLocked() {
			t.Fatalf("register disjoint owner: %v", err)
		}
	}
	if err := overlap.registerLocked(); !errors.Is(err, ErrStoredVertexAbsencePending) || overlap.registeredLocked() ||
		graph.pendingVertexAbsenceLocked("unclaimed") != nil {
		t.Fatalf("overlap registration changed any key: %v", err)
	}
	overlap.releaseLocked()
	if !first.registeredLocked() || !second.registeredLocked() {
		t.Fatal("aborting an unregistered owner released an original mask")
	}
	first.releaseLocked()
	if first.registeredLocked() || !second.registeredLocked() || graph.pendingVertexAbsenceLocked("shared") != nil {
		t.Fatal("first release removed a wrong mask")
	}
	second.releaseLocked()
	if graph.hasPendingVertexAbsencesLocked() || graph.storage.vertexAbsences != nil {
		t.Fatal("last release retained the pending-key map")
	}
}

func TestStoredVertexTerminalAbsenceChecksExactPreimageAndAcknowledgement(t *testing.T) {
	const key = "terminal"
	now := time.Unix(4100, 0).UTC()
	before := graphstore.Vertex[string]{Value: "exact", HLC: hlc.Timestamp{WallNs: 10}, Expiration: now.Add(time.Hour)}
	stamp := hlc.Timestamp{WallNs: 20}
	for _, tc := range []struct {
		name string
		kind graphstore.FloorKind
		old  bool
	}{
		{name: "local staged D4", kind: graphstore.VertexTombstone, old: true},
		{name: "local staged D3", kind: graphstore.VertexBarrier, old: true},
		{name: "peer D4", kind: graphstore.VertexTombstone, old: true},
		{name: "peer D3 on cold primary", kind: graphstore.VertexBarrier, old: true},
		{name: "peer D3 on absent primary", kind: graphstore.VertexBarrier},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
			if tc.old {
				if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, batch graphstore.Writer) error {
					return rows.PutVertex(batch, gen, key, before)
				}); err != nil {
					t.Fatal(err)
				}
			}
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			graph := NewGraphCacheWithStaging[string, string](0)
			graph.applicationClock = func() time.Time { return now }
			if err := graph.RestoreStorageForServing(ctx, rows, old); err != nil {
				t.Fatal(err)
			}
			if err := graph.CompleteStorageRecovery(ctx); err != nil {
				t.Fatal(err)
			}
			post := graphstore.Floor{HLC: stamp}
			if tc.kind == graphstore.VertexTombstone {
				post.Expiration = now.Add(2 * time.Hour)
			}
			keys := StorageKeys[string]{Vertices: []string{key}}
			var owner *StoredVertexAbsence[string, string]
			switch tc.name {
			case "local staged D4":
				tx, err := graph.BeginVertexDeleteContext(ctx, keys.Vertices, stamp, post.Expiration)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Abort()
				if owner, err := tx.OwnRejectedTombstones(ctx, keys.Vertices, graphstore.Floor{HLC: before.HLC, Expiration: post.Expiration}); owner != nil || err != nil {
					t.Fatalf("an older D4 acquired ownership: %v/%v", owner, err)
				}
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				if owner, err := tx.OwnRejectedTombstones(canceled, keys.Vertices, post); owner != nil || !errors.Is(err, context.Canceled) {
					t.Fatalf("canceled handoff = %v/%v", owner, err)
				}
				owner, err = tx.OwnRejectedTombstones(ctx, keys.Vertices, post)
				if err != nil {
					t.Fatal(err)
				}
				tx.Commit()
			case "local staged D3":
				items := []VertexItem[string, string]{{Key: key, Expiration: now.Add(-time.Second)}}
				tx, err := graph.BeginVertexPutContext(ctx, items, stamp, false, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Abort()
				effects := []VertexItem[string, string]{{Key: key, CausalBarrier: true}}
				if repair, err := tx.OwnRejectedPutEffects(ctx, effects, before.HLC, nil); repair != nil || err != nil {
					t.Fatalf("an older D3 acquired ownership: %v/%v", repair, err)
				}
				repair, err := tx.OwnRejectedPutEffects(ctx, effects, stamp, nil)
				if err != nil {
					t.Fatal(err)
				}
				if repair != nil {
					owner = repair.Absence()
				}
				tx.Commit()
			case "peer D4":
				result, repair, err := graph.TryApplyOwnedPeerVertexDeletes(ctx, []string{key}, stamp, post.Expiration)
				if err != nil || !slices.Equal(result, DeleteOutcomes{{Accepted: true, Existed: true}}) {
					t.Fatalf("applied peer D4 = %v/%v", result, err)
				}
				owner = repair
			default:
				result, _, repair, err := graph.TryApplyOwnedPeerVertexPuts(ctx, []VertexItem[string, string]{{Key: key, CausalBarrier: true}}, stamp,
					func(a, b string) bool { return a == b })
				if err != nil || repair == nil || !slices.Equal(result, []PutOutcome{PutOutcomeExpired}) {
					t.Fatalf("applied peer D3 = %v/%v", result, err)
				}
				owner = repair.Absence()
			}
			if owner == nil || graph.pendingVertexAbsenceLocked(key) != owner {
				t.Fatal("accepted terminal effect has no owner")
			}
			publish := func(scope StorageKeys[string], floor graphstore.Floor) error {
				return db.UpdateRows(ctx, func(_ uint64, _ *tarp.Snapshot, batch graphstore.Writer) error {
					return owner.StoreTerminalRows(ctx, old, rows, batch, scope, floor)
				})
			}
			if err := publish(keys, graphstore.Floor{HLC: before.HLC, Expiration: post.Expiration}); !errors.Is(err, ErrStoredVertexAbsencePending) {
				t.Fatalf("wrong deadline or stamp accepted: %v", err)
			}
			if err := publish(StorageKeys[string]{Vertices: []string{key, "foreign"}}, post); !errors.Is(err, ErrStoredVertexAbsencePending) {
				t.Fatalf("wrong terminal scope accepted: %v", err)
			}
			if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, batch graphstore.Writer) error {
				return graph.StoreRows(ctx, rows, snap, batch, gen, keys)
			}); !errors.Is(err, ErrStoredVertexAbsencePending) {
				t.Fatalf("generic writer selected the terminal effect: %v", err)
			}
			if err := publish(keys, post); err != nil {
				t.Fatal(err)
			}
			owner.StorageVerticesPublished(keys)
			if graph.hasPendingVertexAbsencesLocked() || graph.StorageError() != nil || graph.VertexCount() != 0 {
				t.Fatalf("exact acknowledgement did not settle the terminal effect: %v", graph.StorageError())
			}
			oldRow, found, err := rows.GetVertex(old.Snapshot, old.Generation, key)
			if err != nil || found != tc.old || found && oldRow != before {
				t.Fatalf("old cut changed: %+v/%t/%v", oldRow, found, err)
			}
		})
	}
}

func TestStoredVertexTerminalBatchRetainsExactD4Predecessors(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	base := time.Unix(4120, 0).UTC()
	now := base
	floor := graphstore.Floor{HLC: hlc.Timestamp{WallNs: 20}, Expiration: base.Add(time.Hour)}
	cases := []struct {
		key    string
		kind   graphstore.FloorKind
		before graphstore.Floor
		after  graphstore.Floor
	}{
		{key: "plain", after: floor},
		{key: "older-d3", kind: graphstore.VertexBarrier, before: graphstore.Floor{HLC: hlc.Timestamp{WallNs: 10}}, after: floor},
		{key: "equal-d4", kind: graphstore.VertexTombstone, before: graphstore.Floor{HLC: floor.HLC, Expiration: base.Add(time.Minute)},
			after: graphstore.Floor{HLC: floor.HLC, Expiration: base.Add(time.Minute)}},
		{key: "elapsed-newer-d4", kind: graphstore.VertexTombstone, before: graphstore.Floor{HLC: hlc.Timestamp{WallNs: 30}, Expiration: base.Add(time.Second)},
			after: graphstore.Floor{HLC: hlc.Timestamp{WallNs: 30}, Expiration: base.Add(time.Second)}},
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, batch graphstore.Writer) error {
		for _, tc := range cases {
			if tc.kind != 0 {
				key := graphstore.FloorKey[string]{Kind: tc.kind, Key: tc.key}
				if err := rows.PutFloor(batch, gen, key, tc.before); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	graph := NewGraphCacheWithStaging[string, string](0)
	graph.applicationClock = func() time.Time { return now }
	if err := graph.RestoreStorageForServing(ctx, rows, old); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	now = base.Add(2 * time.Second)
	keys := StorageKeys[string]{}
	for _, tc := range cases {
		keys.Vertices = append(keys.Vertices, tc.key)
	}
	tx, err := graph.BeginVertexDeleteContext(ctx, keys.Vertices, floor.HLC, floor.Expiration)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()
	for i, outcome := range tx.Result() {
		if !outcome.Accepted || outcome.Existed {
			t.Fatalf("Delete result for %q = %+v", keys.Vertices[i], outcome)
		}
	}
	owner, err := tx.OwnRejectedTombstones(ctx, keys.Vertices, floor)
	if err != nil || owner == nil {
		t.Fatalf("exact per-key terminal custody: %p, %v", owner, err)
	}
	tx.Commit()
	if err := db.UpdateRows(ctx, func(_ uint64, _ *tarp.Snapshot, batch graphstore.Writer) error {
		return owner.StoreTerminalRows(ctx, old, rows, batch, keys, floor)
	}); err != nil {
		t.Fatal(err)
	}
	owner.StorageVerticesPublished(keys)
	if graph.hasPendingVertexAbsencesLocked() || graph.StorageError() != nil {
		t.Fatalf("exact terminal publication did not settle: %v", graph.StorageError())
	}
	current, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = current.Close() }()
	checkFloor := func(view *graphstore.ReadView, kind graphstore.FloorKind, key string, want graphstore.Floor) {
		t.Helper()
		actual, found, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{Kind: kind, Key: key})
		if err != nil || found != (want.HLC != (hlc.Timestamp{})) || actual.HLC != want.HLC || !actual.Expiration.Equal(want.Expiration) {
			t.Fatalf("floor %d on %q = %+v/%t/%v, expected %+v", kind, key, actual, found, err, want)
		}
	}
	for _, tc := range cases {
		if tc.kind != 0 {
			checkFloor(old, tc.kind, tc.key, tc.before)
		}
		checkFloor(current, graphstore.VertexBarrier, tc.key, graphstore.Floor{})
		checkFloor(current, graphstore.VertexTombstone, tc.key, tc.after)
	}
}

func TestStoredVertexRejectedPutClearsItsCanceledBarrier(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	const key = "overlap"
	prior := graphstore.Vertex[string]{Value: "before", HLC: hlc.Timestamp{WallNs: 10}}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, batch graphstore.Writer) error {
		return rows.PutVertex(batch, gen, key, prior)
	}); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	graph := NewGraphCacheWithStaging[string, string](0)
	now := time.Unix(4110, 0).UTC()
	graph.applicationClock = func() time.Time { return now }
	if err := graph.RestoreStorageForServing(ctx, rows, old); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	stamp := hlc.Timestamp{WallNs: 20}
	live := VertexItem[string, string]{Key: key, Value: "after"}
	stage, err := graph.BeginVertexPutContext(ctx, []VertexItem[string, string]{
		{Key: key, Expiration: now.Add(-time.Second)}, live,
	}, stamp, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Abort()
	if !slices.Equal(stage.Result().Outcomes, []PutOutcome{PutOutcomeExpired, PutOutcomeAppliedAndLive}) {
		t.Fatalf("reversed slot outcomes: %v", stage.Result())
	}
	if edit, found := graph.vertexBarrierEdits[key]; !found || edit != (hlc.Timestamp{}) || graph.vertexBarrierCount != 0 {
		t.Fatalf("stage did not cancel its intermediate D3: %v, %t", edit, found)
	}
	equal := func(a, b string) bool { return a == b }
	wrong := []VertexItem[string, string]{{Key: key, Value: "foreign"}}
	if repair, err := stage.OwnRejectedPutEffects(ctx, wrong, stamp, equal); repair != nil || err != nil {
		t.Fatalf("foreign live postimage acquired ownership: %v, %v", repair, err)
	}
	if _, found := graph.vertexBarrierEdits[key]; !found {
		t.Fatal("unproved ownership discarded the staged cancellation")
	}
	effects := []VertexItem[string, string]{live}
	repair, err := stage.OwnRejectedPutEffects(ctx, effects, stamp, equal)
	if repair == nil || repair.Lineage() == 0 || repair.Absence() != nil || err != nil || graph.hasPendingVertexAbsencesLocked() {
		t.Fatalf("could not certify live-only final scope: %v, %v", repair, err)
	}
	if _, found := graph.vertexBarrierEdits[key]; found || graph.vertexBarrierCount != 0 {
		t.Fatal("ownership handoff retained an intra-request D3 cancellation")
	}
	stage.Abort()
	if got, found := graph.GetVertex(key); !found || got != prior.Value || graph.VertexCount() != 1 {
		t.Fatalf("rollback changed the original cold row: %q, %t", got, found)
	}
}

func TestStoredVertexAbsenceOwnsFloorFreeDeleteAcrossAbortAndRepair(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(4000, 0).UTC()
	stamp := hlc.Timestamp{WallNs: 5, NodeID: hlc.NodeID{1}}
	d3 := graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: "barrier"}
	d4 := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: "tombstone"}
	retained := graphstore.Floor{HLC: stamp, Expiration: now.Add(time.Hour)}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, "zero", graphstore.Vertex[string]{Value: "seed"}),
			rows.PutVertex(w, gen, "keep", graphstore.Vertex[string]{Value: "cold"}),
			rows.PutFloor(w, gen, d3, graphstore.Floor{HLC: stamp}),
			rows.PutFloor(w, gen, d4, retained),
		)
	}); err != nil {
		t.Fatal(err)
	}
	initial, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = initial.Close() }()
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	c.applicationClock = func() time.Time { return now }
	if err := c.RestoreStorageForServing(ctx, rows, initial); err != nil {
		t.Fatal(err)
	}
	if err := c.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	checkCount := func(vertices, footprint int) {
		t.Helper()
		if got := c.VertexCount(); got != vertices {
			t.Fatalf("applied physical Vertex count = %d, want %d", got, vertices)
		}
		if got, _ := c.CapacityFootprint(); got != footprint {
			t.Fatalf("Vertex capacity footprint = %d, want %d", got, footprint)
		}
	}
	checkCount(2, 3)
	edge, err := c.BeginEdgeAdd([]EdgeItem[string]{{Tail: "keep", Head: "new-endpoint", Weight: 1}}, stamp, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer edge.Abort()
	if got := c.vertexCountLocked(); got != 3 {
		t.Fatalf("staged implicit endpoint count = %d, want 3", got)
	}
	edge.Abort()
	checkCount(2, 3)
	keys := StorageKeys[string]{Vertices: []string{"zero", "missing", "zero", "barrier", "tombstone"}}
	begin := func() *VertexDeleteTransaction[string, string] {
		t.Helper()
		tx, err := c.BeginStoredVertexDeleteWithoutTombstones(ctx, keys.Vertices)
		if err != nil {
			t.Fatal(err)
		}
		if got := tx.Result().Existed(); !slices.Equal(got, []bool{true, false, false, false, false}) {
			t.Fatalf("floor-free Delete slots = %v", got)
		}
		if got := c.vertexCountLocked(); got != 1 {
			t.Fatalf("applied Delete count = %d, want 1", got)
		}
		return tx
	}
	aborted := begin()
	oldOwner := aborted.StoredAbsence()
	aborted.Abort()
	checkCount(2, 3)
	if c.hasPendingVertexAbsencesLocked() {
		t.Fatal("abort retained an unselected absence")
	}
	if value, found := c.GetVertex("zero"); !found || value != "seed" {
		t.Fatalf("abort did not restore the cold value: %q/%t", value, found)
	}
	tx := begin()
	defer tx.Abort()
	owner := tx.StoredAbsence()
	rejected := errors.New("definite pre-publication rejection")
	publish := func(writer StorageRowWriter[string, string], reject error) error {
		return db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, batch graphstore.Writer) error {
			if err := writer.StoreRows(ctx, rows, snap, batch, gen, keys); err != nil {
				return err
			}
			return reject
		})
	}
	if err := publish(tx, rejected); !errors.Is(err, rejected) {
		t.Fatalf("scoped staged rejection = %v", err)
	}
	tx.Commit()
	checkCount(1, 1)

	oldOwner.StorageVerticesPublished(keys)
	if !owner.registeredLocked() {
		t.Fatal("stale acknowledgement cleared the original pending owner")
	}
	for _, writer := range []StorageRowWriter[string, string]{c, oldOwner} {
		if err := publish(writer, nil); !errors.Is(err, ErrStoredVertexAbsencePending) {
			t.Fatalf("foreign writer %T selected owner rows: %v", writer, err)
		}
	}
	c.mu.Lock()
	before, err := c.appliedVertexPreimagesLocked(ctx, keys.Vertices)
	c.mu.Unlock()
	if err != nil || before["zero"].present || before["barrier"].barrier.HLC != (hlc.Timestamp{}) ||
		before["tombstone"].tombstone != retained {
		t.Fatalf("applied Vertex absence preimages = %+v/%v", before, err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		c.mu.Lock()
		defer c.mu.Unlock()
		candidate := hlc.Timestamp{WallNs: stamp.WallNs + 1}
		peer, err := c.appliedStoredVertexBeforeLocked(view, "missing", candidate, StoredVertexPutWitness[string]{})
		if err != nil || peer.present || peer.ownerWritable {
			t.Fatalf("an accepted absent key became writable by a foreign peer: %+v/%v", peer, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	destination, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{2})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = destination.Close() }()
	target, err := destination.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if err := c.WriteStorageGeneration(ctx, rows, target); err != nil {
		t.Fatal(err)
	}
	if err := target.Publish(ctx, func(_, gen uint64, snap *tarp.Snapshot) error {
		assertStoredVertexAbsence(t, rows, gen, snap, d3, d4, retained)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := publish(owner, rejected); !errors.Is(err, rejected) {
		t.Fatalf("rejected repair = %v", err)
	}
	replacePrimary := func(payload string) {
		t.Helper()
		if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, batch graphstore.Writer) error {
			return rows.PutVertex(batch, gen, "zero", graphstore.Vertex[string]{Value: payload})
		}); err != nil {
			t.Fatal(err)
		}
	}
	replacePrimary("different bytes with the same metadata")
	if err := publish(owner, nil); !errors.Is(err, graphstore.ErrInvalidRow) || !owner.registeredLocked() {
		t.Fatalf("owner accepted an unrelated physical preimage: %v", err)
	}
	replacePrimary("seed")
	if err := publish(owner, nil); err != nil {
		t.Fatal(err)
	}
	owner.StorageVerticesPublished(keys)
	owner.StorageVerticesPublished(keys)
	checkCount(1, 1)
	if c.hasPendingVertexAbsencesLocked() || c.StorageError() != nil {
		t.Fatalf("successful scoped selection did not release its owner: %v", c.StorageError())
	}
	if err := publish(owner, nil); !errors.Is(err, ErrStoredVertexAbsencePending) {
		t.Fatalf("completed owner could append its rows again: %v", err)
	}
	if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		assertStoredVertexAbsence(t, rows, gen, snap, d3, d4, retained)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if old, found, err := rows.GetVertex(initial.Snapshot, initial.Generation, "zero"); err != nil || !found || old.Value != "seed" {
		t.Fatalf("original pin = %+v/%t/%v", old, found, err)
	}
	if !c.PutEdgeWithExpirationHLC("keep", "created", 1, time.Time{}, stamp) {
		t.Fatal("ordinary Edge Put did not create its endpoint")
	}
	checkCount(2, 2)
	if !c.DeleteEdge("keep", "created") {
		t.Fatal("expected the last Edge to be removed")
	}
	checkCount(2, 2)
	if removed := c.DeleteVertices([]string{"created", "created", "missing"}); removed != 1 {
		t.Fatalf("ordinary duplicate Delete removed %d Vertices, want 1", removed)
	}
	checkCount(1, 1)
}

func assertStoredVertexAbsence(t *testing.T, rows *graphstore.Rows[string, string], gen uint64, snap *tarp.Snapshot,
	d3, d4 graphstore.FloorKey[string], retained graphstore.Floor,
) {
	t.Helper()
	if _, found, err := rows.GetVertex(snap, gen, "zero"); err != nil || found {
		t.Fatalf("primary was not removed: %t/%v", found, err)
	}
	if _, found, err := rows.GetVertexMetadata(snap, gen, "zero"); err != nil || found {
		t.Fatalf("metadata was not removed: %t/%v", found, err)
	}
	if _, found, err := rows.GetFloor(snap, gen, d3); err != nil || found {
		t.Fatalf("D3 was not removed: %t/%v", found, err)
	}
	if got, found, err := rows.GetFloor(snap, gen, d4); err != nil || !found || got != retained {
		t.Fatalf("D4 changed: %+v/%t/%v", got, found, err)
	}
	if got, found, err := rows.GetVertex(snap, gen, "keep"); err != nil || !found || got.Value != "cold" {
		t.Fatalf("disjoint cold row changed: %+v/%t/%v", got, found, err)
	}
}

func TestOverlappingVertexBarrierRequiresExactEarlierPutBytes(t *testing.T) {
	ctx := t.Context()
	node := hlc.NodeID{1}
	db, err := graphstore.Open(ctx, t.TempDir(), node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	const key = "finite"
	at := time.Now().UTC()
	original := graphstore.Vertex[string]{Value: "committed", HLC: hlc.Timestamp{WallNs: 1, NodeID: node}, Expiration: at.Add(time.Hour)}
	earlier := graphstore.Vertex[string]{Value: "accepted", HLC: hlc.Timestamp{WallNs: 2, NodeID: node}, Expiration: at.Add(2 * time.Hour)}
	barrier := graphstore.Floor{HLC: hlc.Timestamp{WallNs: 3, NodeID: node}}
	writePrimary := func(vertex graphstore.Vertex[string]) {
		t.Helper()
		if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
			return rows.PutVertex(w, gen, key, vertex)
		}); err != nil {
			t.Fatal(err)
		}
	}
	writePrimary(original)
	graph := NewGraphCacheWithStaging[string, string](0)
	graph.applicationClock = func() time.Time { return at }
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return graph.RestoreGraphOnlyStorageForServing(ctx, rows, view)
	}); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	items := []VertexItem[string, string]{{Key: key, Value: earlier.Value, Expiration: earlier.Expiration}}
	outcomes, _, earlierOwner, err := graph.TryApplyOwnedPeerVertexPuts(ctx, items, earlier.HLC, func(a, b string) bool { return a == b })
	if err != nil || len(outcomes) != 1 || outcomes[0] != PutOutcomeAppliedAndLive || earlierOwner == nil {
		t.Fatalf("earlier owned Put = %v/%v", outcomes, err)
	}
	witness := StoredVertexPutWitness[string]{Stamp: earlier.HLC, Expiration: earlier.Expiration, Matches: func(value string) bool {
		return value == earlier.Value
	}}
	lineage := earlierOwner.Lineage()
	for _, invalid := range []struct {
		stamp   hlc.Timestamp
		lineage uint64
		witness StoredVertexPutWitness[string]
	}{
		{earlier.HLC, lineage, witness},
		{barrier.HLC, lineage + 1, witness},
		{barrier.HLC, lineage, StoredVertexPutWitness[string]{}},
	} {
		owner, err := graph.ApplyOwnedPeerVertexBarrierOverLivePut(ctx, key, invalid.stamp, invalid.lineage, invalid.witness)
		if owner != nil || !errors.Is(err, ErrStoredVertexPutPreimage) {
			t.Fatalf("unproved overlap acquired ownership: %v/%v", owner, err)
		}
		if got, found, err := graph.ReadVertex(key); err != nil || !found || got != earlier.Value || graph.VertexCount() != 1 {
			t.Fatalf("preapply refusal changed the earlier Put: %q/%t/%v", got, found, err)
		}
	}
	owner, err := graph.ApplyOwnedPeerVertexBarrierOverLivePut(ctx, key, barrier.HLC, lineage, witness)
	if err != nil || owner == nil {
		t.Fatalf("overlapping barrier owner = %v/%v", owner, err)
	}
	scope := StorageKeys[string]{Vertices: []string{key}}
	try := func(want error) {
		t.Helper()
		var batch tarp.WriteBatch
		err := db.WithReadView(func(view *graphstore.ReadView) error {
			return owner.StoreTerminalRows(ctx, view, rows, &batch, scope, barrier)
		})
		if !errors.Is(err, want) || want != nil && batch.Len() != 0 {
			t.Fatalf("owned selection with expected error %v = %v, staged rows=%d", want, err, batch.Len())
		}
	}
	try(nil) // The earlier owner is still pending.
	forged := earlier
	forged.Value = "different bytes with the same stamp and deadline"
	writePrimary(forged)
	try(graphstore.ErrInvalidRow)
	shifted := earlier
	shifted.Expiration = shifted.Expiration.Add(time.Nanosecond)
	writePrimary(shifted)
	try(graphstore.ErrInvalidRow)
	writePrimary(earlier)
	try(nil) // The earlier owner's exact row is now selected.
	if _, found, err := graph.ReadVertex(key); err != nil || found || graph.VertexCount() != 0 {
		t.Fatalf("stage probes changed the applied absence: %t/%v count=%d", found, err, graph.VertexCount())
	}
}
