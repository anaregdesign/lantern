package graphstore

import (
	"encoding/binary"
	"fmt"
	"math"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
)

func (r *Rows[K, V]) validateVertex(key K, value V, expiry time.Time) error {
	if r.validate != nil {
		if err := r.validate(key, value, expiry); err != nil {
			return fmt.Errorf("%w: vertex metadata: %w", ErrInvalidRow, err)
		}
	}
	return nil
}

func (r *Rows[K, V]) encodeVertex(key K, v Vertex[V]) ([]byte, error) {
	if err := r.validateVertex(key, v.Value, v.Expiration); err != nil {
		return nil, err
	}
	data, err := r.values.Encode(v.Value)
	if err != nil {
		return nil, err
	}
	return rowcodec.EncodeVertexValue(v.Expiration, v.HLC, data)
}

func (r *Rows[K, V]) decodeVertex(key K, data []byte) (Vertex[V], error) {
	expiry, ts, err := rowcodec.ParseMetadata(data)
	if err != nil {
		return Vertex[V]{}, err
	}
	return r.DecodeVertexBytes(key, Vertex[[]byte]{Value: data[rowcodec.MetadataSize:], Expiration: expiry, HLC: ts})
}

// DecodeVertexBytes decodes and validates the payload of a parsed Vertex row.
func (r *Rows[K, V]) DecodeVertexBytes(key K, row Vertex[[]byte]) (Vertex[V], error) {
	value, err := r.decodeVertexValue(key, row.Expiration, row.Value)
	if err != nil {
		return Vertex[V]{}, err
	}
	return Vertex[V]{Value: value, Expiration: row.Expiration, HLC: row.HLC}, nil
}

func (r *Rows[K, V]) decodeVertexValue(key K, expiry time.Time, data []byte) (V, error) {
	value, err := r.values.Decode(data)
	if err != nil {
		return value, fmt.Errorf("%w: decode vertex: %w", ErrInvalidRow, err)
	}
	if err := r.validateVertex(key, value, expiry); err != nil {
		var zero V
		return zero, err
	}
	return value, nil
}

const sourceSize = rowcodec.MetadataSize + 4 + 1

func checkSourceValueWidth(width int64) error {
	if width != sourceSize {
		return fmt.Errorf("%w: invalid source", ErrInvalidRow)
	}
	return nil
}

func encodeSource(s Source) []byte {
	buf := rowcodec.AppendMetadata(make([]byte, 0, sourceSize), s.Expiration, s.HLC)
	buf = binary.BigEndian.AppendUint32(buf, math.Float32bits(s.Weight))
	if s.DerivedAggregate {
		return append(buf, 1)
	}
	return append(buf, 0)
}

func decodeSource(data []byte) (Source, error) {
	if len(data) != sourceSize || data[sourceSize-1] > 1 {
		return Source{}, fmt.Errorf("%w: invalid source", ErrInvalidRow)
	}
	expiry, ts, err := rowcodec.ParseMetadata(data)
	if err != nil {
		return Source{}, err
	}
	return Source{Weight: math.Float32frombits(binary.BigEndian.Uint32(data[rowcodec.MetadataSize:])), Expiration: expiry, HLC: ts, DerivedAggregate: data[sourceSize-1] == 1}, nil
}

func encodeEdge(e Edge) []byte {
	b := rowcodec.AppendHLC(make([]byte, 0, rowcodec.HLCSize+8), e.HLC)
	return binary.BigEndian.AppendUint64(b, e.LastOrdinal)
}

func decodeEdge(data []byte) (Edge, error) {
	if len(data) == scopedEdgeValueBytes {
		header, err := decodeScopedEdge(data)
		return header.edge, err
	}
	if len(data) != rowcodec.HLCSize+8 {
		return Edge{}, fmt.Errorf("%w: invalid edge header", ErrInvalidRow)
	}
	return Edge{HLC: rowcodec.DecodeHLC(data), LastOrdinal: binary.BigEndian.Uint64(data[rowcodec.HLCSize:])}, nil
}

// selectedSourceHeader is local physical custody, separate from the Edge's
// logical watermark and Source ordinals. Its pair count covers all retained
// Sources in this incarnation, including expired rows.
type selectedSourceHeader struct {
	edge        Edge
	incarnation uint64
	revision    uint64
	sourcePairs uint64
}

const logicalEdgeValueBytes = rowcodec.HLCSize + 8
const scopedEdgeValueBytes = logicalEdgeValueBytes + 24

func checkEdgeValueWidth(width int64) error {
	if width != logicalEdgeValueBytes && width != scopedEdgeValueBytes {
		return fmt.Errorf("%w: invalid edge header", ErrInvalidRow)
	}
	return nil
}

func encodeScopedEdge(header selectedSourceHeader) []byte {
	b := binary.BigEndian.AppendUint64(encodeEdge(header.edge), header.incarnation)
	b = binary.BigEndian.AppendUint64(b, header.revision)
	return binary.BigEndian.AppendUint64(b, header.sourcePairs)
}

func decodeScopedEdge(data []byte) (selectedSourceHeader, error) {
	if len(data) != scopedEdgeValueBytes {
		return selectedSourceHeader{}, fmt.Errorf("%w: invalid scoped Edge header", ErrInvalidRow)
	}
	const owner = logicalEdgeValueBytes
	edge, err := decodeEdge(data[:owner])
	if err != nil {
		return selectedSourceHeader{}, err
	}
	incarnation := binary.BigEndian.Uint64(data[owner:])
	revision := binary.BigEndian.Uint64(data[owner+8:])
	if incarnation == 0 || revision < incarnation {
		return selectedSourceHeader{}, fmt.Errorf("%w: invalid scoped Edge owner", ErrInvalidRow)
	}
	return selectedSourceHeader{edge: edge, incarnation: incarnation, revision: revision, sourcePairs: binary.BigEndian.Uint64(data[owner+16:])}, nil
}
