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
	removeHeader            bool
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
	if effect.removeHeader && survivor {
		return fmt.Errorf("%w: scoped Edge Delete has an unexpected committed survivor", graphstore.ErrInvalidRow)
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
	if effect.removeHeader {
		return rows.DeleteEdge(batch, view.Generation, key)
	}
	return rows.UpdateEdge(batch, view.Generation, key, effect.header)
}

type ownedEdgeResetCut struct {
	present   bool
	header    graphstore.Edge
	reset     storedResetSource
	barrier   hlc.Timestamp
	tombstone tombstoneEntry
}

func (c ownedEdgeResetCut) equal(other ownedEdgeResetCut) bool {
	return c.present == other.present && c.header == other.header && c.reset.equal(other.reset) && c.barrier == other.barrier &&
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
	if err := base.store.checkAppliedEdgeTombstoneCut(ctx, view); err != nil {
		return nil, err
	}
	owner := &StoredEdgeResetOwner[S, T]{store: base.store, key: base.key, lineage: view.Lineage()}
	before, err := owner.readCut(ctx, view)
	if err != nil || !before.present {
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
		// A surviving Source keeps the committed header. A terminal
		// effect instead needs a distinct floor to certify bucket absence.
		for source, err := range base.store.rows.Sources(ctx, view.Snapshot, view.Generation, base.key) {
			if err != nil {
				return nil, err
			}
			if owner.effect.keeps(source.ID, source.Source) {
				return owner, nil
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// Complete absence alone cannot identify the publication. Require
		// a distinct D3 or D4 postimage of this original reset.
		switch op {
		case barrierWrite:
			if before.barrier == owner.after.barrier {
				return nil, nil
			}
		case deleteWrite:
			if owner.after.tombstone.ts != reset.dropThrough || !owner.after.tombstone.expiration.Equal(deadline) ||
				before.tombstone.ts == reset.dropThrough && before.tombstone.expiration.Equal(deadline) {
				return nil, nil
			}
		}
		owner.after.present = false
		owner.after.header = graphstore.Edge{}
		owner.effect.requiresSurvivingSource = false
		owner.effect.removeHeader = true
	}
	return owner, nil
}

func (o *StoredEdgeResetOwner[S, T]) readCut(ctx context.Context, view *graphstore.ReadView) (ownedEdgeResetCut, error) {
	var cut ownedEdgeResetCut
	if view == nil || view.Database() != o.store.db || view.Lineage() != o.lineage {
		return cut, graphstore.ErrGenerationChanged
	}
	rows := o.store.rows
	header, found, err := rows.GetEdge(view.Snapshot, view.Generation, o.key)
	if err != nil {
		return cut, err
	}
	cut.present, cut.header = found, header
	if found {
		cut.reset.row, cut.reset.present, err = rows.GetSource(view.Snapshot, view.Generation, o.key, graphstore.SourceID{})
		if err != nil {
			return cut, err
		}
	}
	state, err := readStoredEdgeCausalState(ctx, rows, view, o.key, header)
	cut.barrier, cut.tombstone = state.barrier, state.tombstone
	return cut, err
}

func (o *StoredEdgeResetOwner[S, T]) verifiedCut(ctx context.Context, view *graphstore.ReadView) (ownedEdgeResetCut, error) {
	cut, err := o.readCut(ctx, view)
	if err != nil {
		return cut, err
	}
	if !cut.equal(o.before) && !cut.equal(o.after) {
		return cut, fmt.Errorf("%w: committed Edge reset preimage changed", graphstore.ErrInvalidRow)
	}
	if !cut.present {
		err = o.store.rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, o.key)
	}
	return cut, err
}

// verifyAddCut distinguishes the originally accepted Add preimage from
// this reset's exact committed postimage. Retained D4 bytes remain evidence
// after their deadline because mutation recovery excludes storage cleanup.
// The caller proves Add ownership.
func (o *StoredEdgeResetOwner[S, T]) verifyAddCut(ctx context.Context, view *graphstore.ReadView, original graphstore.Edge) (bool, error) {
	if original != o.before.header {
		return false, fmt.Errorf("%w: Add preimage differs from the owned Edge reset", graphstore.ErrInvalidRow)
	}
	cut, err := o.verifiedCut(ctx, view)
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
		current, err := o.verifiedCut(ctx, view)
		if err != nil {
			return err
		}
		if !current.present {
			return nil // Exact terminal postimage already selected.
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

// StoredEdgeResetBatch retains the independently verified reset effects of
// one WAL operation. It writes all members within the caller's one batch.
type StoredEdgeResetBatch[S comparable, T any] []*StoredEdgeResetOwner[S, T]

func (owners StoredEdgeResetBatch[S, T]) StoreRows(
	ctx context.Context, rows *graphstore.Rows[S, T], snapshot *tarp.Snapshot, batch graphstore.Writer,
	generation uint64, keys StorageKeys[S],
) error {
	for _, owner := range owners {
		if err := owner.StoreRows(ctx, rows, snapshot, batch, generation, keys); err != nil {
			return err
		}
	}
	return nil
}

func (owners StoredEdgeResetBatch[S, T]) StoragePublished() {
	for _, owner := range owners {
		owner.StoragePublished()
	}
}

// TryApplyStoredTerminalEdgePut owns a clean peer Put whose accepted D3
// transition leaves no retained bucket. The serving owner holds its mutation
// cut and must repair this exact owner on definite WAL refusal.
func (c *GraphCache[S, T]) TryApplyStoredTerminalEdgePut(
	ctx context.Context, item EdgeItem[S], stamp hlc.Timestamp,
) (*StoredEdgeResetOwner[S, T], error) {
	if stamp == (hlc.Timestamp{}) || item.DerivedAggregate || c.publicationGate == nil ||
		!item.CausalBarrier && item.Expiration.IsZero() {
		return nil, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.publicationGate.Lock()
	defer c.publicationGate.Unlock()
	now := c.applicationTime()
	if putWriteAt(item.Expiration, item.CausalBarrier, now) != barrierWrite ||
		c.storage == nil || c.storage.expectedGeneration != 0 || c.storage.graphSnapshotReplay {
		return nil, nil
	}
	view, err := c.storedEdgeResetView()
	if err != nil || view == nil {
		return nil, err
	}
	key := EdgeKey[S]{Tail: item.Tail, Head: item.Head}
	reset := storedReset{dropThrough: stamp, watermark: stamp}
	plan, err := c.planStoredEdgeResetOverPending(ctx, view, key, reset, barrierWrite, now, time.Time{})
	if err := errors.Join(err, ctx.Err(), view.Close()); err != nil {
		return nil, err
	}
	if plan.reader == nil || !plan.reader.reset.effect.removeHeader || len(plan.reader.sources) != 0 {
		return nil, nil
	}
	c.applyStoredEdgeResetPlan(plan)
	return plan.reader.reset, nil
}

// TryApplyStoredEdgePutOverPending applies live and born-expired Puts to
// distinct existing buckets when at least one has independently owned Adds.
// All plans use one committed cut. A nil batch declines before application.
func (c *GraphCache[S, T]) TryApplyStoredEdgePutOverPending(
	ctx context.Context, items []EdgeItem[S], stamp hlc.Timestamp,
) (StoredEdgeResetBatch[S, T], []PutOutcome, error) {
	return c.tryApplyStoredEdgePutOverPending(ctx, items, stamp, false)
}

// TryApplyStoredEdgePutOverPendingFromCommittedEndpoints uses the same
// pinned cut for endpoint liveness and reset planning. The serving owner
// must exclude concurrent graph writes and prove that no applied, unpublished
// effect changes Vertex rows.
func (c *GraphCache[S, T]) TryApplyStoredEdgePutOverPendingFromCommittedEndpoints(
	ctx context.Context, items []EdgeItem[S], stamp hlc.Timestamp,
) (StoredEdgeResetBatch[S, T], []PutOutcome, error) {
	return c.tryApplyStoredEdgePutOverPending(ctx, items, stamp, true)
}

func (c *GraphCache[S, T]) tryApplyStoredEdgePutOverPending(
	ctx context.Context, items []EdgeItem[S], stamp hlc.Timestamp, committedEndpoints bool,
) (StoredEdgeResetBatch[S, T], []PutOutcome, error) {
	if len(items) == 0 || stamp == (hlc.Timestamp{}) || c.publicationGate == nil {
		return nil, nil, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.publicationGate.Lock()
	defer c.publicationGate.Unlock()
	view, err := c.storedEdgeResetView()
	if err != nil || view == nil {
		return nil, nil, err
	}
	now := c.applicationTime()
	var liveOnCut map[S]bool
	if committedEndpoints {
		liveOnCut = make(map[S]bool)
	}
	seen := make(map[EdgeKey[S]]struct{}, len(items))
	plans := make([]plannedStoredEdgeReset[S, T], 0, len(items))
	hasPendingAdds := false
	for _, item := range items {
		key := EdgeKey[S]{Tail: item.Tail, Head: item.Head}
		if item.DerivedAggregate {
			return nil, nil, view.Close()
		}
		if _, duplicate := seen[key]; duplicate {
			return nil, nil, view.Close()
		}
		seen[key] = struct{}{}
		op := putWriteAt(item.Expiration, item.CausalBarrier, now)
		reset := storedReset{dropThrough: stamp, watermark: stamp}
		if op == resetWrite {
			live, err := c.storedResetEndpointsLive(ctx, view, key, now, liveOnCut)
			if err != nil || !live {
				return nil, nil, errors.Join(err, view.Close())
			}
			reset.hasReplacement = true
			reset.replacement = weightValue{value: item.Weight, expiration: item.Expiration, hlc: stamp}
		}
		plan, err := c.planStoredEdgeResetOverPending(ctx, view, key, reset, op, now, time.Time{})
		if err != nil || plan.reader == nil || plan.reader.reset.effect.removeHeader {
			// Terminal D3 is owned only by the clean singleton lane.
			return nil, nil, errors.Join(err, view.Close())
		}
		hasPendingAdds = hasPendingAdds || len(plan.reader.sources) != 0
		plans = append(plans, plan)
	}
	if err := errors.Join(ctx.Err(), view.Close()); err != nil {
		return nil, nil, err
	}
	if !hasPendingAdds {
		return nil, nil, nil
	}
	owners := make(StoredEdgeResetBatch[S, T], len(plans))
	outcomes := make([]PutOutcome, len(plans))
	for i, plan := range plans {
		c.applyStoredEdgeResetPlan(plan)
		owners[i] = plan.reader.reset
		outcomes[i] = plan.effect.putOutcome()
	}
	return owners, outcomes, nil
}

func (c *GraphCache[S, T]) storedResetEndpointsLive(
	ctx context.Context, view *graphstore.ReadView, key EdgeKey[S], now time.Time, liveOnCut map[S]bool,
) (bool, error) {
	if liveOnCut == nil {
		return c.vertices.HasAt(key.Tail, now) && c.vertices.HasAt(key.Head, now), nil
	}
	for _, endpoint := range [...]S{key.Tail, key.Head} {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		live, known := liveOnCut[endpoint]
		if !known {
			var err error
			live, err = c.storage.rows.HasVertexAt(view.Rows(), endpoint, now)
			if err != nil {
				return false, c.storage.fence(err)
			}
			liveOnCut[endpoint] = live
		}
		if !live {
			return false, nil
		}
	}
	return true, nil
}

// TryApplyStoredEdgeDeleteOverPending applies delayed Deletes to distinct
// existing buckets with live D4. A terminal Delete removes the header only
// if it masks all of the committed and pending Sources. A nonnil batch
// means every Delete was accepted under the caller's serving cut.
func (c *GraphCache[S, T]) TryApplyStoredEdgeDeleteOverPending(
	ctx context.Context, keys []EdgeKey[S], stamp hlc.Timestamp, expiration time.Time,
) (StoredEdgeResetBatch[S, T], error) {
	if len(keys) == 0 || stamp == (hlc.Timestamp{}) || c.publicationGate == nil {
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
	view, err := c.storedEdgeResetView()
	if err != nil || view == nil {
		return nil, err
	}
	seen := make(map[EdgeKey[S]]struct{}, len(keys))
	plans := make([]plannedStoredEdgeReset[S, T], 0, len(keys))
	hasPendingAdds := false
	for _, key := range keys {
		if _, duplicate := seen[key]; duplicate {
			return nil, view.Close()
		}
		seen[key] = struct{}{}
		plan, err := c.planStoredEdgeResetOverPending(ctx, view, key, storedReset{dropThrough: stamp}, deleteWrite, now, expiration)
		if err != nil || plan.reader == nil {
			return nil, errors.Join(err, view.Close())
		}
		hasPendingAdds = hasPendingAdds || len(plan.reader.sources) != 0
		plans = append(plans, plan)
	}
	if err := errors.Join(ctx.Err(), view.Close()); err != nil {
		return nil, err
	}
	if !hasPendingAdds {
		return nil, nil
	}
	owners := make(StoredEdgeResetBatch[S, T], len(plans))
	for i, plan := range plans {
		c.applyStoredEdgeResetPlan(plan)
		owners[i] = plan.reader.reset
	}
	return owners, nil
}

func (c *GraphCache[S, T]) storedEdgeResetView() (*graphstore.ReadView, error) {
	store := c.storage
	if store == nil || store.recoveryExpired || !store.sourceOrderVerified.Load() {
		return nil, nil
	}
	if err := c.StorageError(); err != nil {
		return nil, err
	}
	view, err := store.read()
	if err != nil {
		return nil, store.fence(err)
	}
	return view, nil
}

type plannedStoredEdgeReset[S comparable, T any] struct {
	key      EdgeKey[S]
	bucket   *weight
	reader   *pendingStoredEdgeReader[S, T]
	summary  graph.EdgeSummary
	op       causalWrite
	effect   causalEffect
	stamp    hlc.Timestamp
	deadline time.Time
}

func (c *GraphCache[S, T]) planStoredEdgeResetOverPending(
	ctx context.Context, view *graphstore.ReadView, key EdgeKey[S], reset storedReset, op causalWrite, now, deadline time.Time,
) (plan plannedStoredEdgeReset[S, T], err error) {
	state := c.edgeCausalStateLocked(key.Tail, key.Head)
	effect := state.transition(op, reset.dropThrough, now)
	if effect == supersededWrite || !state.watermark.Less(reset.dropThrough) {
		return plan, nil
	}
	bucket := c.edges.bucket(key.Tail, key.Head)
	if bucket == nil {
		return plan, nil
	}
	bucket.mu.Lock()
	defer bucket.mu.Unlock()
	if !bucket.cold {
		return plan, nil
	}
	physicalKey := graphstore.EdgeKey[S](key)
	header := graphstore.Edge{HLC: bucket.lastHLC, LastOrdinal: bucket.lastOrdinal}
	var pending *pendingStoredEdgeReader[S, T]
	switch reader := bucket.reader.(type) {
	case *pendingStoredEdgeReader[S, T]:
		if reader.created || reader.pruneExpired || reader.reset != nil ||
			reader.header != header || now.Before(reader.appliedAt) ||
			len(reader.sources) == 0 || len(reader.sources) != len(bucket.changes) {
			return plan, nil
		}
		pending = reader
	case nil:
		if len(bucket.changes) != 0 || !c.storage.ownsEdgeReaders(c.edges) {
			return plan, nil
		}
		pending = &pendingStoredEdgeReader[S, T]{
			base:       &storedEdgeReader[S, T]{store: c.storage, key: physicalKey},
			generation: view.Generation, lineage: view.Lineage(), revision: view.Revision,
			header: header, appliedAt: now,
		}
	default:
		return plan, nil
	}
	if pending.base.store != c.storage || pending.base.key != physicalKey {
		return plan, nil
	}
	for _, row := range pending.sources {
		change, found := bucket.changes[row.ID]
		if row.owner == nil || row.before != nil || !found || change.deleted || !change.source.Equal(row.Source) ||
			!cache.IsLiveAt(row.Source.Expiration, now) {
			return plan, nil
		}
	}
	reader, summary, err := pending.planOverlappingReset(ctx, view, reset, state, op, now, deadline)
	if err != nil && !errors.Is(err, ctx.Err()) {
		err = c.storage.fence(err)
	}
	return plannedStoredEdgeReset[S, T]{
		key: key, bucket: bucket, reader: reader, summary: summary,
		op: op, effect: effect, stamp: reset.dropThrough, deadline: deadline,
	}, err
}

func (c *GraphCache[S, T]) applyStoredEdgeResetPlan(plan plannedStoredEdgeReset[S, T]) {
	bucket, next := plan.bucket, plan.reader
	bucket.mu.Lock()
	next.reset.cache = c
	bucket.reader = next
	if bucket.changes == nil {
		bucket.changes = make(sourceChanges, 1)
	}
	bucket.changes[graphstore.SourceID{}] = sourceChange{source: next.reset.after.reset.row, deleted: !next.reset.effect.replacement.present}
	bucket.fold, bucket.storedSummaryInvalid = plan.summary, false
	before, after := bucket.lastHLC, next.reset.after.header.HLC
	bucket.lastHLC = after
	for _, row := range next.sources {
		row.owner.isolated.Store(true)
	}
	bucket.mu.Unlock()
	c.updateEdgeWatermarkUsageLocked(plan.key, before, after)
	if plan.op == barrierWrite {
		c.recordEdgeCausalBarrierLocked(plan.key.Tail, plan.key.Head, plan.stamp)
	} else {
		c.clearEdgeCausalBarrierLocked(plan.key.Tail, plan.key.Head)
	}
	if plan.op == deleteWrite {
		c.setEdgeTombstoneLocked(plan.key.Tail, plan.key.Head, plan.stamp, plan.deadline)
	} else {
		c.clearEdgeTombstoneLocked(plan.key.Tail, plan.key.Head)
	}
	if next.reset.effect.removeHeader {
		c.storage.retainDetachedReset(next.base.key, bucket)
		c.deleteEdgeLocked(plan.key.Tail, plan.key.Head)
	}
}

func (r *pendingStoredEdgeReader[S, T]) planOverlappingReset(
	ctx context.Context, view *graphstore.ReadView, reset storedReset, state causalState, op causalWrite, now, deadline time.Time,
) (*pendingStoredEdgeReader[S, T], graph.EdgeSummary, error) {
	var summary graph.EdgeSummary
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
		if owner.effect.removeHeader && owner.effect.keeps(pending.ID, pending.Source) {
			return nil, summary, nil
		}
		if _, found, err := rows.GetSource(view.Snapshot, view.Generation, r.base.key, pending.ID); err != nil || found {
			return nil, summary, err
		}
	}
	projected := *r
	projected.reset, projected.resetPending = owner, true
	if owner.effect.removeHeader {
		return &projected, summary, ctx.Err() // All committed and pending Sources were proven masked.
	}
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
	cut, err := r.reset.verifiedCut(ctx, view)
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
	var bucket *weight
	if o.effect.removeHeader {
		bucket = o.store.detachedReset(o.key)
	} else {
		bucket = o.cache.edges.bucket(o.key.Tail, o.key.Head)
	}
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
		if o.effect.removeHeader {
			o.store.releaseDetachedReset(o.key, bucket)
		} else {
			bucket.releaseWeightLocked()
		}
		return
	}
	next := *pending
	next.resetPending = false
	bucket.reader = &next
}
