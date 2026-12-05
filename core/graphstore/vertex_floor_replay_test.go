package graphstore

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestVertexTombstoneReplayOwnsScratchAcrossCandidateRefusal(t *testing.T) {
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
	first := time.Unix(100, 0).UTC()
	a := Floor{HLC: hlc.Timestamp{WallNs: 1, NodeID: node}, Expiration: first}
	b, c := a, a
	b.Expiration, c.Expiration = first.Add(time.Second), first.Add(2*time.Second)
	key := func(value string) FloorKey[string] { return FloorKey[string]{Kind: VertexTombstone, Key: value} }
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		return errors.Join(rows.PutFloor(w, gen, key("a"), a), rows.PutFloor(w, gen, key("b"), b))
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureVertexTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	var witness VertexTombstoneWitness
	var state [32]byte
	if err := db.WithReadView(func(view *ReadView) (err error) {
		witness, err = view.VertexTombstoneWitness(ctx)
		if err != nil {
			return err
		}
		state, err = StateDigest(ctx, view.Generation, view.Snapshot)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	revision := db.CommittedRevision()
	replay, err := rows.BeginVertexFloorReplay(ctx, db, witness, false)
	if err != nil {
		t.Fatal(err)
	}
	defer replay.Close()
	if err := errors.Join(replay.PutTombstone(ctx, "a", Floor{}), replay.PutTombstone(ctx, "c", c)); err != nil {
		t.Fatal(err)
	}
	if got, err := replay.GetTombstone(ctx, "a"); err != nil || got != (Floor{}) {
		t.Fatalf("scratch did not clear a committed floor: %+v/%v", got, err)
	}
	if got, err := replay.OldestTombstone(ctx); err != nil || !got.Equal(b.Expiration) {
		t.Fatalf("scratch oldest = %v/%v, want %v", got, err, b.Expiration)
	}
	mask, err := rows.floorKey(replay.id, key("a"))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.raw.Put(mask, make([]byte, 64<<10)); err != nil {
		t.Fatal(err)
	}
	if got, err := replay.OldestTombstone(ctx); !errors.Is(err, ErrInvalidRow) || !got.IsZero() {
		t.Fatalf("wrong-width mask authorized a replay minimum: %v/%v", got, err)
	}
	if err := db.raw.Put(mask, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := replay.OldestTombstone(ctx); err != nil || !got.Equal(b.Expiration) {
		t.Fatalf("restored empty mask changed the replay minimum: %v/%v", got, err)
	}
	check := func() {
		t.Helper()
		var keys []string
		if err := replay.VisitTombstones(ctx, func(key string, _ Floor) error { keys = append(keys, key); return nil }); err != nil || !slices.Equal(keys, []string{"b", "c"}) {
			t.Fatalf("replayed D4 = %v/%v", keys, err)
		}
		if db.CommittedRevision() != revision {
			t.Fatal("scratch advanced the application revision")
		}
		if err := db.WithReadView(func(view *ReadView) error {
			digest, err := StateDigest(ctx, view.Generation, view.Snapshot)
			if digest != state {
				t.Fatal("scratch changed the selected graph digest")
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	check()
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	denied := errors.New("definite Snapshot refusal")
	if err := target.Publish(ctx, func(uint64, uint64, *tarp.Snapshot) error { return denied }); !errors.Is(err, denied) {
		t.Fatalf("candidate publish = %v", err)
	}
	target.Abort()
	if err := db.Reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	check()
	replay.Close()
	if got, err := replay.GetTombstone(ctx, "b"); !errors.Is(err, ErrGenerationClosed) || got != (Floor{}) {
		t.Fatalf("retired scratch was readable: %+v/%v", got, err)
	}
	if err := db.Reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.raw.Get(generationMarker(replay.id)); !errors.Is(err, tarp.ErrNotFound) {
		t.Fatalf("retired scratch was not reclaimed: %v", err)
	}

	abandoned, err := rows.BeginVertexFloorReplay(ctx, db, witness, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := abandoned.PutTombstone(ctx, "a", Floor{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = OpenExisting(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.raw.Get(generationMarker(abandoned.id)); !errors.Is(err, tarp.ErrNotFound) {
		t.Fatalf("startup kept an abandoned overlay: %v", err)
	}
	if err := db.WithReadView(func(view *ReadView) error {
		floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, key("a"))
		if err != nil || !found || floor != a {
			t.Fatalf("reopen recovered an unpublished clear: %+v/%t/%v", floor, found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestVertexFloorReplayPinsBarrierPreimageAcrossServiceRevision(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	old, newer := hlc.Timestamp{WallNs: 1}, hlc.Timestamp{WallNs: 2}
	writeBarriers := func(stamp hlc.Timestamp) error {
		return db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
			return errors.Join(
				rows.PutFloor(w, gen, FloorKey[string]{Kind: VertexBarrier, Key: "a"}, Floor{HLC: old}),
				rows.PutFloor(w, gen, FloorKey[string]{Kind: VertexBarrier, Key: "b"}, Floor{HLC: stamp}),
			)
		})
	}
	if err := writeBarriers(old); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureVertexTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	var witness VertexTombstoneWitness
	if err := db.WithReadView(func(view *ReadView) (err error) {
		witness, err = view.VertexTombstoneWitness(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	replay, err := rows.BeginVertexFloorReplay(ctx, db, witness, true)
	if err != nil {
		t.Fatal(err)
	}
	defer replay.Close()
	if err := errors.Join(replay.PutBarrier(ctx, "a", hlc.Timestamp{}), replay.PutBarrier(ctx, "c", newer)); err != nil {
		t.Fatal(err)
	}
	if err := db.Update(func(gen uint64, _ *tarp.Snapshot, w *tarp.WriteBatch) error {
		w.Put(append(ServicePrefix(gen), 1), []byte("service-only"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var emitted []string
	if err := replay.VisitBarriers(ctx, func(key string, stamp hlc.Timestamp) error {
		if key == "b" && stamp != old || key == "c" && stamp != newer {
			t.Fatalf("Barrier %q = %v", key, stamp)
		}
		emitted = append(emitted, key)
		return nil
	}); err != nil || !slices.Equal(emitted, []string{"b", "c"}) {
		t.Fatalf("replay across an unrelated publication = %v/%v", emitted, err)
	}
	if err := writeBarriers(newer); err != nil {
		t.Fatal(err)
	}
	if stamp, err := replay.GetBarrier(ctx, "b"); err != nil || stamp != old {
		t.Fatalf("Barrier drift changed the immutable replay preimage: %v/%v", stamp, err)
	}
	if err := replay.VisitBarriers(ctx, func(string, hlc.Timestamp) error {
		t.Fatal("export emitted rows from a changed Barrier preimage")
		return nil
	}); !errors.Is(err, ErrGenerationChanged) {
		t.Fatalf("export accepted Barrier drift: %v", err)
	}
}
