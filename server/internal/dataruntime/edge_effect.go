package dataruntime

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/prototime"
)

var errPendingEdgeAddRepair = errors.New("mutation overlaps an unrepaired Edge Add")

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
	if s.overlapsPendingGraphAdd(items) {
		return nil, connect.NewError(connect.CodeUnavailable, errPendingEdgeAddRepair)
	}
	results, err = s.mutations.AddEdgesWithAdmission(items, ts, admission)
	if err != nil {
		return nil, writeError(err)
	}
	return results, s.publishLocalGraphAddLocked(m, results)
}

// Callers already own the serving cut. A definite WAL rejection leaves the
// original accepted effect applied for append-only repair. An uncertain
// publication fences the runtime and must be reconciled from storage.
func (s *Executor) tryPublishStoredEdgeAppend(
	ctx context.Context, m *pb.Mutation, items []graphcache.EdgeItem[string], ts hlc.Timestamp, admission *graphcache.WriteAdmission, cloneMutation bool,
) (graphcache.EdgeAddOutcomes, *graphAddEffectEnvelope, error) {
	if len(items) == 0 {
		return nil, nil, nil
	}
	graph := s.storedEdgeGraphLocked()
	overPending := graph == nil
	if overPending {
		graph = s.dirtyGraphOnlyStoredEdgeGraphLocked()
		if graph == nil {
			return nil, nil, nil
		}
	}
	s.receiptOriginCutMu.Lock()
	defer s.receiptOriginCutMu.Unlock()
	publication := stagedPublication{service: s}
	defer publication.failClosedOnPanic()
	ctx = context.WithoutCancel(ctx)
	var stage *graphcache.EdgeAddTransaction[string, *pb.Vertex]
	var err error
	if overPending {
		stage, err = graph.TryStoredEdgeBatchAppendOverPending(ctx, items, ts)
	} else {
		stage, err = graph.TryStoredEdgeAppend(ctx, items, ts, admission)
	}
	if err != nil {
		return nil, nil, writeError(err)
	}
	if stage == nil {
		return nil, nil, nil
	}
	defer stage.Abort()
	results := stage.Result()
	effect, err := buildGraphAddEffectEnvelope(m, results, cloneMutation)
	if err != nil {
		return nil, nil, connect.NewError(connect.CodeInternal, fmt.Errorf("staged Edge Add evidence: %w", err))
	}
	origin, ok := s.origins.stageNext(hlc.NodeID(m.GetOrigin()), m.GetSeq(), ts)
	if !ok {
		return nil, nil, connect.NewError(connect.CodeInternal, errors.New("staged Edge Add could not reserve its origin sequence"))
	}
	defer origin.Abort()
	err = publication.commit(effect, ts, nil, stage.Commit, origin, stage)
	if err == nil {
		return results, nil, nil
	}
	if s.receiptCommitFaulted {
		return nil, nil, err
	}
	scoped := !s.runtime.ReceiptsEnabled()
	if retainErr := stage.RetainStoredEdgeAppend(scoped); retainErr != nil {
		s.markReceiptCommitFaultLocked()
		return nil, nil, connect.NewError(connect.CodeUnavailable, errors.Join(err, retainErr))
	}
	if scoped {
		effect.ownedRows = stage.StoredEdgeAddOwner()
	}
	stage.Commit()
	return nil, effect, err
}

func (s *Executor) commitReplicatedStoredAdd(ctx context.Context, pending *pendingMutation) (string, error) {
	m := pending.mutation
	name, items := replicatedEdgeAddItems(m)
	results, retained, err := s.tryPublishStoredEdgeAppend(ctx, m, items, hlcFromProto(m.GetHlc()), nil, false)
	if retained != nil {
		pending.applied = true
		pending.opName = name
		pending.walOp = retained
		s.markPublicationFault(pending)
		return "", connect.NewError(connect.CodeUnavailable,
			fmt.Errorf("replication: relay log append for origin %x seq %d: %w", m.GetOrigin(), m.GetSeq(), err))
	}
	if results != nil {
		return name, nil
	}
	return "", err
}

func (s *Executor) dirtyGraphOnlyStoredEdgeGraphLocked() *graphcache.GraphCache[string, *pb.Vertex] {
	if s.publicationFaultCount == 0 || s.receiptCommitFaulted || s.snapshotInstallFaulted || s.log == nil ||
		s.runtime == nil || s.runtime.tarp == nil || s.runtime.ReceiptsEnabled() {
		return nil
	}
	graph, _ := s.mutations.(*graphcache.GraphCache[string, *pb.Vertex])
	if graph == nil || graph != s.runtime.graph || !graph.SupportsMutationStaging() {
		return nil
	}
	return graph
}

func (s *Executor) applyReplicatedEdgePuts(ctx context.Context, m *pb.Mutation, items []graphcache.EdgeItem[string], ts hlc.Timestamp, name string) (graphApplyResult, error) {
	var owner *graphcache.StoredEdgeResetOwner[string, *pb.Vertex]
	var outcome graphcache.PutOutcome
	if graph := s.dirtyGraphOnlyStoredEdgeGraphLocked(); graph != nil {
		var err error
		owner, outcome, err = graph.TryApplyStoredEdgePutOverPending(ctx, items, ts)
		if err != nil {
			return graphApplyResult{}, writeError(err)
		}
	}
	var outcomes []graphcache.PutOutcome
	if owner != nil {
		outcomes = []graphcache.PutOutcome{outcome}
	} else {
		if err := s.checkUnscopedOwnedEdgeOverlap(m); err != nil {
			return graphApplyResult{}, err
		}
		outcomes = s.mutations.PutEdgesWithExpirationHLCOutcomes(items, ts)
		if s.tombstoneTTL > 0 && s.onTombstoneClampReject != nil {
			for _, outcome := range outcomes {
				if outcome == graphcache.PutOutcomeSuperseded {
					s.onTombstoneClampReject()
				}
			}
		}
	}
	effect, err := newOwnedGraphPutEffectEnvelope(m, outcomes)
	if err != nil {
		return graphApplyResult{}, connect.NewError(connect.CodeInternal, fmt.Errorf("replication Put evidence: %w", err))
	}
	effect.ownedReset = owner
	return graphApplyResult{opName: name, walOp: effect}, nil
}

func (s *Executor) applyReplicatedEdgeDeletes(ctx context.Context, m *pb.Mutation, keys []graphcache.EdgeKey[string], ts hlc.Timestamp, expiration time.Time, name string) (graphApplyResult, error) {
	var owner *graphcache.StoredEdgeResetOwner[string, *pb.Vertex]
	if s.tombstoneTTL > 0 {
		if graph := s.dirtyGraphOnlyStoredEdgeGraphLocked(); graph != nil {
			var err error
			owner, err = graph.TryApplyStoredEdgeDeleteOverPending(ctx, keys, ts, expiration)
			if err != nil {
				return graphApplyResult{}, writeError(err)
			}
		}
	}
	var accepted []int
	switch {
	case owner != nil:
		accepted = []int{0}
	default:
		if err := s.checkUnscopedOwnedEdgeOverlap(m); err != nil {
			return graphApplyResult{}, err
		}
		if s.tombstoneTTL > 0 {
			accepted = s.mutations.DeleteEdgesHLCDecisions(keys, ts, expiration).AcceptedIndexes()
		} else {
			s.mutations.DeleteEdges(keys)
			accepted = allAcceptedIndexes(len(keys))
		}
	}
	effect, err := newOwnedGraphDeleteEffectEnvelope(m, accepted)
	if err != nil {
		return graphApplyResult{}, connect.NewError(connect.CodeInternal, fmt.Errorf("replication Delete evidence: %w", err))
	}
	effect.ownedReset = owner
	return graphApplyResult{opName: name, walOp: effect}, nil
}

func (s *Executor) applyReplicatedEdgeAdd(ctx context.Context, items []graphcache.EdgeItem[string], ts hlc.Timestamp) (graphcache.EdgeAddOutcomes, error) {
	if len(items) == 1 && s.publicationFaultCount != 0 && s.runtime != nil &&
		s.runtime.tarp != nil && !s.runtime.ReceiptsEnabled() {
		if graph, ok := s.mutations.(*graphcache.GraphCache[string, *pb.Vertex]); ok && s.runtime.graph == graph {
			duplicate, err := graph.TryPendingStoredEdgeAddDuplicate(ctx, items[0], ts)
			if err != nil {
				return nil, writeError(err)
			}
			if duplicate != nil {
				return graphcache.EdgeAddOutcomes{*duplicate}, nil
			}
		}
	}
	if s.overlapsPendingGraphAdd(items) {
		return nil, connect.NewError(connect.CodeUnavailable, errPendingEdgeAddRepair)
	}
	return s.mutations.AddEdgesWithExpirationContribHLC(items, ts), nil
}

// A graph-first Add writes a whole touched bucket and can refresh both
// endpoint rows. Until distinct accepted Sources have independent row owners,
// leave an intersecting request queued before it changes the applied graph.
// Only a pending owner's accepted Edge slots can have graph effects.
func (s *Executor) overlapsPendingGraphAdd(items []graphcache.EdgeItem[string]) bool {
	if s.publicationFaultCount == 0 || s.runtime == nil || s.runtime.tarp == nil || s.runtime.ReceiptsEnabled() {
		return false
	}
	edges := make(map[graphcache.EdgeKey[string]]struct{}, len(items))
	endpoints := make(map[string]struct{}, len(items))
	for _, item := range items {
		edges[graphcache.EdgeKey[string]{Tail: item.Tail, Head: item.Head}] = struct{}{}
		endpoints[item.Tail] = struct{}{}
		endpoints[item.Head] = struct{}{}
	}
	if s.anyPendingOwnedEdgeReset(func(key graphcache.EdgeKey[string]) bool {
		_, found := edges[key]
		return found
	}) {
		return true
	}
	return s.anyPendingGraphAdd(func(effect *graphAddEffectEnvelope) bool {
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
	})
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
		if pending == nil || !pending.applied || !pending.faulted {
			return false
		}
		return match(pending.walOp)
	}
	if overlaps(s.pendingLocalMutation) {
		return true
	}
	for origin, queue := range s.pendingMutations {
		if overlaps(queue[s.origins.LocalSeq(origin)+1]) {
			return true
		}
	}
	return false
}

// Whole-bucket and endpoint edits can write applied state from another
// operation. Protected contribution Deletes keep their existing point writer.
// Prefix callers supply the exact preflight victims.
func (s *Executor) checkUnscopedOwnedEdgeOverlap(m *pb.Mutation) error {
	if s.publicationFaultCount == 0 || s.runtime == nil || s.runtime.tarp == nil || s.runtime.ReceiptsEnabled() {
		return nil
	}
	keys, err := tarpMutationKeys(m)
	if err != nil {
		return nil // The caller validates the operation shape.
	}
	edges := make(map[graphcache.EdgeKey[string]]struct{}, len(keys.Edges))
	for _, key := range keys.Edges {
		edges[key] = struct{}{}
	}
	vertices := make(map[string]struct{}, len(keys.Vertices))
	for _, key := range keys.Vertices {
		vertices[key] = struct{}{}
	}
	match := func(key graphcache.EdgeKey[string]) bool {
		_, edge := edges[key]
		_, tail := vertices[key.Tail]
		_, head := vertices[key.Head]
		return edge || tail || head
	}
	if s.anyPendingOwnedEdgeReset(match) || s.anyPendingGraphAdd(func(effect *graphAddEffectEnvelope) bool {
		if len(keys.Contributions) != 0 && !effect.ownedRows.RequiresIsolatedStorage() {
			return false
		}
		return acceptedAddEdgeMatches(effect, match)
	}) {
		return connect.NewError(connect.CodeUnavailable, errPendingEdgeAddRepair)
	}
	return nil
}

func replicatedEdgeAddItems(m *pb.Mutation) (string, []graphcache.EdgeItem[string]) {
	op := m.GetOp()
	var name string
	var edges []*pb.Edge
	var ids [][]byte
	switch arm := op.GetOp().(type) {
	case *pb.MutationOp_AddEdge:
		edge := arm.AddEdge.GetEdge()
		if edge == nil {
			return "", nil
		}
		name, edges, ids = "AddEdge", []*pb.Edge{edge}, [][]byte{arm.AddEdge.GetContribId()}
	case *pb.MutationOp_AddEdges:
		name, edges, ids = "AddEdges", arm.AddEdges.GetEdges(), arm.AddEdges.GetContribIds()
	default:
		return "", nil
	}
	items := make([]graphcache.EdgeItem[string], 0, len(edges))
	for index, edge := range edges {
		if edge == nil {
			continue
		}
		var id graphcache.ContribID
		if index < len(ids) {
			id = contribIDFromBytes(ids[index])
		}
		if id.IsZero() {
			// Use the original wire index even when nil slots were skipped.
			id = contribIDFor(m.GetOrigin(), m.GetSeq(), uint16(index))
		}
		items = append(items, graphcache.EdgeItem[string]{
			NoEndpointCreation: op.GetNoEndpointCreation(),
			Tail:               edge.GetTail(), Head: edge.GetHead(), Weight: edge.GetWeight(),
			Expiration: prototime.Expiration(edge.GetExpiration()), ContribID: id,
		})
	}
	return name, items
}

func edgeEffectMayCreateEndpoints(op *pb.MutationOp) bool {
	switch op.GetOp().(type) {
	case *pb.MutationOp_AddEdge, *pb.MutationOp_AddEdges, *pb.MutationOp_PutEdge,
		*pb.MutationOp_PutEdges, *pb.MutationOp_ReplicatedPutEdges, *pb.MutationOp_ReplicatedReceiptEdgeAdd:
		return true
	}
	return false
}
