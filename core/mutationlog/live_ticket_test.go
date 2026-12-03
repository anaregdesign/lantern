package mutationlog

import (
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

type liveTicketTestStore struct {
	testRingReferenceStore
	pins, closes atomic.Uint64
}

func (s *liveTicketTestStore) Pin() (RetainedReader, error) {
	s.pins.Add(1)
	return s, nil
}

func (s *liveTicketTestStore) Read(ref Entry) (Entry, error) {
	if ref.Op != ref.Seq {
		return Entry{}, ErrInvalidLiveTicket
	}
	ref.Op = "durable payload"
	return ref, nil
}

func (s *liveTicketTestStore) Close() error {
	s.closes.Add(1)
	return nil
}

func TestLiveTicketsKeepReplayAndResolveOnlyDeliverablePositions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &liveTicketTestStore{}
		log := New(Options{Capacity: 2, SubscriberBuffer: 4, Retained: store})
		defer log.Close()
		appendOriginal := func(seq int64) {
			t.Helper()
			e, err := log.Append("dispatcher original", ts(seq))
			if err != nil || e.Seq != uint64(seq) {
				t.Fatalf("append %d = %+v/%v", seq, e, err)
			}
		}
		appendOriginal(1)
		sub, err := log.SubscribeStreamWithLiveTickets(1, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer sub.Close()
		historical := <-sub.Entries()
		if r, err := sub.ResolveLive(t.Context(), historical); err != nil || r.Seq != 1 || r.Op != "durable payload" {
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
		if _, err := sub.ResolveLive(t.Context(), evicted); !errors.Is(err, ErrSubscriptionLost) {
			t.Fatalf("evicted live position = %v, want subscriber loss", err)
		}
		if store.pins.Load() != 1 {
			t.Fatal("evicted live position acquired a storage pin")
		}
		retained := <-sub.Entries()
		if r, err := sub.ResolveLive(t.Context(), retained); err != nil || r.Seq != 3 || r.Op != "durable payload" {
			t.Fatalf("retained live result = %+v/%v", r, err)
		}
		if store.pins.Load() != 2 || store.closes.Load() != 2 {
			t.Fatalf("live lookup leaked pin: %d/%d", store.pins.Load(), store.closes.Load())
		}
		stale := <-sub.Entries()
		if _, err := log.CommitBoundaryWithPostRingPublication("new baseline", ts(5), nil); err != nil {
			t.Fatal(err)
		}
		if _, err := sub.ResolveLive(t.Context(), stale); !errors.Is(err, ErrGapped) || store.pins.Load() != 2 {
			t.Fatalf("pre-boundary ticket = %v, pins %d", err, store.pins.Load())
		}
	})
}
