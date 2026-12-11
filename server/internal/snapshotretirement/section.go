package snapshotretirement

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"hash"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

// MaxChunkBytes bounds a native D4 frame independently of the transport's
// negotiated frame limit. One exact row consumes RetiredD4CellSize bytes.
const MaxChunkBytes = 64 << 10

var ErrInvalid = errors.New("invalid Snapshot retired D4 section")

// Verifier checks a single counted section in order. It owns no row payload.
type Verifier struct {
	count, accepted uint64
	cutoff          hlc.Timestamp
	expected        [sha256.Size]byte
	digest          hash.Hash
	previous        graphstore.RetiredD4Cell
}

func NewVerifier(section *pb.SnapshotRetiredD4Section, cutoff hlc.Timestamp) (*Verifier, error) {
	if section == nil || section.GetCount() > graphstore.MaxRetiredD4Cells ||
		len(section.GetSha256()) != sha256.Size || cutoff == (hlc.Timestamp{}) {
		return nil, ErrInvalid
	}
	verifier := &Verifier{count: section.GetCount(), cutoff: cutoff, digest: sha256.New()}
	copy(verifier.expected[:], section.GetSha256())
	return verifier, nil
}

// Append binds the exact row bytes, order and legal HLC to the selected
// Snapshot cut. A failed verification aborts the entire candidate.
func (v *Verifier) Append(chunk *pb.SnapshotRetiredD4Chunk, visit func(graphstore.RetiredD4Cell) error) error {
	raw := chunk.GetRows()
	if v == nil || chunk == nil || chunk.GetStart() != v.accepted || len(raw) == 0 ||
		len(raw) > MaxChunkBytes || len(raw)%graphstore.RetiredD4CellSize != 0 ||
		uint64(len(raw)/graphstore.RetiredD4CellSize) > v.count-v.accepted {
		return ErrInvalid
	}
	for len(raw) != 0 {
		row := raw[:graphstore.RetiredD4CellSize]
		raw = raw[graphstore.RetiredD4CellSize:]
		cell, err := graphstore.ParseRetiredD4Cell(row)
		if err != nil || v.cutoff.Less(cell.HLC) ||
			v.accepted != 0 && (cell.Family < v.previous.Family ||
				cell.Family == v.previous.Family && cell.Bucket <= v.previous.Bucket) {
			return ErrInvalid
		}
		if visit != nil {
			if err := visit(cell); err != nil {
				return err
			}
		}
		v.previous = cell
		v.accepted++
		_, _ = v.digest.Write(row)
	}
	return nil
}

func (v *Verifier) Finish() error {
	if v == nil || v.count != v.accepted || !bytes.Equal(v.digest.Sum(nil), v.expected[:]) {
		return ErrInvalid
	}
	return nil
}
