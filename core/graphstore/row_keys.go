package graphstore

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strings"

	"github.com/anaregdesign/tarp"
)

// The domain, uint64 generation, family byte, and ordered field encodings
// form the on-disk graph schema. Independent record families can use different
// tuple shapes in the same Tarp DB.
const graphDomain byte = 'G'

const (
	vertexFamily         byte = 1
	edgeFamily           byte = 2
	sourceFamily         byte = 3
	vertexMetadataFamily byte = 9
	incomingEdgeFamily   byte = 10
	topologyFamily       byte = 11
	sourceOrderFamily    byte = 12
	vertexExpiryFamily   byte = 13
)

type FloorKind byte

const (
	VertexBarrier         FloorKind = 4
	EdgeBarrier           FloorKind = 5
	VertexTombstone       FloorKind = 6
	EdgeTombstone         FloorKind = 7
	ContributionTombstone FloorKind = 8
)

type rowHeader struct {
	Domain     byte
	Generation uint64
	Family     byte
}

type vertexTuple struct {
	Header rowHeader
	Key    string
}

type edgeTuple struct {
	Header     rowHeader
	Tail, Head string
}

type sourceTuple struct {
	Edge     edgeTuple
	Kind     byte
	Identity [24]byte
}

const (
	resetSource byte = iota
	localSource
	explicitSource
)

var (
	rowHeaderCodec   = orderedTuple[rowHeader]()
	vertexTupleCodec = orderedTuple[vertexTuple]()
	edgeTupleCodec   = orderedTuple[edgeTuple]()
	sourceTupleCodec = orderedTuple[sourceTuple]()
	ErrInvalidRow    = errors.New("graphstore: invalid graph row")
)

func orderedTuple[K any]() tarp.Codec[K] {
	codec, err := tarp.NewOrderedCodec[K]()
	if err != nil {
		panic(err) // All callers construct fixed package-owned schemas.
	}
	return codec
}

func header(generation uint64, family byte) (rowHeader, error) {
	if generation == 0 {
		return rowHeader{}, fmt.Errorf("%w: generation zero", ErrInvalidRow)
	}
	return rowHeader{graphDomain, generation, family}, nil
}

func familyPrefix(generation uint64, family byte) ([]byte, error) {
	h, err := header(generation, family)
	if err != nil {
		return nil, err
	}
	return rowHeaderCodec.Encode(h)
}

// Ordered tuples store the encoded key as a string. The Server's identity
// codec already has that representation, including embedded NULs.
func (r *Rows[K, V]) encodeKey(key K) (string, error) {
	if _, identity := any(r.keys).(tarp.StringCodec); identity {
		return any(key).(string), nil
	}
	data, err := r.keys.Encode(key)
	return string(data), err
}

func (r *Rows[K, V]) decodeKey(encoded string) (K, error) {
	if _, identity := any(r.keys).(tarp.StringCodec); identity {
		return any(encoded).(K), nil
	}
	return r.keys.Decode([]byte(encoded))
}

func (r *Rows[K, V]) vertexKey(generation uint64, family byte, key K) ([]byte, error) {
	h, err := header(generation, family)
	if err != nil {
		return nil, err
	}
	p, err := r.encodeKey(key)
	if err != nil {
		return nil, err
	}
	encoded := appendRowHeader(make([]byte, 0, 12+len(p)), h)
	return appendRowKeyString(encoded, p), nil
}

func (r *Rows[K, V]) edgeTuple(generation uint64, family byte, k EdgeKey[K]) (edgeTuple, error) {
	h, err := header(generation, family)
	if err != nil {
		return edgeTuple{}, err
	}
	tail, err := r.encodeKey(k.Tail)
	if err != nil {
		return edgeTuple{}, err
	}
	head, err := r.encodeKey(k.Head)
	if err != nil {
		return edgeTuple{}, err
	}
	return edgeTuple{h, tail, head}, nil
}

func (r *Rows[K, V]) edgeKey(generation uint64, family byte, key EdgeKey[K]) ([]byte, error) {
	tuple, err := r.edgeTuple(generation, family, key)
	if err != nil {
		return nil, err
	}
	return encodeEdgeRowKey(tuple), nil
}

// encodeEdgeRowKey emits the fixed graph row tuple without reflection. Its
// bytes must match NewOrderedCodec[edgeTuple] (the persisted decoder).
func encodeEdgeRowKey(tuple edgeTuple) []byte {
	out := appendRowHeader(make([]byte, 0, 14+len(tuple.Tail)+len(tuple.Head)), tuple.Header)
	out = appendRowKeyString(out, tuple.Tail)
	return appendRowKeyString(out, tuple.Head)
}

func appendRowHeader(dst []byte, header rowHeader) []byte {
	dst = append(dst, header.Domain)
	dst = binary.BigEndian.AppendUint64(dst, header.Generation)
	return append(dst, header.Family)
}

// Match tarp.OrderedStringCodec, including byte keys with embedded NUL.
func appendRowKeyString(dst []byte, key string) []byte {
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

func (id SourceID) diskIdentity() (byte, [24]byte, error) {
	var local [24]byte
	if id.IsReset() {
		return resetSource, local, nil
	}
	if id.ContribID != local && id.Ordinal == 0 {
		return explicitSource, id.ContribID, nil
	}
	if id.ContribID == local && id.Ordinal != 0 {
		binary.BigEndian.PutUint64(local[16:], id.Ordinal)
		return localSource, local, nil
	}
	return 0, local, fmt.Errorf("%w: source has both an explicit ID and a local ordinal", ErrInvalidRow)
}

func (r *Rows[K, V]) sourceTuple(generation uint64, family byte, key EdgeKey[K], id SourceID) (sourceTuple, error) {
	edge, err := r.edgeTuple(generation, family, key)
	if err != nil {
		return sourceTuple{}, err
	}
	kind, identity, err := id.diskIdentity()
	return sourceTuple{edge, kind, identity}, err
}

func (r *Rows[K, V]) sourceKey(generation uint64, family byte, key EdgeKey[K], id SourceID) ([]byte, error) {
	tuple, err := r.sourceTuple(generation, family, key, id)
	if err != nil {
		return nil, err
	}
	return sourceTupleCodec.Encode(tuple)
}

func sourceIdentity(kind byte, identity [24]byte) (SourceID, error) {
	id := SourceID{ContribID: identity}
	switch kind {
	case resetSource:
		if id.IsReset() {
			return id, nil
		}
	case explicitSource:
		if id.ContribID != ([24]byte{}) {
			return id, nil
		}
	case localSource:
		ordinal := binary.BigEndian.Uint64(identity[16:])
		if ([16]byte)(identity[:16]) == ([16]byte{}) && ordinal != 0 {
			return SourceID{Ordinal: ordinal}, nil
		}
	}
	return SourceID{}, fmt.Errorf("%w: malformed source identity", ErrInvalidRow)
}
