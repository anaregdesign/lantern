package rowcodec

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/anaregdesign/lantern/core/hlc"
)

func TestScopedSourceKeysUseCanonicalEdgeAndIncarnation(t *testing.T) {
	tuple := ScopedSourceTuple{
		Edge:        EdgeTuple{Header: Header{Domain: GraphDomain, Generation: 9, Family: SourceFamily}, Tail: "tail\x00a", Head: "head\xff"},
		Incarnation: 256, Kind: LocalSource, Identity: [24]byte{23: 7},
	}
	primary, err := tuple.PrimaryKey()
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := ScopedSourceTupleCodec.Encode(tuple)
	if err != nil || !bytes.Equal(primary, canonical) {
		t.Fatalf("scoped encoder differs from tuple codec: %x, %x, %v", primary, canonical, err)
	}
	decoded, err := ScopedSourceTupleCodec.Decode(primary)
	if err != nil || decoded != tuple {
		t.Fatalf("decoded scoped tuple = %+v, %v", decoded, err)
	}
	prefix, err := EncodeEdgeKey(tuple.Edge)
	if err != nil || !bytes.HasPrefix(primary, prefix) || binary.BigEndian.Uint64(primary[len(prefix):]) != tuple.Incarnation {
		t.Fatalf("incarnation changed canonical Edge key layout: %x, %v", primary, err)
	}
	stamp := hlc.Timestamp{WallNs: -5, Logical: 10}
	ordered, err := tuple.OrderKey(stamp)
	if err != nil {
		t.Fatal(err)
	}
	orderPrefix, err := SourceScopePrefix(tuple.Edge, SourceOrderFamily, tuple.Incarnation)
	if err != nil || !bytes.HasPrefix(ordered, orderPrefix) || !bytes.Equal(ordered[len(orderPrefix)+HLCSize:], primary[len(prefix)+8:]) {
		t.Fatalf("order row has different Source custody: %x, %v", ordered, err)
	}
	other := tuple
	other.Incarnation--
	otherOrder, err := other.OrderKey(stamp)
	if err != nil || bytes.Compare(otherOrder, ordered) >= 0 || bytes.HasPrefix(otherOrder, orderPrefix) {
		t.Fatalf("older incarnation overlaps selected order prefix: %x, %v", otherOrder, err)
	}
	tuple.Incarnation = 0
	if _, err := tuple.PrimaryKey(); !errors.Is(err, ErrInvalidRow) {
		t.Fatalf("reserved incarnation accepted: %v", err)
	}
	if _, err := SourceScopePrefix(tuple.Edge, EdgeFamily, 1); !errors.Is(err, ErrInvalidRow) {
		t.Fatalf("unrelated key family accepted: %v", err)
	}
}
