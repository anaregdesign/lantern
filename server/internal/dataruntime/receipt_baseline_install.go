package dataruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"math"
	"sort"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

type receiptBaselineInstallFaultPoint string

const (
	receiptBaselineAfterStageBeforeFinalCut receiptBaselineInstallFaultPoint = "after-stage-before-final-cut"
	receiptBaselineAfterMarkerBeforePublish receiptBaselineInstallFaultPoint = "after-marker-before-publish"
	receiptBaselineAfterPublish             receiptBaselineInstallFaultPoint = "after-baseline-publish"
	receiptBaselineInstallMaxAttempts                                        = 3
)

var (
	errReceiptBaselineInstallDrift    = errors.New("service: receipt baseline install state drifted")
	errReceiptBaselineSelectedRebuild = errors.New("service: selected receipt baseline requires reopen after Graph rebuild failure")
)

// InstallReceiptBaseline validates a detached combined receipt capture and installs
// it into this executor's identity-stable runtime objects. It is a private
// in-process composition primitive; no public receipt RPC calls it.
func (s *Executor) InstallReceiptBaseline(ctx context.Context, capture ReceiptWholeStateCapture) error {
	return s.installReceiptBaseline(ctx, capture, BorrowedGraphFrames)
}

// InstallOwnedReceiptBaseline consumes the private frames decoded from a
// sealed native Snapshot. The caller keeps the borrowed receipt sources
// open until the install returns.
func (s *Executor) InstallOwnedReceiptBaseline(ctx context.Context, capture ReceiptWholeStateCapture) error {
	return s.installReceiptBaseline(ctx, capture, OwnedGraphFrames)
}

func (s *Executor) installReceiptBaseline(
	ctx context.Context,
	capture ReceiptWholeStateCapture,
	ownership ReceiptBaselineGraphOwnership,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil || s.runtime == nil || s.runtime.receipt == nil ||
		s.runtime.tarp == nil || s.runtime.receipt.baselineCodec == nil ||
		s.runtime.receipt.operationAdmission == nil ||
		s.cache != s.runtime.graph || s.log != s.runtime.log ||
		s.clock != s.runtime.clock || s.origins != s.runtime.origins ||
		s.ledger != s.runtime.receipt.receiptLedger {
		return errors.New("service: durable baseline install requires the exact certified runtime")
	}
	ctx, err := s.admitAuthorSnapshot(ctx)
	if err != nil {
		return err
	}
	receiptRuntime := s.runtime.receipt
	releaseAdmission, err := receiptRuntime.operationAdmission.acquireExclusive(ctx)
	if err != nil {
		return err
	}
	defer releaseAdmission()
	if err := s.withExclusiveCommittedView(func() error { return nil }); err != nil {
		return err
	}
	installPolicy := receiptRuntime.policy
	stopped := s.stoppedAuthorSelection(ctx)
	if stopped != nil && stopped.receiptHandoff() {
		if stopped.successorReceipt == nil || ownership != OwnedGraphFrames || capture.GraphSource == nil {
			return errAuthorHistoryProof
		}
		installPolicy = *stopped.successorReceipt
	}
	if capture.Policy.Epoch != installPolicy.Epoch {
		return fmt.Errorf("%w: baseline epoch mismatch", errReceiptBaselineMarker)
	}
	policyStore, err := mutationreceipt.New(installPolicy)
	if err != nil {
		return fmt.Errorf("service: baseline runtime policy: %w", err)
	}
	if capture.Receipts.Epoch != installPolicy.Epoch ||
		capture.Receipts.PolicyFingerprint != policyStore.PolicyFingerprint() {
		return fmt.Errorf("%w: baseline policy mismatch", errReceiptBaselineMarker)
	}

	incoming, graphFrames, err := receiptRuntime.baselineCodec.StageReceiptBaselineCapture(
		ctx,
		capture,
		ownership,
		installPolicy,
		receiptRuntime.defaultTTL,
		s.runtime.configureGraphCandidate,
	)
	if err != nil {
		return fmt.Errorf("service: validate receipt baseline: %w", err)
	}
	if incoming == nil || (incoming.Graph == nil) == (incoming.PrepareGraph == nil) || incoming.Policy.Epoch != installPolicy.Epoch {
		return fmt.Errorf("%w: incomplete or mismatched baseline candidate", errReceiptBaselineMarker)
	}
	if incoming.RetiredSource != capture.RetiredSource || (incoming.RetiredSource != nil && incoming.PrepareGraph == nil) {
		return fmt.Errorf("%w: baseline retired source differs from the native cut", errReceiptBaselineMarker)
	}
	if incoming.ActiveSource != capture.ActiveSource || (incoming.ActiveSource != nil && incoming.PrepareGraph == nil) {
		return fmt.Errorf("%w: baseline active source differs from the native cut", errReceiptBaselineMarker)
	}
	if incoming.OriginSource != capture.OriginSource ||
		(incoming.OriginSource != nil && (incoming.PrepareGraph == nil ||
			!s.runtime.tarp.requiresOriginRecovery() || len(incoming.Origins) != 0 ||
			!incoming.OriginSource.MatchesGraph(capture.GraphSource))) {
		return fmt.Errorf("%w: baseline Origin source differs from the native cut", errReceiptBaselineMarker)
	}
	incomingReceipts := capture.Receipts
	if incoming.PrepareGraph != nil {
		if capture.GraphSource == nil || ownership != OwnedGraphFrames {
			return fmt.Errorf("%w: prepared graph requires a verified native source", errReceiptBaselineMarker)
		}
		if incoming.NamespaceFormat != s.runtime.DataNamespaceFormat() {
			return fmt.Errorf("%w: prepared graph namespace mismatch", errReceiptBaselineMarker)
		}
		if incoming.Receipts != nil {
			return fmt.Errorf("%w: prepared graph requires owned active receipt rows", errReceiptBaselineMarker)
		}
		if incomingReceipts.Receipts == nil {
			incomingReceipts.Receipts = []mutationreceipt.Receipt{}
		}
	} else {
		if incoming.Receipts == nil || incoming.Receipts.PolicyFingerprint() != policyStore.PolicyFingerprint() {
			return fmt.Errorf("%w: incomplete or mismatched baseline candidate", errReceiptBaselineMarker)
		}
		incomingReceipts, err = incoming.Receipts.Snapshot()
		if err != nil {
			return fmt.Errorf("service: snapshot baseline receipt candidate: %w", err)
		}
	}
	if incoming.Retired.ClockHighWaterMillis != incomingReceipts.ClockHighWaterMillis {
		return fmt.Errorf("%w: active and retired baseline high-water differs", errReceiptBaselineMarker)
	}
	for attempt := 0; attempt < receiptBaselineInstallMaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		observed, prepared, err := s.prepareReceiptBaselineAttempt(
			ctx,
			receiptRuntime,
			incoming,
			incomingReceipts,
			graphFrames,
			capture.GraphSource,
		)
		if err != nil {
			return err
		}
		spool := prepared.capture.RetiredSpool
		var cleanupErr error
		err = func() error {
			defer func() { cleanupErr = spool.Close() }()
			digest, size, err := receiptRuntime.baselineCodec.DigestCombinedReceiptBaseline(ctx, prepared.capture)
			if err != nil {
				return fmt.Errorf("service: identify combined receipt baseline: %w", err)
			}
			stage, err := s.stageTarpReceiptBaseline(ctx, prepared)
			if err != nil {
				return receiptBaselineGraphStageError(ctx, err)
			}
			defer stage.projection.target.Abort()
			defer stage.origins.closeRecovery()
			// Only the retired witness is needed for the final cut.
			if err := spool.Close(); err != nil {
				return fmt.Errorf("service: close retired Receipt spool: %w", err)
			}
			if err := receiptRuntime.injectInstallFault(receiptBaselineAfterStageBeforeFinalCut); err != nil {
				return err
			}
			return s.commitReceiptBaselineAttempt(ctx, receiptRuntime, observed, prepared, size, digest, stage)
		}()
		if cleanupErr != nil {
			return errors.Join(err, fmt.Errorf("service: close retired Receipt spool: %w", cleanupErr))
		}
		if err == nil {
			return nil
		}
		if errors.Is(err, errReceiptBaselineSelectedRebuild) || !errors.Is(err, errReceiptBaselineInstallDrift) {
			return err
		}
	}
	return fmt.Errorf("%w after %d attempts", errReceiptBaselineInstallDrift, receiptBaselineInstallMaxAttempts)
}

type receiptBaselineInstallObservation struct {
	receiptIdentity     tarpReceiptIdentity
	origins             receiptBaselineOriginObservation
	hasActive           bool
	hasRetired          bool
	pristineClockRebase bool
}

type preparedReceiptBaselineAttempt struct {
	capture       ReceiptWholeStateCapture
	candidate     *ReceiptBaselineCandidate
	activeWitness tarpActiveReceiptWitness
}

func (s *Executor) pristineReceiptBaselineReceiver(
	ctx context.Context,
	receiptRuntime *receiptServingRuntime,
	observed receiptBaselineInstallObservation,
	view *graphstore.ReadView,
) (bool, error) {
	if receiptRuntime.committedBaseline != ([32]byte{}) ||
		observed.hasActive || observed.hasRetired ||
		observed.origins.count != 0 {
		return false, nil
	}
	if _, committed := s.log.LastSeq(); committed {
		return false, nil
	}
	length, _, evicted := s.runtime.MutationLogStats()
	if length != 0 || evicted != 0 {
		return false, nil
	}
	return emptyReceiptGraph(ctx, s.runtime.graph, view)
}

func emptyReceiptGraph(ctx context.Context, graph *graphcache.GraphCache[string, *pb.Vertex], view *graphstore.ReadView) (bool, error) {
	if err := graph.StorageError(); err != nil {
		return false, err
	}
	terms, documents := graph.SearchIndexStats()
	causal := graph.CausalMetadataStats()
	if graph.VertexCount() != 0 || graph.EdgeCount() != 0 || graph.VertexHLCCount() != 0 ||
		terms != 0 || documents != 0 || causal.VertexEntries != 0 || causal.EdgeEntries != 0 {
		return false, nil
	}
	cut := view.Rows()
	empty, err := cut.EmptyGraph(ctx)
	if err != nil || !empty {
		return empty, err
	}
	// Retired D4 witnesses live outside the Graph row domain.
	for _, err := range cut.RetiredD4Cells(ctx) {
		return false, err
	}
	err = ctx.Err()
	return err == nil, err
}

func (s *Executor) prepareReceiptBaselineAttempt(
	ctx context.Context,
	receiptRuntime *receiptServingRuntime,
	incoming *ReceiptBaselineCandidate,
	incomingReceipts mutationreceipt.Snapshot,
	graphFrames []*pb.SnapshotResponse,
	graphSource ReceiptBaselineGraphSource,
) (receiptBaselineInstallObservation, preparedReceiptBaselineAttempt, error) {
	var observed receiptBaselineInstallObservation
	stopped := s.stoppedAuthorSelection(ctx)
	rotateReceipt := stopped != nil && stopped.receiptHandoff()
	var view *graphstore.ReadView
	defer func() {
		if view != nil {
			_ = view.Close()
		}
	}()
	var table *tarpReceiptTable
	err := s.withExclusiveCommittedView(func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		s.receiptOriginCutMu.Lock()
		defer s.receiptOriginCutMu.Unlock()
		err := receiptRuntime.store.WithClock(func(highWater int64) error {
			var err error
			view, table, observed.receiptIdentity, err = s.runtime.tarp.pinReceiptTable(ctx, receiptRuntime, highWater)
			return err
		})
		if err != nil {
			return fmt.Errorf("service: certify current Tarp receipt state: %w", err)
		}
		originCut := s.publishedOriginsOn(view)
		observed.origins, err = s.verifyReceiptBaselineOrigins(ctx, originCut, nil, incoming.Origins, incoming.OriginSource)
		if err != nil {
			return err
		}
		if !rotateReceipt && incomingReceipts.ClockHighWaterMillis < observed.receiptIdentity.cut.highWater {
			observed.pristineClockRebase, err = s.pristineReceiptBaselineReceiver(ctx, receiptRuntime, observed, view)
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return receiptBaselineInstallObservation{}, preparedReceiptBaselineAttempt{}, err
	}
	if rotateReceipt {
		if view.Generation != stopped.before.Generation || view.Revision != stopped.before.Revision ||
			stopped.successorReceipt == nil || incoming.PrepareGraph == nil || graphSource == nil {
			return receiptBaselineInstallObservation{}, preparedReceiptBaselineAttempt{}, errAuthorHistoryProof
		}
		donor := ReceiptWholeStateCapture{
			Policy: incoming.Policy, Graph: graphFrames, GraphSource: graphSource,
			Receipts: incomingReceipts, ActiveSource: incoming.ActiveSource,
			Retired: incoming.Retired, RetiredSource: incoming.RetiredSource,
			Origins: incoming.Origins, OriginSource: incoming.OriginSource,
		}
		candidate, err := prepareStoppedReceiptHandoff(ctx, s.runtime.tarp.db, table, *stopped.successorReceipt,
			stopped.receiptWitness.Candidate.HighWaterMillis, &donor)
		if err != nil {
			return receiptBaselineInstallObservation{}, preparedReceiptBaselineAttempt{}, err
		}
		return observed, preparedReceiptBaselineAttempt{
			capture: candidate, candidate: incoming,
			activeWitness: tarpActiveReceiptWitness{
				epoch: candidate.Receipts.Epoch, policy: candidate.Receipts.PolicyFingerprint,
				highWater: candidate.Receipts.ClockHighWaterMillis,
			},
		}, nil
	}
	dominance, stop := newReceiptBaselineDominance(incomingReceipts.ClockHighWaterMillis,
		receiptBaselineActiveRows(ctx, incomingReceipts, incoming.ActiveSource))
	defer stop()
	// Validate and compare against the same pin selected under the publication
	// cut. Replaying the sealed file does not require that lock.
	if err := table.scanCertified(ctx, func(policy tarpReceiptPolicy, row mutationreceipt.Receipt) error {
		if policy.Epoch != receiptRuntime.epoch {
			observed.hasRetired = true
			return nil
		}
		observed.hasActive = true
		return dominance.retain(row)
	}); err != nil {
		return receiptBaselineInstallObservation{}, preparedReceiptBaselineAttempt{}, fmt.Errorf("service: certify current receipt evidence: %w", err)
	}
	// A partial comparison may end before the final signed receipt's
	// checksum. Certify the entire replay before accepting dominance.
	if err := dominance.finish(); err != nil {
		return receiptBaselineInstallObservation{}, preparedReceiptBaselineAttempt{}, err
	}
	effectiveHighWater := incomingReceipts.ClockHighWaterMillis
	if effectiveHighWater < observed.receiptIdentity.cut.highWater {
		if !observed.pristineClockRebase || observed.hasActive || observed.hasRetired {
			return receiptBaselineInstallObservation{}, preparedReceiptBaselineAttempt{},
				fmt.Errorf("%w: active receipt high-water would move backward", mutationreceipt.ErrRetiredCatalogClockRollback)
		}
		// Rebase the receiver's receipt clock while preserving the sender's graph and origin cutoffs.
		effectiveHighWater = observed.receiptIdentity.cut.highWater
	}
	activeConfig := receiptRuntime.policy
	activeConfig.ClockHighWater = time.UnixMilli(effectiveHighWater)
	// The codec already validated the incoming Store. At the same
	// high-water its detached snapshot is the canonical active section.
	active := incomingReceipts
	if incoming.ActiveSource == nil && effectiveHighWater != incomingReceipts.ClockHighWaterMillis {
		policy := activeConfig
		policy.ClockHighWater = incomingReceipts.ClockHighWater()
		if err := mutationreceipt.ValidateCanonicalSnapshot(policy, incomingReceipts); err != nil {
			return receiptBaselineInstallObservation{}, preparedReceiptBaselineAttempt{}, err
		}
		// Within one epoch, canonical operation IDs are ordered by issue time
		// and their common retention makes expired rows a prefix.
		firstLive := sort.Search(len(active.Receipts), func(i int) bool {
			return active.Receipts[i].DeadlineMillis > effectiveHighWater
		})
		active.Receipts = active.Receipts[firstLive:]
	}
	active.ClockHighWaterMillis = effectiveHighWater
	if dominance.missing {
		return receiptBaselineInstallObservation{}, preparedReceiptBaselineAttempt{}, mutationreceipt.ErrSnapshotDoesNotDominate
	}
	activeRows := receiptBaselineActiveRows(ctx, active, nil)
	if incoming.ActiveSource != nil {
		activeRows = incoming.ActiveSource.rowsAt(ctx, effectiveHighWater)
	}
	activeWitness, err := witnessActiveReceiptBaseline(activeConfig, active, activeRows)
	if err != nil {
		return receiptBaselineInstallObservation{}, preparedReceiptBaselineAttempt{}, err
	}
	var retiredSpool *RetiredBaselineSpool
	retiredSnapshot := mutationreceipt.RetiredCatalogSnapshot{
		Version: 1, ClockHighWaterMillis: effectiveHighWater, Epochs: []mutationreceipt.RetiredEpochSnapshot{},
	}
	if observed.hasRetired || incoming.RetiredSource != nil || len(incoming.Retired.Epochs) != 0 {
		retiredSpool, err = spoolRetiredBaselineUnion(ctx, s.runtime.tarp.db, receiptRuntime.policy, effectiveHighWater, incoming.Retired, incoming.RetiredSource, table)
	} else {
		err = validateTarpRetiredReceiptState(receiptRuntime.policy, incoming.Retired)
	}
	if err != nil {
		return receiptBaselineInstallObservation{}, preparedReceiptBaselineAttempt{}, fmt.Errorf("service: union retired receipt catalogs: %w", err)
	}
	var activeSource *SealedActiveReceiptSource
	if incoming.ActiveSource != nil {
		activeSource = incoming.ActiveSource.atClock(active, activeWitness.count)
	}
	activeConfig.ClockHighWater = time.UnixMilli(active.ClockHighWaterMillis)
	return observed, preparedReceiptBaselineAttempt{
		capture: ReceiptWholeStateCapture{
			Policy:       activeConfig,
			Graph:        graphFrames,
			GraphSource:  graphSource,
			Receipts:     active,
			ActiveSource: activeSource,
			Retired:      retiredSnapshot,
			RetiredSpool: retiredSpool,
			Origins:      incoming.Origins,
			OriginSource: incoming.OriginSource,
		},
		candidate:     incoming,
		activeWitness: activeWitness,
	}, nil
}

type receiptBaselineDominance struct {
	highWater int64
	next      func() (struct{}, error, bool)
	row       mutationreceipt.Receipt
	missing   bool
}

func newReceiptBaselineDominance(highWater int64, rows iter.Seq2[mutationreceipt.Receipt, error]) (*receiptBaselineDominance, func()) {
	d := &receiptBaselineDominance{highWater: highWater}
	// Pull only a signal: Pull2 retains its last yield while the next row decodes.
	next, stop := iter.Pull2(func(yield func(struct{}, error) bool) {
		for row, err := range rows {
			d.row = row
			if !yield(struct{}{}, err) || err != nil {
				return
			}
		}
	})
	d.next = next
	return d, stop
}

func (d *receiptBaselineDominance) take() (mutationreceipt.Receipt, error, bool) {
	_, err, ok := d.next()
	row := d.row
	d.row = mutationreceipt.Receipt{}
	return row, err, ok
}

// The selected scan visits strictly increasing IDs. Once a row matches, no
// later comparison can use it; a missing or different row ends comparisons.
func (d *receiptBaselineDominance) retain(receipt mutationreceipt.Receipt) error {
	if d.missing || receipt.DeadlineMillis <= d.highWater {
		return nil
	}
	for {
		row, err, ok := d.take()
		if err != nil {
			return err
		}
		if !ok || bytes.Compare(row.ID[:], receipt.ID[:]) >= 0 {
			d.missing = !ok || !sameReceiptWALDecision(row, receipt)
			return nil
		}
	}
}

func (d *receiptBaselineDominance) finish() error {
	for {
		if _, err, ok := d.take(); !ok || err != nil {
			return err
		}
	}
}

type tarpActiveReceiptWitness struct {
	epoch     mutationreceipt.Epoch
	policy    [32]byte
	highWater int64
	count     uint64
	bytes     uint64
	digest    [32]byte
}

func (c tarpReceiptCut) activeWitness() tarpActiveReceiptWitness {
	return tarpActiveReceiptWitness{c.epoch, c.policy, c.highWater, c.count, c.bytes, c.digest}
}

func witnessActiveReceiptBaseline(policy mutationreceipt.Config, candidate mutationreceipt.Snapshot, rows iter.Seq2[mutationreceipt.Receipt, error]) (tarpActiveReceiptWitness, error) {
	cut := tarpReceiptCut{epoch: candidate.Epoch, policy: candidate.PolicyFingerprint, highWater: candidate.ClockHighWaterMillis}
	for receipt, err := range rows {
		if err != nil {
			return tarpActiveReceiptWitness{}, err
		}
		raw, err := encodeTarpReceipt(receipt)
		if err != nil {
			return tarpActiveReceiptWitness{}, err
		}
		if err := cut.addActiveReceipt(policy, receipt, sha256.Sum256(raw)); err != nil {
			return tarpActiveReceiptWitness{}, err
		}
	}
	return cut.activeWitness(), nil
}

func (s *Executor) commitReceiptBaselineAttempt(
	ctx context.Context,
	receiptRuntime *receiptServingRuntime,
	observed receiptBaselineInstallObservation,
	prepared preparedReceiptBaselineAttempt,
	size uint64,
	digest [32]byte,
	tarpInstall *tarpReceiptInstall,
) error {
	var selectedRebuildErr error
	err := s.withExclusiveCommittedView(func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		s.receiptOriginCutMu.Lock()
		defer s.receiptOriginCutMu.Unlock()
		var view *graphstore.ReadView
		defer func() {
			if view != nil {
				_ = view.Close()
			}
		}()
		var currentReceiptIdentity tarpReceiptIdentity
		if err := s.ledger.store.WithClock(func(highWater int64) error {
			var err error
			view, err = s.runtime.tarp.db.Read()
			if err != nil {
				return err
			}
			state, err := readTarpReceiptCut(view.Snapshot, view.Generation)
			if err != nil {
				return err
			}
			currentReceiptIdentity, err = certifiedTarpReceiptIdentity(view, state, receiptRuntime, highWater)
			return err
		}); err != nil {
			return fmt.Errorf("service: identify final Tarp receipt cut: %w", err)
		}
		if currentReceiptIdentity != observed.receiptIdentity {
			return errReceiptBaselineInstallDrift
		}
		if observed.pristineClockRebase {
			pristine, err := s.pristineReceiptBaselineReceiver(ctx, receiptRuntime, observed, view)
			if err != nil {
				return err
			}
			if !pristine {
				return errReceiptBaselineInstallDrift
			}
		}
		if _, err := s.verifyReceiptBaselineOrigins(ctx, s.publishedOriginsOn(view), &observed.origins, prepared.capture.Origins, prepared.capture.OriginSource); err != nil {
			return err
		}
		// The final proof consumed this view. The exclusive publication cut
		// stays held, and the marker owns its own prior Origin pin.
		if err := view.Close(); err != nil {
			return fmt.Errorf("service: close final receipt baseline proof: %w", err)
		}
		view = nil
		rotatedGeneration, err := nextReceiptRuntimeGeneration(receiptRuntime.generation)
		if err != nil {
			return err
		}
		// The unchanged selected cut and the staged active witness bind the
		// retained comparison to the rows this generation will publish.
		if tarpInstall.ledger.activeWitness() != prepared.activeWitness {
			return fmt.Errorf("%w: staged active evidence changed after dominance proof", errReceiptBaselineMarker)
		}
		if retired := prepared.capture.RetiredSpool; retired != nil &&
			(tarpInstall.ledger.retiredCount != retired.witness.retiredCount || tarpInstall.ledger.retiredDigest != retired.witness.retiredDigest) {
			return fmt.Errorf("%w: staged retired evidence changed after union", errReceiptBaselineMarker)
		}
		candidateClock := prepared.activeWitness.highWater
		// A stopped handoff leaves this runtime on the predecessor pair.
		// Only a newly opened runtime may serve the selected successor.
		var storeStage *mutationreceipt.SnapshotInstall
		if prepared.activeWitness.epoch == receiptRuntime.epoch {
			storeStage, err = s.ledger.store.BeginExternalClockInstall(candidateClock)
			if err != nil {
				return fmt.Errorf("service: stage receipt Store baseline: %w", err)
			}
			defer storeStage.Abort()
		}

		graphStage, err := tarpInstall.projection.begin(ctx, s.runtime)
		if errors.Is(err, graphstore.ErrGenerationChanged) {
			return errReceiptBaselineInstallDrift
		}
		if err != nil {
			return fmt.Errorf("service: stage graph baseline: %w", err)
		}
		if graphStage == nil {
			return errors.New("service: receipt Snapshot requires a staged graph")
		}
		rebuild := graphStage.selectedRebuild()
		if rebuild != nil {
			defer rebuild.abort()
		} else {
			defer graphStage.abort()
		}
		var originStage *originProjectionStage
		if !s.runtime.tarp.requiresOriginRecovery() {
			originStage = s.origins.stageReceiptOriginProjection(prepared.capture.Origins)
			defer originStage.Abort()
		}
		floor, err := receiptBaselineRestoreFloor(
			prepared.candidate.CutoffHLC,
			candidateClock,
			s.clock.NodeID(),
		)
		if err != nil {
			return err
		}
		clockStage, err := s.clock.BeginRestoreFloor(floor)
		if err != nil {
			return fmt.Errorf("service: stage baseline HLC floor: %w", err)
		}
		defer clockStage.Abort()
		marker := receiptBaselineMarker{
			Format:                 ReceiptBaselineFormatCombined,
			Digest:                 digest,
			Size:                   size,
			Epoch:                  prepared.activeWitness.epoch,
			PolicyFingerprint:      prepared.activeWitness.policy,
			PreviousGeneration:     receiptRuntime.generation,
			RotatedGeneration:      rotatedGeneration,
			SourceLocalCutoff:      prepared.candidate.CutoffLocalSeq,
			ReceiptHighWaterMillis: candidateClock,
			SnapshotHLC:            prepared.candidate.CutoffHLC,
			RestoreFloor:           clockStage.Floor(),
		}
		if err := validateReceiptBaselineMarker(marker); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		defer func() {
			if recovered := recover(); recovered != nil {
				s.markReceiptCommitFaultLocked()
				panic(recovered)
			}
		}()
		release := func(mutationlog.Entry) {
			if fault := receiptRuntime.injectInstallFault(receiptBaselineAfterMarkerBeforePublish); fault != nil {
				panic(fault)
			}
			if storeStage != nil {
				receiptRuntime.generation = rotatedGeneration
				receiptRuntime.committedBaseline = digest
			}
			clockStage.Commit()
			if originStage != nil {
				originStage.Commit()
			}
			graphStage.commit()
			storeStage.Commit()
		}
		err = s.publishTarpReceiptBaseline(ctx, tarpInstall, marker, rebuild, release)
		if err != nil {
			if receiptBaselineCommitRequiresReopen(err) {
				s.markReceiptCommitFaultLocked()
			}
			return fmt.Errorf("service: commit receipt baseline marker: %w", err)
		}
		if rebuild != nil {
			logger := s.logger
			if logger == nil {
				logger = slog.Default()
			}
			logger.Warn("publication fault transition",
				slog.String("event", "snapshot_selected_projection_rebuild_start"),
				slog.String("fault_source", "receipt_baseline"),
				slog.Uint64("generation", tarpInstall.projection.stagedGeneration))
			// The mutation Log has released its lock. Keep the exclusive
			// committed view and the receipt admission through local restore.
			if err := completeSelectedGraphRebuild(rebuild.complete); err != nil {
				s.markReceiptCommitFaultLocked()
				selectedRebuildErr = fmt.Errorf("%w: %w", errReceiptBaselineSelectedRebuild, err)
				return selectedRebuildErr
			}
		}
		if fault := receiptRuntime.injectInstallFault(receiptBaselineAfterPublish); fault != nil {
			panic(fault)
		}
		return nil
	})
	// The committed view prioritizes a newly fenced Graph for ordinary
	// reads. The installer needs the terminal marker outcome for retry.
	if selectedRebuildErr != nil {
		return selectedRebuildErr
	}
	return err
}

func receiptBaselineCommitRequiresReopen(err error) bool {
	var aborted *mutationlog.DefiniteWALAbort
	if errors.As(err, &aborted) {
		return false
	}
	if errors.Is(err, mutationlog.ErrWALIndeterminate) || errors.Is(err, mutationlog.ErrPublicationInterrupted) {
		return true
	}
	// Closed and exhausted logs refuse the new generation before writing.
	return !errors.Is(err, mutationlog.ErrClosed) && !errors.Is(err, mutationlog.ErrSeqExhausted)
}

func nextReceiptRuntimeGeneration(previous [16]byte) ([16]byte, error) {
	for {
		generation, err := newReceiptRuntimeGeneration()
		if err != nil {
			return generation, err
		}
		if generation != previous {
			return generation, nil
		}
	}
}

func receiptBaselineRestoreFloor(snapshot hlc.Timestamp, highWaterMillis int64, nodeID hlc.NodeID) (hlc.Timestamp, error) {
	if snapshot.WallNs <= 0 || snapshot.NodeID == (hlc.NodeID{}) ||
		highWaterMillis < 0 || highWaterMillis > math.MaxInt64/int64(time.Millisecond) ||
		nodeID == (hlc.NodeID{}) {
		return hlc.Timestamp{}, errReceiptBaselineMarker
	}
	floor := snapshot
	floor.NodeID = nodeID
	if floor.Less(snapshot) {
		switch {
		case floor.Logical < math.MaxUint32:
			floor.Logical++
		case floor.WallNs < math.MaxInt64:
			floor.WallNs++
			floor.Logical = 0
		default:
			return hlc.Timestamp{}, errReceiptBaselineMarker
		}
	}
	clockWall := highWaterMillis * int64(time.Millisecond)
	if floor.WallNs < clockWall {
		floor.WallNs = clockWall
		floor.Logical = 0
	}
	return floor, nil
}

func (r *receiptServingRuntime) injectInstallFault(point receiptBaselineInstallFaultPoint) error {
	if r == nil || r.installFault == nil {
		return nil
	}
	return r.installFault(point)
}
