package rowcodec

import (
	"encoding/binary"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
)

// Fixed-width metadata precedes the Vertex payload, which the application
// owns. Instants retain the complete time.Time seconds/nanoseconds range.
// A separate bit distinguishes no expiration from Unix epoch.
const HLCSize = 8 + 4 + 16
const MetadataSize = 1 + 12 + HLCSize

func AppendHLC(buf []byte, ts hlc.Timestamp) []byte {
	buf = binary.BigEndian.AppendUint64(buf, uint64(ts.WallNs))
	buf = binary.BigEndian.AppendUint32(buf, ts.Logical)
	return append(buf, ts.NodeID[:]...)
}

func DecodeHLC(buf []byte) hlc.Timestamp {
	return hlc.Timestamp{
		WallNs: int64(binary.BigEndian.Uint64(buf)), Logical: binary.BigEndian.Uint32(buf[8:]),
		NodeID: hlc.NodeID(buf[12:HLCSize]),
	}
}

func AppendMetadata(buf []byte, expiration time.Time, ts hlc.Timestamp) []byte {
	if expiration.IsZero() {
		buf = append(buf, make([]byte, 13)...)
	} else {
		buf = append(buf, 1)
		buf = binary.BigEndian.AppendUint64(buf, uint64(expiration.Unix()))
		buf = binary.BigEndian.AppendUint32(buf, uint32(expiration.Nanosecond()))
	}
	return AppendHLC(buf, ts)
}

func ParseMetadata(buf []byte) (time.Time, hlc.Timestamp, error) {
	if len(buf) < MetadataSize {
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
	return expiry, DecodeHLC(buf[13:]), nil
}

// EncodeVertexValue prefixes an opaque Vertex payload with row metadata.
func EncodeVertexValue(expiration time.Time, stamp hlc.Timestamp, payload []byte) ([]byte, error) {
	buf, err := newRowBuffer(MetadataSize, len(payload))
	if err != nil {
		return nil, err
	}
	return append(AppendMetadata(buf, expiration, stamp), payload...), nil
}
