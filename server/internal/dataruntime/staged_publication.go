package dataruntime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

// stagedPublication holds the service's publication gates from origin
// admission through WAL and visibility release. Each operation defers Abort
// on its own Store and graph stages before staging work. On a panic those
// journals unwind under the gates before leave fences the runtime.
// Graph-first writes and SystemMetadata use their own publication ordering.
type stagedPublication struct {
	service    *Executor
	attempted  bool
	observe    func(context.Context, string)
	local      bool
	originHeld bool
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
	if p.service.publicationFaultCount != 0 || p.service.receiptCommitFaulted {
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
	defer p.releaseCuts()
	if value := recover(); value != nil {
		p.faultOnPanic(value)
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
	classification, prior, err := store.Classify(intents)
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

// Reserve copies each placeholder into the transaction. One immutable sample
// describes the result width and valid initial value for a homogeneous call.
func reserveReceiptResults(store *mutationreceipt.Tx, count int, sample []byte) error {
	results := make([][]byte, count)
	for i := range results {
		results[i] = sample
	}
	return store.Reserve(results)
}

// commit releases already-staged visibility after ring/sequence installation,
// while Log.mu still excludes log readers. Store -> Graph -> origin release
// precedes dispatcher backpressure; the executor publication gates remain held.
// releaseGraph must only release a successfully staged graph transaction.
func (p *stagedPublication) commit(
	op mutationlog.MutationOp,
	ts hlc.Timestamp,
	store *mutationreceipt.Tx,
	releaseGraph func(),
	origin *originRowStage,
	staged ...graphcache.StorageRowWriter[string, *pb.Vertex],
) error {
	p.attempted = true
	release := func(mutationlog.Entry) {
		if store != nil {
			store.Commit()
		}
		releaseGraph()
		origin.Commit()
	}
	var err error
	if p.service.runtime != nil && p.service.runtime.tarp != nil {
		write := func(w mutationlog.WAL, entry mutationlog.Entry) error {
			if w != p.service.runtime.tarp || len(staged) != 1 || staged[0] == nil {
				return &mutationlog.DefiniteWALAbort{Cause: errors.New("Tarp publication requires the exact staged graph and owner")}
			}
			return p.service.runtime.tarp.write(entry, staged[0])
		}
		_, err = p.service.log.CommitPrepared(op, ts, write, release)
	} else {
		_, err = p.service.log.CommitWithPostRingPublication(op, ts, release)
	}
	disposition := classifyPublication(err)
	if disposition.requiresRecovery() {
		p.service.markReceiptCommitFaultLocked()
	}
	return publicationRPCError(err, disposition)
}

type publicationDisposition uint8

const (
	publicationNotApplied publicationDisposition = iota
	publicationPublished
	publicationIndeterminate
	publicationInterrupted
)

// An indeterminate WAL may wrap any sentinel as its cause. Only a direct
// post-WAL interruption proves that the log had a successful write.
func classifyPublication(err error) publicationDisposition {
	switch {
	case err == nil:
		return publicationPublished
	case errors.Is(err, mutationlog.ErrWALIndeterminate):
		return publicationIndeterminate
	case err == mutationlog.ErrPublicationInterrupted:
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
		if errors.Is(err, mutationlog.ErrSeqExhausted) || errors.Is(err, errReceiptEdgeDeleteWALCapacity) ||
			errors.Is(err, errReceiptEdgeContributionDeleteWALCapacity) {
			return connect.NewError(connect.CodeResourceExhausted, err)
		}
	}
	return connect.NewError(connect.CodeUnavailable, err)
}

type stagedGraph interface {
	graphcache.StorageRowWriter[string, *pb.Vertex]
	Commit()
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
// graph. The operation owns its reversible graph plan until the WAL publishes.
// A receiver retains its exact local evidence if the WAL must be retried.
func (p *stagedPublication) publishReceipt(
	ctx context.Context, seq uint64, ts hlc.Timestamp, op receiptMutationEnvelope,
	store *mutationreceipt.Tx, graph stagedGraph, prepare func() error, pending *pendingMutation,
) error {
	p.mark(ctx, "stage_origin")
	origin, ok := p.service.origins.stageNext(ts.NodeID, seq, ts)
	if !ok {
		return connect.NewError(connect.CodeInternal,
			fmt.Errorf("receipt could not stage contiguous origin %x seq %d", ts.NodeID, seq))
	}
	defer origin.Abort()
	if err := ctx.Err(); err != nil {
		return ctxToConnect(err)
	}
	p.mark(ctx, "stage_receipt")
	if err := store.Stage(); err != nil {
		return receiptStoreError(err)
	}
	p.mark(ctx, "check_before_wal")
	if prepare != nil {
		if err := prepare(); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return ctxToConnect(err)
	}
	if pending != nil {
		pending.localReceipt = op
	}
	p.mark(ctx, "publication_enter")
	return p.commit(op, ts, store, graph.Commit, origin, graph)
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
