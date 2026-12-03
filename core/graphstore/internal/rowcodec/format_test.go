package rowcodec

import (
	"errors"
	"math"
	"testing"
)

func TestNewRowBuffer(t *testing.T) {
	buf, err := newRowBuffer(12, 8, 5)
	if err != nil || len(buf) != 0 || cap(buf) != 25 {
		t.Fatalf("row buffer = %d/%d, %v", len(buf), cap(buf), err)
	}
	for _, lengths := range [][]int{{math.MaxInt}, {math.MaxInt - 12, 1}} {
		if _, err := newRowBuffer(12, lengths...); !errors.Is(err, ErrInvalidRow) {
			t.Fatalf("oversized row buffer = %v", err)
		}
	}
}
