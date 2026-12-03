package receiptsnapshot

import (
	"bytes"
	"slices"

	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

// CausalBounds holds the cutoff and the last admitted HLC per origin.
type CausalBounds struct {
	cutoff     hlc.Timestamp
	originLast func(hlc.NodeID) (hlc.Timestamp, bool)
}

// NewCausalBounds uses the origin limits already checked against the Snapshot cutoff.
func NewCausalBounds(cutoff hlc.Timestamp, originLast map[hlc.NodeID]hlc.Timestamp) CausalBounds {
	return NewCausalBoundsWithLookup(cutoff, func(origin hlc.NodeID) (hlc.Timestamp, bool) {
		last, found := originLast[origin]
		return last, found
	})
}

// NewCausalBoundsWithLookup borrows a point reader on one verified Origin cut.
func NewCausalBoundsWithLookup(cutoff hlc.Timestamp, lookup func(hlc.NodeID) (hlc.Timestamp, bool)) CausalBounds {
	return CausalBounds{cutoff: cutoff, originLast: lookup}
}

// NewOrderedCausalBounds borrows the verified, strictly ordered immutable
// Origin rows already held by a Snapshot header.
func NewOrderedCausalBounds(cutoff hlc.Timestamp, rows []*pb.OriginState) CausalBounds {
	return NewCausalBoundsWithLookup(cutoff, func(origin hlc.NodeID) (hlc.Timestamp, bool) {
		index, found := slices.BinarySearchFunc(rows, origin, func(row *pb.OriginState, key hlc.NodeID) int {
			return bytes.Compare(row.GetOrigin(), key[:])
		})
		if !found {
			return hlc.Timestamp{}, false
		}
		return ParseHLC(rows[index].GetLastHlc())
	})
}

// Parse checks a wire HLC against the Snapshot cutoff and its origin's limit.
func (b CausalBounds) Parse(stamp *pb.HLCTimestamp) (hlc.Timestamp, bool) {
	value, ok := ParseHLC(stamp)
	if !ok || b.cutoff.Less(value) || b.originLast == nil {
		return hlc.Timestamp{}, false
	}
	last, ok := b.originLast(value.NodeID)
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
