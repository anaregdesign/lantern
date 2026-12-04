package mutationreceipt

import (
	"crypto/sha256"
	"hash"
)

const intentDomain = "lantern-receipt-intent-v1\x00"

// NewIntentHasher starts a SHA-256 hash with the receipt intent domain for
// encoders that stream canonical bytes. Start a new hash for each intent.
func NewIntentHasher() hash.Hash {
	h := sha256.New()
	_, _ = h.Write([]byte(intentDomain))
	return h
}

// IntentDigest hashes an already validated, length-delimited canonical
// semantic intent. Protobuf serialization is not canonical intent: callers
// must encode operation kind, exact identity, values/number bits, expiration,
// condition, contribution ID, and other semantic fields themselves.
func IntentDigest(canonical []byte) [sha256.Size]byte {
	h := NewIntentHasher()
	_, _ = h.Write(canonical)
	var digest [sha256.Size]byte
	h.Sum(digest[:0])
	return digest
}
