package mutationreceipt

import (
	"bytes"
	"errors"
	"reflect"
	"sort"
	"testing"
	"time"
)

func snapshotFixture(t *testing.T) (Config, Snapshot, Intent, Intent) {
	t.Helper()
	config := Config{Epoch: Epoch{1}, Retention: time.Hour, MaxEntries: 3, MaxBytes: 1000}
	s, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	first := testIntent(t, 1, testStart, GroupID{1}, 0, 1)
	first.Kind, first.HasContrib, first.ContribID = AddEdge, true, ContribID{9}
	second := testIntent(t, 2, testStart.Add(time.Minute), GroupID{2}, 0, 1)
	commitTestBatch(t, s, testStart, []Intent{first}, [][]byte{[]byte("first")})
	commitTestBatch(t, s, testStart.Add(time.Minute), []Intent{second}, [][]byte{[]byte("second")})
	state, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	return config, state, first, second
}

func cloneSnapshot(state Snapshot) Snapshot {
	state.Receipts = append([]Receipt(nil), state.Receipts...)
	for i := range state.Receipts {
		state.Receipts[i] = cloneReceipt(state.Receipts[i])
	}
	return state
}

func TestSnapshotEdgeContributionDeleteOriginalResultPresence(t *testing.T) {
	s := testStore(t, 1, 1000)
	item := testIntent(t, 1, testStart, GroupID{1}, 0, 1)
	item.Kind = DeleteEdgeContribution
	commitTestBatch(t, s, testStart, []Intent{item}, [][]byte{{0}})
	state, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	restored, err := NewFromSnapshot(Config{
		Epoch: Epoch{1}, Retention: time.Hour, MaxEntries: 1, MaxBytes: 1000,
	}, state)
	if err != nil {
		t.Fatal(err)
	}
	status, receipt, err := restored.Lookup(item.ID, testStart)
	if err != nil || status != Confirmed || !bytes.Equal(receipt.Result, []byte{0}) {
		t.Fatalf("restored original false result = %v, %+v, %v", status, receipt, err)
	}
	for _, bad := range [][]byte{nil, {}, {2}} {
		invalid := cloneSnapshot(state)
		invalid.Receipts[0].Result = bad
		if _, err := NewFromSnapshot(Config{
			Epoch: Epoch{1}, Retention: time.Hour, MaxEntries: 1, MaxBytes: 1000,
		}, invalid); !errors.Is(err, ErrInvalidSnapshot) {
			t.Fatalf("restored absent/invalid original result %v = %v", bad, err)
		}
	}
}

func TestSnapshotRoundTripPreservesResultsIndexesAndClock(t *testing.T) {
	config, state, first, second := snapshotFixture(t)
	if state.Version != snapshotVersion || state.Epoch != config.Epoch ||
		state.ClockHighWaterMillis != testStart.Add(time.Minute).UnixMilli() ||
		len(state.Receipts) != 2 || state.Receipts[0].ID != first.ID ||
		state.Receipts[1].ID != second.ID {
		t.Fatalf("unexpected snapshot header/order: %+v", state)
	}
	if got := state.ClockHighWater(); !got.Equal(testStart.Add(time.Minute)) {
		t.Fatalf("clock high-water = %v", got)
	}
	restored, err := NewFromSnapshot(config, state)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range []Intent{first, second} {
		if rows := restored.groups[item.Group]; rows == nil || rows.count != 1 ||
			rows.single != item.ID || rows.items != nil {
			t.Fatalf("restored single-item group index = %+v, want inline ID without map", rows)
		}
	}
	got, err := restored.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, state) {
		t.Fatalf("restored snapshot = %+v, want %+v", got, state)
	}
	state.Receipts[0].Result[0] = 'X'
	if status, receipt, err := restored.Lookup(first.ID, testStart.Add(2*time.Minute)); err != nil || status != Confirmed || string(receipt.Result) != "first" {
		t.Fatalf("restored original result = %v, %+v, %v", status, receipt, err)
	}
	tx, err := restored.Begin(testStart.Add(2 * time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	classification, receipts, err := tx.Classify([]Intent{first})
	tx.Abort()
	if err != nil || classification != Duplicate || string(receipts[0].Result) != "first" {
		t.Fatalf("restored duplicate = %v, %+v, %v", classification, receipts, err)
	}
	other := testIntent(t, 3, testStart.Add(2*time.Minute), GroupID{3}, 0, 1)
	other.Kind, other.HasContrib, other.ContribID = AddEdge, true, first.ContribID
	tx, err = restored.Begin(testStart.Add(2 * time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = tx.Classify([]Intent{other})
	tx.Abort()
	if !errors.Is(err, ErrContributionConflict) {
		t.Fatalf("restored contribution binding = %v", err)
	}
}

func TestMatchesSnapshotMatchesExactExportWithoutAllocating(t *testing.T) {
	config, state, _, _ := snapshotFixture(t)
	store, err := NewFromSnapshot(config, state)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func(*Snapshot)
	}{
		{name: "exact", change: func(*Snapshot) {}},
		{name: "version", change: func(s *Snapshot) { s.Version++ }},
		{name: "epoch", change: func(s *Snapshot) { s.Epoch[0] ^= 1 }},
		{name: "policy", change: func(s *Snapshot) { s.PolicyFingerprint[0] ^= 1 }},
		{name: "clock", change: func(s *Snapshot) { s.ClockHighWaterMillis++ }},
		{name: "missing receipt", change: func(s *Snapshot) { s.Receipts = s.Receipts[:1] }},
		{name: "duplicate receipt", change: func(s *Snapshot) { s.Receipts[1] = s.Receipts[0] }},
		{name: "receipt order", change: func(s *Snapshot) { s.Receipts[0], s.Receipts[1] = s.Receipts[1], s.Receipts[0] }},
		{name: "group binding", change: func(s *Snapshot) { s.Receipts[0].Group[0] ^= 1 }},
		{name: "resource", change: func(s *Snapshot) { s.Receipts[0].Resource.Key += "-changed" }},
		{name: "result bytes", change: func(s *Snapshot) { s.Receipts[0].Result[0] ^= 1 }},
		{name: "deadline", change: func(s *Snapshot) { s.Receipts[0].DeadlineMillis++ }},
		{name: "lifecycle", change: func(s *Snapshot) { s.Receipts[0].LifecycleReduction = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := cloneSnapshot(state)
			tc.change(&candidate)
			match, highWater, err := store.MatchesSnapshot(candidate)
			if err != nil || highWater != state.ClockHighWaterMillis || match != reflect.DeepEqual(state, candidate) {
				t.Fatalf("receipt comparison = %t/%d/%v", match, highWater, err)
			}
		})
	}
	if allocs := testing.AllocsPerRun(10, func() {
		if match, _, err := store.MatchesSnapshot(state); err != nil || !match {
			t.Fatal("exact observed snapshot did not match")
		}
	}); allocs != 0 {
		t.Fatalf("exact receipt comparison allocated %.0f objects", allocs)
	}
}

func TestMatchesSnapshotDoesNotAdvanceClockOrExpireRows(t *testing.T) {
	config, observed, first, _ := snapshotFixture(t)
	writeFault := errors.New("metadata sync failed")
	var persisted []int64
	faulted := false
	store, err := NewFromSnapshotWithClockHighWaterSink(config, observed, func(ms int64) error {
		if faulted {
			return writeFault
		}
		persisted = append(persisted, ms)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	deadline := observed.Receipts[0].DeadlineMillis
	future := observed
	future.ClockHighWaterMillis = deadline
	if match, highWater, err := store.MatchesSnapshot(future); err != nil || match || highWater != observed.ClockHighWaterMillis {
		t.Fatalf("future reference matched or advanced Store: %t/%d/%v", match, highWater, err)
	}
	if match, _, err := store.MatchesSnapshot(observed); err != nil || !match || len(persisted) != 1 {
		t.Fatalf("observed reference did not retain unexpired cut: %t/%v, persisted %v", match, err, persisted)
	}
	if status, _, err := store.Lookup(first.ID, time.UnixMilli(deadline)); err != nil || status != NoLongerProvable {
		t.Fatalf("receipt at deadline = %v/%v", status, err)
	}
	if match, highWater, err := store.MatchesSnapshot(observed); err != nil || match || highWater != deadline ||
		len(persisted) != 2 || persisted[1] != deadline {
		t.Fatalf("changed observation = %t/%d/%v, persisted %v", match, highWater, err, persisted)
	}
	current, err := store.Snapshot()
	if err != nil || len(current.Receipts) != 1 {
		t.Fatalf("Store after receipt expiry = %+v/%v", current, err)
	}
	if match, highWater, err := store.MatchesSnapshot(current); err != nil || !match || highWater != deadline {
		t.Fatalf("new observation did not match = %t/%d/%v", match, highWater, err)
	}
	faulted = true
	if _, _, err := store.ObserveMany(nil, time.UnixMilli(deadline+1)); !errors.Is(err, writeFault) {
		t.Fatalf("failed to fault high-water sink: %v", err)
	}
	_, snapshotErr := store.Snapshot()
	if match, _, err := store.MatchesSnapshot(observed); match || err != snapshotErr ||
		!errors.Is(err, ErrHighWaterPersistence) || !errors.Is(err, writeFault) {
		t.Fatalf("faulted Store comparison = %t/%v, export error %v", match, err, snapshotErr)
	}
}

func TestMatchesSnapshotPreservesCanonicalEmptySlices(t *testing.T) {
	store := testStore(t, 2, 1000)
	check := func(mutate func(*Snapshot)) {
		t.Helper()
		state, err := store.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		if match, _, err := store.MatchesSnapshot(state); err != nil || !match {
			t.Fatalf("canonical Store state = %t/%v", match, err)
		}
		mutate(&state)
		if match, _, err := store.MatchesSnapshot(state); err != nil || match {
			t.Fatalf("noncanonical Store state = %t/%v", match, err)
		}
	}
	check(func(s *Snapshot) { s.Receipts = nil })
	item := testIntent(t, 1, testStart, GroupID{1}, 0, 1)
	commitTestBatch(t, store, testStart, []Intent{item}, [][]byte{nil})
	check(func(s *Snapshot) { s.Receipts[0].Result = []byte{} })
}

func TestSnapshotRestoreHigherClockEvictsExpiredButNeverReopensID(t *testing.T) {
	config, state, first, second := snapshotFixture(t)
	config.ClockHighWater = testStart.Add(time.Hour + 30*time.Second)
	restored, err := NewFromSnapshot(config, state)
	if err != nil {
		t.Fatal(err)
	}

	if got := restored.Stats(); got.Entries != 1 || got.HighWaterMillis != config.ClockHighWater.UnixMilli() {
		t.Fatalf("higher-clock restore stats = %+v", got)
	}
	if status, _, err := restored.Lookup(first.ID, testStart); err != nil || status != NoLongerProvable {
		t.Fatalf("expired ID after backward clock = %v, %v", status, err)
	}
	if status, _, err := restored.Lookup(second.ID, testStart); err != nil || status != Confirmed {
		t.Fatalf("still-live ID after backward clock = %v, %v", status, err)
	}
}

func TestSnapshotInstallPreservesIdentityAndReversibleState(t *testing.T) {
	config, candidate, first, _ := snapshotFixture(t)
	var persisted []int64
	live, err := NewWithClockHighWaterSink(config, func(ms int64) error {
		persisted = append(persisted, ms)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	original := testIntent(t, 9, testStart.Add(2*time.Minute), GroupID{9}, 0, 1)
	commitTestBatch(t, live, testStart.Add(2*time.Minute), []Intent{original}, [][]byte{[]byte("original")})
	absent := testIntent(t, 10, testStart.Add(3*time.Minute), GroupID{10}, 0, 1)
	if _, _, err := live.Lookup(absent.ID, testStart.Add(time.Hour+30*time.Second)); err != nil {
		t.Fatal(err)
	}
	originalHighWater := live.Stats().HighWaterMillis
	persistedBeforeStage := len(persisted)

	stage, err := live.BeginSnapshotInstall(candidate)
	if stage != nil || !errors.Is(err, ErrSnapshotDoesNotDominate) {
		t.Fatalf("receipt-regressing install = %p, %v", stage, err)
	}
	if len(persisted) != persistedBeforeStage {
		t.Fatal("rejected install persisted high-water")
	}
	if status, receipt, err := live.Lookup(original.ID, time.UnixMilli(originalHighWater)); err != nil ||
		status != Confirmed || string(receipt.Result) != "original" {
		t.Fatalf("rejected install lost original state: %v, %+v, %v", status, receipt, err)
	}

	current, err := live.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(current.Receipts) != 1 || current.Receipts[0].ID != original.ID {
		t.Fatalf("current retained receipts = %+v", current.Receipts)
	}
	dominating := cloneSnapshot(candidate)
	dominating.Receipts = append(dominating.Receipts, current.Receipts[0])
	sort.Slice(dominating.Receipts, func(i, j int) bool {
		return bytes.Compare(dominating.Receipts[i].ID[:], dominating.Receipts[j].ID[:]) < 0
	})

	stage, err = live.BeginSnapshotInstall(dominating)
	if err != nil {
		t.Fatal(err)
	}
	if len(persisted) != persistedBeforeStage {
		t.Fatal("reversible install persisted high-water before its enclosing durable boundary")
	}
	stage.Abort()
	if status, receipt, err := live.Lookup(original.ID, time.UnixMilli(originalHighWater)); err != nil ||
		status != Confirmed || string(receipt.Result) != "original" {
		t.Fatalf("aborted install lost original state: %v, %+v, %v", status, receipt, err)
	}
	if got := live.Stats().HighWaterMillis; got != originalHighWater {
		t.Fatalf("aborted install high-water = %d, want %d", got, originalHighWater)
	}

	stage, err = live.BeginSnapshotInstall(dominating)
	if err != nil {
		t.Fatal(err)
	}
	stage.Commit()
	if status, _, err := live.Lookup(first.ID, time.UnixMilli(originalHighWater)); err != nil ||
		status != NoLongerProvable {
		t.Fatalf("committed install retained candidate row expired by local high-water: %v, %v", status, err)
	}
	if status, receipt, err := live.Lookup(original.ID, time.UnixMilli(originalHighWater)); err != nil ||
		status != Confirmed || string(receipt.Result) != "original" {
		t.Fatalf("committed install lost receiver receipt: %v, %+v, %v", status, receipt, err)
	}
	if got := live.Stats().HighWaterMillis; got != originalHighWater {
		t.Fatalf("committed install regressed high-water = %d, want %d", got, originalHighWater)
	}
}

func TestSnapshotRestoreBindsHighWaterSinkAfterValidation(t *testing.T) {
	config, state, first, _ := snapshotFixture(t)
	config.ClockHighWater = testStart.Add(time.Hour + 30*time.Second)
	writes := 0
	corrupt := cloneSnapshot(state)
	corrupt.PolicyFingerprint[0] ^= 1
	if s, err := NewFromSnapshotWithClockHighWaterSink(config, corrupt, func(int64) error {
		writes++
		return nil
	}); s != nil || !errors.Is(err, ErrInvalidSnapshot) || writes != 0 {
		t.Fatalf("invalid snapshot persisted metadata: %p, %v, writes %d", s, err, writes)
	}
	var persisted int64
	restored, err := NewFromSnapshotWithClockHighWaterSink(config, state, func(ms int64) error {
		writes++
		persisted = ms
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if writes != 1 || persisted != config.ClockHighWater.UnixMilli() {
		t.Fatalf("persisted restored high-water = %d, writes %d", persisted, writes)
	}
	if status, _, err := restored.Lookup(first.ID, testStart); err != nil || status != NoLongerProvable {
		t.Fatalf("restored backward-clock status = %v, %v", status, err)
	}
	writeErr := errors.New("metadata sync failed")
	if s, err := NewFromSnapshotWithClockHighWaterSink(config, state, func(int64) error { return writeErr }); s != nil || !errors.Is(err, ErrHighWaterPersistence) || !errors.Is(err, writeErr) {
		t.Fatalf("failed restore sink = %p, %v", s, err)
	}
}

func TestSnapshotAllowsPartiallyExpiredLogicalCall(t *testing.T) {
	config := Config{Epoch: Epoch{1}, Retention: time.Hour, MaxEntries: 2, MaxBytes: 1000}
	s, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	items := []Intent{
		testIntent(t, 1, testStart, GroupID{9}, 0, 2),
		testIntent(t, 2, testStart.Add(time.Minute), GroupID{9}, 1, 2),
	}
	commitTestBatch(t, s, testStart.Add(time.Minute), items, [][]byte{[]byte("first"), []byte("second")})
	if status, _, err := s.Lookup(items[0].ID, testStart.Add(time.Hour+30*time.Second)); err != nil || status != NoLongerProvable {
		t.Fatalf("first expired item = %v, %v", status, err)
	}
	state, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Receipts) != 1 || state.Receipts[0].Index != 1 {
		t.Fatalf("partial group snapshot = %+v", state.Receipts)
	}
	restored, err := NewFromSnapshot(config, state)
	if err != nil {
		t.Fatal(err)
	}
	if rows := restored.groups[items[1].Group]; rows == nil || rows.count != 2 ||
		len(rows.items) != 1 || rows.items[1] != items[1].ID {
		t.Fatalf("partially expired multi-item group index = %+v", rows)
	}
	if status, receipt, err := restored.Lookup(items[1].ID, testStart); err != nil || status != Confirmed || string(receipt.Result) != "second" {
		t.Fatalf("surviving item = %v, %+v, %v", status, receipt, err)
	}
}

func TestSnapshotWaitsForStagedReceiptPublication(t *testing.T) {
	s := testStore(t, 1, 1000)
	item := testIntent(t, 1, testStart, GroupID{1}, 0, 1)
	tx, err := s.Begin(testStart)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()
	if class, _, err := tx.Classify([]Intent{item}); err != nil || class != Fresh {
		t.Fatalf("classify = %v, %v", class, err)
	}
	if err := tx.Reserve([][]byte{[]byte("tentative")}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Stage(); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	finished := make(chan Snapshot, 1)
	errorsSeen := make(chan error, 1)
	go func() {
		close(started)
		state, err := s.Snapshot()
		errorsSeen <- err
		finished <- state
	}()
	<-started
	select {
	case <-finished:
		t.Fatal("snapshot exposed a tentative receipt")
	case <-time.After(20 * time.Millisecond):
	}
	tx.Abort()
	select {
	case state := <-finished:
		if err := <-errorsSeen; err != nil {
			t.Fatal(err)
		}
		if len(state.Receipts) != 0 {
			t.Fatalf("aborted receipt in snapshot: %+v", state.Receipts)
		}
	case <-time.After(time.Second):
		t.Fatal("snapshot did not resume after Abort")
	}
}

func TestSnapshotRefusesRetiredEpochRowsWithoutPartialExport(t *testing.T) {
	s := testStore(t, 2, 1000)
	active := testIntent(t, 1, testStart, GroupID{1}, 0, 1)
	commitTestBatch(t, s, testStart, []Intent{active}, [][]byte{nil})
	oldID, err := NewID(Epoch{2}, testStart, [24]byte{2})
	if err != nil {
		t.Fatal(err)
	}
	old := Receipt{
		Intent:         Intent{ID: oldID, Group: GroupID{2}, Count: 1, Kind: PutVertex},
		DeadlineMillis: testStart.Add(time.Hour).UnixMilli(),
	}
	s.mu.Lock()
	s.receipts[oldID] = old
	s.deadlines.insert(deadlineEntry{id: oldID, deadlineMS: old.DeadlineMillis})
	s.bytes += old.cost()
	s.mu.Unlock()
	state, err := s.Snapshot()
	if !errors.Is(err, ErrRetiredEpochSnapshot) || len(state.Receipts) != 0 {
		t.Fatalf("retired-epoch export = %+v, %v", state, err)
	}
	if match, _, err := s.MatchesSnapshot(Snapshot{}); match || !errors.Is(err, ErrRetiredEpochSnapshot) {
		t.Fatalf("retired-epoch comparison = %t/%v", match, err)
	}
	s.mu.Lock()
	delete(s.receipts, oldID)
	s.receipts[ID{}] = Receipt{}
	s.mu.Unlock()
	if _, err := s.Snapshot(); !errors.Is(err, ErrInvalidSnapshot) {
		t.Fatalf("invalid ID export = %v", err)
	}
	if match, _, err := s.MatchesSnapshot(Snapshot{}); match || !errors.Is(err, ErrInvalidSnapshot) {
		t.Fatalf("invalid ID comparison = %t/%v", match, err)
	}
}

func TestSnapshotRestoreRejectsCorruptOrIncompatibleState(t *testing.T) {
	config, state, _, _ := snapshotFixture(t)
	if err := ValidateSnapshot(config, state); err != nil {
		t.Fatalf("validate valid snapshot: %v", err)
	}
	sameClock := config
	sameClock.ClockHighWater = state.ClockHighWater()
	if err := ValidateCanonicalSnapshot(sameClock, state); err != nil {
		t.Fatalf("validate canonical snapshot: %v", err)
	}
	noncanonical := cloneSnapshot(state)
	noncanonical.Receipts[0].Result = []byte{}
	if err := ValidateSnapshot(sameClock, noncanonical); err != nil {
		t.Fatalf("ordinary restore no longer accepts a normalizable result: %v", err)
	}
	if err := ValidateCanonicalSnapshot(sameClock, noncanonical); !errors.Is(err, ErrInvalidSnapshot) {
		t.Fatalf("canonical validation accepted a normalizable result: %v", err)
	}
	cases := []struct {
		name   string
		mutate func(*Snapshot)
	}{
		{"version", func(s *Snapshot) { s.Version++ }},
		{"epoch", func(s *Snapshot) { s.Epoch = Epoch{2} }},
		{"fingerprint", func(s *Snapshot) { s.PolicyFingerprint[0] ^= 1 }},
		{"negative clock", func(s *Snapshot) { s.ClockHighWaterMillis = -1 }},
		{"unsorted", func(s *Snapshot) { s.Receipts[0], s.Receipts[1] = s.Receipts[1], s.Receipts[0] }},
		{"duplicate", func(s *Snapshot) { s.Receipts[1] = s.Receipts[0] }},
		{"deadline", func(s *Snapshot) { s.Receipts[0].DeadlineMillis++ }},
		{"group", func(s *Snapshot) { s.Receipts[0].Group = GroupID{} }},
		{"duplicate group index", func(s *Snapshot) { s.Receipts[1].Group = s.Receipts[0].Group }},
		{"mismatched group count", func(s *Snapshot) {
			s.Receipts[1].Group = s.Receipts[0].Group
			s.Receipts[1].Count = 2
		}},
		{"kind", func(s *Snapshot) { s.Receipts[0].Kind = 255 }},
		{"contribution", func(s *Snapshot) { s.Receipts[0].ContribID = ContribID{} }},
		{"duplicate contribution", func(s *Snapshot) {
			s.Receipts[1].Kind = AddEdge
			s.Receipts[1].HasContrib = true
			s.Receipts[1].ContribID = s.Receipts[0].ContribID
		}},
		{"byte capacity", func(s *Snapshot) { s.Receipts[0].Result = make([]byte, 1000) }},
		{"malformed ID", func(s *Snapshot) { s.Receipts[0].ID[0] = 255 }},
		{"expired at snapshot", func(s *Snapshot) { s.ClockHighWaterMillis = testStart.Add(time.Hour).UnixMilli() }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			corrupt := cloneSnapshot(state)
			tc.mutate(&corrupt)
			if _, err := NewFromSnapshot(config, corrupt); !errors.Is(err, ErrInvalidSnapshot) {
				t.Fatalf("restore error = %v, want invalid snapshot", err)
			}
			if err := ValidateSnapshot(config, corrupt); !errors.Is(err, ErrInvalidSnapshot) {
				t.Fatalf("validation error = %v, want invalid snapshot", err)
			}
		})
	}
	changedPolicy := config
	changedPolicy.Retention = 2 * time.Hour
	if _, err := NewFromSnapshot(changedPolicy, state); !errors.Is(err, ErrInvalidSnapshot) {
		t.Fatalf("changed policy = %v", err)
	}
	// A later clock may discard the first row, but corruption in the
	// original backup must still be rejected before that eviction.
	duplicate := cloneSnapshot(state)
	duplicate.Receipts[1].Kind = AddEdge
	duplicate.Receipts[1].HasContrib = true
	duplicate.Receipts[1].ContribID = duplicate.Receipts[0].ContribID
	config.ClockHighWater = testStart.Add(time.Hour + 30*time.Second)
	if err := ValidateSnapshot(config, state); err != nil {
		t.Fatalf("validate with newer clock: %v", err)
	}
	if err := ValidateCanonicalSnapshot(config, state); !errors.Is(err, ErrInvalidSnapshot) {
		t.Fatalf("same-clock validation accepted a newer floor: %v", err)
	}
	if err := ValidateSnapshot(config, duplicate); !errors.Is(err, ErrInvalidSnapshot) {
		t.Fatalf("validate corrupt expired binding = %v", err)
	}
	if _, err := NewFromSnapshot(config, duplicate); !errors.Is(err, ErrInvalidSnapshot) {
		t.Fatalf("corrupt expired binding = %v", err)
	}
}

func TestSnapshotRestoreBoundsRelationshipsByEntryCapacity(t *testing.T) {
	config := Config{
		Epoch:          Epoch{1},
		Retention:      time.Hour,
		MaxEntries:     1,
		MaxBytes:       1000,
		ClockHighWater: testStart,
	}
	store, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	empty, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	oversized := func(count int) Snapshot {
		state := cloneSnapshot(empty)
		state.Receipts = make([]Receipt, count)
		for i := range state.Receipts {
			intent := numberedIntent(t, uint32(i+1), testStart)
			state.Receipts[i] = Receipt{
				Intent:         intent,
				DeadlineMillis: testStart.Add(time.Hour).UnixMilli(),
			}
		}
		state.Receipts[len(state.Receipts)-1].Group = state.Receipts[0].Group
		return state
	}
	small := oversized(2)
	large := oversized(128)
	for name, state := range map[string]Snapshot{"small": small, "large": large} {
		t.Run(name, func(t *testing.T) {
			if _, err := NewFromSnapshot(config, state); !errors.Is(err, ErrInvalidSnapshot) {
				t.Fatalf("entry overflow = %v, want invalid snapshot", err)
			}
		})
	}

	smallAllocs := testing.AllocsPerRun(10, func() {
		_, _ = NewFromSnapshot(config, small)
	})
	largeAllocs := testing.AllocsPerRun(10, func() {
		_, _ = NewFromSnapshot(config, large)
	})
	if largeAllocs > smallAllocs+1 {
		t.Fatalf(
			"oversized relationship validation allocations grew with input: small=%v large=%v",
			smallAllocs,
			largeAllocs,
		)
	}
}

func TestSnapshotCreateOriginalOutcomesArePreservedAndCorruptionRejected(t *testing.T) {
	config := Config{Epoch: Epoch{1}, Retention: time.Hour, MaxEntries: 8, MaxBytes: 4096}
	s, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	for outcome := byte(1); outcome <= 4; outcome++ {
		item := testIntent(t, outcome, testStart, GroupID{outcome}, 0, 1)
		item.Kind = CreateEdge
		commitTestBatch(t, s, testStart, []Intent{item}, [][]byte{{outcome}})
	}
	state, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	restored, err := NewFromSnapshot(config, state)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range state.Receipts {
		status, got, err := restored.Lookup(row.ID, testStart)
		if err != nil || status != Confirmed || !reflect.DeepEqual(got, row) {
			t.Fatalf("original Create changed: %v, %+v, %v", status, got, err)
		}
	}
	for _, bad := range [][]byte{nil, {}, {0}, {5}, {1, 1}} {
		corrupt := cloneSnapshot(state)
		corrupt.Receipts[0].Result = bad
		if _, err := NewFromSnapshot(config, corrupt); !errors.Is(err, ErrInvalidSnapshot) {
			t.Fatalf("corrupt Create accepted %v: %v", bad, err)
		}
	}
}
