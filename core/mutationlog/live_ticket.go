package mutationlog

import (
	"context"
	"errors"
	"sync"
)

// ErrInvalidLiveTicket indicates an inconsistent subscription or ticket
// identity. A live position evicted normally reports ErrSubscriptionLost.
var ErrInvalidLiveTicket = errors.New("mutationlog: invalid retained delivery ticket")

type liveTicket struct {
	owner *Subscription
}

type liveTicketBinding struct {
	log        *Log
	generation *byte
}

// ResolveDelivery reads one ticket when the consumer is ready to deliver it.
// Historical tickets use the original replay window. Live tickets acquire a
// short pin for their current ring position. Non-ticketed entries pass through.
// A historical filter may suppress delivery.
func (s *Subscription) ResolveDelivery(ctx context.Context, entry Entry) (Entry, bool, error) {
	switch ticket := entry.Op.(type) {
	case *replayTicket:
		if ticket.owner != s || ticket.ref.Seq != entry.Seq || !ticket.ref.HLC.Equal(entry.HLC) {
			return Entry{}, false, ErrInvalidLiveTicket
		}
		return ticket.resolve(ctx)
	case liveTicket:
		resolved, err := s.resolveLive(ctx, entry, ticket)
		return resolved, err == nil, err
	default:
		return entry, true, nil
	}
}

func (s *Subscription) resolveLive(ctx context.Context, entry Entry, ticket liveTicket) (result Entry, err error) {
	if ticket.owner != s || s.live == nil {
		return Entry{}, ErrInvalidLiveTicket
	}
	if err := ctx.Err(); err != nil {
		return Entry{}, err
	}
	if err := s.Err(); err != nil {
		return Entry{}, err
	}
	log := s.live.log
	ref, reader, err := log.pinLiveEntry(s.live.generation, entry)
	if err != nil {
		return Entry{}, err
	}
	defer log.replayPins.Done()
	defer func() { err = errors.Join(err, reader.Close()) }()
	if err := ctx.Err(); err != nil {
		return Entry{}, err
	}
	return readRetainedContext(ctx, reader, ref)
}

func readRetainedContext(ctx context.Context, reader RetainedReader, ref Entry) (Entry, error) {
	if contextual, ok := reader.(interface {
		ReadContext(context.Context, Entry) (Entry, error)
	}); ok {
		return contextual.ReadContext(ctx, ref)
	}
	return reader.Read(ref)
}

// replayTicket lends the forwarder's existing pin for exactly one read.
// Unregistration can revoke an unclaimed ticket or cancel and join an active
// read. The consumer owns the decoded operation after readDone is closed.
type replayTicket struct {
	owner       *Subscription
	ref         Entry
	reader      RetainedReader
	filter      func(Entry) bool
	readDone    chan struct{}
	windowEnded chan struct{} // Final ticket only. Joins closure of the replay pin.
	mu          sync.Mutex
	cancel      context.CancelFunc
	finished    bool
}

func (s *Subscription) offerReplayTicket(window *replayWindow, filter func(Entry) bool) bool {
	entry := window.entries[0]
	ticket := &replayTicket{owner: s, ref: entry, reader: window.reader, filter: filter, readDone: make(chan struct{})}
	if len(window.entries) == 1 {
		ticket.windowEnded = make(chan struct{})
	}
	entry.Op = ticket
	select {
	case s.entries <- entry:
	case <-s.done:
		return false
	}
	select {
	case <-ticket.readDone:
	case <-s.done:
		ticket.revoke()
	}
	window.entries[0] = Entry{}
	window.entries = window.entries[1:]
	if ticket.windowEnded != nil {
		window.close()
		close(ticket.windowEnded)
	}
	return true
}

func (t *replayTicket) resolve(ctx context.Context) (resolved Entry, deliver bool, err error) {
	t.mu.Lock()
	if err := t.owner.Err(); err != nil {
		t.mu.Unlock()
		return Entry{}, false, err
	}
	if t.finished || t.cancel != nil {
		t.mu.Unlock()
		return Entry{}, false, ErrInvalidLiveTicket
	}
	readCtx, cancel := context.WithCancel(ctx)
	t.cancel = cancel
	t.mu.Unlock()
	defer func() {
		cancel()
		if err != nil {
			t.owner.finish(err)
		}
		t.mu.Lock()
		t.finished = true
		t.cancel = nil
		close(t.readDone)
		t.mu.Unlock()
		if t.windowEnded != nil {
			<-t.windowEnded
		}
	}()
	if err := readCtx.Err(); err != nil {
		return Entry{}, false, err
	}
	entry, err := readRetainedContext(readCtx, t.reader, t.ref)
	if err != nil {
		return Entry{}, false, err
	}
	if err := readCtx.Err(); err != nil {
		return Entry{}, false, err
	}
	if t.filter != nil && !t.filter(entry) {
		return Entry{}, false, nil
	}
	return entry, true, nil
}

func (t *replayTicket) revoke() {
	t.mu.Lock()
	cancel := t.cancel
	if !t.finished && cancel == nil {
		t.finished = true
		close(t.readDone)
	}
	t.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	<-t.readDone
}

func (l *Log) pinLiveEntry(generation *byte, ticket Entry) (Entry, RetainedReader, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	switch {
	case l.closed:
		return Entry{}, nil, ErrClosed
	case l.unusableErr != nil:
		return Entry{}, nil, l.unusableErr
	case generation != l.tailGeneration:
		return Entry{}, nil, ErrGapped
	case ticket.Seq == 0 || ticket.Seq > l.lastSeq:
		return Entry{}, nil, ErrInvalidLiveTicket
	case ticket.Seq < l.firstSeq:
		return Entry{}, nil, ErrSubscriptionLost
	}
	offset := ticket.Seq - l.firstSeq
	if offset >= uint64(l.size) {
		return Entry{}, nil, ErrInvalidLiveTicket
	}
	ref := l.ring[(l.head+int(offset))%l.capacity]
	if ref.Seq != ticket.Seq || !ref.HLC.Equal(ticket.HLC) {
		return Entry{}, nil, ErrInvalidLiveTicket
	}
	reader, err := l.retained.Pin()
	if err != nil {
		return Entry{}, nil, err
	}
	l.replayPins.Add(1)
	return ref, reader, nil
}
