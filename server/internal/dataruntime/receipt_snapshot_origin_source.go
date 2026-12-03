package dataruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
	"iter"

	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/receiptsnapshot"
	"github.com/anaregdesign/lantern/server/internal/snapshotorigin"
)

var errSealedReceiptOrigins = errors.New("receipt Snapshot Origin rows differ from the verified cut")

// SealedReceiptOriginSource replays the verified Frontier for an owned native
// receipt Snapshot. The Graph body and Origin reader belong to the same cut.
type SealedReceiptOriginSource struct {
	graph   ReceiptBaselineGraphSource
	count   uint64
	digest  [sha256.Size]byte
	rows    func(context.Context) iter.Seq2[OriginState, error]
	counted bool
}

func (s *SealedReceiptOriginSource) Count() uint64 { return s.count }

// UsesCountedHeader reports that the legacy cutoff map must be streamed
// from Rows when constructing the canonical normalized archive header.
func (s *SealedReceiptOriginSource) UsesCountedHeader() bool { return s.counted }

func (s *SealedReceiptOriginSource) MatchesGraph(graph ReceiptBaselineGraphSource) bool {
	return s.graph == graph
}

// Rows rewinds the immutable source. A caller must consume its terminal result
// before relying on the row count, ordering and identity.
func (s *SealedReceiptOriginSource) Rows(ctx context.Context) iter.Seq2[OriginState, error] {
	return func(yield func(OriginState, error) bool) {
		if s.rows == nil {
			yield(OriginState{}, errSealedReceiptOrigins)
			return
		}
		h := sha256.New()
		var scratch [snapshotorigin.RowBytes]byte
		var previous hlc.NodeID
		var count uint64
		for row, err := range s.rows(ctx) {
			if err == nil && (count >= s.count || row.Origin == (hlc.NodeID{}) ||
				row.LastSeq == 0 || row.LastHLC.WallNs <= 0 || row.LastHLC.NodeID != row.Origin ||
				(count != 0 && bytes.Compare(previous[:], row.Origin[:]) >= 0)) {
				err = errSealedReceiptOrigins
			}
			if err != nil {
				yield(OriginState{}, err)
				return
			}
			hashReceiptOrigin(h, &scratch, row)
			count++
			previous = row.Origin
			if !yield(row, nil) {
				return
			}
		}
		var digest [sha256.Size]byte
		h.Sum(digest[:0])
		if err := ctx.Err(); err != nil {
			yield(OriginState{}, err)
		} else if count != s.count || digest != s.digest {
			yield(OriginState{}, errSealedReceiptOrigins)
		}
	}
}

// hashReceiptOrigin binds the exact payload of a canonical LANTARCH Origin
// record, including the Origin and the HLC NodeID fields.
func hashReceiptOrigin(h hash.Hash, raw *[snapshotorigin.RowBytes]byte, row OriginState) {
	h.Write(snapshotorigin.AppendRow(raw[:0], snapshotorigin.Row(row)))
}

func sealReceiptSpoolOrigins(
	ctx context.Context, graph ReceiptBaselineGraphSource, spool *snapshotorigin.Spool,
	section *pb.SnapshotOriginSection, cutoff hlc.Timestamp,
) (*SealedReceiptOriginSource, error) {
	if len(section.GetSha256()) != sha256.Size {
		return nil, snapshotorigin.ErrInvalid
	}
	proof := snapshotorigin.NewProof(cutoff)
	var scratch [snapshotorigin.RowBytes]byte
	for row, err := range spool.Rows(ctx) {
		if err != nil {
			return nil, err
		}
		if err := proof.Add(snapshotorigin.AppendRow(scratch[:0], row)); err != nil {
			return nil, err
		}
	}
	count, digest := proof.Witness()
	if count != section.GetCount() || digest != [sha256.Size]byte(section.GetSha256()) {
		return nil, snapshotorigin.ErrInvalid
	}
	return &SealedReceiptOriginSource{
		graph: graph, count: count, digest: digest, counted: true,
		rows: func(ctx context.Context) iter.Seq2[OriginState, error] {
			return func(yield func(OriginState, error) bool) {
				for row, err := range spool.Rows(ctx) {
					if !yield(OriginState(row), err) || err != nil {
						return
					}
				}
			}
		},
	}, ctx.Err()
}

type receiptSnapshotOriginLookup struct {
	spool *snapshotorigin.Spool
	last  snapshotorigin.Row
	err   error
}

func (l *receiptSnapshotOriginLookup) bounds(ctx context.Context, cutoff hlc.Timestamp) receiptsnapshot.CausalBounds {
	return receiptsnapshot.NewCausalBoundsWithLookup(cutoff, func(origin hlc.NodeID) (hlc.Timestamp, bool) {
		if l.err != nil {
			return hlc.Timestamp{}, false
		}
		if l.last.Origin == origin {
			return l.last.LastHLC, true
		}
		row, found, err := l.spool.Point(ctx, origin)
		if err != nil {
			l.err = err
		}
		if found {
			l.last = row
		}
		return row.LastHLC, found
	})
}

func originFromReceiptSnapshotRow(row *pb.OriginState) (OriginState, bool) {
	if row == nil || len(row.GetOrigin()) != len(hlc.NodeID{}) || row.GetLastSeq() == 0 {
		return OriginState{}, false
	}
	origin := hlc.NodeID(row.GetOrigin())
	last, ok := receiptsnapshot.ParseHLC(row.GetLastHlc())
	if !ok || last.NodeID != origin {
		return OriginState{}, false
	}
	return OriginState{Origin: origin, LastSeq: row.GetLastSeq(), LastHLC: last}, true
}

func receiptSnapshotHeaderOrigins(header *pb.SnapshotHeader, cutoff hlc.Timestamp) func(context.Context) iter.Seq2[OriginState, error] {
	wire := header.GetReceiptMetadata().GetOriginCutoffs()
	cutoffs, wireCutoff := header.GetCutoffSeqPerOrigin(), header.GetCutoffHlc()
	return func(ctx context.Context) iter.Seq2[OriginState, error] {
		return func(yield func(OriginState, error) bool) {
			stamp, ok := receiptsnapshot.ParseHLC(wireCutoff)
			if !ok || stamp != cutoff || len(cutoffs) != len(wire) {
				yield(OriginState{}, errSealedReceiptOrigins)
				return
			}
			var hexKey [2 * len(hlc.NodeID{})]byte
			for _, value := range wire {
				if err := ctx.Err(); err != nil {
					yield(OriginState{}, err)
					return
				}
				row, ok := originFromReceiptSnapshotRow(value)
				hex.Encode(hexKey[:], row.Origin[:])
				if !ok || cutoffs[string(hexKey[:])] != row.LastSeq {
					yield(OriginState{}, errSealedReceiptOrigins)
					return
				}
				if !yield(row, nil) {
					return
				}
			}
		}
	}
}

func receiptBaselineOriginRows(ctx context.Context, detached []OriginState, source *SealedReceiptOriginSource) iter.Seq2[OriginState, error] {
	if source != nil {
		return source.Rows(ctx)
	}
	return func(yield func(OriginState, error) bool) {
		for _, row := range detached {
			if err := ctx.Err(); err != nil {
				yield(OriginState{}, err)
				return
			}
			if !yield(row, nil) {
				return
			}
		}
	}
}
