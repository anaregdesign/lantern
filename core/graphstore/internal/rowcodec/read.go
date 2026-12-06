package rowcodec

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"math"

	"github.com/anaregdesign/tarp"
)

// ReadSized checks the indexed width before Tarp allocates the value. A
// caller's refusal still takes precedence over decoding an invalid row.
func ReadSized[T any](ctx context.Context, snap *tarp.Snapshot, key []byte, decode func([]byte) (T, error), charge func(int) error, checkSize func(int64) error) (T, bool, error) {
	var zero T
	var admissionErr error
	value, err := snap.GetContextWithAdmission(ctx, key, func(valueBytes int64) error {
		if charge != nil {
			if valueBytes > int64(math.MaxInt-len(key)) {
				admissionErr = errors.New("graphstore: encoded row exceeds the read charge range")
			} else {
				admissionErr = charge(len(key) + int(valueBytes))
			}
		}
		if admissionErr == nil {
			admissionErr = checkSize(valueBytes)
		}
		return admissionErr
	})
	// Only the index can report an absent row. Preserve a callback
	// refusal even when the supplied error wraps ErrNotFound.
	if admissionErr != nil {
		return zero, false, admissionErr
	}
	if errors.Is(err, tarp.ErrNotFound) {
		if charge != nil {
			return zero, false, charge(len(key))
		}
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

// ScanSized verifies the captured DATA without loading wrong-width values.
func ScanSized(ctx context.Context, snap *tarp.Snapshot, keys iter.Seq2[[]byte, error], checkSize func(int64) error) iter.Seq2[tarp.Entry, error] {
	return func(yield func(tarp.Entry, error) bool) {
		for key, err := range keys {
			if err != nil {
				yield(tarp.Entry{}, err)
				return
			}
			value, err := snap.GetDataWithAdmission(ctx, key, checkSize)
			if !yield(tarp.Entry{Key: key, Value: value}, err) || err != nil {
				return
			}
		}
	}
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
