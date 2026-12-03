package mutationlog

import (
	"context"
	"errors"
)

// ErrInvalidLiveTicket indicates an inconsistent subscription or ring
// identity. A position that was evicted normally reports ErrSubscriptionLost.
var ErrInvalidLiveTicket = errors.New("mutationlog: invalid retained live ticket")

type liveTicket struct {
	owner *Subscription
}

type liveTicketBinding struct {
	log        *Log
	generation *byte
}

// ResolveLive returns historical entries unchanged. For a live ticket it
// acquires a pin on the same cut as the ring position, reads one operation,
// and releases the pin before returning the decoded operation.
func (s *Subscription) ResolveLive(ctx context.Context, entry Entry) (result Entry, err error) {
	ticket, ok := entry.Op.(liveTicket)
	if !ok {
		return entry, nil
	}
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
	if contextual, ok := reader.(interface {
		ReadContext(context.Context, Entry) (Entry, error)
	}); ok {
		return contextual.ReadContext(ctx, ref)
	}
	return reader.Read(ref)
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
