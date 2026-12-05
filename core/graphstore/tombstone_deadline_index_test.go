package graphstore

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestTombstoneDeadlineDiscoveryAdmitsBothEncodedKeys(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Unix(1000, 0).UTC()
	first := FloorKey[string]{Kind: VertexTombstone, Key: "a"}
	second := FloorKey[string]{Kind: VertexTombstone, Key: strings.Repeat("z", 768<<10)}
	floor := Floor{HLC: hlc.Timestamp{WallNs: 1}, Expiration: at}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		return errors.Join(rows.PutFloor(w, gen, first, floor), rows.PutFloor(w, gen, second, floor))
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureVertexTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	gen := db.head.active
	cursor := ExpiryCursor{generation: gen, family: slices.Index(expiryFamilies[:], byte(VertexTombstone))}
	index := tombstoneDeadlineIndexes[vertexDeadlineIndex]
	firstPrimary, err := rows.floorKey(gen, first)
	if err != nil {
		t.Fatal(err)
	}
	secondPrimary, err := rows.floorKey(gen, second)
	if err != nil {
		t.Fatal(err)
	}
	firstDeadline, secondDeadline := index.key(gen, firstPrimary, at), index.key(gen, secondPrimary, at)
	firstCost := len(firstDeadline) + len(firstPrimary) + rowcodec.MetadataSize
	if firstCost+len(secondDeadline)+rowcodec.MetadataSize > expiryChunkBytes || len(secondPrimary)+len(secondDeadline) <= expiryChunkBytes {
		t.Fatal("fixture must fit the projected key alone but not both encoded keys")
	}
	// An unread companion may be invalid; it must not affect the current page.
	if err := db.raw.Put(secondDeadline, []byte{1}); err != nil {
		t.Fatal(err)
	}
	before := db.CommittedRevision()
	plan, err := rows.DiscoverExpiryChunk(ctx, db, at, cursor)
	if err != nil || plan.scanned != 1 || len(plan.rows) != 1 || !bytes.Equal(plan.rows[0].Key, firstPrimary) ||
		!bytes.Equal(plan.next.after, firstDeadline) || plan.Next().after != nil || db.CommittedRevision() != before {
		t.Fatalf("discovery read past its admitted projection: scanned=%d candidates=%d err=%v", plan.scanned, len(plan.rows), err)
	}
	next, effects, err := rows.ReclaimExpiredChunk(ctx, db, at, plan)
	if err != nil || len(effects.Floors) != 1 || effects.Floors[0].Key != first {
		t.Fatalf("first deadline page: %d effects, %v", len(effects.Floors), err)
	}
	before = db.CommittedRevision()
	if plan, err := rows.DiscoverExpiryChunk(ctx, db, at, next); !errors.Is(err, ErrInvalidRow) || plan.Pending() ||
		!bytes.Equal(plan.Next().after, firstDeadline) || db.CommittedRevision() != before {
		t.Fatalf("unverified first companion moved the cursor or cut: candidates=%d err=%v", len(plan.rows), err)
	}
	if err := db.raw.Put(secondDeadline, nil); err != nil {
		t.Fatal(err)
	}
	plan, err = rows.DiscoverExpiryChunk(ctx, db, at, next)
	if err != nil || plan.scanned != 1 || len(plan.rows) != 1 || !bytes.Equal(plan.next.after, secondDeadline) {
		t.Fatalf("legal oversized deadline did not make progress: scanned=%d candidates=%d err=%v", plan.scanned, len(plan.rows), err)
	}
	_, effects, err = rows.ReclaimExpiredChunk(ctx, db, at, plan)
	if err != nil || len(effects.Floors) != 1 || effects.Floors[0].Key != second || effects.Floors[0].Floor != floor {
		t.Fatalf("resumed deadline page: %d effects, %v", len(effects.Floors), err)
	}
}

func TestContributionTombstoneDeadlineDiscoveryChecksWriterPreimage(t *testing.T) {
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
	at := time.Unix(-10, 10).UTC()
	id := FloorKey[string]{Kind: ContributionTombstone, Tail: "z\x00", Head: "head\x00", ContribID: [24]byte{1}}
	initial := Floor{HLC: hlc.Timestamp{WallNs: 1}, Expiration: at}
	const future = 2 * expiryChunkRows
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		for n := range future {
			key := FloorKey[string]{Kind: ContributionTombstone, Tail: "future", Head: fmt.Sprint(n), ContribID: [24]byte{1}}
			if err := rows.PutFloor(w, gen, key, Floor{HLC: initial.HLC, Expiration: at.Add(time.Hour)}); err != nil {
				return err
			}
		}
		return rows.PutFloor(w, gen, id, initial)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	pinned, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pinned.Close() }()
	cursor := ExpiryCursor{generation: pinned.Generation, family: slices.Index(expiryFamilies[:], byte(ContributionTombstone))}
	index := tombstoneDeadlineIndexes[contributionDeadlineIndex]
	revisionAt := func(view *ReadView, want uint64) {
		t.Helper()
		if got, err := index.revision(ctx, view.Snapshot, view.Generation); got != want || err != nil {
			t.Fatalf("Contribution revision=%d, want %d: %v", got, want, err)
		}
	}
	witness, err := pinned.ContributionTombstoneWitness(ctx)
	if err != nil || !witness.Certified() {
		t.Fatalf("seed witness=%+v: %v", witness, err)
	}
	revisionAt(pinned, 1)
	plan, err := rows.DiscoverExpiryChunk(ctx, db, at, cursor)
	if err != nil || plan.scanned != 1 || len(plan.rows) != 1 {
		t.Fatalf("indexed discovery visited %d rows and retained %d candidates: %v", plan.scanned, len(plan.rows), err)
	}
	rejected := errors.New("publication stopped")
	updated := initial
	updated.HLC.WallNs++
	write := func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		return rows.PutFloor(w, gen, id, updated)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w Writer) error {
		return errors.Join(write(gen, snap, w), rejected)
	}); !errors.Is(err, rejected) {
		t.Fatalf("rejected update returned %v", err)
	}
	if err := db.WithReadView(func(view *ReadView) error {
		revisionAt(view, 1)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateRows(ctx, write); err != nil {
		t.Fatal(err)
	}
	called := false
	if _, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(uint64, *tarp.Snapshot, Writer) error {
		called = true
		return nil
	}, nil, TombstoneWitnesses{Contribution: witness}); !errors.Is(err, ErrInvalidRow) || called {
		t.Fatalf("stale witness reached a writer: called=%t, error=%v", called, err)
	}
	if _, effects, err := rows.ReclaimExpiredChunk(ctx, db, at, plan); err != nil || len(effects.Floors) != 0 {
		t.Fatalf("an older HLC plan removed a replacement: %+v/%v", effects.Floors, err)
	}
	if err := db.WithReadView(func(view *ReadView) error {
		revisionAt(view, 2)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	plan, err = rows.DiscoverExpiryChunk(ctx, db, at, cursor)
	if err != nil || plan.scanned != 1 {
		t.Fatalf("rediscovery visited %d: %v", plan.scanned, err)
	}
	if _, effects, err := rows.ReclaimExpiredChunk(ctx, db, at, plan); err != nil || len(effects.Floors) != 1 ||
		effects.Floors[0].Key != id || effects.Floors[0].Floor.HLC != updated.HLC || !effects.Floors[0].Floor.Expiration.Equal(at) {
		t.Fatalf("exact Contribution effect=%+v/%v", effects.Floors, err)
	}
	if plan, err := rows.DiscoverExpiryChunk(ctx, db, at, cursor); err != nil || plan.scanned != 0 || plan.Pending() || !plan.Next().Done() {
		t.Fatalf("future floors require no candidate visits, got %d/%t/%v", plan.scanned, plan.Pending(), err)
	}
	if err := db.WithReadView(func(view *ReadView) error {
		revisionAt(view, 3)
		return index.verify(ctx, view.Snapshot, view.Generation, true)
	}); err != nil {
		t.Fatal(err)
	}
	revisionAt(pinned, 1)
	if floor, ok, err := rows.GetFloor(pinned.Snapshot, pinned.Generation, id); err != nil || !ok || floor.HLC != initial.HLC || !floor.Expiration.Equal(at) {
		t.Fatalf("old pin lost its exact floor: %+v/%t/%v", floor, ok, err)
	}
}

func TestContributionTombstoneDeadlineBuildAndSelectionRequireExactProjection(t *testing.T) {
	ctx := t.Context()
	node := hlc.NodeID{1}
	dir := t.TempDir()
	db, err := Open(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	key := FloorKey[string]{Kind: ContributionTombstone, Tail: "a", Head: "b", ContribID: [24]byte{1}}
	floor := Floor{HLC: hlc.Timestamp{WallNs: 1}, Expiration: time.Unix(5, 1)}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if err := target.Apply(func(gen uint64, w Writer) error { return rows.PutFloor(w, gen, key, floor) }); err != nil {
		t.Fatal(err)
	}
	if err := target.Publish(ctx, nil); !errors.Is(err, ErrInvalidRow) {
		t.Fatalf("selected uncertified candidate: %v", err)
	}
	if err := target.BuildTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	index := tombstoneDeadlineIndexes[contributionDeadlineIndex]
	if err := target.Apply(func(gen uint64, w Writer) error {
		raw, err := rows.floorKey(gen, key)
		if err != nil {
			return err
		}
		w.Put(index.key(gen, raw, floor.Expiration.Add(time.Nanosecond)), nil)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := target.Publish(ctx, nil); !errors.Is(err, ErrInvalidRow) || db.CommittedRevision() != 0 {
		t.Fatalf("orphan Contribution deadline changed selection: rev=%d, err=%v", db.CommittedRevision(), err)
	}
	if err := target.Apply(func(gen uint64, w Writer) error {
		raw, err := rows.floorKey(gen, key)
		if err != nil {
			return err
		}
		w.Delete(index.key(gen, raw, floor.Expiration.Add(time.Nanosecond)))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := target.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenExisting(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	raw, err := rows.floorKey(reopened.head.active, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := reopened.raw.Delete(index.key(reopened.head.active, raw, floor.Expiration)); err != nil {
		t.Fatal(err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
	if invalid, err := OpenExisting(ctx, dir, node); !errors.Is(err, ErrInvalidRow) {
		if invalid != nil {
			_ = invalid.Close()
		}
		t.Fatalf("reopened a marked cut with a missing deadline: %v", err)
	}
}

func TestContributionTombstoneDeadlinesCoPublishLargeEdit(t *testing.T) {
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
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	const count = 4097
	floor := Floor{HLC: hlc.Timestamp{WallNs: 1}, Expiration: time.Unix(1, 0)}
	var calls int
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer Writer) error {
		calls++
		filler := append(ServicePrefix(gen), 250)
		for range tarp.MaxWriteBatchEntries {
			writer.Delete(filler)
		}
		for i := range count {
			key := FloorKey[string]{Kind: ContributionTombstone, Tail: "tail", Head: "head"}
			binary.BigEndian.PutUint64(key.ContribID[:8], uint64(i+1))
			if err := rows.PutFloor(writer, gen, key, floor); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if calls < 2 || db.CommittedRevision() != 1 {
		t.Fatalf("expected a single spilled publication: calls=%d, rev=%d", calls, db.CommittedRevision())
	}
	index := tombstoneDeadlineIndexes[contributionDeadlineIndex]
	if err := db.WithReadView(func(view *ReadView) error {
		if revision, err := index.revision(ctx, view.Snapshot, view.Generation); revision != 2 || err != nil {
			t.Fatalf("index commitment %d/%v, want revision 2", revision, err)
		}
		return verifyTombstoneDeadlines(ctx, view.Snapshot, view.Generation, true)
	}); err != nil {
		t.Fatal(err)
	}
}
