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
	"github.com/anaregdesign/tarp"
)

// commitReplicatedGraphOnlyVertexPut selects the transaction only on a clean
// certified cut. The pending queue already owns the immutable Original and the
// replication gate excludes another publisher through the Origin release.
func (s *Executor) commitReplicatedGraphOnlyVertexPut(ctx context.Context, pending *pendingMutation) (string, error) {
	m := pending.mutation
	switch m.GetOp().GetOp().(type) {
	case *pb.MutationOp_PutVertex, *pb.MutationOp_PutVertices, *pb.MutationOp_ReplicatedPutVertices:
	default:
		return "", nil
	}
	graph := s.cleanStoredGraphLocked()
	if graph == nil || s.runtime.tarp == nil || s.runtime.ReceiptsEnabled() || !graph.UsesSettledUnprojectedEdgeHeaders() {
		return "", nil
	}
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

	var definite *mutationlog.DefiniteWALAbort
	if disposition != publicationNotApplied || !errors.As(err, &definite) ||
		errors.Is(err, graphcache.ErrStoredVertexWriterPreimage) || errors.Is(err, graphstore.ErrRowRunScratchBudget) ||
		errors.Is(err, tarp.ErrTooLarge) || diskSearchWriteRejection(err) != nil {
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
