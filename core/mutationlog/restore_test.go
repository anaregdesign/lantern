package mutationlog

import (
	"errors"
	"math"
	"slices"
	"testing"
)

func TestResumeRetainedFromPreservesBoundedSuffix(t *testing.T) {
	wal := &recordingWAL{}
	log, err := ResumeRetainedFrom(Options{Capacity: 2, WAL: wal}, func(visit func(Entry) error) (uint64, error) {
		for seq := uint64(4); seq <= 6; seq++ {
			if err := visit(Entry{Seq: seq, Op: seq, HLC: ts(int64(seq))}); err != nil {
				return 0, err
			}
		}
		return 6, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = log.Close() })
	want := []Entry{{Seq: 5, Op: uint64(5), HLC: ts(5)}, {Seq: 6, Op: uint64(6), HLC: ts(6)}}
	if got := log.RetainedEntries(); !slices.Equal(got, want) || log.Evicted() != 4 || len(wal.entries) != 0 {
		t.Fatalf("recovered suffix = %v, evicted = %d, WAL writes = %v", got, log.Evicted(), wal.entries)
	}
	if entry, err := log.Append(7, ts(7)); err != nil || entry.Seq != 7 {
		t.Fatalf("first new append = %v/%v", entry, err)
	}
}

func TestResumeRetainedFromRejectsUncertifiedSuffix(t *testing.T) {
	proofFailure := errors.New("durable proof failed after the row stream")
	for _, tc := range []struct {
		name string
		seqs []uint64
		tip  uint64
		err  error
		want error
	}{
		{name: "sequence gap", seqs: []uint64{4, 6}, tip: 6, want: ErrReplaySequence},
		{name: "zero sequence", seqs: []uint64{0}, want: ErrReplaySequence},
		{name: "wrong tip", seqs: []uint64{4, 5}, tip: 6, want: ErrReplaySequence},
		{name: "proof failure", seqs: []uint64{4, 5}, tip: 5, err: proofFailure, want: proofFailure},
		{name: "unrepresentable empty boundary", tip: math.MaxUint64, want: ErrReplaySequence},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log, err := ResumeRetainedFrom(Options{Capacity: 1}, func(visit func(Entry) error) (uint64, error) {
				for _, seq := range tc.seqs {
					// Even a load callback which ignores visitor failures
					// cannot publish a partially verified suffix.
					_ = visit(Entry{Seq: seq})
				}
				return tc.tip, tc.err
			})
			if log != nil {
				_ = log.Close()
			}
			if log != nil || !errors.Is(err, tc.want) {
				t.Fatalf("load returned %v/%v, want %v", log, err, tc.want)
			}
		})
	}

	log, err := ResumeRetainedFrom(Options{Capacity: 1}, func(func(Entry) error) (uint64, error) { return 8, nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = log.Close() })
	first, hasFirst := log.FirstSeq()
	tip, hasTip := log.LastSeq()
	if !hasFirst || !hasTip || first != 9 || tip != 8 || log.Len() != 0 || log.Evicted() != 8 {
		t.Fatalf("empty Snapshot boundary first=%d/%t tip=%d/%t len=%d evicted=%d", first, hasFirst, tip, hasTip, log.Len(), log.Evicted())
	}
}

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
