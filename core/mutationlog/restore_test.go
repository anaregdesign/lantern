package mutationlog

import (
	"errors"
	"slices"
	"testing"
)

func TestResumeReplayedBoundsTailAndChecksWriterFrontier(t *testing.T) {
	wal := &recordingWAL{}
	var restored []uint64
	restore := func(entry Entry) error {
		restored = append(restored, entry.Seq)
		return nil
	}
	replay := func(tip uint64) func(func(Entry) error) (WAL, uint64, error) {
		return func(visit func(Entry) error) (WAL, uint64, error) {
			for seq := uint64(1); seq <= 5; seq++ {
				if err := visit(Entry{Seq: seq}); err != nil {
					return nil, 0, err
				}
			}
			return wal, tip, nil
		}
	}
	opts := Options{Capacity: 2}
	if log, err := ResumeReplayed(opts, 2, restore, replay(6)); log != nil || !errors.Is(err, ErrReplaySequence) {
		t.Fatalf("different writer frontier returned %v, %v", log, err)
	}
	restored = nil
	log, err := ResumeReplayed(opts, 2, restore, replay(5))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()
	if !slices.Equal(restored, []uint64{3, 4, 5}) || log.Len() != 2 || log.Evicted() != 3 {
		t.Fatalf("replay restored %v, retained %d, evicted %d", restored, log.Len(), log.Evicted())
	}
	if err := log.ObserveWAL(wal, func(seq uint64) error {
		if seq != 5 {
			t.Fatalf("Log frontier %d, want 5", seq)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
