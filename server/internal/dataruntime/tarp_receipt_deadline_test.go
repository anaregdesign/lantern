package dataruntime

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/receiptdeadline"
	"github.com/anaregdesign/tarp"
)

func TestTarpReceiptDeadlineRejectsCorruptRootAndOlderManifest(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(uint64, *tarp.Snapshot, *tarp.WriteBatch) error
	}{
		{name: "missing root", change: func(gen uint64, _ *tarp.Snapshot, batch *tarp.WriteBatch) error {
			batch.Delete(receiptdeadline.Prefix{}.AppendKey(tarpServiceKey(gen, tarpReceiptDeadline)))
			return nil
		}},
		{name: "LNRC2", change: func(gen uint64, snap *tarp.Snapshot, batch *tarp.WriteBatch) error {
			key := tarpServiceKey(gen, tarpReceiptManifest)
			raw, err := snap.Get(key)
			if err != nil {
				return err
			}
			copy(raw, "LNRC2")
			batch.Put(key, raw[:197])
			return nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := durableRuntimeTestConfig(filepath.Join(t.TempDir(), "graph"))
			runtime, primary, peer := newActivatedReceiptServiceWithConfig(t, config)
			call := publicReceiptContext(t, runtime, 0x57, 1)
			if _, err := primary.PutVertices(t.Context(), &pb.PutVerticesRequest{
				Vertices: []*pb.Vertex{{Key: "witness"}}, ReceiptContext: call,
			}); err != nil {
				t.Fatal(err)
			}
			if err := runtime.GraphStore().Update(tc.change); err != nil {
				t.Fatal(err)
			}
			if tc.name == "missing root" {
				stream := &replicationSnapshotRecorder{}
				err := peer.Snapshot(t.Context(), &pb.SnapshotRequest{
					RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
				}, stream)
				if !errors.Is(err, receiptdeadline.ErrProof) || len(stream.frames) != 0 {
					t.Fatalf("native Snapshot emitted %d frames, err %v", len(stream.frames), err)
				}
			}
			if err := runtime.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := OpenReceiptDatabase(t.Context(), config, false)
			if reopened != nil {
				_ = reopened.Close()
				t.Fatal("invalid Receipt ledger opened")
			}
			if tc.name == "LNRC2" {
				if err == nil || !strings.Contains(err.Error(), `unsupported Tarp receipt manifest format "LNRC2"`) {
					t.Fatalf("unexpected legacy format error: %v", err)
				}
			} else if !errors.Is(err, receiptdeadline.ErrProof) {
				t.Fatalf("unexpected reopen error: %v", err)
			}
		})
	}
}

func TestTarpReceiptDeadlineSealsPrimaryAndProjection(t *testing.T) {
	runtime, primary, _ := newActivatedReceiptService(t, 8)
	call := publicReceiptContext(t, runtime, 0x57, 1)
	if _, err := primary.PutVertices(t.Context(), &pb.PutVerticesRequest{
		Vertices: []*pb.Vertex{{Key: "sealed"}}, ReceiptContext: call,
	}); err != nil {
		t.Fatal(err)
	}
	var source mutationreceipt.Receipt
	var cut tarpReceiptCut
	db := runtime.GraphStore()
	err := db.WithReadView(func(view *graphstore.ReadView) error {
		selected, err := readTarpReceiptCut(view.Snapshot, view.Generation)
		if err != nil {
			return err
		}
		id := call.OperationIds[0]
		raw, err := view.Snapshot.Get(append(tarpServiceKey(view.Generation, tarpReceiptRow), id...))
		if err != nil {
			return err
		}
		source, err = decodeTarpReceipt(raw, id)
		cut = tarpReceiptCut{epoch: selected.epoch, policy: selected.policy, highWater: selected.highWater}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if err := stageTarpActiveReceipts(t.Context(), target, runtime.receipt.policy, &cut,
		func(yield func(mutationreceipt.Receipt, error) bool) { yield(source, nil) }); err != nil {
		t.Fatal(err)
	}
	seal, err := sealTarpReceiptLedger(t.Context(), target, runtime.receipt.policy, cut, false)
	if err != nil || !seal.Matches(target, target.ID(), tarpReceiptLedgerFamilies[:]...) {
		t.Fatalf("verified hidden Receipt seal = %+v, %v", seal, err)
	}
	if err := target.Apply(func(gen uint64, writer graphstore.Writer) error {
		writer.Delete(append(tarpServiceKey(gen, tarpReceiptRow), source.ID[:]...))
		return nil
	}); !errors.Is(err, graphstore.ErrGenerationServiceSealed) {
		t.Fatalf("late primary change: %v", err)
	}
	queued := target.NewBatch(t.Context(), 2, 1024)
	queued.Delete(receiptdeadline.Prefix{}.AppendKey(tarpServiceKey(target.ID(), tarpReceiptDeadline)))
	if err := queued.Flush(); !errors.Is(err, graphstore.ErrGenerationServiceSealed) {
		t.Fatalf("late projection change: %v", err)
	}
	if err := target.Apply(func(gen uint64, writer graphstore.Writer) error {
		writer.Delete(tarpRetiredPositionKey(gen, cut.epoch, source))
		return nil
	}); !errors.Is(err, graphstore.ErrGenerationServiceSealed) {
		t.Fatalf("late retired relationship change: %v", err)
	}
}
