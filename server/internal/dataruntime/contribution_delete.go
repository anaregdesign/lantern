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
)

// A graph-first mutation can still own an applied postimage missing from the
// durable cut. Preserve the applied-view path until its exact append repairs it.
func (s *Executor) storedEdgeGraphLocked() *graphcache.GraphCache[string, *pb.Vertex] {
	if s.log == nil || s.runtime == nil || s.runtime.tarp == nil {
		return nil
	}
	graph := s.cleanStoredGraphLocked()
	if graph == nil || !graph.SupportsMutationStaging() {
		return nil
	}
	return graph
}

func (s *Executor) storedContributionDeleteGraphLocked(keys []graphcache.EdgeContributionKey[string]) *graphcache.GraphCache[string, *pb.Vertex] {
	if graph := s.storedEdgeGraphLocked(); graph != nil {
		return graph
	}
	graph := s.dirtyStoredDeleteGraphLocked()
	if graph == nil || !graph.StorageBoundTo(s.runtime.GraphStore()) || !graph.UsesSettledUnprojectedEdgeHeaders() ||
		!s.canStageDisjointContributionDeleteLocked(keys) {
		return nil
	}
	return graph
}

// pendingContributionAppendOwners admits only a complete fault census. An
// overlapping effect must identify its original ordinary Append on the exact
// affected buckets. Core checks those tokens against its selected preimages.
func (s *Executor) pendingContributionAppendOwners(keys []graphcache.EdgeContributionKey[string]) (
	*graphcache.GraphCache[string, *pb.Vertex], map[graphcache.EdgeKey[string]]graphcache.AppliedEdgeRemovals[string],
) {
	graph := s.dirtyGraphOnlyStoredEdgeGraphLocked()
	if graph == nil || !graph.StorageBoundTo(s.runtime.GraphStore()) || !graph.UsesSettledUnprojectedEdgeHeaders() {
		return nil, nil
	}
	touched := make(map[graphcache.EdgeKey[string]]struct{}, len(keys))
	endpoints := make(map[string]struct{}, 2*len(keys))
	for _, key := range keys {
		touched[graphcache.EdgeKey[string]{Tail: key.Tail, Head: key.Head}] = struct{}{}
		endpoints[key.Tail], endpoints[key.Head] = struct{}{}, struct{}{}
	}
	owners := make(map[graphcache.EdgeKey[string]]graphcache.AppliedEdgeRemovals[string], len(touched))
	if !s.allTrackedGraphWALOwnersMatchLocked(func(op mutationlog.MutationOp) bool {
		if !pendingGraphEffectTouchesEdgeEndpoints(op, endpoints) {
			return true
		}
		append, ok := op.(*graphAddEffectEnvelope)
		if !ok || append.receiptBearing() || append.ownedRows != nil || !append.addStorage.Floors.HasWriteScope() {
			return false
		}
		effect, err := tarpMutationKeys(append.GraphMutation())
		if err != nil {
			return false
		}
		effect = graphOnlyAddStorageKeys(effect, append)
		match := false
		for _, key := range effect.Edges {
			_, tail := endpoints[key.Tail]
			_, head := endpoints[key.Head]
			if !tail && !head {
				continue
			}
			_, target := touched[key]
			if !target || append.addStorage.Floors.ChangesEdgeMembership(key) {
				return false
			}
			owners[key] = append.addStorage.Floors
			match = true
		}
		return match
	}) || len(owners) == 0 {
		return nil, nil
	}
	// A settled victim may share the publication with proved Append
	// targets only when it has no endpoint in their pending scope.
	if len(owners) != len(touched) {
		pendingEndpoints := make(map[string]struct{}, 2*len(owners))
		for key := range owners {
			pendingEndpoints[key.Tail], pendingEndpoints[key.Head] = struct{}{}, struct{}{}
		}
		for key := range touched {
			if _, pending := owners[key]; pending {
				continue
			}
			_, tail := pendingEndpoints[key.Tail]
			_, head := pendingEndpoints[key.Head]
			if tail || head {
				return nil, nil
			}
		}
	}
	return graph, owners
}

func (s *Executor) tryLocalContributionDeleteOverPending(
	ctx context.Context, keys []graphcache.EdgeContributionKey[string], op *pb.MutationOp, ts hlc.Timestamp, expiration time.Time,
) (*pb.DeleteEdgeContributionsResponse, error) {
	graph, owners := s.pendingContributionAppendOwners(keys)
	if graph == nil {
		return nil, nil
	}
	s.receiptOriginCutMu.Lock()
	publication := stagedPublication{service: s, originHeld: true}
	defer publication.leave()
	stage, err := graph.PrepareStoredEdgeContributionDeleteOverPending(ctx, keys, ts, expiration, true, owners)
	if err != nil {
		return nil, writeError(err)
	}
	if stage == nil {
		return nil, nil
	}
	publication.graph = stage
	result := stage.Result()
	existed := result.Existed()
	deleted, err := checkedDeleteOutcomes(existed, len(keys))
	if err != nil {
		return nil, err
	}
	effect, err := s.newLocalGraphDeleteEffectLocked(op, ts, expiration, result.AcceptedIndexes())
	if err != nil {
		return nil, err
	}
	if err := publication.commitContributionDeleteOverPending(ctx, stage, effect, ts, nil, ""); err != nil {
		return nil, err
	}
	if s.onAppend != nil {
		s.onAppend()
	}
	return &pb.DeleteEdgeContributionsResponse{Existed: existed, Deleted: deleted}, nil
}

func (p *stagedPublication) commitContributionDeleteOverPending(
	ctx context.Context, stage *graphcache.EdgeContributionDeleteTransaction[string, *pb.Vertex],
	effect *graphDeleteEffectEnvelope, ts hlc.Timestamp, pending *pendingMutation, name string,
) error {
	disposition, err := p.commitGraph(ctx, effect, effect.GraphMutation(), ts, stage, stage.Apply, stage.Commit)
	if !p.attempted || disposition == publicationPublished {
		return err
	}
	rpcErr := publicationRPCError(err, disposition)
	if !canRetainStagedGraphWAL(disposition, err) || errors.Is(err, graphstore.ErrInvalidRow) {
		return rpcErr
	}
	effect.contributionRows = stage.RetainPendingContributionDelete()
	if effect.contributionRows == nil {
		return rpcErr
	}
	stage.Commit()
	if pending == nil {
		return p.service.retainLocalGraphPublicationLocked(effect.GraphMutation(), effect, nil, err)
	}
	pending.applied, pending.opName, pending.walOp = true, name, effect
	p.service.markGraphWALPublicationFault(pending, err)
	return rpcErr
}

func (s *Executor) storedExactEdgeDeleteGraphLocked(keys []graphcache.EdgeKey[string]) *graphcache.GraphCache[string, *pb.Vertex] {
	if graph := s.storedEdgeGraphLocked(); graph != nil {
		if s.tombstoneTTL > 0 || graph.UsesSettledUnprojectedEdgeHeaders() {
			return graph
		}
		return nil
	}
	graph := s.dirtyStoredDeleteGraphLocked()
	if graph == nil || !graph.StorageBoundTo(s.runtime.GraphStore()) || !graph.UsesSettledUnprojectedEdgeHeaders() {
		return nil
	}
	endpoints := make(map[string]struct{}, 2*len(keys))
	for _, key := range keys {
		endpoints[key.Tail], endpoints[key.Head] = struct{}{}, struct{}{}
	}
	if !s.canStageDisjointEdgeEndpointsLocked(endpoints) {
		return nil
	}
	return graph
}

func (s *Executor) dirtyStoredDeleteGraphLocked() *graphcache.GraphCache[string, *pb.Vertex] {
	if s.receiptUsesDurableEdgeTopology() {
		return s.dirtyStoredEdgeGraphLocked()
	}
	return s.dirtyGraphOnlyStoredEdgeGraphLocked()
}

func (s *Executor) needsSettledEdgeDeletePreimage() bool {
	if s.receiptUsesDurableEdgeTopology() {
		return true
	}
	graph := s.graphFirstEdgeStorage()
	return graph != nil && graph.UsesSettledUnprojectedEdgeHeaders()
}

func (s *Executor) canStageDisjointContributionDeleteLocked(keys []graphcache.EdgeContributionKey[string]) bool {
	endpoints := make(map[string]struct{}, 2*len(keys))
	for _, key := range keys {
		endpoints[key.Tail], endpoints[key.Head] = struct{}{}, struct{}{}
	}
	return s.canStageDisjointEdgeEndpointsLocked(endpoints)
}

// A Delete stage can use the original selected Sources while every unpublished
// Graph owner is outside the request's endpoint scope. Count only exact
// fault owners, independently of the backlog of unapplied deliveries.
func (s *Executor) canStageDisjointEdgeEndpointsLocked(endpoints map[string]struct{}) bool {
	return s.allTrackedGraphWALOwnersMatchLocked(func(op mutationlog.MutationOp) bool {
		return !pendingGraphEffectTouchesEdgeEndpoints(op, endpoints)
	})
}

func (s *Executor) allTrackedGraphWALOwnersMatchLocked(matches func(mutationlog.MutationOp) bool) bool {
	if s.publicationFaultCount == 0 || s.snapshotInstallFaulted || s.receiptCommitFaulted || s.storageFault() != nil {
		return false
	}
	covered := 0
	check := func(origin hlc.NodeID, pending *pendingMutation) bool {
		if pending == nil || !pending.ownsGraphWALOrigin(origin, pending.mutation.GetSeq()) ||
			!matches(pending.walOp) {
			return false
		}
		covered++
		return true
	}
	var localOrigin hlc.NodeID
	if pending := s.pendingLocalMutation; pending != nil {
		if s.clock == nil {
			return false
		}
		localOrigin = s.clock.NodeID()
		if !check(localOrigin, pending) {
			return false
		}
	}
	for origin := range s.pendingGraphOwners {
		if origin == localOrigin || !check(origin, s.provedPeerGraphOwner(origin)) {
			return false
		}
	}
	return covered == s.publicationFaultCount
}

func pendingGraphEffectTouchesEdgeEndpoints(op mutationlog.MutationOp, endpoints map[string]struct{}) bool {
	touchesVertex := func(key string) bool {
		_, found := endpoints[key]
		return found
	}
	touchesEdge := func(key graphcache.EdgeKey[string]) bool {
		return touchesVertex(key.Tail) || touchesVertex(key.Head)
	}
	return pendingGraphEffectTouchesKeys(op, touchesVertex, touchesEdge)
}

func pendingGraphEffectTouchesKeys(op mutationlog.MutationOp, touchesVertex func(string) bool, touchesEdge func(graphcache.EdgeKey[string]) bool) bool {
	if effect, ok := op.(*graphDeleteEffectEnvelope); ok && effect != nil && effect.contributionRows != nil {
		return effect.contributionRows.TouchesEdges(touchesEdge)
	}
	m, err := graphEffectMutation(op)
	if err != nil {
		return true
	}
	keys, err := tarpMutationKeys(m)
	if err != nil {
		return true
	}
	switch effect := op.(type) {
	case *graphAddEffectEnvelope:
		keys = graphOnlyAddStorageKeys(keys, effect)
	case *graphPutEffectEnvelope:
		if touchesVertex != nil && effect.writesImplicitVertex(touchesVertex) {
			return true
		}
		keys, err = graphOnlyPutStorageKeys(keys, effect)
		if err != nil {
			return true
		}
	case *graphDeleteEffectEnvelope:
		keys = graphOnlyDeleteStorageKeys(keys, effect)
	}
	return touchesVertex != nil && slices.ContainsFunc(keys.Vertices, touchesVertex) || slices.ContainsFunc(keys.Edges, touchesEdge)
}

func (s *Executor) commitLocalStoredDelete(
	ctx context.Context, graph *graphcache.GraphCache[string, *pb.Vertex],
	op *pb.MutationOp, ts hlc.Timestamp, expiration time.Time,
) ([]bool, int32, error) {
	s.receiptOriginCutMu.Lock()
	defer s.receiptOriginCutMu.Unlock()
	publication := stagedPublication{service: s}
	defer publication.failClosedOnPanic()
	stage, err := prepareStoredDelete(ctx, graph, op, ts, expiration, true)
	if err != nil {
		return nil, 0, err
	}
	defer stage.Abort()
	result := stage.Result()
	existed := result.Existed()
	count, _ := graphDeleteRequestCount(&pb.Mutation{Op: op})
	deleted, err := checkedDeleteOutcomes(existed, count)
	if err != nil {
		return nil, 0, err
	}
	if err := publication.commitLocalStoredDelete(ctx, stage, op, ts, expiration, result.AcceptedIndexes()); err != nil {
		return nil, 0, err
	}
	return existed, deleted, nil
}

func (p *stagedPublication) commitLocalStoredDelete(ctx context.Context, stage storedDeleteStage, op *pb.MutationOp, ts hlc.Timestamp, expiration time.Time, accepted []int) error {
	effect, err := p.service.newLocalGraphDeleteEffectLocked(op, ts, expiration, accepted)
	if err != nil {
		return err
	}
	if err := p.publishStagedGraph(ctx, effect, ts, stage, stage.Apply, stage.Commit); err != nil {
		return err
	}
	if p.service.onAppend != nil {
		p.service.onAppend()
	}
	return nil
}

func edgeContributionDeleteMutationKeys(op *pb.MutationOp) ([]graphcache.EdgeContributionKey[string], string, error) {
	var wireKeys []*pb.EdgeContributionKey
	var opName string
	switch entry := op.GetOp().(type) {
	case *pb.MutationOp_DeleteEdgeContribution:
		wireKeys = []*pb.EdgeContributionKey{{
			Tail: entry.DeleteEdgeContribution.GetTail(), Head: entry.DeleteEdgeContribution.GetHead(),
			ContribId: entry.DeleteEdgeContribution.GetContribId(),
		}}
		opName = "DeleteEdgeContribution"
	case *pb.MutationOp_DeleteEdgeContributions:
		wireKeys = entry.DeleteEdgeContributions.GetContributions()
		opName = "DeleteEdgeContributions"
	default:
		return nil, "", nil
	}
	keys, err := edgeContributionKeysFromWire(wireKeys)
	return keys, opName, err
}

// An empty name leaves an unsupported mutation or dirty cut on the existing
// path. An admitted durable stage only advances the origin after WAL success.
func (s *Executor) commitReplicatedStoredDelete(ctx context.Context, pending *pendingMutation) (string, error) {
	m := pending.mutation
	var name string
	switch m.GetOp().GetOp().(type) {
	case *pb.MutationOp_DeleteEdge:
		name = "DeleteEdge"
	case *pb.MutationOp_DeleteEdges:
		name = "DeleteEdges"
	case *pb.MutationOp_DeleteEdgeContribution:
		name = "DeleteEdgeContribution"
	case *pb.MutationOp_DeleteEdgeContributions:
		name = "DeleteEdgeContributions"
	default:
		return "", nil
	}
	var graph *graphcache.GraphCache[string, *pb.Vertex]
	var edgeKeys []graphcache.EdgeKey[string]
	var contributionKeys []graphcache.EdgeContributionKey[string]
	var contributionOwners map[graphcache.EdgeKey[string]]graphcache.AppliedEdgeRemovals[string]
	var overPending bool
	if name == "DeleteEdgeContribution" || name == "DeleteEdgeContributions" {
		if s.tombstoneTTL <= 0 {
			return "", nil
		}
		keys, _, err := edgeContributionDeleteMutationKeys(m.GetOp())
		if err != nil {
			return "", connect.NewError(connect.CodeInvalidArgument, err)
		}
		contributionKeys = keys
		graph = s.storedContributionDeleteGraphLocked(keys)
		if graph == nil {
			graph, contributionOwners = s.pendingContributionAppendOwners(keys)
		}
	} else {
		edgeKeys = exactEdgeDeleteMutationKeys(m.GetOp())
		graph = s.storedExactEdgeDeleteGraphLocked(edgeKeys)
		if graph == nil && s.tombstoneTTL > 0 {
			graph = s.dirtyGraphOnlyStoredEdgeGraphLocked()
			overPending = graph != nil
		}
	}
	if graph == nil {
		if s.receiptUsesDurableEdgeTopology() {
			return "", connect.NewError(connect.CodeUnavailable, errPendingGraphFirstEdgeRepair)
		}
		return "", nil
	}
	expiration, err := s.validateIncomingTombstoneExpiration(m)
	if err != nil {
		return "", connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("replication: %w", err))
	}
	if overPending {
		if err := s.checkPendingGraphFirstEdgeOverlap(m); err != nil {
			return "", err
		}
	}
	ts := hlcFromProto(m.GetHlc())
	s.receiptOriginCutMu.Lock()
	publication := stagedPublication{service: s, originHeld: true}
	defer publication.leave()
	if len(contributionOwners) != 0 {
		stage, err := graph.PrepareStoredEdgeContributionDeleteOverPending(ctx, contributionKeys, ts, expiration, false, contributionOwners)
		if err != nil {
			return "", writeError(err)
		}
		if stage == nil {
			return "", nil
		}
		publication.graph = stage
		effect, err := newOwnedGraphDeleteEffectEnvelope(m, stage.Result().AcceptedIndexes())
		if err != nil {
			return "", connect.NewError(connect.CodeInternal, fmt.Errorf("replication Delete evidence: %w", err))
		}
		if err := publication.commitContributionDeleteOverPending(ctx, stage, effect, ts, pending, name); err != nil {
			return "", err
		}
		return name, nil
	}
	if overPending {
		stage, err := graph.BeginStoredPeerEdgeDeletesOverPending(ctx, edgeKeys, ts, expiration)
		if err != nil {
			return "", writeError(err)
		}
		if stage == nil {
			return "", nil
		}
		publication.graph = stage
		effect, err := newOwnedGraphDeleteEffectEnvelope(m, allAcceptedIndexes(len(edgeKeys)))
		if err != nil {
			return "", connect.NewError(connect.CodeInternal, fmt.Errorf("replication Delete evidence: %w", err))
		}
		if retained, err := publication.commitEdgeReset(ctx, stage, effect, ts, true); err != nil {
			if retained != nil {
				effect.ownedReset = retained
				s.retainReplicatedEdgeReset(pending, name, effect, err)
			}
			return "", err
		}
		return name, nil
	}
	stage, err := prepareStoredDelete(ctx, graph, m.GetOp(), ts, expiration, false)
	if err != nil {
		return "", err
	}
	publication.graph = stage
	effect, err := newOwnedGraphDeleteEffectEnvelope(m, stage.Result().AcceptedIndexes())
	if err != nil {
		return "", connect.NewError(connect.CodeInternal, fmt.Errorf("replication Delete evidence: %w", err))
	}
	if err := publication.publishStagedGraph(ctx, effect, ts, stage, stage.Apply, stage.Commit); err != nil {
		return "", err
	}
	return name, nil
}

// The graph-first route keeps the applied view for causal decisions. Its
// durable relay receives only this writer's captured point edits.
func (s *Executor) applyGraphFirstContributionDelete(
	keys []graphcache.EdgeContributionKey[string], stamp hlc.Timestamp, expiration time.Time, local bool,
) (graphcache.DeleteOutcomes, *graphcache.AppliedContributionDeletes[string, *pb.Vertex], error) {
	if graph, ok := s.mutations.(*graphcache.GraphCache[string, *pb.Vertex]); ok &&
		s.runtime != nil && s.runtime.tarp != nil && s.runtime.graph == graph &&
		(!local || !s.runtime.ReceiptsEnabled()) {
		return graph.ApplyContributionDeletesCapturingRows(keys, stamp, expiration, local)
	}
	if local {
		outcomes, err := s.mutations.DeleteEdgeContributionsHLCDecisionsChecked(keys, stamp, expiration)
		return outcomes, nil, err
	}
	outcomes, err := s.mutations.DeleteEdgeContributionsHLCDecisions(keys, stamp, expiration)
	return outcomes, nil, err
}

type storedDeleteStage interface {
	stagedGraph
	Apply()
	Result() graphcache.DeleteOutcomes
}

func exactEdgeDeleteMutationKeys(op *pb.MutationOp) []graphcache.EdgeKey[string] {
	switch req := op.GetOp().(type) {
	case *pb.MutationOp_DeleteEdge:
		return []graphcache.EdgeKey[string]{{Tail: req.DeleteEdge.GetTail(), Head: req.DeleteEdge.GetHead()}}
	case *pb.MutationOp_DeleteEdges:
		keys := make([]graphcache.EdgeKey[string], 0, len(req.DeleteEdges.GetEdges()))
		for _, edge := range req.DeleteEdges.GetEdges() {
			keys = append(keys, graphcache.EdgeKey[string]{Tail: edge.GetTail(), Head: edge.GetHead()})
		}
		return keys
	default:
		return nil
	}
}

func prepareStoredDelete(ctx context.Context, graph *graphcache.GraphCache[string, *pb.Vertex], op *pb.MutationOp, ts hlc.Timestamp, expiration time.Time, local bool) (storedDeleteStage, error) {
	switch op.GetOp().(type) {
	case *pb.MutationOp_DeleteEdge, *pb.MutationOp_DeleteEdges:
		stage, err := graph.PrepareStoredEdgeDelete(ctx, exactEdgeDeleteMutationKeys(op), ts, expiration, local)
		if err != nil {
			return nil, writeError(err)
		}
		return stage, nil
	case *pb.MutationOp_DeleteEdgeContribution, *pb.MutationOp_DeleteEdgeContributions:
		ids, _, err := edgeContributionDeleteMutationKeys(op)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		var stage storedDeleteStage
		if local {
			stage, err = graph.PrepareStoredEdgeContributionDelete(ctx, ids, ts, expiration)
		} else {
			stage, err = graph.PrepareStoredReplicatedEdgeContributionDelete(ctx, ids, ts, expiration)
		}
		if err != nil {
			return nil, writeError(err)
		}
		return stage, nil
	default:
		return nil, errors.New("unsupported stored Edge Delete")
	}
}
