package mutationlog

import (
	"errors"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
)

func ts(n int64) hlc.Timestamp {
	return hlc.Timestamp{WallNs: n}
}

func TestAppendAssignsMonotonicSeq(t *testing.T) {
	l := New(Options{Capacity: 4})
	for i := 1; i <= 5; i++ {
		e, err := l.Append(i, ts(int64(i)))
		if err != nil {
			t.Fatalf("append #%d: %v", i, err)
		}
		if got, want := e.Seq, uint64(i); got != want {
			t.Fatalf("seq = %d, want %d", got, want)
		}
	}
	last, ok := l.LastSeq()
	if !ok || last != 5 {
		t.Fatalf("LastSeq = (%d, %v), want (5, true)", last, ok)
	}
	// Capacity 4, so first seq should now be 2 (oldest evicted).
	first, ok := l.FirstSeq()
	if !ok || first != 2 {
		t.Fatalf("FirstSeq = (%d, %v), want (2, true)", first, ok)
	}
	retained := l.RetainedEntries()
	if len(retained) != 4 {
		t.Fatalf("RetainedEntries length = %d, want 4", len(retained))
	}
	for i, entry := range retained {
		if entry.Seq != uint64(i+2) || entry.Op != i+2 {
			t.Fatalf("RetainedEntries[%d] = %+v, want seq/op %d", i, entry, i+2)
		}
	}
	retained[0] = Entry{}
	if fresh := l.RetainedEntries()[0]; fresh.Seq != 2 {
		t.Fatalf("mutating retained copy changed log entry: %+v", fresh)
	}
}

func TestDispatcherBufferBackpressuresWithoutLosingOwnedTailOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		log := New(Options{Capacity: 4, SubscriberBuffer: 8, DispatcherBuffer: 1})
		entered, proceed := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(proceed) })
		tail, err := log.SubscribeTail(1, 8, func(entry Entry) (Entry, error) {
			if entry.Seq == 1 {
				close(entered)
				<-proceed
			}
			entry.Op = []byte{byte(entry.Seq)}
			return entry, nil
		})
		if err != nil {
			_ = log.Close()
			t.Fatal(err)
		}
		defer func() {
			release()
			_ = tail.Close()
			_ = log.Close()
		}()
		if cap(log.dispatch) != 1 || cap(tail.entries) != 8 {
			t.Fatal("dispatcher and subscriber capacities were not independent")
		}
		if _, err := log.Append("original 1", ts(1)); err != nil {
			t.Fatal(err)
		}
		<-entered
		if _, err := log.Append("original 2", ts(2)); err != nil {
			t.Fatal(err)
		}
		third := make(chan error, 1)
		go func() {
			_, err := log.Append("original 3", ts(3))
			third <- err
		}()
		synctest.Wait()
		select {
		case err := <-third:
			t.Fatalf("third append escaped the full dispatcher: %v", err)
		default:
		}
		release()
		if err := <-third; err != nil {
			t.Fatal(err)
		}
		for seq := uint64(1); seq <= 3; seq++ {
			entry := <-tail.Entries()
			if entry.Seq != seq || !slices.Equal(entry.Op.([]byte), []byte{byte(seq)}) {
				t.Fatalf("owned tail at position %d = %+v", seq, entry)
			}
		}
	})
}

type testRingReferenceStore struct{ RetainedStore }

type testSizedRingReferenceStore struct{ testRingReferenceStore }

type testRingReference uint64

func (r testRingReference) RetainedStorageBytes() uint64 { return 2 * uint64(r) }

func (testRingReferenceStore) WriteReference(wal WAL, entry Entry, _ RetentionPlanner) (MutationOp, error) {
	return entry.Seq, wal.Write(entry)
}

func (testSizedRingReferenceStore) WriteReference(wal WAL, entry Entry, plan RetentionPlanner) (MutationOp, error) {
	ref := testRingReference(entry.Seq)
	if _, err := plan(ref.RetainedStorageBytes()); err != nil {
		return nil, &DefiniteWALAbort{Cause: err}
	}
	return ref, wal.Write(entry)
}

func (testRingReferenceStore) CheckReference(Entry, MutationOp) {}

func TestRetainedReferencesBorrowWrappedRingWithoutPin(t *testing.T) {
	// Pin is unavailable. Admission only needs the published ring references.
	l := New(Options{Capacity: 3, Retained: testSizedRingReferenceStore{}})
	t.Cleanup(func() { _ = l.Close() })
	for i := 1; i <= 5; i++ {
		if _, err := l.Append("original payload", ts(int64(i))); err != nil {
			t.Fatal(err)
		}
	}
	want := []Entry{{Seq: 3, HLC: ts(3), Op: testRingReference(3)}, {Seq: 4, HLC: ts(4), Op: testRingReference(4)}, {Seq: 5, HLC: ts(5), Op: testRingReference(5)}}
	if got := slices.Collect(l.RetainedReferences()); !slices.Equal(got, want) {
		t.Fatalf("retained references = %+v, want %+v", got, want)
	}
	if got := l.RetainedStorageBytes(); got != 2*(3+4+5) {
		t.Fatalf("retained bytes = %d after wrap", got)
	}
	for entry := range l.RetainedReferences() {
		if entry != want[0] {
			t.Fatalf("first borrowed reference = %+v, want %+v", entry, want[0])
		}
		break
	}
	if !l.mu.TryLock() {
		t.Fatal("leaving the iterator early still blocks a writer")
	}
	l.mu.Unlock()
	if _, err := l.CommitBoundaryWithPostRingPublication("boundary", ts(6), nil); err != nil {
		t.Fatal(err)
	}
	if got := l.RetainedStorageBytes(); got != 0 {
		t.Fatalf("boundary left %d retained bytes", got)
	}
}

func TestRetainedStorageLimitFitsLongestSuffix(t *testing.T) {
	l := New(Options{Capacity: 8, Retained: testSizedRingReferenceStore{}, RetainedStorageByteLimit: 10})
	t.Cleanup(func() { _ = l.Close() })
	for i, want := range []struct{ first, bytes uint64 }{{1, 2}, {1, 6}, {2, 10}, {4, 8}, {5, 10}} {
		if _, err := l.Append(i, ts(int64(i))); err != nil {
			t.Fatal(err)
		}
		first, _ := l.FirstSeq()
		if got := l.RetainedStorageBytes(); got != want.bytes || first != want.first {
			t.Fatalf("position %d: floor %d charge %d, want %+v", i+1, first, got, want)
		}
	}
	if _, err := l.Append("oversized", ts(6)); !errors.Is(err, errRetainedStorageSize) {
		t.Fatalf("oversized row = %v", err)
	}
	if last, _ := l.LastSeq(); last != 5 || l.RetainedStorageBytes() != 10 || l.Evicted() != 4 {
		t.Fatal("definite refusal moved the committed suffix")
	}
}

func TestAppendEvictionReplacesPayloadReferences(t *testing.T) {
	l := New(Options{Capacity: 2})
	t.Cleanup(func() { _ = l.Close() })
	payloads := []*struct{ value int }{{1}, {2}, {3}, {4}}
	for i, payload := range payloads {
		if _, err := l.Append(payload, ts(int64(i+1))); err != nil {
			t.Fatal(err)
		}
	}
	// Inspect the actual fixed slots, including any slot outside a retained
	// view. Test-owned references remain intentional; this asserts ring
	// ownership, not garbage collection or total heap reclamation.
	l.mu.RLock()
	defer l.mu.RUnlock()
	if len(l.ring) != 2 || l.size != 2 {
		t.Fatalf("ring grew after eviction: slots=%d entries=%d", len(l.ring), l.size)
	}
	for _, entry := range l.ring {
		if entry.Op == payloads[0] || entry.Op == payloads[1] {
			t.Fatalf("evicted payload remains in a ring slot: seq=%d", entry.Seq)
		}
		if entry.Seq < 3 || entry.Seq > 4 || entry.Op != payloads[entry.Seq-1] {
			t.Fatalf("slot lost its current payload: %+v", entry)
		}
	}
}

func TestSubscribeReplaysAndStreams(t *testing.T) {
	l := New(Options{Capacity: 16, SubscriberBuffer: 16})
	for i := 1; i <= 3; i++ {
		if _, err := l.Append(i, ts(int64(i))); err != nil {
			t.Fatal(err)
		}
	}
	ch, cancel, err := l.Subscribe(1)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer cancel()
	// Replay
	for i := 1; i <= 3; i++ {
		select {
		case e := <-ch:
			if e.Seq != uint64(i) {
				t.Fatalf("replay seq = %d, want %d", e.Seq, i)
			}
		case <-time.After(time.Second):
			t.Fatalf("timeout on replay #%d", i)
		}
	}
	// Live
	if _, err := l.Append(4, ts(4)); err != nil {
		t.Fatal(err)
	}
	select {
	case e := <-ch:
		if e.Seq != 4 || e.Op.(int) != 4 {
			t.Fatalf("live = %+v, want seq=4 op=4", e)
		}
	case <-time.After(time.Second):
		t.Fatal("timeout on live")
	}
}

func TestSubscribeFiltered(t *testing.T) {
	t.Run("replay and live", func(t *testing.T) {
		l := New(Options{Capacity: 16, SubscriberBuffer: 1})
		t.Cleanup(func() { _ = l.Close() })
		for _, value := range []int{0, 1, 0} {
			if _, err := l.Append(value, ts(1)); err != nil {
				t.Fatal(err)
			}
		}
		ch, cancel, err := l.SubscribeFiltered(1, func(e Entry) bool { return e.Op.(int) != 0 })
		if err != nil {
			t.Fatal(err)
		}
		defer cancel()
		select {
		case entry := <-ch:
			if entry.Seq != 2 {
				t.Fatalf("first filtered entry seq = %d, want 2", entry.Seq)
			}
		case <-time.After(time.Second):
			t.Fatal("filtered replay did not deliver seq 2")
		}
		for _, value := range []int{0, 2} {
			if _, err := l.Append(value, ts(2)); err != nil {
				t.Fatal(err)
			}
		}
		select {
		case entry := <-ch:
			if entry.Seq != 5 {
				t.Fatalf("live filtered entry seq = %d, want 5", entry.Seq)
			}
		case <-time.After(time.Second):
			t.Fatal("filtered live tail did not deliver seq 5")
		}
	})

	t.Run("excluded live entries do not overflow", func(t *testing.T) {
		dropped := make(chan string, 1)
		l := New(Options{
			Capacity: 32, SubscriberBuffer: 1,
			OnDrop: func(cause string) {
				select {
				case dropped <- cause:
				default:
				}
			},
		})
		t.Cleanup(func() { _ = l.Close() })
		ch, cancel, err := l.SubscribeFiltered(1, func(e Entry) bool { return e.Op.(int) != 0 })
		if err != nil {
			t.Fatal(err)
		}
		defer cancel()
		readIncluded := func(want uint64) {
			t.Helper()
			select {
			case entry, open := <-ch:
				if !open || entry.Seq != want {
					t.Fatalf("entry = %+v (open=%t), want seq %d", entry, open, want)
				}
			case <-time.After(time.Second):
				t.Fatalf("timed out waiting for included seq %d", want)
			}
		}
		if _, err := l.Append(1, ts(1)); err != nil {
			t.Fatal(err)
		}
		readIncluded(1)
		for i := 0; i < 12; i++ {
			if _, err := l.Append(0, ts(2)); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := l.Append(2, ts(3)); err != nil {
			t.Fatal(err)
		}
		readIncluded(14)
		select {
		case cause := <-dropped:
			t.Fatalf("filtered entries overflowed live buffer: %s", cause)
		default:
		}
	})

	t.Run("evicted prefix still gaps", func(t *testing.T) {
		l := New(Options{Capacity: 2})
		t.Cleanup(func() { _ = l.Close() })
		for _, value := range []int{0, 1, 2} {
			if _, err := l.Append(value, ts(1)); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := l.SubscribeFiltered(1, func(e Entry) bool { return e.Op.(int) != 0 }); !errors.Is(err, ErrGapped) {
			t.Fatalf("filtered truncated history = %v, want ErrGapped", err)
		}
	})
}

// TestSubscribeReplayExceedsBufferDoesNotGap is the regression test for #812.
// A replay window larger than SubscriberBuffer must not be mistaken for a
// slow subscriber: before the fix, Subscribe loaded the replay straight into
// the SubscriberBuffer-bounded channel and returned ErrGapped the instant the
// retained (un-evicted) ring exceeded the buffer, which permanently broke
// replication to any peer whose log had grown past SubscriberBuffer entries.
func TestSubscribeReplayExceedsBufferDoesNotGap(t *testing.T) {
	const (
		n      = 100 // retained entries to replay — far above subBuf
		subBuf = 4
	)
	l := New(Options{Capacity: 256, SubscriberBuffer: subBuf})
	for i := 1; i <= n; i++ {
		if _, err := l.Append(i, ts(int64(i))); err != nil {
			t.Fatalf("append #%d: %v", i, err)
		}
	}
	// Capacity (256) > n, so nothing was evicted: a from-seq-1 subscribe must
	// replay all n entries instead of gapping.
	if first, _ := l.FirstSeq(); first != 1 {
		t.Fatalf("FirstSeq = %d, want 1 (no eviction expected)", first)
	}
	ch, cancel, err := l.Subscribe(1)
	if err != nil {
		t.Fatalf("subscribe: %v (replay larger than SubscriberBuffer must not gap)", err)
	}
	defer cancel()
	// Drain the entire replay window, in order, without a spurious close.
	for i := 1; i <= n; i++ {
		select {
		case e, ok := <-ch:
			if !ok {
				t.Fatalf("channel closed mid-replay at #%d (spurious gap)", i)
			}
			if e.Seq != uint64(i) {
				t.Fatalf("replay seq = %d, want %d", e.Seq, i)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timeout draining replay #%d", i)
		}
	}
	// Live delivery continues past the replay window.
	if _, err := l.Append(n+1, ts(int64(n+1))); err != nil {
		t.Fatal(err)
	}
	select {
	case e, ok := <-ch:
		if !ok {
			t.Fatal("channel closed before live entry")
		}
		if e.Seq != uint64(n+1) {
			t.Fatalf("live seq = %d, want %d", e.Seq, n+1)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timeout on live entry after large replay")
	}
}

func TestSubscribeReplayCatchesUpWithoutFillingLiveBuffer(t *testing.T) {
	const (
		initial = 16
		appends = 20
	)
	var dropped atomic.Int32
	l := New(Options{
		Capacity: 64, SubscriberBuffer: 2,
		OnDrop: func(string) { dropped.Add(1) },
	})
	defer l.Close()
	for i := 1; i <= initial; i++ {
		if _, err := l.Append(i, ts(int64(i))); err != nil {
			t.Fatal(err)
		}
	}
	ch, cancel, err := l.Subscribe(1)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	l.subsMu.Lock()
	registered := len(l.subscribers)
	l.subsMu.Unlock()
	if registered != 0 {
		t.Fatalf("live subscriber registered during replay: %d", registered)
	}

	// The forwarder is blocked delivering the first replay entry while
	// more than SubscriberBuffer new entries are appended.
	for i := initial + 1; i <= initial+appends; i++ {
		if _, err := l.Append(i, ts(int64(i))); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i <= initial+appends; i++ {
		select {
		case entry, ok := <-ch:
			if !ok || entry.Seq != uint64(i) {
				t.Fatalf("entry %d = %+v (open=%v)", i, entry, ok)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out catching up at seq %d", i)
		}
	}
	if got := dropped.Load(); got != 0 {
		t.Fatalf("retained replay dropped %d live entries", got)
	}
	if _, err := l.Append(initial+appends+1, ts(initial+appends+1)); err != nil {
		t.Fatal(err)
	}
	select {
	case entry, ok := <-ch:
		if !ok || entry.Seq != initial+appends+1 {
			t.Fatalf("live entry = %+v (open=%v)", entry, ok)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out receiving live entry after catch-up")
	}
}

func TestSubscribeReplayClosesOnActualTailEviction(t *testing.T) {
	l := New(Options{Capacity: 12, SubscriberBuffer: 2})
	defer l.Close()
	for i := 1; i <= 8; i++ {
		if _, err := l.Append(i, ts(int64(i))); err != nil {
			t.Fatal(err)
		}
	}
	ch, cancel, err := l.Subscribe(1)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	for i := 9; i <= 21; i++ {
		if _, err := l.Append(i, ts(int64(i))); err != nil {
			t.Fatal(err)
		}
	}
	if first, _ := l.FirstSeq(); first != 10 {
		t.Fatalf("ring first seq = %d, want 10 (missing seq 9)", first)
	}
	for i := 1; i <= 8; i++ {
		select {
		case entry, ok := <-ch:
			if !ok || entry.Seq != uint64(i) {
				t.Fatalf("replay %d = %+v (open=%v)", i, entry, ok)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out replaying seq %d", i)
		}
	}
	select {
	case entry, ok := <-ch:
		if ok {
			t.Fatalf("replayed past evicted seq 9: %+v", entry)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("evicted tail did not close the stream")
	}
}

func TestSubscribeCancelDuringReplayDoesNotRegisterLate(t *testing.T) {
	l := New(Options{Capacity: 32, SubscriberBuffer: 2})
	defer l.Close()
	for i := 1; i <= 8; i++ {
		if _, err := l.Append(i, ts(int64(i))); err != nil {
			t.Fatal(err)
		}
	}
	ch, cancel, err := l.Subscribe(1)
	if err != nil {
		t.Fatal(err)
	}
	if err := cancel(); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case _, ok := <-ch:
			if ok {
				continue
			}
			l.subsMu.Lock()
			registered := len(l.subscribers)
			l.subsMu.Unlock()
			if registered != 0 {
				t.Fatalf("cancelled replay registered %d live subscribers", registered)
			}
			return
		case <-time.After(2 * time.Second):
			t.Fatal("cancelled replay did not close")
		}
	}
}

func TestSubscribeReplayAtSequenceLimitDoesNotRepeat(t *testing.T) {
	l := New(Options{Capacity: 4, SubscriberBuffer: 2})
	l.mu.Lock()
	l.lastSeq = math.MaxUint64 - 1
	l.firstSeq = math.MaxUint64
	l.hasEntries = true
	l.mu.Unlock()
	if _, err := l.Append("last", ts(1)); err != nil {
		t.Fatal(err)
	}
	ch, cancel, err := l.Subscribe(math.MaxUint64)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	select {
	case entry, ok := <-ch:
		if !ok || entry.Seq != math.MaxUint64 {
			t.Fatalf("last entry = %+v (open=%v)", entry, ok)
		}
	case <-time.After(time.Second):
		t.Fatal("last entry not replayed")
	}
	select {
	case entry, ok := <-ch:
		t.Fatalf("last entry was repeated or stream ended early: %+v (open=%v)", entry, ok)
	case <-time.After(20 * time.Millisecond):
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("stream delivered an entry after log close")
		}
	case <-time.After(time.Second):
		t.Fatal("stream did not stop after log close")
	}
}

func TestSubscribeRequestsBelowFirstSeqReportsGap(t *testing.T) {
	l := New(Options{Capacity: 2})
	for i := 1; i <= 5; i++ {
		if _, err := l.Append(i, ts(int64(i))); err != nil {
			t.Fatal(err)
		}
	}
	first, _ := l.FirstSeq()
	if first != 4 { // ring keeps 4,5
		t.Fatalf("FirstSeq = %d, want 4", first)
	}
	if _, _, err := l.Subscribe(1); !errors.Is(err, ErrGapped) {
		t.Fatalf("err = %v, want ErrGapped", err)
	}
}

func TestSubscribeFromFutureSeqStreamsLiveOnly(t *testing.T) {
	l := New(Options{Capacity: 8, SubscriberBuffer: 4})
	for i := 1; i <= 3; i++ {
		if _, err := l.Append(i, ts(int64(i))); err != nil {
			t.Fatal(err)
		}
	}
	ch, cancel, err := l.Subscribe(10) // beyond last
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer cancel()
	if _, err := l.Append(4, ts(4)); err != nil {
		t.Fatal(err)
	}
	select {
	case e := <-ch:
		if e.Seq != 4 {
			t.Fatalf("got seq %d, want 4", e.Seq)
		}
	case <-time.After(time.Second):
		t.Fatal("timeout")
	}
}

func TestFanoutToManySubscribers(t *testing.T) {
	const n = 8
	l := New(Options{Capacity: 32, SubscriberBuffer: 32})
	chs := make([]<-chan Entry, n)
	cancels := make([]func() error, n)
	for i := 0; i < n; i++ {
		ch, cancel, err := l.Subscribe(1)
		if err != nil {
			t.Fatal(err)
		}
		chs[i] = ch
		cancels[i] = cancel
	}
	defer func() {
		for _, c := range cancels {
			c()
		}
	}()
	for i := 1; i <= 5; i++ {
		if _, err := l.Append(i, ts(int64(i))); err != nil {
			t.Fatal(err)
		}
	}
	for i, ch := range chs {
		for j := 1; j <= 5; j++ {
			select {
			case e := <-ch:
				if e.Seq != uint64(j) {
					t.Fatalf("sub %d seq = %d, want %d", i, e.Seq, j)
				}
			case <-time.After(time.Second):
				t.Fatalf("sub %d timeout at j=%d", i, j)
			}
		}
	}
}

func TestSlowSubscriberIsDroppedNotBlocking(t *testing.T) {
	// Tiny buffer so a single un-drained extra entry forces a drop.
	l := New(Options{Capacity: 64, SubscriberBuffer: 2})
	slow, slowCancel, err := l.Subscribe(1)
	if err != nil {
		t.Fatal(err)
	}
	defer slowCancel()

	// Append more than SubscriberBuffer entries without draining slow. The
	// fan-out must not block — otherwise Append would never return.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 1; i <= 20; i++ {
			if _, err := l.Append(i, ts(int64(i))); err != nil {
				t.Errorf("append: %v", err)
				return
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Append blocked on slow subscriber — back-pressure broken")
	}

	// slow must be closed (drop-then-close protocol). Drain whatever made
	// it in (up to SubscriberBuffer entries) until we observe close.
	deadline := time.After(2 * time.Second)
	for {
		select {
		case _, ok := <-slow:
			if !ok {
				return
			}
		case <-deadline:
			t.Fatal("slow subscriber was never closed")
		}
	}
}

func TestConcurrentAppendsAreSerialised(t *testing.T) {
	const writers = 8
	const perWriter = 250
	l := New(Options{Capacity: writers * perWriter, SubscriberBuffer: 1024})
	var wg sync.WaitGroup
	wg.Add(writers)
	for w := 0; w < writers; w++ {
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				if _, err := l.Append(w*1000+i, ts(int64(w*1000+i))); err != nil {
					t.Errorf("append: %v", err)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	last, _ := l.LastSeq()
	if last != writers*perWriter {
		t.Fatalf("LastSeq = %d, want %d", last, writers*perWriter)
	}
	first, _ := l.FirstSeq()
	if first != 1 {
		t.Fatalf("FirstSeq = %d, want 1", first)
	}
}

type recordingWAL struct {
	mu      sync.Mutex
	entries []Entry
	fail    error
}

func (w *recordingWAL) Write(e Entry) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.fail != nil {
		return w.fail
	}
	w.entries = append(w.entries, e)
	return nil
}

func TestWALReceivesEntriesInOrder(t *testing.T) {
	w := &recordingWAL{}
	l := New(Options{Capacity: 8, WAL: w})
	for i := 1; i <= 3; i++ {
		if _, err := l.Append(i, ts(int64(i))); err != nil {
			t.Fatal(err)
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.entries) != 3 {
		t.Fatalf("wal len = %d, want 3", len(w.entries))
	}
	for i, e := range w.entries {
		if e.Seq != uint64(i+1) {
			t.Fatalf("wal[%d].Seq = %d, want %d", i, e.Seq, i+1)
		}
	}
}

func TestWALErrorKeepsLegacyRetryButBlocksReceiptCommit(t *testing.T) {
	want := errors.New("disk full")
	w := &recordingWAL{fail: want}
	l := New(Options{Capacity: 8, WAL: w})
	if _, err := l.Append(1, ts(1)); !errors.Is(err, want) {
		t.Fatalf("err = %v, want %v", err, want)
	}
	if _, ok := l.LastSeq(); ok {
		t.Fatal("log should remain empty after WAL failure")
	}
	// The existing Append contract permits retry with the same Seq after a
	// WAL error. Receipt-capable code must use CommitWithPublication instead.
	w.fail = nil
	e, err := l.Append(2, ts(2))
	if err != nil || e.Seq != 1 {
		t.Fatalf("retry = (%+v, %v), want seq 1", e, err)
	}
	if _, err := l.CommitWithPublication(3, ts(3), nil); !errors.Is(err, ErrLegacyWALUncertain) {
		t.Fatalf("receipt-capable commit err = %v, want ErrLegacyWALUncertain", err)
	}
}

func TestCloseRejectsFurtherAppends(t *testing.T) {
	l := New(Options{Capacity: 4})
	if _, err := l.Append(1, ts(1)); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Append(2, ts(2)); !errors.Is(err, ErrClosed) {
		t.Fatalf("err = %v, want ErrClosed", err)
	}
	if _, _, err := l.Subscribe(1); !errors.Is(err, ErrClosed) {
		t.Fatalf("subscribe err = %v, want ErrClosed", err)
	}
}

func TestCloseClosesLiveSubscribers(t *testing.T) {
	l := New(Options{Capacity: 4, SubscriberBuffer: 4})
	ch, cancel, err := l.Subscribe(0)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("expected closed channel after Close")
		}
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for channel close")
	}
}

func TestCancelIsIdempotent(t *testing.T) {
	l := New(Options{Capacity: 4})
	_, cancel, err := l.Subscribe(0)
	if err != nil {
		t.Fatal(err)
	}
	if err := cancel(); err != nil {
		t.Fatal(err)
	}
	if err := cancel(); err != nil {
		t.Fatalf("second cancel = %v, want nil", err)
	}
}

// TestOnDropFiresForBufferFullSubscriber asserts the #260 drop hook:
// when the dispatcher's non-blocking send to a slow subscriber fails
// because that subscriber's channel is full, OnDrop is invoked exactly
// once with DropCauseBufferFull and the subscriber is unregistered.
func TestOnDropFiresForBufferFullSubscriber(t *testing.T) {
	var (
		mu     sync.Mutex
		causes []string
	)
	l := New(Options{
		Capacity:         64,
		SubscriberBuffer: 2,
		OnDrop: func(cause string) {
			mu.Lock()
			defer mu.Unlock()
			causes = append(causes, cause)
		},
	})
	defer l.Close()

	_, cancel, err := l.Subscribe(1)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()

	// Append more entries than SubscriberBuffer without draining. The
	// dispatcher's non-blocking send will eventually fail and OnDrop
	// must fire with DropCauseBufferFull.
	for i := 1; i <= 20; i++ {
		if _, err := l.Append(i, ts(int64(i))); err != nil {
			t.Fatalf("append #%d: %v", i, err)
		}
	}

	// The dispatcher is asynchronous; poll briefly for the hook.
	deadline := time.After(2 * time.Second)
	for {
		mu.Lock()
		n := len(causes)
		mu.Unlock()
		if n > 0 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("OnDrop never fired for slow subscriber")
		case <-time.After(10 * time.Millisecond):
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(causes) != 1 {
		t.Fatalf("OnDrop fired %d times, want exactly 1: %v", len(causes), causes)
	}
	if causes[0] != DropCauseBufferFull {
		t.Fatalf("cause = %q, want %q", causes[0], DropCauseBufferFull)
	}
}

// TestAppendDoesNotIterateSubscribersUnderMu is a behavioural smoke
// test for the #260 decoupling: Append must not be blocked by a slow
// subscriber's outbound channel because fan-out runs on the dispatcher
// goroutine, not under l.mu. With SubscriberBuffer large enough that
// the dispatcher inbox never fills, Append latency must remain
// independent of subscriber count.
func TestAppendDoesNotBlockOnSlowSubscriber(t *testing.T) {
	l := New(Options{Capacity: 1024, SubscriberBuffer: 1024})
	defer l.Close()

	// Register a subscriber that never drains. The dispatcher will fill
	// its channel up to SubscriberBuffer, then drop it. Either way,
	// Append must return promptly for all 100 calls.
	_, cancel, err := l.Subscribe(1)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 1; i <= 100; i++ {
			if _, err := l.Append(i, ts(int64(i))); err != nil {
				t.Errorf("append #%d: %v", i, err)
				return
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Append blocked despite dispatcher fan-out being decoupled")
	}
}

// TestStatusReadsRaceFreeDuringAppend hammers the read-only status methods
// (FirstSeq, LastSeq, Len, Evicted, Cap) from several goroutines while a
// writer appends. It exercises the #745 RWMutex read path: the run must be
// race-free under -race, and from any single reader's perspective LastSeq must
// never move backwards (Append only ever increments it).
func TestStatusReadsRaceFreeDuringAppend(t *testing.T) {
	l := New(Options{Capacity: 256, SubscriberBuffer: 1024})
	defer l.Close()

	const appends = 2000
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 1; i <= appends; i++ {
			if _, err := l.Append(i, ts(int64(i))); err != nil {
				t.Errorf("append #%d: %v", i, err)
				return
			}
		}
	}()

	for r := 0; r < 6; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var prevLast uint64
			for i := 0; i < 5000; i++ {
				if last, ok := l.LastSeq(); ok {
					if last < prevLast {
						t.Errorf("LastSeq went backwards: %d < %d", last, prevLast)
						return
					}
					prevLast = last
				}
				_, _ = l.FirstSeq()
				_ = l.Len()
				_ = l.Evicted()
				_ = l.Cap()
			}
		}()
	}
	wg.Wait()

	if last, _ := l.LastSeq(); last != appends {
		t.Fatalf("LastSeq = %d, want %d", last, appends)
	}
}

// blockingWAL models a slow durability layer: every Write sleeps before
// recording the entry. It records entries in call order so a test can assert
// the WAL observed strictly increasing seqs.
type blockingWAL struct {
	mu      sync.Mutex
	entries []Entry
	delay   time.Duration
}

func (w *blockingWAL) Write(e Entry) error {
	time.Sleep(w.delay)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.entries = append(w.entries, e)
	return nil
}

// TestSlowWALKeepsOrderingAndStatusResponsive verifies that with a slow WAL
// held under the Append write lock, (a) entries are persisted in strict Seq
// order with no gaps across concurrent writers, and (b) concurrent read-only
// status polling does not deadlock. This pins the current design choice for
// #745: the WAL stays under the lock (the issue's lower-risk option), so a
// slow WAL serializes appends but never corrupts ordering or wedges readers.
func TestSlowWALKeepsOrderingAndStatusResponsive(t *testing.T) {
	w := &blockingWAL{delay: time.Millisecond}
	l := New(Options{Capacity: 1024, SubscriberBuffer: 1024, WAL: w})
	defer l.Close()

	const writers = 4
	const perWriter = 25
	var wg sync.WaitGroup
	for x := 0; x < writers; x++ {
		wg.Add(1)
		go func(x int) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				if _, err := l.Append(x*1000+i, ts(int64(x*1000+i))); err != nil {
					t.Errorf("append: %v", err)
					return
				}
			}
		}(x)
	}

	stop := make(chan struct{})
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		for {
			select {
			case <-stop:
				return
			default:
			}
			_, _ = l.LastSeq()
			_ = l.Len()
		}
	}()

	wg.Wait()
	close(stop)
	<-pollDone

	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.entries) != writers*perWriter {
		t.Fatalf("WAL saw %d entries, want %d", len(w.entries), writers*perWriter)
	}
	for i, e := range w.entries {
		if e.Seq != uint64(i+1) {
			t.Fatalf("WAL entry %d has Seq %d, want %d", i, e.Seq, i+1)
		}
	}
}
