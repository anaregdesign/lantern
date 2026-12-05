package rowcodec

import (
	"context"
	"errors"
	"math"

	"github.com/anaregdesign/tarp"
)

func Read[T any](snap *tarp.Snapshot, key []byte, decode func([]byte) (T, error)) (T, bool, error) {
	return ReadCharged(context.Background(), snap, key, decode, nil)
}

func ReadCharged[T any](ctx context.Context, snap *tarp.Snapshot, key []byte, decode func([]byte) (T, error), charge func(int) error) (T, bool, error) {
	var zero T
	var value []byte
	var err error
	if charge == nil {
		value, err = snap.GetContext(ctx, key)
	} else {
		var chargeErr error
		value, err = snap.GetContextWithAdmission(ctx, key, func(valueBytes int64) error {
			if valueBytes > int64(math.MaxInt-len(key)) {
				chargeErr = errors.New("graphstore: encoded row exceeds the read charge range")
			} else {
				chargeErr = charge(len(key) + int(valueBytes))
			}
			return chargeErr
		})
		// Only the index can report an absent row. Preserve a refusal even
		// when the supplied charge error happens to wrap ErrNotFound.
		if chargeErr != nil {
			return zero, false, chargeErr
		}
		if errors.Is(err, tarp.ErrNotFound) {
			return zero, false, charge(len(key))
		}
	}
	if errors.Is(err, tarp.ErrNotFound) {
		return zero, false, nil
	}
	if err != nil {
		return zero, false, err
	}
	result, err := decode(value)
	if err != nil {
		return zero, false, err
	}
	return result, true, nil
}
