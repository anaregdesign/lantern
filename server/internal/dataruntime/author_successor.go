package dataruntime

import (
	"context"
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
}

type stoppedAuthorSelection struct {
	options         AuthorSuccessorSnapshot
	before          authorcustody.Cut
	actual          historycoverage.Cut
	applicationTime time.Time
	prepared        bool
}

type stoppedAuthorSelectionKey struct{}

// StoppedSnapshotApplicationTime returns the qualified lower bound for a
// stopped authored transfer. Ordinary peer recovery supplies no such sample.
func StoppedSnapshotApplicationTime(ctx context.Context) time.Time {
	selection, _ := ctx.Value(stoppedAuthorSelectionKey{}).(*stoppedAuthorSelection)
	if selection == nil {
		return time.Time{}
	}
	return selection.applicationTime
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
	if err == nil && !p.options.Successor.ValidAt(lower, upper) {
		err = authorcustody.ErrConflict
	}
	return lower, upper, err
}

// Prove all required author points against the already consumed artifact
// before any native staging can begin.
func (p *stoppedAuthorSelection) prove() error {
	cut, err := p.options.Stream.Cut()
	if err != nil || cut != p.options.Successor.Cut() {
		return errors.Join(errAuthorHistoryProof, err)
	}
	if err := p.options.Successor.CheckCut(cut, p.options.Stream.OriginPoint); err != nil {
		return err
	}
	lower, _, err := p.sample()
	if err != nil {
		return err
	}
	p.actual, p.applicationTime = cut, lower
	return nil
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
		if _, _, err := p.sample(); err != nil {
			return err
		}
		if err := p.options.Owner.BeginSelection(p.options.Successor, p.actual, p.options.Stream.OriginPoint, beforeCut, afterCut); err != nil {
			return err
		}
		p.prepared = true
		// The independent checkpoint write may outlast the prior observation.
		_, _, err = p.sample()
		return err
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
	if state.Phase != authorcustody.Frozen || options.Successor.Transition() != state.Transition {
		return authorcustody.ErrConflict
	}
	if err := CheckAuthorCoverageEpoch(options.Prior, state.Identity, state.Epoch); err != nil {
		return err
	}
	var policy *mutationreceipt.Config
	if receipt != nil {
		policy = &receipt.Receipt
	}
	before, err := VerifyStoppedAuthorCut(ctx, db, namespace, options.Prior, policy, false)
	if err != nil {
		return err
	}
	if _, err := options.Owner.CheckFrozen(state.Epoch, before); err != nil {
		return err
	}
	selected := &stoppedAuthorSelection{before: before, options: options}
	if _, _, err := selected.sample(); err != nil {
		return err
	}
	runtime, err := newStoppedAuthorRuntime(ctx, db, graph, namespace, receipt, trackSearch, selected)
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
// selector. No new Generation is allocated. The caller finishes custody from
// the verified selected image after this storage operation.
func SelectStoppedAuthorPrepared(ctx context.Context, db *graphstore.DB, owner *authorcustody.Owner,
	namespace string, verify func(AuthorCoverageSelection, authorcustody.Identity, authorcustody.Epoch) (*historycoverage.Verified, error),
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
			if coverage.Cut() != plan.Donor {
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
			lower, upper, err := observe(ctx, state.Identity, plan.Epoch)
			if err == nil && !coverage.ValidAt(lower, upper) {
				err = authorcustody.ErrConflict
			}
			return err
		})
}
