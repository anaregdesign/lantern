package dataruntime

import (
	"bytes"
	"context"
	"errors"
	"iter"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	"github.com/anaregdesign/tarp"
)

type tarpPublishedOriginCut struct {
	relay        *tarpRelay
	view         *graphstore.ReadView
	relayTip     uint64
	acknowledged *tarpAcknowledgedOrigins
}

// An ordinary or Receipt WAL attempt owns its prior view until the outcome
// is known. Only an uncertain outcome transfers the pin to runtime recovery.
type tarpOriginWALAttempt struct {
	prior            tarpPublishedOriginCut
	historyD4        *pendingMutation // borrows the unapplied peer Original through staging
	historyWall      time.Time
	prepared         tarpAcknowledgedOrigins
	origin           hlc.NodeID
	next             uint64
	previous         originRow
	recoveryPoint    OriginState
	recoveryReserved bool
}

type tarpUncertainOriginCut struct {
	mu     sync.RWMutex
	prior  tarpPublishedOriginCut
	closed bool
}

func (r *tarpRelay) beginOriginWALAttempt(ctx context.Context) (*tarpOriginWALAttempt, error) {
	view, err := r.db.Read()
	if err != nil {
		return nil, &mutationlog.DefiniteWALAbort{Cause: graphReadError(err)}
	}
	witness := r.acknowledgedOrigins.Load()
	if witness == nil {
		_ = view.Close()
		return nil, &mutationlog.DefiniteWALAbort{Cause: errInvalidTarpOriginProof}
	}
	prior := tarpPublishedOriginCut{relay: r, view: view, relayTip: witness.tip, acknowledged: witness}
	if _, err := prior.manifest(ctx); err != nil {
		prior.close()
		return nil, &mutationlog.DefiniteWALAbort{Cause: err}
	}
	return &tarpOriginWALAttempt{prior: prior}, nil
}

func (s *Executor) admitOriginWrite(ctx context.Context, origin hlc.NodeID, previousSeq uint64, newOperation bool) error {
	if s.runtime == nil || s.runtime.tarp == nil {
		return nil
	}
	if s.replicationCutMu.admittedOrigin != nil {
		return connect.NewError(connect.CodeInternal, errors.New("writer already owns an admitted Origin cut"))
	}
	cut, err := s.pinPublishedOrigins(ctx)
	if err != nil {
		return err
	}
	previous, err := cut.origin(ctx, origin)
	if err != nil {
		cut.close()
		return err
	}
	if previous.seq != previousSeq {
		cut.close()
		return connect.NewError(connect.CodeDataLoss, errInvalidTarpOriginProof)
	}
	if previousSeq == ^uint64(0) {
		cut.close()
		return nil
	}
	relay := cut.relay
	attempt := &tarpOriginWALAttempt{prior: cut, origin: origin, next: previousSeq + 1, previous: previous}
	if relay.requiresOriginRecovery() {
		var volume *scratch.VolumeBudget
		// Apply the cooperating quota before new work can change the local
		// graph. Repairs keep custody of an already accepted Original.
		if newOperation {
			volume = relay.db.VolumeBudget()
		}
		if err := relay.recoveryOrigins.prepare(ctx, relay.db.Directory(), cut.acknowledged, origin, volume); err != nil {
			cut.close()
			return originRecoveryReadError(err)
		}
		attempt.recoveryReserved = true
	}
	s.replicationCutMu.admittedOrigin = attempt
	return nil
}

// The exclusive writer keeps this admitted preimage until WAL handoff or
// until it declines the graph effect. A definite refusal can retain the
// authenticated point without reopening storage after graph application.
func (attempt *tarpOriginWALAttempt) owns(origin []byte, seq uint64) bool {
	return attempt != nil && seq != 0 && attempt.next == seq && bytes.Equal(attempt.origin[:], origin)
}

func (s *Executor) beginNativeOriginWALAttempt(ctx context.Context, op mutationlog.MutationOp) (*tarpOriginWALAttempt, error) {
	var err error
	attempt := s.replicationCutMu.admittedOrigin
	m, ok := graphMutationFromLog(op)
	if attempt == nil {
		attempt, err = s.runtime.tarp.beginOriginWALAttempt(ctx)
		if err != nil {
			return nil, err
		}
	} else if !ok || !attempt.owns(m.GetOrigin(), m.GetSeq()) || attempt.prior.view == nil {
		return nil, &mutationlog.DefiniteWALAbort{Cause: errors.New("WAL effect differs from its admitted Origin cut")}
	}
	if ok && len(m.GetOrigin()) == len(hlc.NodeID{}) && m.GetSeq() != 0 {
		id := hlc.NodeID(m.GetOrigin())
		relay := attempt.prior.relay
		if !attempt.recoveryReserved {
			err = relay.recoveryOrigins.prepare(ctx, relay.db.Directory(), attempt.prior.acknowledged, id, nil)
			if err != nil && relay.requiresOriginRecovery() {
				attempt.close()
				return nil, &mutationlog.DefiniteWALAbort{Cause: err}
			}
		}
		if err == nil {
			attempt.recoveryPoint = OriginState{Origin: id, LastSeq: m.GetSeq(), LastHLC: hlcFromProto(m.GetHlc())}
		}
	}
	return attempt, nil
}

func (attempt *tarpOriginWALAttempt) publish() {
	relay := attempt.prior.relay
	if attempt.recoveryPoint.LastSeq != 0 {
		relay.recoveryOrigins.publish(attempt.prior.acknowledged, &attempt.prepared, attempt.recoveryPoint)
	}
	relay.acknowledgedOrigins.Store(&attempt.prepared)
	attempt.close()
}

func (attempt *tarpOriginWALAttempt) close() {
	attempt.prior.close()
	attempt.prior = tarpPublishedOriginCut{}
}

func (attempt *tarpOriginWALAttempt) release(release func(mutationlog.Entry)) func(mutationlog.Entry) {
	return func(entry mutationlog.Entry) {
		if release != nil {
			release(entry)
		}
		attempt.publish()
	}
}

// A nil err with a still-owned prior means release was interrupted by a
// panic. Successful publication has already closed and cleared the prior.
func (attempt *tarpOriginWALAttempt) finish(err error) {
	prior := attempt.prior
	if prior.view == nil {
		return
	}
	attempt.prior = tarpPublishedOriginCut{}
	if err == nil || stagedPublicationRequiresRecovery(err) {
		if prior.relay.uncertainOrigins.retain(prior) {
			return
		}
	}
	prior.close()
}

func (state *tarpUncertainOriginCut) retain(prior tarpPublishedOriginCut) bool {
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.closed || state.prior.view != nil {
		return false
	}
	state.prior = prior
	return true
}

func (state *tarpUncertainOriginCut) read(read func(tarpPublishedOriginCut) error) (bool, error) {
	state.mu.RLock()
	defer state.mu.RUnlock()
	if state.prior.view == nil {
		return false, nil
	}
	return true, read(state.prior)
}

func (state *tarpUncertainOriginCut) close() {
	state.mu.Lock()
	defer state.mu.Unlock()
	state.closed = true
	state.prior.close()
	state.prior = tarpPublishedOriginCut{}
}

// tarpSnapshotOriginCut owns one prior cut while native Snapshot publication
// is faulted. A successful marker releases it at the Origin/log publication
// boundary even if the selected Graph projection still needs rebuilding.
type tarpSnapshotOriginCut struct {
	mu       sync.RWMutex
	prior    tarpPublishedOriginCut
	selected bool
	closed   bool
}

// pinSnapshotPriorOrigins proves the complete acknowledged frontier before a
// live Snapshot attempt can change it. Refused retries retain the same pin.
func (s *Executor) pinSnapshotPriorOrigins(ctx context.Context) (tarpPublishedOriginCut, error) {
	cut, err := s.pinPublishedOrigins(ctx)
	if err != nil {
		return tarpPublishedOriginCut{}, err
	}
	ok := false
	defer func() {
		if !ok {
			cut.close()
		}
	}()
	if err := cut.visit(ctx, func(OriginState) error { return nil }); err != nil {
		return tarpPublishedOriginCut{}, err
	}
	ok = true
	return cut, nil
}

// The publication read cut keeps the acknowledged frontier stable while the
// latest durable vector and all definite pending preimages are checked.
func (s *Executor) visitGraphFirstResumeOrigins(ctx context.Context, visit func(OriginState) error) (bool, error) {
	pending, covered := s.graphFirstResumeProofs()
	if !covered {
		return false, nil
	}
	cut, err := s.pinPublishedOrigins(ctx)
	if err != nil {
		return true, err
	}
	defer cut.close()
	err = cut.visit(ctx, func(row OriginState) error {
		if expected, owned := pending[row.Origin]; owned {
			if expected != (originRow{seq: row.LastSeq, hlc: row.LastHLC}) {
				return connect.NewError(connect.CodeDataLoss, errors.New("published Tarp origin row differs from pending proof"))
			}
			delete(pending, row.Origin)
		}
		return visit(row)
	})
	if err != nil {
		return true, err
	}
	for _, expected := range pending {
		if expected.seq != 0 {
			return true, connect.NewError(connect.CodeDataLoss, errors.New("missing published Tarp origin"))
		}
	}
	return true, nil
}

func (state *tarpSnapshotOriginCut) adopt(cut tarpPublishedOriginCut) error {
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.closed || state.prior.view != nil {
		return publicationGapError()
	}
	state.prior = cut
	state.selected = false
	return nil
}

// matchesDetachedRetryBase proves that the receiver still selects the cut
// pinned before a detached install. A released pin cannot certify a retry.
func (state *tarpSnapshotOriginCut) matchesDetachedRetryBase(ctx context.Context, view *graphstore.ReadView, cut tarpRelayCut) (bool, error) {
	state.mu.RLock()
	defer state.mu.RUnlock()
	prior := state.prior
	if state.closed || state.selected || prior.view == nil || prior.view.Database() != view.Database() ||
		prior.view.Generation != view.Generation || prior.view.Revision != view.Revision || prior.view.Lineage() != view.Lineage() ||
		prior.acknowledged != prior.relay.acknowledgedOrigins.Load() {
		return false, nil
	}
	manifest, err := prior.manifest(ctx)
	return err == nil && manifest == cut, err
}

func (state *tarpSnapshotOriginCut) publish() {
	state.mu.Lock()
	defer state.mu.Unlock()
	state.prior.close()
	state.prior = tarpPublishedOriginCut{}
	state.selected = true
}

func (state *tarpSnapshotOriginCut) close() {
	state.mu.Lock()
	defer state.mu.Unlock()
	state.closed = true
	state.prior.close()
	state.prior = tarpPublishedOriginCut{}
}

// The caller holds the publication read cut. Keep the prior pin borrowed
// during the read so marker publication and shutdown cannot release it.
func (s *Executor) readSnapshotOrigins(ctx context.Context, read func(tarpPublishedOriginCut) error) (bool, error) {
	state := &s.runtime.tarp.snapshotOrigins
	state.mu.RLock()
	defer state.mu.RUnlock()
	if state.closed {
		return true, publicationGapError()
	}
	if state.prior.view != nil {
		return true, read(state.prior)
	}
	if !state.selected {
		return false, nil
	}
	cut, err := s.pinPublishedOrigins(ctx)
	if err != nil {
		return true, err
	}
	defer cut.close()
	return true, read(cut)
}

// pinPublishedOrigins is called under the publication gate. The caller must
// establish that the live view is healthy enough to borrow; the immutable pin
// lets it enumerate the captured frontier after releasing the gate.
func (s *Executor) pinPublishedOrigins(ctx context.Context) (tarpPublishedOriginCut, error) {
	if err := ctx.Err(); err != nil {
		return tarpPublishedOriginCut{}, graphReadError(err)
	}
	relay := s.runtime.tarp
	view, err := relay.db.Read()
	if err != nil {
		return tarpPublishedOriginCut{}, graphReadError(err)
	}
	return s.publishedOriginsOn(view), nil
}

func (s *Executor) publishedOriginsOn(view *graphstore.ReadView) tarpPublishedOriginCut {
	published, _ := s.log.LastSeq()
	relay := s.runtime.tarp
	return tarpPublishedOriginCut{relay: relay, view: view, relayTip: published, acknowledged: relay.acknowledgedOrigins.Load()}
}

func (cut tarpPublishedOriginCut) close() {
	if cut.view != nil {
		_ = cut.view.Close()
	}
}

func (cut tarpPublishedOriginCut) manifest(ctx context.Context) (tarpRelayCut, error) {
	view := cut.view
	raw, err := readTarpRelayManifest(ctx, view.Snapshot, view.Generation)
	if errors.Is(err, tarp.ErrNotFound) {
		return tarpRelayCut{}, connect.NewError(connect.CodeDataLoss, errors.New("missing Tarp relay manifest"))
	}
	if errors.Is(err, errInvalidTarpRelayManifestWidth) {
		return tarpRelayCut{}, connect.NewError(connect.CodeDataLoss, err)
	}
	if err != nil {
		return tarpRelayCut{}, graphReadError(err)
	}
	manifest, err := decodeTarpRelayCut(raw, cut.relay.namespace, cut.relay.db.NodeID())
	if err != nil || manifest.receipts != (cut.relay.receiptPolicy != nil) {
		return tarpRelayCut{}, connect.NewError(connect.CodeDataLoss, errors.New("invalid Tarp relay manifest"))
	}
	if manifest.last != cut.relayTip {
		return tarpRelayCut{}, connect.NewError(connect.CodeDataLoss, errors.New("published Tarp origin frontier differs from relay"))
	}
	if cut.acknowledged == nil || manifest.originWitness() != cut.acknowledged.tarpOriginWitness {
		return tarpRelayCut{}, connect.NewError(connect.CodeDataLoss, errInvalidTarpOriginProof)
	}
	return manifest, nil
}

func (cut tarpPublishedOriginCut) origin(ctx context.Context, id hlc.NodeID) (originRow, error) {
	manifest, err := cut.manifest(ctx)
	if err != nil {
		return originRow{}, err
	}
	view := cut.view
	row, err := readTarpOriginProof(ctx, view.Snapshot, view.Generation, cut.acknowledged.root, id, nil)
	if errors.Is(err, errInvalidTarpOriginProof) {
		return originRow{}, connect.NewError(connect.CodeDataLoss, err)
	}
	if err != nil {
		return originRow{}, graphReadError(err)
	}
	if manifest.receipts && row.LastHLC.NodeID != row.Origin {
		return originRow{}, connect.NewError(connect.CodeDataLoss, errors.New("invalid stored origin frontier"))
	}
	return originRow{seq: row.LastSeq, hlc: row.LastHLC}, nil
}

func (cut tarpPublishedOriginCut) visit(ctx context.Context, visit func(OriginState) error) error {
	manifest, err := cut.manifest(ctx)
	if err != nil {
		return err
	}
	return cut.visitRows(ctx, manifest, visit)
}

func (cut tarpPublishedOriginCut) visitRows(ctx context.Context, manifest tarpRelayCut, visit func(OriginState) error) error {
	view := cut.view
	var proof tarpOriginProofBuilder
	var count uint64
	invalidFrontier := func() error {
		return connect.NewError(connect.CodeDataLoss, errors.New("invalid stored origin frontier"))
	}
	for primary, scanErr := range scanTarpOriginPrimaries(ctx, view.Snapshot, view.Generation, hlc.NodeID{}) {
		if scanErr != nil {
			if errors.Is(scanErr, errInvalidTarpOriginPrimary) {
				return invalidFrontier()
			}
			return graphReadError(scanErr)
		}
		row := primary.state
		if (manifest.receipts && row.LastHLC.NodeID != row.Origin) || count == manifest.origins {
			return invalidFrontier()
		}
		if err := proof.add(row.Origin, primary.raw); err != nil {
			return connect.NewError(connect.CodeDataLoss, err)
		}
		if err := visit(row); err != nil {
			return err
		}
		count++
	}
	if count != manifest.origins {
		return connect.NewError(connect.CodeDataLoss, errors.New("published Tarp origin count differs from frontier"))
	}
	root, err := proof.finish()
	if err != nil || root != manifest.originProof {
		return connect.NewError(connect.CodeDataLoss, errInvalidTarpOriginProof)
	}
	return graphReadError(ctx.Err())
}

// visitOriginsAtCut reads the same frontier as the relay registration. The
// caller holds the admitted publication cut until the visitor has finished.
func visitOriginsAtCut(ctx context.Context, source OriginStatesProvider, visit func(OriginState) error) error {
	if owner, ok := source.(*Executor); ok && owner.runtime != nil && owner.runtime.tarp != nil {
		cut, err := owner.pinPublishedOrigins(ctx)
		if err != nil {
			return err
		}
		defer cut.close()
		return cut.visit(ctx, visit)
	}
	for _, row := range source.OriginStates() {
		if err := visit(row); err != nil {
			return err
		}
	}
	return graphReadError(ctx.Err())
}

func (s *Executor) withPeerOriginCut(ctx context.Context, read func(tarpPublishedOriginCut) error) error {
	var cut tarpPublishedOriginCut
	var pinErr error
	err := s.withReplicationSnapshotCut(func() { cut, pinErr = s.pinPublishedOrigins(ctx) })
	defer cut.close()
	if err != nil {
		return err
	}
	if pinErr != nil {
		return pinErr
	}
	return read(cut)
}

type receiptBaselineOriginObservation struct {
	count uint64
	root  tarpOriginProofRef
}

// Compare the complete current proof with the original acknowledged root and
// the incoming vector. Complete verification before reporting drift or
// dominance, since an altered primary row can otherwise imitate either.
func (s *Executor) verifyReceiptBaselineOrigins(
	ctx context.Context, current tarpPublishedOriginCut, observed *receiptBaselineOriginObservation, candidate []OriginState,
	source *SealedReceiptOriginSource,
) (receiptBaselineOriginObservation, error) {
	manifest, err := current.manifest(ctx)
	if err != nil {
		return receiptBaselineOriginObservation{}, err
	}
	currentOrigins := receiptBaselineOriginObservation{count: manifest.origins, root: manifest.originProof}
	drifted := observed != nil && *observed != currentOrigins
	var dominanceErr error
	visit := func(accept func(OriginState) error) error {
		return current.visitRows(ctx, manifest, func(row OriginState) error {
			if !drifted && dominanceErr == nil {
				dominanceErr = accept(row)
			}
			return nil
		})
	}
	if source != nil {
		err = validateSealedOriginDominance(source.Rows(ctx), visit)
	} else {
		err = validateOriginStateDominance(candidate, visit)
	}
	if err != nil {
		return receiptBaselineOriginObservation{}, err
	}
	if drifted {
		return receiptBaselineOriginObservation{}, errReceiptBaselineInstallDrift
	}
	return currentOrigins, dominanceErr
}

// Compare in Origin order while the receiver verifies its whole pinned cut.
// The reader must reach its terminal proof even when comparison stopped at
// an earlier missing row, or when the receiver has no Origins to compare.
func validateSealedOriginDominance(
	rows iter.Seq2[OriginState, error], visit func(func(OriginState) error) error,
) error {
	next, stop := iter.Pull2(rows)
	defer stop()
	var row OriginState
	var gotRow bool
	var sourceErr error
	if err := visit(func(existing OriginState) error {
		for !gotRow || bytes.Compare(row.Origin[:], existing.Origin[:]) < 0 {
			row, sourceErr, gotRow = next()
			if sourceErr != nil {
				return sourceErr
			}
			if !gotRow {
				return errOriginStateRegresses
			}
		}
		if row.Origin != existing.Origin ||
			!baselineOriginDominates(row, originRow{seq: existing.LastSeq, hlc: existing.LastHLC}) {
			return errOriginStateRegresses
		}
		return nil
	}); err != nil {
		return err
	}
	if sourceErr != nil {
		return sourceErr
	}
	for {
		if _, err, ok := next(); !ok || err != nil {
			return err
		}
	}
}

func (s *Executor) recoveryOriginSequence(ctx context.Context, id hlc.NodeID) (uint64, error) {
	relay := s.runtime.tarp
	if owned, seq, err := relay.recoveryOrigins.point(ctx, relay.acknowledgedOrigins.Load(), id); owned {
		return seq, originRecoveryReadError(err)
	}
	if relay.requiresOriginRecovery() {
		return 0, originRecoveryReadError(errOriginRecoveryUnavailable)
	}
	return s.origins.LocalSeq(id), nil
}
