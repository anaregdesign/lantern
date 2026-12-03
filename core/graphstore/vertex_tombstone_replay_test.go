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
	replay, err := rows.BeginVertexTombstoneReplay(ctx, db, witness)
	if err != nil {
		t.Fatal(err)
	}
	defer replay.Close()
	if err := errors.Join(replay.Put(ctx, "a", Floor{}), replay.Put(ctx, "c", c)); err != nil {
		t.Fatal(err)
	}
	if got, err := replay.Get(ctx, "a"); err != nil || got != (Floor{}) {
		t.Fatalf("scratch did not clear a committed floor: %+v/%v", got, err)
	}
	if got, err := replay.Oldest(ctx); err != nil || !got.Equal(b.Expiration) {
		t.Fatalf("scratch oldest = %v/%v, want %v", got, err, b.Expiration)
	}
	check := func() {
		t.Helper()
		var keys []string
		if err := replay.Visit(ctx, func(key string, _ Floor) error { keys = append(keys, key); return nil }); err != nil || !slices.Equal(keys, []string{"b", "c"}) {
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
	if got, err := replay.Get(ctx, "b"); !errors.Is(err, ErrGenerationClosed) || got != (Floor{}) {
		t.Fatalf("retired scratch was readable: %+v/%v", got, err)
	}
	if err := db.Reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.raw.Get(generationMarker(replay.id)); !errors.Is(err, tarp.ErrNotFound) {
		t.Fatalf("retired scratch was not reclaimed: %v", err)
	}

	abandoned, err := rows.BeginVertexTombstoneReplay(ctx, db, witness)
	if err != nil {
		t.Fatal(err)
	}
	if err := abandoned.Put(ctx, "a", Floor{}); err != nil {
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
