package graphstore

import (
	"bytes"
	"math"
	"testing"

	"github.com/anaregdesign/tarp"
)

func TestRowKeyTypedEncodingMatchesOrderedTuples(t *testing.T) {
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	keys := []string{"", "ordinary", "before\x00after\x00", "\x00\x00\xff", "東京/ä", string(make([]byte, 1024))}
	for _, generation := range []uint64{1, 0xff00, math.MaxUint64} {
		for _, family := range []byte{vertexFamily, vertexMetadataFamily, edgeFamily, sourceOrderFamily, incomingEdgeFamily} {
			header, err := header(generation, family)
			if err != nil {
				t.Fatal(err)
			}
			for _, first := range keys {
				wantVertex, err := vertexTupleCodec.Encode(vertexTuple{header, first})
				if err != nil {
					t.Fatal(err)
				}
				gotVertex, err := rows.vertexKey(generation, family, first)
				if !bytes.Equal(gotVertex, wantVertex) || err != nil {
					t.Fatalf("vertexKey(%d, %d, %q) = %x, %v; want %x", generation, family, first, gotVertex, err, wantVertex)
				}
				for _, second := range keys {
					wantEdge, err := edgeTupleCodec.Encode(edgeTuple{header, first, second})
					if err != nil {
						t.Fatal(err)
					}
					gotEdge, err := rows.edgeKey(generation, family, EdgeKey[string]{Tail: first, Head: second})
					if !bytes.Equal(gotEdge, wantEdge) || err != nil {
						t.Fatalf("edgeKey(%d, %d, %q, %q) = %x, %v; want %x", generation, family, first, second, gotEdge, err, wantEdge)
					}
				}
			}
		}
	}
}
