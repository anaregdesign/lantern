package graphstore

import (
	"encoding/binary"
	"fmt"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/tarp"
)

type FloorKind byte

const (
	VertexBarrier         FloorKind = 4
	EdgeBarrier           FloorKind = 5
	VertexTombstone       FloorKind = 6
	EdgeTombstone         FloorKind = 7
	ContributionTombstone FloorKind = 8
)

var ErrInvalidRow = rowcodec.ErrInvalidRow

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
	h, err := rowcodec.NewHeader(generation, family)
	if err != nil {
		return nil, err
	}
	p, err := r.encodeKey(key)
	if err != nil {
		return nil, err
	}
	return rowcodec.EncodeVertexKey(h, p)
}

func (r *Rows[K, V]) edgeTuple(generation uint64, family byte, k EdgeKey[K]) (rowcodec.EdgeTuple, error) {
	h, err := rowcodec.NewHeader(generation, family)
	if err != nil {
		return rowcodec.EdgeTuple{}, err
	}
	tail, err := r.encodeKey(k.Tail)
	if err != nil {
		return rowcodec.EdgeTuple{}, err
	}
	head, err := r.encodeKey(k.Head)
	if err != nil {
		return rowcodec.EdgeTuple{}, err
	}
	return rowcodec.EdgeTuple{Header: h, Tail: tail, Head: head}, nil
}

func (r *Rows[K, V]) edgeKey(generation uint64, family byte, key EdgeKey[K]) ([]byte, error) {
	tuple, err := r.edgeTuple(generation, family, key)
	if err != nil {
		return nil, err
	}
	return rowcodec.EncodeEdgeKey(tuple)
}

// MinEdgeKeyLogicalBytes bounds the sum of the two projected endpoint
// widths from an encoded Edge or incoming key, before reconstruction.
// Ordered fields can use two bytes for a single endpoint byte.
func MinEdgeKeyLogicalBytes(encodedBytes int) (int, error) {
	const framingBytes = 1 + 8 + 1 + 2 + 2 // Domain, generation, family, two terminators.
	if encodedBytes < framingBytes {
		return 0, fmt.Errorf("%w: short ordered Edge key", ErrInvalidRow)
	}
	return (encodedBytes - framingBytes + 1) / 2, nil
}

func (id SourceID) diskIdentity() (byte, [24]byte, error) {
	var local [24]byte
	if id.IsReset() {
		return rowcodec.ResetSource, local, nil
	}
	if id.ContribID != local && id.Ordinal == 0 {
		return rowcodec.ExplicitSource, id.ContribID, nil
	}
	if id.ContribID == local && id.Ordinal != 0 {
		binary.BigEndian.PutUint64(local[16:], id.Ordinal)
		return rowcodec.LocalSource, local, nil
	}
	return 0, local, fmt.Errorf("%w: source has both an explicit ID and a local ordinal", ErrInvalidRow)
}

func (r *Rows[K, V]) sourceTuple(generation uint64, family byte, key EdgeKey[K], id SourceID) (rowcodec.SourceTuple, error) {
	edge, err := r.edgeTuple(generation, family, key)
	if err != nil {
		return rowcodec.SourceTuple{}, err
	}
	kind, identity, err := id.diskIdentity()
	return rowcodec.SourceTuple{Edge: edge, Kind: kind, Identity: identity}, err
}

func (r *Rows[K, V]) sourceKey(generation uint64, family byte, key EdgeKey[K], id SourceID) ([]byte, error) {
	tuple, err := r.sourceTuple(generation, family, key, id)
	if err != nil {
		return nil, err
	}
	return rowcodec.SourceTupleCodec.Encode(tuple)
}

func sourceIdentity(kind byte, identity [24]byte) (SourceID, error) {
	id := SourceID{ContribID: identity}
	switch kind {
	case rowcodec.ResetSource:
		if id.IsReset() {
			return id, nil
		}
	case rowcodec.ExplicitSource:
		if id.ContribID != ([24]byte{}) {
			return id, nil
		}
	case rowcodec.LocalSource:
		ordinal := binary.BigEndian.Uint64(identity[16:])
		if ([16]byte)(identity[:16]) == ([16]byte{}) && ordinal != 0 {
			return SourceID{Ordinal: ordinal}, nil
		}
	}
	return SourceID{}, fmt.Errorf("%w: malformed source identity", ErrInvalidRow)
}
