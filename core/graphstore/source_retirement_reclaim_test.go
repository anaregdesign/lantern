package graphstore

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/hlc"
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
			if ok, more, err := db.reclaimSourceRetirementPage(ctx); err != nil || !ok || !more {
				t.Fatalf("first retirement page = %t/%t/%v", ok, more, err)
			}
			removed := min(uint64(sourceRetirementPagePairs), uint64(sourceRetirementPageBytes)/bytesPerPair)
			want.pairs -= removed
			want.encodedBytes -= removed * bytesPerPair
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
