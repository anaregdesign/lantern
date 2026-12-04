package mutationlog

import (
	"errors"
	"math"
	"testing"
	"unsafe"
)

func TestLiveQueueByteChargeIncludesTheHandoffAndChecksOverflow(t *testing.T) {
	const slot = uint64(unsafe.Sizeof(Entry{}))
	for _, depth := range []int{0, 2, (Options{}).EffectiveSubscriberBuffer()} {
		bytes, err := LiveQueueBytes(depth)
		if err != nil || bytes != slot*(uint64(depth)+1) {
			t.Fatalf("%d buffered positions plus handoff = %d, %v", depth, bytes, err)
		}
	}
	for _, depth := range []int{-1, int(uint64(math.MaxInt) / slot), math.MaxInt} {
		if bytes, err := LiveQueueBytes(depth); err == nil || bytes != 0 {
			t.Fatalf("invalid depth %d = %d, %v", depth, bytes, err)
		}
	}
}

func TestLiveQueueBudgetRefundsOneOwnerExactlyOnce(t *testing.T) {
	budget := NewLiveQueueBudget(48)
	if _, err := budget.Reserve(49); !errors.Is(err, ErrLiveQueueBudgetExceeded) {
		t.Fatal(err)
	}
	release, err := budget.Reserve(48)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := budget.Reserve(1); !errors.Is(err, ErrLiveQueueBudgetExceeded) {
		t.Fatal(err)
	}
	release()
	release()
	if budget.remaining.Load() != 48 {
		t.Fatalf("double release changed the byte limit: %d", budget.remaining.Load())
	}
}
