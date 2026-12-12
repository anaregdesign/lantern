package dataruntime

import (
	"context"
	"crypto/ed25519"
	"errors"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/replication"
	"github.com/anaregdesign/tarp"
)

// AuthorSuccessorSnapshot is a single authorized stopped-node transfer. The
// selected certificate and its predecessor are verified by the caller using
// the configured workload trust and the independent checkpoint.
type AuthorSuccessorSnapshot struct {
	Owner            *authorcustody.Owner
	Prior, Successor *historycoverage.Verified
	Roster           []byte
	Stream           *AuthorSnapshotArtifactReader
	Observe          func() (time.Time, time.Time, error)
	CheckSource      func(context.Context) error
	// PredecessorReceipt is supplied only for a stopped Receipt handoff. The
	// runtime opens the frozen pin with it and installs using the next config.
	PredecessorReceipt *mutationreceipt.Config
}

type stoppedAuthorSelection struct {
	options          AuthorSuccessorSnapshot
	before           authorcustody.Cut
	actual           historycoverage.Cut
	applicationTime  time.Time
	newAuthor        bool
	prepared         bool
	successorReceipt *mutationreceipt.Config
	receiptWitness   historycoverage.ReceiptHandoffWitness
}

func (p *stoppedAuthorSelection) receiptHandoff() bool {
	return p.options.Successor.Transition().ReceiptHandoff.IsRotation()
}

type stoppedAuthorSelectionKey struct{}

// AuthoredSnapshotApplicationTime returns the receiver's qualified lower
// bound for a verified authored Snapshot installation.
func AuthoredSnapshotApplicationTime(ctx context.Context) time.Time {
	selection, _ := ctx.Value(stoppedAuthorSelectionKey{}).(*stoppedAuthorSelection)
	if selection != nil {
		return selection.applicationTime
	}
	if live, _ := ctx.Value(liveSnapshotSelectionKey{}).(*liveSnapshotSelection); live != nil {
		return live.at
	}
	return time.Time{}
}

func (s *Executor) stoppedAuthorSelection(ctx context.Context) *stoppedAuthorSelection {
	if s.runtime == nil || s.runtime.tarp == nil || s.runtime.tarp.author == nil {
		return nil
	}
	selected, _ := ctx.Value(stoppedAuthorSelectionKey{}).(*stoppedAuthorSelection)
	if selected != s.runtime.tarp.author.stopped {
		return nil
	}
	return selected
}

func (p *stoppedAuthorSelection) sample() (time.Time, time.Time, error) {
	lower, upper, err := p.options.Observe()
	if err == nil && (!p.options.Successor.ValidAt(lower, upper) ||
		p.receiptHandoff() && p.options.Successor.ReceiptCandidate().HighWaterMillis > lower.UnixMilli()) {
		err = authorcustody.ErrConflict
	}
	return lower, upper, err
}

// Prove all required author points against the already consumed artifact
// before any native staging can begin.
func (p *stoppedAuthorSelection) prove(ctx context.Context) error {
	cut, err := p.options.Stream.Cut()
	if err != nil || cut != p.options.Successor.Cut() {
		return errors.Join(errAuthorHistoryProof, err)
	}
	if p.receiptHandoff() {
		witness, err := p.options.Stream.ReceiptHandoffWitness()
		if err != nil {
			return err
		}
		if err := p.options.Successor.CheckReceiptHandoff(cut, witness, p.options.Stream.OriginPoint); err != nil {
			return err
		}
		p.receiptWitness = witness
	} else {
		if err := p.options.Successor.CheckCut(cut, p.options.Stream.OriginPoint); err != nil {
			return err
		}
	}
	if err := p.checkSource(ctx); err != nil {
		return err
	}
	lower, _, err := p.sample()
	if err != nil {
		return err
	}
	p.actual, p.applicationTime = cut, lower
	return nil
}

func (p *stoppedAuthorSelection) checkSource(ctx context.Context) error {
	if p.options.CheckSource != nil {
		return p.options.CheckSource(ctx)
	}
	return ctx.Err()
}

func (p *stoppedAuthorSelection) stageAuthority(gen uint64, writer graphstore.Writer) error {
	if p == nil {
		return nil
	}
	if p.actual != p.options.Successor.Cut() || p.actual == (historycoverage.Cut{}) {
		return errAuthorHistoryProof
	}
	raw, err := (AuthorCoverageSelection{Certificate: p.options.Successor.Bytes(), Roster: p.options.Roster}).marshal()
	if err != nil {
		return err
	}
	writer.Put(tarpServiceKey(gen, tarpAuthorCoverage), raw)
	return nil
}

// Wrap the ordinary semantic selector check. Capture each application witness
// from the exact same physical Snapshot used for the generic row digests.
func (p *stoppedAuthorSelection) selector(ctx context.Context, db *graphstore.DB, namespace string,
	validate func(uint64, uint64, *tarp.Snapshot) error,
) (func(uint64, uint64, *tarp.Snapshot) error, func(graphstore.GenerationSelectionWitness) error) {
	if p == nil {
		return validate, nil
	}
	var before, after TarpBackupWitness
	read := func(active, staged uint64, snap *tarp.Snapshot) error {
		if err := validate(active, staged, snap); err != nil {
			return err
		}
		if err := checkSelectedAuthorCoverage(ctx, snap, staged, p.options.Successor); err != nil {
			return err
		}
		var err error
		before, err = ReadTarpBackupWitness(ctx, db.NodeID(), active, snap, namespace)
		if err != nil {
			return err
		}
		after, err = ReadTarpBackupWitness(ctx, db.NodeID(), staged, snap, namespace)
		return err
	}
	reserve := func(w graphstore.GenerationSelectionWitness) error {
		beforeCut, err := authorCustodyCut(before, w.Before.Revision)
		if err != nil {
			return err
		}
		beforeCut.Rows = w.Before.Digest
		if beforeCut != p.before || beforeCut.Generation != w.Before.Generation {
			return authorcustody.ErrConflict
		}
		afterCut, err := authorCustodyCut(after, w.After.Revision)
		if err != nil {
			return err
		}
		afterCut.Rows = w.After.Digest
		if afterCut.Generation != w.After.Generation {
			return authorcustody.ErrConflict
		}
		if err := p.checkSource(ctx); err != nil {
			return err
		}
		if _, _, err := p.sample(); err != nil {
			return err
		}
		if p.receiptHandoff() {
			err = p.options.Owner.BeginReceiptHandoffSelection(p.options.Successor, p.actual, p.receiptWitness, p.options.Stream.OriginPoint, beforeCut, afterCut)
		} else {
			err = p.options.Owner.BeginSelection(p.options.Successor, p.actual, p.options.Stream.OriginPoint, beforeCut, afterCut)
		}
		if err != nil {
			return err
		}
		p.prepared = true
		// The independent checkpoint write may outlast the prior observation.
		_, _, err = p.sample()
		if err != nil {
			return err
		}
		return p.checkSource(ctx)
	}
	return read, reserve
}

// InstallStoppedAuthorSuccessor takes both stopped owners upon assembly. The existing
// bounded Snapshot installer validates and stages the Graph or Receipt policy;
// the independent author selector is joined at its final native boundary.
func InstallStoppedAuthorSuccessor(ctx context.Context, db *graphstore.DB, graph *graphcache.GraphCache[string, *pb.Vertex],
	namespace string, receipt *ReceiptDatabaseConfig, trackSearch bool, options AuthorSuccessorSnapshot,
	installer func(*ServingRuntime) (replication.SnapshotInstaller, error),
) (result error) {
	if db == nil || graph == nil || namespace == "" || options.Owner == nil || options.Prior == nil ||
		options.Successor == nil || options.Stream == nil || options.Observe == nil || installer == nil ||
		historycoverage.RosterDigest(options.Roster) != options.Successor.ActiveRosterDigest() {
		return errAuthorHistoryProof
	}
	release := db.DeferSourceReclaim()
	defer release()
	state, err := options.Owner.State()
	if err != nil {
		return err
	}
	var policy *mutationreceipt.Config
	if receipt != nil {
		policy = &receipt.Receipt
	}
	selected := &stoppedAuthorSelection{options: options}
	predecessor := receipt
	predecessorPolicy := policy
	if handoff := options.Successor.Transition().ReceiptHandoff; handoff.IsRotation() {
		if state.Phase != authorcustody.Frozen || policy == nil || options.PredecessorReceipt == nil {
			return authorcustody.ErrConflict
		}
		prior := *receipt
		prior.Receipt = clearReceiptClockHighWater(*options.PredecessorReceipt)
		priorPair, err := stoppedReceiptProfile(&prior.Receipt)
		if err != nil {
			return err
		}
		nextPair, err := stoppedReceiptProfile(policy)
		if err != nil {
			return err
		}
		if priorPair != handoff.Predecessor || nextPair != handoff.Successor {
			return authorcustody.ErrConflict
		}
		predecessor, predecessorPolicy, selected.successorReceipt = &prior, &prior.Receipt, policy
	} else if options.PredecessorReceipt != nil {
		return authorcustody.ErrConflict
	}
	switch state.Phase {
	case authorcustody.Frozen:
		if options.Successor.Transition() != state.Transition {
			return authorcustody.ErrConflict
		}
		if err := CheckAuthorCoverageEpoch(options.Prior, state.Identity, state.Epoch); err != nil {
			return err
		}
		selected.before, err = VerifyStoppedAuthorCut(ctx, db, namespace, options.Prior, predecessorPolicy, false)
		if err != nil {
			return err
		}
		if _, err := options.Owner.CheckFrozen(state.Epoch, selected.before); err != nil {
			return err
		}
	case authorcustody.Unenrolled:
		if err := checkNewAuthorSuccessor(state.Identity, options.Prior, options.Successor); err != nil {
			return err
		}
		if _, _, err := selected.sample(); err != nil {
			return err
		}
		selected.before, err = prepareNewAuthorBootstrap(ctx, db, state.Identity, namespace, policy)
		if err != nil {
			return err
		}
		selected.newAuthor = true
	default:
		return authorcustody.ErrConflict
	}
	if _, _, err := selected.sample(); err != nil {
		return err
	}
	runtime, err := newStoppedAuthorRuntime(ctx, db, graph, namespace, predecessor, trackSearch, selected)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, runtime.Close()) }()
	verifiedInstaller, err := installer(runtime)
	if err != nil {
		return err
	}
	origins := make([]hlc.NodeID, 0, 2*historycoverage.MaxAuthors)
	for _, coverage := range []*historycoverage.Verified{options.Prior, options.Successor} {
		for _, author := range coverage.Anchor().Authors {
			origins = append(origins, author.Binding.Origin)
		}
	}
	if err := options.Stream.TrackOrigins(origins); err != nil {
		return err
	}
	ctx = context.WithValue(ctx, stoppedAuthorSelectionKey{}, selected)
	if _, err := replication.InstallCountedSnapshotArtifact(ctx, verifiedInstaller, options.Stream); err != nil {
		return err
	}
	if !selected.prepared {
		return errAuthorHistoryProof
	}
	_, err = ReconcileAuthorSuccessor(ctx, db, options.Owner, namespace, policy,
		func(context.Context, authorcustody.Identity, authorcustody.Epoch) (*historycoverage.Verified, error) {
			return options.Successor, nil
		}, func(context.Context, authorcustody.Identity, authorcustody.Epoch) (time.Time, time.Time, error) {
			return selected.sample()
		})
	return err
}

// A new Origin may only join as a new certified author. The installed
// predecessor authority belongs to the other cohort members.
func checkNewAuthorSuccessor(identity authorcustody.Identity, prior, successor *historycoverage.Verified) error {
	anchor, next := prior.Anchor(), successor.Transition()
	if identity.Domain != anchor.Domain || next.Domain != anchor.Domain || next.PreviousEpoch != anchor.Epoch ||
		next.PreviousCertificate != anchor.Certificate || next.PredecessorRoster != anchor.Roster {
		return authorcustody.ErrConflict
	}
	author, ok := successor.Author(identity.Member)
	if !ok || author.Binding.Origin != identity.Origin || author.Binding.Key != identity.Key || author.FirstSeq != 1 {
		return authorcustody.ErrConflict
	}
	for _, previous := range anchor.Authors {
		binding := previous.Binding
		if binding.Member == identity.Member || binding.Origin == identity.Origin {
			return authorcustody.ErrConflict
		}
		fence, found := successor.PredecessorFence(binding.Member)
		if !found || fence.Binding != binding || fence.LastSeq < previous.FirstSeq-1 ||
			!ed25519.Verify(binding.Key[:], next.FenceSigningMessage(fence), fence.Signature[:]) {
			return errAuthorHistoryProof
		}
	}
	if _, oldMember := successor.PredecessorFence(identity.Member); oldMember {
		return authorcustody.ErrConflict
	}
	return nil
}

func prepareNewAuthorBootstrap(ctx context.Context, db *graphstore.DB, identity authorcustody.Identity,
	namespace string, policy *mutationreceipt.Config) (authorcustody.Cut, error) {
	verify := func() (cut authorcustody.Cut, err error) {
		err = db.WithReadView(func(view *graphstore.ReadView) error {
			var err error
			cut, err = readNewAuthorBootstrap(ctx, view, identity, namespace, policy)
			return err
		})
		return cut, err
	}
	if _, err := verify(); err != nil {
		return authorcustody.Cut{}, err
	}
	rows, err := diskRows()
	if err != nil {
		return authorcustody.Cut{}, err
	}
	// The exact first empty application cut owns no user rows or authority.
	// These derived markers are idempotent and leave its revision unchanged.
	if err := rows.EnsureSourceOrder(ctx, db); err != nil {
		return authorcustody.Cut{}, err
	}
	if err := rows.EnsureIncomingEdgeIndex(ctx, db); err != nil {
		return authorcustody.Cut{}, err
	}
	if err := db.EnsureTopologyStats(ctx); err != nil {
		return authorcustody.Cut{}, err
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		return authorcustody.Cut{}, err
	}
	return verify()
}

func readNewAuthorBootstrap(ctx context.Context, view *graphstore.ReadView, identity authorcustody.Identity,
	namespace string, policy *mutationreceipt.Config) (authorcustody.Cut, error) {
	marker, err := graphstore.ReadNodeBinding(ctx, view.Snapshot)
	if err != nil {
		return authorcustody.Cut{}, err
	}
	if marker != identity.Digest() || view.Database().NodeID() != identity.Origin {
		return authorcustody.Cut{}, authorcustody.ErrConflict
	}
	empty, err := view.EmptyBootstrap(ctx, tarpRelayManifest, tarpReceiptManifest)
	if err != nil {
		return authorcustody.Cut{}, err
	}
	if !empty {
		return authorcustody.Cut{}, authorcustody.ErrConflict
	}
	relay, err := readTarpRelayCutContext(ctx, view.Snapshot, view.Generation, namespace, identity.Origin)
	if err != nil {
		return authorcustody.Cut{}, err
	}
	if relay != (tarpRelayCut{first: 1, receipts: policy != nil, floor: hlc.Timestamp{NodeID: identity.Origin}}) {
		return authorcustody.Cut{}, authorcustody.ErrConflict
	}
	if policy != nil {
		ledger, err := readTarpReceiptCut(view.Snapshot, view.Generation)
		if err != nil {
			return authorcustody.Cut{}, err
		}
		validator, err := mutationreceipt.New(clearReceiptClockHighWater(*policy))
		if err != nil {
			return authorcustody.Cut{}, err
		}
		if ledger.highWater <= 0 ||
			ledger != (tarpReceiptCut{epoch: policy.Epoch, policy: validator.PolicyFingerprint(), endpoint: ledger.endpoint, highWater: ledger.highWater}) {
			return authorcustody.Cut{}, authorcustody.ErrConflict
		}
	}
	return ReadAuthorCustodyCut(ctx, view, namespace, true)
}

func newStoppedAuthorRuntime(ctx context.Context, db *graphstore.DB, graph *graphcache.GraphCache[string, *pb.Vertex],
	namespace string, receipt *ReceiptDatabaseConfig, trackSearch bool, selection *stoppedAuthorSelection,
) (_ *ServingRuntime, result error) {
	rows, err := diskRows()
	if err != nil {
		return nil, err
	}
	if err := ensureRuntimeEdgeHistory(graph, namespace); err != nil {
		return nil, err
	}
	if err := graph.EnableDurableContributionTombstoneRecovery(); err != nil {
		return nil, err
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return graph.RestoreStoppedSnapshotSeed(ctx, rows, view, receipt != nil)
	}); err != nil {
		return nil, err
	}
	stage := func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
		keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		if writer == nil {
			return errAuthorHistoryProof
		}
		return writer.StoreRows(ctx, rows, snap, batch, gen, keys)
	}
	var policy *mutationreceipt.Config
	var fingerprint [32]byte
	if receipt != nil {
		if receipt.BaselineCodec == nil || receipt.ConfigureGraph == nil {
			return nil, errReceiptBaselineMarker
		}
		cfg := clearReceiptClockHighWater(receipt.Receipt)
		validator, err := mutationreceipt.New(cfg)
		if err != nil {
			return nil, err
		}
		policy, fingerprint = &cfg, validator.PolicyFingerprint()
	}
	author := &AuthorCustodyRuntime{Owner: selection.options.Owner, Coverage: selection.options.Prior, stopped: selection}
	runtime, err := newTarpServingRuntime(ctx, graph, db, mutationlog.Options{Capacity: 1}, stage, namespace, policy, fingerprint, 0, author)
	if err != nil {
		return nil, err
	}
	defer func() {
		if result != nil {
			result = errors.Join(result, runtime.Close())
		}
	}()
	runtime.tarp.trackSearch = trackSearch
	if err := graph.CertifyStoppedSnapshotSeed(ctx); err != nil {
		return nil, err
	}
	if err := graph.CertifyStorageVertexTombstones(ctx); err != nil {
		return nil, err
	}
	if err := graph.CertifyStorageContributionTombstones(ctx); err != nil {
		return nil, err
	}
	if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
		return nil, err
	}
	if receipt != nil {
		startup := *policy
		highWater := selection.before.Receipt.HighWaterMillis
		startup.ClockHighWater = time.UnixMilli(highWater)
		store, err := mutationreceipt.NewExternalAdmissionStore(startup, func(ms int64) error {
			if ms != highWater {
				return errAuthorHistoryProof
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		runtime.receipt = &receiptServingRuntime{
			receiptLedger: &receiptLedger{store: store}, epoch: policy.Epoch, policy: *policy,
			generation: selection.before.Receipt.Generation, committedBaseline: selection.before.Receipt.BaselineDigest,
			operationAdmission: newReceiptOperationAdmission(), baselineCodec: receipt.BaselineCodec,
			retiredSpoolPath: db.Directory() + retiredBaselineSpoolSuffix, defaultTTL: receipt.DefaultTTL,
			configureGraph: receipt.ConfigureGraph, requiresSelectedSnapshotGraph: true,
		}
	}
	return runtime, nil
}

// SelectStoppedAuthorPrepared resumes a previously persisted independent
// selector. The configured Receipt policy must match the exact staged cut
// before the selector can write. The caller finishes custody from the verified
// selected image after this storage operation.
func SelectStoppedAuthorPrepared(ctx context.Context, db *graphstore.DB, owner *authorcustody.Owner,
	namespace string, receipt *mutationreceipt.Config,
	verify func(AuthorCoverageSelection, authorcustody.Identity, authorcustody.Epoch) (*historycoverage.Verified, error),
	observe func(context.Context, authorcustody.Identity, authorcustody.Epoch) (time.Time, time.Time, error),
) error {
	if db == nil || owner == nil || namespace == "" || verify == nil || observe == nil {
		return authorcustody.ErrInvalid
	}
	state, err := owner.State()
	if err != nil {
		return err
	}
	if state.Phase != authorcustody.Selecting || state.Selection == nil || state.Identity.Origin != db.NodeID() {
		return authorcustody.ErrConflict
	}
	plan := state.Selection
	profile, err := stoppedReceiptProfile(receipt)
	if err != nil {
		return err
	}
	if profile != plan.After.Receipt.Profile() {
		return authorcustody.ErrConflict
	}
	point := func(cut authorcustody.Cut) graphstore.GenerationSelectionPoint {
		return graphstore.GenerationSelectionPoint{Generation: cut.Generation, Revision: cut.Revision, Digest: cut.Rows}
	}
	return db.ResumeGenerationSelection(ctx, graphstore.GenerationSelectionWitness{Before: point(plan.Before), After: point(plan.After)},
		func(_, staged uint64, snap *tarp.Snapshot) error {
			binding, err := graphstore.ReadNodeBinding(ctx, snap)
			if err != nil {
				return err
			}
			if binding != state.Identity.Digest() {
				return authorcustody.ErrConflict
			}
			raw, err := readAuthorCoverageRow(ctx, snap, staged)
			if err != nil {
				return err
			}
			selection, err := parseAuthorCoverageSelection(raw)
			if err != nil {
				return err
			}
			coverage, err := verify(selection, state.Identity, plan.Epoch)
			if err != nil {
				return err
			}
			if err := CheckAuthorCoverageEpoch(coverage, state.Identity, plan.Epoch); err != nil {
				return err
			}
			if !matchesStoppedAuthorSelection(coverage, plan) {
				return authorcustody.ErrConflict
			}
			proof, err := ReadTarpBackupWitness(ctx, db.NodeID(), staged, snap, namespace)
			if err != nil {
				return err
			}
			cut, err := authorCustodyCut(proof, plan.After.Revision)
			if err != nil {
				return err
			}
			cut.Rows = plan.After.Rows // The GraphStore selector verifies the full digest independently.
			if cut != plan.After {
				return authorcustody.ErrConflict
			}
			if err := owner.CheckPreparedSelection(*plan); err != nil {
				return err
			}
			lower, upper, err := observe(ctx, state.Identity, plan.Epoch)
			if err == nil && (!coverage.ValidAt(lower, upper) ||
				plan.ReceiptHandoff.Candidate.HighWaterMillis != 0 && plan.ReceiptHandoff.Candidate.HighWaterMillis > lower.UnixMilli()) {
				err = authorcustody.ErrConflict
			}
			return err
		})
}

func stoppedReceiptProfile(config *mutationreceipt.Config) (historycoverage.ReceiptEpochPolicy, error) {
	if config == nil {
		return historycoverage.ReceiptEpochPolicy{}, nil
	}
	policy := clearReceiptClockHighWater(*config)
	validator, err := mutationreceipt.New(policy)
	if err != nil {
		return historycoverage.ReceiptEpochPolicy{}, err
	}
	return historycoverage.ReceiptEpochPolicy{Epoch: policy.Epoch, Fingerprint: validator.PolicyFingerprint()}, nil
}

func matchesStoppedAuthorSelection(coverage *historycoverage.Verified, selection *authorcustody.Selection) bool {
	if coverage.Cut() != selection.Donor {
		return false
	}
	handoff := coverage.Transition().ReceiptHandoff
	if !handoff.IsRotation() {
		return selection.ReceiptHandoff == (historycoverage.ReceiptHandoffWitness{})
	}
	return selection.ReceiptHandoff.Policy == handoff.Successor &&
		selection.ReceiptHandoff.Candidate == coverage.ReceiptCandidate() &&
		selection.Before.Receipt.Profile() == handoff.Predecessor && selection.After.Receipt.Profile() == handoff.Successor
}
