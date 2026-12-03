package mutationlog

import (
	"errors"
	"fmt"
	"math"
)

// ResumeRetained starts a Log at an application store's verified local
// frontier. Entries are the contiguous retained suffix ending at tip. An
// empty suffix at a nonzero tip represents a Snapshot installation boundary.
// No entry is published or written again. The application owns validation of
// payloads and the atomicity of the graph and origin cut containing this tip.
func ResumeRetained(opts Options, tip uint64, entries []Entry) (*Log, error) {
	if uint64(len(entries)) > tip || (len(entries) == 0 && tip == math.MaxUint64) {
		return nil, fmt.Errorf("mutationlog: invalid retained suffix length %d at tip %d", len(entries), tip)
	}
	first := tip - uint64(len(entries)) + 1
	for i, entry := range entries {
		if entry.Seq != first+uint64(i) {
			return nil, fmt.Errorf("mutationlog: retained seq %d, expected %d", entry.Seq, first+uint64(i))
		}
	}
	log := New(opts)
	log.mu.Lock()
	log.evicted = tip - uint64(len(entries))
	log.lastSeq = tip
	log.hasEntries = tip != 0
	if tip != 0 {
		log.firstSeq = first
	}
	for _, entry := range entries {
		log.storeCommittedLocked(entry, entry.Op)
	}
	log.mu.Unlock()
	return log, nil
}

// ErrReplaySequence identifies a mismatch between the replayed ordered entries
// and the frontier of the recovered writer.
var ErrReplaySequence = errors.New("mutationlog: replay sequence differs")

// ResumeReplayed reconstructs application state and a bounded Log tail through
// an exclusively owned writer's replay. replay must certify its own storage
// and return the exact recovered writer and frontier. Its visit callback is
// borrowed synchronously and may run only during replay. The writer's owner
// closes it on failure or after closing the Log.
// Entries at or before boundary already belong to the installed application
// baseline. Only later entries reach restore, and none are written or sent.
func ResumeReplayed(
	opts Options,
	boundary uint64,
	restore func(Entry) error,
	replay func(visit func(Entry) error) (WAL, uint64, error),
) (*Log, error) {
	if opts.WAL != nil || restore == nil || replay == nil {
		return nil, errors.New("mutationlog: replay requires a restore callback, a replay source, and no configured WAL")
	}
	if boundary == math.MaxUint64 {
		return nil, fmt.Errorf("%w: invalid restore boundary %d", ErrReplaySequence, boundary)
	}
	capacity := opts.EffectiveCapacity()
	// No dispatcher or subscriptions exist until the recovered cut is accepted.
	tail := &Log{capacity: capacity, ring: make([]Entry, capacity)}
	if boundary != 0 {
		tail.lastSeq, tail.firstSeq, tail.evicted, tail.hasEntries = boundary, boundary+1, boundary, true
	}
	wal, tip, err := replay(func(entry Entry) error {
		if entry.Seq == 0 {
			return fmt.Errorf("%w: zero is not a replayed entry sequence", ErrReplaySequence)
		}
		if entry.Seq <= boundary {
			return nil
		}
		if tail.lastSeq == math.MaxUint64 || entry.Seq != tail.lastSeq+1 {
			return fmt.Errorf("%w: restored seq %d after %d", ErrReplaySequence, entry.Seq, tail.lastSeq)
		}
		if err := restore(entry); err != nil {
			return err
		}
		tail.storeLocked(entry)
		tail.lastSeq, tail.hasEntries = entry.Seq, true
		return nil
	})
	if err != nil {
		return nil, err
	}
	if wal == nil || tip != tail.lastSeq {
		return nil, fmt.Errorf("%w: writer frontier %d differs from replayed frontier %d", ErrReplaySequence, tip, tail.lastSeq)
	}
	opts.WAL = wal
	log := New(opts)
	log.mu.Lock()
	log.ring, log.head, log.size = tail.ring, tail.head, tail.size
	log.lastSeq, log.firstSeq, log.evicted, log.hasEntries = tail.lastSeq, tail.firstSeq, tail.evicted, tail.hasEntries
	log.mu.Unlock()
	return log, nil
}
