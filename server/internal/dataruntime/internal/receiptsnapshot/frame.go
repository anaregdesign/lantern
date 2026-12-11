package receiptsnapshot

import (
	"bytes"
	"fmt"
	"strings"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/protoschema"
	"github.com/anaregdesign/lantern/server/internal/prototime"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// MaxFrameBytes bounds the encoded size of a receipt Snapshot frame.
const MaxFrameBytes = 8 << 20

// ValidateDetachedFrames checks frame shape and reports whether the body is
// already canonical. Detached captures may be sorted before serialization.
func ValidateDetachedFrames(frames []*pb.SnapshotResponse) (bool, error) {
	var previous receiptGraphFrameIdentity
	canonical := true
	for i, frame := range frames {
		if err := validateFrame(frame, "receipt Snapshot graph frame"); err != nil {
			return false, err
		}
		if canonical && i > 0 && i < len(frames)-1 {
			identity := graphFrameIdentity(frame)
			canonical = identity.rank > 0 && previous.compare(identity) < 0
			previous = identity
			if edge := frame.GetEdge(); canonical && edge != nil {
				adds := edge.GetContributions()
				for j := 1; j < len(adds); j++ {
					if bytes.Compare(adds[j-1].GetContribId(), adds[j].GetContribId()) >= 0 {
						canonical = false
						break
					}
				}
			}
		}
	}
	return canonical, nil
}

// ValidateFrame checks one receipt Snapshot frame before serialization or staging.
func ValidateFrame(frame *pb.SnapshotResponse) error {
	return validateFrame(frame, "receipt Snapshot frame")
}

func validateFrame(frame *pb.SnapshotResponse, name string) error {
	if !validReceiptSnapshotFrameOneofs(frame) {
		return fmt.Errorf("%s has a nil or unknown oneof", name)
	}
	if proto.Size(frame) > MaxFrameBytes {
		return fmt.Errorf("%s is nil or exceeds %d bytes", name, MaxFrameBytes)
	}
	if err := protoschema.RejectUnknownFields(frame.ProtoReflect()); err != nil {
		return fmt.Errorf("%s %v", name, err)
	}
	return nil
}

func validReceiptSnapshotTimestamp(stamp *timestamppb.Timestamp) bool {
	return stamp != nil && stamp.CheckValid() == nil
}

func validReceiptSnapshotTombstoneExpiration(stamp *timestamppb.Timestamp) bool {
	return validReceiptSnapshotTimestamp(stamp) && stamp.AsTime().After(time.Unix(0, 0))
}

func validOptionalReceiptSnapshotTimestamp(stamp *timestamppb.Timestamp) bool {
	_, err := prototime.CheckedExpiration(stamp)
	return err == nil
}

func validReceiptSnapshotVertexValue(vertex *pb.Vertex) bool {
	if vertex == nil || protoschema.IsNilPointer(vertex.GetValue()) {
		return false
	}
	// An admitted unset oneof remains distinct from the explicit nil marker.
	switch value := vertex.GetValue().(type) {
	case *pb.Vertex_Timestamp:
		return validReceiptSnapshotTimestamp(value.Timestamp)
	case *pb.Vertex_Duration:
		return value.Duration != nil && value.Duration.CheckValid() == nil
	case *pb.Vertex_Nil:
		return value.Nil
	default:
		return true
	}
}

func validReceiptSnapshotFrameOneofs(frame *pb.SnapshotResponse) bool {
	if frame == nil || frame.GetEntry() == nil || protoschema.IsNilPointer(frame.GetEntry()) {
		return false
	}
	switch entry := frame.GetEntry().(type) {
	case *pb.SnapshotResponse_Header:
		return entry.Header != nil
	case *pb.SnapshotResponse_Receipt:
		return entry.Receipt != nil
	case *pb.SnapshotResponse_OriginChunk:
		return entry.OriginChunk != nil
	case *pb.SnapshotResponse_RetiredD4Chunk:
		return entry.RetiredD4Chunk != nil
	case *pb.SnapshotResponse_VertexCausalBarrier:
		return entry.VertexCausalBarrier != nil
	case *pb.SnapshotResponse_EdgeCausalBarrier:
		return entry.EdgeCausalBarrier != nil
	case *pb.SnapshotResponse_VertexTombstone:
		return entry.VertexTombstone != nil
	case *pb.SnapshotResponse_EdgeTombstone:
		return entry.EdgeTombstone != nil
	case *pb.SnapshotResponse_EdgeContributionTombstone:
		return entry.EdgeContributionTombstone != nil
	case *pb.SnapshotResponse_Vertex:
		return entry.Vertex != nil &&
			(entry.Vertex.Vertex == nil || !protoschema.IsNilPointer(entry.Vertex.Vertex.GetValue()))
	case *pb.SnapshotResponse_Edge:
		return entry.Edge != nil
	case *pb.SnapshotResponse_Footer:
		return entry.Footer != nil
	default:
		return false
	}
}

const (
	receiptVertexBarrierRank = iota + 1
	receiptEdgeBarrierRank
	receiptVertexTombstoneRank
	receiptEdgeTombstoneRank
	receiptContributionTombstoneRank
	receiptLiveVertexRank
	receiptLiveEdgeRank
)

// Native graph frames are ordered by family and then by their full identity.
type receiptGraphFrameIdentity struct {
	rank          int
	first, second string
	contribution  graphcache.ContribID
}

func graphFrameIdentity(frame *pb.SnapshotResponse) receiptGraphFrameIdentity {
	switch e := frame.GetEntry().(type) {
	case *pb.SnapshotResponse_VertexCausalBarrier:
		return receiptGraphFrameIdentity{rank: receiptVertexBarrierRank, first: e.VertexCausalBarrier.GetKey()}
	case *pb.SnapshotResponse_EdgeCausalBarrier:
		return receiptGraphFrameIdentity{rank: receiptEdgeBarrierRank, first: e.EdgeCausalBarrier.GetTail(), second: e.EdgeCausalBarrier.GetHead()}
	case *pb.SnapshotResponse_VertexTombstone:
		return receiptGraphFrameIdentity{rank: receiptVertexTombstoneRank, first: e.VertexTombstone.GetKey()}
	case *pb.SnapshotResponse_EdgeTombstone:
		return receiptGraphFrameIdentity{rank: receiptEdgeTombstoneRank, first: e.EdgeTombstone.GetTail(), second: e.EdgeTombstone.GetHead()}
	case *pb.SnapshotResponse_EdgeContributionTombstone:
		m := e.EdgeContributionTombstone
		return receiptGraphFrameIdentity{rank: receiptContributionTombstoneRank, first: m.GetTail(), second: m.GetHead(), contribution: graphcache.ContribIDFromBytes(m.GetContribId())}
	case *pb.SnapshotResponse_Vertex:
		return receiptGraphFrameIdentity{rank: receiptLiveVertexRank, first: e.Vertex.GetVertex().GetKey()}
	case *pb.SnapshotResponse_Edge:
		return receiptGraphFrameIdentity{rank: receiptLiveEdgeRank, first: e.Edge.GetTail(), second: e.Edge.GetHead()}
	default:
		return receiptGraphFrameIdentity{}
	}
}

func (a receiptGraphFrameIdentity) compare(b receiptGraphFrameIdentity) int {
	if a.rank != b.rank {
		return a.rank - b.rank
	}
	if c := strings.Compare(a.first, b.first); c != 0 {
		return c
	}
	if c := strings.Compare(a.second, b.second); c != 0 {
		return c
	}
	return bytes.Compare(a.contribution[:], b.contribution[:])
}

// ValidVertex checks the value oneof and optional expiration of a live Vertex.
func ValidVertex(vertex *pb.Vertex) bool {
	return validOptionalReceiptSnapshotTimestamp(vertex.GetExpiration()) && validReceiptSnapshotVertexValue(vertex)
}

// CompareGraphFrames compares two graph frames in canonical graph order.
func CompareGraphFrames(a, b *pb.SnapshotResponse) int {
	return graphFrameIdentity(a).compare(graphFrameIdentity(b))
}
