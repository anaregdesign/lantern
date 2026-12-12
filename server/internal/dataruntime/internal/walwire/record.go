package walwire

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/anaregdesign/lantern/server/internal/historycoverage"
)

// Relay records carry the original operation and its accepted effects. The
// versioned envelope keeps receipt-bearing operations distinct from ordinary
// graph mutations and is validated before replay.
const (
	RecordMagic           = "LRWU\x0a\x00\x00\x00"
	KindMixedMutation     = byte(11)
	RecordHeaderSize      = 16 // magic, kind, Original proof flag, reserved[2], unsigned body length
	KindEdgeCreate        = byte(10)
	KindGraph             = byte(1)
	KindEdgeDelete        = byte(2)
	KindGraphDeleteEffect = byte(3)
	KindGraphPutEffect    = byte(4)
	KindGraphAddEffect    = byte(5)

	KindVertexPut              = byte(7)
	KindVertexDelete           = byte(8)
	KindEdgeContributionDelete = byte(9)
	// MaxRecordBytes includes the WAL header, but not the caller's storage
	// prefix. Receipt bodies have their own 8 MiB limit.
	MaxRecordBytes    = 32 << 20
	originalProofFlag = byte(1)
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
	return encodeRecord(kind, body, prefix, 0)
}

// EncodeRecordWithProofSpace prepares the unsigned record and reserves room
// for its fixed Original proof without allocating a second copy of the body.
func EncodeRecordWithProofSpace(kind byte, body []byte, prefix int) ([]byte, error) {
	return encodeRecord(kind, body, prefix, historycoverage.OriginalProofBytes)
}

func encodeRecord(kind byte, body []byte, prefix, proofBytes int) ([]byte, error) {
	if len(body) > MaxRecordBytes-RecordHeaderSize-proofBytes {
		return nil, Invalidf("body exceeds relay record limit")
	}
	size := prefix + RecordHeaderSize + len(body)
	record := make([]byte, size, size+proofBytes)
	raw := record[prefix:]
	copy(raw[:8], RecordMagic)
	raw[8] = kind
	binary.BigEndian.PutUint32(raw[12:16], uint32(len(body)))
	copy(raw[RecordHeaderSize:], body)
	return record, nil
}

// AppendOriginalProof seals exactly one fixed proof in the reserved tail.
// The storage prefix remains outside the relay frame.
func AppendOriginalProof(record []byte, prefix int, proof []byte) ([]byte, error) {
	if prefix < 0 || prefix > len(record) || len(proof) != historycoverage.OriginalProofBytes ||
		cap(record)-len(record) < historycoverage.OriginalProofBytes ||
		len(record)-prefix > MaxRecordBytes-historycoverage.OriginalProofBytes {
		return nil, Invalidf("invalid or unreserved Original proof tail")
	}
	if _, _, err := DecodeRecord(record[prefix:]); err != nil {
		return nil, err
	}
	record = append(record, proof...)
	record[prefix+9] = originalProofFlag
	return record, nil
}

// DecodeRecord accepts an unsigned record and returns the kind and a borrowed body.
func DecodeRecord(raw []byte) (byte, []byte, error) {
	kind, body, proof, err := DecodeRecordWithProof(raw)
	if err == nil && proof != nil {
		return 0, nil, Invalidf("unexpected Original proof tail")
	}
	return kind, body, err
}

// DecodeRecordWithProof returns the distinct borrowed unsigned body and optional
// fixed proof. Authentication belongs to the retained Original owner.
func DecodeRecordWithProof(raw []byte) (byte, []byte, []byte, error) {
	if len(raw) < RecordHeaderSize || len(raw) > MaxRecordBytes {
		return 0, nil, nil, Invalidf("invalid payload size %d", len(raw))
	}
	if string(raw[:8]) != RecordMagic ||
		raw[9] > originalProofFlag || raw[10] != 0 || raw[11] != 0 {
		return 0, nil, nil, Invalidf("unknown version, unknown proof flag or nonzero reserved header")
	}
	var proofBytes int
	if raw[9] == originalProofFlag {
		proofBytes = historycoverage.OriginalProofBytes
	}
	bodyEnd := len(raw) - proofBytes
	if bodyEnd < RecordHeaderSize || uint64(binary.BigEndian.Uint32(raw[12:16])) != uint64(bodyEnd-RecordHeaderSize) {
		return 0, nil, nil, Invalidf("body or Original proof length mismatch")
	}
	var proof []byte
	if proofBytes != 0 {
		proof = raw[bodyEnd:]
	}
	return raw[8], raw[RecordHeaderSize:bodyEnd:bodyEnd], proof, nil
}
