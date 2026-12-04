package mutationreceipt

import (
	"crypto/sha256"
	"testing"
)

func TestIntentDigestDomainAndCanonicalBytes(t *testing.T) {
	canonical := []byte{0, 0, 0, 3, 'P', 'u', 't', 0, 0, 0, 1, 'x'}
	h := sha256.Sum256(append([]byte("lantern-receipt-intent-v1\x00"), canonical...))
	if got := IntentDigest(canonical); got != h {
		t.Fatalf("digest = %x, want %x", got, h)
	}
	stream := NewIntentHasher()
	for _, chunk := range [][]byte{canonical[:3], nil, canonical[3:8], canonical[8:]} {
		if n, err := stream.Write(chunk); err != nil || n != len(chunk) {
			t.Fatalf("stream write = %d, %v, want %d bytes", n, err, len(chunk))
		}
	}
	if got := [sha256.Size]byte(stream.Sum(nil)); got != h {
		t.Fatalf("streamed digest = %x, want %x", got, h)
	}
	if IntentDigest(canonical) == sha256.Sum256(canonical) {
		t.Fatal("domain separation missing")
	}
	changed := append([]byte(nil), canonical...)
	changed[len(changed)-1] = 'y'
	if IntentDigest(changed) == h {
		t.Fatal("distinct canonical semantic fields had the same digest")
	}
}
