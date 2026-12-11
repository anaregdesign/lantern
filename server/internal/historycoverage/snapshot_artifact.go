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
