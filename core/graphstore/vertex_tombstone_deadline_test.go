package graphstore

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestVertexTombstoneDeadlinesBuildPublishAndReclaim(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	node := hlc.NodeID{1}
	db, err := Open(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	a := FloorKey[string]{Kind: VertexTombstone, Key: "a\x00"}
	b := FloorKey[string]{Kind: VertexTombstone, Key: "b"}
	first := time.Unix(-1, 100).UTC()
	second := time.Unix(0, 100).UTC()
	last := second.Add(time.Second)
	stamp := hlc.Timestamp{WallNs: 1, NodeID: node}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		return errors.Join(
			rows.PutFloor(w, gen, a, Floor{HLC: stamp, Expiration: first}),
			rows.PutFloor(w, gen, b, Floor{HLC: stamp, Expiration: second}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	legacy, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Close()
	if err := db.EnsureVertexTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	assertOldest := func(view *ReadView, want time.Time, marked bool) {
		t.Helper()
		oldest, ready, err := view.Rows().OldestVertexTombstoneDeadline(ctx)
		if err != nil || ready != marked || !oldest.Equal(want) {
			t.Fatalf("oldest = %v/%t/%v, want %v/%t", oldest, ready, err, want, marked)
		}
	}
	assertCurrent := func(want time.Time) {
		t.Helper()
		if err := db.WithReadView(func(view *ReadView) error {
			assertOldest(view, want, true)
			return verifyVertexDeadlines(ctx, view.Snapshot, view.Generation, false)
		}); err != nil {
			t.Fatal(err)
		}
	}
	assertOldest(legacy, time.Time{}, false)
	if floor, certified, err := rows.CertifiedVertexTombstone(ctx, legacy.Rows(), a.Key); err != nil || certified || floor != (Floor{}) {
		t.Fatalf("unmarked cut certified a physical floor: %+v/%t/%v", floor, certified, err)
	}
	pinned, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer pinned.Close()
	if pinned.Revision != legacy.Revision {
		t.Fatalf("index build advanced revision %d to %d", legacy.Revision, pinned.Revision)
	}
	assertOldest(pinned, first, true)
	cursor := ExpiryCursor{generation: pinned.Generation, family: slices.Index(expiryFamilies[:], byte(VertexTombstone))}
	plan, err := rows.DiscoverExpiryChunk(ctx, db, first, cursor)
	if err != nil || plan.scanned != 1 || len(plan.rows) != 1 {
		t.Fatalf("deadline candidate = %d/%d/%v", plan.scanned, len(plan.rows), err)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		// Only the final primary postimage installs a deadline row.
		return errors.Join(
			rows.PutFloor(w, gen, a, Floor{HLC: stamp, Expiration: first.Add(time.Nanosecond)}),
			rows.DeleteFloor(w, gen, a),
			rows.PutFloor(w, gen, a, Floor{HLC: stamp, Expiration: last}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	assertOldest(pinned, first, true)
	if floor, certified, err := rows.CertifiedVertexTombstone(ctx, pinned.Rows(), a.Key); err != nil || !certified || floor.HLC != stamp || !floor.Expiration.Equal(first) {
		t.Fatalf("old active cut changed its exact floor after renewal: %+v/%t/%v", floor, certified, err)
	}
	assertCurrent(second)
	if _, effects, err := rows.ReclaimExpiredChunk(ctx, db, second, plan); err != nil || len(effects.Floors) != 0 {
		t.Fatalf("stale candidate reclaimed a renewed row: %v/%v", effects.Floors, err)
	}
	if plan, err := rows.DiscoverExpiryChunk(ctx, db, first, cursor); err != nil || plan.Pending() || plan.scanned != 0 {
		t.Fatalf("no-due discovery = %d/%t/%v", plan.scanned, plan.Pending(), err)
	}
	if err := rows.ReclaimExpired(ctx, db, second); err != nil {
		t.Fatal(err)
	}
	assertCurrent(last)
	if err := errors.Join(legacy.Close(), pinned.Close(), db.Close()); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenExisting(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	db = reopened
	assertCurrent(last)

	oldGeneration, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer oldGeneration.Close()
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if err := target.Apply(func(gen uint64, w Writer) error {
		return rows.PutFloor(w, gen, b, Floor{HLC: stamp, Expiration: second})
	}); err != nil {
		t.Fatal(err)
	}
	if err := target.BuildVertexTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	if err := target.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	assertOldest(oldGeneration, last, true)
	assertCurrent(second)
}

func TestVertexTombstoneDeadlinesRejectCorruptGenerationOrReopen(t *testing.T) {
	ctx := t.Context()
	for _, mode := range []string{"missing", "orphan", "wrong-expiration", "bad-marker"} {
		t.Run(mode, func(t *testing.T) {
			node, dir := hlc.NodeID{1}, t.TempDir()
			db, err := Open(ctx, dir, node)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
			if err != nil {
				t.Fatal(err)
			}
			key := FloorKey[string]{Kind: VertexTombstone, Key: "d4"}
			floor := Floor{HLC: hlc.Timestamp{WallNs: 1, NodeID: node}, Expiration: time.Unix(5, 0)}
			write := func(gen uint64, w Writer) error { return rows.PutFloor(w, gen, key, floor) }
			corrupt := func(gen uint64, w Writer) error {
				primary, err := rows.floorKey(gen, key)
				if err != nil {
					return err
				}
				switch mode {
				case "missing":
					w.Delete(vertexDeadlineKey(gen, primary, floor.Expiration))
				case "orphan":
					w.Delete(primary)
				case "wrong-expiration":
					w.Put(vertexDeadlineKey(gen, primary, floor.Expiration.Add(time.Second)), nil)
				case "bad-marker":
					w.Put(vertexDeadlinePrefix(gen, rowcodec.VertexTombstoneDeadlineFamily), []byte("not the certified layout"))
				}
				return nil
			}
			target, err := db.BeginGeneration()
			if err != nil {
				t.Fatal(err)
			}
			defer target.Abort()
			if err := target.Apply(write); err != nil {
				t.Fatal(err)
			}
			if err := target.BuildVertexTombstoneDeadlines(ctx); err != nil {
				t.Fatal(err)
			}
			if err := target.InspectBase(ctx, func(active *ReadView, hidden GenerationRows) error {
				if _, certified, err := rows.CertifiedVertexTombstone(ctx, active.Rows(), key.Key); err != nil || certified {
					t.Fatalf("hidden build certified the unmarked active cut: %t/%v", certified, err)
				}
				got, certified, err := rows.CertifiedVertexTombstone(ctx, hidden, key.Key)
				if err != nil || !certified || got.HLC != floor.HLC || !got.Expiration.Equal(floor.Expiration) {
					t.Fatalf("hidden exact floor = %+v/%t/%v", got, certified, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := target.Apply(corrupt); err != nil {
				t.Fatal(err)
			}
			if mode == "missing" {
				if err := target.InspectBase(ctx, func(_ *ReadView, hidden GenerationRows) error {
					if _, certified, err := rows.CertifiedVertexTombstone(ctx, hidden, key.Key); !errors.Is(err, ErrInvalidRow) || !certified {
						t.Fatalf("point lookup accepted a missing companion: %t/%v", certified, err)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := target.Publish(ctx, nil); !errors.Is(err, ErrInvalidRow) || db.CommittedRevision() != 0 {
				t.Fatalf("corrupt selector = %v at revision %d", err, db.CommittedRevision())
			}
			target.Abort()
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error { return write(gen, w) }); err != nil {
				t.Fatal(err)
			}
			if err := db.EnsureVertexTombstoneDeadlines(ctx); err != nil {
				t.Fatal(err)
			}
			// Inject bad native rows below the GraphStore writer contract.
			var batch tarp.WriteBatch
			if err := corrupt(db.head.active, &batch); err != nil {
				t.Fatal(err)
			}
			if err := db.raw.Apply(&batch); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			if reopened, err := OpenExisting(ctx, dir, node); !errors.Is(err, ErrInvalidRow) {
				if reopened != nil {
					_ = reopened.Close()
				}
				t.Fatalf("corrupt reopen = %v", err)
			}
		})
	}
}

func TestVertexTombstoneDeadlinesTrackSpilledUpdates(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if err := target.BuildVertexTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	if err := target.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	const cardinality = 8000
	floor := Floor{HLC: hlc.Timestamp{WallNs: 1, NodeID: db.NodeID()}, Expiration: time.Unix(0, 1)}
	var preparations int
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		preparations++
		// Force the ordinary input-count gate, then spill the distinct D4
		// edit set beyond the rowrun's 4,096-entry memory threshold.
		filler := append(ServicePrefix(gen), 250)
		for range tarp.MaxWriteBatchEntries {
			w.Delete(filler)
		}
		for i := range cardinality {
			key := FloorKey[string]{Kind: VertexTombstone, Key: fmt.Sprintf("%06d", i)}
			if err := rows.PutFloor(w, gen, key, floor); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if preparations < 2 {
		t.Fatal("update did not coalesce and spill")
	}
	if err := db.WithReadView(func(view *ReadView) error {
		prefix := vertexDeadlinePrefix(view.Generation, rowcodec.VertexTombstoneDeadlineFamily)
		var counted int
		for _, err := range view.Snapshot.KeysPrefix(ctx, prefix) {
			if err != nil {
				return err
			}
			counted++
		}
		if counted != cardinality+1 {
			t.Fatalf("deadline family contains %d rows, want %d", counted, cardinality+1)
		}
		return verifyVertexDeadlines(ctx, view.Snapshot, view.Generation, false)
	}); err != nil {
		t.Fatal(err)
	}
}

func TestVertexTombstoneDeadlinesAllowActiveBuildRetryAndRejectPartialSelection(t *testing.T) {
	ctx := t.Context()
	dir, node := t.TempDir(), hlc.NodeID{1}
	db, err := Open(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	key := FloorKey[string]{Kind: VertexTombstone, Key: "d4"}
	floor := Floor{HLC: hlc.Timestamp{WallNs: 1, NodeID: node}, Expiration: time.Unix(5, 0)}
	write := func(gen uint64, w Writer) error { return rows.PutFloor(w, gen, key, floor) }
	stale := func(gen uint64) ([]byte, error) {
		primary, err := rows.floorKey(gen, key)
		if err != nil {
			return nil, err
		}
		return vertexDeadlineKey(gen, primary, floor.Expiration.Add(-time.Second)), nil
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error { return write(gen, w) }); err != nil {
		t.Fatal(err)
	}
	var interrupted tarp.WriteBatch
	staleActive, err := stale(db.head.active)
	if err != nil {
		t.Fatal(err)
	}
	interrupted.Put(staleActive, nil)
	if err := db.raw.Apply(&interrupted); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenExisting(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	db = reopened
	if err := db.EnsureVertexTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *ReadView) error {
		if _, err := view.Snapshot.Get(staleActive); !errors.Is(err, tarp.ErrNotFound) {
			t.Fatalf("interrupted index row survived rebuild: %v", err)
		}
		return verifyVertexDeadlines(ctx, view.Snapshot, view.Generation, false)
	}); err != nil {
		t.Fatal(err)
	}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if err := target.Apply(func(gen uint64, w Writer) error {
		if err := write(gen, w); err != nil {
			return err
		}
		staleHidden, err := stale(gen)
		if err != nil {
			return err
		}
		w.Put(staleHidden, nil)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := target.Publish(ctx, nil); !errors.Is(err, ErrInvalidRow) {
		t.Fatalf("partial hidden selection = %v", err)
	}
	if err := target.BuildVertexTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	if err := target.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
}

func TestVertexTombstoneDeadlinesSkipUnmarkedRowsDuringPhysicalReplacement(t *testing.T) {
	ctx := t.Context()
	node := hlc.NodeID{1}
	db, err := Open(ctx, t.TempDir(), node)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	key := FloorKey[string]{Kind: VertexTombstone, Key: "d4"}
	floor := Floor{HLC: hlc.Timestamp{WallNs: 1, NodeID: node}, Expiration: time.Unix(5, 0)}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		return rows.PutFloor(w, gen, key, floor)
	}); err != nil {
		t.Fatal(err)
	}
	primary, err := rows.floorKey(db.head.active, key)
	if err != nil {
		t.Fatal(err)
	}
	stale := vertexDeadlineKey(db.head.active, primary, floor.Expiration.Add(-time.Second))
	if err := db.raw.Put(stale, nil); err != nil {
		t.Fatal(err)
	}
	pinned, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer pinned.Close()
	plan := newRowUpdate(ctx, pinned.Generation, db.planDir)
	defer plan.sorter.Close()
	plan.Put(append(ServicePrefix(pinned.Generation), 250), []byte("owned service row"))
	if err := plan.sorter.Seal(); err != nil {
		t.Fatal(err)
	}
	err = func() error {
		db.mu.Lock()
		defer db.mu.Unlock()
		next := db.head
		if err := next.advance(); err != nil {
			return err
		}
		return db.replaceRows(ctx, pinned.Snapshot, &plan, next)
	}()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pinned.Snapshot.Get(stale); err != nil {
		t.Fatalf("old pin lost its physical rows: %v", err)
	}
	if err := db.WithReadView(func(view *ReadView) error {
		if view.Generation == pinned.Generation {
			t.Fatal("physical generation was not replaced")
		}
		projected := vertexDeadlinePrefix(view.Generation, rowcodec.VertexTombstoneDeadlineFamily)
		for row, err := range view.Snapshot.KeysPrefix(ctx, projected) {
			t.Fatalf("uncertified projection row copied to replacement: %x/%v", row, err)
		}
		got, found, err := rows.GetFloor(view.Snapshot, view.Generation, key)
		if err != nil || !found || got.HLC != floor.HLC || !got.Expiration.Equal(floor.Expiration) {
			t.Fatalf("primary D4 after replacement = %v/%t/%v", got, found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
