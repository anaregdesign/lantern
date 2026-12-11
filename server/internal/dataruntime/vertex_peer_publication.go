package dataruntime

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
)

// commitReplicatedGraphOnlyVertex selects the shared staged owner on a
// certified cut. A dirty cut must prove disjointness or the one supported
// finite Put overlap. The queue owns the immutable Original through release.
func (s *Executor) commitReplicatedGraphOnlyVertex(ctx context.Context, m *pb.Mutation) (string, error) {
	var deleteName string
	var keys []string
	switch op := m.GetOp().GetOp().(type) {
	case *pb.MutationOp_PutVertex, *pb.MutationOp_PutVertices, *pb.MutationOp_ReplicatedPutVertices:
	case *pb.MutationOp_DeleteVertex:
		deleteName, keys = "DeleteVertex", []string{op.DeleteVertex.GetKey()}
	case *pb.MutationOp_DeleteVertices:
		deleteName, keys = "DeleteVertices", op.DeleteVertices.GetKeys()
	default:
		return "", nil
	}
	graph := s.cleanStoredGraphLocked()
	overPending := s.publicationFaultCount != 0
	if overPending {
		graph = s.dirtyGraphOnlyStoredEdgeGraphLocked()
	}
	if graph == nil || s.runtime.tarp == nil || s.runtime.ReceiptsEnabled() || !graph.UsesSettledUnprojectedEdgeHeaders() {
		return "", nil
	}
	certified := s.hasCertifiedGraphOnlyVertexOwner(graph)
	var putName string
	var items []graphcache.VertexItem[string, *pb.Vertex]
	var overlappingPut *pendingVertexPutCut
	if deleteName != "" {
		if !certified {
			return "", nil
		}
	} else {
		var err error
		putName, items, err = replicatedVertexPutItems(m.GetOp())
		if err != nil {
			return "", err
		}
		if len(items) == 0 {
			if certified {
				return s.publishEmptyPeerPut(ctx, m, putName)
			}
			return "", nil
		}
		if overPending {
			keys = peerVertexItemKeys(items)
		}
	}
	if overPending {
		if !certified {
			return "", nil
		}
		// An empty Delete publishes only Origin and Relay.
		if len(keys) != 0 && !s.canUseGraphOnlyConnectedVertexCutLocked(keys) {
			if len(items) != 1 || !items[0].CausalBarrier {
				return "", localVertexStageWriteError(graphcache.ErrStoredVertexPutPreimage)
			}
			cut, err := s.pendingVertexPutCut(ctx, m, true)
			if err != nil {
				return "", err
			}
			if cut == nil || !cut.oneLivePut {
				return "", localVertexStageWriteError(graphcache.ErrStoredVertexPutPreimage)
			}
			if _, err := s.exactVertexMutationCut(m, cut, false); err != nil {
				return "", err
			}
			overlappingPut = cut
		}
	}

	publication := stagedPublication{service: s}
	defer publication.leave()
	if overPending {
		// The serving gate preserves the scope proof through release.
		s.receiptOriginCutMu.Lock()
		publication.originHeld = true
	} else if err := publication.enterOrigin(ctx); err != nil {
		return "", err
	}
	if deleteName != "" {
		return publication.commitGraphOnlyPeerVertexDelete(ctx, graph, m, deleteName, keys)
	}
	return publication.commitGraphOnlyPeerVertexPut(ctx, graph, m, putName, items, certified, overlappingPut)
}

func (p *stagedPublication) commitGraphOnlyPeerVertexPut(
	ctx context.Context, graph *graphcache.GraphCache[string, *pb.Vertex], m *pb.Mutation, name string,
	items []graphcache.VertexItem[string, *pb.Vertex], certified bool, overlappingPut *pendingVertexPutCut,
) (string, error) {
	stamp := hlcFromProto(m.GetHlc())
	var stage *graphcache.VertexPutTransaction[string, *pb.Vertex]
	var err error
	if overlappingPut != nil {
		key := items[0].Key
		stage, err = graph.BeginStoredGraphOnlyPeerVertexBarrierOverLivePut(ctx, key, stamp, overlappingPut.lineage, overlappingPut.owners[key])
	} else {
		stage, err = graph.BeginStoredGraphOnlyPeerVertexPut(ctx, items, stamp, graphstorage.EqualVertexBytes)
	}
	if !certified && (errors.Is(err, graphcache.ErrStoredVertexPutPreimage) || errors.Is(err, graphcache.ErrStoredVertexAbsencePending)) {
		return "", nil // Only embedded profiles can fall back after this decline.
	}
	if err != nil {
		return "", localVertexStageWriteError(err)
	}
	p.graph = stage
	outcomes := stage.Result().Outcomes
	effect, err := newOwnedGraphPutEffectEnvelope(m, outcomes)
	if err != nil {
		return "", connect.NewError(connect.CodeInternal, fmt.Errorf("replication Put evidence: %w", err))
	}

	if err := p.publishStagedGraph(ctx, effect, stamp, stage, stage.ApplyPreparedPeerPut, stage.Commit); err != nil {
		return "", err
	}
	p.service.observeReplicatedVertexPut(outcomes)
	return name, nil
}

func (p *stagedPublication) commitGraphOnlyPeerVertexDelete(
	ctx context.Context, graph *graphcache.GraphCache[string, *pb.Vertex], m *pb.Mutation, name string, keys []string,
) (string, error) {
	expiration, err := p.service.validateIncomingTombstoneExpiration(m)
	if err != nil {
		return "", connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("replication: %w", err))
	}
	stamp := hlcFromProto(m.GetHlc())
	stage, err := graph.BeginStoredGraphOnlyPeerVertexDelete(ctx, keys, stamp, expiration)
	if err != nil {
		return "", localVertexStageWriteError(err)
	}
	p.graph = stage
	outcomes := stage.Result()
	effect, err := newOwnedGraphDeleteEffectEnvelope(m, outcomes.AcceptedIndexes())
	if err != nil {
		return "", connect.NewError(connect.CodeInternal, fmt.Errorf("replication Delete evidence: %w", err))
	}

	if err := p.publishStagedGraph(ctx, effect, stamp, stage, stage.ApplyPreparedPeerDelete, stage.Commit); err != nil {
		return "", err
	}
	return name, nil
}

func (s *Executor) hasCertifiedGraphOnlyVertexOwner(graph *graphcache.GraphCache[string, *pb.Vertex]) bool {
	return graph != nil && s.runtime != nil && s.runtime.tarp != nil && !s.runtime.ReceiptsEnabled() &&
		s.runtime.namespaceFormat == keyspace.Version && graph.StorageBoundTo(s.runtime.GraphStore()) &&
		graph.UsesSettledUnprojectedEdgeHeaders()
}
