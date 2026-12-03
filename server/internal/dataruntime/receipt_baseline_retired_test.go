package dataruntime

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/proto"
)

func TestRetiredBaselineSpoolMatchesCanonicalUnion(t *testing.T) {
	selectedAt := time.UnixMilli(1_800_000_000_000)
	incomingAt := selectedAt.Add(3 * time.Hour)
	active := mutationreceipt.Config{Epoch: mutationreceipt.Epoch{0xf0}, Retention: time.Hour, MaxEntries: 512, MaxBytes: 1 << 20}

	evidence := func(t *testing.T, at time.Time, count, max int) mutationreceipt.RetiredCatalogSnapshot {
		t.Helper()
		state, _ := mustRetiredCatalogSnapshot(t, active, at.UnixMilli(), 0x11)
		member := &state.Epochs[0]
		member.Policy.MaxEntries = max
		config := mutationreceipt.Config{Epoch: member.Policy.Epoch, Retention: member.Policy.Retention, MaxEntries: max, MaxBytes: member.Policy.MaxBytes}
		checked, err := mutationreceipt.New(config)
		if err != nil {
			t.Fatal(err)
		}
		member.State.PolicyFingerprint = checked.PolicyFingerprint()
		template := member.State.Receipts[0]
		member.State.Receipts = make([]mutationreceipt.Receipt, count)
		for i := range member.State.Receipts {
			var nonce [24]byte
			binary.BigEndian.PutUint64(nonce[:], uint64(i+1))
			id, err := mutationreceipt.NewID(member.Policy.Epoch, at, nonce)
			if err != nil {
				t.Fatal(err)
			}
			row := template
			row.ID = id
			row.Group = mutationreceipt.GroupID{byte(i + 1), byte(at.Hour())}
			row.Result = fmt.Appendf(nil, "original-%d/%d", at.UnixMilli(), i)
			member.State.Receipts[i] = row
		}
		return state
	}

	for _, tc := range []struct {
		name     string
		edit     func(*mutationreceipt.Config, *mutationreceipt.RetiredCatalogSnapshot, *mutationreceipt.RetiredCatalogSnapshot)
		epochCap int
		rows     int
		wantErr  error
	}{
		{name: "distinct raw union prunes expired input before per-epoch capacity", epochCap: 1, rows: 1},
		{name: "identical operation folds", epochCap: 1, rows: 1, edit: func(_ *mutationreceipt.Config, selected, incoming *mutationreceipt.RetiredCatalogSnapshot) {
			*incoming = selected.Clone()
		}},
		{name: "raw aggregate capacity before pruning", epochCap: 1, rows: 1, wantErr: mutationreceipt.ErrRetiredCatalogCapacity,
			edit: func(active *mutationreceipt.Config, _, _ *mutationreceipt.RetiredCatalogSnapshot) {
				active.MaxEntries = 1
			}},
		{name: "stored group position conflict before pruning", epochCap: 200, rows: 160, wantErr: mutationreceipt.ErrInvalidSnapshot,
			edit: func(_ *mutationreceipt.Config, selected, incoming *mutationreceipt.RetiredCatalogSnapshot) {
				incoming.Epochs[0].State.Receipts[0].Group = selected.Epochs[0].State.Receipts[0].Group
			}},
		{name: "stored contribution conflict before pruning", epochCap: 200, rows: 160, wantErr: mutationreceipt.ErrInvalidSnapshot,
			edit: func(_ *mutationreceipt.Config, selected, incoming *mutationreceipt.RetiredCatalogSnapshot) {
				for _, state := range []*mutationreceipt.RetiredCatalogSnapshot{selected, incoming} {
					row := &state.Epochs[0].State.Receipts[0]
					row.Kind = mutationreceipt.AddEdge
					row.HasContrib = true
					row.ContribID = mutationreceipt.ContribID{0xc1}
				}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := active
			selected := evidence(t, selectedAt, tc.rows, tc.epochCap)
			incoming := evidence(t, incomingAt, 1, tc.epochCap)
			if tc.edit != nil {
				tc.edit(&policy, &selected, &incoming)
			}
			effective := time.UnixMilli(incoming.ClockHighWaterMillis)
			config, _, err := retiredCatalogConfig(policy, effective.UnixMilli())
			if err != nil {
				t.Fatal(err)
			}
			canonical, err := mutationreceipt.NewRetiredCatalogFromUnion(config, incoming, selected)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("reference union error = %v, want %v", err, tc.wantErr)
			}
			table := retiredBaselineSelectedTable(t, selected)
			spool, err := spoolRetiredBaselineUnion(t.Context(), filepath.Join(t.TempDir(), "spool"), policy, effective.UnixMilli(), incoming, nil, table)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("spooled union error = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr != nil {
				if spool != nil {
					t.Fatal("rejected union returned a spool")
				}
				return
			}
			t.Cleanup(func() { _ = spool.close() })
			want, err := canonical.Snapshot(effective)
			if err != nil {
				t.Fatal(err)
			}
			highWater, epochCount, receiptCount := spool.Metadata()
			got := mutationreceipt.RetiredCatalogSnapshot{Version: 1, ClockHighWaterMillis: highWater}
			for epoch, err := range spool.Epochs(t.Context()) {
				if err != nil {
					t.Fatal(err)
				}
				member := mutationreceipt.RetiredEpochSnapshot{Policy: epoch.Policy, State: mutationreceipt.Snapshot{
					Version: 1, Epoch: epoch.Policy.Epoch, PolicyFingerprint: epoch.Fingerprint, ClockHighWaterMillis: highWater,
				}}
				for row, err := range epoch.Rows {
					if err != nil {
						t.Fatal(err)
					}
					member.State.Receipts = append(member.State.Receipts, row)
				}
				got.Epochs = append(got.Epochs, member)
			}
			if epochCount != 1 || receiptCount != 1 || !reflect.DeepEqual(got, want) {
				t.Fatalf("spooled union = %+v, want %+v", got, want)
			}
		})
	}
}

func TestRetiredBaselineSpoolClosesAttempt(t *testing.T) {
	policy := mutationreceipt.Config{Epoch: mutationreceipt.Epoch{0xf0}, Retention: time.Hour, MaxEntries: 32, MaxBytes: 1 << 20}
	state, _ := mustRetiredCatalogSnapshot(t, policy, time.Now().UnixMilli(), 0x31)
	table := retiredBaselineSelectedTable(t, state)
	spool, err := spoolRetiredBaselineUnion(t.Context(), filepath.Join(t.TempDir(), "spool"), policy, state.ClockHighWaterMillis, state, nil, table)
	if err != nil {
		t.Fatal(err)
	}
	if err := spool.close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(spool.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("spool remains after attempt = %v", err)
	}
}

func TestRetiredBaselineSpoolReclaimPreservesUnownedDirectory(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "operator-data")
	if err := os.WriteFile(file, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := reclaimRetiredBaselineSpool(dir); err == nil {
		t.Fatal("nonempty workspace with no Lantern owner was accepted")
	}
	if raw, err := os.ReadFile(file); err != nil || string(raw) != "keep" {
		t.Fatalf("unowned workspace data changed: %q, %v", raw, err)
	}
}

func retiredBaselineSelectedTable(t *testing.T, state mutationreceipt.RetiredCatalogSnapshot) *tarpReceiptTable {
	t.Helper()
	db, err := tarp.Open(filepath.Join(t.TempDir(), "selected"), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	table := &tarpReceiptTable{gen: 1, cut: tarpReceiptCut{highWater: state.ClockHighWaterMillis}}
	var batch tarp.WriteBatch
	for _, member := range state.Epochs {
		p := member.Policy
		config := mutationreceipt.Config{
			Epoch: p.Epoch, Retention: p.Retention, MaxEntries: p.MaxEntries, MaxBytes: p.MaxBytes,
		}
		policy, err := proto.Marshal(receiptSnapshotPolicy(config, member.State.PolicyFingerprint))
		if err != nil {
			t.Fatal(err)
		}
		batch.Put(append(tarpServiceKey(table.gen, tarpRetiredPolicy), p.Epoch[:]...), policy)
		for _, row := range member.State.Receipts {
			raw, err := encodeTarpReceipt(row)
			if err != nil {
				t.Fatal(err)
			}
			key := append(append(tarpServiceKey(table.gen, tarpRetiredRow), p.Epoch[:]...), row.ID[:]...)
			batch.Put(key, raw)
		}
	}
	if err := db.Apply(&batch); err != nil {
		t.Fatal(err)
	}
	table.snap, err = db.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = table.snap.Close() })
	return table
}
