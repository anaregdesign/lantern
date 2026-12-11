package tarpstorage

import (
	"bytes"
	"context"
	"errors"
	"iter"
	"sync"
	"testing"
	"time"

	"github.com/anaregdesign/tarp"
)

func TestReadWorkspaceWaitsBeforeEngineAndReturnsAfterRefusal(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	db, err := OpenSearch(ctx, t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	key, value := []byte("row"), bytes.Repeat([]byte{7}, 256<<10)
	if err := db.Put(key, value); err != nil {
		t.Fatal(err)
	}
	pin, err := db.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pin.Close() })

	refuse := errors.New("retained row does not fit")
	entered := make(chan int64, cap(recordWork[SearchRecords].points))
	release := make(chan struct{})
	returned := make(chan error, cap(entered))
	finish := sync.OnceFunc(func() {
		close(release)
		for range cap(returned) {
			if err := <-returned; !errors.Is(err, refuse) {
				t.Errorf("held read returned %v", err)
			}
		}
	})
	defer finish()
	for range cap(entered) {
		go func() {
			v, err := SearchRecords.Read(ctx, pin, key, func(size int64) error {
				entered <- size
				<-release
				return refuse
			})
			if v != nil {
				t.Errorf("failed handoff returned %d bytes", len(v))
			}
			returned <- err
		}()
	}
	for range cap(entered) {
		select {
		case got := <-entered:
			if got != int64(len(value)) {
				t.Errorf("offer width %d, want %d", got, len(value))
			}
		case <-ctx.Done():
			t.Fatal("configured point permits did not reach handoff")
		}
	}
	before := db.Stats().ValueCache
	wait, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
	defer cancel()
	v, err := SearchRecords.Read(wait, pin, key, nil)
	if v != nil || !errors.Is(err, context.DeadlineExceeded) || db.Stats().ValueCache != before {
		t.Fatalf("waiting reader touched engine: %d bytes, %v", len(v), err)
	}
	finish()
	if v, err := SearchRecords.Read(ctx, pin, key, nil); err != nil || !bytes.Equal(v, value) {
		t.Fatalf("read after releasing refused handoffs = %d bytes, %v", len(v), err)
	}
}

func TestOrderedWorkspaceReleasesOnEarlyStopAndPreservesPin(t *testing.T) {
	ctx := t.Context()
	db, err := OpenSearch(ctx, t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	key := []byte("a")
	if err := errors.Join(db.Put(key, []byte("prior")), db.Put([]byte("a\x00"), []byte("extension"))); err != nil {
		t.Fatal(err)
	}
	pin, err := db.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pin.Close() }()
	if err := db.Put(key, []byte("next")); err != nil {
		t.Fatal(err)
	}

	keys := func() iter.Seq2[[]byte, error] {
		return SearchRecords.Keys(ctx, pin, key, []byte("b"), nil, tarp.WithReverse())
	}
	stops := make([]func(), 0, cap(recordWork[SearchRecords].cursors))
	for range cap(stops) {
		next, stop := iter.Pull2(keys())
		defer stop()
		stops = append(stops, stop)
		k, err, ok := next()
		if !ok || err != nil || !bytes.Equal(k, []byte("a\x00")) {
			t.Fatalf("first reversed key = %q, %v, %t", k, err, ok)
		}
	}
	next, stop := iter.Pull2(keys())
	defer stop()
	if k, err, ok := next(); !ok || k != nil || !errors.Is(err, ErrReadWorkspace) {
		t.Fatalf("saturated cursor admitted a key: %q, %v, %t", k, err, ok)
	}
	prior, err := SearchRecords.Verify(ctx, pin, key, nil)
	if err != nil || string(prior) != "prior" {
		t.Fatalf("pinned point with all cursors occupied = %q, %v", prior, err)
	}
	prior[0] = 'x'
	stops[0]()
	visited := 0
	for row, err := range SearchRecords.Scan(ctx, pin, key, []byte("a\x00")) {
		if err != nil || string(row.Key) != "a" || string(row.Value) != "prior" {
			t.Fatalf("scan after early stop = %+v, %v", row, err)
		}
		visited++
	}
	if visited != 1 {
		t.Fatalf("singleton pinned range visited %d rows", visited)
	}
}
