package graphstore

import (
	"encoding/binary"
	"fmt"
	"math"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
)

// Fixed-width metadata precedes the Vertex payload, which the application
// owns. Instants retain the complete time.Time seconds/nanoseconds range.
// A separate bit distinguishes no expiration from Unix epoch.
const hlcSize = 8 + 4 + 16
const metadataSize = 1 + 12 + hlcSize

func appendHLC(buf []byte, ts hlc.Timestamp) []byte {
	buf = binary.BigEndian.AppendUint64(buf, uint64(ts.WallNs))
	buf = binary.BigEndian.AppendUint32(buf, ts.Logical)
	return append(buf, ts.NodeID[:]...)
}

func decodeHLC(buf []byte) hlc.Timestamp {
	return hlc.Timestamp{
		WallNs: int64(binary.BigEndian.Uint64(buf)), Logical: binary.BigEndian.Uint32(buf[8:]),
		NodeID: hlc.NodeID(buf[12:hlcSize]),
	}
}

func appendMetadata(buf []byte, expiration time.Time, ts hlc.Timestamp) []byte {
	if expiration.IsZero() {
		buf = append(buf, make([]byte, 13)...)
	} else {
		buf = append(buf, 1)
		buf = binary.BigEndian.AppendUint64(buf, uint64(expiration.Unix()))
		buf = binary.BigEndian.AppendUint32(buf, uint32(expiration.Nanosecond()))
	}
	return appendHLC(buf, ts)
}

func parseMetadata(buf []byte) (time.Time, hlc.Timestamp, error) {
	if len(buf) < metadataSize {
		return time.Time{}, hlc.Timestamp{}, fmt.Errorf("%w: truncated metadata", ErrInvalidRow)
	}
	var expiry time.Time
	seconds := int64(binary.BigEndian.Uint64(buf[1:9]))
	ns := binary.BigEndian.Uint32(buf[9:13])
	switch buf[0] {
	case 0:
		if seconds != 0 || ns != 0 {
			return expiry, hlc.Timestamp{}, fmt.Errorf("%w: permanent row has deadline", ErrInvalidRow)
		}
	case 1:
		if ns >= 1e9 {
			return expiry, hlc.Timestamp{}, fmt.Errorf("%w: invalid nanoseconds", ErrInvalidRow)
		}
		expiry = time.Unix(seconds, int64(ns)).UTC()
		if expiry.IsZero() {
			return expiry, hlc.Timestamp{}, fmt.Errorf("%w: zero deadline marked expiring", ErrInvalidRow)
		}
	default:
		return expiry, hlc.Timestamp{}, fmt.Errorf("%w: unsupported deadline marker", ErrInvalidRow)
	}
	return expiry, decodeHLC(buf[13:]), nil
}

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
	buf := appendMetadata(make([]byte, 0, metadataSize+len(data)), v.Expiration, v.HLC)
	return append(buf, data...), nil
}

// VertexPayloadSize reports the encoded payload length when the codec can
// supply it without encoding. Unknown sizes can retain a cold descriptor.
func (r *Rows[K, V]) VertexPayloadSize(value V) (int, bool) {
	if codec, ok := r.values.(interface{ EncodedSize(V) int }); ok {
		size := codec.EncodedSize(value)
		return size, size >= 0
	}
	return 0, false
}

func (r *Rows[K, V]) decodeVertex(key K, data []byte) (Vertex[V], error) {
	expiry, ts, err := parseMetadata(data)
	if err != nil {
		return Vertex[V]{}, err
	}
	return r.DecodeVertexBytes(key, Vertex[[]byte]{Value: data[metadataSize:], Expiration: expiry, HLC: ts})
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

const sourceSize = metadataSize + 4 + 1

func encodeSource(s Source) []byte {
	buf := appendMetadata(make([]byte, 0, sourceSize), s.Expiration, s.HLC)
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
	expiry, ts, err := parseMetadata(data)
	if err != nil {
		return Source{}, err
	}
	return Source{Weight: math.Float32frombits(binary.BigEndian.Uint32(data[metadataSize:])), Expiration: expiry, HLC: ts, DerivedAggregate: data[sourceSize-1] == 1}, nil
}

func encodeEdge(e Edge) []byte {
	b := appendHLC(make([]byte, 0, hlcSize+8), e.HLC)
	return binary.BigEndian.AppendUint64(b, e.LastOrdinal)
}

func decodeEdge(data []byte) (Edge, error) {
	if len(data) != hlcSize+8 {
		return Edge{}, fmt.Errorf("%w: invalid edge header", ErrInvalidRow)
	}
	return Edge{HLC: decodeHLC(data), LastOrdinal: binary.BigEndian.Uint64(data[hlcSize:])}, nil
}
