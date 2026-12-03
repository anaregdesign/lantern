package dataruntime

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/tarp"
)

func TestTarpReceiptStatusLeavesBoundedMaintenanceDebt(t *testing.T) {
	cfg := durableRuntimeTestConfig(t.TempDir() + "/graph.db")
	cfg.Receipt.MaxEntries = tarpReceiptPruneRows + 2
	runtime, executor, _ := newActivatedReceiptServiceWithConfig(t, cfg)
	policy := runtime.receipt.policy
	issued := cfg.Now.Add(-3 * time.Minute).Truncate(time.Millisecond)
	expires := issued.Add(policy.Retention)
	var first, last mutationreceipt.ID
	for start, group := 0, byte(1); start < cfg.Receipt.MaxEntries; start, group = start+64, group+1 {
		count := min(64, cfg.Receipt.MaxEntries-start)
		receiptContext := publicReceiptContext(t, runtime, group, 1)
		receiptContext.OperationIds = make([][]byte, count)
		vertices := make([]*pb.Vertex, count)
		for i := range vertices {
			var nonce [24]byte
			binary.BigEndian.PutUint64(nonce[:], uint64(start+i+1))
			at := issued
			if start+i == cfg.Receipt.MaxEntries-1 {
				at = at.Add(time.Minute)
			}
			id, err := mutationreceipt.NewID(policy.Epoch, at, nonce)
			if err != nil {
				t.Fatal(err)
			}
			receiptContext.OperationIds[i] = id.Bytes()
			vertices[i] = &pb.Vertex{Key: fmt.Sprintf("receipt-expiry-%d", start+i)}
			if start+i == 0 {
				first = id
			}
			last = id
		}
		if _, err := executor.PutVertices(t.Context(), &pb.PutVerticesRequest{
			Vertices: vertices, IfAbsent: true, ReceiptContext: receiptContext,
		}); err != nil {
			t.Fatal(err)
		}
	}

	view, err := runtime.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = view.Close() }()
	priorCut, err := readTarpReceiptCut(view.Snapshot, view.Generation)
	if err != nil {
		t.Fatal(err)
	}
	prior := tarpReceiptAdmission{gen: view.Generation, snap: view.Snapshot, policy: policy, highWater: priorCut.highWater}
	row, found, err := prior.Receipt(first)
	if err != nil || !found {
		t.Fatalf("original pinned receipt: %v, %v", found, err)
	}

	ids := []mutationreceipt.ID{first, last}
	err = executor.withCommittedView(func() error {
		obs, err := runtime.tarp.observeReceiptStatuses(t.Context(), runtime.receipt, ids, expires)
		if err != nil {
			return err
		}
		if obs[0].Status != mutationreceipt.NoLongerProvable || obs[1].Status != mutationreceipt.Confirmed {
			t.Fatalf("status at expiry boundary: %+v", obs)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	published, err := executor.GetReceiptStatuses(t.Context(), &pb.GetReceiptStatusesRequest{
		OperationIds: [][]byte{first.Bytes(), last.Bytes()},
	})
	statuses := published.GetStatuses()
	if err != nil || len(statuses) != 2 ||
		statuses[0].GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_NO_LONGER_PROVABLE ||
		statuses[0].GetReceipt() != nil ||
		statuses[1].GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED {
		t.Fatalf("public status while expired rows are present: %v, %v", published, err)
	}

	checkCurrent := func(rt *ServingRuntime, wantPhysical uint64, checkSnapshot bool) {
		t.Helper()
		err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			cut, err := readTarpReceiptCut(view.Snapshot, view.Generation)
			if err != nil {
				return err
			}
			if cut.highWater != expires.UnixMilli() || cut.count != wantPhysical {
				t.Fatalf("physical entries and clock: %d, %d, want %d, %d", cut.count, cut.highWater, wantPhysical, expires.UnixMilli())
			}
			reader := tarpReceiptAdmission{gen: view.Generation, snap: view.Snapshot, policy: policy, highWater: cut.highWater}
			live, found, err := reader.Receipt(last)
			if err != nil || !found {
				t.Fatalf("last live row: %+v, %t, %v", live, found, err)
			}
			// Use the borrowed view here so tests cannot introduce another lock
			// order through ReceiptStats and obscure an ownership regression.
			var stats mutationreceipt.Stats
			if err := receiptUsageOnView(t.Context(), view, cut, policy, &stats); err != nil {
				return err
			}
			if stats.Entries != 1 || stats.Bytes != live.LogicalBytes() ||
				stats.OldestDeadlineMillis != expires.Add(time.Minute).UnixMilli() {
				t.Fatalf("logical usage across expiry debt: %+v", stats)
			}
			if checkSnapshot {
				table, err := openTarpReceiptTable(t.Context(), view.Generation, view.Snapshot, policy)
				if err != nil {
					return err
				}
				active, _, err := table.capture(t.Context())
				if err != nil || len(active.Receipts) != 1 || active.Receipts[0].ID != last ||
					!bytes.Equal(active.Receipts[0].Result, live.Result) {
					t.Fatalf("Snapshot active evidence: %+v, %v", active, err)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	checkCurrent(runtime, uint64(cfg.Receipt.MaxEntries), true)

	release, err := runtime.receipt.operationAdmission.acquireExclusive(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	err = executor.pruneReceiptMaintenanceTurn(t.Context())
	release()
	if err != nil {
		t.Fatal(err)
	}
	checkCurrent(runtime, uint64(cfg.Receipt.MaxEntries), false)
	if err := executor.pruneReceiptMaintenanceTurn(t.Context()); err != nil {
		t.Fatal(err)
	}
	checkCurrent(runtime, 2, true)
	rowAfter, found, err := prior.Receipt(first)
	if err != nil || !found || !bytes.Equal(rowAfter.Result, row.Result) {
		t.Fatalf("maintenance invalidated original pin: %+v, %t, %v", rowAfter, found, err)
	}
	if err := errors.Join(view.Close(), runtime.Close()); err != nil {
		t.Fatal(err)
	}
	if err := executor.pruneReceiptMaintenanceTurn(t.Context()); !errors.Is(err, tarp.ErrClosed) {
		t.Fatalf("closed runtime accepted maintenance: %v", err)
	}
	if _, err := executor.GetReceiptStatuses(t.Context(), &pb.GetReceiptStatusesRequest{
		OperationIds: [][]byte{first.Bytes()},
	}); connect.CodeOf(err) != connect.CodeFailedPrecondition || !errors.Is(err, errReceiptsDisabled) {
		t.Fatalf("closed runtime answered Receipt status: %v", err)
	}
	if closed, err := runtime.GraphStore().Read(); err == nil {
		_ = closed.Close()
		t.Fatal("runtime Close did not release its DB")
	}

	reopened, err := OpenReceiptDatabase(t.Context(), cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := reopened.Close(); err != nil {
			t.Error(err)
		}
	})
	checkCurrent(reopened, 2, true)
	if err := reopened.Executor().pruneReceiptMaintenanceTurn(t.Context()); err != nil {
		t.Fatal(err)
	}
	checkCurrent(reopened, 1, true)
	if err := reopened.Executor().pruneReceiptMaintenanceTurn(t.Context()); err != nil {
		t.Fatal(err)
	}
	checkCurrent(reopened, 1, false)
}

func TestTarpReceiptWriterDrainsDebtBeforeCapacity(t *testing.T) {
	for _, peer := range []bool{false, true} {
		name := "local"
		if peer {
			name = "peer"
		}
		t.Run(name, func(t *testing.T) {
			rt, executor, _ := newActivatedReceiptService(t, 1)
			issued := time.Now().Add(-3 * time.Minute).Truncate(time.Millisecond)
			expires := issued.Add(rt.receipt.policy.Retention)
			oldID := receiptOperationID(t, rt.receipt.epoch, issued, 0x41)
			old := publicReceiptContext(t, rt, 0x41, 1)
			old.OperationIds[0] = oldID.Bytes()
			if _, err := executor.PutVertices(t.Context(), &pb.PutVerticesRequest{
				Vertices: []*pb.Vertex{{Key: "old"}}, IfAbsent: true, ReceiptContext: old,
			}); err != nil {
				t.Fatal(err)
			}
			if _, _, err := rt.receipt.store.ObserveMany(nil, expires); err != nil {
				t.Fatal(err)
			}
			if rt.ReceiptStats().Entries != 0 {
				t.Fatal("expired row still consumes logical capacity")
			}
			confirmPhysical := func(expected mutationreceipt.ID) {
				t.Helper()
				err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
					cut, err := readTarpReceiptCut(view.Snapshot, view.Generation)
					if err != nil {
						return err
					}
					_, err = view.Snapshot.Get(append(tarpServiceKey(view.Generation, tarpReceiptRow), expected[:]...))
					if cut.count != 1 || err != nil {
						t.Fatalf("physical ledger has %d rows, expected %x: %v", cut.count, expected, err)
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			confirmPhysical(oldID)
			newID := receiptOperationID(t, rt.receipt.epoch, expires.Add(-time.Second), 0x42)
			sender := executor
			origin := rt
			if peer {
				cfg := durableRuntimeTestConfig(t.TempDir() + "/origin.db")
				cfg.NodeID = hlc.NodeID{0x44}
				cfg.Receipt.MaxEntries = 1
				cfg.Receipt.ClockHighWater = expires
				origin, sender, _ = newActivatedReceiptServiceWithConfig(t, cfg)
			}
			replacement := publicReceiptContext(t, origin, 0x42, 1)
			replacement.OperationIds[0] = newID.Bytes()
			if _, err := sender.PutVertices(t.Context(), &pb.PutVerticesRequest{
				Vertices: []*pb.Vertex{{Key: "new"}}, IfAbsent: true, ReceiptContext: replacement,
			}); err != nil {
				t.Fatalf("writer refused the only available slot: %v", err)
			}
			if peer {
				envelope := mustRetainedPayloads(t, origin.log)[0].Op.(*vertexPutReceiptEnvelope)
				wire, err := envelope.ReplicationMutation()
				if err != nil {
					t.Fatal(err)
				}
				if err := executor.ApplyMutation(t.Context(), wire); err != nil {
					t.Fatalf("peer writer refused the only available slot: %v", err)
				}
			}
			confirmPhysical(newID)
			additional := publicReceiptContext(t, rt, 0x43, 1)
			additional.OperationIds[0] = receiptOperationID(t, rt.receipt.epoch, expires, 0x43).Bytes()
			if _, err := executor.PutVertices(t.Context(), &pb.PutVerticesRequest{
				Vertices: []*pb.Vertex{{Key: "over-capacity"}}, IfAbsent: true, ReceiptContext: additional,
			}); connect.CodeOf(err) != connect.CodeResourceExhausted {
				t.Fatalf("writer exceeded physical capacity: %v", err)
			}
		})
	}
}
