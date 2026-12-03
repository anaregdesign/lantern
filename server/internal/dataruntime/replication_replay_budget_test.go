package dataruntime

import (
	"errors"
	"math"
	"testing"
	"unsafe"

	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
)

func TestNativeLiveQueueBudgetsKeepTheSignedMembershipEnvelope(t *testing.T) {
	const buffer = 3
	bytes, err := mutationlog.LiveQueueBytes(buffer)
	if err != nil {
		t.Fatal(err)
	}
	public, peer, err := newNativeLiveQueueBudgets(buffer)
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range []struct {
		budget *mutationlog.LiveQueueBudget
		count  int
	}{{public, 8}, {peer, 2 * (peerauth.MaxMembers - 1)}} {
		for range role.count {
			release, err := role.budget.Reserve(bytes)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(release)
		}
		if _, err := role.budget.Reserve(bytes); !errors.Is(err, mutationlog.ErrLiveQueueBudgetExceeded) {
			t.Fatalf("the configured envelope of %d simultaneous queues was exceeded: %v", role.count, err)
		}
	}
	const largestPhysicalQueue = math.MaxInt/int(unsafe.Sizeof(mutationlog.Entry{})) - 1
	if _, err := mutationlog.LiveQueueBytes(largestPhysicalQueue); err != nil {
		t.Fatalf("test did not isolate aggregate overflow: %v", err)
	}
	if _, _, err := newNativeLiveQueueBudgets(largestPhysicalQueue); err == nil {
		t.Fatal("aggregate queue budget arithmetic overflow was accepted")
	}
}
