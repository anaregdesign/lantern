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
	return ResumeRetainedFrom(opts, func(visit func(Entry) error) (uint64, error) {
		for _, entry := range entries {
			if err := visit(entry); err != nil {
				return 0, err
			}
		}
		return tip, nil
	})
}

// ResumeRetainedFrom loads the contiguous retained suffix directly into the
// bounded Log ring. load must call visit synchronously and return the certified
// tip only after all application-store validation succeeds. An empty suffix
// at a nonzero tip represents a Snapshot installation boundary. The Log
// becomes available only after load and sequence validation succeed.
func ResumeRetainedFrom(opts Options, load func(visit func(Entry) error) (uint64, error)) (*Log, error) {
	if load == nil {
		return nil, errors.New("mutationlog: retained recovery requires a load callback")
	}
	var log *Log
	var sequenceErr error
	tip, err := load(func(entry Entry) error {
		if sequenceErr != nil {
			return sequenceErr
		}
		if entry.Seq == 0 {
			sequenceErr = fmt.Errorf("%w: zero retained sequence", ErrReplaySequence)
			return sequenceErr
		}
		if log == nil {
			log = newLog(opts)
			log.evicted = entry.Seq - 1
		} else if log.lastSeq == math.MaxUint64 || entry.Seq != log.lastSeq+1 {
			sequenceErr = fmt.Errorf("%w: retained seq %d after %d", ErrReplaySequence, entry.Seq, log.lastSeq)
			return sequenceErr
		}
		log.storeCommittedLocked(entry, entry.Op)
		log.lastSeq, log.hasEntries = entry.Seq, true
		return nil
	})
	if err != nil {
		return nil, err
	}
	if sequenceErr != nil {
		return nil, sequenceErr
	}
	if log != nil {
		if tip != log.lastSeq {
			return nil, fmt.Errorf("%w: retained tail ends at %d, tip %d", ErrReplaySequence, log.lastSeq, tip)
		}
	} else {
		if tip == math.MaxUint64 {
			return nil, fmt.Errorf("%w: invalid empty retained suffix at tip %d", ErrReplaySequence, tip)
		}
		log = newLog(opts)
		if tip != 0 {
			log.lastSeq, log.firstSeq, log.evicted, log.hasEntries = tip, tip+1, tip, true
		}
	}
	log.startDispatcher()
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
	// No dispatcher or subscriptions exist until the recovered cut is accepted.
	tail := newLog(opts)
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
	tail.wal = wal
	tail.startDispatcher()
	return tail, nil
}
