package snapshotretirement

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"slices"
	"testing"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

func TestVerifierChecksExactRetirementSection(t *testing.T) {
	origin := hlc.NodeID{7}
	stamp := hlc.Timestamp{WallNs: 10, NodeID: origin}
	rows := []graphstore.RetiredD4Cell{
		{Family: graphstore.VertexTombstone, Bucket: 8, HLC: stamp},
		{Family: graphstore.ContributionTombstone, Bucket: 2, HLC: stamp},
	}
	encode := func(sequence []graphstore.RetiredD4Cell) []byte {
		t.Helper()
		var raw []byte
		for _, cell := range sequence {
			var err error
			raw, err = cell.AppendBinary(raw)
			if err != nil {
				t.Fatal(err)
			}
		}
		return raw
	}
	header := func(count uint64, raw []byte) *pb.SnapshotRetiredD4Section {
		digest := sha256.Sum256(raw)
		return &pb.SnapshotRetiredD4Section{Count: count, Sha256: digest[:]}
	}
	for _, name := range []string{"valid", "empty", "too many cells", "out of order", "repeat", "future",
		"partial row", "incomplete", "different digest", "ordinal gap"} {
		t.Run(name, func(t *testing.T) {
			input := slices.Clone(rows)
			want := uint64(len(rows))
			start := uint64(0)
			switch name {
			case "empty":
				input, want = nil, 0
			case "too many cells":
				want = graphstore.MaxRetiredD4Cells + 1
			case "out of order":
				slices.Reverse(input)
			case "repeat":
				input[1] = input[0]
			case "future":
				input[0].HLC.WallNs++
			case "incomplete":
				input = input[:1]
			case "ordinal gap":
				start = 1
			}
			raw := encode(input)
			descriptor := header(want, raw)
			if name == "partial row" {
				raw = raw[:len(raw)-1]
			}
			if name == "different digest" {
				descriptor.Sha256 = bytes.Repeat([]byte{1}, sha256.Size)
			}
			v, err := NewVerifier(descriptor, stamp)
			var got []graphstore.RetiredD4Cell
			if err == nil && len(raw) != 0 {
				err = v.Append(&pb.SnapshotRetiredD4Chunk{Start: start, Rows: raw}, func(cell graphstore.RetiredD4Cell) error {
					got = append(got, cell)
					return nil
				})
			}
			if err == nil {
				err = v.Finish()
			}
			if name == "valid" || name == "empty" {
				if err != nil || !slices.Equal(got, input) {
					t.Fatalf("section = %v, %v", got, err)
				}
			} else if !errors.Is(err, ErrInvalid) {
				t.Fatalf("malformed section = %v", err)
			}
		})
	}
}
