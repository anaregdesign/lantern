package graphcache

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

type storedResetSource struct {
	row     graphstore.Source
	present bool
}

func (s storedResetSource) equal(other storedResetSource) bool {
	return s.present == other.present && (!s.present || s.row.Equal(other.row))
}

type storedEdgeResetEffect struct {
	header                  graphstore.Edge
	replacement             storedResetSource
	dropThrough             hlc.Timestamp
	pruneThrough            time.Time
	requiresSurvivingSource bool
}

func (e storedEdgeResetEffect) keeps(id graphstore.SourceID, row graphstore.Source) bool {
	return keepsStoredResetSource(id, row, e.dropThrough, e.pruneThrough)
}

// stageStoredEdgeResetRows reads only the committed bucket. The caller
// verifies its header and reset preimage on this exact cut. All survivor
// projections remain intact, including independently appended newer rows.
func stageStoredEdgeResetRows[S comparable, T any](
	ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, batch graphstore.Writer,
	key graphstore.EdgeKey[S], header graphstore.Edge, before storedResetSource, effect storedEdgeResetEffect,
) error {
	resetID := graphstore.SourceID{}
	survivor := false
	for row, err := range rows.Sources(ctx, view.Snapshot, view.Generation, key) {
		if err != nil {
			return err
		}
		if row.ID.Ordinal > header.LastOrdinal {
			return graphstore.ErrInvalidRow
		}
		if row.ID == resetID {
			continue
		}
		if effect.keeps(row.ID, row.Source) {
			survivor = true
			continue
		}
		if err := rows.ReplaceSource(batch, view.Generation, key, row.ID, &row.Source, nil); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if effect.requiresSurvivingSource && !survivor {
		return fmt.Errorf("%w: scoped Edge reset lost its committed survivor", graphstore.ErrInvalidRow)
	}
	if !before.equal(effect.replacement) {
		var old, next *graphstore.Source
		if before.present {
			old = &before.row
		}
		if effect.replacement.present {
			next = &effect.replacement.row
		}
		if err := rows.ReplaceSource(batch, view.Generation, key, resetID, old, next); err != nil {
			return err
		}
	}
	return rows.UpdateEdge(batch, view.Generation, key, effect.header)
}

type ownedEdgeResetCut struct {
	header    graphstore.Edge
	reset     storedResetSource
	barrier   hlc.Timestamp
	tombstone tombstoneEntry
}

func (c ownedEdgeResetCut) equal(other ownedEdgeResetCut) bool {
	return c.header == other.header && c.reset.equal(other.reset) && c.barrier == other.barrier &&
		c.tombstone.ts == other.tombstone.ts && c.tombstone.expiration.Equal(other.tombstone.expiration)
}

// StoredEdgeResetOwner records the committed preimage of one accepted reset.
// Its row writer is independent of other pending Sources in the applied graph.
// It owns no endpoint rows. The serving caller controls publication.
type StoredEdgeResetOwner[S comparable, T any] struct {
	cache         *GraphCache[S, T]
	store         *storageResidency[S, T]
	key           graphstore.EdgeKey[S]
	lineage       uint64
	before, after ownedEdgeResetCut
	effect        storedEdgeResetEffect
}

// prepareStoredEdgeResetOwner compares the chosen reset against one committed
// existing bucket. The caller must separately prove admission in the applied
// graph and preserve surviving Add owners. A nil owner declines that scope.
func prepareStoredEdgeResetOwner[S comparable, T any](
	ctx context.Context, base *storedEdgeReader[S, T], view *graphstore.ReadView,
	reset storedReset, op causalWrite, applicationTime, deadline time.Time,
) (*StoredEdgeResetOwner[S, T], error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if base == nil || base.store == nil || view == nil || view.Database() != base.store.db {
		return nil, graphstore.ErrGenerationChanged
	}
	if applicationTime.IsZero() || reset.dropThrough == (hlc.Timestamp{}) {
		return nil, graphstore.ErrInvalidRow
	}
	switch op {
	case resetWrite:
		if !reset.hasReplacement || reset.watermark != reset.dropThrough || reset.replacement.hlc != reset.watermark ||
			!cache.IsLiveAt(reset.replacement.expiration, applicationTime) || !deadline.IsZero() {
			return nil, graphstore.ErrInvalidRow
		}
	case barrierWrite:
		if reset.hasReplacement || reset.watermark != reset.dropThrough || !deadline.IsZero() {
			return nil, graphstore.ErrInvalidRow
		}
	case deleteWrite:
		if reset.hasReplacement || reset.watermark != (hlc.Timestamp{}) || !applicationTime.Before(deadline) {
			return nil, graphstore.ErrInvalidRow
		}
	default:
		return nil, graphstore.ErrInvalidRow
	}
	owner := &StoredEdgeResetOwner[S, T]{store: base.store, key: base.key, lineage: view.Lineage()}
	before, present, err := owner.readCut(view)
	if err != nil || !present {
		return nil, err
	}
	state := causalState{watermark: before.header.HLC, hasWatermark: true, barrier: before.barrier, tombstone: before.tombstone}
	if state.transition(op, reset.dropThrough, applicationTime) == supersededWrite {
		return nil, nil
	}
	owner.before, owner.after = before, before
	owner.after.header.HLC = reset.watermark
	owner.after.reset = storedResetSource{}
	owner.after.barrier = hlc.Timestamp{}
	if reset.hasReplacement {
		owner.after.reset = storedResetSource{row: reset.replacement.sourceEntry().Source, present: true}
	}
	if op == deleteWrite {
		if retained, ok := before.tombstone.replace(reset.dropThrough, deadline); ok {
			owner.after.tombstone = retained
		}
	} else {
		owner.after.tombstone = tombstoneEntry{}
		if op == barrierWrite {
			owner.after.barrier = reset.dropThrough
		}
	}
	owner.effect = storedEdgeResetEffect{header: owner.after.header, replacement: owner.after.reset,
		dropThrough: reset.dropThrough, pruneThrough: applicationTime, requiresSurvivingSource: !reset.hasReplacement}
	if !reset.hasReplacement {
		// This lane keeps an existing committed bucket. Creating its next
		// header would require a different ownership proof.
		for source, err := range base.store.rows.Sources(ctx, view.Snapshot, view.Generation, base.key) {
			if err != nil {
				return nil, err
			}
			if owner.effect.keeps(source.ID, source.Source) {
				return owner, nil
			}
		}
		return nil, ctx.Err()
	}
	return owner, nil
}

func (o *StoredEdgeResetOwner[S, T]) readCut(view *graphstore.ReadView) (ownedEdgeResetCut, bool, error) {
	var cut ownedEdgeResetCut
	if view == nil || view.Database() != o.store.db || view.Lineage() != o.lineage {
		return cut, false, graphstore.ErrGenerationChanged
	}
	rows := o.store.rows
	header, found, err := rows.GetEdge(view.Snapshot, view.Generation, o.key)
	if err != nil || !found {
		return cut, found, err
	}
	cut.header = header
	cut.reset.row, cut.reset.present, err = rows.GetSource(view.Snapshot, view.Generation, o.key, graphstore.SourceID{})
	if err != nil {
		return cut, false, err
	}
	state, err := readStoredEdgeCausalState(rows, view, o.key, header)
	cut.barrier, cut.tombstone = state.barrier, state.tombstone
	return cut, true, err
}

func (o *StoredEdgeResetOwner[S, T]) verifiedCut(view *graphstore.ReadView) (ownedEdgeResetCut, error) {
	cut, found, err := o.readCut(view)
	if err != nil {
		return cut, err
	}
	if !found || !cut.equal(o.before) && !cut.equal(o.after) {
		return cut, fmt.Errorf("%w: committed Edge reset preimage changed", graphstore.ErrInvalidRow)
	}
	return cut, nil
}

// verifyAddCut distinguishes the originally accepted Add preimage from
// this reset's exact committed postimage. Retained D4 bytes remain evidence
// after their deadline because mutation recovery excludes storage cleanup.
// The caller proves Add ownership.
func (o *StoredEdgeResetOwner[S, T]) verifyAddCut(view *graphstore.ReadView, original graphstore.Edge) (bool, error) {
	if original != o.before.header {
		return false, fmt.Errorf("%w: Add preimage differs from the owned Edge reset", graphstore.ErrInvalidRow)
	}
	cut, err := o.verifiedCut(view)
	return err == nil && cut.equal(o.after), err
}

// StoreRows writes the owned reset and its exact floors against the WAL's
// borrowed cut. It can be invoked again when the WAL builds a spooled plan.
func (o *StoredEdgeResetOwner[S, T]) StoreRows(
	ctx context.Context, rows *graphstore.Rows[S, T], snapshot *tarp.Snapshot, batch graphstore.Writer,
	generation uint64, _ StorageKeys[S],
) error {
	if fault := o.store.fault.Load(); fault != nil {
		return *fault
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return o.store.withBorrowedRows(snapshot, generation, func(view *graphstore.ReadView) error {
		current, err := o.verifiedCut(view)
		if err != nil {
			return err
		}
		if err := stageStoredEdgeResetRows(ctx, rows, view, batch, o.key, current.header, current.reset, o.effect); err != nil {
			return err
		}
		key := graphstore.FloorKey[S]{Kind: graphstore.EdgeBarrier, Tail: o.key.Tail, Head: o.key.Head}
		if current.barrier != o.after.barrier {
			if err := storeFloor(rows, batch, generation, key, tombstoneEntry{ts: o.after.barrier}); err != nil {
				return err
			}
		}
		key.Kind = graphstore.EdgeTombstone
		if current.tombstone.ts != o.after.tombstone.ts || !current.tombstone.expiration.Equal(o.after.tombstone.expiration) {
			return storeFloor(rows, batch, generation, key, o.after.tombstone)
		}
		return nil
	})
}

// TryApplyStoredEdgePutOverPending applies one live or born-expired Put over
// owned Adds in an existing bucket. The caller holds the serving
// publication cut and publishes the returned owner with the original WAL
// operation. A nil owner declines before changing the applied graph.
func (c *GraphCache[S, T]) TryApplyStoredEdgePutOverPending(ctx context.Context, items []EdgeItem[S], stamp hlc.Timestamp) (*StoredEdgeResetOwner[S, T], PutOutcome, error) {
	if len(items) != 1 || stamp == (hlc.Timestamp{}) || c.publicationGate == nil || items[0].DerivedAggregate {
		return nil, 0, nil
	}
	item := items[0]
	c.mu.Lock()
	defer c.mu.Unlock()
	c.publicationGate.Lock()
	defer c.publicationGate.Unlock()
	now := c.applicationTime()
	key := EdgeKey[S]{Tail: item.Tail, Head: item.Head}
	op := putWriteAt(item.Expiration, item.CausalBarrier, now)
	reset := storedReset{dropThrough: stamp, watermark: stamp}
	if op == resetWrite {
		reset.hasReplacement = true
		reset.replacement = weightValue{value: item.Weight, expiration: item.Expiration, hlc: stamp}
	}
	owner, effect, err := c.applyStoredEdgeResetOverPendingLocked(ctx, key, reset, op, now, time.Time{})
	if err != nil || owner == nil {
		return nil, 0, err
	}
	return owner, effect.putOutcome(), nil
}

// TryApplyStoredEdgeDeleteOverPending applies one delayed Delete with a live
// D4 deadline and a committed surviving Source. A nonnil owner means the
// Delete was accepted and the Edge existed. The caller holds the serving cut.
func (c *GraphCache[S, T]) TryApplyStoredEdgeDeleteOverPending(ctx context.Context, keys []EdgeKey[S], stamp hlc.Timestamp, expiration time.Time) (*StoredEdgeResetOwner[S, T], error) {
	if len(keys) != 1 || stamp == (hlc.Timestamp{}) || c.publicationGate == nil {
		return nil, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.publicationGate.Lock()
	defer c.publicationGate.Unlock()
	now := c.applicationTime()
	if !now.Before(expiration) {
		return nil, nil
	}
	owner, _, err := c.applyStoredEdgeResetOverPendingLocked(ctx, keys[0], storedReset{dropThrough: stamp}, deleteWrite, now, expiration)
	return owner, err
}

func (c *GraphCache[S, T]) applyStoredEdgeResetOverPendingLocked(ctx context.Context, key EdgeKey[S], reset storedReset, op causalWrite, now, deadline time.Time) (*StoredEdgeResetOwner[S, T], causalEffect, error) {
	store := c.storage
	if store == nil || store.recoveryExpired || !store.sourceOrderVerified.Load() {
		return nil, supersededWrite, nil
	}
	if err := c.StorageError(); err != nil {
		return nil, supersededWrite, err
	}
	if reset.hasReplacement && (!c.vertices.HasAt(key.Tail, now) || !c.vertices.HasAt(key.Head, now)) {
		return nil, supersededWrite, nil
	}
	state := c.edgeCausalStateLocked(key.Tail, key.Head)
	effect := state.transition(op, reset.dropThrough, now)
	if effect == supersededWrite || !state.watermark.Less(reset.dropThrough) {
		return nil, supersededWrite, nil
	}
	bucket := c.edges.bucket(key.Tail, key.Head)
	if bucket == nil {
		return nil, supersededWrite, nil
	}
	owner, err := c.applyStoredEdgeResetBucket(ctx, bucket, graphstore.EdgeKey[S](key), reset, state, op, now, deadline)
	if err != nil || owner == nil {
		return nil, supersededWrite, err
	}
	if op == barrierWrite {
		c.recordEdgeCausalBarrierLocked(key.Tail, key.Head, reset.dropThrough)
	} else {
		c.clearEdgeCausalBarrierLocked(key.Tail, key.Head)
	}
	if op == deleteWrite {
		c.setEdgeTombstoneLocked(key.Tail, key.Head, reset.dropThrough, deadline)
	} else {
		c.clearEdgeTombstoneLocked(key.Tail, key.Head)
	}
	return owner, effect, nil
}

func (c *GraphCache[S, T]) applyStoredEdgeResetBucket(ctx context.Context, bucket *weight, key graphstore.EdgeKey[S], reset storedReset, state causalState, op causalWrite, now, deadline time.Time) (*StoredEdgeResetOwner[S, T], error) {
	bucket.mu.Lock()
	defer bucket.mu.Unlock()
	pending, ok := bucket.reader.(*pendingStoredEdgeReader[S, T])
	if !ok || !bucket.cold || pending.created || pending.pruneExpired || pending.reset != nil ||
		pending.base.store != c.storage || pending.base.key != key ||
		pending.header != (graphstore.Edge{HLC: bucket.lastHLC, LastOrdinal: bucket.lastOrdinal}) ||
		now.Before(pending.appliedAt) || len(pending.sources) == 0 || len(pending.sources) != len(bucket.changes) {
		return nil, nil
	}
	for _, row := range pending.sources {
		change, found := bucket.changes[row.ID]
		if row.owner == nil || row.before != nil || !found || change.deleted || !change.source.Equal(row.Source) ||
			!cache.IsLiveAt(row.Source.Expiration, now) {
			return nil, nil
		}
	}
	next, summary, err := pending.planOverlappingReset(ctx, reset, state, op, now, deadline)
	if err != nil {
		if errors.Is(err, ctx.Err()) {
			return nil, err
		}
		return nil, c.storage.fence(err)
	}
	if next == nil {
		return nil, nil
	}
	next.reset.cache = c
	bucket.reader = next
	bucket.changes[graphstore.SourceID{}] = sourceChange{source: next.reset.after.reset.row, deleted: !reset.hasReplacement}
	bucket.stored, bucket.storedSummaryInvalid = summary, false
	bucket.sum, bucket.minExp, bucket.lastFlushLen = summary.Weight, summary.Earliest, summary.Count
	bucket.lastHLC = reset.watermark
	for _, row := range next.sources {
		row.owner.isolated.Store(true)
	}
	return next.reset, nil
}

func (r *pendingStoredEdgeReader[S, T]) planOverlappingReset(ctx context.Context, reset storedReset, state causalState, op causalWrite, now, deadline time.Time) (next *pendingStoredEdgeReader[S, T], summary graph.EdgeSummary, err error) {
	view, err := r.base.store.read()
	if err != nil {
		return nil, summary, err
	}
	defer func() { err = errors.Join(err, view.Close()) }()
	if view.Lineage() != r.lineage {
		return nil, summary, graphstore.ErrGenerationChanged
	}
	owner, err := prepareStoredEdgeResetOwner(ctx, r.base, view, reset, op, now, deadline)
	if err != nil || owner == nil {
		return nil, summary, err
	}
	before := owner.before
	if before.equal(owner.after) || before.header != r.header || before.barrier != state.barrier || before.tombstone.ts != state.tombstone.ts ||
		!before.tombstone.expiration.Equal(state.tombstone.expiration) {
		return nil, summary, nil
	}
	rows := r.base.store.rows
	if reset.hasReplacement {
		for _, endpoint := range [...]S{r.base.key.Tail, r.base.key.Head} {
			live, err := rows.HasVertexAt(view.Rows(), endpoint, now)
			if err != nil || !live {
				return nil, summary, err
			}
		}
	}
	for _, pending := range r.sources {
		if _, found, err := rows.GetSource(view.Snapshot, view.Generation, r.base.key, pending.ID); err != nil || found {
			return nil, summary, err
		}
	}
	projected := *r
	projected.reset, projected.resetPending = owner, true
	err = projected.walkReset(ctx, view, before.header, func(id graphstore.SourceID, source graphstore.Source) error {
		summary.AddSource(source.Weight, source.Expiration, id.ContribID != (ContribID{}))
		return nil
	})
	return &projected, summary, err
}

func (r *pendingStoredEdgeReader[S, T]) visitResetPinned(ctx context.Context, view *graphstore.ReadView, header graphstore.Edge, present bool, visit func(graphstore.SourceID, graphstore.Source) error) error {
	if !present {
		return graphstore.ErrInvalidRow
	}
	cut, err := r.reset.verifiedCut(view)
	if err != nil {
		return err
	}
	if cut.header != header || !r.resetPending && !cut.equal(r.reset.after) {
		return graphstore.ErrInvalidRow
	}
	return r.walkReset(ctx, view, header, visit)
}

func (r *pendingStoredEdgeReader[S, T]) walkReset(ctx context.Context, view *graphstore.ReadView, header graphstore.Edge, visit func(graphstore.SourceID, graphstore.Source) error) error {
	reset := r.reset.effect
	if reset.replacement.present {
		if err := visit(graphstore.SourceID{}, reset.replacement.row); err != nil {
			return err
		}
	}
	return mergeStoredEdgeSources(ctx, r.sources, func(visit func(graphstore.SourceID, graphstore.Source) error) error {
		return r.base.store.rows.VisitOrderedEdgeSourcesAfter(ctx, view, r.base.key, header, reset.dropThrough, func(id graphstore.SourceID, row graphstore.Source) error {
			if !reset.keeps(id, row) {
				return nil
			}
			return visit(id, row)
		})
	}, visit, func(row storedEdgeAppendSource) error {
		if reset.keeps(row.ID, row.Source) {
			return visit(row.ID, row.Source)
		}
		return nil
	})
}

// StoragePublished acknowledges only this reset. Any pending Add keeps the
// reset's before/after proof until its own WAL has been repaired. The caller
// holds its serving publication cut.
func (o *StoredEdgeResetOwner[S, T]) StoragePublished() {
	if o == nil || o.cache == nil {
		return
	}
	bucket := o.cache.edges.bucket(o.key.Tail, o.key.Head)
	if bucket == nil {
		return
	}
	bucket.mu.Lock()
	defer bucket.mu.Unlock()
	pending, ok := bucket.reader.(*pendingStoredEdgeReader[S, T])
	if !ok || pending.reset != o || !pending.resetPending {
		return
	}
	delete(bucket.changes, graphstore.SourceID{})
	if len(pending.sources) == 0 {
		o.store.releaseWeightLocked(o.key, bucket)
		return
	}
	next := *pending
	next.resetPending = false
	bucket.reader = &next
}
