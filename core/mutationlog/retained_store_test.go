package mutationlog

import (
	"errors"
	"slices"
	"testing"
	"testing/synctest"
)

func TestVisitStableRetainedVerifiesExactWindow(t *testing.T) {
	stopped := errors.New("stop visiting")
	for _, test := range []struct {
		name  string
		alter func(*Log) error
		want  error
	}{
		{name: "unchanged"},
		{name: "appended", want: ErrRetainedCutChanged, alter: func(l *Log) error {
			_, err := l.Append("later", ts(6))
			return err
		}},
		{name: "replaced", want: ErrRetainedCutChanged, alter: func(l *Log) error {
			_, err := l.CommitBoundaryWithPostRingPublication("new cut", ts(6), nil)
			return err
		}},
		{name: "faulted", want: ErrWALIndeterminate, alter: func(l *Log) error {
			_, err := l.CommitPrepared("ambiguous", ts(6), func(WAL, Entry, RetentionPlanner) (MutationOp, error) {
				return nil, errors.New("unknown WAL result")
			}, nil)
			if errors.Is(err, ErrWALIndeterminate) {
				return nil
			}
			return err
		}},
		{name: "visitor error", want: stopped, alter: func(*Log) error { return stopped }},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store := &liveTicketTestStore{}
				log := New(Options{Capacity: 3, Retained: store})
				defer func() { _ = log.Close() }()
				for seq := int64(1); seq <= 5; seq++ {
					if _, err := log.Append("original", ts(seq)); err != nil {
						t.Fatal(err)
					}
				}
				var got []uint64
				err := log.VisitStableRetained(func(e Entry) error {
					got = append(got, e.Seq)
					if e.Op != "durable payload" || !e.HLC.Equal(ts(int64(e.Seq))) || store.closes.Load() != 0 {
						t.Fatalf("visit without its pinned payload: %+v", e)
					}
					if e.Seq == 5 && test.alter != nil {
						return test.alter(log)
					}
					return nil
				})
				if !errors.Is(err, test.want) || !slices.Equal(got, []uint64{3, 4, 5}) {
					t.Fatalf("visited %v with %v, want wrapped suffix and %v", got, err, test.want)
				}
				if store.pins.Load() != 1 || store.reads.Load() != 3 || store.closes.Load() != 1 {
					t.Fatalf("pins=%d reads=%d closes=%d", store.pins.Load(), store.reads.Load(), store.closes.Load())
				}
			})
		})
	}
}

func TestVisitStableRetainedAtEmptyBoundary(t *testing.T) {
	store := &liveTicketTestStore{}
	log, err := ResumeRetained(Options{Capacity: 3, Retained: store}, 8, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = log.Close() })
	unexpected := func(Entry) error {
		t.Fatal("visited an entry at an empty Snapshot boundary")
		return nil
	}
	if err := log.VisitStableRetained(unexpected); err != nil || store.pins.Load() != 0 {
		t.Fatalf("empty Snapshot boundary opened a reader or failed: %v", err)
	}
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	if err := log.VisitStableRetained(unexpected); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed empty Snapshot boundary was not refused: %v", err)
	}
}
