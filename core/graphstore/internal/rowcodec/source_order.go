package rowcodec

import (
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

func AppendSourceOrderStamp(dst []byte, stamp hlc.Timestamp) []byte {
	stamp.WallNs ^= math.MinInt64 // signed wall time in lexicographic order
	return AppendHLC(dst, stamp)
}
