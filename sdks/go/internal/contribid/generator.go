// Package contribid generates IDs for the Go SDK's automatic Add idempotency.
package contribid

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"sync/atomic"
)

// Size is the wire width of a contribution ID.
const Size = 24

// Generator mints the 24-byte per-edge idempotency keys the additive
// write surface stamps onto contributions when WithIdempotentAdds is set
// (#588). A per-generator random nonce namespaces the keys; callSeq is a
// monotonic sequence. The first 16 bytes hold the nonce and the final eight
// bytes hold (seq<<16)|idx in big-endian order.
//
// Each SDK client owns one generator and reserves IDs before chunking a
// logical Add. All chunks use the IDs from that reservation.
type Generator struct {
	nonce   [16]byte
	callSeq atomic.Uint64
}

// New returns a generator seeded with a fresh random nonce.
func New() (*Generator, error) {
	g := &Generator{}
	if _, err := rand.Read(g.nonce[:]); err != nil {
		return nil, fmt.Errorf("client: could not seed idempotency nonce: %w", err)
	}
	return g, nil
}

// Next returns n contiguous 24-byte contrib ids, or nil for n <= 0. It
// reserves ceil(n/65536) sequence numbers atomically and advances the packed
// seq every 65536 ids, so the low-16-bit idx field never aliases even when a
// single logical call spans more than 65536 edges (the failover batch path
// mints once for the whole request before it is chunked). Within
// one 65536-block the ids share a seq and differ only in idx.
func (g *Generator) Next(n int) [][]byte {
	if n <= 0 {
		return nil
	}
	const block = 1 << 16
	blocks := uint64((n + block - 1) / block) // ceil(n / 65536)
	last := g.callSeq.Add(blocks)
	base := last - blocks + 1
	ids := make([][]byte, n)
	for i := 0; i < n; i++ {
		id := make([]byte, Size)
		copy(id[:16], g.nonce[:])
		seq := base + uint64(i/block)
		binary.BigEndian.PutUint64(id[16:], (seq<<16)|uint64(uint16(i)))
		ids[i] = id
	}
	return ids
}
