package mutationlog

import (
	"errors"
	"math"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

func TestReplayBudgetReservesExactSuffixBeforePin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		retained := &replayBudgetTestStore{}
		log := New(Options{Capacity: 4, Retained: retained})
		defer log.Close()
		for i := 1; i <= 4; i++ {
			if _, err := log.Append(i, ts(int64(i))); err != nil {
				t.Fatal(err)
			}
		}
		const referenceBytes = 16
		const limit = 2 * (replayEntrySlotBytes + referenceBytes)
		budget, err := NewReplayBudget(limit, referenceBytes)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := log.SubscribeStreamWithReplayBudget(2, nil, budget); !errors.Is(err, ErrReplayBudgetExceeded) {
			t.Fatalf("three retained references admitted into two slots: %v", err)
		}
		if retained.pins.Load() != 0 {
			t.Fatal("a refused suffix opened durable storage")
		}
		stream, err := log.SubscribeStreamWithReplayBudget(3, nil, budget)
		if err != nil {
			t.Fatal(err)
		}
		defer stream.Close()
		if remaining := budget.remaining.Load(); remaining != 0 {
			t.Fatalf("two-reference suffix left %d bytes", remaining)
		}
		if _, err := log.SubscribeStreamWithReplayBudget(4, nil, budget); !errors.Is(err, ErrReplayBudgetExceeded) {
			t.Fatalf("second replay ignored aggregate pressure: %v", err)
		}
		if _, err := log.SubscribeStreamWithReplayBudget(0, nil, budget); !errors.Is(err, ErrGapped) {
			t.Fatalf("gapped cursor treated as budget pressure: %v", err)
		}
		live, err := log.SubscribeStreamWithReplayBudget(5, nil, budget)
		if err != nil {
			t.Fatalf("pressure blocked live subscription: %v", err)
		}
		if err := live.Close(); err != nil {
			t.Fatal(err)
		}
		if retained.pins.Load() != 1 {
			t.Fatalf("refused or live subscribes opened more than one pin: %d", retained.pins.Load())
		}
		if e := <-stream.Entries(); e.Seq != 3 || e.Op != 3 {
			t.Fatalf("first replay entry = %+v", e)
		}
		synctest.Wait()
		if remaining := budget.remaining.Load(); remaining != limit {
			t.Fatalf("blocked last delivery still owns %d replay bytes", limit-remaining)
		}
		retry, err := log.SubscribeStreamWithReplayBudget(3, nil, budget)
		if err != nil {
			t.Fatalf("last frame prevented another replay: %v", err)
		}
		if e := <-stream.Entries(); e.Seq != 4 || e.Op != 4 {
			t.Fatalf("final replay entry = %+v", e)
		}
		if remaining := budget.remaining.Load(); remaining != 0 {
			t.Fatalf("retry's pending replay was not charged: %d bytes remain", remaining)
		}
		if err := retry.Close(); err != nil {
			t.Fatal(err)
		}
		if remaining := budget.remaining.Load(); remaining != limit {
			t.Fatalf("cancel released %d bytes, want %d", remaining, limit)
		}
	})
}

func TestReplayBudgetReleasesRefusedStoragePin(t *testing.T) {
	budget, err := NewReplayBudget(replayEntrySlotBytes, 0)
	if err != nil {
		t.Fatal(err)
	}
	fault := errors.New("retained pin refused")
	retained := &replayBudgetTestStore{beforePin: func() error {
		if remaining := budget.remaining.Load(); remaining != 0 {
			t.Errorf("pin started before reserving replay bytes: %d remaining", remaining)
		}
		return fault
	}}
	log := New(Options{Retained: retained})
	defer log.Close()
	if _, err := log.Append(1, ts(1)); err != nil {
		t.Fatal(err)
	}
	if _, err := log.SubscribeStreamWithReplayBudget(1, nil, budget); !errors.Is(err, fault) {
		t.Fatalf("storage pin failure = %v", err)
	}
	if remaining := budget.remaining.Load(); remaining != replayEntrySlotBytes {
		t.Fatalf("failed pin stranded %d bytes", replayEntrySlotBytes-remaining)
	}
}

func TestReplayBudgetReportsPressureOnLaterWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		retained := &replayBudgetTestStore{}
		log := New(Options{Capacity: 3, Retained: retained})
		defer log.Close()
		budget, err := NewReplayBudget(2*replayEntrySlotBytes, 0)
		if err != nil {
			t.Fatal(err)
		}
		appendEntry := func(i int) {
			t.Helper()
			if _, err := log.Append(i, ts(int64(i))); err != nil {
				t.Fatal(err)
			}
		}
		subscribe := func(from uint64) *Subscription {
			t.Helper()
			stream, err := log.SubscribeStreamWithReplayBudget(from, nil, budget)
			if err != nil {
				t.Fatal(err)
			}
			return stream
		}

		appendEntry(1)
		first := subscribe(1)
		defer first.Close()
		synctest.Wait() // The single entry is detached and the replay budget restored.
		appendEntry(2)
		appendEntry(3)
		second := subscribe(2)
		defer second.Close()
		if e := <-first.Entries(); e.Seq != 1 || e.Op != 1 {
			t.Fatalf("admitted first window = %+v", e)
		}
		if _, open := <-first.Entries(); open || !errors.Is(first.Err(), ErrReplayBudgetExceeded) {
			t.Fatalf("later window missed budget pressure: open=%t err=%v", open, first.Err())
		}
		if retained.pins.Load() != 2 {
			t.Fatal("budget refusal opened another durable reader")
		}
		if err := second.Close(); err != nil {
			t.Fatal(err)
		}
		retry := subscribe(2)
		defer retry.Close()
		for _, want := range []uint64{2, 3} {
			if e := <-retry.Entries(); e.Seq != want || e.Op != int(want) {
				t.Fatalf("retry of retained sequence %d = %+v", want, e)
			}
		}
	})
}

func TestReplayBudgetRejectsOverflow(t *testing.T) {
	if _, err := NewReplayBudget(math.MaxUint64, math.MaxUint64); err == nil {
		t.Fatal("constructor accepted an overflowing per-entry charge")
	}
	budget, err := NewReplayBudget(math.MaxUint64, math.MaxUint64-replayEntrySlotBytes)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := budget.reserve(2); !errors.Is(err, ErrReplayBudgetExceeded) || budget.remaining.Load() != math.MaxUint64 {
		t.Fatalf("overflowing suffix changed budget: %v/%d", err, budget.remaining.Load())
	}
}

type replayBudgetTestStore struct {
	pins      atomic.Uint64
	beforePin func() error
}

func (*replayBudgetTestStore) WriteReference(wal WAL, entry Entry) (MutationOp, error) {
	return entry.Op, wal.Write(entry)
}

func (*replayBudgetTestStore) CheckReference(Entry, MutationOp) {}

func (s *replayBudgetTestStore) Pin() (RetainedReader, error) {
	s.pins.Add(1)
	if s.beforePin != nil {
		if err := s.beforePin(); err != nil {
			return nil, err
		}
	}
	return replayBudgetTestReader{}, nil
}

type replayBudgetTestReader struct{}

func (replayBudgetTestReader) Read(entry Entry) (Entry, error) { return entry, nil }
func (replayBudgetTestReader) Close() error                    { return nil }
