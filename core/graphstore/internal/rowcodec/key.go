package rowcodec

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"strings"

	"github.com/anaregdesign/tarp"
)

// The domain, uint64 generation, family byte, and ordered field encodings
// form the on-disk graph schema. Independent record families can use different
// tuple shapes in the same Tarp DB.
const GraphDomain byte = 'G'

const (
	VertexFamily         byte = 1
	EdgeFamily           byte = 2
	SourceFamily         byte = 3
	VertexMetadataFamily byte = 9
	IncomingEdgeFamily   byte = 10
	TopologyFamily       byte = 11
	SourceOrderFamily    byte = 12
	VertexExpiryFamily   byte = 13
)

const (
	VertexTombstoneDeadlineFamily       byte = 14
	ContributionTombstoneDeadlineFamily byte = 15
	EdgeTombstoneDeadlineFamily         byte = 16
	SourceRetirementFamily              byte = 17
)

type Header struct {
	Domain     byte
	Generation uint64
	Family     byte
}

type VertexTuple struct {
	Header Header
	Key    string
}

type EdgeTuple struct {
	Header     Header
	Tail, Head string
}

type SourceTuple struct {
	Edge     EdgeTuple
	Kind     byte
	Identity [24]byte
}

// ScopedSourceTuple identifies a Source inside the incarnation selected by
// its Edge header. Non-Source families retain their original identity tuple.
type ScopedSourceTuple struct {
	Edge        EdgeTuple
	Incarnation uint64
	Kind        byte
	Identity    [24]byte
}

const (
	ResetSource byte = iota
	LocalSource
	ExplicitSource
)

var (
	HeaderCodec            = orderedTuple[Header]()
	VertexTupleCodec       = orderedTuple[VertexTuple]()
	EdgeTupleCodec         = orderedTuple[EdgeTuple]()
	SourceTupleCodec       = orderedTuple[SourceTuple]()
	ScopedSourceTupleCodec = orderedTuple[ScopedSourceTuple]()
)

func orderedTuple[K any]() tarp.Codec[K] {
	codec, err := tarp.NewOrderedCodec[K]()
	if err != nil {
		panic(err) // All callers construct fixed package-owned schemas.
	}
	return codec
}

func NewHeader(generation uint64, family byte) (Header, error) {
	if generation == 0 {
		return Header{}, fmt.Errorf("%w: generation zero", ErrInvalidRow)
	}
	return Header{GraphDomain, generation, family}, nil
}

func FamilyPrefix(generation uint64, family byte) ([]byte, error) {
	h, err := NewHeader(generation, family)
	if err != nil {
		return nil, err
	}
	return HeaderCodec.Encode(h)
}

// EncodeVertexKey encodes the row header and ordered logical key.
func EncodeVertexKey(header Header, key string) ([]byte, error) {
	buf, err := newRowBuffer(12, len(key))
	if err != nil {
		return nil, err
	}
	return AppendKeyString(AppendHeader(buf, header), key), nil
}

// EncodeEdgeKey emits the fixed graph row tuple without reflection. Its
// bytes must match NewOrderedCodec[EdgeTuple] (the persisted decoder).
func EncodeEdgeKey(tuple EdgeTuple) ([]byte, error) {
	buf, err := newRowBuffer(edgeKeyFramingBytes, len(tuple.Tail), len(tuple.Head))
	if err != nil {
		return nil, err
	}
	buf = AppendHeader(buf, tuple.Header)
	buf = AppendKeyString(buf, tuple.Tail)
	return AppendKeyString(buf, tuple.Head), nil
}

const edgeKeyFramingBytes = 1 + 8 + 1 + 2 + 2

// EdgeKeyBytes is the encoded width, including escapes, before allocation.
func EdgeKeyBytes(tuple EdgeTuple) int {
	return edgeKeyFramingBytes + len(tuple.Tail) + len(tuple.Head) +
		strings.Count(tuple.Tail, "\x00") + strings.Count(tuple.Head, "\x00")
}

// ValidateVertexKeyField checks the single ordered key field after the row
// header without allocating its decoded string.
func ValidateVertexKeyField(field []byte) error {
	if n, ok := orderedStringFieldWidth(field); !ok || n != len(field) {
		return ErrInvalidRow
	}
	return nil
}

// ValidateEdgeKeyFields checks the two ordered endpoint fields after the
// fixed row header without allocating their decoded strings.
func ValidateEdgeKeyFields(fields []byte) error {
	_, _, err := SplitEdgeKeyFields(fields)
	return err
}

// SplitEdgeKeyFields validates an Edge body and borrows its two complete
// ordered fields from fields. The terminators preserve logical byte order
// when a key is a prefix of another.
func SplitEdgeKeyFields(fields []byte) (first, second []byte, err error) {
	n, ok := orderedStringFieldWidth(fields)
	if !ok {
		return nil, nil, ErrInvalidRow
	}
	m, ok := orderedStringFieldWidth(fields[n:])
	if !ok || m != len(fields)-n {
		return nil, nil, ErrInvalidRow
	}
	return fields[:n:n], fields[n:], nil
}

func orderedStringFieldWidth(field []byte) (int, bool) {
	rest := field
	for {
		at := bytes.IndexByte(rest, 0)
		if at < 0 || at+1 == len(rest) {
			return 0, false
		}
		tag := rest[at+1]
		rest = rest[at+2:]
		switch tag {
		case 0:
			return len(field) - len(rest), true
		case 0xff:
		default:
			return 0, false
		}
	}
}

func AppendHeader(dst []byte, header Header) []byte {
	dst = append(dst, header.Domain)
	dst = binary.BigEndian.AppendUint64(dst, header.Generation)
	return append(dst, header.Family)
}

// Match tarp.OrderedStringCodec, including byte keys with embedded NUL.
func AppendKeyString(dst []byte, key string) []byte {
	for {
		at := strings.IndexByte(key, 0)
		if at < 0 {
			dst = append(dst, key...)
			return append(dst, 0, 0)
		}
		dst = append(dst, key[:at]...)
		dst = append(dst, 0, 0xff)
		key = key[at+1:]
	}
}
