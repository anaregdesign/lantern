// Package nativetime reads host monotonic counters and their boot identity.
package nativetime

import (
	"errors"
	"math"
)

// ErrUnusable identifies a refused native observation.
var ErrUnusable = errors.New("unusable current-authority time measurement")

// Sample records a monotonic observation bound to one boot and sampler epoch.
type Sample struct {
	Boot    [32]byte
	Process [16]byte
	Nanos   uint64
}

func checkedNanos(sec, nsec int64) (uint64, bool) {
	if sec < 0 || nsec < 0 || nsec >= 1_000_000_000 || uint64(sec) > (math.MaxUint64-uint64(nsec))/1_000_000_000 {
		return 0, false
	}
	return uint64(sec)*1_000_000_000 + uint64(nsec), true
}
