package dataruntime

import (
	"bytes"
	"context"
	"errors"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/replication"
	"github.com/anaregdesign/tarp"
)

type liveSnapshotSelectionKey struct{}

type liveSnapshotSelection struct {
	author    *AuthorCustodyRuntime
	epoch     authorcustody.Epoch
	donor     historycoverage.LiveSnapshotCut
	record    []byte
	at        time.Time
	before    authorcustody.Cut
	candidate authorcustody.Cut
}

func (s *Executor) admitAuthorSnapshot(ctx context.Context) (context.Context, error) {
	author := s.runtime.tarp.author
	if author == nil {
		return ctx, nil
	}
	if stopped := s.stoppedAuthorSelection(ctx); stopped != nil {
		return ctx, stopped.prove(ctx)
	}
	coverage, cut, err := replication.LiveSnapshotVerification(ctx)
	if err != nil {
		return ctx, err
	}
	if coverage != author.Coverage || cut.Proof == ([32]byte{}) || author.SampleSnapshotTime == nil {
		return ctx, connect.NewError(connect.CodeFailedPrecondition, errAuthorHistoryProof)
	}
	epoch, err := author.epoch(ctx)
	if err != nil {
		return ctx, err
	}
	if epoch.Certificate != coverage.Digest() {
		return ctx, errAuthorHistoryProof
	}
	at, err := author.SampleSnapshotTime(ctx, epoch)
	if err != nil {
		return ctx, err
	}
	selected, err := ReadAuthorCoverageSelection(ctx, s.runtime.tarp.db)
	if err != nil || !bytes.Equal(selected.Certificate, coverage.Bytes()) ||
		historycoverage.RosterDigest(selected.Roster) != coverage.ActiveRosterDigest() {
		return ctx, errors.Join(errAuthorHistoryProof, err)
	}
	raw, err := selected.marshal()
	if err != nil {
		return ctx, err
	}
	selection := &liveSnapshotSelection{author: author, epoch: epoch, donor: cut, record: raw, at: at}
	return context.WithValue(ctx, liveSnapshotSelectionKey{}, selection), nil
}

func (s *Executor) liveAuthorSnapshotSelection(ctx context.Context) *liveSnapshotSelection {
	live, _ := ctx.Value(liveSnapshotSelectionKey{}).(*liveSnapshotSelection)
	if live == nil || live.author != s.runtime.tarp.author {
		return nil
	}
	return live
}

func (s *Executor) stageSnapshotAuthority(ctx context.Context, gen uint64, writer graphstore.Writer) error {
	if live := s.liveAuthorSnapshotSelection(ctx); live != nil {
		writer.Put(tarpServiceKey(gen, tarpAuthorCoverage), live.record)
		return nil
	}
	return s.stoppedAuthorSelection(ctx).stageAuthority(gen, writer)
}

func (s *Executor) authorSnapshotSelector(ctx context.Context, validate func(uint64, uint64, *tarp.Snapshot) error,
) (func(uint64, uint64, *tarp.Snapshot) error, func(graphstore.GenerationSelectionWitness) error) {
	r := s.runtime.tarp
	live := s.liveAuthorSnapshotSelection(ctx)
	if live == nil {
		return s.stoppedAuthorSelection(ctx).selector(ctx, r.db, r.namespace, validate)
	}
	var before, after TarpBackupWitness
	read := func(active, staged uint64, snap *tarp.Snapshot) error {
		if err := validate(active, staged, snap); err != nil {
			return err
		}
		for _, gen := range [2]uint64{active, staged} {
			authority, err := readAuthorCoverageRow(ctx, snap, gen)
			if err != nil || !bytes.Equal(authority, live.record) {
				return &mutationlog.DefiniteWALAbort{Cause: errors.Join(errAuthorHistoryProof, err)}
			}
		}
		var err error
		before, err = ReadTarpBackupWitness(ctx, r.db.NodeID(), active, snap, r.namespace)
		if err == nil {
			after, err = ReadTarpBackupWitness(ctx, r.db.NodeID(), staged, snap, r.namespace)
		}
		if err != nil {
			return &mutationlog.DefiniteWALAbort{Cause: err}
		}
		return nil
	}
	reserve := func(w graphstore.GenerationSelectionWitness) error {
		prior, err := authorCustodyCut(before, w.Before.Revision)
		if err != nil || prior.Generation != w.Before.Generation {
			return &mutationlog.DefiniteWALAbort{Cause: errors.Join(errAuthorHistoryProof, err)}
		}
		prior.Rows = w.Before.Digest
		candidate, err := authorCustodyCut(after, w.After.Revision)
		if err != nil || candidate.Generation != w.After.Generation {
			return &mutationlog.DefiniteWALAbort{Cause: errors.Join(errAuthorHistoryProof, err)}
		}
		candidate.Rows = w.After.Digest
		if err := live.check(ctx); err != nil {
			return &mutationlog.DefiniteWALAbort{Cause: err}
		}
		if err := live.author.Owner.BeginRecovery(live.epoch, live.donor.Proof, prior, candidate); err != nil {
			return &mutationlog.DefiniteWALAbort{Cause: err}
		}
		if err := live.check(ctx); err != nil {
			// This callback still owns the writer gate and the generic native
			// selector has not run. Only this process can prove the refusal.
			return &mutationlog.DefiniteWALAbort{Cause: errors.Join(err, live.author.Owner.AbortRecovery(live.epoch, prior))}
		}
		live.before, live.candidate = prior, candidate
		return nil
	}
	return read, reserve
}

func (live *liveSnapshotSelection) check(ctx context.Context) error {
	coverage, cut, err := replication.LiveSnapshotVerification(ctx)
	if err != nil || coverage != live.author.Coverage || cut != live.donor {
		return errors.Join(errAuthorHistoryProof, err)
	}
	return live.author.Authorize(ctx, live.epoch)
}

// settleAuthorSnapshot consumes the outcome of the exact selector reserved by
// this live attempt. A cold owner can settle only the witnessed postimage.
func (s *Executor) settleAuthorSnapshot(ctx context.Context, selectionErr error) error {
	live := s.liveAuthorSnapshotSelection(ctx)
	if live == nil {
		return selectionErr
	}
	if selectionErr == nil {
		if err := live.author.Owner.FinishRecovery(live.epoch, live.candidate); err != nil {
			return &mutationlog.CommittedWALInterruption{Cause: err}
		}
		return nil
	}
	if exact, ok := selectionErr.(*tarp.OpError); ok && live.before.Generation != 0 &&
		exact.Operation == "apply" && exact.Outcome == tarp.NotApplied &&
		!errors.Is(exact, tarp.ErrUnhealthy) && !errors.Is(exact, tarp.ErrCommitUncertain) {
		if err := live.author.Owner.AbortRecovery(live.epoch, live.before); err != nil {
			return errors.Join(selectionErr, err)
		}
		return &mutationlog.DefiniteWALAbort{Cause: selectionErr}
	}
	return selectionErr
}
