package dataruntime

import (
	"bytes"
	"crypto/sha256"
	"slices"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/server/internal/security"
)

func TestCurrentReceiptOutputBindsOriginalAndBlindProjection(t *testing.T) {
	id := receiptOperationID(t, mutationreceipt.Epoch{1}, time.Now(), 1)
	original := mutationreceipt.Observation{
		Status: mutationreceipt.Confirmed,
		Receipt: mutationreceipt.Receipt{
			Intent: mutationreceipt.Intent{
				ID: id, Group: mutationreceipt.GroupID{1}, Count: 1, Kind: mutationreceipt.AddEdge,
				Resource: mutationreceipt.ResourceIdentity{Key: "orders:a", Head: "orders:b"},
			},
			Result: []byte{0x7f, 128, 0, 0},
		},
	}
	raw, err := encodeTarpReceipt(original.Receipt)
	if err != nil {
		t.Fatal(err)
	}
	r, details := receiptOutputResource(original, sha256.Sum256(raw))
	if r.Kind != security.OutputReceipt || r.Key != "orders:a" || r.Head != "orders:b" || r.Provenance == [32]byte{} ||
		!slices.Equal(r.Actions, []security.Action{security.EdgeAdd}) ||
		!slices.Equal(details, []security.Action{security.ReceiptRead, security.EdgeRead}) {
		t.Fatal("receipt authority projection", r, details)
	}
	changed := original
	changed.Receipt.Result = bytes.Clone(original.Receipt.Result)
	changed.Receipt.Result[3]++
	changedRaw, err := encodeTarpReceipt(changed.Receipt)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := receiptOutputResource(changed, sha256.Sum256(changedRaw))
	if c.Provenance == r.Provenance {
		t.Fatal("original encoded nonfinite result lost")
	}

	for _, status := range []mutationreceipt.Status{mutationreceipt.NotYetObserved, mutationreceipt.NoLongerProvable} {
		r, details := receiptOutputResource(mutationreceipt.Observation{Status: status}, [32]byte{1})
		if !slices.Equal(r.Actions, []security.Action{security.ReceiptRead, security.VertexRead, security.EdgeRead}) || len(details) != 0 {
			t.Fatal("unknown receipt disclosed without whole-domain read")
		}
	}
	original.Receipt.Kind = mutationreceipt.Kind(255)
	r, _ = receiptOutputResource(original, [32]byte{1})
	if len(r.Actions) != 0 {
		t.Fatal("unknown original kind selected an action")
	}
}
