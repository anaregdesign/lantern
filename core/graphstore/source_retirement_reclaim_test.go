package graphstore

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	"github.com/anaregdesign/tarp"
)

func TestReclaimSourceRetirementPagesThroughReopen(t *testing.T) {
	for _, tc := range []struct {
		name  string
		tail  string
		pairs uint64
	}{
		{name: "row bound", tail: "tail", pairs: 2*sourceRetirementPagePairs + 2},
		{name: "byte bound", tail: strings.Repeat("x", 17<<10), pairs: 48},
		{name: "one wide pair", tail: strings.Repeat("x", 600<<10), pairs: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, directory := t.Context(), t.TempDir()
			node := hlc.NodeID{1}
			db, err := Open(ctx, directory, node)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			want := sourceRetirementDebt{
				edge: rowcodec.EdgeTuple{
					Header: rowcodec.Header{Domain: rowcodec.GraphDomain, Generation: 1, Family: rowcodec.EdgeFamily},
					Tail:   tc.tail,
					Head:   "head",
				},
				incarnation: 1, lastOrdinal: tc.pairs, pairs: tc.pairs,
			}
			next := manifest{node: node, active: 2, allocated: 2, revision: 1, sourceRetirement: 1}
			var batch tarp.WriteBatch
			batch.Put(generationMarker(2), nil)
			first, last, bytesPerPair := stageRetiredSourceFixture(t, &batch, &want, node)
			key := putSourceRetirementFixture(t, &batch, 1, want)
			db.mu.Lock()
			err = db.commit(next, &batch)
			db.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			// The fixture writes the descriptor directly. Reopen through
			// normal recovery to publish the verified observation.
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			db, err = OpenExisting(ctx, directory, node)
			if err != nil {
				t.Fatal(err)
			}
			assertSourceRetirementObservation(t, db, want.pairs, want.encodedBytes)
			target, err := db.BeginGeneration()
			if err != nil {
				t.Fatal(err)
			}
			defer target.Abort()
			if err := target.Publish(ctx, nil); err != nil {
				t.Fatal(err)
			}
			assertSourceRetirementObservation(t, db, want.pairs, want.encodedBytes)
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			stopped, cancel := context.WithCancel(ctx)
			cancel()
			if ok, _, err := db.reclaimSourceRetirementPage(stopped); ok || !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled reclaim published = %t, %v", ok, err)
			}
			assertSourceRetirementObservation(t, db, want.pairs, want.encodedBytes)
			if ok, more, err := db.reclaimSourceRetirementPage(ctx); err != nil || !ok || !more {
				t.Fatalf("first retirement page = %t/%t/%v", ok, more, err)
			}
			removed := min(uint64(sourceRetirementPagePairs), max(1, uint64(sourceRetirementPageBytes)/bytesPerPair))
			want.pairs -= removed
			want.encodedBytes -= removed * bytesPerPair
			assertSourceRetirementObservation(t, db, want.pairs, want.encodedBytes)
			if _, err := old.Snapshot.Get(first); err != nil {
				t.Fatalf("retired Source disappeared from the old read cut: %v", err)
			}
			if err := old.Close(); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := OpenExisting(ctx, directory, node)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = reopened.Close() })
			assertSourceRetirementObservation(t, reopened, want.pairs, want.encodedBytes)
			if err := reopened.WithReadView(func(view *ReadView) error {
				debt, err := readSingleSourceRetirementTest(ctx, view.Snapshot, reopened.head)
				if err != nil || debt != want {
					t.Fatalf("partial retirement across reopen = %+v, %v; want %+v", debt, err, want)
				}
				if _, err := view.Snapshot.Get(first); !errors.Is(err, tarp.ErrNotFound) {
					t.Fatalf("removed pair was retained by the new cut: %v", err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := reopened.Reclaim(ctx); err != nil {
				t.Fatal(err)
			}
			if reopened.head.sourceRetirement != 0 {
				t.Fatal("completed retirement still owns the manifest slot")
			}
			assertSourceRetirementObservation(t, reopened, 0, 0)
			for _, removedKey := range [][]byte{last, key, generationMarker(1)} {
				if _, err := reopened.raw.Get(removedKey); !errors.Is(err, tarp.ErrNotFound) {
					t.Fatalf("completed physical retirement retained %x: %v", removedKey, err)
				}
			}
		})
	}
}

func TestReclaimSourceRetirementDefersUnselectedRows(t *testing.T) {
	for _, tc := range []struct {
		name       string
		tail       string
		pairs      uint64
		extraOrder bool
	}{
		{name: "pair limit", tail: "tail", pairs: sourceRetirementPagePairs + 1},
		{name: "byte limit", tail: strings.Repeat("x", 17<<10), pairs: 48},
		{name: "final order row limit", tail: "tail", pairs: sourceRetirementPagePairs, extraOrder: true},
		{name: "final order byte limit", tail: strings.Repeat("x", 17<<10), pairs: 24, extraOrder: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, node := t.Context(), hlc.NodeID{1}
			db, err := Open(ctx, t.TempDir(), node)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			debt := sourceRetirementDebt{
				edge: rowcodec.EdgeTuple{
					Header: rowcodec.Header{Domain: rowcodec.GraphDomain, Generation: 1, Family: rowcodec.EdgeFamily},
					Tail:   tc.tail,
					Head:   "head",
				},
				incarnation: 1, lastOrdinal: tc.pairs, pairs: tc.pairs,
			}
			var batch tarp.WriteBatch
			first, _, bytesPerPair := stageRetiredSourceFixture(t, &batch, &debt, node)
			putSourceRetirementFixture(t, &batch, 1, debt)
			next := db.head
			next.sourceRetirement = 1
			if err := next.advance(); err != nil {
				t.Fatal(err)
			}
			if err := db.commit(next, &batch); err != nil {
				t.Fatal(err)
			}
			removed := min(uint64(sourceRetirementPagePairs), uint64(sourceRetirementPageBytes)/bytesPerPair)
			if tc.extraOrder {
				removed = debt.pairs - 1
			}
			ordinal := removed + 1
			tuple, err := scopedSourceTuple(debt.edge, debt.incarnation, SourceID{Ordinal: ordinal})
			if err != nil {
				t.Fatal(err)
			}
			stamp := hlc.Timestamp{WallNs: int64(ordinal), NodeID: node}
			if tc.extraOrder {
				stamp.Logical++
			}
			badKey, err := tuple.OrderKey(stamp)
			if err != nil {
				t.Fatal(err)
			}
			var corrupt, fix tarp.WriteBatch
			if tc.extraOrder {
				corrupt.Put(badKey, nil)
				fix.Delete(badKey)
			} else {
				corrupt.Delete(badKey)
				fix.Put(badKey, nil)
			}
			if err := db.raw.Apply(&corrupt); err != nil {
				t.Fatal(err)
			}
			pin, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = pin.Close() })

			if applied, more, err := db.reclaimSourceRetirementPage(ctx); !applied || !more || err != nil {
				t.Fatalf("healthy bounded page reached unselected rows: %t/%t/%v", applied, more, err)
			}
			assertSourceRetirementObservation(t, db, debt.pairs-removed, debt.encodedBytes-removed*bytesPerPair)
			if _, err := pin.Snapshot.Get(first); err != nil {
				t.Fatalf("bounded reclaim changed the old cut: %v", err)
			}
			before := db.head
			if applied, _, err := db.reclaimSourceRetirementPage(ctx); applied || !errors.Is(err, ErrInvalidManifest) || db.head != before {
				t.Fatalf("reclaim acknowledged invalid selected rows: %t/%v, manifest changed=%t", applied, err, db.head != before)
			}
			assertSourceRetirementObservation(t, db, debt.pairs-removed, debt.encodedBytes-removed*bytesPerPair)
			if err := db.raw.Apply(&fix); err != nil {
				t.Fatal(err)
			}
			if err := db.Reclaim(ctx); err != nil {
				t.Fatal(err)
			}
			assertSourceRetirementObservation(t, db, 0, 0)
		})
	}
}

func stageRetiredSourceFixture(t *testing.T, batch *tarp.WriteBatch, debt *sourceRetirementDebt, node hlc.NodeID) (first, last []byte, bytesPerPair uint64) {
	t.Helper()
	for ordinal := uint64(1); ordinal <= debt.pairs; ordinal++ {
		tuple, err := scopedSourceTuple(debt.edge, debt.incarnation, SourceID{Ordinal: ordinal})
		if err != nil {
			t.Fatal(err)
		}
		key, err := tuple.PrimaryKey()
		if err != nil {
			t.Fatal(err)
		}
		source := Source{Weight: 1, HLC: hlc.Timestamp{WallNs: int64(ordinal), NodeID: node}}
		order, err := tuple.OrderKey(source.HLC)
		if err != nil {
			t.Fatal(err)
		}
		data := encodeSource(source)
		batch.Put(key, data)
		batch.Put(order, nil)
		if first == nil {
			first = key
		}
		last = key
		bytesPerPair = uint64(len(key) + len(order) + len(data))
		debt.encodedBytes += bytesPerPair
	}
	return first, last, bytesPerPair
}

func TestStageSourceRetirementPageSharesPublicationVolume(t *testing.T) {
	ctx, directory := t.Context(), t.TempDir()
	node := hlc.NodeID{1}
	db, err := Open(ctx, directory, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	debt := sourceRetirementDebt{
		edge: rowcodec.EdgeTuple{
			Header: rowcodec.Header{Domain: rowcodec.GraphDomain, Generation: 1, Family: rowcodec.EdgeFamily},
			Tail:   "tail",
			Head:   "head",
		},
		incarnation: 1, lastOrdinal: 1, pairs: 1,
	}
	var batch tarp.WriteBatch
	primary, _, _ := stageRetiredSourceFixture(t, &batch, &debt, node)
	tuple, err := scopedSourceTuple(debt.edge, debt.incarnation, SourceID{Ordinal: 1})
	if err != nil {
		t.Fatal(err)
	}
	order, err := tuple.OrderKey(hlc.Timestamp{WallNs: 1, NodeID: node})
	if err != nil {
		t.Fatal(err)
	}
	ledger := putSourceRetirementFixture(t, &batch, 1, debt)
	descriptor, err := debt.descriptor()
	if err != nil {
		t.Fatal(err)
	}
	seed := db.head
	seed.sourceRetirement = 1
	if err := seed.advance(); err != nil {
		t.Fatal(err)
	}
	if err := db.commit(seed, &batch); err != nil {
		t.Fatal(err)
	}
	const capacity = 4 << 20
	budget := scratch.NewVolumeBudget(capacity)
	if err := db.SetVolumeBudget(budget); err != nil {
		t.Fatal(err)
	}
	dir, err := os.Open(directory)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dir.Close() })
	connection, err := dir.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	full, err := budget.ReserveConnection(ctx, connection, capacity, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer full.Release()
	next := seed
	next.sourceRetirement = 0
	if err := next.advance(); err != nil {
		t.Fatal(err)
	}
	apply := func() error {
		db.mu.Lock()
		defer db.mu.Unlock()
		return db.stageSourceRetirementPage(ctx, next, []tarp.StagedMutation{
			{Key: primary, Delete: true}, {Key: order, Delete: true}, {Key: descriptor.Key, Delete: true}, {Key: ledger, Delete: true},
		})
	}
	if err := apply(); !errors.Is(err, scratch.ErrVolumeBudget) || db.head != seed {
		t.Fatalf("staged source retirement under pressure = %v, head %+v", err, db.head)
	}
	if _, err := db.raw.Get(primary); err != nil {
		t.Fatalf("refused retirement lost the selected debt: %v", err)
	}
	full.Release()
	if err := apply(); err != nil || db.head != next || budget.Observe().AccountedBytes != 0 {
		t.Fatalf("staged source retirement retry = %v, head %+v, volume %+v", err, db.head, budget.Observe())
	}
	for _, key := range [][]byte{primary, order, descriptor.Key, ledger} {
		if _, err := db.raw.Get(key); !errors.Is(err, tarp.ErrNotFound) {
			t.Fatalf("completed retirement retained %x: %v", key, err)
		}
	}
}

func TestSourceRetirementMultipleScopesAcrossNativeBackupAndReclaim(t *testing.T) {
	ctx, dir, node := t.Context(), t.TempDir(), hlc.NodeID{1}
	db, err := Open(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	first := sourceRetirementDebt{
		edge: rowcodec.EdgeTuple{
			Header: rowcodec.Header{Domain: rowcodec.GraphDomain, Generation: 1, Family: rowcodec.EdgeFamily},
			Tail:   "a", Head: "b",
		},
		incarnation: 1, lastOrdinal: sourceRetirementPagePairs + 2, pairs: sourceRetirementPagePairs + 2,
	}
	second := sourceRetirementDebt{
		edge: rowcodec.EdgeTuple{
			Header: rowcodec.Header{Domain: rowcodec.GraphDomain, Generation: 1, Family: rowcodec.EdgeFamily},
			Tail:   "a", Head: "b\x00",
		},
		incarnation: 1, lastOrdinal: 2, pairs: 2,
	}
	var batch tarp.WriteBatch
	firstPrimary, _, firstPairBytes := stageRetiredSourceFixture(t, &batch, &first, node)
	secondPrimary, _, _ := stageRetiredSourceFixture(t, &batch, &second, node)
	putSourceRetirementFixture(t, &batch, 1, first, second)
	next := db.head
	next.sourceRetirement = 1
	if err := next.advance(); err != nil {
		t.Fatal(err)
	}
	if err := db.commit(next, &batch); err != nil {
		t.Fatal(err)
	}
	assertNativeBackupRetainsDebt(t, ctx, db, first, second)
	if err := db.WithReadView(func(view *ReadView) error {
		family, err := rowcodec.FamilyPrefix(view.Generation, rowcodec.SourceFamily)
		if err != nil {
			return err
		}
		// Starting inside one detached scope must also skip the next scope.
		ranges, err := sourceRanges(ctx, view.Snapshot, view.Generation, rowcodec.SourceFamily, prefixBounds(family).after(firstPrimary, false))
		if err != nil {
			return err
		}
		for bounds, err := range ranges {
			if err != nil {
				return err
			}
			for key, err := range view.Snapshot.KeysRange(ctx, bounds.lower, bounds.upper) {
				t.Fatalf("retired Source in logical resumed scan: %x/%v", key, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	nextGeneration, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer nextGeneration.Abort()
	if err := nextGeneration.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	assertNativeBackupRetainsDebt(t, ctx, db, first, second)
	if applied, more, err := db.reclaimSourceRetirementPage(ctx); err != nil || !applied || !more {
		t.Fatalf("partial first scope = %t/%t/%v", applied, more, err)
	}
	assertSourceRetirementObservation(t, db, first.pairs+second.pairs-sourceRetirementPagePairs,
		first.encodedBytes+second.encodedBytes-firstPairBytes*sourceRetirementPagePairs)
	if applied, more, err := db.reclaimSourceRetirementPage(ctx); err != nil || !applied || !more {
		t.Fatalf("first scope cleared its sibling = %t/%t/%v", applied, more, err)
	}
	assertSourceRetirementObservation(t, db, second.pairs, second.encodedBytes)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenExisting(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	if reopened.head.sourceRetirement != 1 {
		t.Fatal("prior generation lost ownership of the surviving scope")
	}
	assertSourceRetirementObservation(t, reopened, second.pairs, second.encodedBytes)
	if _, err := reopened.raw.Get(secondPrimary); err != nil {
		t.Fatal(err)
	}
	if err := reopened.Reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	if reopened.head.sourceRetirement != 0 {
		t.Fatal("last scope did not release old generation ownership")
	}
	assertSourceRetirementObservation(t, reopened, 0, 0)
}
