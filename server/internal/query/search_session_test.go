package query

import (
	"context"
	"crypto/sha256"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"google.golang.org/protobuf/proto"
)

func TestSearchSessionStore(t *testing.T) {
	newStore := func(maxCount, maxHits int, maxBytes int64) (*testSearchSessionStore, *time.Time) {
		limits := Limits{
			CursorTTL:       time.Minute,
			MaxSessions:     maxCount,
			MaxSessionHits:  maxHits,
			MaxSessionBytes: maxBytes,
		}
		store := newTestSearchSessionStore(limits, &searchSessionWorkspace{})
		now := time.Unix(10_000, 0)
		store.now = func() time.Time { return now }
		return store, &now
	}
	hits := func(n int) []*pb.SearchHit {
		out := make([]*pb.SearchHit, 0, n)
		for i := range n {
			out = append(out, &pb.SearchHit{Key: string(rune('a' + i)), Score: float64(n - i)})
		}
		return out
	}

	t.Run("PagesOwnedSnapshotAndKeepsTailReplayable", func(t *testing.T) {
		store, _ := newStore(4, 10, 1<<20)
		hash := sha256.Sum256([]byte("request"))
		captured := hits(5)
		cursor, admitted, err := store.create(hash, "config", captured, false, 2)
		if err != nil || !admitted || len(cursor) == 0 {
			t.Fatalf("create = cursor:%d admitted:%t err:%v", len(cursor), admitted, err)
		}
		payload, err := store.decode(cursor)
		if err != nil {
			t.Fatal(err)
		}
		session, found := store.sessions.Peek(payload.SessionID)
		if !found || session.firstOffset != 2 || len(session.hits) != 3 || session.hits[0] != captured[2] {
			t.Fatalf("session did not take ownership of the continuation: %+v", session)
		}
		if &session.hits[0] == &captured[2] {
			t.Fatal("session retained the complete capture backing slice")
		}
		payload.Offset = 1
		beforeFirstPage, err := store.encode(payload)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, _, err := store.page(t.Context(), beforeFirstPage, hash, "config", 2, nil); !errors.Is(err, errSearchCursorInvalid) {
			t.Fatalf("accepted a signed offset before the continuation: %v", err)
		}
		page, next, truncated, limited, err := store.page(t.Context(), cursor, hash, "config", 2, nil)
		if err != nil || len(page) != 2 || page[0].GetKey() != "c" || page[1].GetKey() != "d" || len(next) == 0 || !truncated || limited {
			t.Fatalf("middle page = hits:%+v next:%d truncated:%t limited:%t err:%v", page, len(next), truncated, limited, err)
		}
		page[0].Key = "mutated"
		tail, final, truncated, limited, err := store.page(t.Context(), next, hash, "config", 2, nil)
		if err != nil || len(tail) != 1 || tail[0].GetKey() != "e" || len(final) != 0 || truncated || limited {
			t.Fatalf("tail page = hits:%+v next:%d truncated:%t limited:%t err:%v", tail, len(final), truncated, limited, err)
		}
		replayed, _, _, _, replayErr := store.page(t.Context(), next, hash, "config", 2, nil)
		if replayErr != nil || len(replayed) != 1 || replayed[0].GetKey() != "e" {
			t.Fatalf("tail replay = hits:%+v err:%v", replayed, replayErr)
		}
		if stats := store.sessions.Stats(); stats.Entries != 1 || stats.Bytes == 0 {
			t.Fatalf("tail session retention: %+v", stats)
		}
	})

	t.Run("RejectsTamperAndRequestOrConfigMismatch", func(t *testing.T) {
		store, _ := newStore(4, 10, 1<<20)
		hash := sha256.Sum256([]byte("request"))
		cursor, admitted, err := store.create(hash, "config", hits(3), false, 1)
		if err != nil || !admitted {
			t.Fatal(err)
		}
		tampered := append([]byte(nil), cursor...)
		tampered[len(tampered)/2] ^= 1
		if _, _, _, _, err := store.page(t.Context(), tampered, hash, "config", 1, nil); !errors.Is(err, errSearchCursorInvalid) {
			t.Fatalf("tamper err = %v", err)
		}
		other := sha256.Sum256([]byte("other"))
		if _, _, _, _, err := store.page(t.Context(), cursor, other, "config", 1, nil); !errors.Is(err, errSearchCursorInvalid) {
			t.Fatalf("request mismatch err = %v", err)
		}
		if _, _, _, _, err := store.page(t.Context(), cursor, hash, "other-config", 1, nil); !errors.Is(err, errSearchCursorInvalid) {
			t.Fatalf("config mismatch err = %v", err)
		}
	})

	t.Run("ExpiredAndEvictedAreTypedStale", func(t *testing.T) {
		store, now := newStore(1, 10, 1<<20)
		firstHash := sha256.Sum256([]byte("first"))
		first, admitted, err := store.create(firstHash, "config", hits(3), false, 1)
		if err != nil || !admitted {
			t.Fatal(err)
		}
		secondHash := sha256.Sum256([]byte("second"))
		if _, admitted, err := store.create(secondHash, "config", hits(3), false, 1); err != nil || !admitted {
			t.Fatal(err)
		}
		if _, _, _, _, err := store.page(t.Context(), first, firstHash, "config", 1, nil); !errors.Is(err, errSearchCursorStale) {
			t.Fatalf("evicted err = %v", err)
		}
		expiring, admitted, err := store.create(firstHash, "config", hits(3), false, 1)
		if err != nil || !admitted {
			t.Fatal(err)
		}
		*now = now.Add(time.Minute - time.Nanosecond)
		if _, _, _, _, err := store.page(t.Context(), expiring, firstHash, "config", 1, nil); err != nil {
			t.Fatalf("cursor expired before nanosecond deadline: %v", err)
		}
		*now = now.Add(time.Nanosecond)
		if _, _, _, _, err := store.page(t.Context(), expiring, firstHash, "config", 1, nil); !errors.Is(err, errSearchCursorStale) {
			t.Fatalf("expired err = %v", err)
		}
	})

	t.Run("InvalidCursorDoesNotPromoteSession", func(t *testing.T) {
		store, _ := newStore(2, 10, 1<<20)
		hash := sha256.Sum256([]byte("request"))
		create := func() []byte {
			t.Helper()
			cursor, admitted, err := store.create(hash, "config", hits(3), false, 1)
			if err != nil || !admitted {
				t.Fatalf("create: admitted=%t, err=%v", admitted, err)
			}
			return cursor
		}
		first, second := create(), create()
		payload, err := store.decode(first)
		if err != nil {
			t.Fatal(err)
		}
		payload.Offset = 3
		invalid, err := store.encode(payload)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, _, err := store.page(t.Context(), invalid, hash, "config", 1, nil); !errors.Is(err, errSearchCursorInvalid) {
			t.Fatalf("signed invalid position: %v", err)
		}
		create()
		if _, _, _, _, err := store.page(t.Context(), first, hash, "config", 1, nil); !errors.Is(err, errSearchCursorStale) {
			t.Fatalf("invalid cursor changed eviction order: %v", err)
		}
		if _, _, _, _, err := store.page(t.Context(), second, hash, "config", 1, nil); err != nil {
			t.Fatalf("second session should remain available: %v", err)
		}
	})

	t.Run("RefusedPageDoesNotPromoteSession", func(t *testing.T) {
		store, _ := newStore(2, 10, 1<<20)
		hash := sha256.Sum256([]byte("request"))
		create := func() []byte {
			t.Helper()
			cursor, admitted, err := store.create(hash, "config", hits(4), false, 1)
			if err != nil || !admitted {
				t.Fatalf("create: admitted=%t, err=%v", admitted, err)
			}
			return cursor
		}
		first, second := create(), create()
		refused := errors.New("response credit exhausted")
		reserve := func(bytes uint64) error {
			if bytes <= uint64(testSearchHits.Bytes(hits(4)[1])) {
				t.Fatal("page did not include clone scratch")
			}
			return refused
		}
		page, next, _, _, err := store.page(t.Context(), first, hash, "config", 1, reserve)
		if err != refused || page != nil || next != nil {
			t.Fatalf("refused page: hits=%v, cursor=%d, err=%v", page, len(next), err)
		}
		create()
		if _, _, _, _, err := store.page(t.Context(), first, hash, "config", 1, nil); !errors.Is(err, errSearchCursorStale) {
			t.Fatalf("refusal changed the stored session's eviction priority: %v", err)
		}
		if _, _, _, _, err := store.page(t.Context(), second, hash, "config", 1, nil); err != nil {
			t.Fatalf("another session was evicted by the refused page: %v", err)
		}
	})

	t.Run("SaturatedPageDoesNotBorrowHits", func(t *testing.T) {
		store, _ := newStore(1, 10, 1<<20)
		hash := sha256.Sum256([]byte("request"))
		cursor, admitted, err := store.create(hash, "config", hits(3), false, 1)
		if err != nil || !admitted {
			t.Fatalf("create: admitted=%t err=%v", admitted, err)
		}
		store.workspace.pageCloneMu.Lock()
		page, next, _, _, err := store.page(t.Context(), cursor, hash, "config", 1, func(uint64) error {
			t.Error("a refused clone tried to reserve its page")
			return nil
		})
		store.workspace.pageCloneMu.Unlock()
		if page != nil || next != nil || searchTestFailureKind(err) != AdmissionSaturated {
			t.Fatalf("saturated page = %v, %v, %v", page, next, err)
		}
		if _, _, _, _, err := store.page(t.Context(), cursor, hash, "config", 1, nil); err != nil {
			t.Fatalf("the accepted cursor must remain usable after refusal: %v", err)
		}
	})

	t.Run("PageMustStillBeLiveAtCapture", func(t *testing.T) {
		store, now := newStore(1, 10, 1<<20)
		hash := sha256.Sum256([]byte("request"))
		cursor, admitted, err := store.create(hash, "config", hits(3), false, 1)
		if err != nil || !admitted {
			t.Fatalf("create: admitted=%t err=%v", admitted, err)
		}
		calls := 0
		store.now = func() time.Time {
			calls++
			if calls == 1 {
				return *now
			}
			return now.Add(store.ttl)
		}
		page, next, _, _, err := store.page(t.Context(), cursor, hash, "config", 1, nil)
		if page != nil || next != nil || !errors.Is(err, errSearchCursorStale) {
			t.Fatalf("expired at capture = %v, %v, %v", page, next, err)
		}
	})

	t.Run("CanceledCloneReleasesSlot", func(t *testing.T) {
		store, _ := newStore(1, 10, 1<<20)
		hash := sha256.Sum256([]byte("request"))
		cursor, admitted, err := store.create(hash, "config", hits(3), false, 1)
		if err != nil || !admitted {
			t.Fatalf("create: admitted=%t err=%v", admitted, err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		page, next, _, _, err := store.page(ctx, cursor, hash, "config", 1, func(uint64) error {
			cancel()
			return nil
		})
		if page != nil || next != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled page = %v, %v, %v", page, next, err)
		}
		if _, _, _, _, err := store.page(t.Context(), cursor, hash, "config", 1, nil); err != nil {
			t.Fatalf("clone slot did not release after cancellation: %v", err)
		}
	})

	t.Run("OversizedSnapshotIsNotAdmitted", func(t *testing.T) {
		store, _ := newStore(4, 10, 1)
		hash := sha256.Sum256([]byte("request"))
		input := hits(3)
		allocs := testing.AllocsPerRun(10, func() {
			cursor, admitted, err := store.create(hash, "config", input, true, 1)
			if err != nil || admitted || len(cursor) != 0 {
				t.Fatalf("create oversized = cursor:%d admitted:%t err:%v", len(cursor), admitted, err)
			}
		})
		if allocs != 0 {
			t.Fatalf("rejected session allocated %g times", allocs)
		}
	})

	t.Run("ReservesAggregateBytesBeforeSessionPublication", func(t *testing.T) {
		input := hits(3)
		var size int64
		for _, hit := range input {
			size += int64(proto.Size(hit)) + 24
		}
		store, _ := newStore(4, 10, size)
		if !store.reserveSessionPublication(size) {
			t.Fatal("could not reserve one exact-size session publication")
		}
		allocations := testing.AllocsPerRun(10, func() {
			cursor, admitted, err := store.create([32]byte{}, "config", input, false, 1)
			if err != nil || admitted || len(cursor) != 0 {
				t.Fatalf("create while publication bytes occupied: admitted=%t, err=%v", admitted, err)
			}
		})
		if allocations != 0 || store.sessions.Stats().Entries != 0 {
			t.Fatalf("rejected create retained work or allocated: %.0f", allocations)
		}
		store.releaseSessionPublication(size)
		if _, admitted, err := store.create([32]byte{}, "config", input, false, 1); err != nil || !admitted || store.workspace.publishingBytes != 0 {
			t.Fatalf("create after release: admitted=%t, reserved=%d, err=%v", admitted, store.workspace.publishingBytes, err)
		}
	})

	t.Run("CountsOnlyRetainedHitsAndBytes", func(t *testing.T) {
		input := hits(2)
		input = []*pb.SearchHit{input[0], nil, input[1]}
		size := int64(proto.Size(input[0]) + proto.Size(input[2]) + 2*24)
		for _, tc := range []struct {
			maxHits  int
			maxBytes int64
			admitted bool
		}{
			{2, size, true},
			{1, size, false},
			{2, size - 1, false},
		} {
			store, _ := newStore(1, tc.maxHits, tc.maxBytes)
			cursor, admitted, err := store.create([32]byte{}, "config", input, false, 1)
			if err != nil || admitted != tc.admitted || (len(cursor) > 0) != tc.admitted {
				t.Fatalf("limits (%d, %d): cursor:%d admitted:%t err:%v", tc.maxHits, tc.maxBytes, len(cursor), admitted, err)
			}
			if tc.admitted {
				page, _, _, _, err := store.page(t.Context(), cursor, [32]byte{}, "config", 1, nil)
				if bytes := store.sessions.Stats().Bytes; err != nil || len(page) != 1 || page[0].Key != "b" || bytes != uint64(size) {
					t.Fatalf("retained page = %v, bytes = %d, error = %v", page, bytes, err)
				}
			}
		}
	})
}

func TestConcurrentSearchPagesSurviveEviction(t *testing.T) {
	store := newTestSearchSessionStore(Limits{CursorTTL: time.Minute, MaxSessions: 1, MaxSessionHits: 8, MaxSessionBytes: 1 << 20}, &searchSessionWorkspace{})
	store.now = func() time.Time { return time.Unix(1000, 0) }
	hash := sha256.Sum256([]byte("paged query"))
	input := make([]*pb.SearchHit, 5)
	for i := range input {
		input[i] = &pb.SearchHit{Vertex: &pb.Vertex{Value: &pb.Vertex_Bytes{Bytes: []byte{byte(i)}}}}
	}
	cursor, ok, err := store.create(hash, "config", input, true, 1)
	if err != nil || !ok {
		t.Fatalf("create: admitted=%t err=%v", ok, err)
	}
	const readers = 8
	var pages [readers][]*pb.SearchHit
	var ready, done sync.WaitGroup
	ready.Add(readers)
	raceEviction := make(chan struct{})
	for i := range readers {
		done.Go(func() {
			page, next, truncated, limited, err := store.page(t.Context(), cursor, hash, "config", 2, nil)
			for searchTestFailureKind(err) == AdmissionSaturated && t.Context().Err() == nil {
				runtime.Gosched()
				page, next, truncated, limited, err = store.page(t.Context(), cursor, hash, "config", 2, nil)
			}
			pages[i] = page
			if err != nil || len(page) != 2 || len(next) == 0 || !truncated || !limited {
				t.Errorf("admitted page: hits=%d next=%d flags=%t/%t err=%v", len(page), len(next), truncated, limited, err)
				ready.Done()
				return
			}
			// Each response owns the nested bytes even while peers clone the same page.
			page[0].Vertex.GetBytes()[0] = byte(10 + i)
			ready.Done()
			<-raceEviction
			tail, next, truncated, limited, err := store.page(t.Context(), next, hash, "config", 2, nil)
			switch {
			case errors.Is(err, errSearchCursorStale) || searchTestFailureKind(err) == AdmissionSaturated:
				if tail != nil || next != nil || truncated || limited {
					t.Errorf("refused page returned data or continuation flags")
				}
			case err != nil || len(tail) != 2 || len(next) != 0 || !truncated || !limited ||
				tail[0].Vertex.GetBytes()[0] != 3 || tail[1].Vertex.GetBytes()[0] != 4:
				t.Errorf("tail admitted before eviction: hits=%v next=%d flags=%t/%t err=%v", tail, len(next), truncated, limited, err)
			}
		})
	}
	ready.Wait()
	close(raceEviction)
	_, ok, err = store.create(hash, "config", input, false, 1)
	done.Wait()
	if err != nil || !ok {
		t.Fatalf("replacement: admitted=%t err=%v", ok, err)
	}
	for i, page := range pages {
		if len(page) != 2 || page[0].Vertex.GetBytes()[0] != byte(10+i) || page[1].Vertex.GetBytes()[0] != 2 {
			t.Fatalf("reader %d lost its own page after eviction: %v", i, page)
		}
	}
	if _, _, _, _, err := store.page(t.Context(), cursor, hash, "config", 2, nil); !errors.Is(err, errSearchCursorStale) {
		t.Fatalf("old cursor after replacement: %v", err)
	}
}

// One session at a time fits in the LRU. Pages already admitted can finish
// while the writer evicts their session and publishes its next signed cursor.
func BenchmarkSearchPageWithEviction(b *testing.B) {
	store := newTestSearchSessionStore(Limits{CursorTTL: time.Hour, MaxSessions: 1, MaxSessionHits: 64, MaxSessionBytes: 4 << 20}, &searchSessionWorkspace{})
	input := make([]*pb.SearchHit, 64)
	for i := range input {
		input[i] = &pb.SearchHit{Vertex: &pb.Vertex{Value: &pb.Vertex_Bytes{Bytes: make([]byte, 32<<10)}}}
	}
	hash := sha256.Sum256([]byte("paged query"))
	var current atomic.Pointer[[]byte]
	replace := func() {
		cursor, ok, err := store.create(hash, "config", input, false, 1)
		if err != nil || !ok {
			b.Fatalf("replacement: admitted=%t err=%v", ok, err)
		}
		current.Store(&cursor)
	}
	replace()
	const readers = 8
	var done sync.WaitGroup
	start := make(chan struct{})
	b.ReportAllocs()
	b.ResetTimer()
	for worker := range readers {
		done.Go(func() {
			<-start
			for i := worker; i < b.N; i += readers {
				for {
					hits, _, _, _, err := store.page(b.Context(), *current.Load(), hash, "config", 8, nil)
					if errors.Is(err, errSearchCursorStale) || searchTestFailureKind(err) == AdmissionSaturated {
						continue
					}
					if err != nil || len(hits) != 8 {
						b.Errorf("page: hits=%d err=%v", len(hits), err)
						return
					}
					break
				}
			}
		})
	}
	close(start)
	for i := 0; i < b.N; i += 16 {
		replace()
	}
	done.Wait()
}

func FuzzSearchCursorDecode(f *testing.F) {
	store := newTestSearchSessionStore(Limits{
		CursorTTL:       time.Minute,
		MaxSessions:     2,
		MaxSessionHits:  10,
		MaxSessionBytes: 1 << 20,
	}, &searchSessionWorkspace{})
	f.Add([]byte("not-a-cursor"))
	f.Fuzz(func(t *testing.T, cursor []byte) {
		_, _ = store.decode(cursor)
	})
}

func TestSearchSessionPolicyRetirementSharesPublicationBudget(t *testing.T) {
	hits := []*pb.SearchHit{{Key: "first"}, {Key: "second"}}
	sessionBytes := int64(proto.Size(hits[0])+proto.Size(hits[1])) + 48
	limits := Limits{MaxSessions: 2, MaxSessionHits: 2, MaxSessionBytes: sessionBytes, CursorTTL: time.Minute}
	workspace := &searchSessionWorkspace{}
	old := newTestSearchSessionStore(limits, workspace)
	next := newTestSearchSessionStore(limits, workspace)
	hash := [32]byte{1}
	oldCursor, admitted, err := old.create(hash, "old", hits, false, 1)
	if err != nil || !admitted {
		t.Fatalf("create old session: admitted=%t, err=%v", admitted, err)
	}

	t.Run("in-flight publication", func(t *testing.T) {
		publicationReserved, releasePublication := make(chan struct{}), make(chan struct{})
		now := time.Now()
		old.now = func() time.Time {
			close(publicationReserved)
			<-releasePublication
			return now
		}
		type outcome struct {
			admitted bool
			err      error
		}
		oldFinished := make(chan outcome, 1)
		go func() {
			_, admitted, err := old.create(hash, "old", hits, false, 1)
			oldFinished <- outcome{admitted, err}
		}()
		<-publicationReserved
		old.retire()
		if old.sessions != nil {
			t.Error("retired engine still owns its sessions")
		}
		if _, admitted, err := next.create(hash, "next", hits, false, 1); err != nil || admitted {
			t.Errorf("old publication was excluded from the new engine budget: admitted=%t, err=%v", admitted, err)
		}
		close(releasePublication)
		if result := <-oldFinished; result.err != nil || result.admitted {
			t.Fatalf("retired in-flight publication published: %+v", result)
		}
		old.now = time.Now
		if _, _, _, _, err := old.page(t.Context(), oldCursor, hash, "old", 1, nil); !errors.Is(err, errSearchCursorStale) {
			t.Fatalf("retired cursor = %v", err)
		}
		if _, admitted, err := next.create(hash, "next", hits, false, 1); err != nil || !admitted {
			t.Fatalf("create after old publication completed: admitted=%t, err=%v", admitted, err)
		}
	})
}
