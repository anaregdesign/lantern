package mutationlog

import (
	"errors"
	"testing"
	"testing/synctest"
)

func TestRetainedFollowerCoalescesWithoutQueuingOrPinning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &liveTicketTestStore{}
		log := New(Options{Capacity: 4, SubscriberBuffer: 1, Retained: store})
		defer log.Close()
		follower, first, tip, err := log.FollowRetained()
		if err != nil || first != 1 || tip != 0 {
			t.Fatalf("fresh follower = %d/%d, %v", first, tip, err)
		}
		defer follower.Close()
		for i := range 6 {
			if _, err := log.Append("original payload", ts(int64(i+1))); err != nil {
				t.Fatal(err)
			}
		}
		synctest.Wait()
		if follower.Err() != nil || len(follower.Wake()) != 1 || store.pins.Load() != 0 {
			t.Fatalf("covered burst retained notifications %d or pinned %d: %v", len(follower.Wake()), store.pins.Load(), follower.Err())
		}
		var refs [4]Entry
		if _, err := follower.CopyReferences(2, refs[:]); !errors.Is(err, ErrSubscriptionLost) {
			t.Fatalf("overwritten position = %v", err)
		}
		if count, err := follower.CopyReferences(3, refs[:]); count != 4 || err != nil {
			t.Fatalf("wrapped ring page = %d, %v", count, err)
		}
		for i, ref := range refs {
			if ref.Seq != uint64(i+3) || ref.Op != ref.Seq {
				t.Fatalf("retained reference %d = %+v", i, ref)
			}
		}
		if count, err := follower.CopyReferences(7, refs[:]); count != 0 || err != nil {
			t.Fatalf("no new append should wait: %d, %v", count, err)
		}
		if _, err := log.CommitBoundaryWithPostRingPublication("snapshot", ts(7), nil); err != nil {
			t.Fatal(err)
		}
		if _, err := follower.CopyReferences(7, refs[:]); !errors.Is(err, ErrGapped) {
			t.Fatalf("old generation follower = %v", err)
		}
		<-follower.Done()
	})
}
