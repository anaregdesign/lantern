package graphstore

import (
	"bytes"
	"math"
	"testing"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/tarp"
)

func TestRowKeyTypedEncodingMatchesOrderedTuples(t *testing.T) {
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	keys := []string{"", "ordinary", "before\x00after\x00", "\x00\x00\xff", "東京/ä", string(make([]byte, 1024))}
	for _, generation := range []uint64{1, 0xff00, math.MaxUint64} {
		for _, family := range []byte{rowcodec.VertexFamily, rowcodec.VertexMetadataFamily, rowcodec.EdgeFamily, rowcodec.SourceOrderFamily, rowcodec.IncomingEdgeFamily} {
			header, err := rowcodec.NewHeader(generation, family)
			if err != nil {
				t.Fatal(err)
			}
			for _, first := range keys {
				wantVertex, err := rowcodec.VertexTupleCodec.Encode(rowcodec.VertexTuple{Header: header, Key: first})
				if err != nil {
					t.Fatal(err)
				}
				gotVertex, err := rows.vertexKey(generation, family, first)
				if !bytes.Equal(gotVertex, wantVertex) || err != nil {
					t.Fatalf("vertexKey(%d, %d, %q) = %x, %v; want %x", generation, family, first, gotVertex, err, wantVertex)
				}
				for _, second := range keys {
					wantEdge, err := rowcodec.EdgeTupleCodec.Encode(rowcodec.EdgeTuple{Header: header, Tail: first, Head: second})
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
