package dataruntime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"syscall"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
	"github.com/anaregdesign/tarp"
)

// stagedPublication holds the service's publication gates from origin
// admission through WAL and visibility release. It unwinds the graph, Search
// and Store stages under the gates and fences a panic during publication.
// Graph-first writes without a prepared writer and SystemMetadata use
// their own publication ordering.
type stagedPublication struct {
	service       *Executor
	applyWindow   graphstore.RowApplyWindow
	scratchBytes  uint64 // optional per-operation ceiling for local MutateGraph
	attempted     bool
	observe       func(context.Context, string)
	local         bool
	originHeld    bool
	store         *mutationreceipt.Tx
	graph         stagedGraph
	releaseSearch func()
	origin        hlc.NodeID
	seq           uint64
	peerFloor     hlc.Timestamp

	requireExactVertexRepair bool
	rollbackFreshVertex      bool
}

// Peer apply already owns replicationCutMu across its contiguous drain.
func (p *stagedPublication) enterLocal(ctx context.Context) error {
	p.mark(ctx, "replication_lock_wait")
	p.service.replicationCutMu.Lock()
	p.local = true
	return p.enterOrigin(ctx)
}

func (p *stagedPublication) enterOrigin(ctx context.Context) error {
	p.mark(ctx, "origin_lock_wait")
	p.service.receiptOriginCutMu.Lock()
	p.originHeld = true
	if p.service.publicationFaultCount != 0 || p.service.receiptCommitFaulted || p.service.snapshotInstallFaulted {
		return publicationGapError()
	}
	p.mark(ctx, "receipt_begin")
	return nil
}

func (p *stagedPublication) releaseCuts() {
	if p.originHeld {
		p.service.receiptOriginCutMu.Unlock()
	}
	if p.local {
		p.service.replicationCutMu.Unlock()
	}
}

func (p *stagedPublication) leave() {
	// All partial acquisitions stay under the publication gates until undone.
	defer p.releaseCuts()
	defer p.failClosedOnPanic()
	if p.store != nil {
		defer p.store.Abort()
	}
	if p.releaseSearch != nil {
		defer p.releaseSearch()
	}
	if p.graph != nil {
		defer p.graph.Abort()
	}
	if value := recover(); value != nil {
		panic(value)
	}
}

func (p *stagedPublication) failClosedOnPanic() {
	if value := recover(); value != nil {
		p.faultOnPanic(value)
	}
}

func (p *stagedPublication) faultOnPanic(value any) {
	if p.attempted {
		p.service.markReceiptCommitFaultLocked()
	}
	panic(value)
}

// Duplicate authorization precedes disclosure of the original result.
func (p *stagedPublication) originalReceipts(ctx context.Context, store *mutationreceipt.Tx, intents []mutationreceipt.Intent) ([]mutationreceipt.Receipt, error) {
	var classification mutationreceipt.Classification
	var prior []mutationreceipt.Receipt
	var err error
	if runtime := p.service.runtime; runtime != nil && runtime.tarp != nil {
		classification, prior, err = runtime.tarp.classifyLocalReceipt(ctx, runtime.receipt, store, intents)
	} else {
		classification, prior, err = store.Classify(intents)
	}
	if err != nil {
		return nil, receiptStoreError(err)
	}
	if classification == mutationreceipt.Duplicate {
		p.mark(ctx, "duplicate_rows")
		if err := p.service.authorizeReceiptRows(ctx, prior); err != nil {
			return nil, err
		}
	}
	return prior, nil
}

// Local admission captures both publication gates, authorizes duplicates, then
// reserves one result slot per original input before checking graph capacity.
// A standalone Create without a receipt store uses the same origin and graph cut.
func (p *stagedPublication) admitLocal(ctx context.Context, store *mutationreceipt.Store, intents []mutationreceipt.Intent, vertices, edges int) ([]mutationreceipt.Receipt, error) {
	if err := p.enterLocal(ctx); err != nil {
		return nil, err
	}
	if store != nil {
		if err := p.beginStore(store); err != nil {
			return nil, err
		}
		prior, err := p.originalReceipts(ctx, p.store, intents)
		if err != nil || prior != nil {
			return prior, err
		}
		p.mark(ctx, "receipt_reserve")
		results := make([][]byte, len(intents))
		var zero [4]byte
		create := []byte{byte(pb.CreateEdgeOutcome_CREATE_EDGE_OUTCOME_ENDPOINT_NOT_LIVE)}
		for i, intent := range intents {
			switch intent.Kind {
			case mutationreceipt.AddEdge:
				results[i] = zero[:]
			case mutationreceipt.CreateEdge:
				results[i] = create
			default:
				results[i] = zero[:1]
			}
		}
		if err := p.store.Reserve(results); err != nil {
			return nil, receiptStoreError(err)
		}
		if err := p.reserveReceiptPhysicalCapacity(ctx); err != nil {
			return nil, err
		}
	}
	p.mark(ctx, "prepare_local_mutation")
	s := p.service
	if err := s.prepareLocalMutationLocked(); err != nil {
		return nil, err
	}
	if vertices > 0 {
		if err := s.checkVertexCapacity(vertices); err != nil {
			return nil, err
		}
	}
	if edges > 0 {
		if err := s.checkEdgeCapacity(edges); err != nil {
			return nil, err
		}
	}
	if p.store != nil {
		p.mark(ctx, "clock_floor")
		floor, err := receiptClockFloor(p.store)
		if err != nil {
			return nil, receiptStoreError(err)
		}
		if err := s.clock.RestoreFloor(floor); err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err)
		}
	}
	if s.clock != nil && s.log != nil {
		p.origin = s.clock.NodeID()
		p.seq = s.localOriginSequence() + 1
	}
	return nil, nil
}

func (p *stagedPublication) beginStore(store *mutationreceipt.Store) error {
	tx, err := store.Begin(time.Now())
	if err != nil {
		return receiptStoreError(err)
	}
	p.store = tx
	return nil
}

// Peer admission uses committed origin evidence and validates the largest
// possible relay frame before exposing a receiver graph plan.
func (p *stagedPublication) admitPeer(ctx context.Context, store *mutationreceipt.Store, envelope receiptMutationEnvelope, rows []mutationreceipt.Receipt, ts hlc.Timestamp) error {
	if err := p.enterOrigin(ctx); err != nil {
		return err
	}
	if err := p.service.validateReplicationRelayFrame(envelope); err != nil {
		return err
	}
	if err := p.beginStore(store); err != nil {
		return err
	}
	acceptedAtMillis := ts.WallNs / int64(time.Millisecond)
	var err error
	if runtime := p.service.runtime; runtime != nil && runtime.tarp != nil {
		err = p.store.PrepareCommittedFrom(rows, acceptedAtMillis, func(highWater int64, use func(mutationreceipt.AdmissionCut) error) error {
			return runtime.tarp.withReceiptAdmissionCut(ctx, runtime.receipt, highWater, use)
		})
	} else {
		err = p.store.PrepareCommitted(rows, acceptedAtMillis)
	}
	if err != nil {
		return receiptStoreError(err)
	}
	if err := p.reserveReceiptPhysicalCapacity(ctx); err != nil {
		return err
	}
	floor, err := receiptClockFloor(p.store)
	if err != nil {
		return receiptStoreError(err)
	}
	// Exact Edge deletion historically advances the Store floor only once
	// its durable graph decision succeeds. Preserve that ordering on retries.
	switch envelope.(type) {
	case *edgeDeleteReceiptEnvelope, *edgeContributionDeleteReceiptEnvelope:
		p.peerFloor = floor
	default:
		if err := p.service.clock.RestoreFloor(floor); err != nil {
			return connect.NewError(connect.CodeInternal, err)
		}
	}
	return nil
}

func (p *stagedPublication) reserveReceiptPhysicalCapacity(ctx context.Context) error {
	runtime := p.service.runtime
	if runtime == nil || runtime.tarp == nil {
		return nil
	}
	if err := runtime.tarp.reserveReceiptPhysicalCapacity(ctx, runtime.receipt, p.store); err != nil {
		return receiptStoreError(err)
	}
	return nil
}

// Fill the existing reservation using authoritative original result evidence.
func (p *stagedPublication) recordResults(results [][]byte, reductions []bool) ([]mutationreceipt.Receipt, error) {
	if err := p.store.ReplaceReservedResults(results); err != nil {
		return nil, receiptStoreError(err)
	}
	if reductions != nil {
		if err := p.store.SetReservedLifecycleReductions(reductions); err != nil {
			return nil, receiptStoreError(err)
		}
	}
	rows, err := p.store.ReservedReceipts()
	if err != nil {
		return nil, receiptStoreError(err)
	}
	return rows, nil
}

func (p *stagedPublication) commit(
	op mutationlog.MutationOp,
	ts hlc.Timestamp,
	store *mutationreceipt.Tx,
	releaseGraph func(),
	origin *originRowStage,
	rows graphcache.StorageRowWriter[string, *pb.Vertex],
) error {
	disposition, err := p.commitDisposition(op, ts, store, releaseGraph, origin, rows)
	return publicationRPCError(err, disposition)
}

// commitDisposition releases already-staged visibility after ring/sequence installation,
// while Log.mu still excludes log readers. Store -> Graph -> origin release
// precedes dispatcher backpressure; the executor publication gates remain held.
// releaseGraph must only release a successfully staged graph transaction.
func (p *stagedPublication) commitDisposition(
	op mutationlog.MutationOp,
	ts hlc.Timestamp,
	store *mutationreceipt.Tx,
	releaseGraph func(),
	origin *originRowStage,
	rows graphcache.StorageRowWriter[string, *pb.Vertex],
) (publicationDisposition, error) {
	release := func(mutationlog.Entry) {
		if store != nil {
			store.Commit()
		}
		if releaseGraph != nil {
			releaseGraph()
		}
		origin.Commit()
	}
	return p.commitStagedMutationLocked(op, ts, rows, release)
}

// commitStagedMutationLocked is the shared physical commit boundary for
// prepared Graph writes and Receipt-bearing operations. Admission, the logical
// effects and their exact relay envelope are fixed before entry. The Tarp
// adapter stages all physical families against one writer cut. The callback
// releases already-staged application state only after the log installs the
// matching entry. The caller retains its publication gate through return.
func (p *stagedPublication) commitStagedMutationLocked(
	op mutationlog.MutationOp, ts hlc.Timestamp,
	rows graphcache.StorageRowWriter[string, *pb.Vertex],
	release func(mutationlog.Entry),
) (publicationDisposition, error) {
	s := p.service
	defer p.failClosedOnPanic()
	var err error
	if s.runtime == nil || s.runtime.tarp == nil {
		p.attempted = true
		_, err = s.log.CommitWithPostRingPublication(op, ts, release)
	} else {
		relay := s.runtime.tarp
		admitted := s.replicationCutMu.admittedOrigin
		if admitted != nil && admitted.historyD4 != nil {
			wall := time.Now()
			if admitted.historyWall.After(wall) {
				wall = admitted.historyWall
			}
			if p.store != nil {
				highWater, err := p.store.ClockHighWaterMillis()
				if err != nil {
					return publicationNotApplied, receiptStoreError(err)
				}
				if storeWall := time.UnixMilli(highWater); storeWall.After(wall) {
					wall = storeWall
				}
			}
			if err := checkLocalHistoryCoverage(context.Background(), admitted.prior.view, admitted.historyD4, wall); err != nil {
				return publicationNotApplied, err
			}
		}
		carried, proofErr := s.carryNativeRelayOriginal(op, ts)
		if proofErr != nil {
			return publicationNotApplied, proofErr
		}
		attempt, openErr := s.beginNativeOriginWALAttempt(context.Background(), op)
		if openErr != nil {
			return publicationNotApplied, openErr
		}
		defer func() { attempt.finish(err) }()
		write := func(wal mutationlog.WAL, entry mutationlog.Entry, plan mutationlog.RetentionPlanner) (mutationlog.MutationOp, error) {
			if wal != relay || rows == nil {
				return nil, &mutationlog.DefiniteWALAbort{Cause: errors.New("staged graph publication requires the exact Tarp owner and rows")}
			}
			scratchBytes := p.scratchBytes
			vertex, _ := rows.(*localVertexWALWriter)
			if scratchBytes == 0 && relay.db.VolumeBudget() != nil && (vertex == nil || !vertex.repairing()) {
				// Use the exact plan charge and the shared volume ceiling.
				scratchBytes = math.MaxUint64
			}
			return relay.writeWithApplyWindow(entry, rows, p.applyWindow, &attempt.prepared, scratchBytes, plan)
		}
		p.attempted = true
		_, err = s.log.CommitPrepared(carried, ts, write, attempt.release(release))
	}
	disposition := classifyPublication(err)
	if disposition.requiresRecovery() {
		s.markReceiptCommitFaultLocked()
	}
	return disposition, err
}

type publicationDisposition uint8

const (
	publicationNotApplied publicationDisposition = iota
	publicationPublished
	publicationIndeterminate
	publicationInterrupted
)

// An indeterminate WAL may wrap any sentinel as its cause. A direct
// interruption from the Log or its committing adapter proves WAL success.
func classifyPublication(err error) publicationDisposition {
	switch {
	case err == nil:
		return publicationPublished
	case errors.Is(err, mutationlog.ErrWALIndeterminate):
		return publicationIndeterminate
	case err == mutationlog.ErrPublicationInterrupted || mutationlog.IsCommittedWALInterruption(err):
		return publicationInterrupted
	case errors.Is(err, mutationlog.ErrPublicationInterrupted):
		return publicationIndeterminate
	}
	var definite *mutationlog.DefiniteWALAbort
	if errors.As(err, &definite) || errors.Is(err, mutationlog.ErrClosed) || errors.Is(err, mutationlog.ErrSeqExhausted) {
		return publicationNotApplied
	}
	return publicationIndeterminate
}

func (d publicationDisposition) requiresRecovery() bool {
	return d == publicationIndeterminate || d == publicationInterrupted
}

func stagedPublicationRequiresRecovery(err error) bool {
	return classifyPublication(err).requiresRecovery()
}

func canRetainStagedGraphWAL(disposition publicationDisposition, err error) bool {
	var definite *mutationlog.DefiniteWALAbort
	return disposition == publicationNotApplied && errors.As(err, &definite) &&
		!errors.Is(err, graphcache.ErrStoredVertexWriterPreimage) && !errors.Is(err, graphcache.ErrStoredEdgeResetPreimage) &&
		!stagedStorageCapacityRefusal(err) && !errors.Is(err, tarp.ErrTooLarge) && diskSearchWriteRejection(err) == nil
}

func stagedStorageCapacityRefusal(err error) bool {
	return errors.Is(err, graphstore.ErrRowRunScratchBudget) || errors.Is(err, graphstore.ErrRowUpdateCapacity) ||
		errors.Is(err, tarp.ErrNoSpace) || errors.Is(err, syscall.ENOSPC)
}

var errMutationOriginGap = errors.New("mutation origin is not contiguous")

// Only a proven nonexecution can report a capacity or admission rejection.
// An uncertain WAL result and a failed post-WAL publication both fence the
// runtime and report Unavailable, irrespective of any nested sentinel.
func publicationRPCError(err error, disposition publicationDisposition) error {
	if disposition == publicationPublished {
		return nil
	}
	if disposition == publicationNotApplied {
		if rejection := diskSearchWriteRejection(err); rejection != nil {
			return rejection
		}
		if errors.Is(err, mutationlog.ErrSeqExhausted) || stagedStorageCapacityRefusal(err) ||
			errors.Is(err, errReceiptEdgeDeleteWALCapacity) ||
			errors.Is(err, errReceiptEdgeContributionDeleteWALCapacity) {
			return connect.NewError(connect.CodeResourceExhausted, err)
		}
	}
	return connect.NewError(connect.CodeUnavailable, err)
}

type stagedGraph interface {
	graphcache.StorageRowWriter[string, *pb.Vertex]
	Commit()
	Abort()
}

func (s *Executor) requiresNativeGraphStage() bool {
	return s.runtime != nil && s.runtime.tarp != nil && s.runtime.namespaceFormat == keyspace.Version &&
		(s.runtime.managedGraph || s.runtime.graph.UsesSettledUnprojectedEdgeHeaders())
}

type emptyGraphRows struct{}

func (emptyGraphRows) StoreRows(ctx context.Context, _ *graphstore.Rows[string, *pb.Vertex], _ *tarp.Snapshot,
	_ graphstore.Writer, _ uint64, keys graphcache.StorageKeys[string],
) error {
	if len(keys.Vertices) != 0 || len(keys.Edges) != 0 || len(keys.Contributions) != 0 || keys.EdgeRemovals.HasWriteScope() {
		return graphstore.ErrInvalidRow
	}
	return ctx.Err()
}

// A sequenced Put with no Graph effects still owns an exact Relay record.
// The caller holds the serving cut and has decoded all request slots.
func (s *Executor) publishEmptyPeerPut(ctx context.Context, m *pb.Mutation, name string) (string, error) {
	if name == "" {
		return "", connect.NewError(connect.CodeInvalidArgument, errors.New("empty replication Put arm"))
	}
	effect, err := newOwnedGraphPutEffectEnvelope(m, nil)
	if err != nil {
		return "", connect.NewError(connect.CodeInvalidArgument, err)
	}
	s.receiptOriginCutMu.Lock()
	publication := stagedPublication{service: s, originHeld: true}
	defer publication.leave()
	if err := publication.publishStagedGraph(ctx, effect, hlcFromProto(m.GetHlc()), emptyGraphRows{}, nil, nil); err != nil {
		return "", err
	}
	return name, nil
}

// Ordinary native WAL admission checks the certified durable preimage. The
// resident projection still follows release so older recovery readers can
// borrow it, but it cannot authorize or prevent a native advance.
func (s *Executor) stagePublicationOrigin(ctx context.Context, id hlc.NodeID, seq uint64, ts hlc.Timestamp) (*originRowStage, error) {
	native := s.runtime != nil && s.runtime.tarp != nil
	refused := func() error {
		return connect.NewError(connect.CodeInternal, fmt.Errorf("%w: origin %x seq %d", errMutationOriginGap, id, seq))
	}
	if native {
		if err := ctx.Err(); err != nil {
			return nil, rpcwire.ContextError(err)
		}
		admitted := s.replicationCutMu.admittedOrigin
		if !admitted.owns(id[:], seq) || admitted.prior.view == nil {
			return nil, refused()
		}
		if s.runtime.tarp.requiresOriginRecovery() {
			if !admitted.recoveryReserved {
				return nil, originRecoveryReadError(errOriginRecoveryUnavailable)
			}
			return nil, nil
		}
	}
	stage, ok := s.origins.stage(id, seq, ts, !native)
	if !ok {
		return nil, refused()
	}
	return stage, nil
}

// publishGraph commits an already-staged receipt-less effect with its origin
// and relay. The caller owns the publication cut and staged graph.
func (p *stagedPublication) publishGraph(ctx context.Context, effect interface{ GraphMutation() *pb.Mutation }, ts hlc.Timestamp, writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
	return p.publishStagedGraph(ctx, effect, ts, writer, nil, p.graph.Commit)
}

// publishStagedGraph owns Origin admission through the physical commit. A
// stage with deferred apply only changes its projection after that admission.
func (p *stagedPublication) publishStagedGraph(ctx context.Context, effect interface{ GraphMutation() *pb.Mutation }, ts hlc.Timestamp, writer graphcache.StorageRowWriter[string, *pb.Vertex], apply, release func()) error {
	disposition, err := p.commitGraph(ctx, effect, effect.GraphMutation(), ts, writer, apply, release)
	if !p.attempted {
		return err
	}
	return publicationRPCError(err, disposition)
}

// commitGraph is also used by original-owner repair. Its caller decides how
// to handle a definite refusal, with the raw WAL evidence still available.
func (p *stagedPublication) commitGraph(ctx context.Context, effect mutationlog.MutationOp, m *pb.Mutation, ts hlc.Timestamp, writer graphcache.StorageRowWriter[string, *pb.Vertex], apply, release func()) (publicationDisposition, error) {
	origin, err := p.service.stagePublicationOrigin(ctx, hlc.NodeID(m.GetOrigin()), m.GetSeq(), ts)
	if err != nil {
		return publicationNotApplied, err
	}
	defer origin.Abort()
	if err := ctx.Err(); err != nil {
		return publicationNotApplied, rpcwire.ContextError(err)
	}
	if apply != nil {
		apply()
	}
	return p.commitDisposition(effect, ts, nil, release, origin, writer)
}

func (p *stagedPublication) publishLocalGraph(ctx context.Context, effect interface{ GraphMutation() *pb.Mutation }, ts hlc.Timestamp, writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
	if err := p.publishGraph(ctx, effect, ts, writer); err != nil {
		return err
	}
	if p.service.onAppend != nil {
		p.service.onAppend()
	}
	return nil
}

func (p *stagedPublication) mark(ctx context.Context, stage string) {
	if p.observe != nil {
		p.observe(ctx, stage)
	}
}

// Edge and contribution Delete stage a plan that is applied after reservation.
func applyReceiptDelete(apply func()) func() error {
	return func() error {
		apply()
		return nil
	}
}

// publishReceipt binds the origin advance and receipt evidence to the staged
// graph. The coordinator owns rollback of these stages until the WAL publishes.
// A receiver retains its exact local evidence if the WAL must be retried.
func (p *stagedPublication) publishReceipt(
	ctx context.Context, seq uint64, ts hlc.Timestamp, op receiptMutationEnvelope,
	prepare func() error, pending *pendingMutation,
) error {
	p.mark(ctx, "stage_origin")
	origin, err := p.service.stagePublicationOrigin(ctx, ts.NodeID, seq, ts)
	if err != nil {
		return err
	}
	defer origin.Abort()
	if err := ctx.Err(); err != nil {
		return rpcwire.ContextError(err)
	}
	p.mark(ctx, "stage_receipt")
	if p.store != nil {
		if err := p.store.Stage(); err != nil {
			return receiptStoreError(err)
		}
	}
	p.mark(ctx, "check_before_wal")
	if prepare != nil {
		if err := prepare(); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return rpcwire.ContextError(err)
	}
	if pending != nil {
		pending.localReceipt = op
	}
	p.mark(ctx, "publication_enter")
	if err := p.commit(op, ts, p.store, p.graph.Commit, origin, p.graph); err != nil {
		return err
	}
	if pending != nil {
		// The release precedes clock restoration, which can still fault the
		// runtime without rolling back a committed Origin.
		pending.released = true
		if p.peerFloor != (hlc.Timestamp{}) {
			if err := p.service.clock.RestoreFloor(p.peerFloor); err != nil {
				p.service.markReceiptCommitFaultLocked()
				return connect.NewError(connect.CodeInternal, err)
			}
		}
		if err := p.service.clock.RestoreFloor(ts); err != nil {
			p.service.markReceiptCommitFaultLocked()
			return connect.NewError(connect.CodeInternal, err)
		}
	}
	return nil
}

// markReceiptCommitFaultLocked has no local retry path: a generic WAL error
// may already have committed the envelope. Only a future certified replay or
// receipt-bearing Snapshot may clear this fail-stop state.
func (s *Executor) markReceiptCommitFaultLocked() {
	if s.receiptCommitFaulted {
		return
	}
	faultCountBefore := s.publicationFaultCount
	s.receiptCommitFaulted = true
	if s.publicationFaultCount == 0 {
		close(s.publicationFaultCh)
	}
	s.publicationFaultCount++
	logger := s.logger
	if logger == nil {
		logger = slog.Default()
	}
	logger.Warn("publication fault transition",
		slog.String("event", "receipt_commit_fault_set"),
		slog.String("fault_source", "receipt_commit"),
		slog.String("source", "mark_receipt_commit_fault"),
		slog.Bool("receipt_fault_before", false),
		slog.Bool("receipt_fault_after", true),
		slog.Bool("snapshot_fault_at_set", s.snapshotInstallFaulted),
		slog.Int("fault_count_before", faultCountBefore),
		slog.Int("fault_count_after", s.publicationFaultCount))
}

// validatePeerReceipts binds original evidence to the receiving Store before
// sequence suppression. Delete callers use the same wall sample for retention.
func (c *receiptCoordinator) validatePeerReceipts(epoch mutationreceipt.Epoch, policy [32]byte, ts hlc.Timestamp, rows []mutationreceipt.Receipt) (time.Time, error) {
	if epoch != c.store.Epoch() || policy != c.store.PolicyFingerprint() {
		return time.Time{}, connect.NewError(connect.CodeFailedPrecondition, errors.New("replication receipt epoch or policy differs from the local Store"))
	}
	wall := c.service.remoteValidationWall()
	if time.Unix(0, ts.WallNs).After(wall.Add(hlc.DefaultMaxSkew)) {
		return wall, connect.NewError(connect.CodeInvalidArgument, errors.New("replication receipt origin HLC exceeds maximum clock skew"))
	}
	if err := c.store.ValidateCommitted(rows, ts.WallNs/int64(time.Millisecond)); err != nil {
		return wall, receiptStoreError(err)
	}
	return wall, nil
}
