package mutationlog

import (
	"errors"
	"fmt"
	"math"
)

// RetentionPlan binds the previous and next logical first retained positions.
// An empty previous suffix has PreviousFirst equal to the new entry position.
type RetentionPlan struct {
	PreviousFirst, First uint64
}

// RetentionPlanner selects the exact suffix for an encoded row before the
// store writes it. It borrows the Log mutex and may run synchronously only
// inside that entry's write callback. Replanning the same width is stable.
type RetentionPlanner func(rowBytes uint64) (RetentionPlan, error)

var errRetainedStorageSize = errors.New("mutationlog: invalid retained storage row size")

// RetainedStore shares the application's WAL commit. WriteReference writes
// through the supplied WAL and returns the immutable identity from that commit.
// It co-publishes the planned floor when maintaining durable retention.
// CheckReference checks the entry against this result before ring publication.
// It panics if the committed identity differs. During recovery both arguments
// contain the verified reference. Pin samples the durable cut under the Log mutex.
// An immutable reference may implement RetainedStorageBytes() uint64 to
// account for its durable row in the selected suffix.
type RetainedStore interface {
	WriteReference(WAL, Entry, RetentionPlanner) (MutationOp, error)
	CheckReference(Entry, MutationOp)
	Pin() (RetainedReader, error)
}

func (l *Log) writeForRing(wal WAL, entry Entry, plan RetentionPlanner) (MutationOp, error) {
	if l.retained != nil {
		return l.retained.WriteReference(wal, entry, plan)
	}
	return nil, wal.Write(entry)
}

func (l *Log) retentionPlanner(seq uint64) RetentionPlanner {
	return func(bytes uint64) (RetentionPlan, error) {
		plan, _, err := l.planRetentionLocked(seq, bytes)
		return plan, err
	}
}

func (l *Log) planRetentionLocked(seq, bytes uint64) (RetentionPlan, uint64, error) {
	plan := RetentionPlan{PreviousFirst: seq, First: seq}
	if l.size != 0 {
		plan.PreviousFirst, plan.First = l.firstSeq, l.firstSeq
	}
	if l.storageLimit != 0 && (bytes == 0 || bytes > l.storageLimit) {
		return plan, 0, errRetainedStorageSize
	}
	remaining := l.retainedBytes
	for drop := 0; drop < l.size; drop++ {
		if l.size-drop < l.capacity && (l.storageLimit == 0 || remaining <= l.storageLimit-bytes) {
			break
		}
		remaining -= retainedStorageBytes(l.ring[(l.head+drop)%l.capacity].Op)
		plan.First++
	}
	if bytes > math.MaxUint64-remaining {
		return plan, 0, errRetainedStorageSize
	}
	return plan, remaining + bytes, nil
}

func (l *Log) storeCommittedLocked(entry Entry, reference MutationOp) {
	if l.retained != nil {
		l.retained.CheckReference(entry, reference)
		entry.Op = reference
		plan, total, err := l.planRetentionLocked(entry.Seq, retainedStorageBytes(reference))
		if err != nil {
			panic(err)
		}
		drop := int(plan.First - plan.PreviousFirst)
		for range drop {
			l.ring[l.head] = Entry{}
			l.head = (l.head + 1) % l.capacity
		}
		l.size -= drop
		l.evicted += uint64(drop)
		l.firstSeq, l.retainedBytes = plan.First, total
	}
	l.storeLocked(entry)
}

func retainedStorageBytes(ref MutationOp) uint64 {
	if sized, ok := ref.(interface{ RetainedStorageBytes() uint64 }); ok {
		return sized.RetainedStorageBytes()
	}
	return 0
}

// RetainedStorageBytes reports the logical durable row bytes in the current
// published suffix. Readers of older cuts and physical reclamation have
// separate lifetimes. Unsized stores, including the in-memory log, contribute
// zero.
func (l *Log) RetainedStorageBytes() uint64 {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.retainedBytes
}

// LookupRetainedReference reads one immutable durable reference. The caller
// must bind it to its own certified storage view before resolving the payload.
func (l *Log) LookupRetainedReference(seq uint64) (Entry, bool) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if l.retained == nil || l.closed || l.unusableErr != nil || l.size == 0 ||
		seq < l.firstSeq || seq > l.lastSeq {
		return Entry{}, false
	}
	offset := seq - l.firstSeq
	if offset >= uint64(l.size) {
		return Entry{}, false
	}
	entry := l.ring[(l.head+int(offset))%l.capacity]
	return entry, entry.Seq == seq
}

// RetainedReader resolves immutable references from a single durable cut.
// Returned entries remain usable after Close releases the storage pin.
type RetainedReader interface {
	Read(Entry) (Entry, error)
	Close() error
}

type replayWindow struct {
	entries        []Entry
	reader         RetainedReader
	unpin          func()
	budget         *ReplayBudget
	referenceBytes uint64
}

func (l *Log) pinRetainedLocked() (RetainedReader, error) {
	reader, err := l.retained.Pin()
	if err == nil {
		l.replayPins.Add(1)
	}
	return reader, err
}

func (l *Log) replayWindowLocked(from uint64, budget *ReplayBudget) (replayWindow, error) {
	if l.size == 0 || from > l.lastSeq {
		return replayWindow{}, nil
	}
	if l.retained != nil && l.closed {
		return replayWindow{}, ErrClosed
	}
	start := 0
	if from > l.firstSeq {
		start = int(from - l.firstSeq)
	}
	count := l.size - start
	referenceBytes, err := budget.reserve(count)
	if err != nil {
		return replayWindow{}, err
	}
	w := replayWindow{entries: make([]Entry, count), budget: budget, referenceBytes: referenceBytes}
	for i := range w.entries {
		w.entries[i] = l.ring[(l.head+start+i)%l.capacity]
	}
	if l.retained == nil {
		return w, nil
	}
	reader, err := l.pinRetainedLocked()
	if err != nil {
		w.close()
		return replayWindow{}, err
	}
	w.reader = reader
	w.unpin = l.replayPins.Done
	return w, nil
}

func (w *replayWindow) close() {
	if w.reader != nil {
		_ = w.reader.Close()
		w.reader = nil
	}
	w.entries = nil
	if w.referenceBytes != 0 {
		w.budget.remaining.Add(w.referenceBytes)
		w.referenceBytes = 0
	}
	if w.unpin != nil {
		w.unpin()
		w.unpin = nil
	}
}

func (w *replayWindow) read(ref Entry) (Entry, error) {
	if w.reader == nil {
		return ref, nil
	}
	return w.reader.Read(ref)
}

// VisitRetained visits full entries one at a time from one exact Log cut.
// The visitor runs outside the Log mutex. Its error terminates the scan.
// Close waits for the scan to release its storage pin, so it must run after
// the visitor returns.
func (l *Log) VisitRetained(visit func(Entry) error) error {
	l.mu.RLock()
	w, err := l.replayWindowLocked(l.firstSeq, nil)
	l.mu.RUnlock()
	if err != nil {
		return err
	}
	defer w.close()
	for _, ref := range w.entries {
		e, err := w.read(ref)
		if err != nil {
			return err
		}
		if err = visit(e); err != nil {
			return err
		}
	}
	return nil
}

// ErrRetainedCutChanged reports that an exact stable scan could not finish on
// the retained cut it pinned.
var ErrRetainedCutChanged = errors.New("mutationlog: retained cut changed during scan")

// VisitStableRetained verifies one unchanged durable suffix without copying
// the ring. It borrows one immutable reference at a time; storage reads and
// callbacks run without the Log mutex. Use VisitRetained instead when the
// visit must finish on its original cut despite concurrent writes.
// A failed scan may have visited a prefix, which is not a complete proof.
// Close waits for the pin, so it must run after the callback returns.
func (l *Log) VisitStableRetained(visit func(Entry) error) error {
	if l.retained == nil {
		return errors.New("mutationlog: stable retained scan requires a retained store")
	}
	l.mu.RLock()
	generation, first, tip, count := l.tailGeneration, l.firstSeq, l.lastSeq, l.size
	checkLocked := func() error {
		switch {
		case l.closed:
			return ErrClosed
		case l.unusableErr != nil:
			return l.unusableErr
		case l.legacyWALUncertain:
			return ErrLegacyWALUncertain
		case l.tailGeneration != generation || l.firstSeq != first || l.lastSeq != tip || l.size != count:
			return ErrRetainedCutChanged
		default:
			return nil
		}
	}
	if err := checkLocked(); err != nil || count == 0 {
		l.mu.RUnlock()
		return err
	}
	reader, err := l.pinRetainedLocked()
	l.mu.RUnlock()
	if err != nil {
		return err
	}
	w := replayWindow{reader: reader, unpin: l.replayPins.Done}
	defer w.close()
	for i := range count {
		ref, err := func() (Entry, error) {
			l.mu.RLock()
			defer l.mu.RUnlock()
			if err := checkLocked(); err != nil {
				return Entry{}, err
			}
			ref := l.ring[(l.head+i)%l.capacity]
			if want := first + uint64(i); ref.Seq != want {
				return Entry{}, fmt.Errorf("%w: retained seq %d, expected %d", ErrReplaySequence, ref.Seq, want)
			}
			return ref, nil
		}()
		if err != nil {
			return err
		}
		e, err := w.read(ref)
		if err != nil {
			return err
		}
		if err = visit(e); err != nil {
			return err
		}
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	return checkLocked()
}
