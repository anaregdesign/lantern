// Package rowcodec owns the physical GraphStore row format.
package rowcodec

import (
	"errors"
	"math"
	"math/bits"
)

var ErrInvalidRow = errors.New("graphstore: invalid graph row")

// newRowBuffer reserves room for fixed framing and length-derived payloads.
func newRowBuffer(framing int, lengths ...int) ([]byte, error) {
	capacity := uint(framing)
	for _, length := range lengths {
		next, carry := bits.Add(capacity, uint(length), 0)
		if carry != 0 || next > math.MaxInt {
			return nil, ErrInvalidRow
		}
		capacity = next
	}
	return make([]byte, 0, int(capacity)), nil
}
