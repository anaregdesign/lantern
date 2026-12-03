package dataruntime

import (
	"encoding/hex"
	"errors"
	"slices"
	"testing"

	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/prototime"
)

func TestSealedReceiptOriginSourceRewindsAndChecksTerminalIdentity(t *testing.T) {
	ctx := t.Context()
	first, last := hlc.NodeID{1}, hlc.NodeID{2}
	want := []OriginState{
		{Origin: first, LastSeq: 5, LastHLC: hlc.Timestamp{NodeID: first, WallNs: 50}},
		{Origin: last, LastSeq: 11, LastHLC: hlc.Timestamp{NodeID: last, WallNs: 100}},
	}
	header := &pb.SnapshotHeader{
		CutoffSeqPerOrigin: make(map[string]uint64),
		CutoffHlc:          prototime.EncodeHLC(hlc.Timestamp{NodeID: last, WallNs: 200}),
		ReceiptMetadata:    &pb.SnapshotReceiptMetadata{},
	}
	for _, row := range want {
		header.CutoffSeqPerOrigin[hex.EncodeToString(row.Origin[:])] = row.LastSeq
		header.ReceiptMetadata.OriginCutoffs = append(header.ReceiptMetadata.OriginCutoffs,
			&pb.OriginState{Origin: row.Origin[:], LastSeq: row.LastSeq, LastHlc: prototime.EncodeHLC(row.LastHLC)})
	}
	cutoff := hlc.Timestamp{NodeID: last, WallNs: 200}
	source := SealedReceiptOriginSource{
		count: uint64(len(want)), rows: receiptSnapshotHeaderOrigins(header, cutoff),
	}
	_, retained, err := checkReceiptSnapshotWireOrigins(ctx, header, cutoff, false, &source)
	if err != nil || retained != nil {
		t.Fatalf("verified Frontier = %v/%v, want no detached rows", retained, err)
	}
	for range 2 {
		var got []OriginState
		for row, err := range source.Rows(ctx) {
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, row)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("rewound rows = %v, want %v", got, want)
		}
	}

	// The last row remains well-formed and still agrees with the Graph
	// cutoff sequence. Its altered HLC differs from the originally checked cut.
	header.ReceiptMetadata.OriginCutoffs[1].LastHlc.Logical++
	err = validateSealedOriginDominance(source.Rows(ctx), func(accept func(OriginState) error) error {
		return accept(want[0])
	})
	if !errors.Is(err, errSealedReceiptOrigins) {
		t.Fatalf("first-row comparison missed changed final Frontier: %v", err)
	}
}
