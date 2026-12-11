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
	"github.com/anaregdesign/lantern/core/search"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/prototime"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
	"github.com/anaregdesign/tarp"
)

// The caller owns the serving publication gate. A failed append can leave
// a graph-first effect applied in RAM while its Tarp postimage is absent.
// Keep those pending effects authoritative until the exact relay repair.
func (s *Executor) cleanStoredGraphLocked() *graphcache.GraphCache[string, *pb.Vertex] {
	if s.publicationFaultCount != 0 || s.runtime == nil {
		return nil
	}
	graph, _ := s.cache.(*graphcache.GraphCache[string, *pb.Vertex])
	if graph == nil || graph != s.runtime.graph || !graph.StorageBoundTo(s.runtime.GraphStore()) {
		return nil
	}
	return graph
}

func (s *Executor) sparseReceiptVertexGraph() *graphcache.GraphCache[string, *pb.Vertex] {
	if s.runtime == nil || !s.runtime.ReceiptsEnabled() {
		return nil
	}
	graph := s.runtime.graph
	if graph == nil || !graph.OmitsPermanentIsolatedVertices() {
		return nil
	}
	return graph
}

// Resolve the selected Vertex cut before observing the peer's durable clock.
// The serving writer gate keeps the same scope proof through publication.
func (s *Executor) replicatedSparseReceiptVertexGraphLocked(m *pb.Mutation) (*graphcache.GraphCache[string, *pb.Vertex], error) {
	switch m.GetOp().GetOp().(type) {
	case *pb.MutationOp_PutVertex, *pb.MutationOp_PutVertices, *pb.MutationOp_ReplicatedPutVertices,
		*pb.MutationOp_DeleteVertex, *pb.MutationOp_DeleteVertices:
	default:
		return nil, nil
	}
	graph := s.sparseReceiptVertexGraph()
	if graph == nil {
		return nil, nil
	}
	if s.cleanStoredGraphLocked() == graph {
		return graph, nil
	}
	keys, err := tarpMutationKeys(m)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if err := s.checkDisjointSparseReceiptVerticesLocked(graph, keys.Vertices); err != nil {
		return nil, err
	}
	return graph, nil
}

func (s *Executor) checkDisjointSparseReceiptVerticesLocked(graph *graphcache.GraphCache[string, *pb.Vertex], keys []string) error {
	if s.runtime.namespaceFormat != keyspace.Version || s.cache != graph || s.dirtyStoredEdgeGraphLocked() != graph ||
		!graph.StorageBoundTo(s.runtime.GraphStore()) || !graph.UsesSettledUnprojectedEdgeHeaders() ||
		!graph.RetainsDanglingEdgeHistory() {
		return publicationGapError()
	}
	endpoints := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		endpoints[key] = struct{}{}
	}
	if !s.canStageDisjointEdgeEndpointsLocked(endpoints) {
		return connect.NewError(connect.CodeUnavailable, errPendingVertexPutRepair)
	}
	return nil
}

// The caller proved independence under the serving gate before entering a
// dirty cut. Keep the Receipt Origin latch through stage release.
func (p *stagedPublication) enterSparseReceiptVertexOrigin(ctx context.Context) error {
	if p.service.publicationFaultCount == 0 {
		return p.enterOrigin(ctx)
	}
	p.service.receiptOriginCutMu.Lock()
	p.originHeld = true
	return nil
}

// The planner checks selected Vertex rows and incidence, not the unrelated
// Original's applied projection.
func (s *Executor) commitReplicatedSparseReceiptVertex(
	ctx context.Context, graph *graphcache.GraphCache[string, *pb.Vertex], m *pb.Mutation,
) (string, error) {
	publication := stagedPublication{service: s}
	defer publication.leave()
	if err := publication.enterSparseReceiptVertexOrigin(ctx); err != nil {
		return "", err
	}
	ts := hlcFromProto(m.GetHlc())
	switch op := m.GetOp().GetOp().(type) {
	case *pb.MutationOp_DeleteVertex:
		return "DeleteVertex", publication.publishReplicatedVertexDelete(ctx, graph, m, []string{op.DeleteVertex.GetKey()}, ts)
	case *pb.MutationOp_DeleteVertices:
		return "DeleteVertices", publication.publishReplicatedVertexDelete(ctx, graph, m, op.DeleteVertices.GetKeys(), ts)
	default:
		name, items, err := replicatedVertexPutItems(m.GetOp())
		if err != nil {
			return "", err
		}
		stage, err := graph.BeginStoredReplicatedVertexPutContext(ctx, items, ts)
		if err != nil {
			return "", localVertexStageWriteError(err)
		}
		publication.graph = stage
		outcomes := stage.Result().Outcomes
		effect, err := newOwnedGraphPutEffectEnvelope(m, outcomes)
		if err != nil {
			return "", connect.NewError(connect.CodeInternal, fmt.Errorf("replication Put evidence: %w", err))
		}
		if err := publication.publishGraph(ctx, effect, ts, stage); err != nil {
			return "", err
		}
		s.observeReplicatedVertexPut(outcomes)
		return name, nil
	}
}

func (p *stagedPublication) publishReplicatedVertexDelete(ctx context.Context, graph *graphcache.GraphCache[string, *pb.Vertex], m *pb.Mutation, keys []string, ts hlc.Timestamp) error {
	expiration, err := p.service.validateIncomingTombstoneExpiration(m)
	if err != nil {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("replication: %w", err))
	}
	var stage *graphcache.VertexDeleteTransaction[string, *pb.Vertex]
	if expiration.IsZero() {
		stage, err = graph.BeginStoredReceiptVertexDeleteWithoutTombstones(ctx, keys)
	} else {
		stage, err = graph.BeginStoredReplicatedVertexDeleteContext(ctx, keys, ts, expiration)
	}
	if err != nil {
		return localVertexStageWriteError(err)
	}
	p.graph = stage
	effect, err := newOwnedGraphDeleteEffectEnvelope(m, stage.Result().AcceptedIndexes())
	if err != nil {
		return connect.NewError(connect.CodeInternal, fmt.Errorf("replication Delete evidence: %w", err))
	}
	return p.publishGraph(ctx, effect, ts, stage)
}

func (s *Executor) putVertexBatchAtCut(items []graphcache.VertexItem[string, *pb.Vertex], ts hlc.Timestamp, ifAbsent bool, admission *graphcache.WriteAdmission) ([]graphcache.PutOutcome, error) {
	if graph := s.cleanStoredGraphLocked(); graph != nil {
		// Graph-first application and exact publication already own this
		// admitted request. Caller cancellation cannot abandon their work.
		return graph.PutVerticesFromCommittedCut(context.Background(), items, ts, ifAbsent, admission)
	}
	if ifAbsent {
		return s.mutations.PutVerticesWithExpirationIfAbsentHLCOutcomesChecked(items, ts, admission)
	}
	return s.mutations.PutVerticesWithExpirationHLCOutcomesChecked(items, ts, admission)
}

var errPendingVertexPutRepair = errors.New("Vertex Put overlaps an unrepaired Vertex write")

func (s *Executor) applyVertexPutsAtCut(ctx context.Context, items []graphcache.VertexItem[string, *pb.Vertex], ts hlc.Timestamp, cut *pendingVertexPutCut) ([]graphcache.PutOutcome, *storedVertexEffects, error) {
	if cut != nil {
		graph, _ := s.mutations.(*graphcache.GraphCache[string, *pb.Vertex])
		if graph == nil || graph != s.runtime.graph {
			return nil, nil, errPendingVertexPutRepair
		}
		if graph.OmitsPermanentIsolatedVertices() {
			if s.hasCertifiedGraphOnlyVertexOwner(graph) || !cut.oneLivePut || len(items) != 1 || !items[0].CausalBarrier {
				return nil, nil, errPendingVertexPutRepair
			}
			key := items[0].Key
			absence, err := graph.ApplyOwnedPeerVertexBarrierOverLivePut(ctx, key, ts, cut.lineage, cut.owners[key])
			if errors.Is(err, graphcache.ErrStoredVertexPutPreimage) || errors.Is(err, graphcache.ErrStoredVertexAbsencePending) {
				return nil, nil, errPendingVertexPutRepair
			}
			if err != nil {
				return nil, nil, err
			}
			owner := &storedVertexEffects{stamp: ts, lineage: cut.lineage, items: []storedVertexEffect{{key: key}}, absence: absence}
			return []graphcache.PutOutcome{graphcache.PutOutcomeExpired}, owner, nil
		}
		outcomes, final, err := graph.ApplyStoredReplicatedVertexPuts(ctx, items, ts, cut.lineage, cut.owners)
		if errors.Is(err, graphcache.ErrStoredVertexPutPreimage) {
			return nil, nil, errPendingVertexPutRepair
		}
		if err != nil || len(final) == 0 {
			return outcomes, nil, err
		}
		owner := &storedVertexEffects{stamp: ts, lineage: cut.lineage, items: make([]storedVertexEffect, len(final))}
		for n, i := range final {
			owner.items[n] = storedVertexEffect{key: items[i].Key, vertex: items[i].Value, expiration: items[i].Expiration}
		}
		return outcomes, owner, nil
	}
	graph := s.cleanStoredGraphLocked()
	dirty := graph == nil
	if dirty {
		graph = s.dirtyGraphOnlyStoredEdgeGraphLocked()
	}
	if graph == nil {
		return s.mutations.PutVerticesWithExpirationHLCOutcomes(items, ts), nil, nil
	}
	sparse := graph.OmitsPermanentIsolatedVertices()
	mayWriteTerminal := slices.ContainsFunc(items, func(item graphcache.VertexItem[string, *pb.Vertex]) bool {
		return item.CausalBarrier || !item.Expiration.IsZero()
	})
	if (sparse || mayWriteTerminal) && !s.runtime.ReceiptsEnabled() &&
		(!dirty || graph.StorageBoundTo(s.runtime.GraphStore()) && s.canOwnDisjointVertexWritesLocked(peerVertexItemKeys(items))) {
		applyCtx := ctx
		if !dirty {
			applyCtx = context.Background()
		}
		apply := graph.TryApplyOwnedPeerVertexPuts
		if !s.hasCertifiedGraphOnlyVertexOwner(graph) && s.canUseGraphOnlyConnectedVertexCutLocked(peerVertexItemKeys(items)) {
			apply = graph.TryApplyGraphOnlyPeerVertexPuts
		}
		outcomes, final, repair, err := apply(applyCtx, items, ts, graphstorage.EqualVertexBytes)
		if errors.Is(err, graphcache.ErrStoredVertexAbsencePending) || errors.Is(err, graphcache.ErrStoredVertexPutPreimage) {
			return nil, nil, errPendingVertexPutRepair
		}
		if err != nil {
			return nil, nil, err
		}
		if outcomes != nil {
			if repair == nil {
				return outcomes, nil, nil
			}
			owner := &storedVertexEffects{stamp: ts, lineage: repair.Lineage(), absence: repair.Absence(), putRepair: repair,
				items: make([]storedVertexEffect, len(final))}
			for n, i := range final {
				item := items[i]
				owner.items[n].key = item.Key
				if outcomes[i] == graphcache.PutOutcomeAppliedAndLive {
					owner.items[n].vertex, owner.items[n].expiration = item.Value, item.Expiration
				}
			}
			return outcomes, owner, nil
		}
	}
	if sparse && len(items) != 0 {
		return nil, nil, errPendingVertexPutRepair
	}
	if dirty {
		outcomes, err := graph.ApplyVertexPutsFromAppliedCut(ctx, items, ts)
		return outcomes, nil, err
	}
	outcomes, err := graph.ApplyVertexPutsFromCommittedCut(context.Background(), items, ts)
	return outcomes, nil, err
}

func peerVertexItemKeys(items []graphcache.VertexItem[string, *pb.Vertex]) []string {
	keys := make([]string, len(items))
	for i, item := range items {
		keys[i] = item.Key
	}
	return keys
}

// Prove that no earlier faulted writer can publish the proposed key.
func (s *Executor) canOwnDisjointVertexWritesLocked(keys []string) bool {
	return s.canOwnDisjointVertexScopeLocked(keys, false)
}

// A missing connected descriptor also requires stable Edge incidence. A
// protected writer may change that incidence without writing a Vertex row.
func (s *Executor) canUseGraphOnlyConnectedVertexCutLocked(keys []string) bool {
	return !s.runtime.ReceiptsEnabled() &&
		(s.publicationFaultCount == 0 || s.canOwnDisjointVertexScopeLocked(keys, true))
}

func (s *Executor) canOwnDisjointVertexScopeLocked(keys []string, includeIncidence bool) bool {
	touched := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		touched[key] = struct{}{}
	}
	touchesVertex := func(key string) bool {
		_, ok := touched[key]
		return ok
	}
	overlaps := func(op mutationlog.MutationOp) bool {
		if owner := ownedVertexEffect(op); owner != nil {
			return slices.ContainsFunc(owner.items, func(item storedVertexEffect) bool {
				return touchesVertex(item.key)
			})
		}
		return graphWriteTouchesVertexScope(op, touched, includeIncidence)
	}
	if includeIncidence && s.runtime != nil && s.hasCertifiedGraphOnlyVertexOwner(s.runtime.graph) {
		retainDangling := s.runtime.graph.RetainsDanglingEdgeHistory()
		return s.allTrackedGraphWALOwnersMatchLocked(func(op mutationlog.MutationOp) bool {
			switch effect := op.(type) {
			case *graphAddEffectEnvelope:
				if effect != nil && !effect.receiptBearing() && effect.GraphMutation().GetOp().GetNoEndpointCreation() &&
					effect.ownedRows.RequiresIsolatedStorage() && effect.ownedRows.PreservesEndpoints() {
					if retainDangling && effect.ownedRows.PreservesEndpointIncidence() {
						return true
					}
					return !effect.ownedRows.TouchesEdges(func(key graphcache.EdgeKey[string]) bool {
						return touchesVertex(key.Tail) || touchesVertex(key.Head)
					})
				}
			case *graphDeleteEffectEnvelope:
				if effect != nil && effect.contributionRows.FloorOnly() {
					return true
				}
			}
			return !overlaps(op)
		})
	}
	covered := 0
	blocked := s.anyPendingGraphEffect(func(op mutationlog.MutationOp) bool {
		covered++
		return overlaps(op)
	})
	return !blocked && covered == s.publicationFaultCount
}

func (s *Executor) deleteVerticesWithoutTombstonesLocked(ctx context.Context, keys []string) (graphcache.DeleteOutcomes, error) {
	graph := s.cleanStoredGraphLocked()
	if graph == nil {
		graph = s.dirtyGraphOnlyStoredEdgeGraphLocked()
	}
	if graph != nil {
		return graph.DeleteVerticesOutcomesContext(ctx, keys)
	}
	return s.mutations.DeleteVerticesOutcomes(keys), nil
}

func (s *Executor) deleteVertexBatchAtCut(ctx context.Context, keys []string, ts hlc.Timestamp, expiration time.Time, local bool) (graphcache.DeleteOutcomes, error) {
	if graph := s.cleanStoredGraphLocked(); graph != nil {
		return graph.DeleteVerticesFromCommittedCut(context.Background(), keys, ts, expiration, local)
	}
	if graph := s.dirtyGraphOnlyStoredEdgeGraphLocked(); graph != nil {
		return graph.DeleteVerticesFromAppliedCut(ctx, keys, ts, expiration, local)
	}
	if local {
		return s.mutations.DeleteVerticesHLCDecisionsChecked(keys, ts, expiration)
	}
	return s.mutations.DeleteVerticesHLCDecisions(keys, ts, expiration), nil
}

func (s *Executor) applyOwnedVertexDeletes(ctx context.Context, keys []string, stamp hlc.Timestamp, expiration time.Time, cut *pendingVertexPutCut, local bool) (graphcache.DeleteOutcomes, *storedVertexEffects, error) {
	if !local && !expiration.IsZero() {
		outcomes, absence, err := s.tryApplyOwnedPeerVertexDeletes(ctx, keys, stamp, expiration, cut)
		if err != nil || outcomes != nil && absence == nil {
			return outcomes, nil, err
		}
		if absence != nil {
			accepted := vertexDeleteWALKeys(keys, outcomes)
			floor := graphstore.Floor{HLC: stamp, Expiration: expiration}
			return outcomes, storedVertexTombstoneEffects(accepted, floor, absence), nil
		}
	}
	if cut == nil {
		outcomes, err := s.deleteVertexBatchAtCut(ctx, keys, stamp, expiration, local)
		return outcomes, nil, err
	}
	graph, _ := s.mutations.(*graphcache.GraphCache[string, *pb.Vertex])
	if graph == nil || graph != s.runtime.graph {
		return nil, nil, errPendingVertexPutRepair
	}
	var outcomes graphcache.DeleteOutcomes
	var err error
	if local {
		outcomes, err = graph.ApplyStoredLocalVertexDeletes(ctx, keys, stamp, expiration, cut.lineage)
	} else {
		outcomes, err = graph.ApplyStoredReplicatedVertexDeletes(ctx, keys, stamp, expiration, cut.lineage, cut.owners)
	}
	if errors.Is(err, graphcache.ErrStoredVertexPutPreimage) {
		return nil, nil, errPendingVertexPutRepair
	}
	if err != nil {
		return nil, nil, err
	}
	floor := graphstore.Floor{HLC: stamp, Expiration: expiration}
	owner := storedVertexTombstoneEffects(vertexDeleteWALKeys(keys, outcomes), floor, nil)
	owner.lineage = cut.lineage
	return outcomes, owner, nil
}

// The pending-writer check protects a cold committed preimage against another
// origin's repair scope. Keep unproven sparse writes ahead of graph apply.
func (s *Executor) tryApplyOwnedPeerVertexDeletes(
	ctx context.Context, keys []string, stamp hlc.Timestamp, expiration time.Time, cut *pendingVertexPutCut,
) (graphcache.DeleteOutcomes, *graphcache.StoredVertexAbsence[string, *pb.Vertex], error) {
	if len(keys) == 0 || s.runtime == nil || s.runtime.ReceiptsEnabled() {
		return nil, nil, nil
	}
	graph := s.cleanStoredGraphLocked()
	dirty := graph == nil
	if dirty {
		graph = s.dirtyGraphOnlyStoredEdgeGraphLocked()
	}
	if graph == nil || !graph.StorageBoundTo(s.runtime.GraphStore()) {
		return nil, nil, nil
	}
	if cut == nil && (!dirty || s.canOwnDisjointVertexWritesLocked(keys)) {
		applyCtx := ctx
		if !dirty && !expiration.IsZero() {
			applyCtx = context.Background()
		}
		apply := graph.TryApplyOwnedPeerVertexDeletes
		if !s.hasCertifiedGraphOnlyVertexOwner(graph) && s.canUseGraphOnlyConnectedVertexCutLocked(keys) {
			apply = graph.TryApplyGraphOnlyPeerVertexDeletes
		}
		outcomes, absence, err := apply(applyCtx, keys, stamp, expiration)
		if errors.Is(err, graphcache.ErrStoredVertexAbsencePending) || errors.Is(err, graphcache.ErrStoredVertexPutPreimage) {
			return nil, nil, errPendingVertexPutRepair
		}
		if err != nil || outcomes != nil {
			return outcomes, absence, err
		}
	}
	if graph.OmitsPermanentIsolatedVertices() {
		return nil, nil, errPendingVertexPutRepair
	}
	return nil, nil, nil
}

func vertexDeleteWALKeys(keys []string, outcomes graphcache.DeleteOutcomes) []string {
	seen := make(map[string]struct{}, len(keys))
	var distinct []string
	for _, index := range outcomes.AcceptedIndexes() {
		key := keys[index]
		if _, found := seen[key]; !found {
			seen[key] = struct{}{}
			distinct = append(distinct, key)
		}
	}
	return distinct
}

// localVertexWALApproval binds an original pending effect to the Search
// evidence from its first write. Repairs borrow this immutable approval.
type localVertexWALApproval struct {
	effect       mutationlog.MutationOp
	diskApproved bool
}

// localVertexWALWriter carries the staged write or the original repair into
// the same physical owner. A fresh attempt receives Search evidence only
// when the adapter returns; the pending owner never retains this writer.
type localVertexWALWriter struct {
	graphcache.StorageRowWriter[string, *pb.Vertex]
	effect   mutationlog.MutationOp
	approval *localVertexWALApproval // Only a repair borrows an approval.
	search   localVertexWALSearchAttempt
	dirtyCut bool
}

type localVertexWALSearchAttempt struct {
	required bool
	approved bool
}

func (w *localVertexWALWriter) repairing() bool { return w.approval != nil }

func (w *localVertexWALWriter) matches(op mutationlog.MutationOp) bool {
	if w == nil {
		return false
	}
	switch effect := op.(type) {
	case *graphPutEffectEnvelope:
		return effect != nil && w.effect == effect && (!w.repairing() || w.approval.effect == effect)
	case *graphDeleteEffectEnvelope:
		return effect != nil && w.effect == effect && (!w.repairing() || w.approval.effect == effect)
	default:
		return false
	}
}

func (w *localVertexWALWriter) requiresSearchAdmission() bool {
	_, put := w.effect.(*graphPutEffectEnvelope)
	return put
}

func (w *localVertexWALWriter) StorageApplicationTime() time.Time {
	if timed, ok := w.StorageRowWriter.(interface{ StorageApplicationTime() time.Time }); ok {
		return timed.StorageApplicationTime()
	}
	return time.Time{}
}

func (p *stagedPublication) commitLocalVertexWAL(
	ctx context.Context, effect mutationlog.MutationOp, mutation *pb.Mutation, ts hlc.Timestamp, writer *localVertexWALWriter, release func(),
) (publicationDisposition, error) {
	s := p.service
	if !writer.repairing() && writer.requiresSearchAdmission() {
		p.applyWindow = s.replicationCutMu.priorGraphApplyWindow(s.runtime.tarp.db)
	}
	return p.commitGraph(ctx, effect, mutation, ts, writer, nil, release)
}

func (s *Executor) putLocalVerticesLocked(
	ctx context.Context, items []graphcache.VertexItem[string, *pb.Vertex], ts hlc.Timestamp, ifAbsent bool,
	admission *graphcache.WriteAdmission,
) (*pb.PutVerticesResponse, error) {
	graph := s.stagedLocalVertexGraphLocked()
	var keys []string
	if graph != nil && s.publicationFaultCount != 0 {
		keys = peerVertexItemKeys(items)
	}
	publication, err := s.beginLocalVertexPublication(ctx, graph, keys)
	if err != nil {
		return nil, err
	}
	if graph != nil {
		defer publication.leave()
		return s.putStagedLocalVerticesLocked(ctx, graph, items, keys, ts, ifAbsent, admission, publication)
	}
	outcomes, err := s.putVertexBatchAtCut(items, ts, ifAbsent, admission)
	if err != nil {
		return nil, searchIndexWriteError(err)
	}
	wireOutcomes, err := putOutcomes(outcomes, len(items))
	if err != nil {
		return nil, err
	}
	effect, err := s.localVertexPutEffectLocked(items, outcomes, ts)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("local Put publication evidence: %w", err))
	}
	if effect != nil {
		if err := s.publishLocalGraphEffectLocked(effect); err != nil {
			return nil, err
		}
	}
	return &pb.PutVerticesResponse{Outcomes: wireOutcomes}, nil
}

func (s *Executor) stagedLocalVertexGraphLocked() *graphcache.GraphCache[string, *pb.Vertex] {
	if s.log == nil || s.runtime == nil || s.runtime.tarp == nil {
		return nil
	}
	graph, _ := s.cache.(*graphcache.GraphCache[string, *pb.Vertex])
	if graph == nil || graph != s.runtime.graph || !graph.SupportsMutationStaging() || !graph.StorageBoundTo(s.runtime.GraphStore()) {
		return nil
	}
	return graph
}

func (s *Executor) canStageLocalGraphOnlyVertexLocked(graph *graphcache.GraphCache[string, *pb.Vertex], keys []string) bool {
	return s.hasCertifiedGraphOnlyVertexOwner(graph) && s.canUseGraphOnlyConnectedVertexCutLocked(keys)
}

func (s *Executor) beginLocalVertexPublication(ctx context.Context, graph *graphcache.GraphCache[string, *pb.Vertex], keys []string) (*stagedPublication, error) {
	publication := &stagedPublication{service: s}
	sparse := s.sparseReceiptVertexGraph()
	if sparse == nil {
		// The serving gate keeps the certificate and incident Edge scope
		// stable while the selected preimages are staged and published.
		publication.rollbackFreshVertex = s.canStageLocalGraphOnlyVertexLocked(graph, keys)
		if s.requiresNativeGraphStage() && !publication.rollbackFreshVertex {
			return nil, publicationGapError()
		}
		return publication, nil
	}
	if graph != sparse {
		return nil, publicationGapError()
	}
	if s.cleanStoredGraphLocked() != sparse {
		if err := s.checkDisjointSparseReceiptVerticesLocked(sparse, keys); err != nil {
			return nil, err
		}
	}
	if err := publication.enterSparseReceiptVertexOrigin(ctx); err != nil {
		publication.leave()
		return nil, err
	}
	return publication, nil
}

// A sparse local stage can use a committed pin only when its entire requested
// Vertex scope is independent of earlier applied WAL effects. The serving
// writer gate keeps this proof stable through application and publication.
func (s *Executor) localVertexStageUsesAppliedView(graph *graphcache.GraphCache[string, *pb.Vertex], keys []string) (bool, error) {
	if s.publicationFaultCount == 0 {
		return false, nil
	}
	if !graph.OmitsPermanentIsolatedVertices() {
		return true, nil
	}
	if !s.canOwnDisjointVertexWritesLocked(keys) {
		return false, errPendingVertexPutRepair
	}
	return false, nil
}

func (s *Executor) putStagedLocalVerticesLocked(
	ctx context.Context, graph *graphcache.GraphCache[string, *pb.Vertex], items []graphcache.VertexItem[string, *pb.Vertex], keys []string,
	ts hlc.Timestamp, ifAbsent bool,
	admission *graphcache.WriteAdmission, publication *stagedPublication,
) (*pb.PutVerticesResponse, error) {
	release, err := s.holdDiskSearchAdmission(ctx)
	if err != nil {
		return nil, rpcwire.ContextError(err)
	}
	publication.releaseSearch = release
	var dirty bool
	if !publication.rollbackFreshVertex && !publication.originHeld {
		// Legacy staging may retain a Graph-first repair on refusal.
		ctx = context.WithoutCancel(ctx)
		dirty, err = s.localVertexStageUsesAppliedView(graph, keys)
		if err != nil {
			return nil, localVertexStageWriteError(err)
		}
	}
	var stage *graphcache.VertexPutTransaction[string, *pb.Vertex]
	switch {
	case dirty:
		stage, err = graph.BeginVertexPutInAppliedViewContext(ctx, items, ts, ifAbsent, admission)
	case publication.originHeld:
		stage, err = graph.BeginStoredVertexPutContext(ctx, items, ts, ifAbsent, admission)
	case publication.rollbackFreshVertex || s.canUseGraphOnlyConnectedVertexCutLocked(keys):
		stage, err = graph.BeginGraphOnlyVertexPut(ctx, items, ts, ifAbsent, admission)
	default:
		stage, err = graph.BeginVertexPutContext(ctx, items, ts, ifAbsent, admission)
	}
	if err != nil {
		return nil, localVertexStageWriteError(err)
	}
	publication.graph = stage
	outcomes := stage.Result().Outcomes
	wireOutcomes, err := putOutcomes(outcomes, len(items))
	if err != nil {
		return nil, err
	}
	effect, err := s.localVertexPutEffectLocked(items, outcomes, ts)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("local Put publication evidence: %w", err))
	}
	if effect == nil {
		if err := ctx.Err(); err != nil {
			return nil, rpcwire.ContextError(err)
		}
		return &pb.PutVerticesResponse{Outcomes: wireOutcomes}, nil
	}
	if !publication.rollbackFreshVertex && !publication.originHeld {
		// The certified stage already checked the full input's incident
		// owners under the serving gate, before acquiring Graph locks.
		if err := s.checkUnscopedOwnedEdgeOverlap(effect.Mutation); err != nil {
			return nil, err
		}
	}
	if _, err := s.pendingVertexPutCut(ctx, effect.Mutation, false); err != nil {
		return nil, err
	}
	if err := s.publishStagedLocalVertexWALLocked(ctx, effect, dirty, publication); err != nil {
		return nil, err
	}
	return &pb.PutVerticesResponse{Outcomes: wireOutcomes}, nil
}

func (s *Executor) deleteLocalVerticesHLCLocked(
	ctx context.Context, op *pb.MutationOp, ts hlc.Timestamp, expiration time.Time, cut *pendingVertexPutCut,
) (*pb.DeleteVerticesResponse, error) {
	keys := op.GetDeleteVertices().GetKeys()
	graph := s.stagedLocalVertexGraphLocked()
	publication, err := s.beginLocalVertexPublication(ctx, graph, keys)
	if err != nil {
		return nil, err
	}
	defer publication.leave()
	if graph != nil && (cut == nil || publication.rollbackFreshVertex || graph.OmitsPermanentIsolatedVertices()) {
		var dirty bool
		if !publication.rollbackFreshVertex && !publication.originHeld {
			ctx = context.WithoutCancel(ctx)
			dirty, err = s.localVertexStageUsesAppliedView(graph, keys)
			if err != nil {
				return nil, localVertexStageWriteError(err)
			}
		}
		var stage *graphcache.VertexDeleteTransaction[string, *pb.Vertex]
		switch {
		case dirty:
			stage, err = graph.BeginVertexDeleteInAppliedViewContext(ctx, keys, ts, expiration)
		case publication.originHeld:
			stage, err = graph.BeginStoredVertexDeleteContext(ctx, keys, ts, expiration)
		case publication.rollbackFreshVertex || s.canUseGraphOnlyConnectedVertexCutLocked(keys):
			stage, err = graph.BeginGraphOnlyVertexDelete(ctx, keys, ts, expiration)
		default:
			stage, err = graph.BeginVertexDeleteContext(ctx, keys, ts, expiration)
		}
		if err == nil {
			return s.deleteStagedLocalVerticesLocked(ctx, stage, op, ts, expiration, dirty, publication)
		}
		var limit *search.AnalysisLimitError
		if publication.originHeld || publication.rollbackFreshVertex || !errors.Is(err, search.ErrIndexIncomplete) && !errors.As(err, &limit) {
			return nil, localVertexStageWriteError(err)
		}
		// Graph-first Delete can remove a document and recover the RAM index
		// when the old document cannot be captured for staged Search undo.
	}
	rows, owner, err := s.applyOwnedVertexDeletes(ctx, keys, ts, expiration, cut, true)
	if err != nil {
		return nil, writeError(err)
	}
	outcomes := rows.Existed()
	deleted, err := checkedDeleteOutcomes(outcomes, len(keys))
	if err != nil {
		return nil, err
	}
	effect, err := s.newLocalGraphDeleteEffectLocked(op, ts, expiration, rows.AcceptedIndexes())
	if err != nil {
		return nil, err
	}
	effect.ownedVertices = owner
	if err := s.publishLocalGraphEffectLocked(effect); err != nil {
		return nil, err
	}
	return &pb.DeleteVerticesResponse{Deleted: deleted, Existed: outcomes}, nil
}

func (s *Executor) deleteStagedLocalVerticesLocked(
	ctx context.Context, stage *graphcache.VertexDeleteTransaction[string, *pb.Vertex], op *pb.MutationOp, ts hlc.Timestamp,
	expiration time.Time, dirty bool, publication *stagedPublication,
) (*pb.DeleteVerticesResponse, error) {
	publication.graph = stage
	result := stage.Result()
	existed := result.Existed()
	deleted, err := checkedDeleteOutcomes(existed, len(op.GetDeleteVertices().GetKeys()))
	if err != nil {
		return nil, err
	}
	accepted := result.AcceptedIndexes()
	effect, err := s.newLocalGraphDeleteEffectLocked(op, ts, expiration, accepted)
	if err != nil {
		return nil, err
	}
	if !publication.originHeld {
		effect.vertexAbsence = stage.StoredAbsence()
	}
	if err := s.publishStagedLocalVertexWALLocked(ctx, effect, dirty, publication); err != nil {
		return nil, err
	}
	return &pb.DeleteVerticesResponse{Deleted: deleted, Existed: existed}, nil
}

func (s *Executor) deleteLocalVerticesWithoutTombstonesLocked(
	ctx context.Context, op *pb.MutationOp, stamp hlc.Timestamp,
) (*pb.DeleteVerticesResponse, error) {
	keys := op.GetDeleteVertices().GetKeys()
	graph := s.stagedLocalVertexGraphLocked()
	publication, err := s.beginLocalVertexPublication(ctx, graph, keys)
	if err != nil {
		return nil, err
	}
	defer publication.leave()
	var stage *graphcache.VertexDeleteTransaction[string, *pb.Vertex]
	switch {
	case publication.originHeld:
		stage, err = graph.BeginStoredReceiptVertexDeleteWithoutTombstones(ctx, keys)
	case publication.rollbackFreshVertex:
		stage, err = graph.BeginGraphOnlyVertexDelete(ctx, keys, stamp, time.Time{})
	default:
		stage, err = s.beginFloorFreeVertexDeleteLocked(ctx, keys)
	}
	if err != nil {
		return nil, localVertexStageWriteError(err)
	}
	if stage != nil {
		return s.deleteStagedLocalVerticesLocked(ctx, stage, op, stamp, time.Time{}, false, publication)
	}
	outcomes, err := s.deleteVerticesWithoutTombstonesLocked(ctx, keys)
	if err != nil {
		return nil, writeError(err)
	}
	existed := outcomes.Existed()
	deleted, err := checkedDeleteOutcomes(existed, len(keys))
	if err != nil {
		return nil, err
	}
	if err := s.publishLocalGraphDeleteLocked(op, stamp, time.Time{}, allAcceptedIndexes(len(keys))); err != nil {
		return nil, err
	}
	return &pb.DeleteVerticesResponse{Deleted: deleted, Existed: existed}, nil
}

func (s *Executor) beginFloorFreeVertexDeleteLocked(ctx context.Context, keys []string) (*graphcache.VertexDeleteTransaction[string, *pb.Vertex], error) {
	graph := s.stagedLocalVertexGraphLocked()
	if graph == nil || s.runtime.ReceiptsEnabled() {
		return nil, nil
	}
	dirty, err := s.localVertexStageUsesAppliedView(graph, keys)
	if err != nil || dirty {
		return nil, err
	}
	var stage *graphcache.VertexDeleteTransaction[string, *pb.Vertex]
	if s.canUseGraphOnlyConnectedVertexCutLocked(keys) {
		stage, err = graph.BeginGraphOnlyVertexDelete(ctx, keys, hlc.Timestamp{}, time.Time{})
	} else {
		stage, err = graph.BeginStoredVertexDeleteWithoutTombstones(ctx, keys)
	}
	var limit *search.AnalysisLimitError
	if errors.Is(err, search.ErrIndexIncomplete) || errors.As(err, &limit) {
		// Graph-first Delete can recover an incomplete RAM Search projection.
		return nil, nil
	}
	return stage, err
}

func localVertexStageWriteError(err error) error {
	if errors.Is(err, graphcache.ErrStoredVertexPutPreimage) || errors.Is(err, graphcache.ErrStoredVertexAbsencePending) {
		return connect.NewError(connect.CodeUnavailable, err)
	}
	return writeError(err)
}

func (s *Executor) applyPeerFloorFreeVertexDelete(ctx context.Context, m *pb.Mutation, keys []string, opName string) (graphApplyResult, error) {
	effect, err := newOwnedGraphDeleteEffectEnvelope(m, allAcceptedIndexes(len(keys)))
	if err != nil {
		return graphApplyResult{}, connect.NewError(connect.CodeInternal, fmt.Errorf("replication Delete evidence: %w", err))
	}
	outcomes, owner, err := s.tryApplyOwnedPeerVertexDeletes(ctx, keys, hlc.Timestamp{}, time.Time{}, nil)
	if err != nil {
		return graphApplyResult{}, writeError(err)
	}
	var stage *graphcache.VertexDeleteTransaction[string, *pb.Vertex]
	if outcomes == nil {
		stage, err = s.beginFloorFreeVertexDeleteLocked(ctx, keys)
		if err != nil {
			return graphApplyResult{}, writeError(err)
		}
		if stage != nil {
			defer stage.Abort()
			outcomes, owner = stage.Result(), stage.StoredAbsence()
		} else if outcomes, err = s.deleteVerticesWithoutTombstonesLocked(ctx, keys); err != nil {
			return graphApplyResult{}, writeError(err)
		}
	}
	// The wire validates full acceptance for an unconditional Delete.
	// Match it to the applied decisions, including duplicates and absent keys.
	if len(outcomes) != len(effect.AcceptedIndexes) || slices.ContainsFunc(outcomes, func(outcome graphcache.DeleteOutcome) bool {
		return !outcome.Accepted
	}) {
		return graphApplyResult{}, connect.NewError(connect.CodeInternal, errors.New("replication floor-free Delete did not accept every original position"))
	}
	effect.vertexAbsence = owner
	if stage != nil {
		stage.Commit()
	}
	return graphApplyResult{opName: opName, walOp: effect}, nil
}

func (s *Executor) publishStagedLocalVertexWALLocked(
	ctx context.Context, effect interface{ GraphMutation() *pb.Mutation }, dirty bool, publication *stagedPublication,
) error {
	stage := publication.graph
	writer := &localVertexWALWriter{StorageRowWriter: stage, effect: effect, dirtyCut: dirty}
	if publication.originHeld {
		ts := hlcFromProto(effect.GraphMutation().GetHlc())
		return publication.publishLocalGraph(ctx, effect, ts, writer)
	}
	mutation := effect.GraphMutation()
	ts := hlcFromProto(mutation.GetHlc())
	if !publication.rollbackFreshVertex {
		ctx = context.WithoutCancel(ctx)
	}
	disposition, err := publication.commitLocalVertexWAL(ctx, effect, mutation, ts, writer, stage.Commit)
	if err != nil {
		if !publication.attempted {
			return err
		}
		if disposition.requiresRecovery() {
			return publicationRPCError(err, disposition)
		}
		var abort *mutationlog.DefiniteWALAbort
		var rejection interface{ graphWriteRejection() error }
		if !errors.As(err, &abort) {
			return publicationRPCError(err, disposition)
		}
		if errors.As(err, &rejection) {
			return rejection.graphWriteRejection()
		}
		if errors.Is(err, graphcache.ErrStoredVertexWriterPreimage) {
			return connect.NewError(connect.CodeUnavailable, err)
		}
		if stagedStorageCapacityRefusal(err) {
			return publicationRPCError(err, disposition)
		}
		if writer.search.required && !writer.search.approved {
			return connect.NewError(connect.CodeUnavailable, fmt.Errorf("local Vertex publication before Search admission: %w", err))
		}
		if publication.rollbackFreshVertex {
			return publicationRPCError(err, disposition)
		}
		// Match graph-first semantics after admission. A definite write
		// failure leaves the graph-applied candidate for append-only repair.
		ownsDefiniteRejection := (!dirty || publication.requireExactVertexRepair) && !s.runtime.ReceiptsEnabled()
		if ownsDefiniteRejection {
			retainedExactScope := false
			switch op := effect.(type) {
			case *graphPutEffectEnvelope:
				if tx, ok := stage.(*graphcache.VertexPutTransaction[string, *pb.Vertex]); ok {
					err = errors.Join(err, bindRejectedLocalVertexPutEffects(context.Background(), tx, op))
				}
				retainedExactScope = op.ownedVertices != nil
			case *graphDeleteEffectEnvelope:
				if tx, ok := stage.(*graphcache.VertexDeleteTransaction[string, *pb.Vertex]); ok {
					err = errors.Join(err, bindRejectedLocalVertexTombstone(context.Background(), tx, op))
				}
				retainedExactScope = len(op.AcceptedIndexes) == 0 || op.vertexAbsence != nil ||
					op.ownedVertices != nil && op.ownedVertices.absence != nil
			}
			if (publication.requireExactVertexRepair || s.publicationFaultCount != 0) && !retainedExactScope {
				// The caller rolls back the stage unless the rejected effect
				// obtained the exact repair scope this publication requires.
				return connect.NewError(connect.CodeUnavailable, fmt.Errorf("local Vertex publication without retained scope: %w", err))
			}
		}
		stage.Commit()
		if ownsDefiniteRejection {
			if put, ok := effect.(*graphPutEffectEnvelope); ok && put.ownedVertices == nil {
				err = errors.Join(err, s.bindRejectedLocalVertexPut(context.Background(), put))
			}
		}
		approval := &localVertexWALApproval{effect: effect, diskApproved: writer.search.approved}
		return s.retainLocalGraphPublicationLocked(mutation, effect, approval, err)
	}
	if s.onAppend != nil {
		s.onAppend()
	}
	return nil
}

// storedVertexEffects owns the final immutable Vertex effect for each accepted key.
// A nonzero tombstoneExpiration denotes an exact Delete owner.
// The queue or local envelope retains the original wire slots separately.
type storedVertexEffects struct {
	stamp               hlc.Timestamp
	lineage             uint64
	tombstoneExpiration time.Time
	items               []storedVertexEffect
	absence             *graphcache.StoredVertexAbsence[string, *pb.Vertex]
	putRepair           *graphcache.StoredVertexPutRepair[string, *pb.Vertex]
}

type storedVertexEffect struct {
	key        string
	vertex     *pb.Vertex // nil represents an accepted absence
	expiration time.Time
}

func (o storedVertexEffect) matches(value *pb.Vertex) bool {
	return graphstorage.EqualVertexBytes(o.vertex, value)
}

func bindRejectedLocalVertexPutEffects(ctx context.Context, stage *graphcache.VertexPutTransaction[string, *pb.Vertex], effect *graphPutEffectEnvelope) error {
	entries := effect.Mutation.GetOp().GetReplicatedPutVertices().GetEntries()
	if len(entries) == 0 || len(entries) != len(effect.Accepted) {
		return nil
	}
	effects := make([]graphcache.VertexItem[string, *pb.Vertex], 0, len(entries))
	index := make(map[string]int, len(entries))
	for i, entry := range entries {
		var item graphcache.VertexItem[string, *pb.Vertex]
		var kind graphPutEffectKind
		if vertex := entry.GetLive(); vertex != nil {
			kind = graphPutEffectLive
			item = graphcache.VertexItem[string, *pb.Vertex]{Key: vertex.GetKey(), Value: vertex, Expiration: prototime.Expiration(vertex.GetExpiration())}
		} else if barrier := entry.GetCausalBarrier(); barrier != nil {
			kind = graphPutEffectBarrier
			item = graphcache.VertexItem[string, *pb.Vertex]{Key: barrier.GetKey(), CausalBarrier: true}
		} else {
			return nil
		}
		if effect.Accepted[i] != (graphPutAcceptedEffect{Index: uint32(i), Kind: kind}) {
			return nil
		}
		if previous, seen := index[item.Key]; seen {
			// Only the row owner folds duplicates. The WAL keeps each slot.
			effects[previous] = item
		} else {
			index[item.Key] = len(effects)
			effects = append(effects, item)
		}
	}
	stamp := hlcFromProto(effect.Mutation.GetHlc())
	repair, err := stage.OwnRejectedPutEffects(ctx, effects, stamp, graphstorage.EqualVertexBytes)
	if err != nil || repair == nil {
		return err
	}
	items := make([]storedVertexEffect, 0, len(effects))
	for _, item := range effects {
		items = append(items, storedVertexEffect{key: item.Key, vertex: item.Value, expiration: item.Expiration})
	}
	effect.ownedVertices = &storedVertexEffects{stamp: stamp, lineage: repair.Lineage(), items: items, absence: repair.Absence(), putRepair: repair}
	return nil
}

func bindRejectedLocalVertexTombstone(ctx context.Context, stage *graphcache.VertexDeleteTransaction[string, *pb.Vertex], effect *graphDeleteEffectEnvelope) error {
	original := effect.Mutation.GetOp().GetDeleteVertices().GetKeys()
	if len(effect.AcceptedIndexes) == 0 || effect.Mutation.GetTombstoneExpiration() == nil {
		return nil
	}
	keys := make([]string, 0, len(effect.AcceptedIndexes))
	seen := make(map[string]struct{}, len(effect.AcceptedIndexes))
	for _, index := range effect.AcceptedIndexes {
		if uint64(index) >= uint64(len(original)) {
			return nil
		}
		key := original[index]
		if _, exists := seen[key]; !exists {
			seen[key] = struct{}{}
			keys = append(keys, key)
		}
	}
	floor := graphstore.Floor{
		HLC:        hlcFromProto(effect.Mutation.GetHlc()),
		Expiration: effect.Mutation.GetTombstoneExpiration().AsTime(),
	}
	absence, err := stage.OwnRejectedTombstones(ctx, keys, floor)
	if err != nil || absence == nil {
		return err
	}
	effect.ownedVertices = storedVertexTombstoneEffects(keys, floor, absence)
	return nil
}

func storedVertexTombstoneEffects(keys []string, floor graphstore.Floor, absence *graphcache.StoredVertexAbsence[string, *pb.Vertex]) *storedVertexEffects {
	items := make([]storedVertexEffect, 0, len(keys))
	for _, key := range keys {
		items = append(items, storedVertexEffect{key: key})
	}
	return &storedVertexEffects{stamp: floor.HLC, tombstoneExpiration: floor.Expiration, items: items, absence: absence}
}

func (s *Executor) bindRejectedLocalVertexPut(ctx context.Context, effect *graphPutEffectEnvelope) error {
	entries := effect.Mutation.GetOp().GetReplicatedPutVertices().GetEntries()
	if len(entries) == 0 {
		return nil
	}
	if len(entries) != len(effect.Accepted) {
		return errors.New("local Vertex WAL has misaligned accepted effects")
	}
	items := make([]graphcache.VertexItem[string, *pb.Vertex], 0, len(entries))
	index := make(map[string]int, len(entries))
	for i, entry := range entries {
		vertex := entry.GetLive()
		if vertex == nil {
			// A Put with D3 effects needs the staging-time ownership proof.
			return nil
		}
		if effect.Accepted[i] != (graphPutAcceptedEffect{Index: uint32(i), Kind: graphPutEffectLive}) {
			return errors.New("invalid accepted local live Vertex Put effect")
		}
		key := vertex.GetKey()
		item := graphcache.VertexItem[string, *pb.Vertex]{Key: key, Value: vertex, Expiration: prototime.Expiration(vertex.GetExpiration())}
		if slot, exists := index[key]; exists {
			items[slot] = item
		} else {
			index[key] = len(items)
			items = append(items, item)
		}
	}
	stamp := hlcFromProto(effect.Mutation.GetHlc())
	lineage, eligible, err := s.runtime.graph.OwnStoredLiveVertexPuts(ctx, items, stamp, graphstorage.EqualVertexBytes)
	if err != nil || !eligible {
		return err
	}
	owner := &storedVertexEffects{stamp: stamp, lineage: lineage, items: make([]storedVertexEffect, len(items))}
	for i, item := range items {
		owner.items[i] = storedVertexEffect{key: item.Key, vertex: item.Value, expiration: item.Expiration}
	}
	effect.ownedVertices = owner
	return nil
}

func ownedVertexEffect(op mutationlog.MutationOp) *storedVertexEffects {
	switch effect := op.(type) {
	case *graphPutEffectEnvelope:
		if effect != nil {
			return effect.ownedVertices
		}
	case *graphDeleteEffectEnvelope:
		if effect != nil {
			return effect.ownedVertices
		}
	}
	return nil
}

type pendingVertexPutCut struct {
	lineage    uint64
	owners     map[string]graphcache.StoredVertexPutWitness[*pb.Vertex]
	oneLivePut bool
}

// pendingVertexPutCut selects the latest pending postimage for each intersecting
// key. Core verifies the accepted keys at application. A pending absence
// owner keeps later writes off that identity until its WAL publishes.
// Older Put slots bypass repair only while the applied state still fences them.
// Local callers use accepted positions after staging, so conditional no-ops
// leave the owner untouched.
func (s *Executor) pendingVertexPutCut(ctx context.Context, m *pb.Mutation, peer bool) (*pendingVertexPutCut, error) {
	if s.publicationFaultCount == 0 || s.runtime == nil || s.runtime.tarp == nil || s.runtime.ReceiptsEnabled() {
		return nil, nil
	}
	keys, err := tarpMutationKeys(m)
	if err != nil || len(keys.Vertices) == 0 {
		return nil, nil // The operation validator owns malformed requests.
	}
	touched := make(map[string]struct{}, len(keys.Vertices))
	for _, key := range keys.Vertices {
		touched[key] = struct{}{}
	}
	stamp := hlcFromProto(m.GetHlc())
	op := m.GetOp()
	vertexPut := op.GetPutVertex() != nil || op.GetPutVertices() != nil || op.GetReplicatedPutVertices() != nil
	exactDelete := op.GetDeleteVertex() != nil || op.GetDeleteVertices() != nil
	if (vertexPut || exactDelete) && s.pendingNoD4VertexDeleteOverlaps(touched, !vertexPut) {
		return nil, connect.NewError(connect.CodeUnavailable, errPendingVertexPutRepair)
	}
	vertexDelete := exactDelete && s.tombstoneTTL > 0
	graph, _ := s.mutations.(*graphcache.GraphCache[string, *pb.Vertex])
	var cut *pendingVertexPutCut
	var olderKeys map[string]struct{}
	blocked := s.anyPendingGraphEffect(func(op mutationlog.MutationOp) bool {
		owner := ownedVertexEffect(op)
		if owner == nil {
			return false
		}
		for _, item := range owner.items {
			key := item.key
			if _, overlaps := touched[key]; !overlaps {
				continue
			}
			if item.vertex == nil {
				// Keep pending absence terminal until its floor is selected.
				// Earlier owners can still repair their WAL.
				return true
			}
			if peer && vertexPut && stamp.Less(owner.stamp) && graph != nil && graph == s.runtime.graph {
				if olderKeys == nil {
					olderKeys = make(map[string]struct{})
				}
				olderKeys[key] = struct{}{}
				continue
			}
			if owner.putRepair.HoldsLivePreimage(key) {
				return true
			}
			if !peer || (!vertexPut && !vertexDelete) || !owner.stamp.Less(stamp) || cut != nil && cut.lineage != owner.lineage {
				return true
			}
			if cut == nil {
				cut = &pendingVertexPutCut{
					lineage: owner.lineage, owners: make(map[string]graphcache.StoredVertexPutWitness[*pb.Vertex]),
					oneLivePut: len(owner.items) == 1,
				}
			} else {
				cut.oneLivePut = false
			}
			if previous, found := cut.owners[key]; !found || previous.Stamp.Less(owner.stamp) {
				cut.owners[key] = graphcache.StoredVertexPutWitness[*pb.Vertex]{
					Stamp: owner.stamp, Expiration: item.expiration, Matches: item.matches,
				}
			}
		}
		return false
	})
	if blocked {
		return nil, connect.NewError(connect.CodeUnavailable, errPendingVertexEndpointRepair)
	}
	if len(olderKeys) != 0 {
		if cut != nil {
			cut.oneLivePut = false
		}
		keys := make([]string, 0, len(olderKeys))
		for key := range olderKeys {
			keys = append(keys, key)
		}
		superseded, err := graph.VertexPutsSupersededByAppliedFloors(ctx, keys, stamp)
		if err != nil {
			return nil, writeError(err)
		}
		if !superseded {
			return nil, connect.NewError(connect.CodeUnavailable, errPendingVertexEndpointRepair)
		}
	}
	if cut != nil && s.anyPendingGraphEffect(func(op mutationlog.MutationOp) bool {
		return unownedGraphWriteTouchesVertices(op, touched)
	}) {
		return nil, connect.NewError(connect.CodeUnavailable, errPendingVertexPutRepair)
	}
	return cut, nil
}

// A floor-free Delete replays unconditionally. Its original relay position
// must select before another Put can change the same Vertex.
func (s *Executor) pendingNoD4VertexDeleteOverlaps(touched map[string]struct{}, onlyOwned bool) bool {
	return s.anyPendingGraphEffect(func(op mutationlog.MutationOp) bool {
		effect, ok := op.(*graphDeleteEffectEnvelope)
		if !ok || effect == nil || effect.Mutation.GetTombstoneExpiration() != nil || onlyOwned && effect.vertexAbsence == nil {
			return false
		}
		mutation := effect.Mutation.GetOp()
		if mutation.GetDeleteVertex() == nil && mutation.GetDeleteVertices() == nil {
			return false
		}
		keys, err := tarpMutationKeys(effect.Mutation)
		if err != nil {
			return true // An invalid retained effect cannot certify disjointness.
		}
		for _, key := range graphOnlyDeleteStorageKeys(keys, effect).Vertices {
			if _, overlaps := touched[key]; overlaps {
				return true
			}
		}
		return false
	})
}

func (s *Executor) checkOwnedVertexAbsenceEdgeEndpoints(m *pb.Mutation) error {
	if s.publicationFaultCount == 0 || s.runtime == nil || s.runtime.tarp == nil || s.runtime.ReceiptsEnabled() {
		return nil
	}
	keys, err := tarpMutationKeys(m)
	if err != nil || keys.SkipImplicitVertices || len(keys.Edges) == 0 {
		return nil // Operation validation owns malformed requests.
	}
	endpoints := make(map[string]struct{}, 2*len(keys.Edges))
	for _, key := range keys.Edges {
		endpoints[key.Tail], endpoints[key.Head] = struct{}{}, struct{}{}
	}
	if s.pendingNoD4VertexDeleteOverlaps(endpoints, true) || s.anyPendingGraphEffect(func(op mutationlog.MutationOp) bool {
		owner := ownedVertexEffect(op)
		if owner == nil || owner.absence == nil {
			return false
		}
		return slices.ContainsFunc(owner.items, func(item storedVertexEffect) bool {
			_, touches := endpoints[item.key]
			return touches && item.vertex == nil
		})
	}) {
		return connect.NewError(connect.CodeUnavailable, errPendingVertexEndpointRepair)
	}
	return nil
}

// Exact Vertex mutations can cross independently owned Edge-only Adds in a
// graph that keeps dangling history. A separate row plan protects both
// owners when either WAL fails or other Vertex mutations arrive.
func (s *Executor) exactVertexMutationCut(m *pb.Mutation, cut *pendingVertexPutCut, allowProtected bool) (*pendingVertexPutCut, error) {
	graph := s.dirtyGraphOnlyStoredEdgeGraphLocked()
	allowProtected = allowProtected && graph != nil && graph.RetainsDanglingEdgeHistory() &&
		graph.StorageBoundTo(s.runtime.GraphStore())
	overlaps, err := s.checkOwnedEdgeOverlap(m, allowProtected)
	if err != nil || !overlaps || cut != nil {
		return cut, err
	}
	keys, err := tarpMutationKeys(m)
	if err != nil {
		return nil, err
	}
	touched := make(map[string]struct{}, len(keys.Vertices))
	for _, key := range keys.Vertices {
		touched[key] = struct{}{}
	}
	if s.anyPendingGraphEffect(func(op mutationlog.MutationOp) bool {
		return unownedGraphWriteTouchesVertices(op, touched)
	}) {
		return nil, connect.NewError(connect.CodeUnavailable, errPendingVertexPutRepair)
	}
	view, err := s.runtime.GraphStore().Read()
	if err != nil {
		return nil, err
	}
	return &pendingVertexPutCut{lineage: view.Lineage()}, view.Close()
}

// Even an unchanged cold preimage could be in a generic pending writer's
// scope. Once this batch warms it, that repair could copy the batch payload.
func unownedGraphWriteTouchesVertices(op mutationlog.MutationOp, touched map[string]struct{}) bool {
	return graphWriteTouchesVertexScope(op, touched, false)
}

func graphWriteTouchesVertexScope(op mutationlog.MutationOp, touched map[string]struct{}, includeIncidence bool) bool {
	if effect, ok := op.(*graphPutEffectEnvelope); ok && effect != nil && effect.ownedVertices != nil {
		return false
	}
	m, ok := graphMutationFromLog(op)
	if !ok {
		return true
	}
	keys, err := tarpMutationKeys(m)
	if err != nil {
		return true
	}
	for _, key := range keys.Vertices {
		if _, overlaps := touched[key]; overlaps {
			return true
		}
	}
	if includeIncidence || !keys.SkipImplicitVertices {
		for _, edge := range keys.Edges {
			_, tail := touched[edge.Tail]
			_, head := touched[edge.Head]
			if tail || head {
				return true
			}
		}
	}
	return false
}

// A publication attempt computes exact postimages on the borrowed WAL cut.
// GraphStore may stage it twice on that cut. Keep acknowledgements local to
// this attempt and leave the retained owner immutable.
type storedVertexWALWrite struct {
	owner      *storedVertexEffects
	db         *graphstore.DB
	wrote      []int
	floorWrote []int
	terminal   []string
}

func (w *storedVertexWALWrite) StoreRows(ctx context.Context, rows *graphstore.Rows[string, *pb.Vertex], snap *tarp.Snapshot, batch graphstore.Writer, generation uint64, keys graphcache.StorageKeys[string]) (err error) {
	owner := w.owner
	w.wrote = w.wrote[:0]
	w.floorWrote = w.floorWrote[:0]
	w.terminal = w.terminal[:0]
	if len(keys.Edges) != 0 || len(keys.Contributions) != 0 || len(keys.Vertices) < len(owner.items) {
		return graphstore.ErrInvalidRow
	}
	touched := make(map[string]struct{}, len(owner.items))
	for _, key := range keys.Vertices {
		touched[key] = struct{}{}
	}
	if len(touched) != len(owner.items) {
		return graphstore.ErrInvalidRow
	}
	view, err := w.db.Read()
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, view.Close()) }()
	if view.Generation != generation || view.Snapshot.Sequence() != snap.Sequence() ||
		(owner.absence == nil || owner.lineage != 0) && view.Lineage() != owner.lineage {
		return graphstore.ErrGenerationChanged
	}

	for i, item := range owner.items {
		if err := ctx.Err(); err != nil {
			return err
		}
		key := item.key
		if _, found := touched[key]; !found {
			return graphstore.ErrInvalidRow
		}
		delete(touched, key)
		if owner.absence != nil && item.vertex == nil {
			w.terminal = append(w.terminal, key)
			continue
		}
		if handled, err := owner.putRepair.StoreLiveReplacement(ctx, view, rows, batch, key); err != nil {
			return err
		} else if handled {
			w.wrote = append(w.wrote, i)
			continue
		}
		tombstoneKey := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: key}
		barrierKey := graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: key}

		tombstone, tombstoneFound, err := rows.GetFloor(snap, generation, tombstoneKey)
		if err != nil {
			return err
		}
		barrier, barrierFound, err := rows.GetFloor(snap, generation, barrierKey)
		if err != nil {
			return err
		}
		meta, found, err := rows.GetVertexMetadata(snap, generation, key)
		if err != nil {
			return err
		}
		if tombstoneFound {
			if found || barrierFound || !owner.tombstoneExpiration.IsZero() || !owner.stamp.Less(tombstone.HLC) {
				return graphstore.ErrInvalidRow
			}
			continue // A strictly newer Delete already owns the absence.
		}
		if barrierFound {
			if found || !owner.tombstoneExpiration.IsZero() || !owner.stamp.Less(barrier.HLC) {
				return graphstore.ErrInvalidRow
			}
			continue // A strictly newer permanent barrier already owns the absence.
		}
		if found {
			if meta.HLC == owner.stamp {
				return graphstore.ErrInvalidRow
			}
			if owner.stamp.Less(meta.HLC) {
				if !owner.tombstoneExpiration.IsZero() {
					return graphstore.ErrInvalidRow
				}
				continue // A strictly newer owner already committed this key.
			}
		}
		if item.vertex == nil {
			if found {
				if err := rows.DeleteVertex(batch, generation, key); err != nil {
					return err
				}
			}
			floorKey := barrierKey
			if !owner.tombstoneExpiration.IsZero() {
				floorKey = tombstoneKey
			}
			if err := rows.PutFloor(batch, generation, floorKey, graphstore.Floor{HLC: owner.stamp, Expiration: owner.tombstoneExpiration}); err != nil {
				return err
			}
			w.floorWrote = append(w.floorWrote, i)
			continue
		}
		// Keep the application-time payload even after its exact deadline.
		// The normal expiry transaction owns reclamation.
		if err := rows.PutVertex(batch, generation, key, graphstore.Vertex[*pb.Vertex]{
			Value: item.vertex, Expiration: item.expiration, HLC: owner.stamp,
		}); err != nil {
			return err
		}
		w.wrote = append(w.wrote, i)
	}
	if owner.absence != nil {
		floor := graphstore.Floor{HLC: owner.stamp, Expiration: owner.tombstoneExpiration}
		return owner.absence.StoreTerminalRows(ctx, view, rows, batch, graphcache.StorageKeys[string]{Vertices: w.terminal}, floor)
	}
	return nil
}
