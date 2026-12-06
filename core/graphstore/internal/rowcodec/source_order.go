package rowcodec

import (
	"encoding/binary"
	"fmt"
	"math"
	"slices"

	"github.com/anaregdesign/lantern/core/hlc"
)

// The order key is the Edge prefix, sortable HLC, then exactly the canonical
// Source key suffix. Equal clocks sort the reset before local and explicit Adds.
const SourceIdentitySize = 1 + 24

func (tuple SourceTuple) OrderKey(stamp hlc.Timestamp) ([]byte, error) {
	tuple.Edge.Header.Family = SourceOrderFamily
	prefix, err := EdgeTupleCodec.Encode(tuple.Edge)
	if err != nil {
		return nil, err
	}
	key := AppendSourceOrderStamp(slices.Grow(prefix, HLCSize+SourceIdentitySize), stamp)
	key = append(key, tuple.Kind)
	return append(key, tuple.Identity[:]...), nil
}

// SourceScopePrefix emits the common primary or order prefix before the
// identity or HLC suffix. The Edge prefix retains its exact tuple order.
func SourceScopePrefix(edge EdgeTuple, family byte, incarnation uint64) ([]byte, error) {
	if incarnation == 0 || family != SourceFamily && family != SourceOrderFamily {
		return nil, fmt.Errorf("%w: invalid Source scope", ErrInvalidRow)
	}
	edge.Header.Family = family
	prefix, err := EncodeEdgeKey(edge)
	if err != nil {
		return nil, err
	}
	return binary.BigEndian.AppendUint64(prefix, incarnation), nil
}

func (tuple ScopedSourceTuple) PrimaryKey() ([]byte, error) {
	key, err := SourceScopePrefix(tuple.Edge, SourceFamily, tuple.Incarnation)
	if err != nil {
		return nil, err
	}
	key = append(key, tuple.Kind)
	return append(key, tuple.Identity[:]...), nil
}

func (tuple ScopedSourceTuple) OrderKey(stamp hlc.Timestamp) ([]byte, error) {
	prefix, err := SourceScopePrefix(tuple.Edge, SourceOrderFamily, tuple.Incarnation)
	if err != nil {
		return nil, err
	}
	key := AppendSourceOrderStamp(slices.Grow(prefix, HLCSize+SourceIdentitySize), stamp)
	key = append(key, tuple.Kind)
	return append(key, tuple.Identity[:]...), nil
}

// SourceOrderKeyFromPrimary derives the companion of a validated primary
// without encoding or growing the endpoint tuple again.
func SourceOrderKeyFromPrimary(primary []byte, stamp hlc.Timestamp) []byte {
	suffix := len(primary) - SourceIdentitySize
	key := make([]byte, 0, len(primary)+HLCSize)
	key = append(key, primary[:suffix]...)
	key[9] = SourceOrderFamily
	key = AppendSourceOrderStamp(key, stamp)
	return append(key, primary[suffix:]...)
}

func AppendSourceOrderStamp(dst []byte, stamp hlc.Timestamp) []byte {
	stamp.WallNs ^= math.MinInt64 // signed wall time in lexicographic order
	return AppendHLC(dst, stamp)
}
