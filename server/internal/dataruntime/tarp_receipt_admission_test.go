package dataruntime

import (
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/tarp"
)

func TestStageTarpReceiptGroupsFoldsAcrossBatches(t *testing.T) {
	db, err := graphstore.Open(t.Context(), t.TempDir(), hlc.NodeID{0x41})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	batch := target.NewBatch(t.Context(), 128, 1<<20)
	const groups = 131
	issued := time.UnixMilli(1_800_000_000_000)
	epoch := mutationreceipt.Epoch{0x31}
	for _, index := range []uint32{1, 3} {
		for i := 1; i <= groups; i++ {
			id, err := mutationreceipt.NewID(epoch, issued, [24]byte{byte(i), byte(index)})
			if err != nil {
				t.Fatal(err)
			}
			row := mutationreceipt.Receipt{
				Intent:         mutationreceipt.Intent{ID: id, Group: mutationreceipt.GroupID{byte(i)}, Count: 4, Index: index, Kind: mutationreceipt.PutVertex},
				DeadlineMillis: issued.Add(time.Hour).UnixMilli(),
			}
			raw, err := encodeTarpReceipt(row)
			if err != nil {
				t.Fatal(err)
			}
			batch.Put(append(tarpServiceKey(batch.ID(), tarpReceiptRow), row.ID[:]...), raw)
			putTarpReceiptBindings(batch, batch.ID(), row)
		}
	}
	if err := batch.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := stageTarpReceiptGroups(t.Context(), target, 2*groups); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		admission := tarpReceiptAdmission{gen: batch.ID(), snap: view.Snapshot}
		for i := 1; i <= groups; i++ {
			group, found, err := admission.readGroup(mutationreceipt.GroupID{byte(i)})
			if err != nil || !found || group != (tarpReceiptGroupState{count: 4, live: 2}) {
				t.Fatalf("staged group %d = %+v/%t/%v", i, group, found, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := stageTarpReceiptGroups(t.Context(), target, 2*groups+1); !errors.Is(err, errTarpReceiptIndex) {
		t.Fatalf("staged fewer group positions than original receipts: %v", err)
	}
}

func TestTarpLocalReceiptAdmissionUsesDurableDecisionAndCapacity(t *testing.T) {
	runtime, svc, _ := newActivatedReceiptService(t, 8)
	input := &pb.PutVerticesRequest{
		Vertices: []*pb.Vertex{{Key: "durable-admission", Value: &pb.Vertex_Nil{Nil: true}}},
		IfAbsent: true, ReceiptContext: publicReceiptContext(t, runtime, 0x61, 1),
	}
	first, err := svc.PutVertices(t.Context(), input)
	if err != nil || first.GetOutcomes()[0] != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		t.Fatalf("first receipt = %v, %v", first, err)
	}
	id := input.GetReceiptContext().GetOperationIds()[0]
	var group mutationreceipt.GroupID
	err = runtime.GraphStore().Update(func(gen uint64, view *tarp.Snapshot, batch *tarp.WriteBatch) error {
		cut, err := readTarpReceiptCut(view, gen)
		if err != nil {
			return err
		}
		key := append(tarpServiceKey(gen, tarpReceiptRow), id...)
		raw, err := view.Get(key)
		if err != nil {
			return err
		}
		row, err := decodeTarpReceipt(raw, id)
		if err != nil {
			return err
		}
		group = row.Group
		row.Result = []byte{byte(pb.PutOutcome_PUT_OUTCOME_EXPIRED)}
		replacement, err := encodeTarpReceipt(row)
		if err != nil {
			return err
		}
		cut.toggleRow(raw)
		cut.toggleRow(replacement)
		batch.Put(key, replacement)
		batch.Put(tarpServiceKey(gen, tarpReceiptManifest), cut.encode())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	replay, err := svc.PutVertices(t.Context(), input)
	if err != nil || replay.GetOutcomes()[0] != pb.PutOutcome_PUT_OUTCOME_EXPIRED {
		t.Fatalf("replay did not read durable proof: %v, %v", replay, err)
	}
	if err := runtime.GraphStore().Update(func(gen uint64, view *tarp.Snapshot, batch *tarp.WriteBatch) error {
		cut, err := readTarpReceiptCut(view, gen)
		if err != nil {
			return err
		}
		cut.bytes = runtime.receipt.policy.MaxBytes
		batch.Put(tarpServiceKey(gen, tarpReceiptManifest), cut.encode())
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	fresh := &pb.PutVerticesRequest{
		Vertices: []*pb.Vertex{{Key: "denied-by-durable-bytes", Value: &pb.Vertex_Nil{Nil: true}}},
		IfAbsent: true, ReceiptContext: publicReceiptContext(t, runtime, 0x62, 1),
	}
	if _, err := svc.PutVertices(t.Context(), fresh); connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("put with exhausted durable byte capacity = %v", err)
	}
	if err := runtime.GraphStore().Update(func(gen uint64, _ *tarp.Snapshot, batch *tarp.WriteBatch) error {
		batch.Delete(receiptGroupPositionKey(gen, group, 0))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PutVertices(t.Context(), input); connect.CodeOf(err) != connect.CodeInternal {
		t.Fatalf("replay with missing durable group position = %v", err)
	}
	if seq, found := runtime.log.LastSeq(); !found || seq != 1 {
		t.Fatalf("replay or rejected admission advanced the relay: %d, %t", seq, found)
	}
}

func TestTarpPeerReceiptAdmissionPinsFinalClockAndRefusesReadFault(t *testing.T) {
	originConfig := durableRuntimeTestConfig(t.TempDir() + "/origin.db")
	originConfig.NodeID = hlc.NodeID{0x72}
	origin, sender, _ := newActivatedReceiptServiceWithConfig(t, originConfig)
	input := &pb.PutVerticesRequest{
		Vertices: []*pb.Vertex{{Key: "peer-only", Value: &pb.Vertex_Nil{Nil: true}}},
		IfAbsent: true, ReceiptContext: publicReceiptContext(t, origin, 0x73, 1),
	}
	original, err := sender.PutVertices(t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}
	originEnvelope := mustRetainedPayloads(t, origin.log)[0].Op.(*vertexPutReceiptEnvelope)
	row := originEnvelope.Receipts[0]
	wire, err := originEnvelope.ReplicationMutation()
	if err != nil {
		t.Fatal(err)
	}
	accepted := originEnvelope.HLC.WallNs / int64(time.Millisecond)

	t.Run("failed point read leaves the original queued and retryable", func(t *testing.T) {
		receiver, target, _ := newActivatedReceiptService(t, originConfig.Receipt.MaxEntries)
		if err := receiver.GraphStore().Update(func(gen uint64, _ *tarp.Snapshot, batch *tarp.WriteBatch) error {
			batch.Put(receiptGroupKey(gen, row.Group), []byte{0xff})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := target.ApplyMutation(t.Context(), wire); !errors.Is(err, errTarpReceiptIndex) || connect.CodeOf(err) != connect.CodeInternal {
			t.Fatalf("peer admission ignored its committed read fault: %v", err)
		}
		if target.LocalSeq(originConfig.NodeID) != 0 || receiver.log.Len() != 0 || receiver.graph.VertexCount() != 0 {
			t.Fatal("failed read advanced peer origin, relay, or Graph")
		}
		if got := receiver.ReceiptStats().HighWaterMillis; got < accepted {
			t.Fatalf("final clock after failed read = %d, want at least %d", got, accepted)
		}
		if err := receiver.GraphStore().Update(func(gen uint64, _ *tarp.Snapshot, batch *tarp.WriteBatch) error {
			batch.Delete(receiptGroupKey(gen, row.Group))
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := target.ApplyMutation(t.Context(), wire); err != nil {
			t.Fatal(err)
		}
		status, err := target.GetReceiptStatus(t.Context(), &pb.GetReceiptStatusRequest{OperationId: row.ID.Bytes()})
		if err != nil || status.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
			status.GetStatus().GetReceipt().GetOriginalResult().GetPutVertexOutcome() != original.GetOutcomes()[0] ||
			target.LocalSeq(originConfig.NodeID) != 1 || receiver.log.Len() != 1 {
			t.Fatalf("retry did not publish the original once: %v, %v", status, err)
		}
	})

	t.Run("expired evidence journeys in the relay without creating a live receipt", func(t *testing.T) {
		config := durableRuntimeTestConfig(t.TempDir() + "/late.db")
		config.Receipt.ClockHighWater = time.UnixMilli(row.DeadlineMillis)
		receiver, target, _ := newActivatedReceiptServiceWithConfig(t, config)
		if err := target.ApplyMutation(t.Context(), wire); err != nil {
			t.Fatal(err)
		}
		status, err := target.GetReceiptStatus(t.Context(), &pb.GetReceiptStatusRequest{OperationId: row.ID.Bytes()})
		if err != nil || status.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_NO_LONGER_PROVABLE ||
			target.LocalSeq(originConfig.NodeID) != 1 || receiver.ReceiptStats().Entries != 0 {
			t.Fatalf("late receipt became live or failed to advance the origin: %v, %v", status, err)
		}
		relay := mustRetainedPayloads(t, receiver.log)[0].Op.(*vertexPutReceiptEnvelope)
		if !sameReceiptWALDecision(relay.Receipts[0], row) {
			t.Fatalf("late relay changed the original outcome: got %+v, want %+v", relay.Receipts[0], row)
		}
	})
}

func TestTarpReceiptGroupAndBytesPruneWithEachExpiredMember(t *testing.T) {
	runtime, svc, _ := newActivatedReceiptService(t, 8)
	issued := time.Now().Add(-2 * time.Minute).Truncate(time.Millisecond)
	firstID := receiptOperationID(t, runtime.receipt.epoch, issued, 0x51)
	secondID := receiptOperationID(t, runtime.receipt.epoch, issued.Add(time.Minute), 0x52)
	ctx := publicReceiptContext(t, runtime, 0x53, 2)
	ctx.OperationIds = [][]byte{firstID.Bytes(), secondID.Bytes()}
	group, err := mutationreceipt.DecodeGroupID(ctx.GetLogicalCallId())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PutVertices(t.Context(), &pb.PutVerticesRequest{
		Vertices: []*pb.Vertex{{Key: "first-expiring"}, {Key: "second-expiring"}},
		IfAbsent: true, ReceiptContext: ctx,
	}); err != nil {
		t.Fatal(err)
	}
	firstDeadline := issued.Add(runtime.receipt.policy.Retention)
	for _, tc := range []struct {
		at        time.Time
		remaining bool
	}{
		{at: firstDeadline, remaining: true},
		{at: firstDeadline.Add(time.Minute)},
	} {
		if _, _, err := runtime.receipt.store.ObserveMany(nil, tc.at); err != nil {
			t.Fatal(err)
		}
		err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			cut, err := readTarpReceiptCut(view.Snapshot, view.Generation)
			if err != nil {
				return err
			}
			reader := tarpReceiptAdmission{view.Generation, view.Snapshot}
			if _, found, err := reader.GroupPosition(group, 0); found || err != nil {
				t.Fatalf("expired first position = %t, %v", found, err)
			}
			head, found, err := reader.readGroup(group)
			if err != nil || found != tc.remaining {
				t.Fatalf("group after expiry = %+v, %t, %v", head, found, err)
			}
			row, found, err := reader.Receipt(secondID)
			if err != nil || found != tc.remaining {
				t.Fatalf("second row after expiry = %+v, %t, %v", row, found, err)
			}
			if tc.remaining {
				if head != (tarpReceiptGroupState{count: 2, live: 1}) ||
					cut.count != 1 || cut.bytes != row.LogicalBytes() {
					t.Fatalf("partial expiry: group=%+v entries=%d bytes=%d", head, cut.count, cut.bytes)
				}
			} else if cut.count != 0 || cut.bytes != 0 {
				t.Fatalf("complete expiry: entries=%d bytes=%d", cut.count, cut.bytes)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		stats := runtime.ReceiptStats()
		if tc.remaining {
			if stats.Entries != 1 || stats.OldestDeadlineMillis != firstDeadline.Add(time.Minute).UnixMilli() {
				t.Fatalf("durable usage after partial expiry = %+v", stats)
			}
		} else if stats.Entries != 0 || stats.Bytes != 0 || stats.OldestDeadlineMillis != 0 {
			t.Fatalf("durable usage after final expiry = %+v", stats)
		}
	}
}

func TestTarpReceiptReopenRejectsWrongGroupLiveCount(t *testing.T) {
	config := durableRuntimeTestConfig(t.TempDir() + "/graph.db")
	runtime, svc, _ := newActivatedReceiptServiceWithConfig(t, config)
	receiptContext := publicReceiptContext(t, runtime, 0x57, 2)
	if _, err := svc.PutVertices(t.Context(), &pb.PutVerticesRequest{
		Vertices: []*pb.Vertex{{Key: "first"}, {Key: "second"}}, ReceiptContext: receiptContext,
	}); err != nil {
		t.Fatal(err)
	}
	group, err := mutationreceipt.DecodeGroupID(receiptContext.GetLogicalCallId())
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.GraphStore().Update(func(gen uint64, _ *tarp.Snapshot, batch *tarp.WriteBatch) error {
		// Both original members and their position bindings remain intact.
		batch.Put(receiptGroupKey(gen, group), tarpReceiptGroupState{count: 2, live: 1}.encode())
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenReceiptDatabase(t.Context(), config, false)
	if reopened != nil {
		_ = reopened.Close()
		t.Fatal("reopened with a false group live count")
	}
	if !errors.Is(err, errTarpReceiptIndex) {
		t.Fatal(err)
	}
}

func TestTarpReceiptReopenCertifiesIndexesAndFinishesPruning(t *testing.T) {
	for _, tc := range []struct {
		name     string
		change   func(uint64, *tarpReceiptCut, mutationreceipt.Receipt, *tarp.WriteBatch)
		wantFail bool
	}{
		{
			name: "pending expiry",
			change: func(_ uint64, cut *tarpReceiptCut, row mutationreceipt.Receipt, _ *tarp.WriteBatch) {
				cut.highWater = row.DeadlineMillis
			},
		},
		{
			name: "missing contribution binding",
			change: func(gen uint64, _ *tarpReceiptCut, row mutationreceipt.Receipt, batch *tarp.WriteBatch) {
				batch.Delete(receiptContributionKey(gen, row.ContribID))
			},
			wantFail: true,
		},
		{
			name: "orphan group position",
			change: func(gen uint64, _ *tarpReceiptCut, row mutationreceipt.Receipt, batch *tarp.WriteBatch) {
				batch.Put(receiptGroupPositionKey(gen, row.Group, row.Index+1), row.ID.Bytes())
			},
			wantFail: true,
		},
		{
			name: "incorrect byte accounting",
			change: func(_ uint64, cut *tarpReceiptCut, _ mutationreceipt.Receipt, _ *tarp.WriteBatch) {
				cut.bytes++
			},
			wantFail: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := durableRuntimeTestConfig(t.TempDir() + "/graph.db")
			runtime, svc, _ := newActivatedReceiptServiceWithConfig(t, config)
			input := publicReceiptEdgeAddRequest(t, runtime, 0x57, &pb.Edge{Tail: "recover", Head: "contrib", Weight: 3})
			if _, err := svc.AddEdges(t.Context(), input); err != nil {
				t.Fatal(err)
			}
			id := input.GetReceiptContext().GetOperationIds()[0]
			var contribution mutationreceipt.ContribID
			err := runtime.GraphStore().Update(func(gen uint64, view *tarp.Snapshot, batch *tarp.WriteBatch) error {
				cut, err := readTarpReceiptCut(view, gen)
				if err != nil {
					return err
				}
				raw, err := view.Get(append(tarpServiceKey(gen, tarpReceiptRow), id...))
				if err != nil {
					return err
				}
				row, err := decodeTarpReceipt(raw, id)
				if err != nil {
					return err
				}
				contribution = row.ContribID
				if !row.HasContrib || cut.bytes != row.LogicalBytes() {
					t.Fatalf("durable Add accounting = %+v, %+v", row, cut)
				}
				tc.change(gen, &cut, row, batch)
				batch.Put(tarpServiceKey(gen, tarpReceiptManifest), cut.encode())
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := runtime.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := OpenReceiptDatabase(t.Context(), config, false)
			if tc.wantFail {
				if reopened != nil || !errors.Is(err, errTarpReceiptIndex) {
					t.Fatalf("invalid ledger reopened = %v, %v", reopened, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = reopened.Close() })
			err = reopened.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				cut, err := readTarpReceiptCut(view.Snapshot, view.Generation)
				if err != nil {
					return err
				}
				reader := tarpReceiptAdmission{view.Generation, view.Snapshot}
				_, found, err := reader.Contribution(contribution)
				if err != nil || found || cut.count != 0 || cut.bytes != 0 {
					t.Fatalf("recovered pending expiry: bound=%t entries=%d bytes=%d err=%v", found, cut.count, cut.bytes, err)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}
