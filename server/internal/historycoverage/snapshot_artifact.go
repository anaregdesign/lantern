package historycoverage

import (
	"crypto/sha256"
	"hash"
)

// NewSnapshotArtifactDigest hashes the exact canonical authored Snapshot
// artifact, including its native witness and every frame prefix.
func NewSnapshotArtifactDigest() hash.Hash {
	digest := sha256.New()
	_, _ = digest.Write([]byte("lantern/d4/snapshot-artifact/v1\x00"))
	return digest
}

// NewReceiptHandoffRowsDigest hashes the same ordered canonical length prefix
// and bytes of each frame as the artifact digest, without its outer header.
func NewReceiptHandoffRowsDigest() hash.Hash {
	digest := sha256.New()
	_, _ = digest.Write([]byte("lantern/d4/receipt-handoff-candidate/v1\x00"))
	return digest
}
