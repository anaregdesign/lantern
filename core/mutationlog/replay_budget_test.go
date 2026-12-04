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

func (*replayBudgetTestStore) WriteReference(wal WAL, entry Entry, _ RetentionPlanner) (MutationOp, error) {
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

func TestNativeLiveQueueRefusesBeforeReplayPinAndKeepsTwoHistoryWindows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const capacity, buffer = 2, 2
		retained := &replayBudgetTestStore{}
		log := New(Options{Capacity: capacity, SubscriberBuffer: buffer, Retained: retained})
		defer func() { _ = log.Close() }()
		for i := uint64(1); i <= 3; i++ {
			if _, err := log.Append(i, ts(int64(i))); err != nil {
				t.Fatal(err)
			}
		}
		queueBytes, err := LiveQueueBytes(buffer)
		if err != nil {
			t.Fatal(err)
		}
		queues := NewLiveQueueBudget(2 * queueBytes)
		history, err := NewReplayBudget(2*capacity*replayEntrySlotBytes, 0)
		if err != nil {
			t.Fatal(err)
		}
		open := func(pos uint64) *Subscription {
			t.Helper()
			stream, err := log.SubscribeStreamWithTickets(pos, nil, history, queues.Reserve)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = stream.Close() })
			return stream
		}
		first, second := open(4), open(4)
		if _, err := log.SubscribeStreamWithTickets(4, nil, history, queues.Reserve); !errors.Is(err, ErrLiveQueueBudgetExceeded) {
			t.Fatalf("empty live queue bypassed aggregate admission: %v", err)
		}
		if _, err := log.SubscribeStreamWithTickets(2, nil, history, queues.Reserve); !errors.Is(err, ErrLiveQueueBudgetExceeded) {
			t.Fatalf("replay changed live queue refusal: %v", err)
		}
		if _, err := log.SubscribeStreamWithTickets(1, nil, history, queues.Reserve); !errors.Is(err, ErrGapped) {
			t.Fatalf("known historical eviction changed under queue pressure: %v", err)
		}
		if retained.pins.Load() != 0 || history.remaining.Load() != 2*capacity*replayEntrySlotBytes {
			t.Fatal("idle admitted queues or refused queues consumed history credits or a pin")
		}
		if err := first.Close(); err != nil {
			t.Fatal(err)
		}
		if err := second.Close(); err != nil {
			t.Fatal(err)
		}
		left, right := open(2), open(2)
		if retained.pins.Load() != 2 || history.remaining.Load() != 0 || queues.remaining.Load() != 0 {
			t.Fatal("two full retained windows must fit independently of their queue charges")
		}
		for _, stream := range []*Subscription{left, right} {
			if err := stream.Close(); err != nil {
				t.Fatal(err)
			}
		}
		if history.remaining.Load() != 2*capacity*replayEntrySlotBytes || queues.remaining.Load() != 2*queueBytes {
			t.Fatal("Close did not clear the independent history and queue owners")
		}
	})
}

func TestNativeLiveQueueRefundsARefusedReplayPin(t *testing.T) {
	queueBytes, err := LiveQueueBytes(1)
	if err != nil {
		t.Fatal(err)
	}
	queues := NewLiveQueueBudget(queueBytes)
	fault := errors.New("retained pin refused")
	store := &replayBudgetTestStore{beforePin: func() error {
		if queues.remaining.Load() != 0 {
			t.Error("pin attempted before queue reservation")
		}
		return fault
	}}
	log := New(Options{SubscriberBuffer: 1, Retained: store})
	defer func() { _ = log.Close() }()
	if _, err := log.Append(1, ts(1)); err != nil {
		t.Fatal(err)
	}
	if _, err := log.SubscribeStreamWithTickets(1, nil, nil, queues.Reserve); !errors.Is(err, fault) {
		t.Fatalf("opening retained replay = %v", err)
	}
	if queues.remaining.Load() != queueBytes {
		t.Fatal("failed pin retained queue bytes")
	}
}

func TestNativeLiveQueueDropClearsSlotsBeforeRefund(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		queueBytes, err := LiveQueueBytes(1)
		if err != nil {
			t.Fatal(err)
		}
		queues := NewLiveQueueBudget(queueBytes)
		log := New(Options{Capacity: 3, SubscriberBuffer: 1, Retained: &replayBudgetTestStore{}})
		defer func() { _ = log.Close() }()
		stream, err := log.SubscribeStreamWithTickets(1, nil, nil, queues.Reserve)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = stream.Close() }()
		var registered *subscription
		log.subsMu.Lock()
		for sub := range log.subscribers {
			registered = sub
		}
		log.subsMu.Unlock()
		if registered == nil {
			t.Fatal("fixture did not capture the live queue")
		}
		for i := uint64(1); i <= 3; i++ {
			if _, err := log.Append(i, ts(int64(i))); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
		}
		<-stream.stopped
		if !errors.Is(stream.Err(), ErrSubscriptionLost) || registered.ch != nil || queues.remaining.Load() != queueBytes {
			t.Fatalf("drop retained its channel or changed outcome: %v, channel=%v, bytes=%d", stream.Err(), registered.ch, queues.remaining.Load())
		}
		resumed, err := log.SubscribeStreamWithTickets(1, nil, nil, queues.Reserve)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resumed.Close() }()
		for pos := uint64(1); pos <= 3; pos++ {
			entry, deliver, err := resumed.ResolveDelivery(t.Context(), <-resumed.Entries())
			if err != nil || !deliver || entry.Seq != pos || entry.Op != pos {
				t.Fatalf("queue overflow altered replay at %d: %+v %t %v", pos, entry, deliver, err)
			}
		}
	})
}
