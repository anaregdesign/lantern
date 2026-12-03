package graphcache

import "testing"

func TestContribID_IsZero(t *testing.T) {
	if !(ContribID{}).IsZero() {
		t.Errorf("zero value: IsZero=false, want true")
	}
	if (ContribID{0: 1}).IsZero() {
		t.Errorf("populated low byte: IsZero=true, want false")
	}
	if (ContribID{23: 1}).IsZero() {
		t.Errorf("populated high byte: IsZero=true, want false")
	}
}

func FuzzContribIDFromBytes(f *testing.F) {
	var full ContribID
	for i := range full {
		full[i] = byte(i + 1)
	}
	f.Add([]byte(nil))
	f.Add(make([]byte, 24)) // canonical length, all-zero -> zero sentinel
	f.Add(full[:])          // canonical length, non-zero
	f.Add([]byte{1, 2, 3})  // too short
	f.Add(make([]byte, 25)) // too long
	f.Fuzz(func(t *testing.T, b []byte) {
		var zero ContribID
		got := ContribIDFromBytes(b)
		if len(b) != len(zero) {
			if got != zero {
				t.Fatalf("non-canonical %d-byte input decoded to a non-zero ContribID", len(b))
			}
			return
		}
		// Canonical length: the bytes must be copied verbatim.
		if got != ContribID(b) {
			t.Fatalf("24-byte decode altered bytes: got %x, want %x", got, b)
		}
		// Non-zero ids must survive the encode→decode round-trip.
		if got != zero {
			if rt := ContribIDFromBytes(got[:]); rt != got {
				t.Fatalf("round-trip mismatch: %x -> %x", got, rt)
			}
		}
	})
}
