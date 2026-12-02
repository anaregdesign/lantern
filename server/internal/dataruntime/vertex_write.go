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
	"github.com/anaregdesign/lantern/server/internal/prototime"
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

func (s *Executor) applyVertexPutsAtCut(items []graphcache.VertexItem[string, *pb.Vertex], ts hlc.Timestamp, vertexLineage uint64) ([]graphcache.PutOutcome, error) {
	if vertexLineage != 0 {
		if len(items) != 1 {
			return nil, errPendingVertexPutRepair
		}
		if err := s.checkStoredVertexPutPreimage(items[0].Key, ts, vertexLineage); err != nil {
			return nil, err
		}
		if !items[0].Expiration.IsZero() {
			graph, _ := s.mutations.(*graphcache.GraphCache[string, *pb.Vertex])
			if graph == nil || graph != s.runtime.graph {
				return nil, errPendingVertexPutRepair
			}
			outcome, err := graph.ApplyReplicatedLiveVertexPut(items[0], ts)
			return []graphcache.PutOutcome{outcome}, err
		}
	}
	if graph := s.cleanStoredGraphLocked(); graph != nil {
		return graph.ApplyVertexPutsFromCommittedCut(context.Background(), items, ts)
	}
	return s.mutations.PutVerticesWithExpirationHLCOutcomes(items, ts), nil
}

// The publication gate keeps this cut stable through application. Distinct
// operations from one origin can share a full HLC. The owned writer cannot
// order those postimages, so wait for ordinary reset semantics to resume.
func (s *Executor) checkStoredVertexPutPreimage(key string, stamp hlc.Timestamp, lineage uint64) error {
	rows, err := diskRows()
	if err != nil {
		return err
	}
	return s.runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		if view.Lineage() != lineage {
			return errPendingVertexPutRepair
		}
		meta, found, err := rows.GetVertexMetadata(view.Snapshot, view.Generation, key)
		if err != nil {
			return err
		}
		if found && meta.HLC == stamp {
			return errPendingVertexPutRepair
		}
		return nil
	})
}

func (s *Executor) deleteVertexBatchAtCut(keys []string, ts hlc.Timestamp, expiration time.Time, local bool) (graphcache.DeleteOutcomes, error) {
	if graph := s.cleanStoredGraphLocked(); graph != nil {
		return graph.DeleteVerticesFromCommittedCut(context.Background(), keys, ts, expiration, local)
	}
	if local {
		return s.mutations.DeleteVerticesHLCDecisionsChecked(keys, ts, expiration)
	}
	return s.mutations.DeleteVerticesHLCDecisions(keys, ts, expiration), nil
}

// localVertexWALApproval binds Search admission to the exact owned local
// envelope. It lives only as long as a staged attempt or a pending repair.
// It does not authorize admitting the current postimage during repair.
type localVertexWALApproval struct {
	effect       mutationlog.MutationOp
	diskRequired bool
	diskApproved bool
}

// localVertexWALWriter carries the fresh stage or the current applied graph
// into the same publication. A pending repair retains only the approval and
// envelope, never the stage or its undo journal.
type localVertexWALWriter struct {
	graphcache.StorageRowWriter[string, *pb.Vertex]
	approval  *localVertexWALApproval
	repairing bool
	dirtyCut  bool
}

func (w *localVertexWALWriter) matches(op mutationlog.MutationOp) bool {
	if w == nil || w.approval == nil {
		return false
	}
	switch effect := op.(type) {
	case *graphPutEffectEnvelope:
		return effect != nil && w.approval.effect == effect
	case *graphDeleteEffectEnvelope:
		return effect != nil && w.approval.effect == effect
	default:
		return false
	}
}

func (w *localVertexWALWriter) requiresSearchAdmission() bool {
	_, put := w.approval.effect.(*graphPutEffectEnvelope)
	return put
}

func (w *localVertexWALWriter) StorageApplicationTime() time.Time {
	if timed, ok := w.StorageRowWriter.(interface{ StorageApplicationTime() time.Time }); ok {
		return timed.StorageApplicationTime()
	}
	return time.Time{}
}

func (s *Executor) commitLocalVertexWALLocked(
	effect mutationlog.MutationOp, ts hlc.Timestamp, writer *localVertexWALWriter, release func(mutationlog.Entry),
) error {
	defer func() {
		if recovered := recover(); recovered != nil {
			s.markReceiptCommitFaultLocked()
			panic(recovered)
		}
	}()
	relay := s.runtime.tarp
	_, err := s.log.CommitPrepared(effect, ts, func(wal mutationlog.WAL, entry mutationlog.Entry) (mutationlog.MutationOp, error) {
		if wal != relay || !writer.matches(entry.Op) {
			return nil, &mutationlog.DefiniteWALAbort{Cause: errors.New("staged Vertex publication requires the original Tarp owner and operation")}
		}
		return relay.write(entry, writer)
	}, release)
	if stagedPublicationRequiresRecovery(err) {
		s.markReceiptCommitFaultLocked()
	}
	return err
}

func (s *Executor) putLocalVerticesLocked(
	ctx context.Context, items []graphcache.VertexItem[string, *pb.Vertex], in []*pb.Vertex, ts hlc.Timestamp, ifAbsent bool,
	admission *graphcache.WriteAdmission,
) (*pb.PutVerticesResponse, error) {
	if graph := s.stagedLocalVertexGraphLocked(); graph != nil {
		return s.putStagedLocalVerticesLocked(ctx, graph, items, in, ts, ifAbsent, admission)
	}
	outcomes, err := s.putVertexBatchAtCut(items, ts, ifAbsent, admission)
	if err != nil {
		return nil, searchIndexWriteError(err)
	}
	wireOutcomes, err := putOutcomes(outcomes, len(in))
	if err != nil {
		return nil, err
	}
	if op := replicatedPutVerticesMutation(in, outcomes); op != nil {
		if err := s.publishLocalGraphPutLocked(op, ts, acceptedPutOutcomes(outcomes)); err != nil {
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

func (s *Executor) putStagedLocalVerticesLocked(
	ctx context.Context, graph *graphcache.GraphCache[string, *pb.Vertex], items []graphcache.VertexItem[string, *pb.Vertex], in []*pb.Vertex,
	ts hlc.Timestamp, ifAbsent bool,
	admission *graphcache.WriteAdmission,
) (*pb.PutVerticesResponse, error) {
	// Keep the application and owned WAL attempt together under the executor
	// gate, even if the original caller is gone.
	release, err := s.holdDiskSearchAdmission(ctx)
	if err != nil {
		return nil, ctxToConnect(err)
	}
	defer release()
	ctx = context.WithoutCancel(ctx)
	dirty := s.publicationFaultCount != 0
	var stage *graphcache.VertexPutTransaction[string, *pb.Vertex]
	if dirty {
		stage, err = graph.BeginVertexPutInAppliedViewContext(ctx, items, ts, ifAbsent, admission)
	} else {
		stage, err = graph.BeginVertexPutContext(ctx, items, ts, ifAbsent, admission)
	}
	if err != nil {
		return nil, searchIndexWriteError(err)
	}
	defer stage.Abort()
	outcomes := stage.Result().Outcomes
	wireOutcomes, err := putOutcomes(outcomes, len(in))
	if err != nil {
		return nil, err
	}
	op := replicatedPutVerticesMutation(in, outcomes)
	if op == nil {
		return &pb.PutVerticesResponse{Outcomes: wireOutcomes}, nil
	}
	mutation := s.newLocalMutationLocked(op, ts)
	if err := s.checkUnscopedOwnedEdgeOverlap(mutation); err != nil {
		return nil, err
	}
	if _, err := s.pendingVertexPutLineage(mutation, false); err != nil {
		return nil, err
	}
	effect, err := newGraphPutEffectEnvelope(mutation, acceptedPutOutcomes(outcomes))
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("local Put publication evidence: %w", err))
	}
	if err := s.publishStagedLocalVertexWALLocked(effect, stage, stage.Commit, dirty); err != nil {
		return nil, err
	}
	return &pb.PutVerticesResponse{Outcomes: wireOutcomes}, nil
}

func (s *Executor) deleteLocalVerticesHLCLocked(
	ctx context.Context, op *pb.MutationOp, ts hlc.Timestamp, expiration time.Time,
) (*pb.DeleteVerticesResponse, error) {
	keys := op.GetDeleteVertices().GetKeys()
	if graph := s.stagedLocalVertexGraphLocked(); graph != nil {
		ctx = context.WithoutCancel(ctx)
		dirty := s.publicationFaultCount != 0
		var stage *graphcache.VertexDeleteTransaction[string, *pb.Vertex]
		var err error
		if dirty {
			stage, err = graph.BeginVertexDeleteInAppliedViewContext(ctx, keys, ts, expiration)
		} else {
			stage, err = graph.BeginVertexDeleteContext(ctx, keys, ts, expiration)
		}
		if err == nil {
			defer stage.Abort()
			return s.deleteStagedLocalVerticesLocked(stage, op, ts, expiration, dirty)
		}
		var limit *search.AnalysisLimitError
		if !errors.Is(err, search.ErrIndexIncomplete) && !errors.As(err, &limit) {
			return nil, writeError(err)
		}
		// Graph-first Delete can remove a document and recover the RAM index
		// when the old document cannot be captured for staged Search undo.
	}
	rows, err := s.deleteVertexBatchAtCut(keys, ts, expiration, true)
	if err != nil {
		return nil, writeError(err)
	}
	outcomes, accepted := rows.Existed(), rows.AcceptedIndexes()
	deleted, err := checkedDeleteOutcomes(outcomes, len(keys))
	if err != nil {
		return nil, err
	}
	if err := s.publishLocalGraphDeleteLocked(op, ts, expiration, accepted); err != nil {
		return nil, err
	}
	return &pb.DeleteVerticesResponse{Deleted: deleted, Existed: outcomes}, nil
}

func (s *Executor) deleteStagedLocalVerticesLocked(
	stage *graphcache.VertexDeleteTransaction[string, *pb.Vertex], op *pb.MutationOp, ts hlc.Timestamp,
	expiration time.Time, dirty bool,
) (*pb.DeleteVerticesResponse, error) {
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
	if err := s.publishStagedLocalVertexWALLocked(effect, stage, stage.Commit, dirty); err != nil {
		return nil, err
	}
	return &pb.DeleteVerticesResponse{Deleted: deleted, Existed: existed}, nil
}

func (s *Executor) publishStagedLocalVertexWALLocked(
	effect interface{ GraphMutation() *pb.Mutation }, stage graphcache.StorageRowWriter[string, *pb.Vertex], commit func(), dirty bool,
) error {
	approval := &localVertexWALApproval{effect: effect}
	writer := &localVertexWALWriter{StorageRowWriter: stage, approval: approval, dirtyCut: dirty}
	released := false
	err := s.appendLocalGraphWALLocked(effect, writer, func(mutationlog.Entry) {
		commit()
		released = true
	})
	if err != nil {
		if released {
			// The write is durable and must not enter append-only repair.
			s.markReceiptCommitFaultLocked()
			return publicationGapError()
		}
		var abort *mutationlog.DefiniteWALAbort
		var rejection interface{ graphWriteRejection() error }
		if !stagedPublicationRequiresRecovery(err) && errors.As(err, &abort) && errors.As(err, &rejection) {
			return rejection.graphWriteRejection()
		}
		if approval.diskRequired && !approval.diskApproved {
			return connect.NewError(connect.CodeUnavailable, fmt.Errorf("local Vertex publication before Search admission: %w", err))
		}
		// Match graph-first semantics after admission. A definite write
		// failure leaves the graph-applied candidate for append-only repair.
		// An unknown result is fenced by commitLocalVertexWALLocked.
		commit()
		if !dirty && abort != nil && !stagedPublicationRequiresRecovery(err) && !s.runtime.ReceiptsEnabled() {
			if put, ok := effect.(*graphPutEffectEnvelope); ok {
				err = errors.Join(err, s.bindRejectedLocalVertexPut(context.Background(), put))
			}
		}
		return s.retainLocalGraphPublicationLocked(effect.GraphMutation(), effect, approval, err)
	}
	return nil
}

// storedLiveVertexPut owns immutable application bytes and a certified
// floor-free lineage. The envelope owns the Vertex payload across a retry.
type storedLiveVertexPut struct {
	vertex     *pb.Vertex
	stamp      hlc.Timestamp
	expiration time.Time
	lineage    uint64
}

func (o *storedLiveVertexPut) matches(value *pb.Vertex) bool {
	return graphstorage.EqualVertexBytes(o.vertex, value)
}

func singletonVertexPutPayload(m *pb.Mutation) *pb.Vertex {
	var vertex *pb.Vertex
	switch op := m.GetOp().GetOp().(type) {
	case *pb.MutationOp_PutVertex:
		vertex = op.PutVertex.GetVertex()
	case *pb.MutationOp_PutVertices:
		if vertices := op.PutVertices.GetVertices(); len(vertices) == 1 {
			vertex = vertices[0]
		}
	case *pb.MutationOp_ReplicatedPutVertices:
		if entries := op.ReplicatedPutVertices.GetEntries(); len(entries) == 1 {
			vertex = entries[0].GetLive()
		}
	}
	return vertex
}

func (e *graphPutEffectEnvelope) bindStoredLiveVertexPut(lineage uint64) {
	if lineage == 0 || len(e.Accepted) == 0 {
		return
	}
	vertex := singletonVertexPutPayload(e.Mutation)
	if vertex == nil || len(e.Accepted) != 1 || e.Accepted[0] != (graphPutAcceptedEffect{Kind: graphPutEffectLive}) {
		panic("dataruntime: invalid accepted live Vertex Put")
	}
	e.ownedVertex = &storedLiveVertexPut{
		vertex: vertex, stamp: hlcFromProto(e.Mutation.GetHlc()),
		expiration: prototime.Expiration(vertex.GetExpiration()), lineage: lineage,
	}
}

func (s *Executor) bindRejectedLocalVertexPut(ctx context.Context, effect *graphPutEffectEnvelope) error {
	vertex := singletonVertexPutPayload(effect.Mutation)
	if vertex == nil {
		return nil
	}
	stamp := hlcFromProto(effect.Mutation.GetHlc())
	expiration := prototime.Expiration(vertex.GetExpiration())
	lineage, eligible, err := s.runtime.graph.CertifyStoredLiveVertexPut(ctx, vertex.GetKey(), stamp, expiration, func(value *pb.Vertex) bool {
		return graphstorage.EqualVertexBytes(vertex, value)
	})
	if eligible {
		effect.bindStoredLiveVertexPut(lineage)
	}
	return err
}

// pendingVertexPutLineage admits a strictly newer singleton peer Put over
// the applied owner. The live-only lane decides finite expiry at application.
// The applied watermark rejects older Put slots. Local callers use accepted
// positions after staging, so conditional no-ops leave the owner untouched.
func (s *Executor) pendingVertexPutLineage(m *pb.Mutation, peer bool) (uint64, error) {
	if s.publicationFaultCount == 0 || s.runtime == nil || s.runtime.tarp == nil || s.runtime.ReceiptsEnabled() {
		return 0, nil
	}
	keys, err := tarpMutationKeys(m)
	if err != nil || len(keys.Vertices) == 0 {
		return 0, nil // The operation validator owns malformed requests.
	}
	stamp := hlcFromProto(m.GetHlc())
	intent := singletonVertexPutPayload(m)
	op := m.GetOp()
	vertexPut := op.GetPutVertex() != nil || op.GetPutVertices() != nil || op.GetReplicatedPutVertices() != nil
	var lineage uint64
	blocked := s.anyPendingGraphEffect(func(op mutationlog.MutationOp) bool {
		current, ok := op.(*graphPutEffectEnvelope)
		if !ok || current == nil || current.ownedVertex == nil {
			return false
		}
		owner := current.ownedVertex
		if !slices.Contains(keys.Vertices, owner.vertex.GetKey()) || vertexPut && stamp.Less(owner.stamp) {
			return false
		}
		if !peer || intent == nil || intent.GetKey() != owner.vertex.GetKey() || !owner.stamp.Less(stamp) ||
			lineage != 0 && lineage != owner.lineage {
			return true
		}
		lineage = owner.lineage
		return false
	})
	if blocked {
		return 0, connect.NewError(connect.CodeUnavailable, errPendingVertexEndpointRepair)
	}
	return lineage, nil
}

// A publication attempt computes one postimage on the borrowed WAL cut. The
// GraphStore may stage it twice on that same cut. Keep acknowledgement local
// to this attempt and do not mutate the retained owner inside the callback.
type storedVertexWALWrite struct {
	owner *storedLiveVertexPut
	db    *graphstore.DB
	wrote bool
}

func (w *storedVertexWALWrite) StoreRows(ctx context.Context, rows *graphstore.Rows[string, *pb.Vertex], snap *tarp.Snapshot, batch graphstore.Writer, generation uint64, keys graphcache.StorageKeys[string]) (err error) {
	owner := w.owner
	key := owner.vertex.GetKey()
	if len(keys.Vertices) != 1 || keys.Vertices[0] != key || len(keys.Edges) != 0 || len(keys.Contributions) != 0 {
		return graphstore.ErrInvalidRow
	}
	view, err := w.db.Read()
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, view.Close()) }()
	if view.Generation != generation || view.Snapshot.Sequence() != snap.Sequence() || view.Lineage() != owner.lineage {
		return graphstore.ErrGenerationChanged
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, kind := range [...]graphstore.FloorKind{graphstore.VertexBarrier, graphstore.VertexTombstone} {
		if _, found, err := rows.GetFloor(snap, generation, graphstore.FloorKey[string]{Kind: kind, Key: key}); err != nil {
			return err
		} else if found {
			return graphstore.ErrInvalidRow
		}
	}
	meta, found, err := rows.GetVertexMetadata(snap, generation, key)
	if err != nil {
		return err
	}
	if found {
		if meta.HLC == owner.stamp {
			return graphstore.ErrInvalidRow
		}
		if owner.stamp.Less(meta.HLC) {
			// A strictly newer owner already committed this key.
			return nil
		}
	}
	// This was a live Put at application. Keep its exact postimage even when
	// the deadline has passed. The regular expiry transaction owns reclamation.
	if err := rows.PutVertex(batch, generation, key, graphstore.Vertex[*pb.Vertex]{
		Value: owner.vertex, Expiration: owner.expiration, HLC: owner.stamp,
	}); err != nil {
		return err
	}
	w.wrote = true
	return nil
}
