// Package snapshotorigin defines the ordered Origin section of a native Snapshot.
package snapshotorigin

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"hash"

	"github.com/anaregdesign/lantern/core/hlc"
)

const RowBytes = 52

var ErrInvalid = errors.New("invalid Snapshot Origin section")

type Row struct {
	Origin  hlc.NodeID
	LastSeq uint64
	LastHLC hlc.Timestamp
}

func AppendRow(dst []byte, row Row) []byte {
	dst = append(dst, row.Origin[:]...)
	dst = binary.BigEndian.AppendUint64(dst, row.LastSeq)
	dst = binary.BigEndian.AppendUint64(dst, uint64(row.LastHLC.WallNs))
	dst = binary.BigEndian.AppendUint32(dst, row.LastHLC.Logical)
	return append(dst, row.LastHLC.NodeID[:]...)
}

func decodeRow(raw []byte) (Row, error) {
	if len(raw) != RowBytes {
		return Row{}, ErrInvalid
	}
	row := Row{
		Origin:  hlc.NodeID(raw[:16]),
		LastSeq: binary.BigEndian.Uint64(raw[16:24]),
		LastHLC: hlc.Timestamp{
			WallNs:  int64(binary.BigEndian.Uint64(raw[24:32])),
			Logical: binary.BigEndian.Uint32(raw[32:36]),
			NodeID:  hlc.NodeID(raw[36:]),
		},
	}
	if row.Origin == (hlc.NodeID{}) || row.LastSeq == 0 ||
		row.LastHLC.NodeID != row.Origin || row.LastHLC.WallNs <= 0 {
		return Row{}, ErrInvalid
	}
	return row, nil
}

// Proof verifies the complete canonical row stream on either side of transfer.
type Proof struct {
	cutoff hlc.Timestamp
	last   hlc.NodeID
	count  uint64
	hash   hash.Hash
}

func NewProof(cutoff hlc.Timestamp) *Proof {
	return &Proof{cutoff: cutoff, hash: sha256.New()}
}

func (p *Proof) Add(raw []byte) error {
	row, err := decodeRow(raw)
	if err != nil || bytes.Compare(p.last[:], row.Origin[:]) >= 0 || p.cutoff.Less(row.LastHLC) {
		return ErrInvalid
	}
	p.last = row.Origin
	p.count++
	p.hash.Write(raw)
	return nil
}

func (p *Proof) Witness() (uint64, [sha256.Size]byte) {
	var digest [sha256.Size]byte
	p.hash.Sum(digest[:0])
	return p.count, digest
}
