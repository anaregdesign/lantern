package dataruntime

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/lantern/server/replication"
)

var errGraphSnapshotNeedsMerge = errors.New("GraphOnly Snapshot requires a causal merge")
var errGraphSnapshotBaseChanged = errors.New("GraphOnly Snapshot seed changed")

type initialTarpGraphSnapshot struct {
	at                   time.Time
	vertexDeadline       time.Time
	edgeSourceDeadline   time.Time
	tombstones           bool
	seededMerge          bool
	wireOrderMerge       bool
	rows                 *graphstore.Rows[string, *pb.Vertex]
	target               *graphstore.Generation
	stage                *graphcache.InitialGraphSnapshot[string, *pb.Vertex]
	vertexMerge          *graphcache.VertexGraphSnapshot[string, *pb.Vertex]
	coldBase             *graphcache.ColdVertexSnapshotBase
	graph                *graphcache.GraphCache[string, *pb.Vertex]
	sealedDetached       *graphcache.GraphOnlyDetachedProjection[string, *pb.Vertex]
	header               *pb.SnapshotHeader
	originSource         *replication.GraphSnapshotOriginSource
	pendingAdds          snapshotAddOwners
	supersedesAdds       bool
	coveredAddRepairs    int
	allowDescriptorReuse bool
	recaptureSeed        bool
	retryRevision        uint64
	searchIndexErr       error
}

func (i *initialTarpGraphSnapshot) coversPendingAdd(ctx context.Context, origin hlc.NodeID, seq uint64, stamp hlc.Timestamp, _ originRow) (bool, error) {
	if hlcFromProto(i.header.GetCutoffHlc()).Less(stamp) {
		return false, nil
	}
	if i.originSource != nil {
		cutoff, found, err := i.originSource.Point(ctx, origin)
		return found && cutoff.LastSeq >= seq, err
	}
	return i.header.GetCutoffSeqPerOrigin()[hex.EncodeToString(origin[:])] >= seq, nil
}

// certifyColdBase runs without the serving Snapshot fence. The final
// reservation must still match the verified active revision.
func (i *initialTarpGraphSnapshot) certifyColdBase(ctx context.Context, db *graphstore.DB, live *graphcache.GraphCache[string, *pb.Vertex]) (err error) {
	sparseNamespace := i.header.GetNamespaceFormat() != "" && live.OmitsPermanentIsolatedVertices()
	if !i.seededMerge && !sparseNamespace {
		return nil
	}
	view, err := db.Read()
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, view.Close()) }()
	empty, err := view.Rows().EmptyGraph(ctx)
	if err != nil {
		return err
	}
	// The empty namespaced receiver can rebuild its selected generation
	// from the same positive cut proof used by a seeded merge.
	if empty && !sparseNamespace || !empty && !i.seededMerge {
		return nil
	}
	if len(i.pendingAdds) != 0 {
		i.coldBase, err = live.CertifyColdVertexSnapshotBaseOverAdds(ctx, i.rows, view, i.pendingAdds)
		return err
	}
	i.coldBase, err = live.CertifyColdVertexSnapshotBase(ctx, i.rows, view)
	return err
}

// begin runs under the application publication gate, so an active write
// cannot race the emptiness proof and the reservation of a hidden generation.
func (i *initialTarpGraphSnapshot) begin(ctx context.Context, db *graphstore.DB, at time.Time) error {
	i.at = at
	elapsedVertex := !i.vertexDeadline.IsZero() && !i.at.Before(i.vertexDeadline)
	elapsedEdge := !i.edgeSourceDeadline.IsZero() && !i.at.Before(i.edgeSourceDeadline)
	view, err := db.Read()
	if err != nil {
		return err
	}
	retriesExactCut := i.retryRevision != 0 && i.retryRevision == view.Revision
	requiresCertifiedSeed := i.recaptureSeed && (i.allowDescriptorReuse || i.retryRevision != 0) && !i.supersedesAdds
	if requiresCertifiedSeed && (!i.coldBase.CanRebuildSelectedProjection(view) || i.retryRevision != 0 && !retriesExactCut) {
		if err := view.Close(); err != nil {
			return err
		}
		return errGraphSnapshotBaseChanged
	}
	empty, err := view.Rows().EmptyGraph(ctx)
	eligible := empty
	var cold *graphcache.ColdVertexSnapshotBase
	if err == nil && i.wireOrderMerge {
		cold = i.coldBase
		eligible = cold.CanRebuildSelectedProjection(view) && (i.allowDescriptorReuse || retriesExactCut)
	} else if err == nil && !empty && i.seededMerge {
		if i.coldBase.Matches(view) {
			cold, eligible = i.coldBase, true
		} else {
			eligible, err = view.Rows().VertexOnlyGraph(ctx)
		}
	}
	if err = errors.Join(err, view.Close()); err != nil {
		return err
	}
	if len(i.pendingAdds) != 0 && cold == nil {
		return publicationGapError()
	}
	if !eligible {
		return errGraphSnapshotNeedsMerge
	}
	target, err := db.BeginSnapshotGenerationContext(ctx)
	if err != nil {
		return err
	}
	if i.wireOrderMerge {
		i.vertexMerge, eligible, err = graphcache.BeginVertexGraphSnapshotInWireOrder(ctx, i.rows, target, i.at, cold)
	} else if empty && !i.tombstones && !elapsedVertex && !elapsedEdge {
		i.stage, eligible, err = graphcache.BeginInitialGraphSnapshot(ctx, i.rows, target, i.at)
	} else {
		i.vertexMerge, eligible, err = graphcache.BeginVertexGraphSnapshot(ctx, i.rows, target, i.at, cold)
	}
	if err != nil || !eligible {
		target.Abort()
		if requiresCertifiedSeed && (err == nil || errors.Is(err, graphstore.ErrGenerationChanged)) {
			return errGraphSnapshotBaseChanged
		}
		if err != nil {
			return err
		}
		return errGraphSnapshotNeedsMerge
	}
	i.target = target
	return nil
}

func (i *initialTarpGraphSnapshot) replay(
	source *replication.InitialGraphSnapshotSource, live *graphcache.GraphCache[string, *pb.Vertex],
) error {
	if i.vertexMerge == nil {
		if err := source.Replay(i.stage.VertexCausalBarrier, i.stage.EdgeCausalBarrier,
			func(graphcache.SnapshotVertexTombstone[string]) error { return graphstore.ErrInvalidRow },
			func(graphcache.SnapshotEdgeTombstone[string]) error { return graphstore.ErrInvalidRow },
			func(graphcache.SnapshotEdgeContributionTombstone[string]) error { return graphstore.ErrInvalidRow },
			i.stage.Vertex, i.stage.Edge); err != nil {
			return err
		}
		return i.stage.Finish()
	}
	if err := i.vertexMerge.Seed(live); err != nil {
		return err
	}
	err := source.Replay(
		i.vertexMerge.VertexCausalBarrier,
		i.vertexMerge.EdgeCausalBarrier,
		i.vertexMerge.VertexTombstone,
		i.vertexMerge.EdgeTombstone,
		i.vertexMerge.EdgeContributionTombstone,
		i.vertexMerge.Vertex,
		i.vertexMerge.Edge,
	)
	if err != nil {
		return err
	}
	return i.vertexMerge.Finish()
}

// projectionEvidence checks the exact reserved old cut. Descriptor reuse
// keeps its own shape proof. A covered WAL-only Add changes no rows, so its
// fully certified old Graph can be retired after the selector as well.
// A protected Source can use the same replacement with its own exact proof.
// A checked detached retry can rebuild at its proved prior revision, with a
// new reservation and its own staged proof.
func (i *initialTarpGraphSnapshot) projectionEvidence(ctx context.Context) (compareGraph bool, covered *graphcache.CoveredSnapshotAddReuse, rebuild bool, err error) {
	if i.graph != nil || i.coldBase == nil || !i.allowDescriptorReuse && i.coveredAddRepairs == 0 && i.retryRevision == 0 {
		return false, nil, false, nil
	}
	base, err := i.target.PinBase(ctx)
	if err != nil {
		return false, nil, false, err
	}
	clean := i.coldBase.CanReuseDescriptors(base)
	canRebuild := i.coldBase.CanRebuildSelectedProjection(base)
	if i.retryRevision != 0 {
		return false, nil, canRebuild && base.Revision == i.retryRevision && len(i.pendingAdds) == 0, base.Close()
	}
	if i.wireOrderMerge {
		return false, nil, canRebuild && !i.supersedesAdds && len(i.pendingAdds) == 0, base.Close()
	}
	if i.coveredAddRepairs != 0 {
		if len(i.pendingAdds) == 0 {
			return false, nil, canRebuild, base.Close()
		}
		if i.coldBase.CanRebuildCoveredAddProjection(base) {
			return false, nil, true, base.Close()
		}
	}
	if !i.allowDescriptorReuse {
		return false, nil, false, base.Close()
	}
	covered = i.coldBase.CoveredAddReuse(base, i.at)
	return covered != nil || clean, covered, canRebuild && !i.supersedesAdds && len(i.pendingAdds) == 0, base.Close()
}

// An ordinary install can reserve a newer empty or Vertex-only cut after
// the preliminary cold proof. The completed builder already owns the
// seed from this reservation. Prove it again for a full selected rebuild
// without claiming that any old descriptor or Source fold is reusable.
func (i *initialTarpGraphSnapshot) recertifySelectedRebuildBase(ctx context.Context, live *graphcache.GraphCache[string, *pb.Vertex]) (_ bool, err error) {
	if i.stage == nil && i.vertexMerge == nil || i.graph != nil || !i.allowDescriptorReuse ||
		i.supersedesAdds || i.retryRevision != 0 || len(i.pendingAdds) != 0 ||
		i.header.GetNamespaceFormat() == "" ||
		!live.OmitsPermanentIsolatedVertices() {
		return false, nil
	}
	base, err := i.target.PinBase(ctx)
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, base.Close()) }()
	if i.coldBase.Matches(base) {
		return false, nil
	}
	eligible, err := base.Rows().VertexOnlyGraph(ctx)
	if err != nil || !eligible {
		return false, err
	}
	certificate, err := live.CertifyColdVertexSnapshotBase(ctx, i.rows, base)
	if err != nil || !certificate.CanRebuildSelectedProjection(base) {
		return false, err
	}
	i.coldBase = certificate
	return true, nil
}

// InstallInitialGraphSnapshot stages an eligible sealed image directly when
// the receiver is empty or with a checked active cut and ordered merge
// effects. The application sample governs the hidden cut.
func (s *Executor) InstallInitialGraphSnapshot(ctx context.Context, source *replication.InitialGraphSnapshotSource) (installed bool, searchIndexErr, err error) {
	if s.runtime == nil || s.runtime.tarp == nil || s.runtime.ReceiptsEnabled() || !s.runtime.graph.SupportsMutationStaging() {
		return false, nil, nil
	}
	if err := source.Check(); err != nil {
		return false, nil, err
	}
	if err := s.storageFault(); err != nil {
		return false, nil, err
	}
	header := source.Header()
	if header.GetNamespaceFormat() != s.namespaceFormat {
		return false, nil, nil
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		return false, nil, err
	}
	initial := &initialTarpGraphSnapshot{
		vertexDeadline: source.EarliestVertexDeadline(), edgeSourceDeadline: source.EarliestEdgeSourceDeadline(),
		tombstones: source.HasTombstones(), rows: rows,
		seededMerge:    source.SupportsSeededMerge(),
		wireOrderMerge: source.RequiresWireOrderMerge(),
		header:         header,
		originSource:   source.Origins(),
	}
	s.replicationCutMu.RLock()
	owners, covered, err := s.coveredSnapshotAddRepairs(ctx, initial.coversPendingAdd)
	s.replicationCutMu.RUnlock()
	if err != nil {
		return false, nil, err
	}
	if covered {
		initial.pendingAdds = owners
	}
	if err := initial.certifyColdBase(ctx, s.runtime.tarp.db, s.runtime.graph); err != nil {
		return false, nil, err
	}
	// A healthy publication can move the active cut while the first census
	// is pinned, leaving the attempt without a preliminary certificate.
	// The certified profile recaptures once in either case.
	initial.recaptureSeed = initial.seededMerge &&
		header.GetFormat() == pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1 &&
		header.GetNamespaceFormat() != "" && s.runtime.graph.UsesSettledUnprojectedEdgeHeaders()
	if len(initial.pendingAdds) != 0 {
		if initial.coldBase == nil {
			return false, nil, publicationGapError()
		}
		found, err := source.ContainsProtectedSources(len(initial.pendingAdds), func(edge graphcache.EdgeKey[string], actual graphcache.SnapshotContribution) bool {
			owner, required := initial.pendingAdds[graphcache.EdgeContributionKey[string]{Tail: edge.Tail, Head: edge.Head, ContribID: actual.ContribID}]
			if !required {
				return false
			}
			_, want, _ := owner.Source()
			return want.Source.Equal(graphstore.Source{
				Weight: actual.Weight, Expiration: actual.Expiration, HLC: actual.HLC, DerivedAggregate: actual.DerivedAggregate,
			})
		})
		if err != nil {
			return false, nil, err
		}
		if !found {
			return false, nil, publicationGapError()
		}
	}
	finish, err := s.beginSnapshotInstallChecked(ctx, source.Check, initial)
	if errors.Is(err, errGraphSnapshotBaseChanged) {
		// Begin failed before replay and released both latches. Certify the
		// current bounded seed on a new pin using the original sealed source.
		if err := source.Check(); err != nil {
			return false, nil, err
		}
		if err := initial.certifyColdBase(ctx, s.runtime.tarp.db, s.runtime.graph); err != nil {
			return false, nil, err
		}
		if initial.coldBase == nil {
			return false, nil, publicationGapError()
		}
		finish, err = s.beginSnapshotInstallChecked(ctx, source.Check, initial)
		if errors.Is(err, errGraphSnapshotBaseChanged) || errors.Is(err, errGraphSnapshotNeedsMerge) {
			return false, nil, publicationGapError()
		}
	}
	if errors.Is(err, errGraphSnapshotNeedsMerge) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	defer initial.target.Abort()
	if initial.vertexMerge != nil {
		defer func() { err = errors.Join(err, initial.vertexMerge.Close()) }()
	}
	defer func() {
		if finish != nil {
			_ = finish(false)
		}
	}()
	if header.GetRetiredD4Section().GetCount() != 0 {
		if err := initial.target.MergeRetiredD4(ctx, source.RetiredD4(ctx)); err != nil {
			return false, nil, err
		}
	}
	if err := initial.replay(source, s.runtime.graph); err != nil {
		return false, nil, err
	}
	if err := source.Check(); err != nil {
		return false, nil, err
	}
	if err := s.applyGraphSnapshotWatermarks(ctx, header, initial.originSource); err != nil {
		return false, nil, err
	}
	complete := finish
	finish = nil
	if err := complete(true); err != nil {
		return false, nil, err
	}
	return true, initial.searchIndexErr, nil
}

// InstallLiveGraphSnapshot owns checked replay and selection for a certified
// GraphOnly receiver. The transport lends only its sealed, one-use source.
func (s *Executor) InstallLiveGraphSnapshot(ctx context.Context, source *replication.InitialGraphSnapshotSource) (searchIndexErr, err error) {
	if s.runtime == nil || s.runtime.tarp == nil || s.runtime.ReceiptsEnabled() {
		return nil, errors.New("live GraphOnly Snapshot requires a native GraphOnly serving runtime")
	}
	finish, err := s.beginSnapshotInstallChecked(ctx, func() error { return source.CheckLive(ctx) }, nil)
	if err != nil {
		return nil, err
	}
	graph := s.runtime.graph
	var vertexReplay *graphcache.StoredSnapshotVertexReplay[string, *pb.Vertex]
	defer func() {
		if vertexReplay != nil {
			if closeErr := vertexReplay.Close(); closeErr != nil {
				err = errors.Join(err, closeErr)
			}
		}
		if finish != nil {
			_ = finish(false)
		}
	}()
	if !replication.SnapshotReplayEdgeFloorsOnly(ctx) {
		vertexReplay, err = graph.BeginStoredSnapshotVertexReplay(ctx)
		if err != nil {
			return nil, err
		}
		if vertexReplay == nil {
			return nil, graphstore.ErrGenerationChanged
		}
	}
	source.RecordLivePhase(replication.LiveGraphSnapshotReplay)
	graph.BeginSearchIndexRecovery()
	if err := replayLiveGraphSnapshot(source, graph, vertexReplay); err != nil {
		return nil, err
	}
	if vertexReplay != nil {
		closeErr := vertexReplay.Close()
		vertexReplay = nil
		if closeErr != nil {
			return nil, closeErr
		}
	}
	source.RecordLivePhase(replication.LiveGraphSnapshotSearchRebuild)
	searchIndexErr = graph.CompleteSearchIndexRecovery()
	if err := source.Check(); err != nil {
		return nil, err
	}
	source.RecordLivePhase(replication.LiveGraphSnapshotWatermarks)
	if err := s.applyGraphSnapshotWatermarks(ctx, source.Header(), source.Origins()); err != nil {
		return nil, err
	}
	if err := source.Check(); err != nil {
		return nil, err
	}
	source.RecordLivePhase(replication.LiveGraphSnapshotFinish)
	complete := finish
	finish = nil
	if err := complete(true); err != nil {
		return nil, err
	}
	return searchIndexErr, nil
}

func (s *Executor) applyGraphSnapshotWatermarks(ctx context.Context, header *pb.SnapshotHeader, origins *replication.GraphSnapshotOriginSource) error {
	stamp := hlcFromProto(header.GetCutoffHlc())
	if origins != nil {
		return s.ApplySnapshotOriginWatermarks(ctx, origins, stamp)
	}
	return s.ApplySnapshotWatermarks(header.GetCutoffSeqPerOrigin(), stamp)
}

func replayLiveGraphSnapshot(
	source *replication.InitialGraphSnapshotSource,
	graph *graphcache.GraphCache[string, *pb.Vertex],
	vertexReplay *graphcache.StoredSnapshotVertexReplay[string, *pb.Vertex],
) error {
	return source.Replay(
		func(row graphcache.SnapshotVertexCausalBarrier[string]) error {
			if vertexReplay == nil {
				return graphstore.ErrGenerationChanged
			}
			return vertexReplay.ApplyBarrier(row.Key, row.HLC)
		},
		func(row graphcache.SnapshotEdgeCausalBarrier[string]) error {
			graph.ApplyEdgeCausalBarrierHLC(row.Tail, row.Head, row.HLC)
			return nil
		},
		func(row graphcache.SnapshotVertexTombstone[string]) error {
			if vertexReplay == nil {
				return graphstore.ErrGenerationChanged
			}
			return vertexReplay.ApplyTombstone(row.Key, row.HLC, row.Expiration)
		},
		func(row graphcache.SnapshotEdgeTombstone[string]) error {
			graph.ApplySnapshotEdgeTombstoneHLC(row.Tail, row.Head, row.HLC, row.Expiration)
			return nil
		},
		func(row graphcache.SnapshotEdgeContributionTombstone[string]) error {
			if err := graph.ApplySnapshotEdgeContributionTombstoneHLC(row.EdgeContributionKey, row.HLC, row.Expiration); err != nil {
				return connect.NewError(connect.CodeInternal, fmt.Errorf("snapshot: apply edge contribution tombstone: %w", err))
			}
			return nil
		},
		func(row graphcache.SnapshotVertex[string, *pb.Vertex]) error {
			if vertexReplay == nil {
				return graphstore.ErrGenerationChanged
			}
			return vertexReplay.Put(row.Key, row.Value, row.Expiration, row.HLC)
		},
		func(key graphcache.EdgeKey[string], protected bool, visit func(func(graphcache.SnapshotContribution) error) error) error {
			return visit(func(row graphcache.SnapshotContribution) error {
				applyLiveSnapshotEdgeSource(graph, key, protected, row)
				return nil
			})
		},
	)
}

func applyLiveSnapshotEdgeSource(graph *graphcache.GraphCache[string, *pb.Vertex], key graphcache.EdgeKey[string], protected bool, row graphcache.SnapshotContribution) {
	switch {
	case protected:
		items := []graphcache.EdgeItem[string]{{Tail: key.Tail, Head: key.Head, Weight: row.Weight,
			Expiration: row.Expiration, ContribID: row.ContribID, DerivedAggregate: row.DerivedAggregate, NoEndpointCreation: true}}
		if row.ContribID.IsZero() {
			graph.PutEdgesWithExpirationHLCOutcomes(items, row.HLC)
		} else {
			graph.AddEdgesWithExpirationContribHLC(items, row.HLC)
		}
	case row.DerivedAggregate:
		graph.PutEdgeDerivedAggregateWithExpirationHLC(key.Tail, key.Head, row.Weight, row.Expiration, row.HLC)
	case row.ContribID.IsZero():
		graph.PutEdgeWithExpirationHLC(key.Tail, key.Head, row.Weight, row.Expiration, row.HLC)
	default:
		graph.AddEdgeWithExpirationContribHLC(key.Tail, key.Head, row.Weight, row.Expiration, row.ContribID, row.HLC)
	}
}
