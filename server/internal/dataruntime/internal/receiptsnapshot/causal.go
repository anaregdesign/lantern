package receiptsnapshot

import (
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

// CausalBounds holds the cutoff and the last admitted HLC per origin.
type CausalBounds struct {
	cutoff     hlc.Timestamp
	originLast map[hlc.NodeID]hlc.Timestamp
}

// NewCausalBounds uses the origin limits already checked against the Snapshot cutoff.
func NewCausalBounds(cutoff hlc.Timestamp, originLast map[hlc.NodeID]hlc.Timestamp) CausalBounds {
	return CausalBounds{cutoff: cutoff, originLast: originLast}
}

// Parse checks a wire HLC against the Snapshot cutoff and its origin's limit.
func (b CausalBounds) Parse(stamp *pb.HLCTimestamp) (hlc.Timestamp, bool) {
	value, ok := ParseHLC(stamp)
	if !ok || b.cutoff.Less(value) {
		return hlc.Timestamp{}, false
	}
	last, ok := b.originLast[value.NodeID]
	if !ok || last.Less(value) {
		return hlc.Timestamp{}, false
	}
	return value, true
}

// ParseHLC accepts the canonical nonzero wire representation of a Snapshot HLC.
func ParseHLC(stamp *pb.HLCTimestamp) (hlc.Timestamp, bool) {
	if stamp == nil || stamp.GetWallNs() <= 0 || len(stamp.GetNodeId()) != len(hlc.NodeID{}) {
		return hlc.Timestamp{}, false
	}
	var nodeID hlc.NodeID
	copy(nodeID[:], stamp.GetNodeId())
	if nodeID == (hlc.NodeID{}) {
		return hlc.Timestamp{}, false
	}
	return hlc.Timestamp{
		WallNs: stamp.GetWallNs(), Logical: stamp.GetLogical(), NodeID: nodeID,
	}, true
}
