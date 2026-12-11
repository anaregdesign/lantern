package dataruntime

import (
	"crypto/sha256"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/proto"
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
	if _, err := readTarpReceiptStartupState(t.Context(), runtime.GraphStore(), pin.Snapshot, pin.Generation, policy, runtime.receipt.retiredSpoolPath, true); !errors.Is(err, errUnprovenReceiptResource) {
		t.Fatalf("namespaced startup accepted previously retained rows without provenance: %v", err)
	}
	table, err := openTarpReceiptTable(t.Context(), pin.Generation, pin.Snapshot, policy, false)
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
		got, err := table.scanAt(t.Context(), at, nil, func(_ tarpReceiptPolicy, row mutationreceipt.Receipt) error {
			visited = append(visited, row.ID)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if got.epoch != policy.Epoch || got.policy != table.cut.policy ||
			got.highWater != at || got.count != uint64(len(ids)) ||
			got.bytes != wantBytes || got.digest != wantDigest || !slices.Equal(visited, ids) {
			t.Fatalf("witness at %d = %+v, visited %v, want %d/%d/%x and %v", at, got, visited, len(ids), wantBytes, wantDigest, ids)
		}
		requested := table.cut
		requested.highWater = at
		projected, err := readTarpReceiptLiveUsage(t.Context(), table.gen, table.snap, requested)
		if err != nil || projected.Count != got.count || projected.Bytes != got.bytes ||
			projected.Digest != got.digest || projected.Oldest != wantOldest {
			t.Fatalf("projection at %d = %+v, %v, want %+v and oldest %d", at, projected, err, got, wantOldest)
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
			current, err := openTarpReceiptTable(t.Context(), view.Generation, view.Snapshot, policy, false)
			if err != nil {
				return err
			}
			if current.cut.count != 3 {
				t.Fatalf("physical count = %d, want 3", current.cut.count)
			}
			assertWitness(t, current, firstDeadline, second, third)
			if earlier, err := current.scanAt(t.Context(), firstDeadline-1, nil, nil); !errors.Is(err, mutationreceipt.ErrInvalidClock) || earlier.count != 0 {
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
			current, err := openTarpReceiptTable(t.Context(), view.Generation, view.Snapshot, policy, false)
			if err != nil {
				return err
			}
			got, err := current.scanAt(t.Context(), lastDeadline, nil, nil)
			if err == nil || got != (tarpActiveReceiptWitness{}) {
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

func TestTarpReceiptHeaderStaging(t *testing.T) {
	const retiredCount = 6
	cfg := baselineRuntimeTestConfig(t.TempDir() + "/graph.db")
	image := newReceiptBaselineTestImage(t, cfg)
	retired := image.capture.Retired
	var lastID mutationreceipt.ID
	for i := range retiredCount {
		policy := cfg.Receipt
		if i%2 != 0 {
			policy.MaxEntries = 128
			policy.MaxBytes = 1 << 12
		}
		state, id := mustRetiredCatalogSnapshot(t, policy, retired.ClockHighWaterMillis, byte(i+1))
		retired.Epochs = append(retired.Epochs, state.Epochs[0])
		lastID = id
	}
	setReceiptBaselineTestRetired(&image, retired)
	cfg.BaselineCodec = image.codec
	runtime, primary, replica := newActivatedReceiptServiceWithConfig(t, cfg)
	ctx := t.Context()
	if err := primary.InstallReceiptBaseline(ctx, image.capture); err != nil {
		t.Fatal(err)
	}
	db := runtime.GraphStore()
	prepare := func(t *testing.T, limit int) (*pb.SnapshotResponse, int) {
		t.Helper()
		header := &pb.SnapshotHeader{
			Format:    pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
			CutoffHlc: &pb.HLCTimestamp{WallNs: image.cutoff.WallNs, NodeId: image.origin[:]},
			ReceiptMetadata: &pb.SnapshotReceiptMetadata{
				OriginSection: &pb.SnapshotOriginSection{Count: 1, Sha256: make([]byte, sha256.Size)},
			},
		}
		frame := &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Header{Header: header}}
		footer := &pb.SnapshotFooter{}
		var visited, width int
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			table, err := openTarpReceiptTable(ctx, view.Generation, view.Snapshot, cfg.Receipt, false)
			if err != nil {
				return err
			}
			_, width, err = table.prepareFrames(ctx, header, footer, limit, func(*pb.SnapshotResponse) { visited++ })
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if visited != retiredCount+1 || footer.GetRetiredEpochCount() != retiredCount ||
			footer.GetRetiredReceiptCount() != retiredCount || footer.GetActiveReceiptCount() != 1 || footer.GetOriginCount() != 1 {
			t.Fatalf("staging limit changed whole-ledger validation: visited=%d footer=%v", visited, footer)
		}
		return frame, width
	}
	full, width := prepare(t, 1<<20)
	if len(full.GetHeader().GetReceiptMetadata().GetRetiredPolicies()) != retiredCount || width != proto.Size(full) {
		t.Fatalf("full staged width=%d, actual=%d, want all %d policies", width, proto.Size(full), retiredCount)
	}
	prefix := func(n int) *pb.SnapshotResponse {
		frame := proto.CloneOf(full)
		meta := frame.GetHeader().GetReceiptMetadata()
		meta.RetiredPolicies = meta.RetiredPolicies[:n]
		return frame
	}
	for _, tc := range []struct {
		name      string
		limit     int
		wantCount int
	}{
		{"exact fit", width, retiredCount},
		{"one byte under", width - 1, retiredCount - 1},
		{"first policy fits", proto.Size(prefix(1)), 1},
		{"base header refuses", proto.Size(prefix(0)) - 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			staged, completeBytes := prepare(t, tc.limit)
			if completeBytes != width || !proto.Equal(staged, prefix(tc.wantCount)) {
				t.Fatalf("at %d bytes: complete size=%d (want %d), staged %d policies (want %d)", tc.limit,
					completeBytes, width, len(staged.GetHeader().GetReceiptMetadata().GetRetiredPolicies()), tc.wantCount)
			}
		})
	}
	t.Run("retired row fault after the staged prefix", func(t *testing.T) {
		identity := retiredBaselineRowIdentity(retired.Epochs[retiredCount-1].Policy.Epoch, lastID)
		if err := db.Update(func(gen uint64, view *tarp.Snapshot, batch *tarp.WriteBatch) error {
			key := append(tarpServiceKey(gen, tarpRetiredRow), identity[:]...)
			raw, err := view.Get(key)
			if err != nil {
				return err
			}
			row, err := decodeTarpReceipt(raw, lastID[:])
			if err != nil {
				return err
			}
			row.Digest[0] ^= 1
			raw, err = encodeTarpReceipt(row)
			if err == nil {
				batch.Put(key, raw)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		stream := &replicationSnapshotRecorder{}
		err := replica.Snapshot(t.Context(), &pb.SnapshotRequest{
			RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT, MaxFrameBytes: uint32(proto.Size(prefix(1))),
		}, stream)
		if err == nil || !strings.Contains(err.Error(), "receipt ledger differs from committed witness") || len(stream.frames) != 0 {
			t.Fatalf("negotiated header size masked late Receipt fault: %v; frames=%d", err, len(stream.frames))
		}
		_, snapshots, work, _ := runtime.ExportWorkSample()
		if snapshots != 0 || work != 0 || db.StorageObservation().GraphReadViews != 0 {
			t.Fatal("faulted Snapshot retained export work or a Graph pin")
		}
	})
}
