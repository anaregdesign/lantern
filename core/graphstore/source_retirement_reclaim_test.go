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
			key, err := sourceRetirementKey(1)
			if err != nil {
				t.Fatal(err)
			}
			value, err := want.encode()
			if err != nil {
				t.Fatal(err)
			}
			batch.Put(key, value)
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
			removed := min(uint64(sourceRetirementPagePairs), uint64(sourceRetirementPageBytes)/bytesPerPair)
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
				debt, err := readSourceRetirementDebt(ctx, view.Snapshot, reopened.head)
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
	descriptor, err := sourceRetirementKey(1)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := debt.encode()
	if err != nil {
		t.Fatal(err)
	}
	batch.Put(descriptor, encoded)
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
			{Key: primary, Delete: true}, {Key: order, Delete: true}, {Key: descriptor, Delete: true},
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
	for _, key := range [][]byte{primary, order, descriptor} {
		if _, err := db.raw.Get(key); !errors.Is(err, tarp.ErrNotFound) {
			t.Fatalf("completed retirement retained %x: %v", key, err)
		}
	}
}
