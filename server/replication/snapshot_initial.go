package replication

import (
	"bytes"
	"context"
	"io"
	"math"
	"sync/atomic"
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

// GraphSnapshotTarget owns a certified runtime's checked live replay when
// the sealed image cannot take the initial install. A live attempt cannot
// decline or publish without completing replay on the original authority.
type GraphSnapshotTarget interface {
	InitialGraphSnapshotTarget
	InstallLiveGraphSnapshot(context.Context, *InitialGraphSnapshotSource) (searchIndexErr, err error)
}

// InitialGraphSnapshotSource is the one-use replay of a sealed, validated
// GraphOnly image. A hidden target may decline before replay; a certified
// live target then borrows the same spool via a new cursor.
type InitialGraphSnapshotSource struct {
	stage              *graphSnapshotStage
	header             *pb.SnapshotHeader
	vertexDeadline     time.Time
	edgeSourceDeadline time.Time
	graph              SnapshotGraphCounts
	protectedEdges     bool
	seededMerge        bool
	wireOrderMerge     bool
	started            bool
	complete           bool
	liveEffects        *atomic.Bool
}

// LiveGraphSnapshotPhase names local diagnostic boundaries in checked replay.
type LiveGraphSnapshotPhase string

const (
	LiveGraphSnapshotReplay        LiveGraphSnapshotPhase = "live_replay"
	LiveGraphSnapshotSearchRebuild LiveGraphSnapshotPhase = "index_rebuild"
	LiveGraphSnapshotWatermarks    LiveGraphSnapshotPhase = "watermarks"
	LiveGraphSnapshotFinish        LiveGraphSnapshotPhase = "verified_finish"
)

// RecordLivePhase keeps receiver diagnostics on the borrowed source. Visiting
// a Graph effect or attempting the Origin handoff makes a failed attempt
// ineligible for the no-write retry; diagnostic admission alone does not.
func (s *InitialGraphSnapshotSource) RecordLivePhase(phase LiveGraphSnapshotPhase) {
	if s == nil || s.stage == nil || s.liveEffects == nil {
		return
	}
	if phase == LiveGraphSnapshotWatermarks {
		s.liveEffects.Store(true)
	}
	if diagnostic := s.stage.diagnostic; diagnostic != nil {
		if phase == LiveGraphSnapshotReplay {
			diagnostic.liveStarted = true
		}
		diagnostic.enter(string(phase))
	}
}

// Header returns a detached copy of the validated publication cutoffs.
func (s *InitialGraphSnapshotSource) Header() *pb.SnapshotHeader {
	return proto.CloneOf(s.header)
}

// Origins borrows the verified counted cutoff section for this native
// attempt. Inline legacy snapshots carry their cutoffs only in Header.
func (s *InitialGraphSnapshotSource) Origins() *GraphSnapshotOriginSource {
	if s == nil || s.stage == nil {
		return nil
	}
	return s.stage.origins
}

// EarliestVertexDeadline is the minimum finite incoming Vertex expiry.
func (s *InitialGraphSnapshotSource) EarliestVertexDeadline() time.Time { return s.vertexDeadline }

// EarliestEdgeSourceDeadline is the minimum finite incoming Edge Source expiry.
func (s *InitialGraphSnapshotSource) EarliestEdgeSourceDeadline() time.Time {
	return s.edgeSourceDeadline
}

// ProtectedEdges reports that incoming Edge effects consist of ordered
// barriers, tombstones and protected Sources.
func (s *InitialGraphSnapshotSource) ProtectedEdges() bool { return s.protectedEdges }

// SupportsSeededMerge reports that the body's order supports a causal replay
// over an existing pinned generation.
func (s *InitialGraphSnapshotSource) SupportsSeededMerge() bool { return s.seededMerge }

// RequiresWireOrderMerge reports that the sealed body needs the detached
// compatibility merge, which reads prior effects in original wire order.
func (s *InitialGraphSnapshotSource) RequiresWireOrderMerge() bool { return s.wireOrderMerge }

// HasTombstones selects the causal merge even on an empty receiver.
func (s *InitialGraphSnapshotSource) HasTombstones() bool {
	return s.graph.VertexTombstones != 0 || s.graph.EdgeTombstones != 0 || s.graph.EdgeContributionTombstones != 0
}

func (c SnapshotGraphCounts) vertexOnly() bool {
	// An empty donor can still advance Origin progress. Seed from the
	// certified receiver so that the Snapshot preserves its Graph.
	return c == (SnapshotGraphCounts{Vertices: c.Vertices, VertexCausalBarriers: c.VertexCausalBarriers, VertexTombstones: c.VertexTombstones})
}

// Check verifies the original request's cancellation and captured authority.
// The target must call it again immediately before durable publication.
func (s *InitialGraphSnapshotSource) Check() error {
	if s == nil || s.stage == nil || !s.stage.replaying {
		return snapshotProtocolError("initial graph source is not sealed")
	}
	return checkSnapshotContext(s.stage.ctx)
}

// CheckLive binds the sealed cursor to the checked install's scope and
// first-effect witness; a hidden cursor cannot be used for live publication.
func (s *InitialGraphSnapshotSource) CheckLive(ctx context.Context) error {
	if s == nil || s.liveEffects == nil || ctx.Value(snapshotReplayKey{}) != s.liveEffects ||
		SnapshotReplayEdgeFloorsOnly(ctx) != s.graph.edgesOnlyFloors() {
		return snapshotProtocolError("live graph source does not match the install attempt")
	}
	return s.Check()
}

// ContainsProtectedSources reports whether matches accepts the required number
// of identified protected Adds. The sealed body has already proved uniqueness
// by (Edge, ContribID), including across parts, so no seen set is needed.
// A ReaderAt cursor leaves replay position and ownership intact.
func (s *InitialGraphSnapshotSource) ContainsProtectedSources(
	remaining int, matches func(graphcache.EdgeKey[string], graphcache.SnapshotContribution) bool,
) (bool, error) {
	if err := s.Check(); err != nil {
		return false, err
	}
	stage := s.stage
	if s.started || stage.index != 0 || stage.file == nil || stage.bytes > math.MaxInt64 || remaining < 0 || matches == nil {
		return false, snapshotProtocolError("invalid sealed Snapshot Source proof")
	}
	reader := io.NewSectionReader(stage.file, 0, int64(stage.bytes))
	probe := graphSnapshotStage{ctx: stage.ctx, maxFrameBytes: stage.maxFrameBytes, bytes: stage.bytes, raw: stage.raw}
	defer func() { stage.raw = probe.raw }()
	for remaining > 0 && probe.index < stage.frameCount {
		if err := s.Check(); err != nil {
			return false, err
		}
		if !probe.readStagedFrame(reader) {
			return false, probe.Err()
		}
		edge := probe.Msg().GetEdge()
		if edge == nil || !edge.GetNoEndpointCreation() {
			continue
		}
		key := graphcache.EdgeKey[string]{Tail: edge.GetTail(), Head: edge.GetHead()}
		if err := walkSnapshotEdgeRows(edge, func(row snapshotEdgeRow) error {
			if remaining > 0 && !row.contribID.IsZero() && matches(key, row.snapshotContribution()) {
				remaining--
			}
			return nil
		}); err != nil {
			return false, err
		}
	}
	if err := s.Check(); err != nil {
		return false, err
	}
	return remaining == 0, nil
}

func (row snapshotEdgeRow) snapshotContribution() graphcache.SnapshotContribution {
	return graphcache.SnapshotContribution{
		Weight: row.weight, Expiration: row.expiration, ContribID: row.contribID,
		HLC: row.hlc, DerivedAggregate: row.derivedAggregate,
	}
}

// Replay visits one decoded frame at a time in its validated wire order.
// Edge must invoke the Source visitor synchronously and exactly once.
// Success consumes EOF and closes graph scratch. The publisher still owns
// completion of the counted Origin section, if present.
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
	var first uint64
	if s.liveEffects != nil {
		first = 1 // The sealed header was read before live admission.
	}
	if s.started || s.stage.index != first || s.stage.file == nil ||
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
		if s.liveEffects != nil {
			if err := s.Check(); err != nil {
				return err
			}
			switch stage.Msg().GetEntry().(type) {
			case *pb.SnapshotResponse_Header, *pb.SnapshotResponse_Footer:
			default:
				s.liveEffects.Store(true)
			}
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
					sourceErr = s.walkEdgeParts(se, func(row snapshotEdgeRow) error {
						if err := stage.ctx.Err(); err != nil {
							return err
						}
						return visit(row.snapshotContribution())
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

// walkEdgeParts visits the already validated consecutive parts without holding
// the Sources of the full Edge or advancing beyond its terminating frame.
func (s *InitialGraphSnapshotSource) walkEdgeParts(edge *pb.SnapshotEdge, visit func(snapshotEdgeRow) error) error {
	stage := s.stage
	for {
		if err := walkSnapshotEdgeRows(edge, visit); err != nil {
			return err
		}
		if edge.GetSourcePart() == 0 || edge.GetLastSourcePart() {
			return nil
		}
		if !stage.Receive() {
			if err := stage.Err(); err != nil {
				return err
			}
			return snapshotProtocolError("incomplete staged Snapshot Edge Source sequence")
		}
		if stage.diagnostic != nil {
			stage.diagnostic.liveFramesRead++
		}
		if s.liveEffects != nil {
			if err := s.Check(); err != nil {
				return err
			}
		}
		edge = stage.Msg().GetEdge()
	}
}

// initialGraphSnapshotEligibility records only scalar evidence during the
// existing validation pass. It never retains a frame or an identity set.
type initialGraphSnapshotEligibility struct {
	lastVertexBarrier  string
	lastEdgeBarrier    graphcache.EdgeKey[string]
	lastVertexD4       string
	lastEdgeD4         graphcache.EdgeKey[string]
	lastSourceD4       graphcache.EdgeContributionKey[string]
	lastVertex         string
	vertexDeadline     time.Time
	edgeSourceDeadline time.Time
	ineligible         bool
	unordered          bool
	ordinaryEdge       bool
}

func (s *initialGraphSnapshotEligibility) eligible(capture SnapshotInstallResult) bool {
	return !s.ineligible && (s.orderedV1(capture) || s.wireOrderMerge(capture))
}

func (s *initialGraphSnapshotEligibility) orderedV1(capture SnapshotInstallResult) bool {
	return !s.unordered && capture.Header.GetFormat() == pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1
}

func (s *initialGraphSnapshotEligibility) wireOrderMerge(capture SnapshotInstallResult) bool {
	format := capture.Header.GetFormat()
	if s.orderedV1(capture) || !graphOnlySnapshotFormat(format) || s.ordinaryEdge || capture.Header.GetNamespaceFormat() == "" {
		return false
	}
	// Wire-order replay accepts the full validated V1 body on a certified
	// receiver seed, including Vertex-only and floor-only effects.
	return capture.Graph.Edges != 0 || capture.Graph.edgesOnlyFloors() || format == pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1 &&
		capture.Graph != (SnapshotGraphCounts{})
}

func (c SnapshotGraphCounts) hasEdgeEffects() bool {
	return c.Edges != 0 || c.EdgeCausalBarriers != 0 || c.EdgeTombstones != 0 || c.EdgeContributionTombstones != 0
}

func (s *initialGraphSnapshotEligibility) vertexTombstone(key string) {
	if key <= s.lastVertexD4 {
		s.unordered = true
	}
	s.lastVertexD4 = key
}

func (s *initialGraphSnapshotEligibility) vertexBarrier(key string) {
	if key <= s.lastVertexBarrier {
		s.unordered = true
	}
	s.lastVertexBarrier = key
}

func (s *initialGraphSnapshotEligibility) edgeBarrier(tail, head string) {
	last := s.lastEdgeBarrier
	if tail < last.Tail || tail == last.Tail && head <= last.Head {
		s.unordered = true
	}
	s.lastEdgeBarrier = graphcache.EdgeKey[string]{Tail: tail, Head: head}
}

func (s *initialGraphSnapshotEligibility) edgeTombstone(tail, head string) {
	last := s.lastEdgeD4
	if tail < last.Tail || tail == last.Tail && head <= last.Head {
		s.unordered = true
	}
	s.lastEdgeD4 = graphcache.EdgeKey[string]{Tail: tail, Head: head}
}

func (s *initialGraphSnapshotEligibility) contributionTombstone(key graphcache.EdgeContributionKey[string]) {
	last := s.lastSourceD4
	if key.Tail < last.Tail || key.Tail == last.Tail && (key.Head < last.Head ||
		key.Head == last.Head && bytes.Compare(key.ContribID[:], last.ContribID[:]) <= 0) {
		s.unordered = true
	}
	s.lastSourceD4 = key
}

func earliestSnapshotDeadline(earliest, deadline time.Time) time.Time {
	if !deadline.IsZero() && (earliest.IsZero() || deadline.Before(earliest)) {
		return deadline
	}
	return earliest
}

func (s *initialGraphSnapshotEligibility) vertex(key string, stamp *pb.HLCTimestamp, expiration time.Time) {
	if s.ineligible {
		return
	}
	// The compatibility receiver also accepts older unordered Vertex frames.
	if key <= s.lastVertex {
		s.unordered = true
	}
	if stamp != nil {
		if _, err := snapshotFloorHLC(stamp); err != nil {
			s.ineligible = true
			return
		}
	}
	s.lastVertex = key
	s.vertexDeadline = earliestSnapshotDeadline(s.vertexDeadline, expiration)
}
