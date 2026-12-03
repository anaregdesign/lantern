package mutationlog

import (
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"unsafe"
)

// ErrLiveQueueBudgetExceeded means the live queue could not be admitted. It
// carries no evidence of a gap in retained history.
var ErrLiveQueueBudgetExceeded = errors.New("mutationlog: live queue capacity exhausted")

// LiveQueueAdmission reserves physical Entry slots before a subscription is
// created. A successful caller supplies a release to the subscription owner.
// Admission runs under the Log mutex and must not call back into the Log.
type LiveQueueAdmission func(bytes uint64) (release func(), err error)

// LiveQueueBytes prices the buffered positions and one delivery handoff.
// The subscription does not own the decoded operation or network frame.
func LiveQueueBytes(subscriberBuffer int) (uint64, error) {
	const entryBytes = uint64(unsafe.Sizeof(Entry{}))
	if subscriberBuffer < 0 || uint64(subscriberBuffer) >= uint64(math.MaxInt)/entryBytes {
		return 0, errors.New("mutationlog: live queue slots exceed addressable bytes")
	}
	return (uint64(subscriberBuffer) + 1) * entryBytes, nil
}

// LiveQueueBudget owns a byte limit independent of retained replay windows.
// Its zero value refuses admission. Do not copy it after first use.
type LiveQueueBudget struct {
	remaining atomic.Uint64
}

func NewLiveQueueBudget(bytes uint64) *LiveQueueBudget {
	b := &LiveQueueBudget{}
	b.remaining.Store(bytes)
	return b
}

func (b *LiveQueueBudget) Reserve(bytes uint64) (func(), error) {
	if bytes == 0 {
		return nil, ErrLiveQueueBudgetExceeded
	}
	for remaining := b.remaining.Load(); bytes <= remaining; remaining = b.remaining.Load() {
		if b.remaining.CompareAndSwap(remaining, remaining-bytes) {
			return sync.OnceFunc(func() { b.remaining.Add(bytes) }), nil
		}
	}
	return nil, ErrLiveQueueBudgetExceeded
}

func (l *Log) reserveLiveQueue(admit LiveQueueAdmission) (func(), error) {
	if admit == nil {
		return nil, nil
	}
	bytes, err := LiveQueueBytes(l.subBuf)
	if err != nil {
		return nil, err
	}
	release, err := admit(bytes)
	if err == nil && release == nil {
		return nil, errors.New("mutationlog: live queue admission has no release")
	}
	return release, err
}
