package receiptsnapshot

import (
	"bytes"
	"context"
	"fmt"
	"iter"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/snapshotedge"
)

// GraphSource provides a sealed, rewindable Graph body to validation. A
// completed iteration reports any integrity or I/O failure.
type GraphSource interface {
	Body(context.Context) iter.Seq2[*pb.SnapshotResponse, error]
	// Floors yields a complete family in canonical key order.
	Floors(context.Context, graphstore.FloorKind) iter.Seq2[*pb.SnapshotResponse, error]
	// ContainsVertex verifies endpoint membership for logical-key Edges.
	ContainsVertex(context.Context, string) (bool, error)
}

type receiptSnapshotEdgeKey struct{ tail, head string }

// ValidateGraph checks the records and footer of a detached or sealed receipt
// Snapshot. Pass frames already checked by ValidateFrame, or a sealed source
// whose iterators verify frame shape and integrity as they read.
func ValidateGraph(
	ctx context.Context,
	frames []*pb.SnapshotResponse,
	source GraphSource,
	footer *pb.SnapshotFooter,
	bounds CausalBounds,
	namespace string,
	requireCanonical bool,
) error {
	requireEdgeOnly := namespace != ""
	var counts [7]uint64
	var previous receiptGraphFrameIdentity
	var edgeSequence snapshotedge.Sequence
	var previousSource graphcache.ContribID
	var vertexBarriers map[string]hlc.Timestamp
	var edgeBarriers map[receiptSnapshotEdgeKey]hlc.Timestamp
	var vertexTombstones map[string]struct{}
	var edgeTombstones map[receiptSnapshotEdgeKey]hlc.Timestamp
	var vertexBarrierForTombstone, vertexBarrierForVertex receiptOrderedSnapshotFloor
	var edgeBarrierForTombstone, edgeBarrierForEdge receiptOrderedSnapshotFloor
	var vertexTombstoneForVertex, edgeTombstoneForEdge receiptOrderedSnapshotFloor
	var contributionTombstones receiptContributionTombstones
	body := func(yield func(*pb.SnapshotResponse, error) bool) {
		for _, frame := range frames {
			if !yield(frame, nil) {
				return
			}
		}
	}
	if source != nil {
		body = source.Body(ctx)
		for _, binding := range []struct {
			kind  graphstore.FloorKind
			floor *receiptOrderedSnapshotFloor
		}{
			{graphstore.VertexBarrier, &vertexBarrierForTombstone},
			{graphstore.VertexBarrier, &vertexBarrierForVertex},
			{graphstore.EdgeBarrier, &edgeBarrierForTombstone},
			{graphstore.EdgeBarrier, &edgeBarrierForEdge},
			{graphstore.VertexTombstone, &vertexTombstoneForVertex},
			{graphstore.EdgeTombstone, &edgeTombstoneForEdge},
			{graphstore.ContributionTombstone, &contributionTombstones.ordered},
		} {
			next, stop := iter.Pull2(source.Floors(ctx, binding.kind))
			defer stop()
			binding.floor.next = next
		}
	}
	if !requireCanonical {
		vertexBarriers = make(map[string]hlc.Timestamp)
		edgeBarriers = make(map[receiptSnapshotEdgeKey]hlc.Timestamp)
		vertexTombstones = make(map[string]struct{})
		edgeTombstones = make(map[receiptSnapshotEdgeKey]hlc.Timestamp)
		contributionTombstones.unordered = make(map[graphcache.EdgeContributionKey[string]]struct{})
	}
	// Canonical order detects duplicates. A sealed logical source can test
	// Vertex membership directly while legacy frame slices use their set.
	var vertices map[string]struct{}
	if source == nil && (!requireCanonical || !requireEdgeOnly) {
		vertices = make(map[string]struct{})
	}
	containsVertex := func(key string) (bool, error) {
		if source != nil {
			return source.ContainsVertex(ctx, key)
		}
		_, found := vertices[key]
		return found, nil
	}
	var edges map[receiptSnapshotEdgeKey]struct{}
	if !requireCanonical {
		edges = make(map[receiptSnapshotEdgeKey]struct{})
	}
	i := -1
	for frame, err := range body {
		i++
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if frame == nil {
			return fmt.Errorf("nil graph frame")
		}
		if source != nil && requireEdgeOnly {
			if err := keyspace.ValidatePhysicalGraphMessage(frame.ProtoReflect()); err != nil {
				return err
			}
		}
		identity := graphFrameIdentity(frame)
		rank := identity.rank
		if rank == 0 || rank < previous.rank {
			return fmt.Errorf("receipt Snapshot graph frames are malformed or reordered")
		}
		first := true
		if rank == receiptLiveEdgeRank {
			item := frame.GetEdge()
			if source == nil && item.GetSourcePart() != 0 {
				return fmt.Errorf("split Edge Sources require native Snapshot input")
			}
			first, err = edgeSequence.Accept(item)
		} else {
			err = edgeSequence.Finish()
		}
		if err != nil {
			return err
		}
		if first && requireCanonical && rank == previous.rank && previous.compare(identity) >= 0 {
			return fmt.Errorf("receipt Snapshot graph frames are not in strict canonical order")
		}
		previous = identity
		switch entry := frame.GetEntry().(type) {
		case *pb.SnapshotResponse_VertexCausalBarrier:
			barrier := entry.VertexCausalBarrier
			stamp, ok := bounds.Parse(barrier.GetHlc())
			if barrier == nil || barrier.GetKey() == "" || !ok {
				return fmt.Errorf("invalid vertex causal barrier")
			}
			if requireCanonical {
				if source == nil {
					vertexBarrierForTombstone.frames = frames[i-int(counts[rank-1]) : i+1]
				}
				vertexBarrierForVertex.frames = vertexBarrierForTombstone.frames
			} else {
				if _, exists := vertexBarriers[barrier.GetKey()]; exists {
					return fmt.Errorf("duplicate vertex causal barrier")
				}
				vertexBarriers[barrier.GetKey()] = stamp
			}
		case *pb.SnapshotResponse_EdgeCausalBarrier:
			barrier := entry.EdgeCausalBarrier
			stamp, ok := bounds.Parse(barrier.GetHlc())
			if barrier == nil || barrier.GetTail() == "" || barrier.GetHead() == "" ||
				!ok {
				return fmt.Errorf("invalid edge causal barrier")
			}
			key := receiptSnapshotEdgeKey{barrier.GetTail(), barrier.GetHead()}
			if requireCanonical {
				if source == nil {
					edgeBarrierForTombstone.frames = frames[i-int(counts[rank-1]) : i+1]
				}
				edgeBarrierForEdge.frames = edgeBarrierForTombstone.frames
			} else {
				if _, exists := edgeBarriers[key]; exists {
					return fmt.Errorf("duplicate edge causal barrier")
				}
				edgeBarriers[key] = stamp
			}
		case *pb.SnapshotResponse_VertexTombstone:
			marker := entry.VertexTombstone
			_, ok := bounds.Parse(marker.GetHlc())
			if marker == nil || marker.GetKey() == "" || !ok ||
				!validReceiptSnapshotTombstoneExpiration(marker.GetExpiration()) {
				return fmt.Errorf("invalid vertex tombstone")
			}
			if requireCanonical {
				if vertexBarrierForTombstone.find(receiptGraphFrameIdentity{rank: receiptVertexBarrierRank, first: marker.GetKey()}) != nil {
					return fmt.Errorf("vertex causal barrier and tombstone overlap")
				}
				if source == nil {
					vertexTombstoneForVertex.frames = frames[i-int(counts[rank-1]) : i+1]
				}
			} else {
				if _, exists := vertexTombstones[marker.GetKey()]; exists {
					return fmt.Errorf("duplicate vertex tombstone")
				}
				if _, exists := vertexBarriers[marker.GetKey()]; exists {
					return fmt.Errorf("vertex causal barrier and tombstone overlap")
				}
				vertexTombstones[marker.GetKey()] = struct{}{}
			}
		case *pb.SnapshotResponse_EdgeTombstone:
			marker := entry.EdgeTombstone
			stamp, ok := bounds.Parse(marker.GetHlc())
			if marker == nil || marker.GetTail() == "" || marker.GetHead() == "" ||
				!ok ||
				!validReceiptSnapshotTombstoneExpiration(marker.GetExpiration()) {
				return fmt.Errorf("invalid edge tombstone")
			}
			key := receiptSnapshotEdgeKey{marker.GetTail(), marker.GetHead()}
			if requireCanonical {
				if edgeBarrierForTombstone.find(receiptGraphFrameIdentity{rank: receiptEdgeBarrierRank, first: key.tail, second: key.head}) != nil {
					return fmt.Errorf("edge causal barrier and tombstone overlap")
				}
				if source == nil {
					edgeTombstoneForEdge.frames = frames[i-int(counts[rank-1]) : i+1]
				}
			} else {
				if _, exists := edgeTombstones[key]; exists {
					return fmt.Errorf("duplicate edge tombstone")
				}
				if _, exists := edgeBarriers[key]; exists {
					return fmt.Errorf("edge causal barrier and tombstone overlap")
				}
				edgeTombstones[key] = stamp
			}
		case *pb.SnapshotResponse_EdgeContributionTombstone:
			marker := entry.EdgeContributionTombstone
			_, ok := bounds.Parse(marker.GetHlc())
			if marker == nil || marker.GetTail() == "" || marker.GetHead() == "" ||
				len(marker.GetContribId()) != len(graphcache.ContribID{}) || !ok ||
				!validReceiptSnapshotTombstoneExpiration(marker.GetExpiration()) {
				return fmt.Errorf("invalid edge contribution tombstone")
			}
			key := graphcache.EdgeContributionKey[string]{
				Tail: marker.GetTail(), Head: marker.GetHead(),
				ContribID: graphcache.ContribIDFromBytes(marker.GetContribId()),
			}
			if key.ContribID.IsZero() {
				return fmt.Errorf("zero edge contribution tombstone ContribID")
			}
			if requireCanonical {
				// This rank is contiguous. Borrow only validated markers,
				// including elapsed ones, regardless of the wire footer.
				if source == nil {
					contributionTombstones.ordered.frames = frames[i-int(counts[rank-1]) : i+1]
				}
			} else {
				if _, exists := contributionTombstones.unordered[key]; exists {
					return fmt.Errorf("duplicate edge contribution tombstone")
				}
				contributionTombstones.unordered[key] = struct{}{}
			}
		case *pb.SnapshotResponse_Vertex:
			item := entry.Vertex
			if item == nil || item.GetVertex() == nil || item.GetVertex().GetKey() == "" ||
				!ValidVertex(item.GetVertex()) {
				return fmt.Errorf("invalid live vertex")
			}
			var liveHLC hlc.Timestamp
			if item.GetHlc() != nil {
				var ok bool
				liveHLC, ok = bounds.Parse(item.GetHlc())
				if !ok {
					return fmt.Errorf("invalid live vertex")
				}
			}
			key := item.GetVertex().GetKey()
			if vertices != nil {
				if _, exists := vertices[key]; exists {
					return fmt.Errorf("duplicate live vertex")
				}
				vertices[key] = struct{}{}
			}
			_, hasTombstone := vertexTombstones[key]
			barrier, hasBarrier := vertexBarriers[key]
			if requireCanonical {
				hasTombstone = vertexTombstoneForVertex.find(receiptGraphFrameIdentity{rank: receiptVertexTombstoneRank, first: key}) != nil
				floor := vertexBarrierForVertex.find(receiptGraphFrameIdentity{rank: receiptVertexBarrierRank, first: key})
				barrier, hasBarrier = ParseHLC(floor.GetVertexCausalBarrier().GetHlc())
			}
			if hasTombstone {
				// AddEdge may recreate a structural endpoint after a Vertex
				// Delete. Its canonical nil marker has no Vertex Put HLC and
				// intentionally retains the tombstone floor; every explicit
				// vertex value must be disjoint from that tombstone.
				if item.GetHlc() != nil || !item.GetVertex().GetNil() {
					return fmt.Errorf("live vertex and tombstone overlap")
				}
			}
			// An explicit Put clears its barrier. A coexisting Vertex carries
			// the exact inherited barrier, even if it has expired in transit.
			if hasBarrier {
				if liveHLC.Less(barrier) {
					return fmt.Errorf("live vertex is older than its causal barrier")
				}
				if liveHLC != barrier {
					return fmt.Errorf("implicit vertex HLC differs from its barrier")
				}
			}
		case *pb.SnapshotResponse_Edge:
			item := entry.Edge
			if requireEdgeOnly && !item.GetNoEndpointCreation() {
				return fmt.Errorf("namespaced Snapshot requires an Edge-only effect")
			}
			key := receiptSnapshotEdgeKey{item.GetTail(), item.GetHead()}
			tombstone := edgeTombstones[key]
			barrier, hasBarrier := edgeBarriers[key]
			if requireCanonical {
				floor := edgeTombstoneForEdge.find(receiptGraphFrameIdentity{rank: receiptEdgeTombstoneRank, first: key.tail, second: key.head})
				tombstone, _ = ParseHLC(floor.GetEdgeTombstone().GetHlc())
				floor = edgeBarrierForEdge.find(receiptGraphFrameIdentity{rank: receiptEdgeBarrierRank, first: key.tail, second: key.head})
				barrier, hasBarrier = ParseHLC(floor.GetEdgeCausalBarrier().GetHlc())
			}
			putFloor, err := validateEdge(
				item,
				tombstone,
				&contributionTombstones,
				bounds,
				requireCanonical,
			)
			if err != nil {
				return err
			}
			if !first && bytes.Compare(previousSource[:], item.GetContributions()[0].GetContribId()) >= 0 {
				return fmt.Errorf("Snapshot Edge Source parts are not in canonical Source order")
			}
			if item.GetSourcePart() != 0 {
				previousSource = graphcache.ContribIDFromBytes(item.GetContributions()[len(item.GetContributions())-1].GetContribId())
			}
			if !first {
				continue
			}
			if edges != nil {
				if _, exists := edges[key]; exists {
					return fmt.Errorf("duplicate live edge")
				}
				edges[key] = struct{}{}
			}
			if hasBarrier {
				if putFloor != barrier {
					return fmt.Errorf("live edge Put floor differs from its causal barrier")
				}
			} else if putFloor != (hlc.Timestamp{}) {
				return fmt.Errorf("live edge Put floor lacks a causal barrier")
			}
			if !item.GetNoEndpointCreation() {
				if found, err := containsVertex(key.tail); err != nil {
					return err
				} else if !found {
					return fmt.Errorf("live edge tail is absent")
				}
				if found, err := containsVertex(key.head); err != nil {
					return err
				} else if !found {
					return fmt.Errorf("live edge head is absent")
				}
			}
		}
		counts[rank-1]++
	}
	if err := edgeSequence.Finish(); err != nil {
		return err
	}
	if source != nil {
		for _, floor := range []*receiptOrderedSnapshotFloor{
			&vertexBarrierForTombstone, &vertexBarrierForVertex, &edgeBarrierForTombstone, &edgeBarrierForEdge,
			&vertexTombstoneForVertex, &edgeTombstoneForEdge, &contributionTombstones.ordered,
		} {
			if err := floor.finish(); err != nil {
				return err
			}
		}
	}
	if counts != [7]uint64{
		footer.GetVertexCausalBarrierCount(),
		footer.GetEdgeCausalBarrierCount(),
		footer.GetVertexTombstoneCount(),
		footer.GetEdgeTombstoneCount(),
		footer.GetEdgeContributionTombstoneCount(),
		footer.GetVertexCount(),
		footer.GetEdgeCount(),
	} {
		return fmt.Errorf("receipt Snapshot graph footer count mismatch")
	}
	return nil
}
