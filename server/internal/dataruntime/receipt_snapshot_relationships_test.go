package dataruntime

import (
	"encoding/binary"
	"errors"
	"testing"

	"github.com/anaregdesign/lantern/core/mutationreceipt"
)

func TestVerifyReceiptSnapshotRelationshipsAcrossRuns(t *testing.T) {
	const receipts = 5_000
	active := mutationreceipt.Epoch{0x31}
	retired := mutationreceipt.Epoch{0x21}
	for _, test := range []struct {
		name   string
		change func(*mutationreceipt.SnapshotRelationship)
		want   error
	}{
		{name: "bindings can repeat across epochs", change: func(row *mutationreceipt.SnapshotRelationship) {
			row.Epoch = retired
		}},
		{name: "duplicate position", change: func(row *mutationreceipt.SnapshotRelationship) {
			row.ContribID[0] = 0xff
		}, want: mutationreceipt.ErrInvalidSnapshot},
		{name: "different original group counts", change: func(row *mutationreceipt.SnapshotRelationship) {
			row.Index, row.Count = 1, 2
			row.ContribID[0] = 0xff
		}, want: mutationreceipt.ErrInvalidSnapshot},
		{name: "duplicate contribution", change: func(row *mutationreceipt.SnapshotRelationship) {
			row.Group[0] = 0xff
		}, want: mutationreceipt.ErrInvalidSnapshot},
		{name: "retired group conflict", change: func(row *mutationreceipt.SnapshotRelationship) {
			row.Epoch, row.Index, row.Count = retired, 1, 2
			row.ContribID[0] = 0xff
		}, want: mutationreceipt.ErrInvalidRetiredCatalogSnapshot},
	} {
		t.Run(test.name, func(t *testing.T) {
			initial := mutationreceipt.SnapshotRelationship{
				Epoch: active, Group: mutationreceipt.GroupID{0x11}, Count: 1,
				ContribID: mutationreceipt.ContribID{0x12}, HasContrib: true,
			}
			last := initial
			test.change(&last)
			if test.want == mutationreceipt.ErrInvalidRetiredCatalogSnapshot {
				initial.Epoch = retired
			}
			err := verifyReceiptSnapshotRelationships(t.Context(), t.TempDir(), receipts+2, active, nil,
				func(record func(mutationreceipt.SnapshotRelationship) error) error {
					if err := record(initial); err != nil {
						return err
					}
					for index := uint32(1); index <= receipts; index++ {
						row := mutationreceipt.SnapshotRelationship{Epoch: active, Count: 1, HasContrib: true}
						binary.BigEndian.PutUint32(row.Group[12:], index)
						binary.BigEndian.PutUint32(row.ContribID[20:], index)
						if err := record(row); err != nil {
							return err
						}
					}
					return record(last)
				})
			if !errors.Is(err, test.want) {
				t.Fatalf("relationship verification = %v, want %v", err, test.want)
			}
		})
	}
}
