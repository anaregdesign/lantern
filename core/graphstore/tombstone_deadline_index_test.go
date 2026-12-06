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

func requireTombstoneDeadlineKey(t *testing.T, id int, gen uint64, primary []byte, deadline time.Time) []byte {
	t.Helper()
	key, err := tombstoneDeadlineIndexes[id].key(gen, primary, deadline)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func TestEdgeTombstoneDeadlineIdentityValidatesWithoutDecoding(t *testing.T) {
	const gen = 1
	index := tombstoneDeadlineIndexes[edgeDeadlineIndex]
	header, err := rowcodec.NewHeader(gen, byte(index.kind))
	if err != nil {
		t.Fatal(err)
	}
	primary, err := rowcodec.EncodeEdgeKey(rowcodec.EdgeTuple{
		Header: header,
		Tail:   "tail\x00" + strings.Repeat("a", 1<<19),
		Head:   "head\x00" + strings.Repeat("b", 1<<19),
	})
	if err != nil {
		t.Fatal(err)
	}
	if allocs := testing.AllocsPerRun(3, func() { err = index.checkIdentity(primary) }); err != nil || allocs != 0 {
		t.Fatalf("wide escaped Edge identity allocated %g times: %v", allocs, err)
	}

	for _, tt := range []struct {
		name string
		key  []byte
	}{
		{"short header", deadlineRowPrefix(gen, byte(index.kind))[:9]},
		{"missing head", rowcodec.AppendKeyString(rowcodec.AppendHeader(nil, header), "tail")},
		{"invalid escape", append(rowcodec.AppendKeyString(rowcodec.AppendHeader(nil, header), "tail"), 0, 1, 0, 0)},
		{"truncated terminator", primary[:len(primary)-1]},
		{"trailing data", append(bytes.Clone(primary), 0)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := index.checkIdentity(tt.key); err == nil {
				t.Fatal("accepted malformed Edge D4 identity")
			}
		})
	}
}

func TestVertexAndContributionTombstoneDeadlineIdentitiesValidateWithoutDecoding(t *testing.T) {
	const gen = 1
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	wide := "key\x00" + strings.Repeat("a", 1<<19)
	id := [24]byte{23: 1}
	suffix := string(append([]byte{rowcodec.ExplicitSource}, id[:]...))
	endpoints := "tail\x00\x00head\x00\x00"
	type badBody struct{ name, body string }
	for _, tc := range []struct {
		index int
		wide  FloorKey[string]
		valid string
		bad   []badBody
	}{
		{
			index: vertexDeadlineIndex,
			wide:  FloorKey[string]{Kind: VertexTombstone, Key: wide},
			valid: "\x00\x00",
			bad: []badBody{
				{"invalid escape", "key\x00\x01\x00\x00"},
				{"truncated terminator", "key\x00"},
				{"extra field", "key\x00\x00\x00\x00"},
			},
		},
		{
			index: contributionDeadlineIndex,
			wide:  FloorKey[string]{Kind: ContributionTombstone, Tail: wide, Head: wide, ContribID: id},
			valid: "\x00\x00\xff\x00\x00" + suffix,
			bad: []badBody{
				{"invalid escape", "tail\x00\x00head\x00\x01\x00\x00" + suffix},
				{"missing endpoint", "tail\x00\x00" + suffix},
				{"scoped identity", endpoints + "\x00\x00\x00\x00\x00\x00\x00\x01" + suffix},
				{"local identity", endpoints + string([]byte{rowcodec.LocalSource}) + suffix[1:]},
				{"zero identity", endpoints + suffix[:1] + strings.Repeat("\x00", 24)},
				{"truncated identity", endpoints + suffix[:len(suffix)-1]},
				{"trailing data", endpoints + suffix + "\x00"},
			},
		},
	} {
		index := tombstoneDeadlineIndexes[tc.index]
		t.Run(index.name(), func(t *testing.T) {
			primary, err := rows.floorKey(gen, tc.wide)
			if err != nil {
				t.Fatal(err)
			}
			if allocs := testing.AllocsPerRun(3, func() { err = index.checkIdentity(primary) }); err != nil || allocs != 0 {
				t.Errorf("wide escaped identity allocated %g times: %v", allocs, err)
			}
			header := deadlineRowPrefix(gen, byte(index.kind))
			if err := index.checkIdentity(append(bytes.Clone(header), tc.valid...)); err != nil {
				t.Errorf("rejected canonical byte fields: %v", err)
			}
			if err := index.checkIdentity(header[:len(header)-1]); err == nil {
				t.Error("accepted short header")
			}
			for _, bad := range tc.bad {
				t.Run(bad.name, func(t *testing.T) {
					if err := index.checkIdentity(append(bytes.Clone(header), bad.body...)); err == nil {
						t.Fatal("accepted malformed D4 identity")
					}
				})
			}
		})
	}
}

func TestTombstoneDeadlineKeyEnforcesRecordEnvelope(t *testing.T) {
	const gen = 1
	const maxPrimaryWidth = maxRecordBytes - stagedInputRecordHeaderBytes - vertexDeadlineTimeBytes
	index := tombstoneDeadlineIndexes[vertexDeadlineIndex]
	deadline := time.Unix(-2, 17).UTC()
	header := deadlineRowPrefix(gen, byte(index.kind))
	if key, err := index.key(gen, header, deadline); key != nil || !errors.Is(err, ErrInvalidRow) {
		t.Fatalf("header without a tuple: key width %d, error %v", len(key), err)
	}
	primary := bytes.Repeat([]byte{'v'}, maxPrimaryWidth+1)
	copy(primary, header)
	if key, err := index.key(gen, primary, deadline); key != nil || !errors.Is(err, tarp.ErrTooLarge) {
		t.Fatalf("one byte beyond the deadline record limit: key width %d, error %v", len(key), err)
	}
	primary = primary[:maxPrimaryWidth]
	primary[len(primary)-2], primary[len(primary)-1] = 0, 0
	key := requireTombstoneDeadlineKey(t, vertexDeadlineIndex, gen, primary, deadline)
	if len(key)+stagedInputRecordHeaderBytes != maxRecordBytes || cap(key) != len(key) {
		t.Fatalf("deadline at the record limit: key width %d, capacity %d", len(key), cap(key))
	}
	prefix := appendDeadlineTime(deadlineRowPrefix(gen, index.family), deadline)
	if !bytes.HasPrefix(key, prefix) || !bytes.Equal(key[len(prefix):], primary[len(header):]) {
		t.Fatal("deadline key changed the encoded time or tuple")
	}
}

func TestTombstoneDeadlineProbesAdmitValueWidths(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	db, err := Open(ctx, dir, hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	floor := Floor{HLC: hlc.Timestamp{WallNs: 1}, Expiration: time.Unix(1000, 0).UTC()}
	barrier := FloorKey[string]{Kind: EdgeBarrier, Tail: "a", Head: "b"}
	vertex := FloorKey[string]{Kind: VertexTombstone, Key: "a"}
	edge := FloorKey[string]{Kind: EdgeTombstone, Tail: "b", Head: "c"}
	contribution := FloorKey[string]{Kind: ContributionTombstone, Tail: "c", Head: "b", ContribID: [24]byte{1}}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		return errors.Join(
			rows.PutFloor(w, gen, barrier, Floor{HLC: floor.HLC}),
			rows.PutFloor(w, gen, vertex, floor),
			rows.PutFloor(w, gen, edge, floor),
			rows.PutFloor(w, gen, contribution, floor),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	physical := func(key FloorKey[string]) []byte {
		t.Helper()
		encoded, err := rows.floorKey(old.Generation, key)
		if err != nil {
			t.Fatal(err)
		}
		return encoded
	}
	index := tombstoneDeadlineIndexes[vertexDeadlineIndex]
	deadline := requireTombstoneDeadlineKey(t, vertexDeadlineIndex, old.Generation, physical(vertex), floor.Expiration)
	oldest := func(v *ReadView) error {
		got, certified, err := v.Rows().OldestVertexTombstoneDeadline(ctx)
		if err == nil && (!certified || !got.Equal(floor.Expiration)) {
			return fmt.Errorf("min deadline = %v/%t, want %v", got, certified, floor.Expiration)
		}
		return err
	}
	pointReads := func() uint64 {
		s := db.raw.Stats().ValueCache
		return s.Hits + s.Misses
	}
	for _, tc := range []struct {
		name  string
		key   []byte
		reads uint64
		probe func(*ReadView) error
	}{
		{"D3 point", physical(barrier), 0, func(v *ReadView) error {
			_, _, err := rows.GetFloor(v.Snapshot, v.Generation, barrier)
			return err
		}},
		{"Vertex D4 point", physical(vertex), 2, func(v *ReadView) error {
			_, _, err := rows.CertifiedVertexTombstone(ctx, v.Rows(), vertex.Key)
			return err
		}},
		{"Edge D4 point", physical(edge), 0, func(v *ReadView) error {
			_, err := rows.ReadEdgeCausalFloors(ctx, v.Rows(), EdgeKey[string]{Tail: edge.Tail, Head: edge.Head})
			return err
		}},
		{"Contribution D4 point", physical(contribution), 0, func(v *ReadView) error {
			_, err := rows.CertifiedContributionTombstone(ctx, v.Rows(), contribution)
			return err
		}},
		{"exact deadline companion", deadline, 3, func(v *ReadView) error {
			_, _, err := rows.CertifiedVertexTombstone(ctx, v.Rows(), vertex.Key)
			return err
		}},
		{"oldest deadline primary", physical(vertex), 2, oldest},
		{"writer preimage", physical(vertex), 0, func(v *ReadView) error {
			var edits tarp.WriteBatch
			_, _, err := index.stage(ctx, v.Snapshot, v.Generation, &edits, physical(vertex), nil, true)
			if err != nil && edits.Len() != 0 {
				return fmt.Errorf("refused writer queued %d edits: %v", edits.Len(), err)
			}
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			valid, err := old.Snapshot.Get(tc.key)
			if err != nil {
				t.Fatal(err)
			}
			if err := db.raw.Put(tc.key, make([]byte, 64<<10)); err != nil {
				t.Fatal(err)
			}
			if err := db.WithReadView(func(view *ReadView) error {
				before := pointReads()
				err := tc.probe(view)
				if got := pointReads() - before; !errors.Is(err, ErrInvalidRow) || got != tc.reads {
					t.Errorf("wrong-width probe returned %v after %d DATA lookups, want invalid row after %d", err, got, tc.reads)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := tc.probe(old); err != nil {
				t.Fatalf("old pin lost its probe: %v", err)
			}
			if err := db.raw.Put(tc.key, valid); err != nil {
				t.Fatal(err)
			}
			if err := db.WithReadView(tc.probe); err != nil {
				t.Fatalf("corrected retry changed the probe: %v", err)
			}
		})
	}
	t.Run("oldest deadline projection", func(t *testing.T) {
		invalid := bytes.Repeat([]byte("not an empty projection"), 3072)
		if err := db.raw.Put(deadline, invalid); err != nil {
			t.Fatal(err)
		}
		// A scan that reads the invalid value before checking width sees
		// the Tarp checksum failure, not the GraphStore shape error.
		restore := corruptDATAValue(t, dir, invalid)
		if err := db.WithReadView(oldest); !errors.Is(err, ErrInvalidRow) {
			t.Fatalf("wrong-width deadline reached DATA: %v", err)
		}
		restore()
		if err := oldest(old); err != nil {
			t.Fatalf("old pin lost its minimum: %v", err)
		}
		if err := db.raw.Put(deadline, nil); err != nil {
			t.Fatal(err)
		}
		if err := db.WithReadView(oldest); err != nil {
			t.Fatalf("corrected retry changed the minimum: %v", err)
		}
	})
}

func TestContributionTombstoneMinimumRejectsInvalidSuccessor(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	db, err := Open(ctx, dir, hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	key := FloorKey[string]{Kind: ContributionTombstone, Tail: "data:tail", Head: "data:head", ContribID: [24]byte{1}}
	floor := Floor{HLC: hlc.Timestamp{WallNs: 1}, Expiration: time.Unix(1000, 0).UTC()}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		return rows.PutFloor(w, gen, key, floor)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	index := tombstoneDeadlineIndexes[contributionDeadlineIndex]
	earlier := floor.Expiration.Add(-time.Second)
	t.Run("key width before DATA", func(t *testing.T) {
		short := appendDeadlineTime(deadlineRowPrefix(old.Generation, index.family), earlier)
		if err := db.raw.Put(short, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := db.raw.Delete(short); err != nil {
				t.Error(err)
			}
		})
		// An attempt to verify DATA for this short key sees Tarp corruption.
		restore := corruptDATAValue(t, dir, short)
		defer restore()
		if err := db.WithReadView(func(view *ReadView) error {
			got, certified, err := rows.OldestContributionTombstoneDeadlineExcluding(ctx, view.Rows(), nil)
			if !errors.Is(err, ErrInvalidRow) || !certified || !got.IsZero() {
				t.Fatalf("short deadline reached DATA or became an exact minimum: %v/%t/%v", got, certified, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("masked companion mismatch", func(t *testing.T) {
		primary, err := rows.floorKey(old.Generation, key)
		if err != nil {
			t.Fatal(err)
		}
		mismatched := requireTombstoneDeadlineKey(t, contributionDeadlineIndex, old.Generation, primary, earlier)
		if err := db.raw.Put(mismatched, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := db.raw.Delete(mismatched); err != nil {
				t.Error(err)
			}
		})
		if err := db.WithReadView(func(view *ReadView) error {
			called := false
			got, certified, err := rows.OldestContributionTombstoneDeadlineExcluding(ctx, view.Rows(), func(k FloorKey[string]) bool {
				called = true
				return k == key
			})
			if !errors.Is(err, ErrInvalidRow) || !certified || !got.IsZero() || called {
				t.Fatalf("inexact companion was masked or selected: %v/%t/%v, called=%t", got, certified, err, called)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
	checkMinimum := func(view *ReadView) error {
		got, certified, err := rows.OldestContributionTombstoneDeadlineExcluding(ctx, view.Rows(), nil)
		if err != nil || !certified || !got.Equal(floor.Expiration) {
			t.Fatalf("expected the prior exact minimum: %v/%t/%v", got, certified, err)
		}
		return nil
	}
	if err := errors.Join(checkMinimum(old), db.WithReadView(checkMinimum)); err != nil {
		t.Fatal(err)
	}
}

func TestTombstoneDeadlineDiscoveryAdmitsBothEncodedKeys(t *testing.T) {
	t.Run("encoded bytes", func(t *testing.T) {
		testTombstoneDeadlineDiscoveryBudget(t, time.Time{})
	})
	t.Run("elapsed turn", func(t *testing.T) {
		testTombstoneDeadlineDiscoveryBudget(t, time.Unix(1, 0))
	})
}

func testTombstoneDeadlineDiscoveryBudget(t *testing.T, deadline time.Time) {
	t.Helper()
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
	second := FloorKey[string]{Kind: VertexTombstone, Key: "z"}
	if deadline.IsZero() {
		second.Key = strings.Repeat("z", 768<<10)
	}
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
	firstPrimary, err := rows.floorKey(gen, first)
	if err != nil {
		t.Fatal(err)
	}
	secondPrimary, err := rows.floorKey(gen, second)
	if err != nil {
		t.Fatal(err)
	}
	firstDeadline := requireTombstoneDeadlineKey(t, vertexDeadlineIndex, gen, firstPrimary, at)
	secondDeadline := requireTombstoneDeadlineKey(t, vertexDeadlineIndex, gen, secondPrimary, at)
	firstCost := len(firstDeadline) + len(firstPrimary) + rowcodec.MetadataSize
	if firstCost+len(secondDeadline)+rowcodec.MetadataSize > expiryChunkBytes ||
		(firstCost+len(secondDeadline)+len(secondPrimary)+rowcodec.MetadataSize > expiryChunkBytes) != deadline.IsZero() {
		t.Fatal("fixture must hit only the selected budget")
	}
	// An unread companion may be invalid; it must not affect the current page.
	if err := db.raw.Put(secondDeadline, []byte{1}); err != nil {
		t.Fatal(err)
	}
	before := db.CommittedRevision()
	plan, err := rows.DiscoverExpiryChunkUntil(ctx, db, at, cursor, deadline)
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
	if err != nil || plan.scanned != 1 || len(plan.rows) != 1 || !bytes.Equal(plan.rows[0].Key, secondPrimary) ||
		deadline.IsZero() && !bytes.Equal(plan.next.after, secondDeadline) {
		t.Fatalf("retry did not admit the remaining deadline: scanned=%d candidates=%d err=%v", plan.scanned, len(plan.rows), err)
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
	if err := target.Apply(func(gen uint64, w Writer) error {
		raw, err := rows.floorKey(gen, key)
		if err != nil {
			return err
		}
		w.Put(requireTombstoneDeadlineKey(t, contributionDeadlineIndex, gen, raw, floor.Expiration.Add(time.Nanosecond)), nil)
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
		w.Delete(requireTombstoneDeadlineKey(t, contributionDeadlineIndex, gen, raw, floor.Expiration.Add(time.Nanosecond)))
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
	companion := requireTombstoneDeadlineKey(t, contributionDeadlineIndex, reopened.head.active, raw, floor.Expiration)
	if err := reopened.raw.Delete(companion); err != nil {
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
