package dataruntime

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/requestbudget"
	"github.com/anaregdesign/lantern/server/internal/security"
)

func TestStoredReceiptStatusAdmitsRequestShapeBeforeRead(t *testing.T) {
	runtime, executor, confirmed, retired := newDurableReceiptStatusFixture(t)
	missing := receiptOperationID(t, runtime.receipt.epoch, time.Now().Add(-time.Second), 0x39)
	receipts := [][]byte{confirmed.Bytes(), missing.Bytes(), retired.Bytes()}
	ids := make([][]byte, MaxReceiptStatusBatchSize)
	for i := range ids {
		ids[i] = receipts[i%len(receipts)]
	}
	req := &pb.GetReceiptStatusesRequest{OperationIds: ids}
	want := uint64(MaxReceiptStatusBatchSize)*(receiptStatusPositionBytes+receiptStatusReplyBytes) + receiptStatusRowWork
	const confirmedState = pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED

	for _, test := range []struct {
		name    string
		allowed bool
	}{
		{"Refusal", false},
		{"ExactActiveAbsentRetiredAndDuplicates", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var reservations, refunds []uint64
			ctx := requestbudget.WithResponseWorkspace(t.Context(), func(uint64) error {
				t.Fatal("stored status missed the paired workspace")
				return nil
			}, requestbudget.ResponseWorkspace{
				Reserve: func(n uint64) error {
					reservations = append(reservations, n)
					if !test.allowed {
						return connect.NewError(connect.CodeResourceExhausted, context.Canceled)
					}
					return nil
				},
				Finish: func(n uint64) error {
					refunds = append(refunds, n)
					return nil
				},
			})
			committedBefore := runtime.ReceiptStats()
			res, err := executor.GetReceiptStatuses(ctx, req)
			if len(reservations) != 1 || reservations[0] != want || len(refunds) != 1 {
				t.Fatalf("workspace reserve=%v finish=%v, want one reserve of %d and one finish", reservations, refunds, want)
			}
			if !test.allowed {
				if res != nil || connect.CodeOf(err) != connect.CodeResourceExhausted || refunds[0] != 0 || runtime.ReceiptStats() != committedBefore {
					t.Fatalf("refused receipt status read or retained state: %v, %v, %v", res, err, refunds)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if refunds[0] != uint64(len(ids))*receiptStatusReplyBytes || len(res.GetStatuses()) != len(ids) {
				t.Fatalf("retained work = %v, statuses = %d", refunds, len(res.GetStatuses()))
			}
			for i, status := range res.GetStatuses() {
				if !bytes.Equal(status.GetOperationId(), ids[i]) {
					t.Fatalf("status %d lost request identity", i)
				}
				switch i % len(receipts) {
				case 0:
					if status.GetState() != confirmedState || status.GetReceipt().GetOriginalResult().GetDeleteEdgeExisted() {
						t.Fatalf("status %d lost active original: %v", i, status)
					}
				case 1:
					if status.GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_NOT_YET_OBSERVED || status.GetReceipt() != nil {
						t.Fatalf("status %d lost absent classification: %v", i, status)
					}
				case 2:
					if status.GetState() != confirmedState || !status.GetReceipt().GetOriginalResult().GetDeleteEdgeExisted() {
						t.Fatalf("status %d lost retired original: %v", i, status)
					}
				}
			}
		})
	}
}

func TestStoredReceiptStatusAdmitsMaximumHistoricalResource(t *testing.T) {
	const head = "private:head"
	tail := strings.Repeat("x", mutationreceipt.MaxResourceIdentityBytes-len(head))
	runtime, executor, _, retired := newDurableReceiptStatusFixtureWithResource(t, mutationreceipt.ResourceIdentity{Key: tail, Head: head})
	absent := receiptOperationID(t, runtime.receipt.epoch, time.Now().Add(-time.Second), 0x39)
	var charges []uint64
	ctx := requestbudget.WithResponseMaterialization(t.Context(), func(n uint64) error {
		charges = append(charges, n)
		return nil
	})
	for _, id := range []mutationreceipt.ID{retired, absent} {
		out, err := executor.GetReceiptStatus(ctx, &pb.GetReceiptStatusRequest{OperationId: id.Bytes()})
		if err != nil {
			t.Fatal(err)
		}
		if id == retired && (out.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
			!out.GetStatus().GetReceipt().GetOriginalResult().GetDeleteEdgeExisted()) {
			t.Fatal("wide historical provenance changed the original reply")
		}
		if id == absent && out.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_NOT_YET_OBSERVED {
			t.Fatal("absent status changed")
		}
	}
	if len(charges) != 2 || charges[0] != charges[1] {
		t.Fatalf("fixed work admission leaked row absence/width: %v", charges)
	}

	// Exercise the actual checked rows under the same scoped access while
	// retaining no provenance. Deny both missing and unauthorized originals.
	for _, id := range []mutationreceipt.ID{retired, absent} {
		p := receiptStatusProjection{
			observations: make([]mutationreceipt.Observation, 1),
			access: dataAccessFixture(t, []security.PermissionRule{
				dataAccessRule("unrelated", security.VertexRead, "unrelated:"),
			}),
		}
		err := executor.withCommittedView(func() error {
			return runtime.tarp.visitReceiptStatuses(t.Context(), runtime.receipt, []mutationreceipt.ID{id}, time.Now(), false, p.observe)
		})
		if err != nil || !p.denied || p.observations[0].Receipt.Resource != (mutationreceipt.ResourceIdentity{}) {
			t.Fatalf("protected status escaped the whole-request denial: %v", err)
		}
	}
}
