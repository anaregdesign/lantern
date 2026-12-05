package mutationreceipt

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
)

var testStart = time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC)

func testStore(t testing.TB, maxEntries int, maxBytes uint64) *Store {
	t.Helper()
	s, err := New(Config{
		Epoch:      Epoch{1},
		Retention:  time.Hour,
		MaxEntries: maxEntries,
		MaxBytes:   maxBytes,
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func testIntent(t testing.TB, seed byte, issued time.Time, group GroupID, index, count uint32) Intent {
	t.Helper()
	id, err := NewID(Epoch{1}, issued, [24]byte{seed})
	if err != nil {
		t.Fatal(err)
	}
	return Intent{ID: id, Group: group, Index: index, Count: count, Kind: PutVertex, Digest: IntentDigest([]byte{seed})}
}

func numberedIntent(t testing.TB, serial uint32, issued time.Time) Intent {
	t.Helper()
	var random [24]byte
	random[0] = 1
	binary.BigEndian.PutUint32(random[1:5], serial)
	id, err := NewID(Epoch{1}, issued, random)
	if err != nil {
		t.Fatal(err)
	}
	var group GroupID
	group[0] = 1
	binary.BigEndian.PutUint32(group[1:5], serial)
	return Intent{ID: id, Group: group, Count: 1, Kind: PutVertex, Digest: IntentDigest(random[:5])}
}

func commitTestBatch(t testing.TB, s *Store, now time.Time, intents []Intent, results [][]byte) {
	t.Helper()
	tx, err := s.Begin(now)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()
	class, _, err := tx.Classify(intents)
	if err != nil || class != Fresh {
		t.Fatalf("Classify = %v, %v, want Fresh", class, err)
	}
	if err := tx.Reserve(results); err != nil {
		t.Fatal(err)
	}
	if err := tx.Stage(); err != nil {
		t.Fatal(err)
	}
	tx.Commit()
}

func committedTestReceipts(intents []Intent, results [][]byte, retention time.Duration) []Receipt {
	receipts := make([]Receipt, len(intents))
	for i, intent := range intents {
		_, issued, _ := intent.ID.parts()
		receipts[i] = Receipt{
			Intent:         intent,
			Result:         append([]byte(nil), results[i]...),
			DeadlineMillis: issued + retention.Milliseconds(),
		}
	}
	return receipts
}

func TestStoreEdgeContributionDeleteRetainsPresentFalseAndAddBinding(t *testing.T) {
	s := testStore(t, 3, 1000)
	target := ContribID{9}
	add := testIntent(t, 1, testStart, GroupID{1}, 0, 1)
	add.Kind, add.HasContrib, add.ContribID = AddEdge, true, target
	commitTestBatch(t, s, testStart, []Intent{add}, [][]byte{{1, 2, 3, 4}})

	deletion := testIntent(t, 2, testStart, GroupID{2}, 0, 1)
	deletion.Kind = DeleteEdgeContribution
	deletion.Digest = IntentDigest([]byte("tail/head/target-9"))
	tx, err := s.Begin(testStart)
	if err != nil {
		t.Fatal(err)
	}
	if class, _, err := tx.Classify([]Intent{deletion}); err != nil || class != Fresh {
		tx.Abort()
		t.Fatalf("classification with Add's target ID = %v, %v", class, err)
	}
	for _, bad := range [][]byte{nil, {}, {2}} {
		if err := tx.Reserve([][]byte{bad}); !errors.Is(err, ErrInvalidBatch) {
			tx.Abort()
			t.Fatalf("invalid original result %v = %v", bad, err)
		}
	}
	if err := tx.Reserve([][]byte{{0}}); err != nil {
		tx.Abort()
		t.Fatal(err)
	}
	if err := tx.ReplaceReservedResults([][]byte{{2}}); !errors.Is(err, ErrInvalidBatch) {
		tx.Abort()
		t.Fatalf("invalid replacement result = %v", err)
	}
	if err := tx.Stage(); err != nil {
		tx.Abort()
		t.Fatal(err)
	}
	tx.Commit()

	tx, err = s.Begin(testStart)
	if err != nil {
		t.Fatal(err)
	}
	class, receipts, err := tx.Classify([]Intent{deletion})
	tx.Abort()
	if err != nil || class != Duplicate || len(receipts) != 1 ||
		!bytes.Equal(receipts[0].Result, []byte{0}) {
		t.Fatalf("original false result missing on retry: %v, %+v, %v", class, receipts, err)
	}
	changed := deletion
	changed.Digest = IntentDigest([]byte("tail/head/other-target"))
	tx, err = s.Begin(testStart)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = tx.Classify([]Intent{changed})
	tx.Abort()
	if !errors.Is(err, ErrIntentConflict) {
		t.Fatalf("changed target digest = %v, want conflict", err)
	}
	if status, receipt, err := s.Lookup(add.ID, testStart); err != nil || status != Confirmed ||
		receipt.ContribID != target {
		t.Fatalf("deletion changed Add reverse binding: %v, %+v, %v", status, receipt, err)
	}
}

func TestStoreEdgeContributionDeleteCommittedResultsRequirePresence(t *testing.T) {
	s := testStore(t, 1, 1000)
	item := testIntent(t, 1, testStart, GroupID{1}, 0, 1)
	item.Kind = DeleteEdgeContribution
	for _, bad := range [][]byte{nil, {}, {2}} {
		rows := committedTestReceipts([]Intent{item}, [][]byte{bad}, time.Hour)
		if err := s.ValidateCommitted(rows, testStart.UnixMilli()); !errors.Is(err, ErrInvalidBatch) {
			t.Fatalf("committed absent/invalid original result %v = %v", bad, err)
		}
	}
	rows := committedTestReceipts([]Intent{item}, [][]byte{{0}}, time.Hour)
	if err := s.ValidateCommitted(rows, testStart.UnixMilli()); err != nil {
		t.Fatalf("committed present-false result = %v", err)
	}
}

func TestStoreReplaceReservedResults(t *testing.T) {
	s := testStore(t, 2, 1000)
	group := GroupID{0x44}
	intents := []Intent{
		testIntent(t, 1, testStart, group, 0, 2),
		testIntent(t, 2, testStart, group, 1, 2),
	}
	tx, err := s.Begin(testStart)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()
	if classification, _, err := tx.Classify(intents); err != nil || classification != Fresh {
		t.Fatalf("Classify = (%v, %v), want Fresh", classification, err)
	}
	if err := tx.Reserve([][]byte{{0}, {0}}); err != nil {
		t.Fatal(err)
	}
	wantBytes := (Receipt{Intent: intents[0], Result: []byte{0}}).LogicalBytes() +
		(Receipt{Intent: intents[1], Result: []byte{0}}).LogicalBytes()
	if entries, bytes, err := tx.ReservedUsage(); err != nil || entries != 2 || bytes != wantBytes {
		t.Fatalf("reserved usage = %d, %d, %v", entries, bytes, err)
	}
	if err := tx.ReplaceReservedResults([][]byte{{1}, {2}}); err != nil {
		t.Fatal(err)
	}
	if err := tx.ReplaceReservedResults([][]byte{{1}, {2, 3}}); !errors.Is(err, ErrInvalidBatch) {
		t.Fatalf("length-changing replacement = %v, want ErrInvalidBatch", err)
	}
	if entries, bytes, err := tx.ReservedUsage(); err != nil || entries != 2 || bytes != wantBytes {
		t.Fatalf("replacement changed reserved usage: %d, %d, %v", entries, bytes, err)
	}
	if err := tx.Stage(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := tx.ReservedUsage(); !errors.Is(err, ErrTransactionState) {
		t.Fatalf("staged transaction returned a new reservation: %v", err)
	}
	receipts, err := tx.StagedReceipts()
	if err != nil {
		t.Fatal(err)
	}
	if string(receipts[0].Result) != string([]byte{1}) || string(receipts[1].Result) != string([]byte{2}) {
		t.Fatalf("staged results = %v, want [[1] [2]]", receipts)
	}
	tx.Commit()
}

func TestStoreRetainsOriginalBatchResultsAndRejectsChangedIntent(t *testing.T) {
	s := testStore(t, 2, 1000)
	group := GroupID{8}
	items := []Intent{
		testIntent(t, 1, testStart, group, 0, 2),
		testIntent(t, 2, testStart, group, 1, 2),
	}
	if status, _, err := s.Lookup(items[0].ID, testStart); err != nil || status != NotYetObserved {
		t.Fatalf("new ID lookup = %v, %v", status, err)
	}
	results := [][]byte{[]byte("applied"), []byte("condition-not-met")}
	commitTestBatch(t, s, testStart, items, results)
	results[0][0] = 'X'
	got := s.Stats()
	if got.Entries != 2 || got.OldestDeadlineMillis != testStart.Add(time.Hour).UnixMilli() {
		t.Fatalf("stats = %+v", got)
	}
	if got.Bytes != 2*receiptFixedBytes+uint64(len(results[0])+len(results[1])) {
		t.Fatalf("accounted bytes = %d", got.Bytes)
	}
	tx, err := s.Begin(testStart.Add(10 * time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	class, receipts, err := tx.Classify(items)
	if err != nil || class != Duplicate || string(receipts[0].Result) != "applied" ||
		string(receipts[1].Result) != "condition-not-met" {
		t.Fatalf("duplicate = %v, %+v, %v", class, receipts, err)
	}
	receipts[0].Result[0] = 'Y'
	tx.Abort()
	if status, receipt, err := s.Lookup(items[0].ID, testStart.Add(11*time.Minute)); err != nil || status != Confirmed || string(receipt.Result) != "applied" {
		t.Fatalf("lookup after caller mutation = %v, %+v, %v", status, receipt, err)
	}
	changed := append([]Intent(nil), items...)
	changed[1].Digest = IntentDigest([]byte("different value"))
	tx, _ = s.Begin(testStart.Add(12 * time.Minute))
	_, _, err = tx.Classify(changed)
	tx.Abort()
	if !errors.Is(err, ErrIntentConflict) {
		t.Fatalf("different semantic intent = %v", err)
	}
	changed = append([]Intent(nil), items...)
	changed[1].Group = GroupID{9}
	tx, _ = s.Begin(testStart.Add(12 * time.Minute))
	_, _, err = tx.Classify(changed)
	tx.Abort()
	if !errors.Is(err, ErrInvalidBatch) {
		t.Fatalf("different logical-call grouping = %v", err)
	}
	for i := range changed {
		changed[i].Group = GroupID{9}
	}
	tx, _ = s.Begin(testStart.Add(12 * time.Minute))
	_, _, err = tx.Classify(changed)
	tx.Abort()
	if !errors.Is(err, ErrIntentConflict) {
		t.Fatalf("same IDs reused in another valid group = %v", err)
	}
}

func TestStoreReservedReceiptsAreDetachedAndNotVisible(t *testing.T) {
	s := testStore(t, 1, 1000)
	intent := testIntent(t, 1, testStart, GroupID{8}, 0, 1)
	tx, err := s.Begin(testStart)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()
	if class, _, err := tx.Classify([]Intent{intent}); err != nil || class != Fresh {
		t.Fatalf("Classify = %v, %v", class, err)
	}
	if err := tx.Reserve([][]byte{{1}}); err != nil {
		t.Fatal(err)
	}
	reserved, err := tx.ReservedReceipts()
	if err != nil || len(reserved) != 1 || !bytes.Equal(reserved[0].Result, []byte{1}) {
		t.Fatalf("ReservedReceipts = %+v, %v", reserved, err)
	}
	reserved[0].Result[0] = 0
	if tx.applied != 0 || len(s.receipts) != 0 || s.bytes != 0 {
		t.Fatal("reserved receipts became visible before Stage")
	}
	again, err := tx.ReservedReceipts()
	if err != nil || !bytes.Equal(again[0].Result, []byte{1}) {
		t.Fatalf("caller mutation changed reserved receipt = %+v, %v", again, err)
	}
}

func TestStoreObserveManyIsAlignedAndAllOrNothing(t *testing.T) {
	s := testStore(t, 2, 1000)
	group := GroupID{8}
	intents := []Intent{
		testIntent(t, 1, testStart, group, 0, 2),
		testIntent(t, 2, testStart, group, 1, 2),
	}
	commitTestBatch(t, s, testStart, intents, [][]byte{{1}, {0}})

	effective, observations, err := s.ObserveMany(
		[]ID{intents[1].ID, intents[0].ID, intents[1].ID},
		testStart.Add(time.Minute),
	)
	if err != nil || !effective.Equal(testStart.Add(time.Minute)) || len(observations) != 3 {
		t.Fatalf("ObserveMany = %v, %+v, %v", effective, observations, err)
	}
	if observations[0].Status != Confirmed || observations[0].Receipt.ID != intents[1].ID ||
		observations[1].Status != Confirmed || observations[1].Receipt.ID != intents[0].ID ||
		observations[2].Status != Confirmed || observations[2].Receipt.ID != intents[1].ID {
		t.Fatalf("aligned observations = %+v", observations)
	}
	observations[0].Receipt.Result[0] = 9
	if status, receipt, err := s.Lookup(intents[1].ID, effective); err != nil ||
		status != Confirmed || !bytes.Equal(receipt.Result, []byte{0}) {
		t.Fatalf("caller-mutated observation changed Store = %v, %+v, %v", status, receipt, err)
	}

	before := s.Stats().HighWaterMillis
	invalid := intents[0].ID
	invalid[0] = 0xff
	if _, _, err := s.ObserveMany(
		[]ID{intents[0].ID, invalid},
		testStart.Add(10*time.Minute),
	); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("invalid plural observation error = %v", err)
	}
	if after := s.Stats().HighWaterMillis; after != before {
		t.Fatalf("invalid plural observation advanced clock: %d -> %d", before, after)
	}

	effective, observations, err = s.ObserveMany(nil, testStart.Add(2*time.Minute))
	if err != nil || len(observations) != 0 || !effective.Equal(testStart.Add(2*time.Minute)) {
		t.Fatalf("empty observation preflight = %v, %+v, %v", effective, observations, err)
	}
}

func TestStoreObserveManyRejectsFutureIDBeforeClockAndEvidenceMutation(t *testing.T) {
	var persisted []int64
	s, err := NewWithClockHighWaterSink(Config{
		Epoch: Epoch{1}, Retention: time.Hour, MaxEntries: 2, MaxBytes: 1000,
	}, func(highWater int64) error {
		persisted = append(persisted, highWater)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	intent := testIntent(t, 1, testStart, GroupID{8}, 0, 1)
	commitTestBatch(t, s, testStart, []Intent{intent}, [][]byte{{1}})
	before, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	persistedBefore := append([]int64(nil), persisted...)
	future := testIntent(t, 2, testStart.Add(20*time.Minute), GroupID{9}, 0, 1).ID

	if _, _, err := s.ObserveMany(
		[]ID{intent.ID, future},
		testStart.Add(10*time.Minute),
	); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("mixed future observation error = %v", err)
	}
	after, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(after, before) {
		t.Fatalf("future observation changed evidence:\nbefore=%+v\nafter=%+v", before, after)
	}
	if !reflect.DeepEqual(persisted, persistedBefore) {
		t.Fatalf("future observation persisted clock: %v -> %v", persistedBefore, persisted)
	}
}

func TestStoreObserveManyFromUsesOnePersistedClock(t *testing.T) {
	var persisted int64
	store, err := NewWithClockHighWaterSink(Config{
		Epoch: Epoch{1}, Retention: time.Hour, MaxEntries: 2, MaxBytes: 1000,
	}, func(highWater int64) error {
		persisted = highWater
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	intent := testIntent(t, 1, testStart, GroupID{1}, 0, 1)
	future := testIntent(t, 2, testStart.Add(time.Hour), GroupID{2}, 0, 1).ID
	effective := testStart.Add(time.Minute)
	lookups := 0
	lookup := func(id ID, epoch Epoch, issued int64, now time.Time) (Receipt, bool, error) {
		lookups++
		if store.mu.TryLock() {
			store.mu.Unlock()
			t.Fatal("lookup did not hold the Store clock authority")
		}
		if id != intent.ID || epoch != (Epoch{1}) || issued != testStart.UnixMilli() ||
			!now.Equal(effective) || persisted != effective.UnixMilli() {
			t.Fatalf("lookup got ID %x, epoch %x, issued %d, clock %v, persisted %d", id, epoch, issued, now, persisted)
		}
		row := Receipt{Intent: intent, DeadlineMillis: testStart.Add(time.Hour).UnixMilli(), Result: []byte{byte(lookups)}}
		return row, true, nil
	}
	if _, _, err := store.ObserveManyFrom([]ID{intent.ID, future}, effective, lookup); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("future request error = %v", err)
	}
	if lookups != 0 || persisted != 0 {
		t.Fatalf("future request performed %d lookups and persisted clock %d", lookups, persisted)
	}
	now, out, err := store.ObserveManyFrom([]ID{intent.ID, intent.ID}, effective, lookup)
	if err != nil || !now.Equal(effective) || len(out) != 2 ||
		out[0].Status != Confirmed || out[1].Status != Confirmed ||
		!bytes.Equal(out[0].Receipt.Result, []byte{1}) || !bytes.Equal(out[1].Receipt.Result, []byte{2}) {
		t.Fatalf("observations = %+v at %v, %v", out, now, err)
	}
}

func TestStoreExpiryAndHighWaterPreventOldIDReexecution(t *testing.T) {
	s := testStore(t, 1, 1000)
	item := testIntent(t, 1, testStart, GroupID{1}, 0, 1)
	item.Kind = AddEdge
	item.HasContrib = true
	item.ContribID = ContribID{7}
	commitTestBatch(t, s, testStart, []Intent{item}, [][]byte{[]byte("weight: 3")})
	deadline := testStart.Add(time.Hour)
	if status, _, err := s.Lookup(item.ID, deadline.Add(-time.Millisecond)); err != nil || status != Confirmed {
		t.Fatalf("just before deadline = %v, %v", status, err)
	}
	if status, _, err := s.Lookup(item.ID, deadline); err != nil || status != NoLongerProvable {
		t.Fatalf("at deadline = %v, %v", status, err)
	}
	if got := s.Stats(); got.Entries != 0 || got.Bytes != 0 || got.OldestDeadlineMillis != 0 {
		t.Fatalf("expired receipt remains retained: %+v", got)
	}
	// A backwards wall-clock reading cannot reopen the fresh or TTL window.
	tx, err := s.Begin(testStart.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = tx.Classify([]Intent{item})
	tx.Abort()
	if !errors.Is(err, ErrNoLongerProvable) {
		t.Fatalf("backward-clock retry = %v", err)
	}
	if got := s.Stats().HighWaterMillis; got != deadline.UnixMilli() {
		t.Fatalf("clock high-water regressed to %d", got)
	}
	// The Add reverse binding expires with its receipt; a newly minted ID
	// may bind the same ContribID only after that deadline.
	newItem := testIntent(t, 2, deadline, GroupID{2}, 0, 1)
	newItem.Kind = AddEdge
	newItem.HasContrib, newItem.ContribID = true, item.ContribID
	commitTestBatch(t, s, deadline, []Intent{newItem}, [][]byte{[]byte("weight: 4")})
	if got := s.Stats(); got.Entries != 1 || got.Bytes != receiptFixedBytes+bindingBytes+9 {
		t.Fatalf("new binding stats = %+v", got)
	}
}

func TestStoreRejectsCapacityBeforeAnyReceiptInstallation(t *testing.T) {
	s := testStore(t, 2, 2*receiptFixedBytes+1)
	items := []Intent{
		testIntent(t, 1, testStart, GroupID{1}, 0, 2),
		testIntent(t, 2, testStart, GroupID{1}, 1, 2),
	}
	tx, _ := s.Begin(testStart)
	if class, _, err := tx.Classify(items); err != nil || class != Fresh {
		t.Fatalf("Classify = %v, %v", class, err)
	}
	if err := tx.Reserve([][]byte{[]byte("a"), []byte("b")}); !errors.Is(err, ErrCapacity) {
		t.Fatalf("all-or-nothing byte cap error = %v", err)
	}
	tx.Abort()
	if got := s.Stats(); got.Entries != 0 || got.Bytes != 0 || got.LocalAdmissionRejects != 1 {
		t.Fatalf("rejected batch changed live state: %+v", got)
	}
	one := testIntent(t, 3, testStart, GroupID{2}, 0, 1)
	commitTestBatch(t, s, testStart, []Intent{one}, [][]byte{[]byte("a")})
	if got := s.Stats().Bytes; got != receiptFixedBytes+1 {
		t.Fatalf("bytes after admitted singleton = %d", got)
	}
	// A full entry cap is also detected before publication.
	entryStore := testStore(t, 1, 1000)
	commitTestBatch(t, entryStore, testStart, []Intent{one}, [][]byte{nil})
	two := testIntent(t, 4, testStart, GroupID{3}, 0, 1)
	tx, _ = entryStore.Begin(testStart)
	_, _, _ = tx.Classify([]Intent{two})
	err := tx.Reserve([][]byte{nil})
	tx.Abort()
	if !errors.Is(err, ErrCapacity) || entryStore.Stats().Entries != 1 {
		t.Fatalf("entry cap = %v, stats = %+v", err, entryStore.Stats())
	}
}

func TestStorePrepareCommittedRetainsOnlyLiveGroupPositions(t *testing.T) {
	s := testStore(t, 2, 1000)
	group := GroupID{7}
	intents := []Intent{
		testIntent(t, 1, testStart, group, 0, 2),
		testIntent(t, 2, testStart.Add(10*time.Minute), group, 1, 2),
	}
	receipts := committedTestReceipts(intents, [][]byte{[]byte("expired"), []byte("live")}, time.Hour)
	now := testStart.Add(65 * time.Minute)
	tx, err := s.Begin(now)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.PrepareCommitted(receipts, testStart.Add(5*time.Minute).UnixMilli()); err != nil {
		tx.Abort()
		t.Fatal(err)
	}
	if err := tx.Stage(); err != nil {
		tx.Abort()
		t.Fatal(err)
	}
	staged, err := tx.StagedReceipts()
	if err != nil || len(staged) != 1 || staged[0].Index != 1 || string(staged[0].Result) != "live" {
		tx.Abort()
		t.Fatalf("mixed-expiry stage = %+v, %v", staged, err)
	}
	tx.Commit()
	if got := s.Stats(); got.Entries != 1 || got.ReplicationCapacityStalls != 0 {
		t.Fatalf("mixed-expiry stats = %+v", got)
	}
	if rows := s.groups[group]; rows == nil || rows.count != 2 || len(rows.items) != 1 || rows.items[1] != intents[1].ID {
		t.Fatalf("mixed-expiry group rows = %+v", rows)
	}
	if status, _, err := s.Lookup(intents[0].ID, now); err != nil || status != NoLongerProvable {
		t.Fatalf("expired sibling status = %v, %v", status, err)
	}
	if status, receipt, err := s.Lookup(intents[1].ID, now); err != nil || status != Confirmed || string(receipt.Result) != "live" {
		t.Fatalf("live sibling status = %v, %+v, %v", status, receipt, err)
	}

	tx, _ = s.Begin(now.Add(time.Minute))
	if err := tx.PrepareCommitted(receipts, testStart.Add(5*time.Minute).UnixMilli()); err != nil {
		tx.Abort()
		t.Fatalf("exact committed duplicate = %v", err)
	}
	if err := tx.Stage(); err != nil {
		tx.Abort()
		t.Fatal(err)
	}
	tx.Commit()
	if got := s.Stats().Entries; got != 1 {
		t.Fatalf("duplicate changed retained row count to %d", got)
	}

	conflict := append([]Receipt(nil), receipts...)
	conflict[1].Result = []byte("changed")
	tx, _ = s.Begin(now.Add(2 * time.Minute))
	err = tx.PrepareCommitted(conflict, testStart.Add(5*time.Minute).UnixMilli())
	tx.Abort()
	if !errors.Is(err, ErrIntentConflict) {
		t.Fatalf("committed result conflict = %v", err)
	}
}

func TestStorePrepareCommittedCapacityStallsThenRecovers(t *testing.T) {
	for _, tc := range []struct {
		name   string
		issued time.Time
	}{
		{name: "whole millisecond", issued: testStart},
		{name: "submillisecond", issued: testStart.Add(717 * time.Microsecond)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testStore(t, 1, 1000)
			seedIntent := testIntent(t, 1, tc.issued, GroupID{1}, 0, 1)
			seed := committedTestReceipts([]Intent{seedIntent}, [][]byte{[]byte("seed")}, time.Hour)
			deadline := time.UnixMilli(seed[0].DeadlineMillis)
			if want := tc.issued.Add(time.Hour).Truncate(time.Millisecond); !deadline.Equal(want) {
				t.Fatalf("seed receipt deadline = %s, want millisecond deadline %s", deadline, want)
			}
			tx, _ := s.Begin(tc.issued.Add(30 * time.Minute))
			if err := tx.PrepareCommitted(seed, tc.issued.UnixMilli()); err != nil {
				tx.Abort()
				t.Fatal(err)
			}
			if err := tx.Stage(); err != nil {
				tx.Abort()
				t.Fatal(err)
			}
			tx.Commit()

			delayedIntent := testIntent(t, 2, tc.issued.Add(20*time.Minute), GroupID{2}, 0, 1)
			delayed := committedTestReceipts([]Intent{delayedIntent}, [][]byte{[]byte("delayed")}, time.Hour)
			for i, now := range []time.Time{tc.issued.Add(40 * time.Minute), deadline.Add(-time.Millisecond)} {
				tx, _ = s.Begin(now)
				err := tx.PrepareCommitted(delayed, tc.issued.Add(20*time.Minute).UnixMilli())
				tx.Abort()
				if !errors.Is(err, ErrCapacity) {
					t.Fatalf("full Store import = %v, want capacity", err)
				}
				if got := s.Stats(); got.Entries != 1 || got.OldestDeadlineMillis != seed[0].DeadlineMillis || got.HighWaterMillis != now.UnixMilli() || got.ReplicationCapacityStalls != uint64(i+1) || got.LocalAdmissionRejects != 0 {
					t.Fatalf("capacity stall stats = %+v", got)
				}
			}

			tx, _ = s.Begin(deadline)
			if err := tx.PrepareCommitted(delayed, tc.issued.Add(20*time.Minute).UnixMilli()); err != nil {
				tx.Abort()
				t.Fatalf("delayed retry after capacity freed = %v", err)
			}
			if err := tx.Stage(); err != nil {
				tx.Abort()
				t.Fatal(err)
			}
			tx.Commit()
			if status, receipt, err := s.Lookup(delayedIntent.ID, deadline); err != nil ||
				status != Confirmed || string(receipt.Result) != "delayed" {
				t.Fatalf("delayed committed row = %v, %+v, %v", status, receipt, err)
			}
			if got := s.Stats(); got.Entries != 1 || got.OldestDeadlineMillis != delayed[0].DeadlineMillis || got.HighWaterMillis != seed[0].DeadlineMillis || got.ReplicationCapacityStalls != 2 {
				t.Fatalf("recovered capacity stats = %+v", got)
			}
		})
	}
}

func TestStorePrepareCommittedUsesOriginAcceptanceFreshness(t *testing.T) {
	acceptedAt := testStart
	followerNow := acceptedAt.Add(-time.Millisecond)
	s := testStore(t, 2, 1000)
	boundary := testIntent(t, 1, acceptedAt.Add(5*time.Minute), GroupID{3}, 0, 1)
	receipt := committedTestReceipts([]Intent{boundary}, [][]byte{[]byte("accepted")}, time.Hour)
	tx, err := s.Begin(followerNow)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := tx.ClockHighWaterMillis(); err != nil || got != followerNow.UnixMilli() {
		tx.Abort()
		t.Fatalf("initial transaction clock high-water = %d, %v", got, err)
	}
	if err := tx.PrepareCommitted(receipt, acceptedAt.UnixMilli()); err != nil {
		tx.Abort()
		t.Fatalf("origin-accepted +5m ID was rejected by follower clock: %v", err)
	}
	if got, err := tx.ClockHighWaterMillis(); err != nil || got != acceptedAt.UnixMilli() {
		tx.Abort()
		t.Fatalf("origin-adjusted transaction clock high-water = %d, %v", got, err)
	}
	if err := tx.Stage(); err != nil {
		tx.Abort()
		t.Fatal(err)
	}
	tx.Commit()
	if _, err := tx.ClockHighWaterMillis(); !errors.Is(err, ErrTransactionState) {
		t.Fatalf("closed transaction clock high-water = %v", err)
	}

	tooFuture := testIntent(t, 2, acceptedAt.Add(5*time.Minute+time.Millisecond), GroupID{4}, 0, 1)
	tooFutureReceipt := committedTestReceipts([]Intent{tooFuture}, [][]byte{nil}, time.Hour)
	tx, _ = s.Begin(followerNow)
	err = tx.PrepareCommitted(tooFutureReceipt, acceptedAt.UnixMilli())
	tx.Abort()
	if !errors.Is(err, ErrInvalidBatch) {
		t.Fatalf("ID beyond origin freshness window = %v", err)
	}

	oldBoundary := testIntent(t, 3, acceptedAt.Add(-5*time.Minute), GroupID{5}, 0, 1)
	oldBoundaryReceipt := committedTestReceipts([]Intent{oldBoundary}, [][]byte{nil}, time.Hour)
	originHLC := acceptedAt.Add(hlc.DefaultMaxSkew)
	tx, _ = s.Begin(followerNow)
	if err := tx.PrepareCommitted(oldBoundaryReceipt, originHLC.UnixMilli()); err != nil {
		tx.Abort()
		t.Fatalf("ID at origin old-side skew boundary = %v", err)
	}
	tx.Abort()

	tooOld := testIntent(t, 4, acceptedAt.Add(-5*time.Minute-time.Millisecond), GroupID{6}, 0, 1)
	tooOldReceipt := committedTestReceipts([]Intent{tooOld}, [][]byte{nil}, time.Hour)
	tx, _ = s.Begin(followerNow)
	err = tx.PrepareCommitted(tooOldReceipt, originHLC.UnixMilli())
	tx.Abort()
	if !errors.Is(err, ErrInvalidBatch) {
		t.Fatalf("ID beyond origin old-side skew boundary = %v", err)
	}
}

func TestStoreContributionBindingAndBatchShape(t *testing.T) {
	s := testStore(t, 3, 1000)
	a := testIntent(t, 1, testStart, GroupID{1}, 0, 1)
	a.Kind = AddEdge
	a.HasContrib, a.ContribID = true, ContribID{9}
	commitTestBatch(t, s, testStart, []Intent{a}, [][]byte{nil})
	b := testIntent(t, 2, testStart, GroupID{2}, 0, 1)
	b.Kind = AddEdge
	b.HasContrib, b.ContribID = true, a.ContribID
	tx, _ := s.Begin(testStart)
	_, _, err := tx.Classify([]Intent{b})
	tx.Abort()
	if !errors.Is(err, ErrContributionConflict) {
		t.Fatalf("live reverse-index collision = %v", err)
	}
	invalidBatches := [][]Intent{
		{{ID: b.ID, Group: b.Group, Index: 1, Count: 1, Kind: AddEdge, Digest: b.Digest, HasContrib: true, ContribID: b.ContribID}},
		{b, b},
		{{ID: b.ID, Group: GroupID{}, Count: 1}},
		{{ID: b.ID, Group: b.Group, Count: 1, Kind: AddEdge, Digest: b.Digest}},
		{{ID: b.ID, Group: b.Group, Count: 1, Kind: PutEdge, Digest: b.Digest, HasContrib: true, ContribID: b.ContribID}},
	}
	for i, invalid := range invalidBatches {
		tx, _ := s.Begin(testStart)
		_, _, err := tx.Classify(invalid)
		tx.Abort()
		if !errors.Is(err, ErrInvalidBatch) {
			t.Fatalf("invalid batch %d = %v", i, err)
		}
	}
	c := testIntent(t, 3, testStart, GroupID{3}, 0, 2)
	d := testIntent(t, 4, testStart, GroupID{3}, 1, 2)
	c.Kind, d.Kind = AddEdge, AddEdge
	c.HasContrib, d.HasContrib = true, true
	c.ContribID, d.ContribID = ContribID{3}, ContribID{3}
	tx, _ = s.Begin(testStart)
	_, _, err = tx.Classify([]Intent{c, d})
	tx.Abort()
	if !errors.Is(err, ErrContributionConflict) {
		t.Fatalf("within-batch reverse-index collision = %v", err)
	}
}

func TestStoreFreshnessEpochAndPolicy(t *testing.T) {
	s := testStore(t, 1, 1000)
	group := GroupID{1}
	old := testIntent(t, 1, testStart, group, 0, 1)
	future := testIntent(t, 2, testStart.Add(5*time.Minute+time.Millisecond), group, 0, 1)
	otherEpochID, _ := NewID(Epoch{2}, testStart, [24]byte{3})
	otherEpoch := Intent{ID: otherEpochID, Group: group, Count: 1, Kind: PutVertex}
	cases := []struct {
		name string
		item Intent
		now  time.Time
		want error
	}{
		{"future more than five minutes", future, testStart, ErrInvalidID},
		{"absent older than five minutes", old, testStart.Add(5*time.Minute + time.Millisecond), ErrNotFresh},
		{"expired", old, testStart.Add(time.Hour), ErrNoLongerProvable},
		{"retired epoch", otherEpoch, testStart, ErrNoLongerProvable},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			freshStore := testStore(t, 1, 1000)
			tx, _ := freshStore.Begin(tt.now)
			_, _, err := tx.Classify([]Intent{tt.item})
			tx.Abort()
			if !errors.Is(err, tt.want) {
				t.Fatalf("Classify = %v, want %v", err, tt.want)
			}
		})
	}
	boundary := testIntent(t, 4, testStart.Add(5*time.Minute), group, 0, 1)
	tx, _ := s.Begin(testStart)
	if class, _, err := tx.Classify([]Intent{boundary}); err != nil || class != Fresh {
		t.Fatalf("exact five-minute future boundary = %v, %v", class, err)
	}
	tx.Abort()
	if status, _, err := s.Lookup(otherEpochID, testStart); err != nil || status != NoLongerProvable {
		t.Fatalf("absent retired epoch status = %v, %v", status, err)
	}
	if status, _, err := s.Lookup(old.ID, testStart.Add(6*time.Minute)); err != nil || status != NotYetObserved {
		t.Fatalf("absent in-horizon status = %v, %v", status, err)
	}
	if s.Stats().NoLongerProvableLookups != 1 {
		t.Fatalf("no-longer-provable lookup count = %+v", s.Stats())
	}
	same, _ := New(Config{Epoch: Epoch{1}, Retention: time.Hour, MaxEntries: 1, MaxBytes: 1000})
	different, _ := New(Config{Epoch: Epoch{1}, Retention: 2 * time.Hour, MaxEntries: 1, MaxBytes: 1000})
	if s.PolicyFingerprint() != same.PolicyFingerprint() || s.PolicyFingerprint() == different.PolicyFingerprint() {
		t.Fatal("policy fingerprint does not track immutable retention")
	}
	for _, config := range []Config{
		{Epoch: Epoch{}, Retention: time.Hour, MaxEntries: 1, MaxBytes: 1000},
		{Epoch: Epoch{1}, Retention: time.Minute, MaxEntries: 1, MaxBytes: 1000},
		{Epoch: Epoch{1}, Retention: time.Hour, MaxEntries: 0, MaxBytes: 1000},
		{Epoch: Epoch{1}, Retention: time.Hour, MaxEntries: 1, MaxBytes: 0},
		{Epoch: Epoch{1}, Retention: time.Hour + time.Nanosecond, MaxEntries: 1, MaxBytes: 1000},
	} {
		if _, err := New(config); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("accepted invalid config %+v: %v", config, err)
		}
	}
}

func TestStoreAbortDoesNotPublish(t *testing.T) {
	s := testStore(t, 1, 1000)
	item := testIntent(t, 1, testStart, GroupID{1}, 0, 1)
	tx, _ := s.Begin(testStart)
	_, _, _ = tx.Classify([]Intent{item})
	if err := tx.Reserve([][]byte{[]byte("would-have-committed")}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Stage(); err != nil {
		t.Fatal(err)
	}
	tx.Abort()
	tx.Abort()
	if status, _, err := s.Lookup(item.ID, testStart); err != nil || status != NotYetObserved || s.Stats().Entries != 0 {
		t.Fatalf("aborted result became visible: %v, %v, %+v", status, err, s.Stats())
	}
	commitTestBatch(t, s, testStart, []Intent{item}, [][]byte{[]byte("committed")})
}

func TestStoreRejectsPartiallyKnownEnvelope(t *testing.T) {
	s := testStore(t, 2, 1000)
	items := []Intent{
		testIntent(t, 1, testStart, GroupID{1}, 0, 2),
		testIntent(t, 2, testStart, GroupID{1}, 1, 2),
	}
	commitTestBatch(t, s, testStart, items, [][]byte{nil, nil})
	// Simulate an incomplete future restore or replication bug. A recipient
	// must fail closed rather than re-execute the absent half of this call.
	s.mu.Lock()
	delete(s.receipts, items[1].ID)
	s.mu.Unlock()
	tx, _ := s.Begin(testStart.Add(time.Minute))
	_, _, err := tx.Classify(items)
	tx.Abort()
	if !errors.Is(err, ErrPartialEnvelope) {
		t.Fatalf("partially retained envelope = %v", err)
	}
}

func TestStoreRestoredClockHighWaterRejectsBackwardExpiry(t *testing.T) {
	s, err := New(Config{
		Epoch:          Epoch{1},
		Retention:      time.Hour,
		MaxEntries:     1,
		MaxBytes:       1000,
		ClockHighWater: testStart.Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	old := testIntent(t, 1, testStart, GroupID{1}, 0, 1)
	tx, err := s.Begin(testStart.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = tx.Classify([]Intent{old})
	tx.Abort()
	if !errors.Is(err, ErrNoLongerProvable) || s.Stats().HighWaterMillis != testStart.Add(time.Hour).UnixMilli() {
		t.Fatalf("restored high-water allowed old ID: %v, %+v", err, s.Stats())
	}
}

func TestStoreClockHighWaterSinkPersistsAbortedAndLookupAdvances(t *testing.T) {
	config := Config{Epoch: Epoch{1}, Retention: time.Hour, MaxEntries: 2, MaxBytes: 1000, ClockHighWater: testStart}
	var durable []int64
	s, err := NewWithClockHighWaterSink(config, func(ms int64) error {
		durable = append(durable, ms)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(durable) != 1 || durable[0] != testStart.UnixMilli() {
		t.Fatalf("initial durable high-water = %v", durable)
	}
	tx, err := s.Begin(testStart.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	tx.Abort()
	if len(durable) != 2 || durable[1] != testStart.Add(time.Minute).UnixMilli() {
		t.Fatalf("aborted Begin high-water = %v", durable)
	}
	id := testIntent(t, 1, testStart, GroupID{1}, 0, 1).ID
	if status, _, err := s.Lookup(id, testStart.Add(2*time.Minute)); err != nil || status != NotYetObserved {
		t.Fatalf("Lookup = %v, %v", status, err)
	}
	if len(durable) != 3 || durable[2] != testStart.Add(2*time.Minute).UnixMilli() {
		t.Fatalf("Lookup high-water = %v", durable)
	}
	if status, _, err := s.Lookup(id, testStart); err != nil || status != NotYetObserved || len(durable) != 3 {
		t.Fatalf("backward Lookup = %v, %v; durable = %v", status, err, durable)
	}
}

func TestStoreClockHighWaterSinkFailureFaultsDecisions(t *testing.T) {
	config := Config{Epoch: Epoch{1}, Retention: time.Hour, MaxEntries: 2, MaxBytes: 1000, ClockHighWater: testStart}
	writeErr := errors.New("indeterminate metadata write")
	if s, err := NewWithClockHighWaterSink(config, nil); s != nil || !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("nil sink = %p, %v", s, err)
	}
	if s, err := NewWithClockHighWaterSink(config, func(int64) error { return writeErr }); s != nil ||
		!errors.Is(err, ErrHighWaterPersistence) || !errors.Is(err, writeErr) {
		t.Fatalf("failed initial sink = %p, %v", s, err)
	}
	writes := 0
	s, err := NewWithClockHighWaterSink(config, func(int64) error {
		writes++
		if writes > 1 {
			return writeErr
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	intent := testIntent(t, 1, testStart, GroupID{1}, 0, 1)
	commitTestBatch(t, s, testStart, []Intent{intent}, [][]byte{[]byte("original")})
	before := s.Stats()
	if status, receipt, err := s.Lookup(intent.ID, testStart.Add(time.Hour)); status != 0 || receipt.ID != (ID{}) || len(receipt.Result) != 0 ||
		!errors.Is(err, ErrHighWaterPersistence) || !errors.Is(err, writeErr) {
		t.Fatalf("failed high-water Lookup = %v, %+v, %v", status, receipt, err)
	}
	if got := s.Stats(); got.HighWaterMillis != before.HighWaterMillis || got.Entries != before.Entries {
		t.Fatalf("failed sink modified Store: before %+v, after %+v", before, got)
	}
	if tx, err := s.Begin(testStart); tx != nil || !errors.Is(err, ErrHighWaterPersistence) || writes != 2 {
		t.Fatalf("faulted Begin = %p, %v; writes %d", tx, err, writes)
	}
	if _, err := s.Snapshot(); !errors.Is(err, ErrHighWaterPersistence) {
		t.Fatalf("faulted Snapshot = %v", err)
	}
}

func TestStoreClockHighWaterRetryKeepsFailedSamplesAndBlocksCaptures(t *testing.T) {
	config := Config{Epoch: Epoch{1}, Retention: time.Hour, MaxEntries: 2, MaxBytes: 1000, ClockHighWater: testStart}
	capacity := errors.Join(ErrHighWaterRetryable, errors.New("metadata write capacity"))
	if store, err := NewWithClockHighWaterSink(config, func(int64) error { return capacity }); store != nil ||
		!errors.Is(err, ErrHighWaterPersistence) || !errors.Is(err, ErrHighWaterRetryable) {
		t.Fatalf("constructor returned a Store without persisting its initial clock: %p/%v", store, err)
	}
	var failure error
	var writes []int64
	store, err := NewWithClockHighWaterSink(config, func(water int64) error {
		writes = append(writes, water)
		return failure
	})
	if err != nil {
		t.Fatal(err)
	}
	intent := testIntent(t, 1, testStart, GroupID{1}, 0, 1)
	commitTestBatch(t, store, testStart, []Intent{intent}, [][]byte{[]byte("original")})
	old, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	first, latest := testStart.Add(time.Hour), testStart.Add(time.Hour+time.Minute)
	failure = capacity
	if tx, err := store.Begin(first); tx != nil || !errors.Is(err, ErrHighWaterRetryable) {
		t.Fatalf("failed Begin = %p, %v", tx, err)
	}
	if status, receipt, err := store.Lookup(intent.ID, latest); status != 0 || receipt.ID != (ID{}) || !errors.Is(err, ErrHighWaterRetryable) {
		t.Fatalf("failed observation leaked evidence: %v/%+v/%v", status, receipt, err)
	}
	readClock := func(int64) error { t.Fatal("borrowed the old clock"); return nil }
	readStats := func(Stats) error { t.Fatal("borrowed old receipt usage"); return nil }
	if err := store.WithClock(readClock); !errors.Is(err, ErrHighWaterRetryable) {
		t.Fatal(err)
	}
	if err := store.WithStats(readStats); !errors.Is(err, ErrHighWaterRetryable) {
		t.Fatal(err)
	}
	if _, err := store.Snapshot(); !errors.Is(err, ErrHighWaterRetryable) {
		t.Fatal(err)
	}
	if matches, water, err := store.MatchesSnapshot(old); matches || water != 0 || !errors.Is(err, ErrHighWaterRetryable) {
		t.Fatalf("matching snapshot borrowed a lower cut: %t/%d/%v", matches, water, err)
	}
	if stats := store.Stats(); stats.HighWaterMillis != testStart.UnixMilli() || stats.Entries != 1 {
		t.Fatalf("pending clock changed the committed ledger: %+v", stats)
	}
	failure = nil
	if status, receipt, err := store.Lookup(intent.ID, testStart); status != NoLongerProvable || receipt.ID != (ID{}) || err != nil {
		t.Fatalf("rollback retry restored expired evidence: %v/%+v/%v", status, receipt, err)
	}
	want := []int64{testStart.UnixMilli(), first.UnixMilli(), latest.UnixMilli(), latest.UnixMilli()}
	if !reflect.DeepEqual(writes, want) {
		t.Fatalf("write samples = %v, want %v", writes, want)
	}
	if state, err := store.Snapshot(); err != nil || state.ClockHighWaterMillis != latest.UnixMilli() || len(state.Receipts) != 0 {
		t.Fatalf("recovered Snapshot = %+v/%v", state, err)
	}
}

func TestStoreClockHighWaterRetryStopsAfterUncertainWrite(t *testing.T) {
	config := Config{Epoch: Epoch{1}, Retention: time.Hour, MaxEntries: 2, MaxBytes: 1000, ClockHighWater: testStart}
	uncertain := errors.New("indeterminate clock metadata")
	writes := 0
	store, err := NewExternalAdmissionStore(config, func(int64) error {
		writes++
		switch writes {
		case 2:
			return ErrHighWaterRetryable
		case 3:
			return uncertain
		default:
			return nil
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if tx, err := store.Begin(testStart.Add(time.Minute)); tx != nil || !errors.Is(err, ErrHighWaterRetryable) {
		t.Fatalf("first refusal = %p/%v", tx, err)
	}
	if install, err := store.BeginExternalClockInstall(testStart.UnixMilli()); install != nil || !errors.Is(err, ErrHighWaterRetryable) {
		t.Fatalf("pending clock install = %p/%v", install, err)
	}
	for range 2 {
		if tx, err := store.Begin(testStart); tx != nil || !errors.Is(err, uncertain) {
			t.Fatalf("uncertain retry = %p/%v", tx, err)
		}
	}
	if writes != 3 {
		t.Fatalf("retried an uncertain clock write: %d attempts", writes)
	}
}

func TestStoreRetainedOldEpochReceiptsUseOriginalDeadline(t *testing.T) {
	s, err := New(Config{Epoch: Epoch{1}, Retention: 2 * time.Hour, MaxEntries: 3, MaxBytes: 1000})
	if err != nil {
		t.Fatal(err)
	}
	oldEpoch := Epoch{2}
	longID, _ := NewID(oldEpoch, testStart, [24]byte{1})
	shortID, _ := NewID(oldEpoch, testStart, [24]byte{2})
	absentID, _ := NewID(oldEpoch, testStart, [24]byte{3})
	long := Receipt{
		Intent: Intent{ID: longID, Group: GroupID{1}, Count: 1, Kind: PutVertex, Digest: IntentDigest([]byte("old-long"))},
		Result: []byte("original result"), DeadlineMillis: testStart.Add(3 * time.Hour).UnixMilli(),
	}
	short := Receipt{
		Intent: Intent{ID: shortID, Group: GroupID{2}, Count: 1, Kind: PutVertex, Digest: IntentDigest([]byte("old-short"))},
		Result: []byte("short result"), DeadlineMillis: testStart.Add(time.Hour).UnixMilli(),
	}
	// The future backup loader will validate an old-epoch receipt set before
	// installing it at the graph/Snapshot cut. Seed only that retained state
	// here because this internal Store does not implement backup import.
	s.mu.Lock()
	for _, receipt := range []Receipt{long, short} {
		s.receipts[receipt.ID] = receipt
		s.deadlines.insert(deadlineEntry{id: receipt.ID, deadlineMS: receipt.DeadlineMillis})
		s.bytes += receipt.cost()
	}
	s.mu.Unlock()

	check := func(id ID, at time.Time, want Status, wantResult string) {
		t.Helper()
		status, receipt, err := s.Lookup(id, at)
		if err != nil || status != want || string(receipt.Result) != wantResult {
			t.Fatalf("Lookup(%x, %v) = %v, %q, %v; want %v, %q",
				id, at, status, receipt.Result, err, want, wantResult)
		}
	}
	check(longID, testStart.Add(90*time.Minute), Confirmed, "original result")
	check(shortID, testStart.Add(90*time.Minute), NoLongerProvable, "")
	check(absentID, testStart.Add(90*time.Minute), NoLongerProvable, "")
	// The active epoch's two-hour horizon must not truncate this known
	// three-hour old-epoch receipt.
	check(longID, testStart.Add(150*time.Minute), Confirmed, "original result")
	tx, err := s.Begin(testStart.Add(150 * time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = tx.Classify([]Intent{long.Intent})
	tx.Abort()
	if !errors.Is(err, ErrNoLongerProvable) {
		t.Fatalf("retired-epoch mutation retry = %v, want ErrNoLongerProvable", err)
	}
	check(longID, testStart.Add(3*time.Hour), NoLongerProvable, "")
	if stats := s.Stats(); stats.Entries != 0 || stats.Bytes != 0 {
		t.Fatalf("old-epoch receipts remained past their original deadlines: %+v", stats)
	}
}

func TestStorePreWALStageHiddenAndFaultRollbackTouchesOnlyNewRows(t *testing.T) {
	const resident = 1000
	s := testStore(t, resident+3, 200000)
	for i := uint32(1); i <= resident; i++ {
		commitTestBatch(t, s, testStart, []Intent{numberedIntent(t, i, testStart)}, [][]byte{nil})
	}
	before := s.Stats()
	staged := []Intent{
		numberedIntent(t, resident+1, testStart.Add(time.Minute)),
		numberedIntent(t, resident+2, testStart.Add(time.Minute)),
		numberedIntent(t, resident+3, testStart.Add(time.Minute)),
	}
	staged[1].Kind = AddEdge
	staged[1].HasContrib = true
	staged[1].ContribID = ContribID{8}
	tx, err := s.Begin(testStart.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()
	if class, _, err := tx.Classify(staged[:1]); err != nil || class != Fresh {
		t.Fatalf("Classify first staged item = %v, %v", class, err)
	}
	// A logical call is a single envelope, so stage the remaining two in
	// distinct transactions below; first prove rollback of one touched row.
	if err := tx.Reserve([][]byte{[]byte("unpublished")}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Stage(); err != nil {
		t.Fatal(err)
	}
	if s.mu.TryLock() {
		s.mu.Unlock()
		t.Fatal("receipt Store lock was released before WAL decision")
	}
	lookupDone := make(chan Status, 1)
	started := make(chan struct{})
	go func() {
		close(started)
		status, _, _ := s.Lookup(staged[0].ID, testStart.Add(time.Minute))
		lookupDone <- status
	}()
	<-started
	select {
	case status := <-lookupDone:
		t.Fatalf("reader saw staged status before WAL decision: %v", status)
	case <-time.After(10 * time.Millisecond):
	}
	writeWAL := func() error { return errors.New("simulated definite WAL rejection") }
	if err := writeWAL(); err == nil {
		tx.Commit()
		t.Fatal("WAL fault injection unexpectedly committed")
	} else {
		tx.Abort()
	}
	select {
	case status := <-lookupDone:
		if status != NotYetObserved {
			t.Fatalf("rollback leaked staged receipt: %v", status)
		}
	case <-time.After(time.Second):
		t.Fatal("reader remained blocked after Abort")
	}
	// A later valid batch with all three touched rows exercises indexed
	// rollback, including a ContribID reverse binding.
	group := GroupID{9}
	for i := range staged {
		staged[i].Group = group
		staged[i].Index = uint32(i)
		staged[i].Count = uint32(len(staged))
	}
	tx, _ = s.Begin(testStart.Add(time.Minute))
	if class, _, err := tx.Classify(staged); err != nil || class != Fresh {
		t.Fatalf("Classify batch = %v, %v", class, err)
	}
	if err := tx.Reserve([][]byte{[]byte("one"), []byte("two"), []byte("three")}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Stage(); err != nil {
		t.Fatal(err)
	}
	tx.Abort()
	after := s.Stats()
	if after.Entries != before.Entries || after.Bytes != before.Bytes ||
		after.OldestDeadlineMillis != before.OldestDeadlineMillis {
		t.Fatalf("WAL-fault rollback changed resident state: before %+v; after %+v", before, after)
	}
	s.mu.Lock()
	if len(s.deadlines.positions) != resident || len(s.contributions) != 0 {
		t.Fatalf("rollback leaked indexed deadline or contribution: deadlines=%d contributions=%d",
			len(s.deadlines.positions), len(s.contributions))
	}
	s.mu.Unlock()
	for _, item := range staged {
		if status, _, err := s.Lookup(item.ID, testStart.Add(time.Minute)); err != nil || status != NotYetObserved {
			t.Fatalf("staged item survived rollback: %v, %v", status, err)
		}
	}
	if status, _, err := s.Lookup(numberedIntent(t, 1, testStart).ID, testStart.Add(time.Minute)); err != nil || status != Confirmed {
		t.Fatalf("unrelated committed receipt changed: %v, %v", status, err)
	}
	// The Add reverse binding was released by Abort and may be used by a
	// fresh operation, without scanning or rebuilding unrelated rows.
	rebind := numberedIntent(t, resident+4, testStart.Add(time.Minute))
	rebind.Kind, rebind.HasContrib, rebind.ContribID = AddEdge, true, staged[1].ContribID
	commitTestBatch(t, s, testStart.Add(time.Minute), []Intent{rebind}, [][]byte{nil})
}

func TestStoreCommitPublishesCompletePreWALStage(t *testing.T) {
	s := testStore(t, 2, 1000)
	items := []Intent{
		testIntent(t, 1, testStart, GroupID{9}, 0, 2),
		testIntent(t, 2, testStart, GroupID{9}, 1, 2),
	}
	tx, _ := s.Begin(testStart)
	defer tx.Abort()
	if class, _, err := tx.Classify(items); err != nil || class != Fresh {
		t.Fatalf("Classify = %v, %v", class, err)
	}
	if err := tx.Reserve([][]byte{[]byte("applied"), []byte("no-op")}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Stage(); err != nil {
		t.Fatal(err)
	}
	// In the serving integration, a successful WAL write belongs here.
	tx.Commit()
	tx.Abort()
	for i, item := range items {
		status, receipt, err := s.Lookup(item.ID, testStart)
		if err != nil || status != Confirmed || string(receipt.Result) != []string{"applied", "no-op"}[i] {
			t.Fatalf("committed item %d = %v, %+v, %v", i, status, receipt, err)
		}
	}
}

func TestStoreLiveGroupIDCannotBeReused(t *testing.T) {
	s := testStore(t, 3, 1000)
	original := testIntent(t, 1, testStart, GroupID{7}, 0, 1)
	commitTestBatch(t, s, testStart, []Intent{original}, [][]byte{[]byte("original")})
	if rows := s.groups[original.Group]; rows == nil || rows.count != 1 ||
		rows.single != original.ID || rows.items != nil {
		t.Fatalf("single-item group index = %+v, want inline ID without map", rows)
	}
	reused := testIntent(t, 2, testStart.Add(time.Minute), original.Group, 0, 1)
	tx, err := s.Begin(testStart.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = tx.Classify([]Intent{reused})
	tx.Abort()
	if !errors.Is(err, ErrIntentConflict) {
		t.Fatalf("reused live logical-call ID = %v", err)
	}
	if status, receipt, err := s.Lookup(original.ID, testStart.Add(time.Minute)); err != nil || status != Confirmed || string(receipt.Result) != "original" {
		t.Fatalf("original after conflicting group = %v, %+v, %v", status, receipt, err)
	}
	// A definite abort must not reserve the group, and expiry of its last
	// receipt must release the bounded reverse index.
	aborted := testIntent(t, 3, testStart.Add(time.Minute), GroupID{8}, 0, 1)
	tx, err = s.Begin(testStart.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := tx.Classify([]Intent{aborted}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Reserve([][]byte{nil}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Stage(); err != nil {
		t.Fatal(err)
	}
	if rows := s.groups[aborted.Group]; rows == nil || rows.single != aborted.ID ||
		rows.items != nil {
		t.Fatalf("staged single-item group index = %+v", rows)
	}
	tx.Abort()
	if _, bound := s.groups[aborted.Group]; bound {
		t.Fatal("aborted logical-call ID remains bound")
	}
	commitTestBatch(t, s, testStart.Add(time.Minute), []Intent{aborted}, [][]byte{nil})
	if status, _, err := s.Lookup(original.ID, testStart.Add(time.Hour)); err != nil || status != NoLongerProvable {
		t.Fatalf("expired original = %v, %v", status, err)
	}
	if _, bound := s.groups[original.Group]; bound {
		t.Fatal("expired logical-call ID remains bound")
	}
	reusedAfterExpiry := testIntent(t, 4, testStart.Add(time.Hour+2*time.Minute), original.Group, 0, 1)
	commitTestBatch(t, s, testStart.Add(time.Hour+2*time.Minute),
		[]Intent{reusedAfterExpiry}, [][]byte{[]byte("new result")})
	if status, receipt, err := s.Lookup(reusedAfterExpiry.ID, testStart.Add(time.Hour+2*time.Minute)); err != nil ||
		status != Confirmed || string(receipt.Result) != "new result" {
		t.Fatalf("reused expired group = %v, %+v, %v", status, receipt, err)
	}
}

func TestStoreStagedReceiptsAreOwnedAndOnlyAvailableBeforePublication(t *testing.T) {
	s := testStore(t, 1, 1000)
	item := testIntent(t, 3, testStart, GroupID{3}, 0, 1)
	tx, err := s.Begin(testStart)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()
	if _, err := tx.StagedReceipts(); !errors.Is(err, ErrTransactionState) {
		t.Fatalf("pre-stage receipts error = %v", err)
	}
	if class, _, err := tx.Classify([]Intent{item}); err != nil || class != Fresh {
		t.Fatalf("Classify = %v, %v", class, err)
	}
	if err := tx.Reserve([][]byte{{1}}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Stage(); err != nil {
		t.Fatal(err)
	}
	prepared, err := tx.StagedReceipts()
	if err != nil || len(prepared) != 1 || prepared[0].Intent != item || len(prepared[0].Result) != 1 || prepared[0].Result[0] != 1 {
		t.Fatalf("staged receipts = %+v, %v", prepared, err)
	}
	prepared[0].Result[0] = 0
	preparedAgain, err := tx.StagedReceipts()
	if err != nil || preparedAgain[0].Result[0] != 1 {
		t.Fatalf("staged result alias = %+v, %v", preparedAgain, err)
	}
	tx.Commit()
	if _, err := tx.StagedReceipts(); !errors.Is(err, ErrTransactionState) {
		t.Fatalf("post-commit receipts error = %v", err)
	}
	status, stored, err := s.Lookup(item.ID, testStart)
	if err != nil || status != Confirmed || stored.Result[0] != 1 {
		t.Fatalf("stored receipt = %v, %+v, %v", status, stored, err)
	}
}

func BenchmarkStoreDuplicateLookup(b *testing.B) {
	s := testStore(b, 1, 1000)
	item := testIntent(b, 1, testStart, GroupID{1}, 0, 1)
	commitTestBatch(b, s, testStart, []Intent{item}, [][]byte{[]byte("condition-not-met")})
	now := testStart.Add(10 * time.Minute)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tx, err := s.Begin(now)
		if err != nil {
			b.Fatal(err)
		}
		class, receipts, err := tx.Classify([]Intent{item})
		tx.Abort()
		if err != nil || class != Duplicate || len(receipts) != 1 {
			b.Fatal(fmt.Errorf("duplicate = %v, %v, %v", class, receipts, err))
		}
	}
}

func BenchmarkStoreStageAbortAcrossResidentSet(b *testing.B) {
	for _, resident := range []int{0, 10000} {
		b.Run(fmt.Sprintf("resident=%d", resident), func(b *testing.B) {
			s := testStore(b, resident+1, uint64(resident+1)*receiptFixedBytes)
			for i := uint32(1); i <= uint32(resident); i++ {
				commitTestBatch(b, s, testStart, []Intent{numberedIntent(b, i, testStart)}, [][]byte{nil})
			}
			item := numberedIntent(b, uint32(resident+1), testStart.Add(time.Minute))
			now := testStart.Add(time.Minute)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				tx, err := s.Begin(now)
				if err != nil {
					b.Fatal(err)
				}
				if _, _, err := tx.Classify([]Intent{item}); err != nil {
					b.Fatal(err)
				}
				if err := tx.Reserve([][]byte{nil}); err != nil {
					b.Fatal(err)
				}
				if err := tx.Stage(); err != nil {
					b.Fatal(err)
				}
				tx.Abort()
			}
		})
	}
}

func TestCreateResultReserveReplaceAndImportFailClosed(t *testing.T) {
	for _, bad := range [][]byte{nil, {}, {0}, {5}, {1, 1}} {
		s := testStore(t, 8, 4096)
		item := testIntent(t, 1, testStart, GroupID{1}, 0, 1)
		item.Kind = CreateEdge
		tx, err := s.Begin(testStart)
		if err != nil {
			t.Fatal(err)
		}
		class, _, err := tx.Classify([]Intent{item})
		if err != nil || class != Fresh {
			t.Fatal(class, err)
		}
		if err := tx.Reserve([][]byte{bad}); err == nil {
			t.Fatal("invalid Create reserved", bad)
		}
		if err := tx.Reserve([][]byte{{1}}); err != nil {
			t.Fatal(err)
		}
		if err := tx.ReplaceReservedResults([][]byte{bad}); err == nil {
			t.Fatal("invalid Create replacement", bad)
		}
		rows, err := tx.ReservedReceipts()
		if err != nil || !bytes.Equal(rows[0].Result, []byte{1}) {
			t.Fatal(rows, err)
		}
		tx.Abort()
		receipts := committedTestReceipts([]Intent{item}, [][]byte{bad}, time.Hour)
		tx, err = s.Begin(testStart)
		if err != nil {
			t.Fatal(err)
		}
		err = tx.PrepareCommitted(receipts, testStart.UnixMilli())
		tx.Abort()
		if err == nil {
			t.Fatal("invalid committed Create imported", bad)
		}
	}
}

func TestStoreRetentionOwnershipAcrossCooldownReplayAndAbort(t *testing.T) {
	const count = 8
	s := testStore(t, count+1, 8192)
	items := make([]Intent, count)
	ids := make([]ID, count)
	results := make([][]byte, count)
	for i := range count {
		seed := byte(i + 1)
		items[i] = testIntent(t, seed, testStart, GroupID{1}, uint32(i), count)
		items[i].Kind, items[i].HasContrib, items[i].ContribID = AddEdge, true, ContribID{seed}
		ids[i] = items[i].ID
		results[i] = []byte{seed, 0, 0, 1}
	}
	commitTestBatch(t, s, testStart, items, results)
	baseline := s.Stats()
	deadline := testStart.Add(time.Hour)
	if baseline.Entries != count || baseline.Bytes == 0 || baseline.OldestDeadlineMillis != deadline.UnixMilli() {
		t.Fatalf("initial ownership = %+v", baseline)
	}
	assertOwners := func(phase string, retained bool) {
		t.Helper()
		wantRows, wantGroups, wantBytes, wantDeadline := 0, 0, uint64(0), int64(0)
		if retained {
			wantRows, wantGroups, wantBytes, wantDeadline = count, 1, baseline.Bytes, deadline.UnixMilli()
		}
		stats := s.Stats()
		if stats.Entries != wantRows || stats.Bytes != wantBytes || stats.OldestDeadlineMillis != wantDeadline {
			t.Fatalf("%s: ownership = %+v", phase, stats)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if len(s.receipts) != wantRows || len(s.groups) != wantGroups || len(s.contributions) != wantRows ||
			s.deadlines.Len() != wantRows || len(s.deadlines.positions) != wantRows {
			t.Fatalf("%s: receipts=%d groups=%d bindings=%d deadlines=%d positions=%d", phase,
				len(s.receipts), len(s.groups), len(s.contributions), s.deadlines.Len(), len(s.deadlines.positions))
		}
		t.Logf("%s: entries=%d logical_bytes=%d groups=%d bindings=%d deadlines=%d", phase,
			stats.Entries, stats.Bytes, len(s.groups), len(s.contributions), s.deadlines.Len())
	}
	assertOwners("committed", true)

	// A ten-second cooldown does not expire the original one-hour evidence.
	cooldown := testStart.Add(10 * time.Second)
	for range 2 {
		_, observations, err := s.ObserveMany(ids, cooldown)
		if err != nil || len(observations) != count {
			t.Fatalf("cooldown observations = %+v, %v", observations, err)
		}
		for i, observation := range observations {
			if observation.Status != Confirmed || !bytes.Equal(observation.Receipt.Result, results[i]) ||
				observation.Receipt.DeadlineMillis != deadline.UnixMilli() {
				t.Fatalf("cooldown observation %d = %+v", i, observation)
			}
		}
		assertOwners("repeated observation", true)
	}

	// Replaying the same committed envelope must neither add owners nor renew
	// their original deadlines, even when the receiver's clock has advanced.
	replay, err := s.Begin(cooldown)
	if err != nil {
		t.Fatal(err)
	}
	defer replay.Abort()
	if err := replay.PrepareCommitted(committedTestReceipts(items, results, time.Hour), testStart.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := replay.Stage(); err != nil {
		t.Fatal(err)
	}
	replay.Commit()
	assertOwners("committed replay", true)

	staged := testIntent(t, 99, cooldown, GroupID{99}, 0, 1)
	staged.Kind, staged.HasContrib, staged.ContribID = AddEdge, true, ContribID{99}
	tx, err := s.Begin(cooldown)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()
	if class, _, err := tx.Classify([]Intent{staged}); err != nil || class != Fresh {
		t.Fatalf("new stage classification = %v, %v", class, err)
	}
	if err := tx.Reserve([][]byte{{9, 0, 0, 1}}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Stage(); err != nil {
		t.Fatal(err)
	}
	// Model the Store response to a definite external WAL rejection.
	if len(s.receipts) != count+1 || len(s.groups) != 2 || len(s.contributions) != count+1 ||
		s.deadlines.Len() != count+1 || len(s.deadlines.positions) != count+1 || s.bytes <= baseline.Bytes {
		t.Fatal("new stage did not acquire its receipt, group, binding, deadline and byte ownership")
	}
	tx.Abort()
	assertOwners("aborted new stage", true)
	if status, _, err := s.Lookup(staged.ID, cooldown); err != nil || status != NotYetObserved {
		t.Fatalf("aborted receipt observation = %v, %v", status, err)
	}

	_, observations, err := s.ObserveMany(ids, deadline)
	if err != nil || len(observations) != count {
		t.Fatalf("original deadline observations = %+v, %v", observations, err)
	}
	for i, observation := range observations {
		if observation.Status != NoLongerProvable {
			t.Fatalf("receipt %d remains provable at original deadline: %+v", i, observation)
		}
	}
	assertOwners("original deadline", false)
}
