package mutationlog

import (
	"errors"
	"testing"

	"github.com/anaregdesign/lantern/core/hlc"
)

func TestObserveWALBorrowsOnlyExactConfirmedFrontier(t *testing.T) {
	wal := &recordingWAL{}
	log := New(Options{WAL: wal})
	defer func() { _ = log.Close() }()
	observe := func(want uint64) func(uint64) error {
		return func(seq uint64) error {
			if seq != want {
				t.Fatalf("observed seq %d, want %d", seq, want)
			}
			if log.mu.TryLock() {
				log.mu.Unlock()
				t.Fatal("observation did not hold the publication lock")
			}
			return nil
		}
	}
	if err := log.ObserveWAL(wal, observe(0)); err != nil {
		t.Fatal(err)
	}
	if _, err := log.CommitWithPublication("entry", hlc.Timestamp{}, nil); err != nil {
		t.Fatal(err)
	}
	if err := log.ObserveWAL(wal, observe(1)); err != nil {
		t.Fatal(err)
	}
	checkRefused := func(expected WAL, want error) {
		t.Helper()
		if err := log.ObserveWAL(expected, func(uint64) error {
			t.Fatal("refused observation reached the callback")
			return nil
		}); !errors.Is(err, want) {
			t.Fatalf("observation error %v, want %v", err, want)
		}
	}
	checkRefused(&recordingWAL{}, ErrWALObservationMismatch)
	checkRefused(NopWAL{}, ErrWALObservationMismatch)
	checkRefused(&NopWAL{}, ErrWALObservationMismatch)
	checkRefused((*recordingWAL)(nil), ErrWALObservationMismatch)
	log.mu.Lock()
	log.legacyWALUncertain = true
	log.mu.Unlock()
	checkRefused(wal, ErrLegacyWALUncertain)
	log.mu.Lock()
	log.unusableErr = ErrWALIndeterminate
	log.mu.Unlock()
	checkRefused(wal, ErrWALIndeterminate)
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	checkRefused(wal, ErrClosed)
}
