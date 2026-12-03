package mutationlog

import (
	"errors"
	"reflect"
)

// ErrWALObservationMismatch means the observer supplied a WAL other than the
// exact pointer already installed in this Log.
var ErrWALObservationMismatch = errors.New("mutationlog: WAL observer does not own this Log's writer")

// ObserveWAL lends the confirmed local frontier while the Log read lock
// excludes publication. The observer must already own the expected
// pointer-backed WAL and may acquire its lock to check its durable frontier.
// The callback must not reenter the Log or mutate the WAL.
func (l *Log) ObserveWAL(expected WAL, observe func(seq uint64) error) error {
	ptr := reflect.ValueOf(expected)
	if l == nil || ptr.Kind() != reflect.Pointer || ptr.IsNil() || ptr.Type().Elem().Size() == 0 || observe == nil {
		return ErrWALObservationMismatch
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	switch {
	case l.closed:
		return ErrClosed
	case l.unusableErr != nil:
		return l.unusableErr
	case l.legacyWALUncertain:
		return ErrLegacyWALUncertain
	case l.wal != expected:
		return ErrWALObservationMismatch
	}
	return observe(l.lastSeq)
}
