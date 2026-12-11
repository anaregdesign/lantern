package dataruntime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/walwire"
	"github.com/anaregdesign/lantern/server/internal/protoschema"
	"github.com/anaregdesign/lantern/server/internal/prototime"
	"github.com/anaregdesign/lantern/server/internal/replicationstatus"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
	"github.com/anaregdesign/lantern/server/replication"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// A future origin seq must not become read-visible before the missing prefix.
// These global bounds limit memory while a peer is missing; a rejected entry
// remains absent from graph, log, and cutoff so anti-entropy can recover it.
const (
	maxPendingMutations       = 4096
	maxPendingBytes           = 32 << 20
	maxPendingFutureStructure = 32 << 20
	maxPendingDirectStructure = 32 << 20
	maxPendingSeqGap          = 4096
)

func mixedPendingCharge(wireBytes, items int) int {
	// Charge the complete frame, parsed receipts and a possible retry WAL.
	return 4*wireBytes + 1024*items
}

func (s *Executor) canAdmitPendingMutation(size int, future bool) bool {
	countLimit, byteLimit := maxPendingMutations, maxPendingBytes
	if future {
		// The missing next sequence must be able to enter and drain future
		// entries. Keep its allowance inside the same global envelope.
		countLimit--
		byteLimit -= s.pendingPredecessorBytes()
	}
	return s.pendingCount < countLimit && size <= byteLimit-s.pendingBytes
}

func (s *Executor) pendingPredecessorBytes() int {
	if s.frames == nil || s.frames.maxBytes <= 0 {
		// An uncapped caller has no certified wire bound. Its existing byte
		// allowance remains shared between contiguous and future entries.
		return 0
	}
	frameBytes := min(s.frames.maxBytes, maxPendingBytes)
	if s.receipts != nil {
		maxMixedWire := min(frameBytes, graphMutationMaxBytes-walwire.RecordHeaderSize)
		frameBytes = max(frameBytes, mixedPendingCharge(maxMixedWire, graphcache.GraphMutationMaxItems))
	}
	if s.authorRelay() != nil {
		frameBytes += pendingRelayProofBytes
	}
	return min(frameBytes, maxPendingBytes)
}

type pendingMutation struct {
	mutation        *pb.Mutation // graph-only input owned through publication
	receipt         receiptMutationEnvelope
	original        *admittedRelayOriginal
	receiptStamp    hlc.Timestamp           // admitted HLC of the owned receipt envelope
	localReceipt    receiptMutationEnvelope // receiver-accepted WAL record retained across retries
	walOp           mutationlog.MutationOp
	vertexApproval  *localVertexWALApproval
	originProof     *pendingOriginProof
	size            int
	futureStructure int64 // held through promotion and any Original repair
	directStructure int64
	directFrontier  bool
	applied         bool // graph committed; retry the log append without applying twice
	faulted         bool // relay WAL failed after graph apply; all CDC streams are gapped
	released        bool // the Origin and relay have both published
	opName          string
}

type receiptMutationEnvelope interface {
	GraphMutation() *pb.Mutation
}

// Both future mutations and a direct retry can retain their first admitted
// evidence through graph publication. Keep one reserved direct frontier for a
// legal predecessor when ordinary structural room is occupied.
func (s *Executor) preparePendingMutationStructure(m *pb.Mutation, pending *pendingMutation, future bool) error {
	regular := maxPendingDirectStructure - s.pendingDirectStructure
	limit := regular
	if future {
		limit = maxPendingFutureStructure - s.pendingFutureStructure
	} else if s.pendingDirectFrontier == nil {
		// The encoded byte allowance already admits this frame. The checked
		// schema supplies a ceiling independent of the ordinary direct pool.
		encoded := uint64(pending.size)
		var certified bool
		limit, certified = protoschema.CheckedBinaryDecodeCharge(m, encoded, encoded+1)
		if !certified {
			return protoschema.ErrUncertifiedRequestSchema
		}
	}
	var charge int64
	var err error
	if pending.receipt == nil {
		charge, err = protoschema.RetainedMessageStructureBytes(m, limit)
	} else {
		charge, err = pendingReceiptStructureBytes(pending.receipt, limit)
	}
	if err != nil {
		return err
	}
	if future {
		pending.futureStructure = charge
	} else {
		pending.directStructure = charge
		pending.directFrontier = charge > regular
	}
	return nil
}

func (s *Executor) validateReplicatedReceiptEnvelope(envelope receiptMutationEnvelope) error {
	switch value := envelope.(type) {
	case *graphMutationEnvelope:
		return s.validateReplicatedGraphMutation(value)
	case *graphAddEffectEnvelope:
		if !value.receiptBearing() {
			return connect.NewError(connect.CodeInvalidArgument,
				fmt.Errorf("graph-only Edge Add is not a receipt envelope"))
		}
		if s.receipts == nil {
			return connect.NewError(connect.CodeUnimplemented,
				fmt.Errorf("receipt-bearing Edge Add replication apply is not enabled"))
		}
		return s.receipts.validateReplicatedEdgeAdd(value)
	case *edgeDeleteReceiptEnvelope:
		if s.receipts == nil {
			return connect.NewError(connect.CodeUnimplemented,
				fmt.Errorf("receipt-bearing Edge Delete replication apply is not enabled"))
		}
		return s.receipts.validateReplicatedEdgeDelete(value)
	case *edgeContributionDeleteReceiptEnvelope:
		if s.receipts == nil {
			return connect.NewError(connect.CodeUnimplemented,
				fmt.Errorf("receipt-bearing contribution Delete replication apply is not enabled"))
		}
		return s.receipts.validateReplicatedEdgeContributionDelete(value)
	case *vertexPutReceiptEnvelope:
		if s.receipts == nil {
			return connect.NewError(connect.CodeUnimplemented,
				fmt.Errorf("receipt-bearing Vertex Put replication apply is not enabled"))
		}
		return s.receipts.validateReplicatedVertexPut(value)
	case *vertexDeleteReceiptEnvelope:
		if s.receipts == nil {
			return connect.NewError(connect.CodeUnimplemented,
				fmt.Errorf("receipt-bearing Vertex Delete replication apply is not enabled"))
		}
		return s.receipts.validateReplicatedVertexDelete(value)
	default:
		return connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("unknown receipt-bearing replication envelope %T", envelope))
	}
}

func sameReceiptMutationIntent(left, right receiptMutationEnvelope) bool {
	switch value := left.(type) {
	case *graphMutationEnvelope:
		other, ok := right.(*graphMutationEnvelope)
		return ok && sameGraphMutationIntent(value, other)
	case *graphAddEffectEnvelope:
		other, ok := right.(*graphAddEffectEnvelope)
		return ok && value.receiptBearing() && other.receiptBearing() &&
			sameReceiptEdgeAddIntent(value, other)
	case *edgeDeleteReceiptEnvelope:
		other, ok := right.(*edgeDeleteReceiptEnvelope)
		return ok && sameReceiptEdgeDeleteIntent(value, other)
	case *edgeContributionDeleteReceiptEnvelope:
		other, ok := right.(*edgeContributionDeleteReceiptEnvelope)
		return ok && sameReceiptEdgeContributionDeleteIntent(value, other)
	case *vertexPutReceiptEnvelope:
		other, ok := right.(*vertexPutReceiptEnvelope)
		return ok && sameReceiptVertexPutIntent(value, other)
	case *vertexDeleteReceiptEnvelope:
		other, ok := right.(*vertexDeleteReceiptEnvelope)
		return ok && sameReceiptVertexDeleteIntent(value, other)
	default:
		return left == nil && right == nil
	}
}

func (s *Executor) commitReplicatedReceipt(
	ctx context.Context,
	origin hlc.NodeID,
	seq uint64,
	ts hlc.Timestamp,
	pending *pendingMutation,
) (string, error) {
	if err := s.admitOriginWrite(ctx, origin, seq-1, !pending.applied); err != nil {
		return "", err
	}
	defer s.replicationCutMu.closeAdmittedOrigin()
	if err := s.verifyLocalHistoryCoverage(ctx, origin, seq, pending); err != nil {
		return "", err
	}
	switch pending.receipt.(type) {
	case *graphMutationEnvelope:
		return "graph_mutation", s.commitReplicatedGraphMutation(ctx, origin, seq, ts, pending)
	case *graphAddEffectEnvelope:
		if s.receipts == nil {
			return "", connect.NewError(connect.CodeInternal,
				fmt.Errorf("receipt-bearing Edge Add coordinator became unavailable"))
		}
		return "replicated_receipt_edge_add",
			s.receipts.commitReplicatedEdgeAdd(ctx, origin, seq, ts, pending)
	case *edgeDeleteReceiptEnvelope:
		if s.receipts == nil {
			return "", connect.NewError(connect.CodeInternal,
				fmt.Errorf("receipt-bearing Edge Delete coordinator became unavailable"))
		}
		return "replicated_receipt_edge_delete",
			s.receipts.commitReplicatedEdgeDelete(ctx, origin, seq, ts, pending)
	case *edgeContributionDeleteReceiptEnvelope:
		if s.receipts == nil {
			return "", connect.NewError(connect.CodeInternal,
				fmt.Errorf("receipt-bearing contribution Delete coordinator became unavailable"))
		}
		return "replicated_receipt_edge_contribution_delete",
			s.receipts.commitReplicatedEdgeContributionDelete(ctx, origin, seq, ts, pending)
	case *vertexPutReceiptEnvelope:
		if s.receipts == nil {
			return "", connect.NewError(connect.CodeInternal,
				fmt.Errorf("receipt-bearing Vertex Put coordinator became unavailable"))
		}
		return "replicated_receipt_vertex_put",
			s.receipts.commitReplicatedVertexPut(ctx, origin, seq, ts, pending)
	case *vertexDeleteReceiptEnvelope:
		if s.receipts == nil {
			return "", connect.NewError(connect.CodeInternal,
				fmt.Errorf("receipt-bearing Vertex Delete coordinator became unavailable"))
		}
		return "replicated_receipt_vertex_delete",
			s.receipts.commitReplicatedVertexDelete(ctx, origin, seq, ts, pending)
	default:
		return "", connect.NewError(connect.CodeInternal,
			fmt.Errorf("receipt-bearing replication coordinator became unavailable"))
	}
}

func publicationGapError() error {
	return replicationstatus.TransientGap(replicationstatus.ReasonPublicationFault,
		errors.New("gapped: mutation publication or Snapshot install requires repair before reading, subscribing, or taking a snapshot"))
}

// The selected image passed a streaming scan within the native 30-second
// admission window. Bound the cancellable local restore with an independent
// budget of the same size. Shutdown joins the owning replication worker.
const selectedGraphRebuildTimeout = 30 * time.Second

func completeSelectedGraphRebuild(rebuild func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), selectedGraphRebuildTimeout)
	defer cancel()
	return rebuild(ctx)
}

type snapshotInstallCompletion struct {
	done                        chan struct{}
	watermarks                  *graphSnapshotWatermarks // replicationCutMu
	searchCommitOnSelectedGraph bool                     // snapshotReadCutMu
}

// Wait for only the currently admitted attempt, without retaining any service
// lock. Completion is not proof of repair: the original admission and fault
// guards still run afterward. A later install may race and must still refuse.
func (s *Executor) waitForActiveSnapshotInstall(ctx context.Context) error {
	return waitForSnapshotInstall(ctx, s.activeSnapshotInstall.Load(), nil)
}

func waitForSnapshotInstall(ctx context.Context, completion *snapshotInstallCompletion, policyInvalidated <-chan struct{}) error {
	if err := ctx.Err(); err != nil {
		return rpcwire.ContextError(err)
	}
	if completion == nil {
		return nil
	}
	select {
	case <-ctx.Done():
		return rpcwire.ContextError(ctx.Err())
	case <-completion.done:
	case <-policyInvalidated:
		return checkSearchPolicyOutput(ctx)
	}
	if err := ctx.Err(); err != nil {
		return rpcwire.ContextError(err)
	}
	select {
	case <-policyInvalidated:
		return checkSearchPolicyOutput(ctx)
	default:
		return nil
	}
}

// BeginSnapshotInstall invalidates the current CDC generation before a peer
// Snapshot can change graph state without individual log entries. An
// interrupted install leaves this node gapped until a later verified install
// advances its watermarks. Only one replay may install at a time.
func (s *Executor) BeginSnapshotInstall() (func(verified bool), error) {
	finish, err := s.BeginSnapshotInstallChecked(context.Background(), func() error { return nil })
	if err != nil {
		return nil, err
	}
	return func(verified bool) { _ = finish(verified) }, nil
}

// BeginSnapshotInstallChecked carries the original caller and native authority
// through both blocking gates. The check must perform validation only: it
// cannot renew authority or re-enter this executor. Normal replication uses
// this checked boundary; BeginSnapshotInstall is the trusted in-process seam.
func (s *Executor) BeginSnapshotInstallChecked(ctx context.Context, check func() error) (func(verified bool) error, error) {
	return s.beginSnapshotInstallChecked(ctx, check, nil)
}

func (s *Executor) beginSnapshotInstallChecked(ctx context.Context, check func() error, initial *initialTarpGraphSnapshot) (func(verified bool) error, error) {
	selection := s.stoppedAuthorSelection(ctx)
	if s.runtime != nil && s.runtime.tarp != nil && s.runtime.tarp.author != nil && selection == nil &&
		(initial == nil || s.liveAuthorSnapshotSelection(ctx) == nil) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errAuthorHistoryProof)
	}
	if check == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("Snapshot install requires an authority check"))
	}
	validate := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := check(); err != nil {
			return err
		}
		return ctx.Err()
	}
	if err := validate(); err != nil {
		return nil, err
	}
	if !s.snapshotInstallMu.TryLock() {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("Snapshot install already in progress"))
	}
	s.snapshotReadCutMu.Lock()
	gate, err := s.lockPublicationGateChecked("snapshot", false, validate)
	if err != nil {
		s.snapshotReadCutMu.Unlock()
		s.snapshotInstallMu.Unlock()
		return nil, err
	}
	var preSelectorRetry bool
	if initial != nil {
		initial.retryRevision = 0
	}
	if s.runtime != nil && s.runtime.tarp != nil && (s.snapshotInstallFaulted || s.receiptCommitFaulted || s.publicationFaultCount != 0) {
		retryable, err := s.canRetryTarpSnapshot(ctx, initial)
		preSelectorRetry = retryable && initial != nil && initial.retryRevision != 0
		if !retryable && err == nil && initial != nil &&
			(!s.snapshotInstallFaulted || s.snapshotDetachedStaging && !s.snapshotGenerationAttempted) {
			var owners snapshotAddOwners
			var covered bool
			owners, covered, err = s.coveredSnapshotAddRepairs(ctx, initial.coversPendingAdd)
			if covered && maps.Equal(owners, initial.pendingAdds) {
				retryable = true
				initial.supersedesAdds = true
			}
		}
		if retryable && err == nil {
			err = validate()
		}
		if !retryable || err != nil {
			gate.Unlock()
			s.snapshotReadCutMu.Unlock()
			s.snapshotInstallMu.Unlock()
			if err != nil {
				return nil, err
			}
			return nil, publicationGapError()
		}
	}
	var priorOrigins tarpPublishedOriginCut
	defer func() { priorOrigins.close() }()
	if s.runtime != nil && s.runtime.tarp != nil && !s.snapshotInstallFaulted {
		priorOrigins, err = s.pinSnapshotPriorOrigins(ctx)
		if err != nil {
			gate.Unlock()
			s.snapshotReadCutMu.Unlock()
			s.snapshotInstallMu.Unlock()
			return nil, err
		}
	}
	if initial != nil {
		if initial.retryRevision == 0 && s.snapshotInstallFaulted && s.snapshotDetachedStaging && !s.snapshotGenerationAttempted &&
			s.publicationFaultCount == 1 && !initial.supersedesAdds {
			initial.retryRevision = s.snapshotRefusedRevision
		}
		ownerFaults := s.publicationFaultCount
		if s.snapshotInstallFaulted {
			ownerFaults--
		}
		initial.allowDescriptorReuse = s.publicationFaultCount == 0 ||
			initial.supersedesAdds && ownerFaults > 0 && ownerFaults == initial.coldBase.CoveredAddOwnerCount()
		if initial.supersedesAdds {
			// Some covered Originals own only a WAL outcome. Count the
			// admitted faults independently from the Source witness set.
			initial.coveredAddRepairs = ownerFaults
		}
		at := time.Now()
		if selection != nil {
			at = selection.applicationTime
		} else if live := s.liveAuthorSnapshotSelection(ctx); live != nil {
			at = live.at
		}
		if err := initial.begin(ctx, s.runtime.tarp.db, at); err != nil {
			gate.Unlock()
			s.snapshotReadCutMu.Unlock()
			s.snapshotInstallMu.Unlock()
			return nil, err
		}
	}
	if initial == nil && s.runtime != nil && s.runtime.tarp != nil {
		// The Snapshot installer retains custody until it stages the complete
		// replay. Drain or defer abandoned staging before touching live state.
		if err := s.runtime.tarp.db.PrepareSnapshotGeneration(ctx); err != nil {
			gate.Unlock()
			s.snapshotReadCutMu.Unlock()
			s.snapshotInstallMu.Unlock()
			return nil, err
		}
		beginReplay := s.runtime.graph.BeginStorageGraphSnapshotReplay
		if replication.SnapshotReplayEdgeFloorsOnly(ctx) {
			beginReplay = s.runtime.graph.BeginStorageGraphSnapshotFloorReplay
		}
		if err := beginReplay(ctx); err != nil {
			gate.Unlock()
			s.snapshotReadCutMu.Unlock()
			s.snapshotInstallMu.Unlock()
			return nil, writeError(err)
		}
	}
	if priorOrigins.view != nil {
		if err := s.runtime.tarp.snapshotOrigins.adopt(priorOrigins); err != nil {
			gate.Unlock()
			s.snapshotReadCutMu.Unlock()
			s.snapshotInstallMu.Unlock()
			return nil, err
		}
		priorOrigins = tarpPublishedOriginCut{}
	}
	s.snapshotReplayStarted = replication.SnapshotReplayStarted(ctx)
	s.snapshotGenerationAttempted = false
	s.snapshotRefusedRevision = 0
	s.snapshotDetachedStaging = initial != nil
	s.snapshotDetachedBeforeSelector = initial != nil && initial.recaptureSeed &&
		(preSelectorRetry || s.publicationFaultCount == 0 && s.pendingLocalMutation == nil && len(s.pendingGraphOwners) == 0)
	s.snapshotInstallSequence++
	attemptID := s.snapshotInstallSequence
	// This names the Snapshot latch, not the first global publication fault.
	snapshotFirstSet := !s.snapshotInstallFaulted
	receiptFaultAtBegin := s.receiptCommitFaulted
	faultCountBefore := s.publicationFaultCount
	if !s.snapshotInstallFaulted {
		if s.publicationFaultCount == 0 {
			close(s.publicationFaultCh)
		}
		s.publicationFaultCount++
		s.snapshotInstallFaulted = true
	}
	faultCountAfter := s.publicationFaultCount
	completion := &snapshotInstallCompletion{done: make(chan struct{})}
	s.activeSnapshotInstall.Store(completion)
	gate.Unlock()
	s.snapshotReadCutMu.Unlock()
	logger := s.logger
	if logger == nil {
		logger = slog.Default()
	}
	// These are boundary samples, not the order in which concurrent log rows
	// reach the sink. The ID identifies this local live install, not its peer.
	logger.Warn("publication fault transition",
		slog.String("event", "snapshot_install_begin"),
		slog.String("fault_source", "snapshot_install"),
		slog.Uint64("attempt_id", attemptID),
		slog.Bool("snapshot_first_set", snapshotFirstSet),
		slog.Bool("snapshot_fault_after", true),
		slog.Bool("receipt_fault_at_begin", receiptFaultAtBegin),
		slog.Int("fault_count_before", faultCountBefore),
		slog.Int("fault_count_after", faultCountAfter))
	var finished atomic.Bool
	return func(verified bool) error {
		if !finished.CompareAndSwap(false, true) {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("Snapshot install already finished"))
		}
		defer func() {
			// Retire only this attempt, after its state/cut work and before
			// another installer can acquire custody. Waking never clears a fault.
			s.activeSnapshotInstall.CompareAndSwap(completion, nil)
			close(completion.done)
			s.snapshotInstallMu.Unlock()
		}()
		result := "unverified"
		snapshotFaultRemaining := true
		finishStateKnown := false
		reusedGraphDescriptors := false
		rebuiltGraphProjection := false
		var receiptFaultAfter bool
		var finishFaultCount int
		defer func() {
			attrs := []any{
				slog.String("event", "snapshot_install_finish"),
				slog.String("fault_source", "snapshot_install"),
				slog.Uint64("attempt_id", attemptID),
				slog.Bool("requested_verified", verified),
				slog.String("result", result),
				slog.Bool("snapshot_fault_remaining_known", true),
				slog.Bool("snapshot_fault_remaining", snapshotFaultRemaining),
			}
			if initial != nil && finishStateKnown {
				attrs = append(attrs, slog.Bool("graph_descriptors_reused", reusedGraphDescriptors),
					slog.Bool("graph_projection_rebuilt", rebuiltGraphProjection))
			}
			// Rejected finishes do not sample current shared state. Sole
			// installer custody proves only that this latch was not cleared.
			if finishStateKnown {
				attrs = append(attrs, slog.Bool("receipt_fault_after", receiptFaultAfter),
					slog.Int("fault_count_after", finishFaultCount))
			}
			logger.Warn("publication fault transition", attrs...)
		}()
		if verified {
			if err := validate(); err != nil {
				result = "validation_rejected"
				return err
			}
			var prepared *preparedTarpGraphSnapshot
			if s.runtime != nil && s.runtime.tarp != nil {
				// Install custody is still held. The Snapshot fault
				// excludes writes while the hidden generation is prepared.
				var err error
				if initial == nil {
					s.replicationCutMu.Lock()
					s.snapshotGenerationAttempted = true
					s.replicationCutMu.Unlock()
					prepared, err = s.prepareTarpGraphSnapshot(ctx)
				} else {
					prepared, err = s.prepareStagedTarpGraphSnapshot(ctx, initial.target, initial)
				}
				if err != nil {
					result = "storage_install_failed"
					return err
				}
				defer prepared.projection.target.Abort()
				defer prepared.origins.seal.closeRecovery()
			}
			s.snapshotReadCutMu.Lock()
			gate, err := s.lockPublicationGateChecked("snapshot", false, validate)
			if err != nil {
				s.snapshotReadCutMu.Unlock()
				result = "publication_gate_rejected"
				return err
			}
			if prepared != nil {
				if initial != nil && initial.supersedesAdds {
					owners, covered, err := s.coveredSnapshotAddRepairsOn(ctx, &prepared.origins.base, func(_ context.Context, origin hlc.NodeID, seq uint64, stamp hlc.Timestamp, prior originRow) (bool, error) {
						// An unpublished next sequence must be covered by an
						// actual advance from this exact certified Origin cut.
						advance, found := prepared.origins.advance(origin)
						return found && advance > prior.seq && advance >= seq && !prepared.origins.stamp.Less(stamp), nil
					})
					if err != nil || !covered || !maps.Equal(owners, initial.pendingAdds) ||
						s.publicationFaultCount != 1+initial.coveredAddRepairs {
						gate.Unlock()
						s.snapshotReadCutMu.Unlock()
						result = "publication_gate_rejected"
						if err != nil {
							return err
						}
						return publicationGapError()
					}
					prepared.pendingAdds = owners
					prepared.pendingAddsAt = initial.at
					prepared.coveredAddRepairs = initial.coveredAddRepairs
				}
				s.snapshotGenerationAttempted = true
				s.snapshotDetachedBeforeSelector = false
				rebuild, err := s.publishTarpGraphSnapshot(ctx, prepared, validate)
				if err != nil {
					if initial != nil && !errors.Is(err, mutationlog.ErrWALIndeterminate) && !errors.Is(err, mutationlog.ErrPublicationInterrupted) {
						s.snapshotGenerationAttempted = false
						s.rememberDefiniteSnapshotRefusal(initial, err)
					}
					gate.Unlock()
					s.snapshotReadCutMu.Unlock()
					result = "storage_install_failed"
					return err
				}
				if rebuild != nil {
					defer rebuild.abort()
					// The durable selector succeeded and the install still
					// owns the fault. Committed-view callers can observe it
					// while recovery builds the projection under the Core cut.
					completion.searchCommitOnSelectedGraph = s.publicationFaultCount == 1 && !s.receiptCommitFaulted
					gate.Unlock()
					s.snapshotReadCutMu.Unlock()
					logger.Warn("publication fault transition",
						slog.String("event", "snapshot_selected_projection_rebuild_start"),
						slog.String("fault_source", "snapshot_install"),
						slog.Uint64("attempt_id", attemptID))
					if err := completeSelectedGraphRebuild(rebuild.complete); err != nil {
						result = "selected_projection_rebuild_failed"
						return err
					}
					s.snapshotReadCutMu.Lock()
					gate = s.lockPublicationGate("snapshot", false)
					if err := s.storageFault(); err != nil {
						gate.Unlock()
						s.snapshotReadCutMu.Unlock()
						result = "selected_projection_rebuild_failed"
						return err
					}
					rebuiltGraphProjection = true
				}
				reusedGraphDescriptors = prepared.projection.reusesDescriptors()
			}
			s.snapshotInstallFaulted = false
			s.publicationFaultCount--
			if s.publicationFaultCount == 0 {
				s.publicationFaultCh = make(chan struct{})
			}
			result = "verified_clear"
			snapshotFaultRemaining = false
			finishStateKnown = true
			receiptFaultAfter = s.receiptCommitFaulted
			finishFaultCount = s.publicationFaultCount
			var catchupErr error
			if s.runtime != nil && s.runtime.tarp != nil {
				for origin := range s.pendingMutations {
					if catchupErr = s.drainRemoteOrigin(ctx, origin); catchupErr != nil {
						break
					}
				}
			}
			gate.Unlock()
			s.snapshotReadCutMu.Unlock()
			if catchupErr != nil {
				return catchupErr
			}
		}
		return nil
	}, nil
}

// SnapshotInstallActive lets the replication pump defer a second Snapshot
// while another installer is already repairing this receiver. A failed
// install releases the lock but leaves the publication fault for repair.
func (s *Executor) SnapshotInstallActive() bool {
	if !s.snapshotInstallMu.TryLock() {
		return true
	}
	s.snapshotInstallMu.Unlock()
	return false
}

// SnapshotRepairRequired reports an active or interrupted replay whose graph
// still needs a complete verified Snapshot. Recovery must consult this before
// waiting for a new mutation: a healthy peer's idle Subscribe cannot discover
// this receiver-local fault. Only the existing verified finish clears it.
func (s *Executor) SnapshotRepairRequired() bool {
	s.replicationCutMu.RLock()
	defer s.replicationCutMu.RUnlock()
	return s.snapshotInstallFaulted
}

// CanSkipSelfEcho is true only when this graph-only replica has no unpublished
// local mutation or repair fault. Receipt-WAL peers keep the full origin stream
// so receipt evidence and durable recovery cannot be bypassed.
func (s *Executor) CanSkipSelfEcho(origin hlc.NodeID) bool {
	s.replicationCutMu.RLock()
	defer s.replicationCutMu.RUnlock()
	return s.ledger == nil && s.clock != nil && s.clock.NodeID() == origin &&
		s.origins != nil && s.localOriginSequence() > 0 &&
		s.publicationFaultCount == 0 && !s.receiptCommitFaulted && s.pendingLocalMutation == nil
}

func publicationChangedDuringReadError() error {
	return connect.NewError(connect.CodeUnavailable,
		errors.New("graph publication changed during read; retry"))
}

// Caller holds replicationCutMu. One fault poisons every currently open
// Subscribe generation and prevents a Snapshot from advertising an image
// whose graph effects have no matching local log entry/cutoff.
func (s *Executor) markPublicationFault(pending *pendingMutation) {
	if pending.faulted {
		return
	}
	pending.faulted = true
	if s.publicationFaultCount == 0 {
		close(s.publicationFaultCh)
	}
	s.publicationFaultCount++
}

func (s *Executor) markGraphWALPublicationFault(pending *pendingMutation, walErr error) {
	if !pending.faulted && s.runtime != nil && s.runtime.tarp != nil && !s.receiptCommitFaulted {
		var definite *mutationlog.DefiniteWALAbort
		if errors.As(walErr, &definite) {
			m := pending.mutation
			if admitted := s.replicationCutMu.admittedOrigin; admitted.owns(m.GetOrigin(), m.GetSeq()) {
				pending.originProof = &pendingOriginProof{previous: admitted.previous, admitted: true}
			} else {
				pending.originProof = s.provePendingOrigin(context.Background(), m)
			}
		}
	}
	s.markPublicationFault(pending)
	s.rememberPendingGraphOwner(pending)
}

// clearPublicationFault must run under replicationCutMu after the original
// mutation has been durably appended (or a verified remote snapshot has
// superseded it). The old generation stays closed after a repair.
func (s *Executor) clearPublicationFault(pending *pendingMutation) {
	if !pending.faulted {
		return
	}
	s.publicationFaultCount--
	if s.publicationFaultCount == 0 {
		s.publicationFaultCh = make(chan struct{})
	}
}

func (s *Executor) checkPublicGraphWriteFaultLocked() error {
	if s.snapshotInstallFaulted || s.receiptCommitFaulted {
		return publicationGapError()
	}
	return nil
}

// prepareLocalMutationLocked repairs an earlier graph-applied write before a
// new local write can touch the graph or claim its origin seq. The retained
// mutation is appended as-is; in particular, a conditional Put or a bounded
// prefix Delete is never re-evaluated while repairing its publication.
func (s *Executor) prepareLocalMutationLocked() error {
	if err := s.checkPublicGraphWriteFaultLocked(); err != nil {
		return err
	}
	if s.runtime != nil && s.runtime.tarp != nil && s.runtime.tarp.author != nil {
		if _, err := s.runtime.tarp.author.epoch(context.Background()); err != nil {
			return connect.NewError(connect.CodeUnavailable, err)
		}
	}
	if pending := s.pendingLocalMutation; pending != nil {
		if err := s.repairLocalOriginWrite(context.Background(), pending); err != nil {
			return err
		}
	}
	if s.log == nil || s.clock == nil {
		return nil
	}
	origin := s.clock.NodeID()
	if origin == (hlc.NodeID{}) {
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("mutation log origin NodeID is zero"))
	}
	if s.origins == nil {
		return connect.NewError(connect.CodeInternal, errors.New("mutation origin state is unavailable"))
	}
	localSeq := s.localOriginSequence()
	if err := s.admitOriginWrite(context.Background(), origin, localSeq, true); err != nil {
		return err
	}
	if localSeq == ^uint64(0) {
		return connect.NewError(connect.CodeResourceExhausted,
			fmt.Errorf("mutation origin %x sequence exhausted", origin))
	}
	return nil
}

// Repair borrows a new pin for the original operation and checks its admitted
// preimage against the retained refusal before calling the shared WAL owner.
func (s *Executor) repairLocalOriginWrite(ctx context.Context, pending *pendingMutation) error {
	if s.runtime != nil && s.runtime.tarp != nil {
		m := pending.mutation
		origin := s.clock.NodeID()
		if !bytes.Equal(m.GetOrigin(), origin[:]) || m.GetSeq() == 0 {
			return connect.NewError(connect.CodeDataLoss, errInvalidTarpOriginProof)
		}
		if err := s.admitOriginWrite(ctx, origin, m.GetSeq()-1, false); err != nil {
			return err
		}
		defer s.replicationCutMu.closeAdmittedOrigin()
	}
	if err := s.verifyPendingOriginBeforeRepair(ctx, pending); err != nil {
		return err
	}
	var writer *localVertexWALWriter
	if pending.vertexApproval != nil {
		writer = &localVertexWALWriter{
			StorageRowWriter: s.runtime.graph,
			effect:           pending.walOp,
			approval:         pending.vertexApproval,
		}
		if effect, ok := pending.walOp.(*graphDeleteEffectEnvelope); ok && effect.vertexAbsence != nil {
			writer.StorageRowWriter = effect.vertexAbsence
		}
	}
	if err := s.appendLocalGraphWALLocked(pending.walOp, writer); err != nil {
		return connect.NewError(connect.CodeUnavailable,
			fmt.Errorf("local mutation publication repair: %w", err))
	}
	s.pendingLocalMutation = nil
	s.clearPublicationFault(pending)
	return nil
}

// publishLocalGraphPutLocked runs after a successful local graph apply
// while the caller still holds replicationCutMu. A failed WAL append leaves
// one owned, exact mutation for append-only repair and poisons CDC until then.
func (s *Executor) publishLocalGraphPutLocked(
	op *pb.MutationOp, ts hlc.Timestamp, outcomes []graphcache.PutOutcome,
	effects graphcache.EdgePutStorageEffects[string],
) error {
	mutation := s.newLocalMutationLocked(op, ts)
	effect, err := newGraphPutEffectEnvelope(mutation, outcomes)
	if err != nil {
		return connect.NewError(connect.CodeInternal, fmt.Errorf("local Put publication evidence: %w", err))
	}
	effect.endpointRevivals = effects.EndpointRevivals
	effect.edgeRemovals = effects.Removals
	return s.publishLocalGraphEffectLocked(effect)
}

// publishLocalGraphDeleteLocked preserves the exact accepted indexes and
// deadline returned by the same GraphCache application lock.
func (s *Executor) publishLocalGraphDeleteLocked(op *pb.MutationOp, ts hlc.Timestamp, expiration time.Time, acceptedIndexes []int) error {
	effect, err := s.newLocalGraphDeleteEffectLocked(op, ts, expiration, acceptedIndexes)
	if err != nil {
		return err
	}
	return s.publishLocalGraphEffectLocked(effect)
}

func (s *Executor) newLocalGraphDeleteEffectLocked(op *pb.MutationOp, ts hlc.Timestamp, expiration time.Time, acceptedIndexes []int) (*graphDeleteEffectEnvelope, error) {
	mutation := s.newLocalDeleteMutationLocked(op, ts, expiration)
	effect, err := newGraphDeleteEffectEnvelope(mutation, acceptedIndexes)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("local Delete publication evidence: %w", err))
	}
	return effect, nil
}

func (s *Executor) publishLocalGraphAddLocked(mutation *pb.Mutation, accepted graphcache.EdgeAddOutcomes, effects graphcache.EdgeAddStorageEffects[string]) error {
	effect, err := newGraphAddEffectEnvelope(mutation, accepted)
	if err != nil {
		return connect.NewError(connect.CodeInternal, fmt.Errorf("local Add publication evidence: %w", err))
	}
	effect.addStorage = effects
	return s.publishLocalGraphEffectLocked(effect)
}

func (s *Executor) publishLocalGraphEffectLocked(effect mutationlog.MutationOp) error {
	if effect == nil || s.log == nil || s.clock == nil {
		return nil
	}
	mutation, err := graphEffectMutation(effect)
	if err != nil {
		return connect.NewError(connect.CodeInternal, err)
	}
	if err := s.appendPreparedLocalMutationLocked(effect); err != nil {
		return s.retainLocalGraphPublicationLocked(mutation, effect, nil, err)
	}
	return nil
}

func (s *Executor) retainLocalGraphPublicationLocked(mutation *pb.Mutation, effect mutationlog.MutationOp, approval *localVertexWALApproval, err error) error {
	pending := &pendingMutation{
		mutation: mutation, walOp: effect, vertexApproval: approval,
		size: proto.Size(mutation), applied: true,
	}
	s.pendingLocalMutation = pending
	s.markGraphWALPublicationFault(pending, err)
	logger := s.logger
	if logger == nil {
		logger = slog.Default()
	}
	logger.Warn("local mutation log append failed", slog.Any("err", err))
	return connect.NewError(connect.CodeUnavailable,
		fmt.Errorf("local mutation log append (graph effect is ambiguous): %w", err))
}

func graphEffectMutation(op mutationlog.MutationOp) (*pb.Mutation, error) {
	switch effect := op.(type) {
	case *graphPutEffectEnvelope:
		if effect != nil && effect.GraphMutation() != nil {
			return effect.GraphMutation(), nil
		}
	case *graphAddEffectEnvelope:
		if m := effect.GraphMutation(); m != nil {
			return m, nil
		}
	case *graphDeleteEffectEnvelope:
		if effect != nil && effect.GraphMutation() != nil {
			return effect.GraphMutation(), nil
		}
	}
	return nil, fmt.Errorf("graph publication requires an effect-complete envelope, got %T", op)
}

// checkGraphEffectPublicationShape proves before graph apply that the
// mutation and the largest possible accepted-effect sidecar fit the private
// durable union. The result borrows the caller's mutation only for the
// synchronous frame check. The final GraphCache application owns the actual
// accepted effects.
func checkGraphEffectPublicationShape(m *pb.Mutation) (mutationlog.MutationOp, error) {
	effect, err := maximalGraphEffectPublication(m)
	if err != nil {
		return nil, err
	}
	if _, err := ordinaryGraphEffectRecordSize(effect); err != nil {
		return nil, err
	}
	return effect, nil
}

func checkedVertexExpiration(vertex *pb.Vertex) (time.Time, error) {
	expiration, err := prototime.CheckedExpiration(vertex.GetExpiration())
	if err != nil {
		return time.Time{}, err
	}
	if value, ok := vertex.GetValue().(*pb.Vertex_Timestamp); ok {
		if value == nil || value.Timestamp == nil {
			return time.Time{}, errors.New("vertex timestamp value is nil")
		}
		if err := value.Timestamp.CheckValid(); err != nil {
			return time.Time{}, fmt.Errorf("invalid vertex timestamp value: %w", err)
		}
	}
	return expiration, nil
}

// validateGraphMutationTimeFields runs before any graph, origin, or WAL
// mutation. Receipt envelopes validate their own original items and effects.
func validateGraphMutationTimeFields(m *pb.Mutation) error {
	if m == nil || m.GetOp() == nil {
		return nil
	}
	var vertices []*pb.Vertex
	var edges []*pb.Edge
	var name string
	switch op := m.GetOp().GetOp().(type) {
	case *pb.MutationOp_PutVertex:
		name = "PutVertex"
		if op != nil {
			vertices = []*pb.Vertex{op.PutVertex.GetVertex()}
		}
	case *pb.MutationOp_PutVertices:
		name = "PutVertices"
		if op != nil {
			vertices = op.PutVertices.GetVertices()
		}
	case *pb.MutationOp_ReplicatedPutVertices:
		if op != nil && op.ReplicatedPutVertices != nil {
			for i, entry := range op.ReplicatedPutVertices.GetEntries() {
				if entry == nil || entry.GetLive() == nil {
					continue
				}
				if _, err := checkedVertexExpiration(entry.GetLive()); err != nil {
					return fmt.Errorf("ReplicatedPutVertices entry %d: %w", i, err)
				}
			}
		}
		return nil
	case *pb.MutationOp_PutEdge:
		name = "PutEdge"
		if op != nil {
			edges = []*pb.Edge{op.PutEdge.GetEdge()}
		}
	case *pb.MutationOp_PutEdges:
		name = "PutEdges"
		if op != nil {
			edges = op.PutEdges.GetEdges()
		}
	case *pb.MutationOp_ReplicatedPutEdges:
		if op != nil && op.ReplicatedPutEdges != nil {
			for i, entry := range op.ReplicatedPutEdges.GetEntries() {
				if entry == nil || entry.GetLive() == nil {
					continue
				}
				if _, err := prototime.CheckedExpiration(entry.GetLive().GetExpiration()); err != nil {
					return fmt.Errorf("ReplicatedPutEdges entry %d: %w", i, err)
				}
			}
		}
		return nil
	case *pb.MutationOp_AddEdge:
		name = "AddEdge"
		if op != nil {
			edges = []*pb.Edge{op.AddEdge.GetEdge()}
		}
	case *pb.MutationOp_AddEdges:
		name = "AddEdges"
		if op != nil {
			edges = op.AddEdges.GetEdges()
		}
	}
	for i, vertex := range vertices {
		if vertex == nil {
			continue
		}
		if _, err := checkedVertexExpiration(vertex); err != nil {
			return fmt.Errorf("%s vertex %d: %w", name, i, err)
		}
	}
	for i, edge := range edges {
		if edge == nil {
			continue
		}
		if _, err := prototime.CheckedExpiration(edge.GetExpiration()); err != nil {
			return fmt.Errorf("%s edge %d: %w", name, i, err)
		}
	}
	return nil
}

func maximalGraphEffectPublication(m *pb.Mutation) (mutationlog.MutationOp, error) {
	var effect mutationlog.MutationOp
	switch {
	case isAnyGraphPut(m):
		slots, err := graphPutSlots(m)
		if err != nil {
			return nil, err
		}
		outcomes := make([]graphcache.PutOutcome, 0, len(slots))
		for _, slot := range slots {
			switch slot {
			case graphPutSlotNil:
				continue
			case graphPutSlotBarrier:
				outcomes = append(outcomes, graphcache.PutOutcomeExpired)
			default:
				outcomes = append(outcomes, graphcache.PutOutcomeAppliedAndLive)
			}
		}
		effect, err = newOwnedGraphPutEffectEnvelope(m, outcomes)
		if err != nil {
			return nil, err
		}
	case isAnyGraphAdd(m):
		slots, err := graphAddSlots(m)
		if err != nil {
			return nil, err
		}
		accepted := make(graphcache.EdgeAddOutcomes, 0, len(slots))
		for _, present := range slots {
			if present {
				accepted = append(accepted, graphcache.EdgeAddOutcome{Accepted: true})
			}
		}
		effect, err = newOwnedGraphAddEffectEnvelope(m, accepted)
		if err != nil {
			return nil, err
		}
	case isAnyGraphDelete(m):
		count, ok := graphDeleteRequestCount(m)
		if !ok {
			return nil, walwire.Invalidf("graph Delete publication requires an exact Delete arm")
		}
		var err error
		effect, err = newOwnedGraphDeleteEffectEnvelope(m, allAcceptedIndexes(count))
		if err != nil {
			return nil, err
		}
	default:
		return nil, walwire.Invalidf("unsupported graph publication arm")
	}
	return effect, nil
}

func (s *Executor) validateGraphPublicationShape(m *pb.Mutation) error {
	var effect mutationlog.MutationOp
	var err error
	if s.ledger != nil {
		effect, err = s.checkDurableGraphMutationPreflight(m)
	} else {
		effect, err = checkGraphEffectPublicationShape(m)
	}
	if err != nil {
		return err
	}
	return s.validateReplicationFrame(effect)
}

// checkDurableGraphMutationPreflight proves that an owned generic graph
// mutation can complete apply before advancing the receipt Store's persistent
// clock high-water. Graph-only runtimes retain their historical permissive
// nil/empty batch behavior.
func (s *Executor) checkDurableGraphMutationPreflight(m *pb.Mutation) (mutationlog.MutationOp, error) {
	if err := validateSyntheticAddMutationBounds(m); err != nil {
		return nil, err
	}
	if _, err := s.validateIncomingTombstoneExpiration(m); err != nil {
		return nil, err
	}
	effect, err := checkGraphEffectPublicationShape(m)
	if err != nil {
		return nil, err
	}
	if err := validateDurableGraphMutationPayload(m); err != nil {
		return nil, err
	}
	return effect, nil
}

func validateDurableGraphMutationPayload(m *pb.Mutation) error {
	switch op := m.GetOp().GetOp().(type) {
	case *pb.MutationOp_PutVertex:
		if op == nil || op.PutVertex == nil || op.PutVertex.GetVertex() == nil {
			return errors.New("PutVertex has no applicable vertex")
		}
		return validateDurableGraphExpiration("PutVertex", op.PutVertex.GetVertex().GetExpiration())
	case *pb.MutationOp_PutVertices:
		if op == nil || op.PutVertices == nil {
			return errors.New("PutVertices request is nil")
		}
		return validateDurableVertexBatch("PutVertices", op.PutVertices.GetVertices())
	case *pb.MutationOp_ReplicatedPutVertices:
		if op == nil || op.ReplicatedPutVertices == nil {
			return errors.New("ReplicatedPutVertices request is nil")
		}
		entries := op.ReplicatedPutVertices.GetEntries()
		if len(entries) == 0 {
			return errors.New("ReplicatedPutVertices has no applicable entry")
		}
		for i, entry := range entries {
			if entry == nil {
				return fmt.Errorf("ReplicatedPutVertices entry %d is nil", i)
			}
			switch outcome := entry.GetOutcome().(type) {
			case *pb.ReplicatedPutVertex_Live:
				if outcome.Live == nil {
					return fmt.Errorf("ReplicatedPutVertices entry %d has a nil live payload", i)
				}
				if err := validateDurableGraphExpiration(
					fmt.Sprintf("ReplicatedPutVertices entry %d", i),
					outcome.Live.GetExpiration(),
				); err != nil {
					return err
				}
			case *pb.ReplicatedPutVertex_CausalBarrier:
				if outcome.CausalBarrier == nil {
					return fmt.Errorf("ReplicatedPutVertices entry %d has a nil causal barrier", i)
				}
			default:
				return fmt.Errorf("ReplicatedPutVertices entry %d has no outcome", i)
			}
		}
		return nil
	case *pb.MutationOp_PutEdge:
		if op == nil || op.PutEdge == nil || op.PutEdge.GetEdge() == nil {
			return errors.New("PutEdge has no applicable edge")
		}
		return validateDurableGraphExpiration("PutEdge", op.PutEdge.GetEdge().GetExpiration())
	case *pb.MutationOp_PutEdges:
		if op == nil || op.PutEdges == nil {
			return errors.New("PutEdges request is nil")
		}
		return validateDurableEdgeBatch("PutEdges", op.PutEdges.GetEdges())
	case *pb.MutationOp_ReplicatedPutEdges:
		if op == nil || op.ReplicatedPutEdges == nil {
			return errors.New("ReplicatedPutEdges request is nil")
		}
		entries := op.ReplicatedPutEdges.GetEntries()
		if len(entries) == 0 {
			return errors.New("ReplicatedPutEdges has no applicable entry")
		}
		for i, entry := range entries {
			if entry == nil {
				return fmt.Errorf("ReplicatedPutEdges entry %d is nil", i)
			}
			switch outcome := entry.GetOutcome().(type) {
			case *pb.ReplicatedPutEdge_Live:
				if outcome.Live == nil {
					return fmt.Errorf("ReplicatedPutEdges entry %d has a nil live payload", i)
				}
				if err := validateDurableGraphExpiration(
					fmt.Sprintf("ReplicatedPutEdges entry %d", i),
					outcome.Live.GetExpiration(),
				); err != nil {
					return err
				}
			case *pb.ReplicatedPutEdge_CausalBarrier:
				if outcome.CausalBarrier == nil {
					return fmt.Errorf("ReplicatedPutEdges entry %d has a nil causal barrier", i)
				}
			default:
				return fmt.Errorf("ReplicatedPutEdges entry %d has no outcome", i)
			}
		}
		return nil
	case *pb.MutationOp_AddEdge:
		if op == nil || op.AddEdge == nil || op.AddEdge.GetEdge() == nil {
			return errors.New("AddEdge has no applicable edge")
		}
		if err := validateDurableContribID("AddEdge", op.AddEdge.GetContribId()); err != nil {
			return err
		}
		return validateDurableGraphExpiration("AddEdge", op.AddEdge.GetEdge().GetExpiration())
	case *pb.MutationOp_AddEdges:
		if op == nil || op.AddEdges == nil {
			return errors.New("AddEdges request is nil")
		}
		edges := op.AddEdges.GetEdges()
		contribIDs := op.AddEdges.GetContribIds()
		if len(contribIDs) > len(edges) {
			return fmt.Errorf("AddEdges has %d contribution IDs for %d edge slots", len(contribIDs), len(edges))
		}
		applicable := 0
		for i, edge := range edges {
			var contribID []byte
			if i < len(contribIDs) {
				contribID = contribIDs[i]
			}
			if edge == nil {
				if len(contribID) != 0 {
					return fmt.Errorf("AddEdges contribution ID %d targets a nil edge slot", i)
				}
				continue
			}
			applicable++
			if err := validateDurableContribID(fmt.Sprintf("AddEdges contribution ID %d", i), contribID); err != nil {
				return err
			}
			if err := validateDurableGraphExpiration(fmt.Sprintf("AddEdges edge %d", i), edge.GetExpiration()); err != nil {
				return err
			}
		}
		if applicable == 0 {
			return errors.New("AddEdges has no applicable edge")
		}
		return nil
	case *pb.MutationOp_DeleteVertex:
		if op == nil || op.DeleteVertex == nil {
			return errors.New("DeleteVertex request is nil")
		}
		return nil
	case *pb.MutationOp_DeleteVertices:
		if op == nil || op.DeleteVertices == nil || len(op.DeleteVertices.GetKeys()) == 0 {
			return errors.New("DeleteVertices has no applicable key")
		}
		return nil
	case *pb.MutationOp_DeleteEdge:
		if op == nil || op.DeleteEdge == nil {
			return errors.New("DeleteEdge request is nil")
		}
		return nil
	case *pb.MutationOp_DeleteEdges:
		if op == nil || op.DeleteEdges == nil || len(op.DeleteEdges.GetEdges()) == 0 {
			return errors.New("DeleteEdges has no applicable edge key")
		}
		for i, edge := range op.DeleteEdges.GetEdges() {
			if edge == nil {
				return fmt.Errorf("DeleteEdges edge key %d is nil", i)
			}
		}
		return nil
	case *pb.MutationOp_DeleteEdgeContribution:
		if op == nil || op.DeleteEdgeContribution == nil {
			return errors.New("DeleteEdgeContribution request is nil")
		}
		_, err := edgeContributionKeysFromWire([]*pb.EdgeContributionKey{{
			Tail: op.DeleteEdgeContribution.GetTail(), Head: op.DeleteEdgeContribution.GetHead(),
			ContribId: op.DeleteEdgeContribution.GetContribId(),
		}})
		return err
	case *pb.MutationOp_DeleteEdgeContributions:
		if op == nil || op.DeleteEdgeContributions == nil {
			return errors.New("DeleteEdgeContributions request is nil")
		}
		_, err := edgeContributionKeysFromWire(op.DeleteEdgeContributions.GetContributions())
		return err
	default:
		return errors.New("unsupported durable graph mutation")
	}
}

func validateDurableVertexBatch(name string, vertices []*pb.Vertex) error {
	applicable := 0
	for i, vertex := range vertices {
		if vertex == nil {
			continue
		}
		applicable++
		if err := validateDurableGraphExpiration(fmt.Sprintf("%s vertex %d", name, i), vertex.GetExpiration()); err != nil {
			return err
		}
	}
	if applicable == 0 {
		return fmt.Errorf("%s has no applicable vertex", name)
	}
	return nil
}

func validateDurableEdgeBatch(name string, edges []*pb.Edge) error {
	applicable := 0
	for i, edge := range edges {
		if edge == nil {
			continue
		}
		applicable++
		if err := validateDurableGraphExpiration(fmt.Sprintf("%s edge %d", name, i), edge.GetExpiration()); err != nil {
			return err
		}
	}
	if applicable == 0 {
		return fmt.Errorf("%s has no applicable edge", name)
	}
	return nil
}

func validateDurableGraphExpiration(name string, expiration *timestamppb.Timestamp) error {
	if _, err := prototime.CheckedExpiration(expiration); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

func validateDurableContribID(name string, id []byte) error {
	if len(id) != 0 && len(id) != len(graphcache.ContribID{}) {
		return fmt.Errorf("%s must be empty or %d bytes", name, len(graphcache.ContribID{}))
	}
	return nil
}

func allAcceptedIndexes(count int) []int {
	indexes := make([]int, count)
	for i := range indexes {
		indexes[i] = i
	}
	return indexes
}

// publishRemoteMutation runs under replicationCutMu. The watermark is a
// contiguous prefix for each origin, never a maximum observed seq. A future
// mutation owns a copied buffer and has no visible effect until every earlier
// seq commits. Snapshot refuses to serve while a remote graph effect has not
// reached the relay log. Local graph-first writes use the same gate and fault
// generation through publishLocalGraphMutationLocked.
func (s *Executor) publishRemoteMutation(
	ctx context.Context,
	m *pb.Mutation,
	receipt receiptMutationEnvelope,
	original *admittedRelayOriginal,
) (remotePublicationResult, error) {
	if relay := s.authorRelay(); relay != nil {
		if err := original.check(ctx, relay.author.Coverage); err != nil {
			return remotePublicationResult{}, err
		}
	}
	cut, err := s.checkRemotePublicationAtCut(ctx, m, receipt)
	if err != nil {
		return remotePublicationResult{}, err
	}
	origin, committed := cut.origin, cut.committed
	if m.GetSeq() <= committed {
		if err := s.checkCommittedRemoteOriginal(ctx, origin, m, receipt, original); err != nil {
			return remotePublicationResult{}, err
		}
		return remotePublicationResult{delivery: "committed_duplicate"}, nil
	}
	if original != nil && origin == s.clock.NodeID() {
		return remotePublicationResult{}, connect.NewError(connect.CodeFailedPrecondition, errAuthorHistoryProof)
	}
	queue := s.pendingMutations[origin]
	prev, queued := queue[m.GetSeq()]
	result := remotePublicationResult{delivery: "new_sequence"}
	if queued {
		result.delivery = "pending_duplicate"
	}
	if s.pendingLocalMutation != nil && origin == s.clock.NodeID() {
		return result, connect.NewError(connect.CodeFailedPrecondition,
			fmt.Errorf("replication: local origin %x has an unpublished mutation at seq %d", origin, s.pendingLocalMutation.mutation.GetSeq()))
	}
	if m.GetSeq()-committed > maxPendingSeqGap {
		return result, connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("replication: origin %x seq gap exceeds %d", origin, maxPendingSeqGap))
	}
	if queued {
		var same bool
		if prev.receipt == nil && receipt == nil {
			same, err = s.sameQueuedGraphOriginal(prev.mutation, m)
			if err != nil {
				return result, err
			}
		} else {
			same = sameReceiptMutationIntent(prev.receipt, receipt)
		}
		if !same || !sameAdmittedRelayProof(prev.original, original) {
			return result, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("replication: conflicting mutation for origin %x seq %d", origin, m.GetSeq()))
		}
		// Exact retransmission can supply fresh authenticated hop authority.
		prev.original = original
	} else {
		size := proto.Size(m)
		if original != nil {
			size += pendingRelayProofBytes
		}
		mixed, _ := receipt.(*graphMutationEnvelope)
		if mixed != nil {
			size = mixedPendingCharge(size, len(mixed.Receipts))
		}
		future := m.GetSeq()-committed > 1
		if !s.canAdmitPendingMutation(size, future) {
			return result, connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("replication: pending mutation buffer full"))
		}
		pending := &pendingMutation{receipt: receipt, original: original, size: size}
		// Mixed receipts already own a conservative pending byte charge
		// for their intent, receiver WAL, and ordinal postimages.
		if mixed == nil {
			if err := s.preparePendingMutationStructure(m, pending, future); err != nil {
				return result, connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("replication: pending mutation structure: %w", err))
			}
		}
		if receipt == nil {
			pending.mutation = cloneQueuedMutation(m)
		} else {
			// The decoded envelope owns the original Receipt intent. Its
			// Origin and sequence are the queue key; only the admitted HLC
			// is needed separately when the predecessor arrives.
			if mixed != nil {
				mixed.detachOriginals()
			}
			pending.receiptStamp = hlcFromProto(m.GetHlc())
		}
		if queue == nil {
			queue = make(map[uint64]*pendingMutation)
			if s.pendingMutations == nil {
				s.pendingMutations = make(map[hlc.NodeID]map[uint64]*pendingMutation)
			}
			s.pendingMutations[origin] = queue
		}
		queue[m.GetSeq()] = pending
		s.pendingCount++
		s.pendingBytes += size
		s.pendingFutureStructure += pending.futureStructure
		if pending.directFrontier {
			s.pendingDirectFrontier = pending
		} else {
			s.pendingDirectStructure += pending.directStructure
		}
	}
	result.released, err = s.drainRemoteOriginFrom(ctx, origin, committed)
	return result, err
}

func (s *Executor) sameQueuedGraphOriginal(queued, proposed *pb.Mutation) (bool, error) {
	if s.runtime == nil || s.runtime.tarp == nil || !s.runtime.tarp.requiresOriginRecovery() {
		return proto.Equal(queued, proposed), nil
	}
	budget := s.runtime.tarp.relayDeliveryBudget.raw
	if !budget.TryAcquire(relayOriginalCompareBytes) {
		return false, connect.NewError(connect.CodeResourceExhausted, errRelayDeliveryBudget)
	}
	defer budget.Release(relayOriginalCompareBytes)
	return compareGraphOriginal(queued, proposed)
}

// proto.Clone normalizes nil elements in repeated message fields into empty
// messages. A nil slot is significant to the batch replay code (it must be
// skipped, including for ContribID's wire index), so restore those slots on
// the private queued copy before it reaches the graph or relay log.
func cloneQueuedMutation(m *pb.Mutation) *pb.Mutation {
	copy := proto.Clone(m).(*pb.Mutation)
	switch source := m.GetOp().GetOp().(type) {
	case *pb.MutationOp_PutVertices:
		for i, item := range source.PutVertices.GetVertices() {
			if item == nil {
				copy.GetOp().GetPutVertices().Vertices[i] = nil
			}
		}
	case *pb.MutationOp_AddEdges:
		for i, item := range source.AddEdges.GetEdges() {
			if item == nil {
				copy.GetOp().GetAddEdges().Edges[i] = nil
			}
		}
	case *pb.MutationOp_PutEdges:
		for i, item := range source.PutEdges.GetEdges() {
			if item == nil {
				copy.GetOp().GetPutEdges().Edges[i] = nil
			}
		}
	case *pb.MutationOp_DeleteEdges:
		for i, item := range source.DeleteEdges.GetEdges() {
			if item == nil {
				copy.GetOp().GetDeleteEdges().Edges[i] = nil
			}
		}
	case *pb.MutationOp_ReplicatedPutVertices:
		for i, item := range source.ReplicatedPutVertices.GetEntries() {
			if item == nil {
				copy.GetOp().GetReplicatedPutVertices().Entries[i] = nil
			}
		}
	case *pb.MutationOp_ReplicatedPutEdges:
		for i, item := range source.ReplicatedPutEdges.GetEntries() {
			if item == nil {
				copy.GetOp().GetReplicatedPutEdges().Entries[i] = nil
			}
		}
	}
	return copy
}

func zeroNodeID(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

// drainRemoteOrigin commits one contiguous prefix. A definitely refused
// staged Vertex write leaves the Original unapplied. An already applied
// effect keeps its repair owner. The next delivery retries that sequence.
func (s *Executor) drainRemoteOrigin(ctx context.Context, origin hlc.NodeID) error {
	if len(s.pendingMutations[origin]) == 0 {
		return nil
	}
	committed, err := s.remoteOriginAtPublicationCut(ctx, origin)
	if err != nil {
		return err
	}
	_, err = s.drainRemoteOriginFrom(ctx, origin, committed)
	return err
}

// The writer owns this origin's frontier through the entire drain. Each
// successful graph or receipt publication commits the next contiguous row.
func (s *Executor) drainRemoteOriginFrom(ctx context.Context, origin hlc.NodeID, committed uint64) (uint64, error) {
	queue := s.pendingMutations[origin]
	var released uint64
	for seq := committed + 1; seq != 0 && len(queue) > 0; seq++ {
		if err := ctx.Err(); err != nil {
			return released, rpcwire.ContextError(err)
		}
		pending := queue[seq]
		if pending == nil {
			return released, nil
		}
		if pending.receipt != nil {
			opName, err := s.commitReplicatedReceipt(ctx, origin, seq, pending.receiptStamp, pending)
			if pending.released {
				released++
			}
			if err != nil {
				return released, err
			}
			if s.onReplicationApply != nil {
				s.onReplicationApply(opName)
			}
			s.dropPending(origin, seq)
			queue = s.pendingMutations[origin]
			continue
		}
		m := pending.mutation
		if err := s.commitRemoteGraphOrigin(ctx, origin, seq, pending); err != nil {
			return released, err
		}
		pending.released = true
		released++
		if s.ledger != nil {
			if err := s.clock.RestoreFloor(hlcFromProto(m.GetHlc())); err != nil {
				s.receiptOriginCutMu.Lock()
				s.markReceiptCommitFaultLocked()
				s.receiptOriginCutMu.Unlock()
				return released, connect.NewError(connect.CodeInternal, fmt.Errorf("replication: durable origin clock floor: %w", err))
			}
		} else if s.clock != nil && (s.runtime == nil || s.runtime.tarp == nil) {
			s.clock.Update(hlcFromProto(m.GetHlc()))
		}
		if s.onReplicationApply != nil {
			s.onReplicationApply(pending.opName)
		}
		s.dropPending(origin, seq)
		queue = s.pendingMutations[origin]
	}
	return released, nil
}

// The ordinary peer drain owns one admitted cut per operation. Later queued
// entries begin only after the previous entry's ring and Origin release.
func (s *Executor) commitRemoteGraphOrigin(ctx context.Context, origin hlc.NodeID, seq uint64, pending *pendingMutation) error {
	if err := s.admitOriginWrite(ctx, origin, seq-1, !pending.applied); err != nil {
		return err
	}
	defer s.replicationCutMu.closeAdmittedOrigin()
	if err := s.verifyLocalHistoryCoverage(ctx, origin, seq, pending); err != nil {
		return err
	}
	m := pending.mutation
	storedOperation := ""
	ts := hlcFromProto(m.GetHlc())
	if !pending.applied {
		if err := s.checkOwnedVertexAbsenceEdgeEndpoints(m); err != nil {
			return err
		}
		if err := s.checkReceiptEdgePutCut(m); err != nil {
			return err
		}
		if s.ledger != nil {
			if _, err := s.checkDurableGraphMutationPreflight(m); err != nil {
				return connect.NewError(connect.CodeInvalidArgument,
					fmt.Errorf("replication durable queued preflight for origin %x seq %d: %w", origin, seq, err))
			}
			if err := s.validateDurableRemoteHLC(ts); err != nil {
				return err
			}
			if err := s.checkReceiptEdgeAddCut(m); err != nil {
				return err
			}
			if err := s.checkReceiptEdgeDeleteCut(m); err != nil {
				return err
			}
		}
		vertexGraph, err := s.replicatedSparseReceiptVertexGraphLocked(m)
		if err != nil {
			return err
		}
		if s.ledger != nil {
			if err := s.persistDurableRemoteClockHighWater(ts); err != nil {
				return err
			}
		}
		if vertexGraph != nil {
			storedOperation, err = s.commitReplicatedSparseReceiptVertex(ctx, vertexGraph, m)
		} else {
			storedOperation, err = s.commitReplicatedGraphOnlyVertex(ctx, m)
		}
		if storedOperation == "" && err == nil {
			switch m.GetOp().GetOp().(type) {
			case *pb.MutationOp_PutEdge, *pb.MutationOp_PutEdges, *pb.MutationOp_ReplicatedPutEdges:
				storedOperation, err = s.commitReplicatedStoredEdgePuts(ctx, pending)
			case *pb.MutationOp_AddEdge, *pb.MutationOp_AddEdges:
				storedOperation, err = s.commitReplicatedStoredAdd(ctx, pending)
			default:
				storedOperation, err = s.commitReplicatedStoredDelete(ctx, pending)
			}
		}
		if err != nil {
			return err
		}
		if storedOperation == "" {
			if s.requiresNativeGraphStage() {
				return publicationGapError()
			}
			if err := s.applyQueuedGraphMutation(ctx, origin, seq, pending); err != nil {
				return err
			}
		} else {
			pending.opName = storedOperation
		}
	}
	if storedOperation == "" {
		var prepared *tarpOriginWALAttempt
		if s.log != nil {
			if err := s.verifyPendingOriginBeforeRepair(ctx, pending); err != nil {
				return err
			}
			var err error
			prepared, err = s.appendGraphLog(pending.walOp, ts)
			if err != nil {
				s.markGraphWALPublicationFault(pending, err)
				return connect.NewError(connect.CodeUnavailable, fmt.Errorf("replication: relay log append for origin %x seq %d: %w", origin, seq, err))
			}
		}
		if !s.releaseGraphFirstOrigin(origin, seq, ts, prepared) {
			return connect.NewError(connect.CodeInternal, fmt.Errorf("replication: noncontiguous publication for origin %x seq %d", origin, seq))
		}
	}
	return nil
}

func (s *Executor) applyQueuedGraphMutation(ctx context.Context, origin hlc.NodeID, seq uint64, pending *pendingMutation) error {
	result, err := s.applyOwnedMutationGraph(ctx, pending.mutation)
	if err != nil {
		if isAnyGraphAdd(pending.mutation) && errors.Is(err, errReceiptEdgeAddPreimage) {
			return connect.NewError(connect.CodeUnavailable, err)
		}
		if s.ledger != nil {
			s.receiptOriginCutMu.Lock()
			s.markReceiptCommitFaultLocked()
			s.receiptOriginCutMu.Unlock()
			return connect.NewError(connect.CodeInternal,
				fmt.Errorf("replication: durable graph apply failed after preflight and clock persistence: %w", err))
		}
		return err
	}
	if result.opName == "" {
		if s.ledger != nil {
			s.receiptOriginCutMu.Lock()
			s.markReceiptCommitFaultLocked()
			s.receiptOriginCutMu.Unlock()
			return connect.NewError(connect.CodeInternal,
				fmt.Errorf("replication: durable graph apply produced no effect after preflight and clock persistence for origin %x seq %d", origin, seq))
		}
		s.dropPending(origin, seq)
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("replication: mutation origin %x seq %d has no applicable op", origin, seq))
	}
	pending.applied = true
	pending.opName = result.opName
	pending.walOp = result.walOp
	return nil
}

func (s *Executor) persistDurableRemoteClockHighWater(ts hlc.Timestamp) error {
	tx, err := s.ledger.store.Begin(time.Unix(0, ts.WallNs))
	if err != nil {
		return receiptStoreError(err)
	}
	tx.Abort()
	return nil
}

func (s *Executor) validateDurableRemoteHLC(ts hlc.Timestamp) error {
	if s.ledger == nil {
		return nil
	}
	if s.clock == nil {
		return connect.NewError(connect.CodeInternal, errors.New("replication: durable runtime clock is unavailable"))
	}
	if ts.WallNs <= 0 {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("replication: durable remote HLC wall time must be positive"))
	}
	if time.Unix(0, ts.WallNs).After(s.remoteValidationWall().Add(hlc.DefaultMaxSkew)) {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("replication: durable remote HLC exceeds maximum clock skew"))
	}
	return nil
}

func (s *Executor) dropPending(origin hlc.NodeID, seq uint64) {
	queue := s.pendingMutations[origin]
	if pending := queue[seq]; pending != nil {
		delete(queue, seq)
		if s.pendingGraphOwners[origin] == pending {
			delete(s.pendingGraphOwners, origin)
			if len(s.pendingGraphOwners) == 0 {
				s.pendingGraphOwners = nil
			}
		}
		s.pendingCount--
		s.pendingBytes -= pending.size
		s.pendingFutureStructure -= pending.futureStructure
		if s.pendingDirectFrontier == pending {
			s.pendingDirectFrontier = nil
		} else {
			s.pendingDirectStructure -= pending.directStructure
		}
		s.clearPublicationFault(pending)
	}
	if len(queue) == 0 {
		delete(s.pendingMutations, origin)
	}
}
