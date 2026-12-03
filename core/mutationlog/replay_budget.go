package mutationlog

import (
	"errors"
	"math"
	"sync/atomic"
	"unsafe"
)

// ErrReplayBudgetExceeded means the retained suffix could not be admitted.
// Budget pressure does not indicate a gap in the retained history.
var ErrReplayBudgetExceeded = errors.New("mutationlog: retained replay capacity exhausted")

const replayEntrySlotBytes = uint64(unsafe.Sizeof(Entry{}))

// ReplayBudget accounts for copied replay Entry slots and their opaque
// references across all subscriptions that share it. The caller owns
// decoded frames, transport work and physical storage retention separately.
// The zero value has no replay capacity. Do not copy this type after use.
type ReplayBudget struct {
	remaining atomic.Uint64
	perEntry  uint64
}

// NewReplayBudget sets a shared byte limit. referenceBytes bounds the
// additional memory kept live by each Entry.Op while a replay owns it.
func NewReplayBudget(maxBytes, referenceBytes uint64) (*ReplayBudget, error) {
	if referenceBytes > math.MaxUint64-replayEntrySlotBytes {
		return nil, errors.New("mutationlog: replay reference size overflows byte accounting")
	}
	b := &ReplayBudget{perEntry: replayEntrySlotBytes + referenceBytes}
	b.remaining.Store(maxBytes)
	return b, nil
}

func (b *ReplayBudget) reserve(count int) (uint64, error) {
	if b == nil || count == 0 {
		return 0, nil
	}
	if b.perEntry == 0 || uint64(count) > math.MaxUint64/b.perEntry {
		return 0, ErrReplayBudgetExceeded
	}
	bytes := uint64(count) * b.perEntry
	for remaining := b.remaining.Load(); bytes <= remaining; remaining = b.remaining.Load() {
		if b.remaining.CompareAndSwap(remaining, remaining-bytes) {
			return bytes, nil
		}
	}
	return 0, ErrReplayBudgetExceeded
}
