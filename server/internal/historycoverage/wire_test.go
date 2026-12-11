package historycoverage

import (
	"bytes"
	"errors"
	"slices"
	"testing"
)

func TestSignedFenceCanonicalWire(t *testing.T) {
	fixture := makeCoverageFixture(t)
	fence := SignedFence{Transition: fixture.certificate.Transition(), Fence: fixture.certificate.Fences[0]}
	raw, err := fence.MarshalBinary()
	if err != nil || len(raw) != SignedFenceBytes {
		t.Fatalf("encoded fence size = %d/%v", len(raw), err)
	}
	decoded, err := ParseSignedFence(raw)
	if err != nil || decoded != fence {
		t.Fatalf("decoded fence = %+v/%v", decoded, err)
	}
	otherEpoch := slices.Clone(raw)
	otherEpoch[len(fenceMagic)+32+8+7] += 1
	corrupt := slices.Clone(raw)
	corrupt[len(raw)-1] ^= 1
	for _, invalid := range [][]byte{otherEpoch, corrupt, bytes.Repeat([]byte{0}, SignedFenceBytes), raw[:len(raw)-1], append(slices.Clone(raw), 0)} {
		if _, err := ParseSignedFence(invalid); !errors.Is(err, ErrInvalid) {
			t.Fatalf("accepted noncanonical fence or stale signature: %v", err)
		}
	}
}
