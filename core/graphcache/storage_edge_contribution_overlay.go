package graphcache

import (
	"context"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphstore"
)

// An ordinary Add journal can be edited by an independent point Delete
// while its WAL is pending. The bucket lock protects this shared journal.
type ordinaryStoredAppendEdit struct {
	changes          sourceChanges
	cutoff           time.Time
	retiredBase      *edgeCausalPreimage
	removedPreimages map[graphstore.SourceID]struct{}
}

func (r *pendingStoredEdgeReader[S, T]) allowsAbsentBase() bool {
	return r.created || r.resetPending && r.reset != nil && !r.reset.before.present ||
		r.ordinaryEdit != nil && r.ordinaryEdit.retiredBase != nil
}

func (r *pendingStoredEdgeReader[S, T]) allowsAbsentPreimage(id graphstore.SourceID) bool {
	if r.ordinaryEdit == nil {
		return false
	}
	_, removed := r.ordinaryEdit.removedPreimages[id]
	return removed || r.ordinaryEdit.retiredBase != nil
}

// A surviving bucket keeps its header unchanged. Only the request's live
// targets and the summary cross the read cut; dead rows need one cutoff.
type ordinaryContributionFold struct {
	bucket   *weight
	edit     *ordinaryStoredAppendEdit
	removed  sourceChanges
	fold     graph.EdgeSummary
	cutoff   time.Time
	terminal *terminalAppendDelete
}

func (c *GraphCache[S, T]) planOrdinaryContributionFoldsLocked(
	ctx context.Context, view *graphstore.ReadView, owner *AppliedContributionDeletes[S, T], now time.Time, preimage contributionDeletePreimage,
) (map[EdgeKey[S]]ordinaryContributionFold, error) {
	if len(c.storage.pendingExistingEdgeAppends) == 0 {
		return nil, nil
	}
	var folds map[EdgeKey[S]]ordinaryContributionFold
	for physical, targets := range owner.buckets {
		key := EdgeKey[S](physical)
		bucket := c.edges.bucket(key.Tail, key.Head)
		if bucket == nil {
			continue
		}
		fold, err := c.planOrdinaryContributionFoldLocked(ctx, view, key, owner.edgeBefore[key], bucket, targets, now, preimage)
		if err != nil {
			return nil, err
		}
		if fold.bucket != nil {
			if folds == nil {
				folds = make(map[EdgeKey[S]]ordinaryContributionFold)
			}
			folds[key] = fold
		}
	}
	return folds, nil
}

func (c *GraphCache[S, T]) planOrdinaryContributionFoldLocked(
	ctx context.Context, view *graphstore.ReadView, key EdgeKey[S], before edgeCausalPreimage, bucket *weight,
	targets map[graphstore.SourceID]appliedContributionSource, now time.Time, preimage contributionDeletePreimage,
) (ordinaryContributionFold, error) {
	bucket.mu.Lock()
	defer bucket.mu.Unlock()
	pending, tracked := c.storage.pendingExistingEdgeAppends[key]
	if preimage == contributionDeletePendingSharedAbsences {
		if !tracked || pending.original.lineage != view.Lineage() || pending.retired != nil || pending.terminal != nil ||
			!before.present || !before.equal(pending.original.before) || !before.equal(pending.original.after) ||
			!bucket.cold || bucket.reader != nil || bucket.changes != nil ||
			before.header != (graphstore.Edge{HLC: bucket.lastHLC, LastOrdinal: bucket.lastOrdinal}) {
			return ordinaryContributionFold{}, errStoredEdgeAddNeedsOwner
		}
		return c.planCleanAppendContributionFold(ctx, view, key, before.header, bucket, targets, now)
	}
	reader, ok := bucket.reader.(*pendingStoredEdgeReader[S, T])
	if !ok || !bucket.cold || reader.ordinaryEdit == nil || !tracked || pending.original.lineage != view.Lineage() ||
		!matchesEdgeTopology(pending.original.after, graphstore.Edge{HLC: bucket.lastHLC, LastOrdinal: bucket.lastOrdinal}, true) {
		return ordinaryContributionFold{}, nil
	}
	base := pending.original.before
	if pending.retired != nil {
		base = *pending.retired
	}
	if !base.equal(before) {
		return ordinaryContributionFold{}, ErrStoredContributionDeletePreimage
	}
	result := ordinaryContributionFold{
		bucket: bucket, edit: reader.ordinaryEdit, removed: make(sourceChanges, len(targets)),
	}
	if err := reader.visitPinned(ctx, view, before.header, before.present, func(id graphstore.SourceID, source graphstore.Source) error {
		if !cache.IsLiveAt(source.Expiration, now) {
			result.cutoff = now
			return nil
		}
		if _, remove := targets[id]; remove {
			result.removed[id] = sourceChange{source: source, deleted: true}
		} else {
			result.fold.AddSource(source.Weight, source.Expiration, id.ContribID != (ContribID{}))
		}
		return nil
	}); err != nil {
		return ordinaryContributionFold{}, err
	}
	if result.fold.Count == 0 {
		if c.storage.pendingContributionDeletes[key] != 0 || pending.original.before.header != pending.original.after.header {
			return ordinaryContributionFold{}, nil
		}
		terminal := terminalAppendDelete{cut: edgeCausalOverlay{before: before, after: before}}
		rows, physical := c.storage.rows, graphstore.EdgeKey[S](key)
		if before.present {
			allTargeted, err := exactTerminalContributionTargets(ctx, rows, view, physical, targets)
			if err != nil {
				return ordinaryContributionFold{}, err
			}
			if allTargeted {
				terminal.cut = before.retireBucket()
			} else {
				if preimage != contributionDeleteStored {
					return ordinaryContributionFold{}, nil
				}
				entry := graphstore.EdgeEntry[S]{Key: physical, Edge: before.header}
				digest, retained, err := rows.RetainedExpiredEdgeSourceDigest(ctx, view, entry, now, excludeTerminalContributionTargets(targets))
				if err != nil || !retained {
					return ordinaryContributionFold{}, err
				}
				terminal.retainedAt, terminal.retainedSources = now, digest
			}
		} else if err := checkTerminalAppendAbsence(ctx, rows, view, physical, before); err != nil {
			return ordinaryContributionFold{}, err
		}
		result.terminal = &terminal
	}
	return result, nil
}

// A Source-clean Append has no applied journal to edit. Keep its exact
// bucket and replace only the summary after proving a live selected survivor.
func (c *GraphCache[S, T]) planCleanAppendContributionFold(
	ctx context.Context, view *graphstore.ReadView, key EdgeKey[S], header graphstore.Edge, bucket *weight,
	targets map[graphstore.SourceID]appliedContributionSource, now time.Time,
) (ordinaryContributionFold, error) {
	rows, physical := c.storage.rows, graphstore.EdgeKey[S](key)
	if err := checkStoredEdgeTopology(ctx, rows, view, physical, true); err != nil {
		return ordinaryContributionFold{}, err
	}
	for _, source := range targets {
		if !source.found || !cache.IsLiveAt(source.source.Expiration, now) {
			return ordinaryContributionFold{}, errStoredEdgeAddNeedsOwner
		}
	}
	matched := 0
	summary, err := rows.SummarizeEdgeSources(ctx, view.Snapshot, view.Generation, physical, header, now, func(id graphstore.SourceID, source graphstore.Source) bool {
		before, deleting := targets[id]
		if deleting && before.source.Equal(source) {
			matched++
		}
		return !deleting
	})
	if err != nil {
		return ordinaryContributionFold{}, err
	}
	if matched != len(targets) {
		return ordinaryContributionFold{}, fmt.Errorf("%w: contribution Delete target differs from the selected Source order", graphstore.ErrInvalidRow)
	}
	if summary.Count == 0 {
		return ordinaryContributionFold{}, errStoredEdgeAddNeedsOwner
	}
	return ordinaryContributionFold{bucket: bucket, fold: summary.Retained}, nil
}

func exactTerminalContributionTargets[S comparable, T any](
	ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, key graphstore.EdgeKey[S],
	targets map[graphstore.SourceID]appliedContributionSource,
) (bool, error) {
	removed := false
	for row, err := range rows.Sources(ctx, view.Snapshot, view.Generation, key) {
		if err != nil {
			return false, err
		}
		target, requested := targets[row.ID]
		if !requested {
			return false, nil
		}
		if !target.found || !target.source.Equal(row.Source) {
			return false, graphstore.ErrInvalidRow
		}
		removed = true
	}
	return removed, ctx.Err()
}

func excludeTerminalContributionTargets(targets map[graphstore.SourceID]appliedContributionSource) func(graphstore.SourceEntry) (bool, error) {
	if targets == nil {
		return nil
	}
	return func(row graphstore.SourceEntry) (bool, error) {
		target, removing := targets[row.ID]
		if removing && (!target.found || !target.source.Equal(row.Source)) {
			return false, graphstore.ErrInvalidRow
		}
		return removing, nil
	}
}

func (c *GraphCache[S, T]) retainTerminalContributionFoldLocked(
	key EdgeKey[S], terminal *terminalAppendDelete, owner *AppliedContributionDeletes[S, T], now time.Time,
) edgeCausalOverlay {
	pending := c.storage.pendingExistingEdgeAppends[key]
	pending.terminal = terminal
	c.storage.pendingExistingEdgeAppends[key] = pending
	if owner.terminalAppends == nil {
		owner.terminalAppends = make(map[EdgeKey[S]]*terminalAppendDelete)
	}
	owner.terminalAppends[key] = terminal
	if pending.retired != nil {
		// The projected header had been the original Add's only remaining
		// incidence, even though its prior C2 already selected absence.
		c.storage.pendingEdgeTopology.release(key)
	}
	before := terminal.cut.before.withHeader(pending.original.after.header, true)
	retirement := before.retireBucket()
	c.storage.installContributionEdgeRetirementLocked(key, terminal.cut.before, retirement.after, now)
	return retirement
}

func (c *GraphCache[S, T]) applyTerminalContributionFoldLocked(
	key EdgeKey[S], fold ordinaryContributionFold, owner *AppliedContributionDeletes[S, T], now time.Time,
) {
	retirement := c.retainTerminalContributionFoldLocked(key, fold.terminal, owner, now)
	tailID, headID, _ := c.edges.lookupIDs(key.Tail, key.Head)
	c.edges.mu.Lock()
	fold.bucket.mu.Lock()
	fold.bucket.releaseWeightLocked()
	fold.bucket.fold = fold.fold
	fold.bucket.storedSummaryInvalid = false
	fold.bucket.mu.Unlock()
	c.edges.deleteLocked(tailID, headID)
	c.edges.mu.Unlock()
	c.applyEdgeCausalOverlayLocked(key, retirement)
	c.onEdgeDeletedLocked(tailID, headID, key.Head)
}

// Undo retains the scalar cutoff and only the pending entries this fold
// changes. The committed Source bucket is never part of the undo.
func (p ordinaryContributionFold) undo() func() {
	p.bucket.mu.Lock()
	defer p.bucket.mu.Unlock()
	before, invalid := p.bucket.fold, p.bucket.storedSummaryInvalid
	if p.edit == nil {
		return func() {
			p.bucket.mu.Lock()
			defer p.bucket.mu.Unlock()
			p.bucket.fold, p.bucket.storedSummaryInvalid = before, invalid
		}
	}
	changes := make(sourceChanges, len(p.removed))
	for id := range p.removed {
		if original, present := p.edit.changes[id]; present {
			changes[id] = original
		}
	}
	cutoff := p.edit.cutoff
	var expired []graphstore.SourceID
	if cutoff.Before(p.cutoff) {
		for id, change := range p.edit.changes {
			_, removing := p.removed[id]
			if !removing && !change.deleted && !cache.IsLiveAt(change.source.Expiration, p.cutoff) {
				expired = append(expired, id)
			}
		}
	}
	return func() {
		p.bucket.mu.Lock()
		defer p.bucket.mu.Unlock()
		p.edit.cutoff = cutoff
		for _, id := range expired {
			change := p.edit.changes[id]
			change.deleted = false
			p.edit.changes[id] = change
		}
		for id := range p.removed {
			if original, present := changes[id]; present {
				p.edit.changes[id] = original
			} else {
				delete(p.edit.changes, id)
			}
		}
		p.bucket.fold, p.bucket.storedSummaryInvalid = before, invalid
	}
}

func (p ordinaryContributionFold) apply() {
	p.bucket.mu.Lock()
	defer p.bucket.mu.Unlock()
	if p.edit != nil {
		for id, change := range p.removed {
			p.edit.changes[id] = change
		}
		if p.edit.cutoff.Before(p.cutoff) {
			p.edit.cutoff = p.cutoff
			for id, change := range p.edit.changes {
				if !cache.IsLiveAt(change.source.Expiration, p.cutoff) {
					change.deleted = true
					p.edit.changes[id] = change
				}
			}
		}
	}
	p.bucket.fold = p.fold
	p.bucket.storedSummaryInvalid = false
}

// A C2 ACK releases committed-only journal entries that its selected cut
// already removed. Original Add positions keep their suppression until
// their own WAL acknowledges, even after the D4 row is later collected.
func (c *GraphCache[S, T]) ordinaryContributionCleanupLocked(
	ctx context.Context, view *graphstore.ReadView, owner *AppliedContributionDeletes[S, T],
) ([]func(), error) {
	var cleanup []func()
	for key, targets := range owner.buckets {
		bucket := c.edges.bucket(key.Tail, key.Head)
		if bucket == nil {
			continue
		}
		release, err := ordinaryContributionBucketCleanup(ctx, view, bucket, targets, c.storage)
		if err != nil {
			return nil, err
		}
		if release != nil {
			cleanup = append(cleanup, release)
		}
	}
	return cleanup, nil
}

func ordinaryContributionBucketCleanup[S comparable, T any](
	ctx context.Context, view *graphstore.ReadView, bucket *weight,
	targets map[graphstore.SourceID]appliedContributionSource, store *storageResidency[S, T],
) (func(), error) {
	bucket.mu.Lock()
	defer bucket.mu.Unlock()
	reader, ok := bucket.reader.(*pendingStoredEdgeReader[S, T])
	if !ok || !bucket.cold || reader.ordinaryEdit == nil {
		return nil, nil
	}
	edit := reader.ordinaryEdit
	pending := make(map[graphstore.SourceID]*graphstore.Source, len(reader.sources))
	for _, source := range reader.sources {
		pending[source.ID] = source.before
	}
	var compact, removedPreimages []graphstore.SourceID
	for id, target := range targets {
		before, isPending := pending[id]
		if !edit.changes[id].deleted || isPending && (before == nil || !target.found || !target.source.Equal(*before)) {
			continue
		}
		_, found, err := store.rows.GetSource(view.Snapshot, view.Generation, reader.base.key, id)
		if err != nil {
			return nil, err
		}
		if !found {
			if isPending {
				removedPreimages = append(removedPreimages, id)
			} else {
				compact = append(compact, id)
			}
		}
	}
	if len(compact)+len(removedPreimages) == 0 {
		return nil, ctx.Err()
	}
	return func() {
		bucket.mu.Lock()
		defer bucket.mu.Unlock()
		for _, id := range compact {
			delete(edit.changes, id)
		}
		if len(removedPreimages) != 0 && edit.removedPreimages == nil {
			edit.removedPreimages = make(map[graphstore.SourceID]struct{}, len(removedPreimages))
		}
		for _, id := range removedPreimages {
			edit.removedPreimages[id] = struct{}{}
		}
	}, ctx.Err()
}
