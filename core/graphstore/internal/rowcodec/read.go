package rowcodec

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/anaregdesign/tarp"
)

func Read[T any](snap *tarp.Snapshot, key []byte, decode func([]byte) (T, error)) (T, bool, error) {
	return ReadCharged(context.Background(), snap, key, decode, nil)
}

func ReadCharged[T any](ctx context.Context, snap *tarp.Snapshot, key []byte, decode func([]byte) (T, error), charge func(int) error) (T, bool, error) {
	return read(ctx, snap, key, decode, charge, nil)
}

// ReadSized checks the indexed width before Tarp allocates the value. A
// caller's refusal still takes precedence over decoding an invalid row.
func ReadSized[T any](ctx context.Context, snap *tarp.Snapshot, key []byte, decode func([]byte) (T, error), charge func(int) error, checkSize func(int64) error) (T, bool, error) {
	return read(ctx, snap, key, decode, charge, checkSize)
}

func RequireValueWidth(want int64, row string) func(int64) error {
	return func(width int64) error {
		if width != want {
			return fmt.Errorf("%w: invalid %s size", ErrInvalidRow, row)
		}
		return nil
	}
}

// ReadEmpty distinguishes an absent projection row from a malformed one
// without materializing any unexpected value.
func ReadEmpty(ctx context.Context, snap *tarp.Snapshot, key []byte, row string) (bool, error) {
	_, err := snap.GetContextWithAdmission(ctx, key, func(width int64) error {
		if width != 0 {
			return fmt.Errorf("%w: nonempty %s", ErrInvalidRow, row)
		}
		return nil
	})
	if errors.Is(err, tarp.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

func read[T any](ctx context.Context, snap *tarp.Snapshot, key []byte, decode func([]byte) (T, error), charge func(int) error, checkSize func(int64) error) (T, bool, error) {
	var zero T
	var value []byte
	var err error
	if charge == nil && checkSize == nil {
		value, err = snap.GetContext(ctx, key)
	} else {
		var admissionErr error
		value, err = snap.GetContextWithAdmission(ctx, key, func(valueBytes int64) error {
			if charge != nil {
				if valueBytes > int64(math.MaxInt-len(key)) {
					admissionErr = errors.New("graphstore: encoded row exceeds the read charge range")
				} else {
					admissionErr = charge(len(key) + int(valueBytes))
				}
			}
			if admissionErr == nil && checkSize != nil {
				admissionErr = checkSize(valueBytes)
			}
			return admissionErr
		})
		// Only the index can report an absent row. Preserve a callback
		// refusal even when the supplied error wraps ErrNotFound.
		if admissionErr != nil {
			return zero, false, admissionErr
		}
		if charge != nil && errors.Is(err, tarp.ErrNotFound) {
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
