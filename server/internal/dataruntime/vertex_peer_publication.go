package dataruntime

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/tarp"
)

// commitReplicatedGraphOnlyVertex selects the shared staged owner on a
// certified cut. The pending queue owns the immutable Original, and the
// replication gate excludes another publisher through Origin release.
func (s *Executor) commitReplicatedGraphOnlyVertex(ctx context.Context, pending *pendingMutation) (string, error) {
	m := pending.mutation
	var deleteName string
	var deleteKeys []string
	switch op := m.GetOp().GetOp().(type) {
	case *pb.MutationOp_PutVertex, *pb.MutationOp_PutVertices, *pb.MutationOp_ReplicatedPutVertices:
	case *pb.MutationOp_DeleteVertex:
		deleteName, deleteKeys = "DeleteVertex", []string{op.DeleteVertex.GetKey()}
	case *pb.MutationOp_DeleteVertices:
		deleteName, deleteKeys = "DeleteVertices", op.DeleteVertices.GetKeys()
	default:
		return "", nil
	}
	graph := s.cleanStoredGraphLocked()
	if graph == nil || s.runtime.tarp == nil || s.runtime.ReceiptsEnabled() || !graph.UsesSettledUnprojectedEdgeHeaders() {
		return "", nil
	}
	if deleteName != "" {
		if len(deleteKeys) == 0 || s.runtime.namespaceFormat != keyspace.Version {
			return "", nil
		}
		return s.commitReplicatedGraphOnlyVertexDelete(ctx, graph, pending, deleteName, deleteKeys)
	}
	return s.commitReplicatedGraphOnlyVertexPut(ctx, graph, pending)
}

func (s *Executor) commitReplicatedGraphOnlyVertexPut(
	ctx context.Context, graph *graphcache.GraphCache[string, *pb.Vertex], pending *pendingMutation,
) (string, error) {
	m := pending.mutation
	name, items, err := replicatedVertexPutItems(m.GetOp())
	if err != nil || len(items) == 0 {
		return "", err
	}

	publication := stagedPublication{service: s}
	defer publication.leave()
	if err := publication.enterOrigin(ctx); err != nil {
		return "", err
	}
	stamp := hlcFromProto(m.GetHlc())
	stage, err := graph.BeginStoredGraphOnlyPeerVertexPut(ctx, items, stamp, graphstorage.EqualVertexBytes)
	if errors.Is(err, graphcache.ErrStoredVertexPutPreimage) || errors.Is(err, graphcache.ErrStoredVertexAbsencePending) {
		return "", nil // Preserve the existing ordered proof for pending overlap.
	}
	if err != nil {
		return "", localVertexStageWriteError(err)
	}
	publication.graph = stage
	outcomes := stage.Result().Outcomes
	effect, err := newOwnedGraphPutEffectEnvelope(m, outcomes)
	if err != nil {
		return "", connect.NewError(connect.CodeInternal, fmt.Errorf("replication Put evidence: %w", err))
	}

	disposition, err := publication.commitGraph(ctx, effect, m, stamp, stage, stage.ApplyPreparedPeerPut, stage.Commit)
	if !publication.attempted {
		return "", err
	}
	if disposition == publicationPublished {
		s.observeReplicatedVertexPut(outcomes)
		return name, nil
	}

	if !canRetainPeerVertexWAL(disposition, err) {
		return "", publicationRPCError(err, disposition)
	}

	final, repair, retainErr := stage.RetainPeerPutForRepair()
	if retainErr != nil {
		return "", publicationRPCError(errors.Join(err, retainErr), disposition)
	}
	if repair != nil {
		owner := &storedVertexEffects{
			stamp: stamp, lineage: repair.Lineage(), items: make([]storedVertexEffect, len(final)),
			absence: repair.Absence(), putRepair: repair,
		}
		for n, i := range final {
			item := items[i]
			owner.items[n].key = item.Key
			if outcomes[i] == graphcache.PutOutcomeAppliedAndLive {
				owner.items[n].vertex, owner.items[n].expiration = item.Value, item.Expiration
			}
		}
		effect.ownedVertices = owner
	}
	stage.Commit()
	pending.applied, pending.opName, pending.walOp = true, name, effect
	s.markGraphWALPublicationFault(pending, err)
	s.observeReplicatedVertexPut(outcomes)
	return "", publicationRPCError(err, disposition)
}

func (s *Executor) commitReplicatedGraphOnlyVertexDelete(
	ctx context.Context, graph *graphcache.GraphCache[string, *pb.Vertex], pending *pendingMutation, name string, keys []string,
) (string, error) {
	m := pending.mutation
	expiration, err := s.validateIncomingTombstoneExpiration(m)
	if err != nil {
		return "", connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("replication: %w", err))
	}
	publication := stagedPublication{service: s}
	defer publication.leave()
	if err := publication.enterOrigin(ctx); err != nil {
		return "", err
	}
	stamp := hlcFromProto(m.GetHlc())
	stage, err := graph.BeginStoredGraphOnlyPeerVertexDelete(ctx, keys, stamp, expiration)
	if errors.Is(err, graphcache.ErrStoredVertexPutPreimage) || errors.Is(err, graphcache.ErrStoredVertexAbsencePending) {
		return "", nil
	}
	if err != nil {
		return "", localVertexStageWriteError(err)
	}
	publication.graph = stage
	outcomes := stage.Result()
	effect, err := newOwnedGraphDeleteEffectEnvelope(m, outcomes.AcceptedIndexes())
	if err != nil {
		return "", connect.NewError(connect.CodeInternal, fmt.Errorf("replication Delete evidence: %w", err))
	}

	disposition, err := publication.commitGraph(ctx, effect, m, stamp, stage, stage.ApplyPreparedPeerDelete, stage.Commit)
	if !publication.attempted {
		return "", err
	}
	if disposition == publicationPublished {
		return name, nil
	}
	if !canRetainPeerVertexWAL(disposition, err) {
		return "", publicationRPCError(err, disposition)
	}

	absence, retainErr := stage.RetainForRepair()
	if retainErr != nil {
		return "", publicationRPCError(errors.Join(err, retainErr), disposition)
	}
	if expiration.IsZero() {
		effect.vertexAbsence = absence
	} else if absence != nil {
		floor := graphstore.Floor{HLC: stamp, Expiration: expiration}
		effect.ownedVertices = storedVertexTombstoneEffects(vertexDeleteWALKeys(keys, outcomes), floor, absence)
	}
	stage.Commit()
	pending.applied, pending.opName, pending.walOp = true, name, effect
	s.markGraphWALPublicationFault(pending, err)
	return "", publicationRPCError(err, disposition)
}

func canRetainPeerVertexWAL(disposition publicationDisposition, err error) bool {
	var definite *mutationlog.DefiniteWALAbort
	return disposition == publicationNotApplied && errors.As(err, &definite) &&
		!errors.Is(err, graphcache.ErrStoredVertexWriterPreimage) && !errors.Is(err, graphstore.ErrRowRunScratchBudget) &&
		!errors.Is(err, tarp.ErrTooLarge) && diskSearchWriteRejection(err) == nil
}
