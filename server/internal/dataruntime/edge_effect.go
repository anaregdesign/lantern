package dataruntime

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/prototime"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var (
	errPendingEdgeAddRepair        = errors.New("mutation overlaps an unrepaired Edge Add")
	errPendingGraphFirstEdgeRepair = errors.New("mutation overlaps an unrepaired graph-first Edge write")
	errPendingVertexEndpointRepair = errors.New("Edge endpoint overlaps an unrepaired Vertex write")
	errReceiptEdgeAddPreimage      = errors.New("receipt runtime requires a proved Edge Add publication cut")
)

// No endpoint capacity is consumed by an immutable Edge-only effect.
func (s *Executor) checkEdgeEndpointCapacity(count int, noEndpointCreation bool) error {
	if noEndpointCreation {
		return nil
	}
	return s.checkVertexCapacity(2 * count)
}

// Reject a misplaced effect flag before graph, WAL, or origin progress changes.
func validateEdgeEndpointEffect(op *pb.MutationOp) error {
	if !op.GetNoEndpointCreation() {
		return nil
	}
	switch op.GetOp().(type) {
	case *pb.MutationOp_AddEdge, *pb.MutationOp_AddEdges,
		*pb.MutationOp_PutEdge, *pb.MutationOp_PutEdges,
		*pb.MutationOp_ReplicatedPutEdges, *pb.MutationOp_ReplicatedReceiptEdgeAdd:
		return nil
	default:
		return fmt.Errorf("no-endpoint-creation effect requires Edge Add/Put")
	}
}

func (s *Executor) applyLocalEdgeAdd(items []graphcache.EdgeItem[string], ts hlc.Timestamp) (graphcache.EdgeAddOutcomes, error) {
	var admission *graphcache.WriteAdmission
	if s.dataAuthorization {
		admission = &graphcache.WriteAdmission{RequireLiveEndpoints: true}
	}
	return s.mutations.AddEdgesWithAdmission(items, ts, admission)
}

func (s *Executor) publishLocalEdgeAdd(ctx context.Context, m *pb.Mutation, items []graphcache.EdgeItem[string], ts hlc.Timestamp) (graphcache.EdgeAddOutcomes, error) {
	var admission *graphcache.WriteAdmission
	if s.dataAuthorization {
		admission = &graphcache.WriteAdmission{RequireLiveEndpoints: true}
	}
	results, retained, err := s.tryPublishStoredEdgeAppend(ctx, m, items, ts, admission, true)
	if retained != nil {
		return nil, s.retainLocalGraphPublicationLocked(retained.GraphMutation(), retained, nil, err)
	}
	if err != nil {
		return nil, err
	}
	if results != nil {
		if s.onAppend != nil {
			s.onAppend()
		}
		return results, nil
	}
	if s.requiresNativeGraphStage() {
		return nil, connect.NewError(connect.CodeUnavailable, errReceiptEdgeAddPreimage)
	}
	if err := s.checkFallbackGraphAddOverlap(items); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, rpcwire.ContextError(err)
	}
	var effects graphcache.EdgeAddStorageEffects[string]
	if graph := s.graphFirstAddStorage(); graph != nil {
		results, effects, err = s.applyOrdinaryStoredEdgeAdd(ctx, graph, items, ts, admission)
	} else {
		results, err = s.mutations.AddEdgesWithAdmission(items, ts, admission)
	}
	if err != nil {
		if errors.Is(err, errReceiptEdgeAddPreimage) {
			return nil, connect.NewError(connect.CodeUnavailable, err)
		}
		return nil, writeError(err)
	}
	return results, s.publishLocalGraphAddLocked(m, results, effects)
}

// Callers already own the serving cut. A fresh certified Add is accepted at
// durable selection, even when its plan borrows from an applied Original.
func (s *Executor) tryPublishStoredEdgeAppend(
	ctx context.Context, m *pb.Mutation, items []graphcache.EdgeItem[string], ts hlc.Timestamp, admission *graphcache.WriteAdmission, local bool,
) (graphcache.EdgeAddOutcomes, *graphAddEffectEnvelope, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, rpcwire.ContextError(err)
	}
	if len(items) == 0 {
		results, err := s.tryPublishEmptyStoredEdgeAdd(ctx, m, ts, local)
		return results, nil, err
	}
	if local {
		if err := s.checkOwnedVertexAbsenceEdgeEndpoints(m); err != nil {
			return nil, nil, err
		}
	}
	if err := s.checkPendingGraphFirstEdgeOverlap(m); err != nil {
		return nil, nil, err
	}
	graph := s.storedEdgeGraphLocked()
	overPending := graph == nil
	if overPending {
		graph = s.dirtyStoredEdgeGraphLocked()
		if graph == nil {
			return nil, nil, nil
		}
	}
	settledHeaders := graph.UsesSettledUnprojectedEdgeHeaders()
	graphOnly := !s.runtime.ReceiptsEnabled()
	var endpoints map[string]struct{}
	var disjoint bool
	if overPending && settledHeaders {
		endpoints = edgeWriteEndpointSet(items)
		disjoint = s.canStageDisjointEdgeEndpointsLocked(endpoints)
	}
	receiptTopology := !graphOnly && settledHeaders
	if overPending && !graphOnly && !disjoint {
		return nil, nil, nil
	}
	namespaced := s.runtime.namespaceFormat == keyspace.Version
	rollbackRefusal := !overPending && settledHeaders && (local || namespaced)
	if overPending && settledHeaders && namespaced {
		rollbackRefusal = graph.StorageBoundTo(s.runtime.GraphStore())
		if !graphOnly && !rollbackRefusal {
			return nil, nil, connect.NewError(connect.CodeUnavailable, errReceiptEdgeAddPreimage)
		}
	}
	s.receiptOriginCutMu.Lock()
	publication := stagedPublication{service: s, originHeld: true}
	defer publication.leave()
	if err := ctx.Err(); err != nil {
		return nil, nil, rpcwire.ContextError(err)
	}
	if local && !overPending {
		publication.applyWindow = s.replicationCutMu.priorGraphApplyWindow(s.runtime.GraphStore())
	}
	var stage *graphcache.EdgeAddTransaction[string, *pb.Vertex]
	var err error
	var ordinaryRecovery bool
	switch {
	case overPending && graphOnly:
		stage, ordinaryRecovery, err = s.preparePendingGraphOnlyEdgeAppend(ctx, graph, items, ts, admission, endpoints, disjoint, rollbackRefusal)
	case overPending && !rollbackRefusal:
		stage, err = graph.TryStoredEdgeAppendWithScopedRepair(ctx, items, ts, admission)
	case overPending:
		stage, err = graph.TryStoredEdgeAppendBesidePending(ctx, items, ts, admission)
		if err == nil && stage == nil && receiptTopology && admission == nil {
			stage, err = graph.TryStoredEdgeAppendOnNewBuckets(ctx, items, ts)
		}
	default:
		stage, err = graph.TryStoredEdgeAppend(ctx, items, ts, admission)
	}
	if err != nil {
		if receiptTopology {
			if fault := graph.StorageError(); fault != nil && errors.Is(err, fault) {
				s.markReceiptCommitFaultLocked()
			} else if overPending && (err == graphcache.ErrStoredEdgeAddAwaitingReset ||
				errors.Is(err, graphcache.ErrStoredVertexPutPreimage) || errors.Is(err, graphcache.ErrStoredVertexAbsencePending) ||
				errors.Is(err, graphcache.ErrStoredEdgeAddNeedsStagedEndpoints)) {
				return nil, nil, connect.NewError(connect.CodeUnavailable, errors.Join(errReceiptEdgeAddPreimage, err))
			}
		}
		return nil, nil, writeError(err)
	}
	var results graphcache.EdgeAddOutcomes
	var writer graphcache.StorageRowWriter[string, *pb.Vertex]
	var release func()
	switch {
	case stage != nil:
		publication.graph = stage
		results, writer, release = stage.Result(), stage, stage.Commit
	case overPending && graphOnly && !local && len(items) == 1:
		// A cold duplicate can be proved without admitting an endpoint edit.
		// Its exact rejection belongs to Origin and Relay, not applied Graph.
		duplicate, err := graph.TryPendingStoredEdgeAddDuplicate(ctx, items[0], ts)
		if err != nil {
			return nil, nil, writeError(err)
		}
		if duplicate == nil {
			return nil, nil, nil
		}
		results, writer = graphcache.EdgeAddOutcomes{duplicate.Outcome}, duplicate.Rows
	default:
		return nil, nil, nil
	}
	effect, err := buildGraphAddEffectEnvelope(m, results, local)
	if err != nil {
		return nil, nil, connect.NewError(connect.CodeInternal, fmt.Errorf("staged Edge Add evidence: %w", err))
	}
	disposition, err := publication.commitGraph(ctx, effect, effect.GraphMutation(), ts, writer, nil, release)
	if disposition == publicationPublished {
		return results, nil, nil
	}
	if !publication.attempted {
		return nil, nil, err
	}
	rpcErr := publicationRPCError(err, disposition)
	if stage == nil || rollbackRefusal {
		return nil, nil, rpcErr
	}
	// Only a supported applied path can keep its Original on definite refusal.
	var refused *mutationlog.DefiniteWALAbort
	if disposition != publicationNotApplied || !errors.As(err, &refused) ||
		errors.Is(refused, graphcache.ErrProtectedEdgeAddEndpointChanged) ||
		stagedStorageCapacityRefusal(err) || diskSearchWriteRejection(err) != nil {
		return nil, nil, rpcErr
	}
	var retained bool
	var retainErr error
	switch {
	case ordinaryRecovery:
		if errors.Is(err, graphstore.ErrInvalidRow) {
			return nil, nil, rpcErr
		}
		effect.addStorage, retainErr = stage.RetainOrdinaryStoredAppend()
		retained = retainErr == nil
	case receiptTopology:
		retained, retainErr = stage.TryRetainScopedStoredEdgeAppend()
	case graphOnly:
		retained, retainErr = stage.RetainGraphOnlyStoredEdgeAppend()
	default:
		retainErr = stage.RetainStoredEdgeAppend(false)
		retained = retainErr == nil
	}
	if retainErr != nil {
		s.markReceiptCommitFaultLocked()
		return nil, nil, connect.NewError(connect.CodeUnavailable, errors.Join(err, retainErr))
	}
	if !retained {
		return nil, nil, rpcErr
	}
	if (receiptTopology || graphOnly) && !ordinaryRecovery {
		effect.ownedRows = stage.StoredEdgeAddOwner()
	}
	stage.Commit()
	return nil, effect, rpcErr
}

func (s *Executor) tryPublishEmptyStoredEdgeAdd(ctx context.Context, m *pb.Mutation, ts hlc.Timestamp, local bool) (graphcache.EdgeAddOutcomes, error) {
	if m.GetOp().GetAddEdges() == nil {
		return nil, nil
	}
	graph := s.storedEdgeGraphLocked()
	if graph == nil {
		graph = s.dirtyGraphOnlyStoredEdgeGraphLocked()
	}
	if !s.hasCertifiedGraphOnlyVertexOwner(graph) {
		return nil, nil
	}
	effect, err := buildGraphAddEffectEnvelope(m, nil, local)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("staged Edge Add evidence: %w", err))
	}
	// An empty Add still advances Origin and Relay, but owns no Graph preimage.
	s.receiptOriginCutMu.Lock()
	publication := stagedPublication{service: s, originHeld: true}
	defer publication.leave()
	if err := publication.publishStagedGraph(ctx, effect, ts, emptyGraphRows{}, nil, nil); err != nil {
		return nil, err
	}
	return graphcache.EdgeAddOutcomes{}, nil
}

// The serving cut stabilizes the pending owner's scope. A nil endpoint set
// restricts the embedded profile to its existing scoped planner.
func (s *Executor) preparePendingGraphOnlyEdgeAppend(
	ctx context.Context, graph *graphcache.GraphCache[string, *pb.Vertex], items []graphcache.EdgeItem[string],
	ts hlc.Timestamp, admission *graphcache.WriteAdmission, endpoints map[string]struct{}, disjoint, rollbackRefusal bool,
) (*graphcache.EdgeAddTransaction[string, *pb.Vertex], bool, error) {
	var stage *graphcache.EdgeAddTransaction[string, *pb.Vertex]
	var err error
	if s.pendingEffectsPreserveAppendEndpointsLocked(items) {
		stage, err = graph.TryStoredEdgeBatchAppendOverPendingFromCommittedEndpoints(ctx, items, ts)
	} else {
		stage, err = graph.TryStoredEdgeBatchAppendOverPending(ctx, items, ts)
	}
	if err != nil || stage != nil || endpoints == nil {
		return stage, false, err
	}
	if items[0].NoEndpointCreation {
		if disjoint {
			stage, err = graph.TryStoredEdgeAppendBesidePending(ctx, items, ts, admission)
		}
		return stage, false, err
	}
	if !disjoint {
		owners, complete := s.stageEdgeWriteSharedEndpointOwnersLocked(items, endpoints)
		if !complete {
			return nil, false, nil
		}
		if len(owners) != 0 {
			stage, err = graph.TryStoredEdgeAppendOverProtectedIncidence(ctx, items, ts, owners)
			return stage, stage != nil, err
		}
	}
	stage, err = graph.TryStoredEdgeAppendOnNewBuckets(ctx, items, ts)
	if err != nil || stage != nil {
		return stage, false, err
	}
	// Any touching Original owns neither these buckets nor an endpoint
	// edit or unpublished incidence.
	stage, err = graph.TryStoredEdgeAppendWithOrdinaryRepair(ctx, items, ts)
	if err != nil || stage != nil || !rollbackRefusal {
		return stage, stage != nil, err
	}
	// Repair planners can decline settled duplicates or a new bucket with
	// an elapsed endpoint. A proved selected cut can stage either without
	// retaining its effects on a definite refusal.
	stage, err = graph.TryStoredEdgeAppendBesidePending(ctx, items, ts, admission)
	return stage, false, err
}

func (s *Executor) pendingEffectsPreserveAppendEndpointsLocked(items []graphcache.EdgeItem[string]) bool {
	var endpoints map[string]struct{}
	for _, item := range items {
		if item.NoEndpointCreation {
			continue
		}
		if endpoints == nil {
			endpoints = make(map[string]struct{}, 2*len(items))
		}
		endpoints[item.Tail], endpoints[item.Head] = struct{}{}, struct{}{}
	}
	return len(endpoints) != 0 && s.pendingEffectsPreserveEndpointKeysLocked(endpoints)
}

func (s *Executor) commitReplicatedStoredAdd(ctx context.Context, pending *pendingMutation) (string, error) {
	m := pending.mutation
	name, items := replicatedEdgeAddItems(m)
	results, retained, err := s.tryPublishStoredEdgeAppend(ctx, m, items, hlcFromProto(m.GetHlc()), nil, false)
	if retained != nil {
		pending.applied = true
		pending.opName = name
		pending.walOp = retained
		s.markGraphWALPublicationFault(pending, err)
		return "", connect.NewError(connect.CodeUnavailable,
			fmt.Errorf("replication: relay log append for origin %x seq %d: %w", m.GetOrigin(), m.GetSeq(), err))
	}
	if results != nil {
		return name, nil
	}
	if err == nil {
		err = rpcwire.ContextError(ctx.Err())
	}
	if err == nil && s.requiresNativeGraphStage() && s.runtime.ReceiptsEnabled() {
		return "", connect.NewError(connect.CodeUnavailable, errReceiptEdgeAddPreimage)
	}
	return "", err
}

func (s *Executor) dirtyGraphOnlyStoredEdgeGraphLocked() *graphcache.GraphCache[string, *pb.Vertex] {
	if s.runtime != nil && s.runtime.ReceiptsEnabled() {
		return nil
	}
	return s.dirtyStoredEdgeGraphLocked()
}

func (s *Executor) dirtyStoredEdgeGraphLocked() *graphcache.GraphCache[string, *pb.Vertex] {
	if s.publicationFaultCount == 0 || s.receiptCommitFaulted || s.snapshotInstallFaulted || s.log == nil ||
		s.runtime == nil || s.runtime.tarp == nil {
		return nil
	}
	graph, _ := s.mutations.(*graphcache.GraphCache[string, *pb.Vertex])
	if graph == nil || graph != s.runtime.graph || !graph.SupportsMutationStaging() {
		return nil
	}
	return graph
}

func (s *Executor) dirtyStoredEdgePutGraphLocked() *graphcache.GraphCache[string, *pb.Vertex] {
	graph := s.dirtyStoredEdgeGraphLocked()
	if graph != nil && s.runtime.ReceiptsEnabled() &&
		(s.runtime.namespaceFormat != keyspace.Version || !graph.UsesSettledUnprojectedEdgeHeaders()) {
		return nil
	}
	return graph
}

func (s *Executor) graphFirstEdgeStorage() *graphcache.GraphCache[string, *pb.Vertex] {
	if s.runtime == nil || s.runtime.tarp == nil || s.runtime.ReceiptsEnabled() {
		return nil
	}
	graph, _ := s.mutations.(*graphcache.GraphCache[string, *pb.Vertex])
	if graph != s.runtime.graph {
		return nil
	}
	return graph
}

func (s *Executor) receiptUsesDurableEdgeTopology() bool {
	return s.runtime != nil && s.runtime.ReceiptsEnabled() &&
		s.runtime.graph.UsesSettledUnprojectedEdgeHeaders()
}

// Do not persist a peer clock for an operation whose ordered fallback still
// needs the pending owners to settle. The queued operation can be retried.
func (s *Executor) checkReceiptEdgePutCut(m *pb.Mutation) error {
	switch m.GetOp().GetOp().(type) {
	case *pb.MutationOp_PutEdge, *pb.MutationOp_PutEdges, *pb.MutationOp_ReplicatedPutEdges:
		if s.receiptUsesDurableEdgeTopology() && s.storedEdgeGraphLocked() == nil {
			if graph := s.dirtyStoredEdgePutGraphLocked(); graph != nil {
				_, items, err := replicatedEdgePutItems(m.GetOp())
				if err != nil {
					return err
				}
				if _, proved := s.disjointEdgePutOwnersLocked(graph, items); proved {
					return nil
				}
			}
			return connect.NewError(connect.CodeUnavailable, errPendingGraphFirstEdgeRepair)
		}
	}
	return nil
}

func (s *Executor) receiptGraphFirstAddStorage() *graphcache.GraphCache[string, *pb.Vertex] {
	if !s.receiptUsesDurableEdgeTopology() || s.runtime.tarp == nil {
		return nil
	}
	graph, _ := s.mutations.(*graphcache.GraphCache[string, *pb.Vertex])
	if graph == nil || graph != s.runtime.graph || !graph.StorageBoundTo(s.runtime.GraphStore()) {
		return nil
	}
	return graph
}

// Both the staged and applied writers require disjoint endpoints on a dirty
// native Receipt cut. A queued Add without that proof must not move the clock.
func (s *Executor) checkReceiptEdgeAddCut(m *pb.Mutation) error {
	switch m.GetOp().GetOp().(type) {
	case *pb.MutationOp_AddEdge, *pb.MutationOp_AddEdges:
		if s.publicationFaultCount == 0 || s.receiptGraphFirstAddStorage() == nil {
			return nil
		}
		_, items := replicatedEdgeAddItems(m)
		if s.canStageDisjointEdgeEndpointsLocked(edgeWriteEndpointSet(items)) {
			return nil
		}
		if err := s.checkPendingGraphFirstEdgeOverlap(m); err != nil {
			return err
		}
		return connect.NewError(connect.CodeUnavailable, errReceiptEdgeAddPreimage)
	default:
		return nil
	}
}

func (s *Executor) graphFirstAddStorage() *graphcache.GraphCache[string, *pb.Vertex] {
	if graph := s.graphFirstEdgeStorage(); graph != nil {
		return graph
	}
	return s.receiptGraphFirstAddStorage()
}

func (s *Executor) commitLocalStoredEdgePutsLocked(
	ctx context.Context, in []*pb.Edge, items []graphcache.EdgeItem[string], ts hlc.Timestamp, admission *graphcache.WriteAdmission,
) (*pb.PutEdgesResponse, error) {
	graph := s.storedEdgeGraphLocked()
	disjoint := graph == nil
	var owners []*graphcache.StoredEdgeAddOwner[string, *pb.Vertex]
	if disjoint {
		graph = s.dirtyStoredEdgePutGraphLocked()
		var proved bool
		owners, proved = s.disjointEdgePutOwnersLocked(graph, items)
		if !proved {
			return nil, s.declineDirtyReceiptEdgePutLocked()
		}
	}
	publication := stagedPublication{service: s}
	defer publication.leave()
	if disjoint {
		s.receiptOriginCutMu.Lock()
		publication.originHeld = true
	} else if err := publication.enterOrigin(ctx); err != nil {
		return nil, err
	}
	retainAfterRefusal := !graph.UsesSettledUnprojectedEdgeHeaders() ||
		disjoint && s.runtime.namespaceFormat != keyspace.Version
	var stage *graphcache.EdgeResetTransaction[string, *pb.Vertex]
	var err error
	if disjoint {
		stage, err = graph.BeginStoredDisjointEdgePuts(ctx, items, ts, true, admission, owners)
	} else {
		stage, err = graph.BeginStoredLocalEdgePuts(ctx, items, ts, admission)
	}
	if err != nil {
		return nil, writeError(err)
	}
	if stage == nil {
		if disjoint {
			return nil, s.declineDirtyReceiptEdgePutLocked()
		}
		return nil, nil
	}
	publication.graph = stage
	outcomes := stage.Result()
	wire, err := putOutcomes(outcomes, len(in))
	if err != nil {
		return nil, err
	}
	response := &pb.PutEdgesResponse{Outcomes: wire}
	op := replicatedPutEdgesMutation(in, outcomes, s.dataAuthorization)
	if op == nil {
		return response, nil
	}
	effect, err := newGraphPutEffectEnvelope(s.newLocalMutationLocked(op, ts), acceptedPutOutcomes(outcomes))
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("local Put publication evidence: %w", err))
	}
	if retained, err := publication.commitEdgeReset(ctx, stage, effect, ts, retainAfterRefusal); err != nil {
		if retained != nil {
			effect.ownedReset = retained
			return nil, s.retainLocalGraphPublicationLocked(effect.GraphMutation(), effect, nil, err)
		}
		return nil, err
	}
	if s.onAppend != nil {
		s.onAppend()
	}
	return response, nil
}

func (s *Executor) declineDirtyReceiptEdgePutLocked() error {
	if s.receiptUsesDurableEdgeTopology() {
		return connect.NewError(connect.CodeUnavailable, errPendingGraphFirstEdgeRepair)
	}
	return nil
}

func (s *Executor) disjointEdgePutOwnersLocked(graph *graphcache.GraphCache[string, *pb.Vertex], items []graphcache.EdgeItem[string]) ([]*graphcache.StoredEdgeAddOwner[string, *pb.Vertex], bool) {
	if graph == nil || len(items) == 0 || !graph.StorageBoundTo(s.runtime.GraphStore()) || !graph.UsesSettledUnprojectedEdgeHeaders() {
		return nil, false
	}
	endpoints := edgeWriteEndpointSet(items)
	if s.canStageDisjointEdgeEndpointsLocked(endpoints) {
		return nil, true
	}
	if s.runtime.ReceiptsEnabled() || s.runtime.namespaceFormat != keyspace.Version {
		return nil, false
	}
	return s.stageEdgeWriteSharedEndpointOwnersLocked(items, endpoints)
}

func edgeWriteEndpointSet(items []graphcache.EdgeItem[string]) map[string]struct{} {
	endpoints := make(map[string]struct{}, 2*len(items))
	for _, item := range items {
		endpoints[item.Tail], endpoints[item.Head] = struct{}{}, struct{}{}
	}
	return endpoints
}

func (s *Executor) canStagePeerEdgeBarriersBesideVertexPutsLocked(graph *graphcache.GraphCache[string, *pb.Vertex], items []graphcache.EdgeItem[string]) bool {
	if slices.ContainsFunc(items, func(item graphcache.EdgeItem[string]) bool { return !item.CausalBarrier || !item.NoEndpointCreation }) ||
		!s.hasCertifiedGraphOnlyVertexOwner(graph) {
		return false
	}
	endpoints := edgeWriteEndpointSet(items)
	return s.allTrackedGraphWALOwnersMatchLocked(func(op mutationlog.MutationOp) bool {
		if !pendingGraphEffectTouchesEdgeEndpoints(op, endpoints) {
			return true
		}
		owner := ownedVertexEffect(op)
		return owner != nil && owner.putRepair != nil
	})
}

func (s *Executor) commitReplicatedStoredEdgePuts(ctx context.Context, pending *pendingMutation) (string, error) {
	graph := s.storedEdgeGraphLocked()
	overPending := graph == nil
	if overPending {
		graph = s.dirtyStoredEdgePutGraphLocked()
	}
	if graph == nil {
		return "", s.declineDirtyReceiptEdgePutLocked()
	}
	retainAfterRefusal := s.runtime.namespaceFormat != keyspace.Version || !graph.UsesSettledUnprojectedEdgeHeaders()
	m := pending.mutation
	name, items, err := replicatedEdgePutItems(m.GetOp())
	if err != nil {
		return "", err
	}
	if len(items) == 0 {
		if s.requiresNativeGraphStage() {
			return s.publishEmptyPeerPut(ctx, m, name)
		}
		return "", nil
	}
	publication := stagedPublication{service: s}
	defer publication.leave()
	if overPending {
		if err := s.checkPendingGraphFirstEdgeOverlap(m); err != nil {
			return "", err
		}
		s.receiptOriginCutMu.Lock()
		publication.originHeld = true
	} else if err := publication.enterOrigin(ctx); err != nil {
		return "", err
	}
	stamp := hlcFromProto(m.GetHlc())
	var stage *graphcache.EdgeResetTransaction[string, *pb.Vertex]
	if overPending {
		if owners, proved := s.disjointEdgePutOwnersLocked(graph, items); proved {
			stage, err = graph.BeginStoredDisjointEdgePuts(ctx, items, stamp, false, nil, owners)
		} else if s.canStagePeerEdgeBarriersBesideVertexPutsLocked(graph, items) {
			stage, err = graph.BeginStoredPeerEdgeBarriersOnAbsentPairs(ctx, items, stamp)
		}
		if err == nil && stage == nil && !s.runtime.ReceiptsEnabled() {
			retainAfterRefusal = s.retainOverlappingEdgeResetAfterRefusal(graph)
			stage, err = graph.BeginStoredPeerEdgePutsOverPending(ctx, items, stamp, s.pendingEffectsPreserveResetEndpointsLocked(items))
		}
	} else {
		stage, err = graph.BeginStoredPeerEdgePuts(ctx, items, stamp)
	}
	if err != nil {
		return "", writeError(err)
	}
	if stage == nil {
		if overPending {
			return "", s.declineDirtyReceiptEdgePutLocked()
		}
		return "", nil
	}
	publication.graph = stage
	outcomes := stage.Result()
	effect, err := newOwnedGraphPutEffectEnvelope(m, outcomes)
	if err != nil {
		return "", connect.NewError(connect.CodeInternal, fmt.Errorf("replication Put evidence: %w", err))
	}
	if retained, err := publication.commitEdgeReset(ctx, stage, effect, stamp, retainAfterRefusal); err != nil {
		if retained != nil {
			effect.ownedReset = retained
			s.retainReplicatedEdgeReset(pending, name, effect, err)
			s.observeReplicatedEdgePut(outcomes)
		}
		return "", err
	}
	s.observeReplicatedEdgePut(outcomes)
	return name, nil
}

// Check the selected cut before taking the Core stage lock.
func (s *Executor) retainOverlappingEdgeResetAfterRefusal(graph *graphcache.GraphCache[string, *pb.Vertex]) bool {
	return s.runtime.namespaceFormat != keyspace.Version || !graph.UsesSettledUnprojectedEdgeHeaders() ||
		!graph.StorageBoundTo(s.runtime.GraphStore())
}

func (p *stagedPublication) commitEdgeReset(ctx context.Context, stage *graphcache.EdgeResetTransaction[string, *pb.Vertex],
	effect interface{ GraphMutation() *pb.Mutation }, ts hlc.Timestamp, retainAfterRefusal bool,
) (graphcache.StoredEdgeResetBatch[string, *pb.Vertex], error) {
	disposition, err := p.commitGraph(ctx, effect, effect.GraphMutation(), ts, stage, nil, stage.Commit)
	if !p.attempted || disposition == publicationPublished {
		return nil, err
	}
	rpcErr := publicationRPCError(err, disposition)
	if !retainAfterRefusal || !canRetainStagedGraphWAL(disposition, err) || errors.Is(err, graphstore.ErrInvalidRow) {
		return nil, rpcErr
	}
	owners := stage.RetainForRepair()
	if len(owners) == 0 {
		return nil, rpcErr
	}
	stage.Commit()
	return owners, rpcErr
}

func (s *Executor) retainReplicatedEdgeReset(pending *pendingMutation, name string, effect mutationlog.MutationOp, err error) {
	pending.applied, pending.opName, pending.walOp = true, name, effect
	s.markGraphWALPublicationFault(pending, err)
}

func (s *Executor) applyGraphFirstEdgePuts(ctx context.Context, items []graphcache.EdgeItem[string], ts hlc.Timestamp, admission *graphcache.WriteAdmission, strict bool) ([]graphcache.PutOutcome, graphcache.EdgePutStorageEffects[string], error) {
	if s.receiptUsesDurableEdgeTopology() {
		graph := s.storedEdgeGraphLocked()
		if graph == nil {
			return nil, graphcache.EdgePutStorageEffects[string]{}, connect.NewError(connect.CodeUnavailable, errPendingGraphFirstEdgeRepair)
		}
		// Only this checked reducer may project touched durable buckets for
		// ordered duplicate Puts, creation and born-expired terminal effects.
		return graph.PutEdgesCapturingStorageEffectsOnCleanCut(ctx, items, ts, admission, strict)
	}
	if graph := s.graphFirstEdgeStorage(); graph != nil {
		if !s.snapshotInstallFaulted && !s.receiptCommitFaulted && s.cleanStoredGraphLocked() == graph {
			return graph.PutEdgesCapturingStorageEffectsOnCleanCut(ctx, items, ts, admission, strict)
		}
		if s.dirtyGraphOnlyStoredEdgeGraphLocked() == graph && graph.UsesSettledUnprojectedEdgeHeaders() {
			endpoints := make(map[string]struct{}, 2*len(items))
			for _, item := range items {
				endpoints[item.Tail], endpoints[item.Head] = struct{}{}, struct{}{}
			}
			if s.canStageDisjointEdgeEndpointsLocked(endpoints) {
				return graph.PutEdgesCapturingStorageEffectsWithPendingOwners(ctx, items, ts, admission, strict, nil)
			}
			if owners, ok := s.stageEdgeWriteSharedEndpointOwnersLocked(items, endpoints); ok {
				return graph.PutEdgesCapturingStorageEffectsWithPendingOwners(ctx, items, ts, admission, strict, owners)
			}
		}
		return graph.PutEdgesCapturingStorageEffects(ctx, items, ts, admission, strict)
	}
	if strict {
		outcomes, err := s.mutations.PutEdgesWithExpirationHLCOutcomesChecked(items, ts, admission)
		return outcomes, graphcache.EdgePutStorageEffects[string]{}, err
	}
	return s.mutations.PutEdgesWithExpirationHLCOutcomes(items, ts), graphcache.EdgePutStorageEffects[string]{}, nil
}

// An Edge write can borrow shared endpoint rows when the complete tracked WAL
// census proves those owners preserve the Vertex rows. Implicit writes borrow the
// exact protected Add owners for any uncommitted incidence. A floor-only C2
// adds no such incidence but still owns its exact Edge pairs.
func (s *Executor) stageEdgeWriteSharedEndpointOwnersLocked(items []graphcache.EdgeItem[string], endpoints map[string]struct{}) ([]*graphcache.StoredEdgeAddOwner[string, *pb.Vertex], bool) {
	if len(items) == 0 {
		return nil, false
	}
	protected := items[0].NoEndpointCreation
	if slices.ContainsFunc(items, func(item graphcache.EdgeItem[string]) bool { return item.NoEndpointCreation != protected }) {
		return nil, false
	}
	edges := make(map[graphcache.EdgeKey[string]]struct{}, len(items))
	for _, item := range items {
		edges[graphcache.EdgeKey[string]{Tail: item.Tail, Head: item.Head}] = struct{}{}
	}
	var owners []*graphcache.StoredEdgeAddOwner[string, *pb.Vertex]
	complete := s.allTrackedGraphWALOwnersMatchLocked(func(op mutationlog.MutationOp) bool {
		if !pendingGraphEffectTouchesEdgeEndpoints(op, endpoints) {
			return true
		}
		if !pendingEffectPreservesEndpointKeys(op, endpoints) || pendingGraphEffectTouchesKeys(op, nil, func(key graphcache.EdgeKey[string]) bool {
			_, found := edges[key]
			return found
		}) {
			return false
		}
		if protected {
			return true
		}
		if deletion, ok := op.(*graphDeleteEffectEnvelope); ok && deletion != nil && deletion.contributionRows.FloorOnly() {
			return true
		}
		add, ok := op.(*graphAddEffectEnvelope)
		if !ok || !add.ownedRows.RequiresIsolatedStorage() {
			return false
		}
		if !add.ownedRows.PreservesEndpointIncidence() {
			owners = append(owners, add.ownedRows)
		}
		return true
	})
	if !complete {
		return nil, false
	}
	return owners, true
}

func (s *Executor) applyGraphFirstEdgeDeletes(ctx context.Context, keys []graphcache.EdgeKey[string], ts hlc.Timestamp, expiration time.Time, local bool) (graphcache.DeleteOutcomes, graphcache.AppliedEdgeRemovals[string], error) {
	if graph := s.graphFirstEdgeStorage(); graph != nil {
		return graph.DeleteEdgesCapturingRemovals(ctx, keys, ts, expiration, local)
	}
	if s.tombstoneTTL <= 0 {
		if local {
			return s.mutations.DeleteEdgesOutcomes(keys), graphcache.AppliedEdgeRemovals[string]{}, nil
		}
		s.mutations.DeleteEdges(keys)
		return nil, graphcache.AppliedEdgeRemovals[string]{}, nil
	}
	if local {
		outcomes, err := s.mutations.DeleteEdgesHLCDecisionsChecked(keys, ts, expiration)
		return outcomes, graphcache.AppliedEdgeRemovals[string]{}, err
	}
	return s.mutations.DeleteEdgesHLCDecisions(keys, ts, expiration), graphcache.AppliedEdgeRemovals[string]{}, nil
}

func (s *Executor) tryCommitLocalStoredEdgeDeleteOverPendingLocked(
	ctx context.Context, keys []graphcache.EdgeKey[string], op *pb.MutationOp, ts hlc.Timestamp, expiration time.Time,
) (*pb.DeleteEdgesResponse, error) {
	graph := s.dirtyGraphOnlyStoredEdgeGraphLocked()
	if graph == nil || len(keys) == 0 || expiration.IsZero() {
		return nil, nil
	}
	mutation := s.newLocalMutationLocked(op, ts)
	mutation.TombstoneExpiration = timestamppb.New(expiration)
	if err := s.checkPendingGraphFirstEdgeOverlap(mutation); err != nil {
		return nil, err
	}
	if err := s.validateGraphPublicationShape(mutation); err != nil {
		return nil, publicationShapeError("Delete", err)
	}
	s.receiptOriginCutMu.Lock()
	publication := stagedPublication{service: s, originHeld: true}
	defer publication.leave()
	retainAfterRefusal := s.retainOverlappingEdgeResetAfterRefusal(graph)
	stage, results, err := graph.PrepareStoredLocalEdgeDeletesOverPending(ctx, keys, ts, expiration)
	if err != nil {
		return nil, writeError(err)
	}
	if stage == nil {
		return nil, nil
	}
	publication.graph = stage
	existed := results.Existed()
	deleted, err := checkedDeleteOutcomes(existed, len(keys))
	if err != nil {
		return nil, err
	}
	effect, err := newGraphDeleteEffectEnvelope(mutation, results.AcceptedIndexes())
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("local Delete evidence: %w", err))
	}
	if retained, err := publication.commitEdgeReset(ctx, stage, effect, ts, retainAfterRefusal); err != nil {
		if retained != nil {
			effect.ownedReset = retained
			return nil, s.retainLocalGraphPublicationLocked(effect.GraphMutation(), effect, nil, err)
		}
		return nil, err
	}
	if s.onAppend != nil {
		s.onAppend()
	}
	return &pb.DeleteEdgesResponse{Existed: existed, Deleted: deleted}, nil
}

func (s *Executor) applyReplicatedEdgePuts(ctx context.Context, m *pb.Mutation, items []graphcache.EdgeItem[string], ts hlc.Timestamp, name string) (graphApplyResult, error) {
	if err := s.checkPendingGraphFirstEdgeOverlap(m); err != nil {
		return graphApplyResult{}, err
	}
	var owner graphcache.StoredEdgeResetBatch[string, *pb.Vertex]
	var outcomes []graphcache.PutOutcome
	var effects graphcache.EdgePutStorageEffects[string]
	if graph := s.storedEdgeGraphLocked(); graph != nil && len(items) == 1 && !s.runtime.ReceiptsEnabled() {
		// The singleton can also own a cold terminal reset outside the
		// certified batch path.
		reset, outcome, err := graph.TryApplyStoredPeerEdgePut(ctx, items[0], ts)
		if err != nil {
			return graphApplyResult{}, writeError(err)
		}
		if reset != nil {
			owner = graphcache.StoredEdgeResetBatch[string, *pb.Vertex]{reset}
		}
		if outcome != 0 {
			outcomes = []graphcache.PutOutcome{outcome}
		}
	}
	if outcomes == nil {
		if err := s.checkUnscopedOwnedEdgeOverlap(m); err != nil {
			return graphApplyResult{}, err
		}
		var err error
		outcomes, effects, err = s.applyGraphFirstEdgePuts(ctx, items, ts, nil, false)
		if err != nil {
			return graphApplyResult{}, writeError(err)
		}
	}
	s.observeReplicatedEdgePut(outcomes)
	effect, err := newOwnedGraphPutEffectEnvelope(m, outcomes)
	if err != nil {
		return graphApplyResult{}, connect.NewError(connect.CodeInternal, fmt.Errorf("replication Put evidence: %w", err))
	}
	effect.ownedReset = owner
	effect.endpointRevivals = effects.EndpointRevivals
	effect.edgeRemovals = effects.Removals
	return graphApplyResult{opName: name, walOp: effect}, nil
}

func (s *Executor) observeReplicatedEdgePut(outcomes []graphcache.PutOutcome) {
	if s.tombstoneTTL > 0 && s.onTombstoneClampReject != nil {
		for _, outcome := range outcomes {
			if outcome == graphcache.PutOutcomeSuperseded {
				s.onTombstoneClampReject()
			}
		}
	}
}

// The caller holds the graph publication cut. Every applied fault has to
// prove that the candidate Reset's endpoints still belong to the committed
// view. The applied planner remains authoritative when proof is incomplete.
func (s *Executor) pendingEffectsPreserveResetEndpointsLocked(items []graphcache.EdgeItem[string]) bool {
	var endpoints map[string]struct{}
	if len(items) != 0 && !slices.ContainsFunc(items, func(item graphcache.EdgeItem[string]) bool { return !item.NoEndpointCreation }) {
		endpoints = make(map[string]struct{}, 2*len(items))
		for _, item := range items {
			endpoints[item.Tail], endpoints[item.Head] = struct{}{}, struct{}{}
		}
	}
	return s.pendingEffectsPreserveEndpointKeysLocked(endpoints)
}

func (s *Executor) pendingEffectsPreserveEndpointKeysLocked(endpoints map[string]struct{}) bool {
	if s.publicationFaultCount == 0 || s.snapshotInstallFaulted || s.receiptCommitFaulted {
		return false
	}
	covered := 0
	unknown := s.anyPendingGraphEffect(func(op mutationlog.MutationOp) bool {
		if !pendingEffectPreservesEndpointKeys(op, endpoints) {
			return true
		}
		covered++
		return false
	})
	return !unknown && covered == s.publicationFaultCount
}

func pendingEffectPreservesEndpointKeys(op mutationlog.MutationOp, endpoints map[string]struct{}) bool {
	if add, ok := op.(*graphAddEffectEnvelope); ok {
		return add != nil && !add.receiptBearing() && add.GraphMutation().GetOp().GetNoEndpointCreation() && add.ownedRows.PreservesEndpoints()
	}
	// No endpoint scope was supplied. Only the original all-protected Add
	// proof covers the entire applied Vertex view.
	if endpoints == nil {
		return false
	}
	touchesEndpoint := func(key string) bool {
		_, touched := endpoints[key]
		return touched
	}
	if owner := ownedVertexEffect(op); owner != nil {
		return !slices.ContainsFunc(owner.items, func(item storedVertexEffect) bool {
			return touchesEndpoint(item.key)
		})
	}
	switch effect := op.(type) {
	case *graphDeleteEffectEnvelope:
		return effect != nil && (effect.contributionRows != nil || effect.ownedReset != nil)
	case *graphPutEffectEnvelope:
		return effect != nil && effect.ownedReset != nil && !effect.writesImplicitVertex(touchesEndpoint)
	default:
		return false
	}
}

func (s *Executor) applyReplicatedEdgeDeletes(ctx context.Context, m *pb.Mutation, keys []graphcache.EdgeKey[string], ts hlc.Timestamp, expiration time.Time, name string) (graphApplyResult, error) {
	if err := s.checkPendingGraphFirstEdgeOverlap(m); err != nil {
		return graphApplyResult{}, err
	}
	if s.needsSettledEdgeDeletePreimage() {
		return graphApplyResult{}, connect.NewError(connect.CodeUnavailable, errPendingGraphFirstEdgeRepair)
	}
	if err := s.checkUnscopedOwnedEdgeOverlap(m); err != nil {
		return graphApplyResult{}, err
	}
	rows, removals, err := s.applyGraphFirstEdgeDeletes(ctx, keys, ts, expiration, false)
	if err != nil {
		return graphApplyResult{}, writeError(err)
	}
	var accepted []int
	if s.tombstoneTTL > 0 {
		accepted = rows.AcceptedIndexes()
	} else {
		accepted = allAcceptedIndexes(len(keys))
	}
	effect, err := newOwnedGraphDeleteEffectEnvelope(m, accepted)
	if err != nil {
		return graphApplyResult{}, connect.NewError(connect.CodeInternal, fmt.Errorf("replication Delete evidence: %w", err))
	}
	effect.edgeRemovals = removals
	return graphApplyResult{opName: name, walOp: effect}, nil
}

func (s *Executor) applyReplicatedEdgeAdd(ctx context.Context, items []graphcache.EdgeItem[string], ts hlc.Timestamp) (graphcache.EdgeAddOutcomes, graphcache.EdgeAddStorageEffects[string], error) {
	if err := s.checkFallbackGraphAddOverlap(items); err != nil {
		return nil, graphcache.EdgeAddStorageEffects[string]{}, err
	}
	if graph := s.graphFirstAddStorage(); graph != nil {
		return s.applyOrdinaryStoredEdgeAdd(ctx, graph, items, ts, nil)
	}
	return s.mutations.AddEdgesWithExpirationContribHLC(items, ts), graphcache.EdgeAddStorageEffects[string]{}, nil
}

func (s *Executor) applyOrdinaryStoredEdgeAdd(
	ctx context.Context, graph *graphcache.GraphCache[string, *pb.Vertex],
	items []graphcache.EdgeItem[string], ts hlc.Timestamp, admission *graphcache.WriteAdmission,
) (graphcache.EdgeAddOutcomes, graphcache.EdgeAddStorageEffects[string], error) {
	if graph.UsesSettledUnprojectedEdgeHeaders() && graph.StorageBoundTo(s.runtime.GraphStore()) {
		var owners []*graphcache.StoredEdgeAddOwner[string, *pb.Vertex]
		checked := s.cleanStoredGraphLocked() == graph
		if !checked && s.publicationFaultCount != 0 {
			endpoints := edgeWriteEndpointSet(items)
			checked = s.canStageDisjointEdgeEndpointsLocked(endpoints)
			if !checked && s.dirtyGraphOnlyStoredEdgeGraphLocked() == graph &&
				!slices.ContainsFunc(items, func(item graphcache.EdgeItem[string]) bool { return item.NoEndpointCreation }) {
				owners, checked = s.stageEdgeWriteSharedEndpointOwnersLocked(items, endpoints)
			}
		}
		if checked {
			outcomes, effects, err := graph.AddEdgesCapturingStorageEffectsOnCheckedCut(ctx, items, ts, admission, owners)
			// A failed read pin release can join a storage fault to the Reset
			// refusal. Only the bare refusal is safe to route to retry.
			waitingForReset := s.runtime.namespaceFormat == keyspace.Version && err == graphcache.ErrStoredEdgeAddAwaitingReset
			if s.runtime.ReceiptsEnabled() && (waitingForReset || errors.Is(err, graphcache.ErrStoredEdgeAddNeedsStagedEndpoints)) {
				err = errors.Join(errReceiptEdgeAddPreimage, err)
			}
			return outcomes, effects, err
		}
		if s.runtime.ReceiptsEnabled() {
			return nil, graphcache.EdgeAddStorageEffects[string]{}, errReceiptEdgeAddPreimage
		}
	}
	return graph.AddEdgesCapturingStorageEffects(ctx, items, ts, admission)
}

// The fallback graph-first Add writes a whole touched bucket and can refresh
// both endpoint rows. Leave an intersecting request queued when scoped staging
// cannot prove independent ownership.
func (s *Executor) checkFallbackGraphAddOverlap(items []graphcache.EdgeItem[string]) error {
	if s.publicationFaultCount == 0 || s.runtime == nil || s.runtime.tarp == nil || s.runtime.ReceiptsEnabled() {
		return nil
	}
	edges := make(map[graphcache.EdgeKey[string]]struct{}, len(items))
	endpoints := make(map[string]struct{}, len(items))
	var implicitEndpoints map[string]struct{}
	for _, item := range items {
		edges[graphcache.EdgeKey[string]{Tail: item.Tail, Head: item.Head}] = struct{}{}
		endpoints[item.Tail] = struct{}{}
		endpoints[item.Head] = struct{}{}
		if !item.NoEndpointCreation {
			if implicitEndpoints == nil {
				implicitEndpoints = make(map[string]struct{})
			}
			implicitEndpoints[item.Tail] = struct{}{}
			implicitEndpoints[item.Head] = struct{}{}
		}
	}
	if s.overlapsPendingVertexEndpoints(implicitEndpoints) {
		return connect.NewError(connect.CodeUnavailable, errPendingVertexEndpointRepair)
	}
	if s.anyPendingOwnedEdgeReset(func(key graphcache.EdgeKey[string]) bool {
		_, found := edges[key]
		return found
	}) || s.anyPendingGraphAdd(func(effect *graphAddEffectEnvelope) bool {
		return acceptedAddEdgeMatches(effect, func(key graphcache.EdgeKey[string]) bool {
			if _, found := edges[key]; found {
				return true
			}
			if !effect.GraphMutation().GetOp().GetNoEndpointCreation() {
				_, tail := endpoints[key.Tail]
				_, head := endpoints[key.Head]
				return tail || head
			}
			return false
		})
	}) {
		return connect.NewError(connect.CodeUnavailable, errPendingEdgeAddRepair)
	}
	return nil
}

func acceptedAddEdgeMatches(effect *graphAddEffectEnvelope, match func(graphcache.EdgeKey[string]) bool) bool {
	op := effect.GraphMutation().GetOp()
	plural := op.GetAddEdges().GetEdges()
	single := op.GetAddEdge().GetEdge()
	for _, index := range effect.AcceptedIndexes {
		edge := single
		if single == nil {
			edge = plural[index]
		}
		if match(graphcache.EdgeKey[string]{Tail: edge.GetTail(), Head: edge.GetHead()}) {
			return true
		}
	}
	return false
}

func (s *Executor) anyPendingGraphAdd(match func(*graphAddEffectEnvelope) bool) bool {
	return s.anyPendingGraphEffect(func(effect mutationlog.MutationOp) bool {
		add, ok := effect.(*graphAddEffectEnvelope)
		return ok && add != nil && !add.receiptBearing() && !add.ownedRows.WALOnly() && match(add)
	})
}

func (s *Executor) anyPendingOwnedEdgeReset(match func(graphcache.EdgeKey[string]) bool) bool {
	return s.anyPendingGraphEffect(func(effect mutationlog.MutationOp) bool {
		var mutation *pb.Mutation
		switch entry := effect.(type) {
		case *graphPutEffectEnvelope:
			if entry != nil && entry.ownedReset != nil {
				mutation = entry.GraphMutation()
			}
		case *graphDeleteEffectEnvelope:
			if entry != nil && entry.ownedReset != nil {
				mutation = entry.GraphMutation()
			}
		}
		if mutation == nil {
			return false
		}
		keys, err := tarpMutationKeys(mutation)
		return err == nil && slices.ContainsFunc(keys.Edges, match)
	})
}

func (s *Executor) anyPendingGraphEffect(match func(mutationlog.MutationOp) bool) bool {
	overlaps := func(pending *pendingMutation) bool {
		if pending == nil || !pending.applied || !pending.faulted || pending.released {
			return false
		}
		return match(pending.walOp)
	}
	if overlaps(s.pendingLocalMutation) {
		return true
	}
	if s.runtime != nil && s.runtime.tarp != nil {
		covered := 0
		if local := s.pendingLocalMutation; local != nil && local.applied && local.faulted &&
			!local.released && local.originProof != nil && local.originProof.err == nil {
			covered++
		}
		for origin := range s.pendingGraphOwners {
			if owner := s.provedPeerGraphOwner(origin); owner != nil {
				if overlaps(owner) {
					return true
				}
				covered++
			}
		}
		if covered == s.publicationFaultCount {
			return false
		}
		// A native drain applies only the next Origin sequence. Keep its
		// unreleased owner in the bounded queue even without an index entry.
		for origin, queue := range s.pendingMutations {
			if s.provedPeerGraphOwner(origin) != nil {
				continue
			}
			for _, pending := range queue {
				if overlaps(pending) {
					return true
				}
			}
		}
		return false
	}
	for origin, queue := range s.pendingMutations {
		if overlaps(queue[s.origins.LocalSeq(origin)+1]) {
			return true
		}
	}
	return false
}

// Only accepted Vertex slots can own applied endpoint state. A generic Edge
// writer would copy that state into its own WAL commit and release the foreign
// payload. Reuse the same accepted-key projection as graph-first WAL staging.
func (s *Executor) overlapsPendingVertexEndpoints(endpoints map[string]struct{}) bool {
	if len(endpoints) == 0 {
		return false
	}
	touchesEndpoint := func(key string) bool {
		_, found := endpoints[key]
		return found
	}
	return s.anyPendingGraphEffect(func(op mutationlog.MutationOp) bool {
		if put, ok := op.(*graphPutEffectEnvelope); ok && put.writesImplicitVertex(touchesEndpoint) {
			return true
		}
		m, ok := graphMutationFromLog(op)
		if !ok {
			return false
		}
		switch m.GetOp().GetOp().(type) {
		case *pb.MutationOp_PutVertex, *pb.MutationOp_PutVertices, *pb.MutationOp_ReplicatedPutVertices,
			*pb.MutationOp_DeleteVertex, *pb.MutationOp_DeleteVertices:
		default:
			return false
		}
		keys, err := tarpMutationKeys(m)
		if err != nil {
			return true
		}
		switch effect := op.(type) {
		case *graphPutEffectEnvelope:
			keys, err = graphOnlyPutStorageKeys(keys, effect)
			if err != nil {
				return true
			}
		case *graphDeleteEffectEnvelope:
			keys = graphOnlyDeleteStorageKeys(keys, effect)
		}
		return slices.ContainsFunc(keys.Vertices, touchesEndpoint)
	})
}

func (s *Executor) checkPendingGraphFirstEdgeOverlap(m *pb.Mutation) error {
	if s.publicationFaultCount == 0 || s.runtime == nil || s.runtime.tarp == nil {
		return nil
	}
	receipts := s.runtime.ReceiptsEnabled()
	if !receipts && s.graphFirstEdgeStorage() == nil {
		return nil
	}
	keys, err := tarpMutationKeys(m)
	if err != nil {
		return nil // The caller checks the incoming operation shape.
	}
	if receipts {
		if err := s.checkPendingReceiptResetOverlap(keys); err != nil || !s.receiptUsesDurableEdgeTopology() {
			return err
		}
	}
	return s.checkPendingGraphFirstEdgeKeys(keys)
}

func (s *Executor) checkPendingGraphFirstEdgeKeys(keys graphcache.StorageKeys[string]) error {
	if len(keys.Edges) == 0 && len(keys.Vertices) == 0 {
		return nil
	}
	pointDelete := len(keys.Contributions) != 0
	edges := make(map[graphcache.EdgeKey[string]]struct{}, len(keys.Edges))
	endpoints := make(map[string]struct{}, 2*len(keys.Edges)+len(keys.Vertices))
	for _, key := range keys.Edges {
		edges[key] = struct{}{}
		endpoints[key.Tail], endpoints[key.Head] = struct{}{}, struct{}{}
	}
	vertices := make(map[string]struct{}, len(keys.Vertices))
	for _, key := range keys.Vertices {
		vertices[key], endpoints[key] = struct{}{}, struct{}{}
	}
	if !s.anyPendingGraphEffect(func(op mutationlog.MutationOp) bool {
		matchEdge := func(key graphcache.EdgeKey[string]) bool {
			_, found := edges[key]
			return found
		}
		// Two exact point writers keep the existing committed-preimage rules.
		if effect, ok := op.(*graphDeleteEffectEnvelope); ok && effect != nil && effect.contributionRows != nil {
			return !pointDelete && effect.contributionRows.TouchesEdges(matchEdge)
		}
		if put, ok := op.(*graphPutEffectEnvelope); ok && put != nil {
			touchesEndpoint := func(key string) bool {
				_, found := endpoints[key]
				return found
			}
			if put.writesImplicitVertex(touchesEndpoint) ||
				!pointDelete && !keys.SkipImplicitVertices && put.ownedReset.TouchesProtectedEndpoints(touchesEndpoint) {
				return true
			}
		}
		prior, ok := pendingGraphFirstEdgeKeys(op, pointDelete)
		if !ok {
			return false
		}
		conflictsOnEndpoints := !pointDelete && !prior.SkipImplicitVertices
		if put, ok := op.(*graphPutEffectEnvelope); ok && put.edgeRemovals.HasProtectedEndpointPreimage() {
			// A disjoint protected Edge leaves the original Vertex proof
			// valid. An implicit Edge could create or revive that Vertex.
			conflictsOnEndpoints = conflictsOnEndpoints || !pointDelete && !keys.SkipImplicitVertices
		}
		return slices.ContainsFunc(prior.Edges, func(key graphcache.EdgeKey[string]) bool {
			if matchEdge(key) {
				return true
			}
			_, tail := vertices[key.Tail]
			_, head := vertices[key.Head]
			if conflictsOnEndpoints {
				_, tail = endpoints[key.Tail]
				_, head = endpoints[key.Head]
			}
			return tail || head
		})
	}) {
		return nil
	}
	return connect.NewError(connect.CodeUnavailable, errPendingGraphFirstEdgeRepair)
}

// The conservative operation shape is narrowed to the original accepted
// slots. Typed Append/Reset and exact point writers have their own protocols.
func pendingGraphFirstEdgeKeys(op mutationlog.MutationOp, incomingPointDelete bool) (graphcache.StorageKeys[string], bool) {
	m, ok := graphMutationFromLog(op)
	if !ok {
		return graphcache.StorageKeys[string]{}, false
	}
	keys, err := tarpMutationKeys(m)
	if err != nil || len(keys.Edges) == 0 {
		return graphcache.StorageKeys[string]{}, false
	}
	switch effect := op.(type) {
	case *graphAddEffectEnvelope:
		if effect.receiptBearing() || effect.ownedRows != nil {
			break
		}
		selected := graphOnlyAddStorageKeys(keys, effect)
		if incomingPointDelete {
			// Point Deletes can keep their own Source preimages across
			// a pending Add to an already selected Edge. An unpublished
			// header still belongs to the Add that created it.
			selected.Edges = slices.DeleteFunc(selected.Edges, func(key graphcache.EdgeKey[string]) bool {
				return !effect.addStorage.Floors.ChangesEdgeMembership(key)
			})
		}
		return selected, len(selected.Edges) != 0
	case *graphPutEffectEnvelope:
		if effect.ownedReset == nil {
			keys, err := graphOnlyPutStorageKeys(keys, effect)
			return keys, err == nil
		}
	case *graphDeleteEffectEnvelope:
		if effect.ownedReset == nil && effect.contributionRows == nil {
			return graphOnlyDeleteStorageKeys(keys, effect), true
		}
	}
	return graphcache.StorageKeys[string]{}, false
}

// Ordinary effects can share a Receipt-enabled runtime with a retained Put.
// Preserve its accepted buckets, endpoint writes and original Vertex proof.
func (s *Executor) checkPendingReceiptResetOverlap(keys graphcache.StorageKeys[string]) error {
	edges := make(map[graphcache.EdgeKey[string]]struct{}, len(keys.Edges))
	// The value records whether the incoming effect can also write the Vertex.
	endpoints := make(map[string]bool, len(keys.Vertices)+2*len(keys.Edges))
	for _, key := range keys.Vertices {
		endpoints[key] = true
	}
	for _, key := range keys.Edges {
		edges[key] = struct{}{}
		endpoints[key.Tail] = endpoints[key.Tail] || !keys.SkipImplicitVertices
		endpoints[key.Head] = endpoints[key.Head] || !keys.SkipImplicitVertices
	}
	if s.anyPendingGraphEffect(func(op mutationlog.MutationOp) bool {
		put, ok := op.(*graphPutEffectEnvelope)
		if !ok || put == nil || put.ownedReset == nil {
			return false
		}
		return put.ownedReset.TouchesEdges(func(key graphcache.EdgeKey[string]) bool {
			_, found := edges[key]
			return found
		}) || put.writesImplicitVertex(func(key string) bool {
			_, found := endpoints[key]
			return found
		}) || put.ownedReset.TouchesProtectedEndpoints(func(key string) bool {
			return endpoints[key]
		})
	}) {
		return connect.NewError(connect.CodeUnavailable, errPendingGraphFirstEdgeRepair)
	}
	return nil
}

// Whole-bucket and endpoint edits can write applied state from another
// operation. Protected contribution Deletes keep their existing point writer.
// Prefix callers supply the exact preflight victims.
func (s *Executor) checkUnscopedOwnedEdgeOverlap(m *pb.Mutation) error {
	_, err := s.checkOwnedEdgeOverlap(m, false)
	return err
}

// The caller may allow exact Vertex writes across protected Add owners
// when dangling history is retained and the writes use their own row plans.
func (s *Executor) checkOwnedEdgeOverlap(m *pb.Mutation, allowProtectedAdd bool) (bool, error) {
	if s.publicationFaultCount == 0 || s.runtime == nil || s.runtime.tarp == nil {
		return false, nil
	}
	keys, err := tarpMutationKeys(m)
	if err != nil {
		return false, nil // The caller validates the operation shape.
	}
	if s.runtime.ReceiptsEnabled() {
		if err := s.checkPendingReceiptResetOverlap(keys); err != nil || !s.receiptUsesDurableEdgeTopology() {
			return false, err
		}
	}
	if err := s.checkPendingGraphFirstEdgeKeys(keys); err != nil {
		return false, err
	}
	edges := make(map[graphcache.EdgeKey[string]]struct{}, len(keys.Edges))
	for _, key := range keys.Edges {
		edges[key] = struct{}{}
	}
	vertices := make(map[string]struct{}, len(keys.Vertices))
	for _, key := range keys.Vertices {
		vertices[key] = struct{}{}
	}
	if !keys.SkipImplicitVertices && len(edges) != 0 {
		endpoints := make(map[string]struct{}, 2*len(edges))
		for key := range edges {
			endpoints[key.Tail] = struct{}{}
			endpoints[key.Head] = struct{}{}
		}
		if s.overlapsPendingVertexEndpoints(endpoints) {
			return false, connect.NewError(connect.CodeUnavailable, errPendingVertexEndpointRepair)
		}
	}
	match := func(key graphcache.EdgeKey[string]) bool {
		_, edge := edges[key]
		_, tail := vertices[key.Tail]
		_, head := vertices[key.Head]
		return edge || tail || head
	}
	var overlapsProtectedAdd bool
	if s.anyPendingOwnedEdgeReset(match) || s.anyPendingGraphAdd(func(effect *graphAddEffectEnvelope) bool {
		if len(keys.Contributions) != 0 && !effect.ownedRows.RequiresIsolatedStorage() {
			return false
		}
		if !acceptedAddEdgeMatches(effect, match) {
			return false
		}
		if allowProtectedAdd && effect.GraphMutation().GetOp().GetNoEndpointCreation() &&
			effect.ownedRows.RequiresIsolatedStorage() && effect.ownedRows.PreservesEndpoints() {
			overlapsProtectedAdd = true
			return false
		}
		return true
	}) {
		return false, connect.NewError(connect.CodeUnavailable, errPendingEdgeAddRepair)
	}
	return overlapsProtectedAdd, nil
}

func replicatedEdgePutItems(op *pb.MutationOp) (string, []graphcache.EdgeItem[string], error) {
	noCreation := op.GetNoEndpointCreation()
	liveItem := func(edge *pb.Edge) graphcache.EdgeItem[string] {
		return graphcache.EdgeItem[string]{
			NoEndpointCreation: noCreation,
			Tail:               edge.GetTail(), Head: edge.GetHead(), Weight: edge.GetWeight(),
			Expiration: prototime.Expiration(edge.GetExpiration()),
		}
	}
	switch arm := op.GetOp().(type) {
	case *pb.MutationOp_PutEdge:
		edge := arm.PutEdge.GetEdge()
		if edge == nil {
			return "", nil, nil
		}
		return "PutEdge", []graphcache.EdgeItem[string]{liveItem(edge)}, nil
	case *pb.MutationOp_PutEdges:
		edges := arm.PutEdges.GetEdges()
		items := make([]graphcache.EdgeItem[string], 0, len(edges))
		for _, edge := range edges {
			if edge != nil {
				items = append(items, liveItem(edge))
			}
		}
		return "PutEdges", items, nil
	case *pb.MutationOp_ReplicatedPutEdges:
		entries := arm.ReplicatedPutEdges.GetEntries()
		items := make([]graphcache.EdgeItem[string], 0, len(entries))
		for _, entry := range entries {
			if entry == nil {
				return "", nil, connect.NewError(connect.CodeInternal, errors.New("replication: nil ReplicatedPutEdge entry"))
			}
			switch outcome := entry.GetOutcome().(type) {
			case *pb.ReplicatedPutEdge_Live:
				if outcome.Live == nil {
					return "", nil, connect.NewError(connect.CodeInternal, errors.New("replication: nil ReplicatedPutEdge live payload"))
				}
				items = append(items, liveItem(outcome.Live))
			case *pb.ReplicatedPutEdge_CausalBarrier:
				barrier := outcome.CausalBarrier
				if barrier == nil {
					return "", nil, connect.NewError(connect.CodeInternal, errors.New("replication: nil ReplicatedPutEdge causal barrier"))
				}
				items = append(items, graphcache.EdgeItem[string]{NoEndpointCreation: noCreation,
					Tail: barrier.GetTail(), Head: barrier.GetHead(), CausalBarrier: true})
			default:
				return "", nil, connect.NewError(connect.CodeInternal, errors.New("replication: ReplicatedPutEdge entry has no outcome"))
			}
		}
		return "ReplicatedPutEdges", items, nil
	default:
		return "", nil, nil
	}
}

func replicatedEdgeAddItems(m *pb.Mutation) (string, []graphcache.EdgeItem[string]) {
	op := m.GetOp()
	name, edges, ids := graphOnlyAddWireSlots(op)
	if name == "" {
		return "", nil
	}
	items := make([]graphcache.EdgeItem[string], 0, len(edges))
	for index, edge := range edges {
		if edge == nil {
			continue
		}
		items = append(items, graphcache.EdgeItem[string]{
			NoEndpointCreation: op.GetNoEndpointCreation(),
			Tail:               edge.GetTail(), Head: edge.GetHead(), Weight: edge.GetWeight(),
			Expiration: prototime.Expiration(edge.GetExpiration()), ContribID: graphOnlyAddSlotID(m, ids, index),
		})
	}
	return name, items
}

func graphOnlyAddWireSlots(op *pb.MutationOp) (string, []*pb.Edge, [][]byte) {
	switch arm := op.GetOp().(type) {
	case *pb.MutationOp_AddEdge:
		if edge := arm.AddEdge.GetEdge(); edge != nil {
			return "AddEdge", []*pb.Edge{edge}, [][]byte{arm.AddEdge.GetContribId()}
		}
	case *pb.MutationOp_AddEdges:
		return "AddEdges", arm.AddEdges.GetEdges(), arm.AddEdges.GetContribIds()
	}
	return "", nil, nil
}

func graphOnlyAddSlotID(m *pb.Mutation, ids [][]byte, index int) graphcache.ContribID {
	if index < len(ids) {
		if id := graphcache.ContribIDFromBytes(ids[index]); !id.IsZero() {
			return id
		}
	}
	// Use the original wire index even when nil slots were skipped.
	return contribIDFor(m.GetOrigin(), m.GetSeq(), uint16(index))
}

func edgeEffectMayCreateEndpoints(op *pb.MutationOp) bool {
	switch op.GetOp().(type) {
	case *pb.MutationOp_AddEdge, *pb.MutationOp_AddEdges, *pb.MutationOp_PutEdge,
		*pb.MutationOp_PutEdges, *pb.MutationOp_ReplicatedPutEdges, *pb.MutationOp_ReplicatedReceiptEdgeAdd:
		return true
	}
	return false
}
