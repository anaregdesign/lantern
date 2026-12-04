package mutationlog

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

type liveTicketTestStore struct {
	testRingReferenceStore
	pins, closes, reads atomic.Uint64
	readContext         func(context.Context, Entry) (Entry, error)
}

func (s *liveTicketTestStore) Pin() (RetainedReader, error) {
	s.pins.Add(1)
	return s, nil
}

func (s *liveTicketTestStore) Read(ref Entry) (Entry, error) {
	s.reads.Add(1)
	if ref.Op != ref.Seq {
		return Entry{}, ErrInvalidLiveTicket
	}
	ref.Op = "durable payload"
	return ref, nil
}

func (s *liveTicketTestStore) ReadContext(ctx context.Context, ref Entry) (Entry, error) {
	if s.readContext != nil {
		return s.readContext(ctx, ref)
	}
	return s.Read(ref)
}

func (s *liveTicketTestStore) Close() error {
	s.closes.Add(1)
	return nil
}

func liveTicketTestQueue(t *testing.T, log *Log) LiveQueueAdmission {
	t.Helper()
	bytes, err := LiveQueueBytes(log.subBuf)
	if err != nil {
		t.Fatal(err)
	}
	return NewLiveQueueBudget(bytes).Reserve
}

func TestLiveTicketsKeepReplayAndResolveOnlyDeliverablePositions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &liveTicketTestStore{}
		log := New(Options{Capacity: 2, SubscriberBuffer: 4, Retained: store})
		defer func() { _ = log.Close() }()
		appendOriginal := func(seq int64) {
			t.Helper()
			e, err := log.Append("dispatcher original", ts(seq))
			if err != nil || e.Seq != uint64(seq) {
				t.Fatalf("append %d = %+v/%v", seq, e, err)
			}
		}
		appendOriginal(1)
		sub, err := log.SubscribeStreamWithTickets(1, nil, nil, liveTicketTestQueue(t, log))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = sub.Close() }()
		historical := <-sub.Entries()
		if _, ok := historical.Op.(*replayTicket); !ok || store.reads.Load() != 0 {
			t.Fatalf("historical entry was decoded before delivery: %+v", historical)
		}
		if r, deliver, err := sub.ResolveDelivery(t.Context(), historical); err != nil || !deliver || r.Seq != 1 || r.Op != "durable payload" {
			t.Fatalf("historical result = %+v/%v", r, err)
		}
		synctest.Wait() // Atomic retained-to-live transition.
		appendOriginal(2)
		evicted := <-sub.Entries()
		if _, ok := evicted.Op.(liveTicket); !ok || evicted.Seq != 2 {
			t.Fatalf("live queue retained DATA instead of a ticket: %+v", evicted)
		}
		if store.pins.Load() != 1 || store.closes.Load() != 1 {
			t.Fatal("queuing a live ticket touched durable storage")
		}
		appendOriginal(3)
		appendOriginal(4)
		if _, _, err := sub.ResolveDelivery(t.Context(), evicted); !errors.Is(err, ErrSubscriptionLost) {
			t.Fatalf("evicted live position = %v, want subscriber loss", err)
		}
		if store.pins.Load() != 1 {
			t.Fatal("evicted live position acquired a storage pin")
		}
		retained := <-sub.Entries()
		if r, deliver, err := sub.ResolveDelivery(t.Context(), retained); err != nil || !deliver || r.Seq != 3 || r.Op != "durable payload" {
			t.Fatalf("retained live result = %+v/%v", r, err)
		}
		if store.pins.Load() != 2 || store.closes.Load() != 2 {
			t.Fatalf("live lookup leaked pin: %d/%d", store.pins.Load(), store.closes.Load())
		}
		stale := <-sub.Entries()
		if _, err := log.CommitBoundaryWithPostRingPublication("new baseline", ts(5), nil); err != nil {
			t.Fatal(err)
		}
		if _, _, err := sub.ResolveDelivery(t.Context(), stale); !errors.Is(err, ErrGapped) || store.pins.Load() != 2 {
			t.Fatalf("pre-boundary ticket = %v, pins %d", err, store.pins.Load())
		}
	})
}

func TestReplayTicketsDoNotReadAheadAndFilterDecodedEntries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &liveTicketTestStore{}
		log := New(Options{Capacity: 3, Retained: store})
		defer func() { _ = log.Close() }()
		for i := int64(1); i <= 3; i++ {
			if _, err := log.Append("original", ts(i)); err != nil {
				t.Fatal(err)
			}
		}
		sub, err := log.SubscribeStreamWithTickets(1, func(entry Entry) bool {
			return entry.Op == "durable payload" && entry.Seq != 2
		}, nil, liveTicketTestQueue(t, log))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = sub.Close() }()
		for pos := uint64(1); pos <= 3; pos++ {
			ticket := <-sub.Entries()
			if _, ok := ticket.Op.(*replayTicket); !ok || ticket.Seq != pos || store.reads.Load() != pos-1 {
				t.Fatalf("read ahead of demand for %d: %+v, reads=%d", pos, ticket, store.reads.Load())
			}
			entry, deliver, err := sub.ResolveDelivery(t.Context(), ticket)
			if err != nil || deliver != (pos != 2) || deliver && (entry.Seq != pos || entry.Op != "durable payload") {
				t.Fatalf("resolution or filter at %d: %+v, deliver=%t, err=%v", pos, entry, deliver, err)
			}
			synctest.Wait() // Simulate a synchronous sender still owning the result.
			wantClosed := uint64(0)
			if pos == 3 {
				wantClosed = 1
			}
			if store.reads.Load() != pos || store.closes.Load() != wantClosed {
				t.Fatalf("unexpected reads or window release after %d: reads=%d, closed=%d", pos, store.reads.Load(), store.closes.Load())
			}
		}
	})
}

func TestReplayTicketBoundaryRevokesUnresolvedCut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &liveTicketTestStore{}
		log := New(Options{Capacity: 2, Retained: store})
		defer func() { _ = log.Close() }()
		if _, err := log.Append("original", ts(1)); err != nil {
			t.Fatal(err)
		}
		sub, err := log.SubscribeStreamWithTickets(1, nil, nil, liveTicketTestQueue(t, log))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = sub.Close() }()
		ticket := <-sub.Entries()
		if _, err := log.CommitBoundaryWithPostRingPublication("new baseline", ts(2), nil); err != nil {
			t.Fatal(err)
		}
		<-sub.Done()
		if _, _, err := sub.ResolveDelivery(t.Context(), ticket); !errors.Is(err, ErrGapped) {
			t.Fatalf("pre-boundary historical ticket = %v, want gap", err)
		}
		synctest.Wait()
		if store.reads.Load() != 0 || store.closes.Load() != 1 {
			t.Fatalf("invalidated ticket read or retained its cut: reads=%d, closed=%d", store.reads.Load(), store.closes.Load())
		}
	})
}

func TestReplayTicketCancellationKeepsPinUntilReadReturns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
		store := &liveTicketTestStore{readContext: func(ctx context.Context, _ Entry) (Entry, error) {
			close(started)
			<-ctx.Done()
			close(canceled)
			<-release
			return Entry{}, ctx.Err()
		}}
		const buffer = 2
		queueBytes, err := LiveQueueBytes(buffer)
		if err != nil {
			t.Fatal(err)
		}
		queues := NewLiveQueueBudget(queueBytes)
		log := New(Options{Capacity: 2, SubscriberBuffer: buffer, Retained: store})
		defer func() { _ = log.Close() }()
		if _, err := log.Append("original", ts(1)); err != nil {
			t.Fatal(err)
		}
		sub, err := log.SubscribeStreamWithTickets(1, nil, nil, queues.Reserve)
		if err != nil {
			t.Fatal(err)
		}
		ticket := <-sub.Entries()
		readErr := make(chan error, 1)
		go func() {
			_, _, err := sub.ResolveDelivery(t.Context(), ticket)
			readErr <- err
		}()
		<-started
		closed := make(chan error, 1)
		go func() { closed <- sub.Close() }()
		<-canceled
		synctest.Wait()
		if store.closes.Load() != 0 || len(closed) != 0 || queues.remaining.Load() != 0 {
			t.Error("Close released the read cut or queue while the worker was joining the read")
		}
		if _, err := log.SubscribeStreamWithTickets(2, nil, nil, queues.Reserve); !errors.Is(err, ErrLiveQueueBudgetExceeded) {
			t.Errorf("live opener reused a retiring queue: %v", err)
		}
		close(release)
		if err := <-readErr; !errors.Is(err, context.Canceled) {
			t.Errorf("canceled ticket = %v", err)
		}
		if err := <-closed; err != nil || store.closes.Load() != 1 || queues.remaining.Load() != queueBytes {
			t.Errorf("closed ticket = %v, released cuts=%d, returned bytes=%d", err, store.closes.Load(), queues.remaining.Load())
		}
	})
}
