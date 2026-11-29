package mutationlog

// RetainedStore shares the application's WAL commit. WriteReference writes
// through the supplied WAL and returns the immutable identity from that commit.
// CheckReference checks the entry against this result before ring publication.
// It panics if the committed identity differs. During recovery both arguments
// contain the verified reference. Pin samples the durable cut under the Log mutex.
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
	}
	l.storeLocked(entry)
}

// RetainedReader resolves immutable references from a single durable cut.
// Closing the reader releases its storage pin, including on cancellation.
type RetainedReader interface {
	Read(Entry) (Entry, error)
	Close() error
}

type replayWindow struct {
	entries []Entry
	reader  RetainedReader
	unpin   func()
}

func (l *Log) replayWindowLocked(from uint64) (replayWindow, error) {
	w := replayWindow{entries: l.retainedFromLocked(from)}
	if len(w.entries) == 0 || l.retained == nil {
		return w, nil
	}
	if l.closed {
		return replayWindow{}, ErrClosed
	}
	reader, err := l.retained.Pin()
	if err != nil {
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
		w.unpin()
	}
	w.entries = nil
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
	w, err := l.replayWindowLocked(l.firstSeq)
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
