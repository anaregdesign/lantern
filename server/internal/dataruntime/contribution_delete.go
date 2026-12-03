package dataruntime

import (
	"context"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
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
	if err := p.commitStoredDelete(ctx, stage, effect, ts); err != nil {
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
func (s *Executor) commitReplicatedStoredDelete(ctx context.Context, m *pb.Mutation) (string, error) {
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
	if s.tombstoneTTL <= 0 {
		return "", nil
	}
	graph := s.storedEdgeGraphLocked()
	if graph == nil {
		return "", nil
	}
	expiration, err := s.validateIncomingTombstoneExpiration(m)
	if err != nil {
		return "", connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("replication: %w", err))
	}
	ts := hlcFromProto(m.GetHlc())
	s.receiptOriginCutMu.Lock()
	defer s.receiptOriginCutMu.Unlock()
	publication := stagedPublication{service: s}
	defer publication.failClosedOnPanic()
	stage, err := prepareStoredDelete(ctx, graph, m.GetOp(), ts, expiration, false)
	if err != nil {
		return "", err
	}
	defer stage.Abort()
	effect, err := newGraphDeleteEffectEnvelope(m, stage.Result().AcceptedIndexes())
	if err != nil {
		return "", connect.NewError(connect.CodeInternal, fmt.Errorf("replication Delete evidence: %w", err))
	}
	if err := publication.commitStoredDelete(ctx, stage, effect, ts); err != nil {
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

func prepareStoredDelete(ctx context.Context, graph *graphcache.GraphCache[string, *pb.Vertex], op *pb.MutationOp, ts hlc.Timestamp, expiration time.Time, local bool) (storedDeleteStage, error) {
	var keys []graphcache.EdgeKey[string]
	switch req := op.GetOp().(type) {
	case *pb.MutationOp_DeleteEdge:
		keys = []graphcache.EdgeKey[string]{{Tail: req.DeleteEdge.GetTail(), Head: req.DeleteEdge.GetHead()}}
	case *pb.MutationOp_DeleteEdges:
		keys = make([]graphcache.EdgeKey[string], 0, len(req.DeleteEdges.GetEdges()))
		for _, edge := range req.DeleteEdges.GetEdges() {
			keys = append(keys, graphcache.EdgeKey[string]{Tail: edge.GetTail(), Head: edge.GetHead()})
		}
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
	stage, err := graph.PrepareStoredEdgeDelete(ctx, keys, ts, expiration, local)
	if err != nil {
		return nil, writeError(err)
	}
	return stage, nil
}

func (p *stagedPublication) commitStoredDelete(
	ctx context.Context, stage storedDeleteStage,
	effect *graphDeleteEffectEnvelope, ts hlc.Timestamp,
) error {
	m := effect.GraphMutation()
	originTx, ok := p.service.origins.stageNext(hlc.NodeID(m.GetOrigin()), m.GetSeq(), ts)
	if !ok {
		return connect.NewError(connect.CodeInternal, errors.New("edge Delete could not stage contiguous origin sequence"))
	}
	defer originTx.Abort()
	if err := ctx.Err(); err != nil {
		return rpcwire.ContextError(err)
	}
	stage.Apply()
	if err := p.commit(effect, ts, nil, stage.Commit, originTx, stage); err != nil {
		return err
	}
	return nil
}
