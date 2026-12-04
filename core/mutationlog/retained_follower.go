package mutationlog

import (
	"context"
	"math"
	"sync"
)

// RetainedFollower follows one generation of a retained Log by coalescing
// append notifications. A notification carries no payload or per-entry
// capacity. The consumer validates and copies positions from the ring when
// ready. A generation change or overwritten required position is observable.
type RetainedFollower struct {
	log        *Log
	generation *byte
	live       *subscription
	closeOnce  sync.Once
}

// FollowRetained registers a follower and returns the first retained
// position and current tip. An empty retained ring has first = tip+1.
func (l *Log) FollowRetained() (_ *RetainedFollower, first, tip uint64, _ error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	switch {
	case l.closed:
		return nil, 0, 0, ErrClosed
	case l.unusableErr != nil:
		return nil, 0, 0, l.unusableErr
	case l.retained == nil:
		return nil, 0, 0, ErrInvalidLiveTicket
	case l.lastSeq == math.MaxUint64:
		return nil, 0, 0, ErrSeqExhausted
	}
	first, tip = l.lastSeq+1, l.lastSeq
	if l.size != 0 {
		first = l.firstSeq
	}
	live := &subscription{
		ch: make(chan Entry, 1), stream: newSubscription(),
		startSeq: tip + 1, directTail: true, wakeOnly: true,
	}
	l.subsMu.Lock()
	l.subscribers[live] = struct{}{}
	l.subsMu.Unlock()
	follower := &RetainedFollower{log: l, generation: l.tailGeneration, live: live}
	return follower, first, tip, nil
}

// Wake signals that the ring may have advanced. Payloads always come from
// CopyReferences. A closed wake channel requires checking Err.
func (f *RetainedFollower) Wake() <-chan Entry { return f.live.ch }

func (f *RetainedFollower) Done() <-chan struct{} { return f.live.stream.Done() }

func (f *RetainedFollower) Err() error { return f.live.stream.Err() }

func (f *RetainedFollower) Close() {
	f.closeOnce.Do(func() {
		l := f.log
		l.subsMu.Lock()
		defer l.subsMu.Unlock()
		if _, registered := l.subscribers[f.live]; registered {
			delete(l.subscribers, f.live)
			close(f.live.ch)
		}
		f.live.stream.finish(context.Canceled)
	})
}

// CopyReferences copies compact references into the caller's fixed-size
// buffer. It never performs storage I/O or callbacks while the Log is locked.
// The caller may safely inspect the references after this method returns.
// No data and a nil error indicates that next is beyond the current tip.
func (f *RetainedFollower) CopyReferences(next uint64, out []Entry) (int, error) {
	l := f.log
	l.mu.RLock()
	defer l.mu.RUnlock()
	switch {
	case l.closed:
		return 0, ErrClosed
	case l.unusableErr != nil:
		return 0, l.unusableErr
	case f.generation != l.tailGeneration:
		return 0, ErrGapped
	case next == 0 || len(out) == 0:
		return 0, ErrInvalidLiveTicket
	}
	if err := f.Err(); err != nil {
		return 0, err
	}
	if next > l.lastSeq {
		return 0, nil
	}
	if l.size == 0 || next < l.firstSeq {
		return 0, ErrSubscriptionLost
	}
	offset := int(next - l.firstSeq)
	count := min(l.size-offset, len(out))
	head := (l.head + offset) % l.capacity
	front := min(count, l.capacity-head)
	copy(out[:front], l.ring[head:head+front])
	copy(out[front:count], l.ring[:count-front])
	return count, nil
}
