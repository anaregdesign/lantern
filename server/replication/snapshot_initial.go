package replication

import (
	"bytes"
	"context"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/prototime"
	"google.golang.org/protobuf/proto"
)

// InitialGraphSnapshotTarget owns staging and atomic publication of eligible
// GraphOnly images. A target may decline before Replay without changing the
// serving cut. After consuming Replay it must either install the entire cut or
// return an error. Any derived search index failure is reported separately.
type InitialGraphSnapshotTarget interface {
	InstallInitialGraphSnapshot(context.Context, *InitialGraphSnapshotSource) (installed bool, searchIndexErr, err error)
}

// InitialGraphSnapshotSource is the one-use replay of a sealed, validated
// GraphOnly V1 image. Its target can decline before replay if the active cut
// cannot take the initial install, or consume it into an unpublished graph.
type InitialGraphSnapshotSource struct {
	stage            *graphSnapshotStage
	header           *pb.SnapshotHeader
	earliestDeadline time.Time
	graph            SnapshotGraphCounts
	protectedEdges   bool
	seededMerge      bool
	started          bool
	complete         bool
}

// Header returns a detached copy of the validated publication cutoffs.
func (s *InitialGraphSnapshotSource) Header() *pb.SnapshotHeader {
	return proto.CloneOf(s.header)
}

// EarliestDeadline is the minimum finite Vertex or Source expiry. The target
// uses its own application clock to decide liveness up to publication.
func (s *InitialGraphSnapshotSource) EarliestDeadline() time.Time { return s.earliestDeadline }

// VertexOnly reports that the verified graph body consists of ordered
// Vertex payloads, barriers and tombstones.
func (s *InitialGraphSnapshotSource) VertexOnly() bool { return s.graph.vertexOnly() }

// ProtectedEdges reports that incoming Edge effects consist of ordered
// barriers, tombstones and protected live Sources with any Reset first.
func (s *InitialGraphSnapshotSource) ProtectedEdges() bool { return s.protectedEdges }

// SupportsSeededMerge reports that the body's order supports a causal replay
// over an existing pinned generation.
func (s *InitialGraphSnapshotSource) SupportsSeededMerge() bool { return s.seededMerge }

// HasTombstones selects the causal merge even on an empty receiver.
func (s *InitialGraphSnapshotSource) HasTombstones() bool {
	return s.graph.VertexTombstones != 0 || s.graph.EdgeTombstones != 0 || s.graph.EdgeContributionTombstones != 0
}

func (c SnapshotGraphCounts) vertexOnly() bool {
	return c != (SnapshotGraphCounts{}) &&
		c == (SnapshotGraphCounts{Vertices: c.Vertices, VertexCausalBarriers: c.VertexCausalBarriers, VertexTombstones: c.VertexTombstones})
}

// Check verifies the original request's cancellation and captured authority.
// The target must call it again immediately before durable publication.
func (s *InitialGraphSnapshotSource) Check() error {
	if s == nil || s.stage == nil || !s.stage.replaying {
		return snapshotProtocolError("initial graph source is not sealed")
	}
	return checkSnapshotContext(s.stage.ctx)
}

// Replay visits one decoded frame at a time in its validated wire order.
// Edge must invoke the Source visitor synchronously and exactly once.
// Success includes consuming EOF and closing all spool scratch.
func (s *InitialGraphSnapshotSource) Replay(
	vertexBarrier func(graphcache.SnapshotVertexCausalBarrier[string]) error,
	edgeBarrier func(graphcache.SnapshotEdgeCausalBarrier[string]) error,
	vertexTombstone func(graphcache.SnapshotVertexTombstone[string]) error,
	edgeTombstone func(graphcache.SnapshotEdgeTombstone[string]) error,
	contributionTombstone func(graphcache.SnapshotEdgeContributionTombstone[string]) error,
	vertex func(graphcache.SnapshotVertex[string, *pb.Vertex]) error,
	edge func(graphcache.EdgeKey[string], bool, func(func(graphcache.SnapshotContribution) error) error) error,
) error {
	if err := s.Check(); err != nil {
		return err
	}
	if s.started || s.stage.index != 0 || s.stage.file == nil ||
		vertexBarrier == nil || edgeBarrier == nil || vertexTombstone == nil || edgeTombstone == nil ||
		contributionTombstone == nil || vertex == nil || edge == nil {
		return snapshotProtocolError("invalid initial graph replay")
	}
	s.started = true
	stage := s.stage
	for stage.Receive() {
		if stage.diagnostic != nil {
			stage.diagnostic.liveFramesRead++
		}
		switch e := stage.Msg().GetEntry().(type) {
		case *pb.SnapshotResponse_Header, *pb.SnapshotResponse_Footer:
			// Header, footer and frame counts were checked during capture.
		case *pb.SnapshotResponse_VertexCausalBarrier:
			barrier := e.VertexCausalBarrier
			if err := vertexBarrier(graphcache.SnapshotVertexCausalBarrier[string]{
				Key: barrier.GetKey(), HLC: snapshotHLC(barrier.GetHlc()),
			}); err != nil {
				return err
			}
		case *pb.SnapshotResponse_EdgeCausalBarrier:
			barrier := e.EdgeCausalBarrier
			if err := edgeBarrier(graphcache.SnapshotEdgeCausalBarrier[string]{
				Tail: barrier.GetTail(), Head: barrier.GetHead(), HLC: snapshotHLC(barrier.GetHlc()),
			}); err != nil {
				return err
			}
		case *pb.SnapshotResponse_VertexTombstone:
			marker := e.VertexTombstone
			if err := vertexTombstone(graphcache.SnapshotVertexTombstone[string]{
				Key: marker.GetKey(), HLC: snapshotHLC(marker.GetHlc()), Expiration: prototime.Expiration(marker.GetExpiration()),
			}); err != nil {
				return err
			}
		case *pb.SnapshotResponse_EdgeTombstone:
			marker := e.EdgeTombstone
			if err := edgeTombstone(graphcache.SnapshotEdgeTombstone[string]{
				Tail: marker.GetTail(), Head: marker.GetHead(),
				HLC: snapshotHLC(marker.GetHlc()), Expiration: prototime.Expiration(marker.GetExpiration()),
			}); err != nil {
				return err
			}
		case *pb.SnapshotResponse_EdgeContributionTombstone:
			marker := e.EdgeContributionTombstone
			key := graphcache.EdgeContributionKey[string]{Tail: marker.GetTail(), Head: marker.GetHead()}
			copy(key.ContribID[:], marker.GetContribId())
			if err := contributionTombstone(graphcache.SnapshotEdgeContributionTombstone[string]{
				EdgeContributionKey: key, HLC: snapshotHLC(marker.GetHlc()), Expiration: prototime.Expiration(marker.GetExpiration()),
			}); err != nil {
				return err
			}
		case *pb.SnapshotResponse_Vertex:
			value := e.Vertex.GetVertex()
			if err := vertex(graphcache.SnapshotVertex[string, *pb.Vertex]{
				Key: value.GetKey(), Value: value, Expiration: prototime.Expiration(value.GetExpiration()),
				HLC: snapshotHLC(e.Vertex.GetHlc()),
			}); err != nil {
				return err
			}
		case *pb.SnapshotResponse_Edge:
			se := e.Edge
			visited := false
			var sourceErr error
			err := edge(graphcache.EdgeKey[string]{Tail: se.GetTail(), Head: se.GetHead()}, se.GetNoEndpointCreation(),
				func(visit func(graphcache.SnapshotContribution) error) error {
					if visited || visit == nil {
						sourceErr = snapshotProtocolError("invalid initial graph Source visitor")
						return sourceErr
					}
					visited = true
					sourceErr = walkSnapshotEdgeRows(se, func(row snapshotEdgeRow) error {
						if err := stage.ctx.Err(); err != nil {
							return err
						}
						return visit(graphcache.SnapshotContribution{
							Weight: row.weight, Expiration: row.expiration, ContribID: row.contribID,
							HLC: row.hlc, DerivedAggregate: row.derivedAggregate,
						})
					})
					return sourceErr
				},
			)
			if err != nil {
				return err
			}
			if sourceErr != nil {
				return sourceErr
			}
			if !visited {
				return snapshotProtocolError("initial graph target skipped Edge Sources")
			}
		default:
			return snapshotProtocolError("unexpected initial graph frame %T", e)
		}
	}
	if err := stage.Err(); err != nil {
		return err
	}
	if stage.index != stage.frameCount || stage.file != nil {
		return snapshotProtocolError("incomplete initial graph replay")
	}
	if err := s.Check(); err != nil {
		return err
	}
	s.complete = true
	return nil
}

// initialGraphSnapshotEligibility records only scalar evidence during the
// existing validation pass. It never retains a frame or an identity set.
type initialGraphSnapshotEligibility struct {
	lastVertexBarrier string
	lastEdgeBarrier   graphcache.EdgeKey[string]
	lastVertexD4      string
	lastEdgeD4        graphcache.EdgeKey[string]
	lastSourceD4      graphcache.EdgeContributionKey[string]
	lastVertex        string
	earliestDeadline  time.Time
	ineligible        bool
	unsupportedEdge   bool
	ordinaryEdge      bool
}

func (s *initialGraphSnapshotEligibility) eligible(capture SnapshotInstallResult) bool {
	counts := capture.Graph
	return !s.ineligible && capture.Header.GetFormat() == pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1 &&
		(counts.VertexTombstones == 0 && counts.EdgeTombstones == 0 && counts.EdgeContributionTombstones == 0 ||
			s.supportsSeededMerge(counts))
}

func (s *initialGraphSnapshotEligibility) supportsSeededMerge(counts SnapshotGraphCounts) bool {
	return counts.vertexOnly() || s.supportsEdgeMerge(counts)
}

func (s *initialGraphSnapshotEligibility) supportsEdgeMerge(counts SnapshotGraphCounts) bool {
	return !s.unsupportedEdge && (counts.Edges != 0 || counts.EdgeCausalBarriers != 0 || counts.EdgeTombstones != 0 ||
		counts.EdgeContributionTombstones != 0)
}

func (s *initialGraphSnapshotEligibility) vertexTombstone(key string) {
	if key <= s.lastVertexD4 {
		s.ineligible = true
		return
	}
	s.lastVertexD4 = key
}

func (s *initialGraphSnapshotEligibility) vertexBarrier(key string) {
	if key <= s.lastVertexBarrier {
		s.ineligible = true
		return
	}
	s.lastVertexBarrier = key
}

func (s *initialGraphSnapshotEligibility) edgeBarrier(tail, head string) {
	last := s.lastEdgeBarrier
	if tail < last.Tail || tail == last.Tail && head <= last.Head {
		s.ineligible = true
		return
	}
	s.lastEdgeBarrier = graphcache.EdgeKey[string]{Tail: tail, Head: head}
}

func (s *initialGraphSnapshotEligibility) edgeTombstone(tail, head string) {
	last := s.lastEdgeD4
	if tail < last.Tail || tail == last.Tail && head <= last.Head {
		s.ineligible = true
		return
	}
	s.lastEdgeD4 = graphcache.EdgeKey[string]{Tail: tail, Head: head}
}

func (s *initialGraphSnapshotEligibility) contributionTombstone(key graphcache.EdgeContributionKey[string]) {
	last := s.lastSourceD4
	if key.Tail < last.Tail || key.Tail == last.Tail && (key.Head < last.Head ||
		key.Head == last.Head && bytes.Compare(key.ContribID[:], last.ContribID[:]) <= 0) {
		s.ineligible = true
		return
	}
	s.lastSourceD4 = key
}

func (s *initialGraphSnapshotEligibility) expiration(deadline time.Time) {
	if !deadline.IsZero() && (s.earliestDeadline.IsZero() || deadline.Before(s.earliestDeadline)) {
		s.earliestDeadline = deadline
	}
}

func (s *initialGraphSnapshotEligibility) vertex(key string, stamp *pb.HLCTimestamp, expiration time.Time) {
	if s.ineligible {
		return
	}
	// The compatibility receiver also accepts older unordered Vertex frames.
	if key <= s.lastVertex {
		s.ineligible = true
		return
	}
	if stamp != nil {
		if _, err := snapshotFloorHLC(stamp); err != nil {
			s.ineligible = true
			return
		}
	}
	s.lastVertex = key
	s.expiration(expiration)
}

func (s *initialGraphSnapshotEligibility) source(row snapshotEdgeRow, first bool) {
	if row.contribID.IsZero() && !first {
		s.unsupportedEdge = true
	}
	if row.derivedAggregate {
		s.ineligible = true
	}
	if !s.ineligible {
		s.expiration(row.expiration)
	}
}
