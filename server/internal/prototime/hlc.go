package prototime

import (
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

// EncodeHLC converts a Core hybrid timestamp to its wire representation.
// A zero in-process Timestamp returns nil so wire payloads stay compact
// for entries with no recorded HLC (local-only writes).
func EncodeHLC(ts hlc.Timestamp) *pb.HLCTimestamp {
	var zero hlc.Timestamp
	if ts == zero {
		return nil
	}
	return &pb.HLCTimestamp{
		WallNs:  ts.WallNs,
		Logical: ts.Logical,
		NodeId:  append([]byte(nil), ts.NodeID[:]...),
	}
}
