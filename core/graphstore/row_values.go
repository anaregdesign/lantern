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
const (
	expirationSize = 1 + 12
	timestampSize  = 8 + 4 + 16
	metadataSize   = expirationSize + timestampSize
)

func appendMetadata(buf []byte, expiration time.Time, ts hlc.Timestamp) []byte {
	if expiration.IsZero() {
		buf = append(buf, make([]byte, expirationSize)...)
	} else {
		buf = append(buf, 1)
		buf = binary.BigEndian.AppendUint64(buf, uint64(expiration.Unix()))
		buf = binary.BigEndian.AppendUint32(buf, uint32(expiration.Nanosecond()))
	}
	return appendTimestamp(buf, ts)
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
	return expiry, parseTimestamp(buf[expirationSize:metadataSize]), nil
}

func appendTimestamp(buf []byte, ts hlc.Timestamp) []byte {
	buf = binary.BigEndian.AppendUint64(buf, uint64(ts.WallNs))
	buf = binary.BigEndian.AppendUint32(buf, ts.Logical)
	return append(buf, ts.NodeID[:]...)
}

func parseTimestamp(buf []byte) hlc.Timestamp {
	return hlc.Timestamp{
		WallNs:  int64(binary.BigEndian.Uint64(buf[:8])),
		Logical: binary.BigEndian.Uint32(buf[8:12]),
		NodeID:  hlc.NodeID(buf[12:timestampSize]),
	}
}

func (r *Rows[K, V]) encodeVertex(v Vertex[V]) ([]byte, error) {
	data, err := r.values.Encode(v.Value)
	if err != nil {
		return nil, err
	}
	buf := appendMetadata(make([]byte, 0, metadataSize+len(data)), v.Expiration, v.HLC)
	return append(buf, data...), nil
}
func (r *Rows[K, V]) decodeVertex(key K, data []byte) (Vertex[V], error) {
	expiry, ts, err := parseMetadata(data)
	if err != nil {
		return Vertex[V]{}, err
	}
	return r.decodeVertexPayload(key, data[metadataSize:], expiry, ts)
}

func (r *Rows[K, V]) decodeVertexPayload(key K, data []byte, expiry time.Time, ts hlc.Timestamp) (Vertex[V], error) {
	value, err := r.values.Decode(data)
	if err != nil {
		return Vertex[V]{}, fmt.Errorf("%w: decode vertex: %w", ErrInvalidRow, err)
	}
	v := Vertex[V]{value, expiry, ts}
	return v, r.validateVertexMetadata(key, v)
}

func (r *Rows[K, V]) validateVertexMetadata(key K, v Vertex[V]) error {
	if r.checkVertex != nil {
		if err := r.checkVertex(key, v); err != nil {
			return fmt.Errorf("%w: %w", ErrInvalidRow, err)
		}
	}
	return nil
}

const sourceSize = metadataSize + 4 + 1

func appendSource(buf []byte, s Source) []byte {
	buf = appendMetadata(buf, s.Expiration, s.HLC)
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

func decodeStoredSource(id SourceID, data []byte) (Source, error) {
	source, err := decodeSource(data)
	if err != nil {
		return Source{}, err
	}
	if err := validateSource(id, source); err != nil {
		return Source{}, err
	}
	return source, nil
}

func validateSource(id SourceID, source Source) error {
	if source.DerivedAggregate && !id.IsReset() {
		return fmt.Errorf("%w: aggregate provenance on Add", ErrInvalidRow)
	}
	return nil
}

const edgeSize = timestampSize + 8

func encodeEdge(e Edge) []byte {
	buf := appendTimestamp(make([]byte, 0, edgeSize), e.HLC)
	return binary.BigEndian.AppendUint64(buf, e.LastOrdinal)
}

func decodeEdge(data []byte) (Edge, error) {
	if len(data) != edgeSize {
		return Edge{}, fmt.Errorf("%w: invalid edge size", ErrInvalidRow)
	}
	return Edge{HLC: parseTimestamp(data[:timestampSize]), LastOrdinal: binary.BigEndian.Uint64(data[timestampSize:])}, nil
}
