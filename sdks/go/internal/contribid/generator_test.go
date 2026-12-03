package contribid

import (
	"bytes"
	"encoding/binary"
	"testing"
)

// TestContribIDGoldenVectors pins the 24-byte wire layout byte-for-byte:
// [0:16] client nonce/origin ‖ [16:24] big-endian uint64 (seq<<16)|idx. The
// SAME literals live in sdks/node/test/contrib.test.ts and
// server/service/apply_test.go (#922) — if this test needs editing, those two
// must change in the same commit or cross-SDK idempotency dedup interop breaks.
// Fixed expectations catch any changes to the byte layout.
func TestContribIDGoldenVectors(t *testing.T) {
	nonce := [16]byte{0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f}
	want := func(low8 ...byte) []byte { return append(append([]byte(nil), nonce[:]...), low8...) }

	gen := &Generator{nonce: nonce} // zero-valued callSeq: the first next call uses seq=1

	ids := gen.Next(2)
	if got := want(0x00, 0x00, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00); !bytes.Equal(ids[0], got) {
		t.Fatalf("V1 (seq=1, idx=0):\n  got  %x\n  want %x", ids[0], got)
	}
	if got := want(0x00, 0x00, 0x00, 0x00, 0x00, 0x01, 0x00, 0x01); !bytes.Equal(ids[1], got) {
		t.Fatalf("V2 (seq=1, idx=1):\n  got  %x\n  want %x", ids[1], got)
	}

	gen.callSeq.Store(0xABCC) // next call → seq=0xABCD
	ids = gen.Next(1 << 16)
	if got := want(0x00, 0x00, 0x00, 0x00, 0xab, 0xcd, 0xff, 0xff); !bytes.Equal(ids[0xFFFF], got) {
		t.Fatalf("V3 (seq=0xABCD, idx=0xFFFF):\n  got  %x\n  want %x", ids[0xFFFF], got)
	}
}

// TestContribIDGenNext pins Generator.Next's block-advancing contract
// (#916): a single call that spans more than 65536 ids must keep every id
// unique by rolling the packed seq once per 65536-id block (the low 16 bits
// alias otherwise), and it must reserve ceil(n/65536) sequence numbers
// atomically so a following call never reuses a seq the big call already
// handed out.
func TestContribIDGenNext(t *testing.T) {
	t.Run("nil for non-positive n", func(t *testing.T) {
		g := &Generator{}
		if g.Next(0) != nil || g.Next(-1) != nil {
			t.Fatal("next(<=0) must return nil")
		}
	})

	t.Run("ids unique across a 65536 block boundary", func(t *testing.T) {
		g := &Generator{}
		const n = (1 << 16) + 5 // spans two blocks
		ids := g.Next(n)
		if len(ids) != n {
			t.Fatalf("want %d ids, got %d", n, len(ids))
		}
		seen := make(map[string]struct{}, n)
		for i, id := range ids {
			if _, dup := seen[string(id)]; dup {
				t.Fatalf("id %d duplicates an earlier id: %x", i, id)
			}
			seen[string(id)] = struct{}{}
		}
		// idx wraps at the block boundary; seq bumps by exactly one there.
		seqFirst, idxFirst := decodeContribID(t, ids[0])
		seqWrap, idxWrap := decodeContribID(t, ids[1<<16])
		if idxFirst != 0 || idxWrap != 0 {
			t.Fatalf("idx at block starts want 0,0 got %d,%d", idxFirst, idxWrap)
		}
		if seqWrap != seqFirst+1 {
			t.Fatalf("seq must bump by 1 at the block boundary: %d then %d", seqFirst, seqWrap)
		}
	})

	t.Run("reserves ceil(n/65536) seqs atomically", func(t *testing.T) {
		g := &Generator{}
		g.Next((1 << 16) + 1) // two blocks: reserves seq 1 and 2
		next := g.Next(1)     // must land on seq 3, not 2
		seq, _ := decodeContribID(t, next[0])
		if seq != 3 {
			t.Fatalf("next call after a 2-block mint must use seq 3, got %d", seq)
		}
	})
}

// decodeContribID splits a 24-byte ContribID into its packed (seq, idx)
// suffix, mirroring Next' big-endian (seq<<16)|idx layout.
func decodeContribID(t *testing.T, id []byte) (seq uint64, idx uint16) {
	t.Helper()
	if len(id) != 24 {
		t.Fatalf("contrib_id must be 24 bytes, got %d", len(id))
	}
	packed := binary.BigEndian.Uint64(id[16:])
	return packed >> 16, uint16(packed & 0xffff)
}
