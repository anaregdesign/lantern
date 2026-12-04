package graphstore

import (
	"context"
	"encoding/binary"
	"errors"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestReclaimPassResumesOneChunkAtATime(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	key := func(gen uint64, index uint32) []byte {
		return binary.BigEndian.AppendUint32(append(ServicePrefix(gen), 1), index)
	}
	stage := func(count uint32) *Generation {
		t.Helper()
		target, err := db.BeginGeneration()
		if err != nil {
			t.Fatal(err)
		}
		if err := target.Apply(func(gen uint64, writer Writer) error {
			for i := uint32(1); i <= count; i++ {
				writer.Put(key(gen, i), []byte("row"))
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return target
	}
	mustSignal := func() {
		t.Helper()
		select {
		case <-db.reclaimSignal:
		default:
			t.Fatal("missing reclaim notification")
		}
	}
	checkRow := func(gen uint64, index uint32, present bool) {
		t.Helper()
		got, err := db.raw.Get(key(gen, index))
		if present && (err != nil || string(got) != "row") || !present && !errors.Is(err, tarp.ErrNotFound) {
			t.Fatalf("generation %d row %d = %q, %v, want present=%t", gen, index, got, err, present)
		}
	}

	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	active := stage(1)
	if err := active.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	const tail = 257
	abandoned := stage(tail)
	abandoned.Abort()
	mustSignal()
	step, err := db.startReclaimPass(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The old and active markers are skipped. The third step applies one
	// existing chunk and leaves the last row and marker for its next turn.
	for range 3 {
		if done, err := step(ctx); err != nil || done {
			t.Fatalf("early reclaim completion = %t, %v", done, err)
		}
	}
	checkRow(abandoned.ID(), tail-1, false)
	checkRow(abandoned.ID(), tail, true)
	if _, err := db.raw.Get(generationMarker(abandoned.ID())); err != nil {
		t.Fatal("partial cleanup removed the marker", err)
	}
	late := stage(1)
	late.Abort()
	mustSignal()
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	mustSignal()
	// A foreground write is admitted between worker steps and the manual
	// pass does not inherit the earlier worker's marker upper bound.
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer Writer) error {
		writer.Put(key(gen, 2), []byte("row"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if done, err := step(ctx); err != nil || !done {
		t.Fatalf("completed reclaim pass = %t, %v", done, err)
	}
	checkRow(abandoned.ID(), tail, false)
	checkRow(late.ID(), 1, true)
	if _, err := db.raw.Get(generationMarker(old.Generation)); err != nil {
		t.Fatal("pass revisited a previously pinned marker", err)
	}
	if err := db.Reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	checkRow(late.ID(), 1, false)
	if _, err := db.raw.Get(generationMarker(old.Generation)); !errors.Is(err, tarp.ErrNotFound) {
		t.Fatal("full manual pass retained the released marker", err)
	}
	checkRow(active.ID(), 1, true)
	checkRow(active.ID(), 2, true)
}

func TestReclaimWorkerRunsReadyMaintenanceBetweenChunks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		signals, ticks := make(chan struct{}, 1), make(chan time.Time, 1)
		events, finished := make(chan string, 8), make(chan struct{})
		releaseFirst := make(chan struct{})
		var passes, turns int
		go func() {
			defer close(finished)
			runReclaimWorker(ctx, signals, ticks, func(context.Context) (reclaimStep, error) {
				passes++
				var chunks int
				return func(ctx context.Context) (bool, error) {
					if passes == 2 {
						events <- "follow-up"
						return true, nil
					}
					chunks++
					if chunks == 1 {
						events <- "first chunk"
						select {
						case <-releaseFirst:
						case <-ctx.Done():
						}
						return false, ctx.Err()
					}
					events <- "second chunk"
					return true, nil
				}, nil
			}, func() {
				turns++
				events <- "maintenance"
				if turns == 1 {
					ticks <- time.Now()
				}
			})
		}()
		defer func() {
			cancel()
			<-finished
		}()
		signals <- struct{}{}
		if got := <-events; got != "first chunk" {
			t.Fatalf("initial event = %q", got)
		}
		ticks <- time.Now()
		signals <- struct{}{}
		close(releaseFirst)
		for _, want := range []string{"maintenance", "second chunk", "maintenance", "follow-up"} {
			if got := <-events; got != want {
				t.Fatalf("event = %q, want %q", got, want)
			}
		}
	})
}

func TestReclaimWorkerMaintainsAndStopsDuringRetry(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		name := "retry then queued signal"
		if shutdown {
			name = "shutdown cancels retry"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				signals, ticks := make(chan struct{}, 1), make(chan time.Time, 1)
				events, finished := make(chan string, 8), make(chan struct{})
				var passes int
				go func() {
					defer close(finished)
					runReclaimWorker(ctx, signals, ticks, func(context.Context) (reclaimStep, error) {
						passes++
						return func(context.Context) (bool, error) {
							switch passes {
							case 1:
								events <- "failed"
								return false, syscall.ENOSPC
							case 2:
								events <- "retried"
							default:
								events <- "follow-up"
							}
							return true, nil
						}, nil
					}, func() { events <- "maintenance" })
				}()
				defer func() {
					cancel()
					<-finished
				}()
				started := time.Now()
				signals <- struct{}{}
				if got := <-events; got != "failed" {
					t.Fatalf("initial event = %q", got)
				}
				synctest.Wait()
				signals <- struct{}{}
				time.Sleep(30 * time.Second)
				ticks <- time.Now()
				if got := <-events; got != "maintenance" {
					t.Fatalf("event during backoff = %q", got)
				}
				if shutdown {
					cancel()
					<-finished
					if len(events) != 0 || len(signals) != 1 || time.Since(started) != 30*time.Second {
						t.Fatal("shutdown waited for or ran the pending retry")
					}
					return
				}
				for _, want := range []string{"retried", "follow-up"} {
					if got := <-events; got != want || time.Since(started) != time.Minute {
						t.Fatalf("event = %q at %v, want %q at 1m", got, time.Since(started), want)
					}
				}
			})
		})
	}
}
