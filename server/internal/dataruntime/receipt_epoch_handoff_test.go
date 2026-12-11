package dataruntime

import (
	"context"
	"errors"
	"iter"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

func TestPrepareStoppedReceiptHandoff(t *testing.T) {
	frozenAt := time.UnixMilli(1_800_000_000_000)
	handoffAt := frozenAt.Add(30 * time.Minute)
	predecessor := mutationreceipt.Config{
		Epoch: mutationreceipt.Epoch{0x21}, Retention: time.Hour, MaxEntries: 8, MaxBytes: 1 << 20,
	}
	successor := mutationreceipt.Config{
		Epoch: mutationreceipt.Epoch{0x41}, Retention: 4 * time.Hour, MaxEntries: 3, MaxBytes: 1 << 20,
	}
	retiredPolicy := predecessor
	retiredPolicy.Epoch = mutationreceipt.Epoch{0x11}
	retiredPolicy.Retention = 2 * time.Hour
	row := func(policy mutationreceipt.Config, at time.Time, nonce byte) mutationreceipt.Receipt {
		t.Helper()
		id, err := mutationreceipt.NewID(policy.Epoch, at, [24]byte{nonce})
		if err != nil {
			t.Fatal(err)
		}
		return mutationreceipt.Receipt{
			Intent: mutationreceipt.Intent{
				ID: id, Group: mutationreceipt.GroupID{nonce}, Count: 1,
				Kind: mutationreceipt.AddEdge, Digest: mutationreceipt.IntentDigest([]byte{nonce}),
				HasContrib: true, ContribID: mutationreceipt.ContribID{nonce},
				Resource: mutationreceipt.ResourceIdentity{Key: "data:from", Head: "data:to"},
			},
			DeadlineMillis: at.Add(policy.Retention).UnixMilli(),
			Result:         []byte{0x00, nonce, 0xff},
		}
	}
	expired := row(predecessor, handoffAt.Add(-predecessor.Retention), 1)
	local := row(predecessor, frozenAt, 2)
	donorOnly := row(predecessor, frozenAt, 3)
	retired := row(retiredPolicy, frozenAt, 4)
	db, err := graphstore.Open(t.Context(), t.TempDir(), [16]byte{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	newStore := func(config mutationreceipt.Config) *mutationreceipt.Store {
		t.Helper()
		store, err := mutationreceipt.New(config)
		if err != nil {
			t.Fatal(err)
		}
		return store
	}
	cut := tarpReceiptCut{
		epoch: predecessor.Epoch, policy: newStore(predecessor).PolicyFingerprint(),
		endpoint: [16]byte{1}, highWater: frozenAt.UnixMilli(),
	}
	if err := stageTarpActiveReceipts(t.Context(), target, predecessor, &cut,
		func(yield func(mutationreceipt.Receipt, error) bool) {
			if yield(expired, nil) {
				yield(local, nil)
			}
		}); err != nil {
		t.Fatal(err)
	}
	merge := func(visit func(retiredBaselineRecord, bool, bool) error) error {
		return visit(retiredBaselineRecord{retired, tarpRetiredEpochPolicy(retiredPolicy),
			newStore(retiredPolicy).PolicyFingerprint()}, true, true)
	}
	oldSpool, err := spoolRetiredBaselineRows(t.Context(), db, predecessor, cut.highWater, merge)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(oldSpool.stage(t.Context(), target, &cut), oldSpool.Close()); err != nil {
		t.Fatal(err)
	}
	if err := target.Apply(func(gen uint64, writer graphstore.Writer) error {
		writer.Put(tarpServiceKey(gen, tarpReceiptManifest), cut.encode())
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := target.Publish(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	frozen, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = frozen.Close() })

	graph := &handoffTestGraphSource{}
	donor := func(policy mutationreceipt.Config, rows ...mutationreceipt.Receipt) ReceiptWholeStateCapture {
		t.Helper()
		policy.ClockHighWater = handoffAt
		active, err := newStore(policy).Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		want := ReceiptWholeStateCapture{
			Policy: policy, GraphSource: graph, Receipts: active,
			Retired: mutationreceipt.RetiredCatalogSnapshot{Version: 1, ClockHighWaterMillis: handoffAt.UnixMilli()},
		}
		old, err := newStore(predecessor).Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		metadata := want.Retired
		metadata.Epochs = []mutationreceipt.RetiredEpochSnapshot{{Policy: tarpRetiredEpochPolicy(predecessor), State: old}}
		want.RetiredSource = &SealedRetiredReceiptSource{
			active: policy.Epoch, graph: graph, metadata: metadata, total: uint64(len(rows)), counts: []uint64{uint64(len(rows))},
			rows: func(context.Context) iter.Seq2[*pb.SnapshotResponse, error] {
				return func(yield func(*pb.SnapshotResponse, error) bool) {
					for _, row := range rows {
						wire, err := receiptSnapshotRow(row)
						if !yield(&pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Receipt{Receipt: wire}}, err) || err != nil {
							return
						}
					}
				}
			},
		}
		return want
	}

	for _, test := range []struct {
		name  string
		limit int
		donor func(mutationreceipt.Config) *ReceiptWholeStateCapture
		want  []mutationreceipt.Receipt
		err   error
	}{
		{name: "frozen donor prunes the deadline boundary before budgeting", limit: 2, want: []mutationreceipt.Receipt{retired, local}},
		{name: "receiver merges and coalesces exact originals", limit: 3, want: []mutationreceipt.Receipt{retired, local, donorOnly},
			donor: func(policy mutationreceipt.Config) *ReceiptWholeStateCapture {
				capture := donor(policy, local, donorOnly)
				return &capture
			}},
		{name: "receiver refuses conflicting duplicate result", limit: 3, err: mutationreceipt.ErrInvalidRetiredCatalogSnapshot,
			donor: func(policy mutationreceipt.Config) *ReceiptWholeStateCapture {
				changed := local
				changed.Result = []byte("different Original")
				capture := donor(policy, changed)
				return &capture
			}},
		{name: "receiver refuses combined overflow", limit: 2, err: mutationreceipt.ErrRetiredCatalogCapacity,
			donor: func(policy mutationreceipt.Config) *ReceiptWholeStateCapture {
				capture := donor(policy, local, donorOnly)
				return &capture
			}},
	} {
		t.Run(test.name, func(t *testing.T) {
			policy := successor
			policy.MaxEntries = test.limit
			var source *ReceiptWholeStateCapture
			if test.donor != nil {
				source = test.donor(policy)
			}
			result, err := PrepareStoppedReceiptHandoff(t.Context(), db, frozen, predecessor, policy, handoffAt.UnixMilli(), source)
			if !errors.Is(err, test.err) {
				t.Fatalf("prepare stopped handoff error = %v, want %v", err, test.err)
			}
			if test.err != nil {
				if result.RetiredSpool != nil {
					t.Fatal("refused handoff returned a spool")
				}
				return
			}
			defer func() { _ = result.RetiredSpool.Close() }()
			if result.Receipts.Epoch != policy.Epoch || result.Receipts.PolicyFingerprint != newStore(policy).PolicyFingerprint() ||
				result.Receipts.ClockHighWaterMillis != handoffAt.UnixMilli() || len(result.Receipts.Receipts) != 0 ||
				result.ActiveSource != nil || result.RetiredSource != nil || source != nil && result.GraphSource != source.GraphSource {
				t.Fatalf("stopped handoff metadata = %+v", result)
			}
			clock, epochs, count := result.RetiredSpool.Metadata()
			if clock != handoffAt.UnixMilli() || epochs != 2 || count != uint64(len(test.want)) {
				t.Fatalf("retired metadata = %d/%d/%d", clock, epochs, count)
			}
			i := 0
			for epoch, err := range result.RetiredSpool.Epochs(t.Context()) {
				if err != nil {
					t.Fatal(err)
				}
				original := predecessor
				if epoch.Policy.Epoch == retiredPolicy.Epoch {
					original = retiredPolicy
				}
				if epoch.Policy != tarpRetiredEpochPolicy(original) || epoch.Fingerprint != newStore(original).PolicyFingerprint() {
					t.Fatalf("changed original policy: %+v", epoch.Policy)
				}
				for got, err := range epoch.Rows {
					if err != nil {
						t.Fatal(err)
					}
					if i >= len(test.want) || !sameReceiptWALDecision(got, test.want[i]) {
						t.Fatalf("retired row %d changed: %+v", i, got)
					}
					i++
				}
			}
			if i != len(test.want) {
				t.Fatalf("retired %d rows, want %d", i, len(test.want))
			}
			staged, err := db.BeginGeneration()
			if err != nil {
				t.Fatal(err)
			}
			defer staged.Abort()
			next := tarpReceiptCut{epoch: result.Receipts.Epoch, policy: result.Receipts.PolicyFingerprint, highWater: clock}
			if err := stageTarpActiveReceipts(t.Context(), staged, result.Policy, &next,
				receiptBaselineActiveRows(t.Context(), result.Receipts, result.ActiveSource)); err != nil {
				t.Fatal(err)
			}
			if err := result.RetiredSpool.stage(t.Context(), staged, &next); err != nil {
				t.Fatal(err)
			}
			seal, err := sealTarpReceiptLedger(t.Context(), staged, result.Policy, next, true)
			if err != nil || !seal.Matches(staged, staged.ID(), tarpReceiptLedgerFamilies[:]...) {
				t.Fatalf("successor ledger seal = %+v, %v", seal, err)
			}
		})
	}
	if _, err := PrepareStoppedReceiptHandoff(t.Context(), db, frozen, predecessor, successor, frozenAt.UnixMilli()-1, nil); !errors.Is(err, mutationreceipt.ErrRetiredCatalogClockRollback) {
		t.Fatalf("invalid handoff clock = %v", err)
	}
	if db.CommittedRevision() != frozen.Revision {
		t.Fatal("preparing handoff changed the selected revision")
	}
}

type handoffTestGraphSource struct {
	ReceiptBaselineGraphSource
}
