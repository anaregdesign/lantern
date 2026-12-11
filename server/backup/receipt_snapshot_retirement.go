package backup

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"iter"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/snapshotretirement"
)

// The proof refers to a contiguous window of the same owned canonical spool
// as the rest of the verified native Receipt Snapshot.
type sealedReceiptRetirement struct {
	section *pb.SnapshotRetiredD4Section
	cutoff  hlc.Timestamp
	spool   receiptSpoolSection
}

func (g *sealedReceiptGraph) retiredD4(ctx context.Context) iter.Seq2[graphstore.RetiredD4Cell, error] {
	return func(yield func(graphstore.RetiredD4Cell, error) bool) {
		fail := func(err error) { yield(graphstore.RetiredD4Cell{}, err) }
		r := g.retirement
		verifier, err := snapshotretirement.NewVerifier(r.section, r.cutoff)
		if err != nil {
			fail(err)
			return
		}
		for frame, err := range decodeSealedReceiptRecords(g.records(ctx, r.spool, int64(r.spool.size), 0, r.spool.frames)) {
			if err != nil {
				fail(err)
				return
			}
			stopped := false
			if err := verifier.Append(frame.GetRetiredD4Chunk(), func(cell graphstore.RetiredD4Cell) error {
				if !yield(cell, nil) {
					stopped = true
					return errStopReceiptGraphIteration
				}
				return nil
			}); err != nil {
				if !stopped {
					fail(err)
				}
				return
			}
		}
		if err := verifier.Finish(); err != nil {
			fail(err)
		}
	}
}

// The normalized archive frames exclude peer-only transport sections. The
// native install identity separately commits to this verified section.
func (r *sealedReceiptRetirement) bindDigest(baseline [sha256.Size]byte) [sha256.Size]byte {
	h := sha256.New()
	_, _ = h.Write([]byte("lantern/receipt-baseline/d4/v1\x00"))
	_, _ = h.Write(baseline[:])
	var count [8]byte
	binary.BigEndian.PutUint64(count[:], r.section.GetCount())
	_, _ = h.Write(count[:])
	_, _ = h.Write(r.section.GetSha256())
	h.Sum(baseline[:0])
	return baseline
}
