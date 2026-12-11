package dataruntime

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/tarp"
)

var (
	ErrAuthorCustodyRequired = errors.New("the enrolled data author requires its independent custody checkpoint")
	errAuthorHistoryProof    = errors.New("the enrolled data author requires verified D4 history evidence")
)

// AuthorCustodyRuntime owns the independently locked author checkpoint.
// Authorize verifies the current signed cohort and qualified history interval.
// Both are immutable for this serving runtime. On successful construction the
// runtime releases Owner only after its native storage and relay close.
type AuthorCustodyRuntime struct {
	Owner              *authorcustody.Owner
	Coverage           *historycoverage.Verified
	Authorize          func(context.Context, authorcustody.Epoch) error
	SignOriginal       func(context.Context, authorcustody.Epoch, historycoverage.Original) ([]byte, error)
	SampleSnapshotTime func(context.Context, authorcustody.Epoch) (time.Time, error)
	SignLiveSnapshot   func(context.Context, authorcustody.Epoch, historycoverage.LiveSnapshotCut) (string, error)
	stopped            *stoppedAuthorSelection
}

// EnrollAuthorCustody seals the binding before a freshly allocated Origin is
// exposed. A prior application generation cannot be enrolled in place.
func EnrollAuthorCustody(ctx context.Context, db *graphstore.DB, identity authorcustody.Identity) error {
	if db == nil || identity.Origin != db.NodeID() || identity.Digest() == ([32]byte{}) {
		return ErrAuthorCustodyRequired
	}
	return db.InitializeNodeBinding(ctx, identity.Digest())
}

func ReadAuthorCustodyEnrollment(ctx context.Context, db *graphstore.DB) (binding [32]byte, result error) {
	view, err := db.Read()
	if err != nil {
		return binding, err
	}
	defer func() { result = errors.Join(result, view.Close()) }()
	return graphstore.ReadNodeBinding(ctx, view.Snapshot)
}

// InitializeAuthorCustodyCut writes only the empty selected native ledger of a
// freshly enrolled, stopped node. The independent checkpoint remains unopened
// for writing until a verified genesis selection authorizes it.
func InitializeAuthorCustodyCut(ctx context.Context, db *graphstore.DB, namespace string, receipt *mutationreceipt.Config, startup time.Time) error {
	binding, err := ReadAuthorCustodyEnrollment(ctx, db)
	if err != nil {
		return err
	}
	if binding == ([32]byte{}) || namespace == "" {
		return ErrAuthorCustodyRequired
	}
	if err := validateDataFormat(namespace); err != nil {
		return err
	}
	if receipt == nil {
		return initializeTarpRelayCut(ctx, db, namespace, nil, [32]byte{}, 0)
	}
	policy := clearReceiptClockHighWater(*receipt)
	validator, err := mutationreceipt.New(policy)
	if err != nil {
		return err
	}
	clock := startup.UnixMilli()
	if clock <= 0 || clock > maxTarpReceiptClockMillis {
		return mutationreceipt.ErrInvalidClock
	}
	return initializeTarpRelayCut(ctx, db, namespace, &policy, validator.PolicyFingerprint(), clock)
}

// ReadAuthorCustodyCut joins the pinned relay, local Origin proof, receipt
// ledger and qualified node binding. Full witnesses are only needed for
// stopped recovery or a verified candidate generation.
func ReadAuthorCustodyCut(ctx context.Context, view *graphstore.ReadView, namespace string, full bool) (authorcustody.Cut, error) {
	if view == nil || view.Database() == nil {
		return authorcustody.Cut{}, ErrAuthorCustodyRequired
	}
	witness, err := ReadTarpBackupWitness(ctx, view.Database().NodeID(), view.Generation, view.Snapshot, namespace)
	if err != nil {
		return authorcustody.Cut{}, err
	}
	cut, err := authorCustodyCut(witness, view.Revision)
	if err != nil {
		return authorcustody.Cut{}, err
	}
	if full {
		cut.Rows, err = graphstore.StateDigest(ctx, view.Generation, view.Snapshot)
	}
	return cut, err
}

func authorCustodyCut(w TarpBackupWitness, revision uint64) (authorcustody.Cut, error) {
	if w.NodeBinding == ([32]byte{}) || revision == 0 {
		return authorcustody.Cut{}, ErrAuthorCustodyRequired
	}
	var graphEvidence [64]byte
	copy(graphEvidence[:32], w.NodeBinding[:])
	copy(graphEvidence[32:], w.OriginRoot[:])
	return authorcustody.Cut{
		Generation: w.Generation, Revision: revision, LocalSeq: w.LocalSeq,
		Graph: sha256.Sum256(graphEvidence[:]), Relay: w.Digest, Original: w.LocalOriginalDigest,
		Origin: historycoverage.OriginPoint{LastSeq: w.Author.LastSeq, LastHLC: w.Author.LastHLC},
		Clock:  w.Clock,
		Receipt: authorcustody.ReceiptCut{Epoch: w.ReceiptEpoch, PolicyFingerprint: w.ReceiptPolicy, Generation: w.ReceiptGeneration,
			HighWaterMillis: w.ReceiptHighWaterMillis, Count: w.ReceiptCount, RetiredCount: w.ReceiptRetiredCount,
			Digest: w.ReceiptDigest, RetiredDigest: w.ReceiptRetiredDigest, BaselineDigest: w.ReceiptBaselineDigest},
	}, nil
}

func (a *AuthorCustodyRuntime) epoch(ctx context.Context) (authorcustody.Epoch, error) {
	if a.stopped != nil {
		return authorcustody.Epoch{}, authorcustody.ErrFrozen
	}
	state, err := a.Owner.State()
	if err != nil {
		return authorcustody.Epoch{}, err
	}
	switch {
	case state.Phase == authorcustody.Frozen:
		return authorcustody.Epoch{}, authorcustody.ErrFrozen
	case state.Phase != authorcustody.Active || state.Pending != nil:
		return authorcustody.Epoch{}, authorcustody.ErrPending
	}
	return state.Epoch, a.Authorize(ctx, state.Epoch)
}

func verifyAuthorCustodyStartup(ctx context.Context, db *graphstore.DB, namespace string, a *AuthorCustodyRuntime, verified *tarpRelayStartup) (result error) {
	view, err := db.Read()
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, view.Close()) }()
	binding, err := graphstore.ReadNodeBinding(ctx, view.Snapshot)
	if err != nil {
		return err
	}
	if binding == ([32]byte{}) && a == nil {
		return nil
	}
	if binding == ([32]byte{}) || a == nil || a.Owner == nil || a.Coverage == nil ||
		a.stopped == nil && (a.Authorize == nil || a.SignOriginal == nil) {
		return ErrAuthorCustodyRequired
	}
	state, err := a.Owner.State()
	if err != nil {
		return err
	}
	if state.Identity.Origin != db.NodeID() || state.Identity.Digest() != binding {
		return ErrAuthorCustodyRequired
	}
	if a.stopped != nil {
		if a.stopped.newAuthor {
			if state.Phase != authorcustody.Unenrolled {
				return authorcustody.ErrConflict
			}
			cut, err := ReadAuthorCustodyCut(ctx, view, namespace, true)
			if err != nil {
				return err
			}
			if cut != a.stopped.before {
				return authorcustody.ErrConflict
			}
			return nil
		}
		if state.Phase != authorcustody.Frozen || state.Acknowledged != a.stopped.before {
			return authorcustody.ErrConflict
		}
		return checkSelectedAuthorCoverage(ctx, view.Snapshot, view.Generation, a.Coverage)
	}
	if state.Phase == authorcustody.Frozen {
		return authorcustody.ErrFrozen
	}
	if state.Phase != authorcustody.Active {
		return authorcustody.ErrPending
	}
	if err := CheckAuthorCoverageEpoch(a.Coverage, state.Identity, state.Epoch); err != nil {
		return err
	}
	if err := checkSelectedAuthorCoverage(ctx, view.Snapshot, view.Generation, a.Coverage); err != nil {
		return err
	}
	cut, err := ReadAuthorCustodyCut(ctx, view, namespace, false)
	if err != nil {
		return err
	}
	if state.Pending != nil {
		// Only the exact next Original certified by the selected native cut
		// can settle a previous crash. Refusing an old image leaves custody pending.
		if verified == nil {
			if cut != state.Pending.After {
				return authorcustody.ErrConflict
			}
			return nil
		}
		if !verified.localOriginalVerified {
			return authorcustody.ErrConflict
		}
		if err := a.Owner.Commit(cut.Original, cut); err != nil {
			return fmt.Errorf("author custody startup reconciliation: %w", err)
		}
	}
	return a.Owner.CheckActive(state.Epoch, cut)
}

type nativeAuthorWrite struct {
	relay          *tarpRelay
	intent         authorcustody.Intent
	original       historycoverage.Original
	plannedRelay   tarpRelayCut
	plannedReceipt *tarpReceiptCut
	before         authorcustody.Cut
	epoch          authorcustody.Epoch
	begun          bool
}

func (w *nativeAuthorWrite) check(selected, target graphstore.RowWriteCut, snap *tarp.Snapshot) error {
	ctx := context.Background()
	a := w.relay.author
	witness, err := ReadTarpBackupWitness(ctx, w.relay.db.NodeID(), selected.Generation, snap, w.relay.namespace)
	if err != nil {
		return err
	}
	before, err := authorCustodyCut(witness, selected.Revision)
	if err != nil {
		return err
	}
	relay := w.plannedRelay
	witness.Generation, witness.LocalSeq, witness.Digest = target.Generation, relay.last, relay.digest
	witness.OriginRoot, witness.LocalOriginalDigest, witness.Clock = relay.originProof.digest, relay.localOriginal.digest, relay.floor
	witness.Author = OriginState{Origin: witness.NodeID, LastSeq: w.original.Sequence, LastHLC: w.original.HLC}
	if w.plannedReceipt != nil {
		witness.setReceipt(*w.plannedReceipt)
	}
	after, err := authorCustodyCut(witness, target.Revision)
	if err != nil {
		return err
	}
	if w.begun {
		// A definite batch refusal may restage the same logical write.
		if before != w.before || after != w.intent.After {
			return authorcustody.ErrConflict
		}
		return a.Authorize(ctx, w.epoch)
	}
	epoch, err := a.epoch(ctx)
	if err != nil {
		return err
	}
	if w.original.Kind == historycoverage.OriginalDelete && w.original.Deadline.UnixNano() < epoch.Ends {
		return errors.New("author Delete deadline precedes the selected history coverage end")
	}
	w.intent.After = after
	if err := a.Owner.Begin(epoch, before, w.intent); err != nil {
		return err
	}
	w.before, w.epoch, w.begun = before, epoch, true
	// Flush of the independent checkpoint is fallible and can outlast a
	// previously observed interval. The native commit needs a fresh check.
	return a.Authorize(ctx, epoch)
}

func (w *nativeAuthorWrite) acknowledge(selected graphstore.RowWriteCut, snap *tarp.Snapshot) error {
	witness, err := ReadTarpBackupWitness(context.Background(), w.relay.db.NodeID(), selected.Generation, snap, w.relay.namespace)
	if err != nil {
		return err
	}
	cut, err := authorCustodyCut(witness, selected.Revision)
	if err != nil {
		return err
	}
	return w.relay.author.Owner.Commit(w.intent.Digest, cut)
}

func (w *nativeAuthorWrite) finish(writeErr error) error {
	if writeErr == nil || !w.begun {
		return writeErr
	}
	var native *tarp.OpError
	if !errors.As(writeErr, &native) {
		return writeErr
	}
	if native.Outcome == tarp.Committed {
		return &mutationlog.CommittedWALInterruption{Cause: writeErr}
	}
	if native.Outcome != tarp.NotApplied || errors.Is(writeErr, tarp.ErrUnhealthy) || errors.Is(writeErr, tarp.ErrCommitUncertain) {
		return writeErr
	}
	if err := w.abortDefinite(); err != nil {
		return &mutationlog.DefiniteWALAbort{Cause: errors.Join(writeErr, err)}
	}
	return writeErr
}

func (w *nativeAuthorWrite) abortDefinite() error {
	if err := w.relay.author.Owner.Abort(w.intent.Digest, w.before); err != nil {
		return err
	}
	w.begun = false
	return nil
}

func (r *tarpRelay) localAuthorWrite(origin hlc.NodeID, latest tarpLocalOriginal, mutation *pb.Mutation) (*nativeAuthorWrite, error) {
	if r.author == nil || origin != r.db.NodeID() {
		return nil, nil
	}
	original, err := historycoverage.OriginalForMutation(mutation, latest.digest)
	if err != nil {
		return nil, err
	}
	return &nativeAuthorWrite{relay: r, original: original, intent: authorcustody.Intent{
		Digest: original.Digest, Origin: historycoverage.OriginPoint{LastSeq: original.Sequence, LastHLC: original.HLC},
	}}, nil
}
