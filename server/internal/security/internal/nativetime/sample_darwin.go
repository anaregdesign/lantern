package nativetime

import (
	"crypto/rand"
	"crypto/sha256"
	"sync"

	"golang.org/x/sys/unix"
)

// NewSampler reads Darwin's native monotonic clock and boot session.
// CLOCK_MONOTONIC_RAW uses mach_continuous_time and includes sleep.
// That API property is not a rate bound or a resume-health certification.
func NewSampler() (func() (Sample, error), error) {
	boot, err := unix.Sysctl("kern.bootsessionuuid")
	if err != nil || boot == "" {
		return nil, ErrUnusable
	}
	var process [16]byte
	if _, err := rand.Read(process[:]); err != nil {
		return nil, err
	}
	if process == [16]byte{} {
		return nil, ErrUnusable
	}
	bootID := sha256.Sum256([]byte(boot))
	var mu sync.Mutex
	var previous uint64
	failed := false
	return func() (Sample, error) {
		mu.Lock()
		defer mu.Unlock()
		if failed {
			return Sample{}, ErrUnusable
		}
		currentBoot, err := unix.Sysctl("kern.bootsessionuuid")
		if err != nil || currentBoot != boot {
			failed = true
			return Sample{}, ErrUnusable
		}
		var now unix.Timespec
		if err := unix.ClockGettime(unix.CLOCK_MONOTONIC_RAW, &now); err != nil {
			failed = true
			return Sample{}, err
		}
		n, valid := checkedNanos(now.Sec, now.Nsec)
		if !valid {
			failed = true
			return Sample{}, ErrUnusable
		}
		if n < previous {
			failed = true
			return Sample{}, ErrUnusable
		}
		previous = n
		return Sample{bootID, process, n}, nil
	}, nil
}
