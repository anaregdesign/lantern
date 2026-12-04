package mutationlog

import "math"

// RetainedStore shares the application's WAL commit. WriteReference writes
// through the supplied WAL and returns the immutable identity from that commit.
// CheckReference checks the entry against this result before ring publication.
// It panics if the committed identity differs. During recovery both arguments
// contain the verified reference. Pin samples the durable cut under the Log mutex.
// An immutable reference may implement RetainedStorageBytes() uint64 to
// account for its durable row in the selected suffix.
type RetainedStore interface {
	WriteReference(WAL, Entry) (MutationOp, error)
	CheckReference(Entry, MutationOp)
	Pin() (RetainedReader, error)
}

func (l *Log) writeForRing(wal WAL, entry Entry) (MutationOp, error) {
	if l.retained != nil {
		return l.retained.WriteReference(wal, entry)
	}
	return nil, wal.Write(entry)
}

func (l *Log) storeCommittedLocked(entry Entry, reference MutationOp) {
	if l.retained != nil {
		l.retained.CheckReference(entry, reference)
		entry.Op = reference
		total := l.retainedBytes
		if l.size == l.capacity {
			total -= retainedStorageBytes(l.ring[l.head].Op)
		}
		bytes := retainedStorageBytes(reference)
		if bytes > math.MaxUint64-total {
			panic("mutationlog: retained storage bytes overflow")
		}
		l.retainedBytes = total + bytes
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
	reader, err := l.retained.Pin()
	if err != nil {
		w.close()
		return replayWindow{}, err
	}
	l.replayPins.Add(1)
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
