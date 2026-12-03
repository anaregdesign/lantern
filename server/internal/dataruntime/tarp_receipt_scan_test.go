package dataruntime

import (
	"crypto/sha256"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/tarp"
)

func TestTarpReceiptLiveWitnessOnPinnedCut(t *testing.T) {
	runtime, primary, _ := newActivatedReceiptService(t, 8)
	policy := runtime.receipt.policy
	issued := time.Now().Add(-3 * time.Minute).Truncate(time.Millisecond)
	first := receiptOperationID(t, policy.Epoch, issued, 1)
	second := receiptOperationID(t, policy.Epoch, issued.Add(time.Millisecond), 2)
	third := receiptOperationID(t, policy.Epoch, issued.Add(time.Millisecond), 3)
	order := []mutationreceipt.ID{third, first, second}
	for i, id := range order {
		call := publicReceiptContext(t, runtime, byte(0x60+i), 1)
		call.OperationIds[0] = id.Bytes()
		_, err := primary.PutVertices(t.Context(), &pb.PutVerticesRequest{
			Vertices: []*pb.Vertex{{Key: string(rune('x' + i))}},
			IfAbsent: true, ReceiptContext: call,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	db := runtime.GraphStore()
	pin, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pin.Close() })
	table, err := openTarpReceiptTable(t.Context(), pin.Generation, pin.Snapshot, policy)
	if err != nil {
		t.Fatal(err)
	}
	firstDeadline := issued.Add(policy.Retention).UnixMilli()
	lastDeadline := firstDeadline + 1
	assertWitness := func(t *testing.T, table *tarpReceiptTable, at int64, ids ...mutationreceipt.ID) {
		t.Helper()
		var wantBytes uint64
		var wantDigest [32]byte
		var wantOldest uint64
		for i, id := range ids {
			raw, err := table.snap.Get(append(tarpServiceKey(table.gen, tarpReceiptRow), id[:]...))
			if err != nil {
				t.Fatal(err)
			}
			row, err := decodeTarpReceipt(raw, id[:])
			if err != nil {
				t.Fatal(err)
			}
			if i == 0 {
				wantOldest = uint64(row.DeadlineMillis)
			}
			wantBytes += row.LogicalBytes()
			for i, value := range sha256.Sum256(raw) {
				wantDigest[i] ^= value
			}
		}
		var visited []mutationreceipt.ID
		got, err := table.scanAt(t.Context(), at, nil, func(_ mutationreceipt.Epoch, row mutationreceipt.Receipt) error {
			visited = append(visited, row.ID)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if got.active.epoch != policy.Epoch || got.active.policy != table.cut.policy ||
			got.active.highWater != at || got.active.count != uint64(len(ids)) ||
			got.active.bytes != wantBytes || got.active.digest != wantDigest || !slices.Equal(visited, ids) {
			t.Fatalf("witness at %d = %+v, visited %v, want %d/%d/%x and %v", at, got.active, visited, len(ids), wantBytes, wantDigest, ids)
		}
		requested := table.cut
		requested.highWater = at
		projected, err := readTarpReceiptLiveUsage(t.Context(), table.gen, table.snap, requested)
		if err != nil || projected.Count != got.active.count || projected.Bytes != got.active.bytes ||
			projected.Digest != got.active.digest || projected.Oldest != wantOldest {
			t.Fatalf("projection at %d = %+v, %v, want %+v and oldest %d", at, projected, err, got.active, wantOldest)
		}
	}
	t.Run("inclusive deadline and out of order commits", func(t *testing.T) {
		assertWitness(t, table, firstDeadline-1, first, second, third)
		assertWitness(t, table, firstDeadline, second, third)
		assertWitness(t, table, lastDeadline)
	})
	t.Run("persisted high-water with cleanup debt", func(t *testing.T) {
		err := db.Update(func(gen uint64, snap *tarp.Snapshot, batch *tarp.WriteBatch) error {
			cut, err := readTarpReceiptCut(snap, gen)
			if err != nil {
				return err
			}
			cut.highWater = firstDeadline
			batch.Put(tarpServiceKey(gen, tarpReceiptManifest), cut.encode())
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		err = db.WithReadView(func(view *graphstore.ReadView) error {
			current, err := openTarpReceiptTable(t.Context(), view.Generation, view.Snapshot, policy)
			if err != nil {
				return err
			}
			if current.cut.count != 3 {
				t.Fatalf("physical count = %d, want 3", current.cut.count)
			}
			assertWitness(t, current, firstDeadline, second, third)
			if earlier, err := current.scanAt(t.Context(), firstDeadline-1, nil, nil); !errors.Is(err, mutationreceipt.ErrInvalidClock) || earlier.active.count != 0 {
				t.Fatalf("earlier cut = %+v, %v", earlier, err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		assertWitness(t, table, firstDeadline-1, first, second, third)
	})
	t.Run("same-size physical substitution outside the live suffix", func(t *testing.T) {
		err := db.Update(func(gen uint64, snap *tarp.Snapshot, batch *tarp.WriteBatch) error {
			key := append(tarpServiceKey(gen, tarpReceiptRow), first[:]...)
			raw, err := snap.Get(key)
			if err != nil {
				return err
			}
			row, err := decodeTarpReceipt(raw, first[:])
			if err != nil {
				return err
			}
			row.Digest[0] ^= 1
			raw, err = encodeTarpReceipt(row)
			if err == nil {
				batch.Put(key, raw)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		err = db.WithReadView(func(view *graphstore.ReadView) error {
			current, err := openTarpReceiptTable(t.Context(), view.Generation, view.Snapshot, policy)
			if err != nil {
				return err
			}
			got, err := current.scanAt(t.Context(), lastDeadline, nil, nil)
			if err == nil || got.active != (tarpActiveReceiptWitness{}) {
				t.Fatalf("substituted physical row produced a live witness: %+v, %v", got, err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

func TestTarpReceiptSnapshotRefusesActiveByteWitnessDrift(t *testing.T) {
	runtime, primary, replication := newActivatedReceiptService(t, 8)
	receiptContext := publicReceiptContext(t, runtime, 0x61, 1)
	if _, err := primary.PutVertices(t.Context(), &pb.PutVerticesRequest{
		Vertices: []*pb.Vertex{{Key: "witness"}},
		IfAbsent: true, ReceiptContext: receiptContext,
	}); err != nil {
		t.Fatal(err)
	}
	if err := runtime.GraphStore().Update(func(gen uint64, snap *tarp.Snapshot, batch *tarp.WriteBatch) error {
		cut, err := readTarpReceiptCut(snap, gen)
		if err != nil {
			return err
		}
		// Keep the exact original and row digest. Only the claimed byte
		// charge drifts, which used to escape native Snapshot preflight.
		cut.bytes++
		batch.Put(tarpServiceKey(gen, tarpReceiptManifest), cut.encode())
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	recorder := &replicationSnapshotRecorder{}
	err := replication.Snapshot(t.Context(), &pb.SnapshotRequest{
		RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
	}, recorder)
	if !errors.Is(err, errTarpReceiptIndex) || len(recorder.frames) != 0 {
		t.Fatalf("active byte drift sent %d frames and returned %v", len(recorder.frames), err)
	}
}
