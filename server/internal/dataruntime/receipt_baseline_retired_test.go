package dataruntime

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
	"weak"

	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/proto"
)

func TestRetiredBaselinePullReleasesConsumedOriginal(t *testing.T) {
	var slot retiredBaselineRecord
	var original weak.Pointer[byte]
	emit := func(yield func(retiredBaselineRecord, error) bool) bool {
		row := retiredBaselineRecord{}
		row.receipt.Result = make([]byte, 1<<20)
		original = weak.Make(&row.receipt.Result[0])
		return yield(row, nil)
	}
	terminal := errors.New("retired spool terminal verification failed")
	next, stop := pullRetiredBaselineRows(func(yield func(retiredBaselineRecord, error) bool) {
		if !emit(yield) {
			return
		}
		runtime.GC()
		if original.Value() != nil {
			t.Error("pull retained the consumed Original during producer advance")
		}
		yield(retiredBaselineRecord{}, terminal)
	}, &slot)
	defer stop()
	if err, ok := next(); !ok || err != nil || len(slot.receipt.Result) != 1<<20 {
		t.Fatalf("first lookahead: present=%t, result bytes=%d, err=%v", ok, len(slot.receipt.Result), err)
	}
	slot = retiredBaselineRecord{}
	if err, ok := next(); !ok || !errors.Is(err, terminal) {
		t.Fatalf("terminal seal error: present=%t, err=%v", ok, err)
	}
}

func TestRetiredBaselineWriterIsolatesWideReceipt(t *testing.T) {
	ctx := t.Context()
	at := time.UnixMilli(1_800_000_000_000)
	active := mutationreceipt.Config{Epoch: mutationreceipt.Epoch{0xf0}, Retention: time.Hour, MaxEntries: 8, MaxBytes: 8 << 20}
	retired := active
	retired.Epoch = mutationreceipt.Epoch{0x11}
	keys := []string{"narrow", strings.Repeat("w", 4<<20)}
	decision := receiptVertexDeleteRecoveryEnvelope(t, retired, 0x11, 1, at.UnixNano(), at.Add(time.Hour), keys)
	spool, err := newRetiredBaselineSpool(ctx, filepath.Join(t.TempDir(), "spool"), at.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = spool.close() })
	writer := retiredBaselineWriter{spool: spool, active: active, pending: make(map[string]uint32)}
	var widths [2]int
	for i, row := range decision.Receipts {
		row.Resource = mutationreceipt.ResourceIdentity{Key: keys[i]}
		if err := mutationreceipt.ValidateActiveSnapshotRow(retired, at.UnixMilli(), row); err != nil {
			t.Fatal(err)
		}
		raw, err := encodeTarpReceipt(row)
		if err != nil {
			t.Fatal(err)
		}
		widths[i] = len(raw)
		if err := writer.add(ctx, retiredBaselineRecord{row, tarpRetiredEpochPolicy(retired), decision.PolicyFingerprint}); err != nil {
			t.Fatal(err)
		}
		if i == 0 && (writer.batch.Len() != 3 || spool.db.Stats().WriteCommits != 0) {
			t.Fatal("narrow receipt and its relationships did not stay pending before lookahead")
		}
	}
	stats := spool.db.Stats()
	if widths[0] >= 1<<20 || widths[1] <= 4<<20 || stats.WriteCommits != 2 || stats.WrittenRecords != 5 {
		t.Fatalf("narrow/wide encodes=%v bytes, commits=%d records=%d; want distinct commits with one shared group",
			widths, stats.WriteCommits, stats.WrittenRecords)
	}
}

func TestRetiredBaselineWriterReservesRelationshipAndPolicyCapacity(t *testing.T) {
	at := time.UnixMilli(1_800_000_000_000)
	active := mutationreceipt.Config{Epoch: mutationreceipt.Epoch{0xf0}, Retention: time.Hour, MaxEntries: 64, MaxBytes: 2 << 20}
	newWriter := func(t *testing.T) (*retiredBaselineWriter, retiredBaselineRecord) {
		t.Helper()
		state, _ := mustRetiredCatalogSnapshot(t, active, at.UnixMilli(), 0x11)
		member := state.Epochs[0]
		spool, err := newRetiredBaselineSpool(t.Context(), filepath.Join(t.TempDir(), "spool"), at.UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = spool.close() })
		return &retiredBaselineWriter{spool: spool, active: active, pending: make(map[string]uint32)},
			retiredBaselineRecord{member.State.Receipts[0], member.Policy, member.State.PolicyFingerprint}
	}
	t.Run("relationship slots", func(t *testing.T) {
		writer, record := newWriter(t)
		for i := range 43 {
			id, err := mutationreceipt.NewID(record.policy.Epoch, at, [24]byte{byte(i + 1)})
			if err != nil {
				t.Fatal(err)
			}
			record.receipt.ID, record.receipt.Group = id, mutationreceipt.GroupID{byte(i + 1)}
			if i == 42 {
				record.receipt.Kind = mutationreceipt.AddEdge
				record.receipt.HasContrib, record.receipt.ContribID = true, mutationreceipt.ContribID{1}
			}
			if err := writer.add(t.Context(), record); err != nil {
				t.Fatal(err)
			}
		}
		stats := writer.spool.db.Stats()
		if stats.WriteCommits != 1 || stats.WrittenRecords != 126 || writer.batch.Len() != 4 {
			t.Fatalf("committed %d records in %d writes, pending %d; want a 126-slot page before the four-edit receipt",
				stats.WrittenRecords, stats.WriteCommits, writer.batch.Len())
		}
	})
	t.Run("epoch policy bytes", func(t *testing.T) {
		writer, record := newWriter(t)
		record.receipt.Resource.Key = strings.Repeat("x", (1<<20)-304)
		if err := writer.add(t.Context(), record); err != nil {
			t.Fatal(err)
		}
		if writer.batchBytes < (1<<20)-64 || writer.batchBytes >= 1<<20 || writer.batch.Len() != 3 {
			t.Fatalf("fixture did not leave a nearly full page: %d bytes, %d entries", writer.batchBytes, writer.batch.Len())
		}
		if err := writer.finishEpoch(t.Context()); err != nil {
			t.Fatal(err)
		}
		stats := writer.spool.db.Stats()
		if stats.WriteCommits != 1 || stats.WrittenRecords != 3 || writer.batch.Len() != 1 {
			t.Fatalf("committed %d records in %d writes, pending %d; want the receipt flushed before adding its policy",
				stats.WrittenRecords, stats.WriteCommits, writer.batch.Len())
		}
	})
}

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
