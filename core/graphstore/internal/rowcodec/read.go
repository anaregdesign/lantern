package rowcodec

import (
	"errors"

	"github.com/anaregdesign/tarp"
)

func Read[T any](snap *tarp.Snapshot, key []byte, decode func([]byte) (T, error)) (T, bool, error) {
	return ReadCharged(snap, key, decode, nil)
}

func ReadCharged[T any](snap *tarp.Snapshot, key []byte, decode func([]byte) (T, error), charge func(int) error) (T, bool, error) {
	var zero T
	value, err := snap.Get(key)
	absent := errors.Is(err, tarp.ErrNotFound)
	if err != nil && !absent {
		return zero, false, err
	}
	if charge != nil {
		if chargeErr := charge(len(key) + len(value)); chargeErr != nil {
			return zero, false, chargeErr
		}
	}
	if absent {
		return zero, false, nil
	}
	result, err := decode(value)
	if err != nil {
		return zero, false, err
	}
	return result, true, nil
}
