package snapshotretirement

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"hash"

	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

const (
	// CellBytes is the wire width of one family, bucket and exact HLC.
	CellBytes        = 1 + 2 + 8 + 4 + 16
	BucketsPerFamily = 1 << 16
	MaxCells         = 3 * BucketsPerFamily
	// MaxChunkBytes bounds a native D4 frame independently of the transport.
	MaxChunkBytes = 64 << 10
)

var ErrInvalid = errors.New("invalid Snapshot retired D4 section")

// Family is the stable wire identifier for a D4 retirement family.
type Family byte

const (
	VertexD4       Family = 6
	EdgeD4         Family = 7
	ContributionD4 Family = 8
)

// Cell holds the greatest exact retired HLC for one family and bucket.
type Cell struct {
	Family Family
	Bucket uint16
	HLC    hlc.Timestamp
}

func (c Cell) valid() bool {
	return c.Family >= VertexD4 && c.Family <= ContributionD4 && c.HLC != (hlc.Timestamp{})
}

// AppendBinary appends one portable cell in the Snapshot wire format.
func (c Cell) AppendBinary(dst []byte) ([]byte, error) {
	if !c.valid() {
		return dst, ErrInvalid
	}
	dst = binary.BigEndian.AppendUint16(append(dst, byte(c.Family)), c.Bucket)
	dst = binary.BigEndian.AppendUint64(dst, uint64(c.HLC.WallNs))
	dst = binary.BigEndian.AppendUint32(dst, c.HLC.Logical)
	return append(dst, c.HLC.NodeID[:]...), nil
}

func decodeCell(raw []byte) Cell {
	return Cell{Family: Family(raw[0]), Bucket: binary.BigEndian.Uint16(raw[1:3]), HLC: hlc.Timestamp{
		WallNs:  int64(binary.BigEndian.Uint64(raw[3:11])),
		Logical: binary.BigEndian.Uint32(raw[11:15]), NodeID: hlc.NodeID(raw[15:CellBytes]),
	}}
}

// Verifier checks a single counted section in order. It owns no row payload.
type Verifier struct {
	count, accepted uint64
	cutoff          hlc.Timestamp
	expected        [sha256.Size]byte
	digest          hash.Hash
	previous        Cell
}

func NewVerifier(section *pb.SnapshotRetiredD4Section, cutoff hlc.Timestamp) (*Verifier, error) {
	if section == nil || section.GetCount() > MaxCells ||
		len(section.GetSha256()) != sha256.Size || cutoff == (hlc.Timestamp{}) {
		return nil, ErrInvalid
	}
	verifier := &Verifier{count: section.GetCount(), cutoff: cutoff, digest: sha256.New()}
	copy(verifier.expected[:], section.GetSha256())
	return verifier, nil
}

// Append binds the exact row bytes, order and legal HLC to the selected
// Snapshot cut. A failed verification aborts the entire candidate.
func (v *Verifier) Append(chunk *pb.SnapshotRetiredD4Chunk, visit func(Cell) error) error {
	raw := chunk.GetRows()
	if v == nil || chunk == nil || chunk.GetStart() != v.accepted || len(raw) == 0 ||
		len(raw) > MaxChunkBytes || len(raw)%CellBytes != 0 ||
		uint64(len(raw)/CellBytes) > v.count-v.accepted {
		return ErrInvalid
	}
	for len(raw) != 0 {
		row := raw[:CellBytes]
		raw = raw[CellBytes:]
		cell := decodeCell(row)
		if !cell.valid() || v.cutoff.Less(cell.HLC) ||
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
