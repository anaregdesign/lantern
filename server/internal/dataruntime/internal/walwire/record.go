package walwire

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// Relay records carry the original operation and its accepted effects. The
// versioned envelope keeps receipt-bearing operations distinct from ordinary
// graph mutations and is validated before replay.
const (
	RecordMagic           = "LRWU\x0a\x00\x00\x00"
	KindMixedMutation     = byte(11)
	RecordHeaderSize      = 16 // magic, kind, reserved[3], body length
	KindEdgeCreate        = byte(10)
	KindGraph             = byte(1)
	KindEdgeDelete        = byte(2)
	KindGraphDeleteEffect = byte(3)
	KindGraphPutEffect    = byte(4)
	KindGraphAddEffect    = byte(5)

	KindVertexPut              = byte(7)
	KindVertexDelete           = byte(8)
	KindEdgeContributionDelete = byte(9)
	// Each accepted-effect envelope fits one Tarp relay record, including its
	// 32-byte digest prefix. Receipt bodies have their own 8 MiB limit.
	MaxRecordBytes = 32 << 20
)

// ErrInvalidRecord identifies malformed v10 relay records and graph bodies.
var ErrInvalidRecord = errors.New("service: invalid receipt WAL union payload")

// Invalidf attaches the shared record error to a validation failure.
func Invalidf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidRecord, fmt.Sprintf(format, args...))
}

// EncodeRecord writes one versioned record. Prefix reserves space in the same
// allocation for storage metadata owned by the caller.
func EncodeRecord(kind byte, body []byte, prefix int) ([]byte, error) {
	if len(body) > MaxRecordBytes-RecordHeaderSize {
		return nil, Invalidf("body exceeds relay record limit")
	}
	record := make([]byte, prefix+RecordHeaderSize+len(body))
	raw := record[prefix:]
	copy(raw[:8], RecordMagic)
	raw[8] = kind
	binary.BigEndian.PutUint32(raw[12:16], uint32(len(body)))
	copy(raw[RecordHeaderSize:], body)
	return record, nil
}

// DecodeRecord checks the framing and returns the kind and a borrowed body.
func DecodeRecord(raw []byte) (byte, []byte, error) {
	if len(raw) < RecordHeaderSize || len(raw) > MaxRecordBytes {
		return 0, nil, Invalidf("invalid payload size %d", len(raw))
	}
	if string(raw[:8]) != RecordMagic ||
		raw[9] != 0 || raw[10] != 0 || raw[11] != 0 {
		return 0, nil, Invalidf("unknown version or nonzero reserved header")
	}
	if uint64(binary.BigEndian.Uint32(raw[12:16])) != uint64(len(raw)-RecordHeaderSize) {
		return 0, nil, Invalidf("body length mismatch")
	}

	return raw[8], raw[RecordHeaderSize:], nil
}
