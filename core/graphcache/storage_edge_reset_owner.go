package graphcache

import (
	"context"
	"errors"
	"fmt"
	"slices"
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
	removeEverySource       bool
}

func (e storedEdgeResetEffect) keeps(id graphstore.SourceID, row graphstore.Source) bool {
	return !e.removeEverySource && keepsStoredResetSource(id, row, e.dropThrough, e.pruneThrough)
}

// stageStoredEdgeResetRows reads only the committed bucket. The caller
// verifies its header and reset preimage on this exact cut. All survivor
// projections remain intact, including independently appended newer rows.
func stageStoredEdgeResetRows[S comparable, T any](
	ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, batch graphstore.Writer,
	key graphstore.EdgeKey[S], header graphstore.Edge, before storedResetSource, effect storedEdgeResetEffect,
	retirement *graphstore.MaskedEdgeSourceRetirement[S],
) error {
	resetID := graphstore.SourceID{}
	if retirement != nil {
		var after *graphstore.Edge
		var replacement *graphstore.Source
		if !effect.removeHeader {
			after = &effect.header
		}
		if effect.replacement.present {
			replacement = &effect.replacement.row
		}
		entry := graphstore.EdgeEntry[S]{Key: key, Edge: header}
		return rows.StageMaskedEdgeSourceRetirement(ctx, batch, entry, retirement, after, replacement)
	}
	survivor, changed := false, false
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
		changed = true
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if effect.requiresSurvivingSource && !survivor {
		return &storedWritePreimageMismatch{cause: fmt.Errorf("%w: scoped Edge reset lost its committed survivor", graphstore.ErrInvalidRow)}
	}
	if effect.removeHeader && survivor {
		return &storedWritePreimageMismatch{cause: fmt.Errorf("%w: scoped Edge Delete has an unexpected committed survivor", graphstore.ErrInvalidRow)}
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
		changed = true
	}
	if effect.removeHeader {
		return rows.DeleteEdge(batch, view.Generation, key)
	}
	if header != effect.header {
		return rows.UpdateEdge(batch, view.Generation, key, effect.header)
	}
	if changed {
		return rows.TouchEdgeSourceRevision(ctx, batch, view.Generation, key, header)
	}
	return nil
}

type ownedEdgeResetCut struct {
	edgeCausalPreimage
	reset storedResetSource
}

func (c ownedEdgeResetCut) equal(other ownedEdgeResetCut) bool {
	return c.edgeCausalPreimage.equal(other.edgeCausalPreimage) && c.reset.equal(other.reset)
}

// StoredEdgeResetOwner records the committed preimage of one accepted reset.
// Its row writer is independent of other pending Sources in the applied graph.
// One member of a Put batch can also own that batch's implicit endpoint plan.
// The serving caller controls publication.
type StoredEdgeResetOwner[S comparable, T any] struct {
	cache             *GraphCache[S, T]
	store             *storageResidency[S, T]
	key               graphstore.EdgeKey[S]
	lineage           uint64
	before, after     ownedEdgeResetCut
	effect            storedEdgeResetEffect
	retirement        *graphstore.MaskedEdgeSourceRetirement[S]
	floorOwner        *edgeFloorPublication
	unprojected       bool
	reelideAfterAck   bool
	certifiedTopology bool
	// Protected resets over a proved committed Vertex scope own their
	// original endpoint preimages through the WAL selection.
	protectedEndpoints *[2]storedEdgeEndpointBefore
	putEndpoints       *storedEdgePutEndpoints[S, T]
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
	if before.state().transition(op, reset.dropThrough, applicationTime) == supersededWrite {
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
		survives, err := owner.hasSurvivingSource(ctx, view)
		if err != nil {
			return nil, err
		}
		if survives {
			return owner, nil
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

var errFoundStoredResetSurvivor = errors.New("found a surviving Source after the reset")

// hasSurvivingSource checks only the ordered suffix that can survive this
// reset. Sources at or below the incoming HLC are covered by the reset.
func (o *StoredEdgeResetOwner[S, T]) hasSurvivingSource(ctx context.Context, view *graphstore.ReadView) (bool, error) {
	err := o.store.rows.VisitOrderedEdgeSourcesAfter(ctx, view, o.key, o.before.header, o.effect.dropThrough,
		func(id graphstore.SourceID, row graphstore.Source) error {
			if o.effect.keeps(id, row) {
				return errFoundStoredResetSurvivor
			}
			return nil
		})
	if errors.Is(err, errFoundStoredResetSurvivor) {
		return true, ctx.Err()
	}
	return false, err
}

func (o *StoredEdgeResetOwner[S, T]) prepareMaskedRetirement(ctx context.Context, view *graphstore.ReadView, budget *graphstore.EdgeSourceRetirementBudget) error {
	entry := graphstore.EdgeEntry[S]{Key: o.key, Edge: o.before.header}
	proof, err := o.store.rows.PrepareMaskedEdgeSourceRetirement(ctx, view, entry, o.effect.pruneThrough, o.effect.dropThrough, budget)
	o.retirement = proof
	return err
}

func (o *StoredEdgeResetOwner[S, T]) readCut(ctx context.Context, view *graphstore.ReadView) (ownedEdgeResetCut, error) {
	var cut ownedEdgeResetCut
	if view == nil || view.Database() != o.store.db || view.Lineage() != o.lineage {
		return cut, &storedWritePreimageMismatch{cause: graphstore.ErrGenerationChanged}
	}
	rows := o.store.rows
	before, err := readStoredEdgeCausalPreimage(ctx, rows, view, o.key)
	if err != nil {
		return cut, err
	}
	cut.edgeCausalPreimage = before
	if cut.present {
		cut.reset.row, cut.reset.present, err = rows.GetSource(view.Snapshot, view.Generation, o.key, graphstore.SourceID{})
		if err != nil {
			return cut, err
		}
	}
	return cut, nil
}

func (o *StoredEdgeResetOwner[S, T]) verifiedCut(ctx context.Context, view *graphstore.ReadView) (ownedEdgeResetCut, error) {
	cut, err := o.readCut(ctx, view)
	if err != nil {
		return cut, err
	}
	if !cut.equal(o.before) && !cut.equal(o.after) {
		return cut, &storedWritePreimageMismatch{cause: fmt.Errorf("%w: committed Edge reset preimage changed", graphstore.ErrInvalidRow)}
	}
	if o.certifiedTopology {
		if _, err := checkSettledEdgeHeaderIndexes(ctx, o.store.rows, view); err != nil {
			return cut, err
		}
		err = checkStoredEdgeTopology(ctx, o.store.rows, view, o.key, cut.present)
	} else if !cut.present {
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
	return o.storeRows(ctx, rows, snapshot, batch, generation, false)
}

func (o *StoredEdgeResetOwner[S, T]) storeRows(
	ctx context.Context, rows *graphstore.Rows[S, T], snapshot *tarp.Snapshot, batch graphstore.Writer,
	generation uint64, fresh bool,
) error {
	if fault := o.store.fault.Load(); fault != nil {
		return *fault
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return o.store.withBorrowedEdgeFloorCut(ctx, snapshot, generation, func(view *graphstore.ReadView) error {
		current, err := o.verifiedCut(ctx, view)
		if err != nil {
			return err
		}
		if fresh && !current.equal(o.before) {
			return &storedWritePreimageMismatch{cause: fmt.Errorf("%w: staged Edge reset lost its original cut", graphstore.ErrInvalidRow)}
		}
		if o.protectedEndpoints != nil {
			if err := o.cache.checkAppliedVertexTombstoneWitness(ctx, view); err != nil {
				return err
			}
			endpoints := [...]S{o.key.Tail, o.key.Head}
			checkEndpoint := checkStoredProtectedEdgeEndpointPreimage[S, T]
			if fresh {
				checkEndpoint = verifyStoredProtectedEdgeEndpointPreimage[S, T]
			}
			for i, endpoint := range endpoints {
				if i != 0 && endpoint == endpoints[0] {
					continue
				}
				if err := checkEndpoint(ctx, rows, view, endpoint, o.protectedEndpoints[i], true); err != nil {
					return err
				}
			}
		}
		if o.putEndpoints != nil {
			if err := o.putEndpoints.storeRows(ctx, rows, view, batch, fresh); err != nil {
				return err
			}
		}
		if current.present {
			var retirement *graphstore.MaskedEdgeSourceRetirement[S]
			if current.equal(o.before) {
				retirement = o.retirement
			}
			if err := stageStoredEdgeResetRows(ctx, rows, view, batch, o.key, current.header, current.reset, o.effect, retirement); err != nil {
				return err
			}
		} else if o.after.present {
			if !o.after.reset.present {
				return graphstore.ErrInvalidRow
			}
			if err := rows.ReplaceSource(batch, generation, o.key, graphstore.SourceID{}, nil, &o.after.reset.row); err != nil {
				return err
			}
			if err := rows.PutEdge(batch, generation, o.key, o.after.header); err != nil {
				return err
			}
		}
		overlay := edgeCausalOverlay{before: current.edgeCausalPreimage, after: o.after.edgeCausalPreimage}
		return stageEdgeCausalFloors(rows, batch, generation, o.key, overlay)
	})
}

// StoredEdgeResetBatch retains the independently verified reset effects of
// one WAL operation. It writes all members within the caller's one batch.
type StoredEdgeResetBatch[S comparable, T any] []*StoredEdgeResetOwner[S, T]

// IsDetachedTerminal reports whether this Original is a single retained
// bucket retirement with no implicit Vertex write plan.
func (owners StoredEdgeResetBatch[S, T]) IsDetachedTerminal() bool {
	if len(owners) != 1 {
		return false
	}
	owner := owners[0]
	return owner != nil && owner.effect.removeHeader && owner.putEndpoints == nil
}

// TouchesEdges reports whether an accepted reset owns a matching Edge key.
func (owners StoredEdgeResetBatch[S, T]) TouchesEdges(match func(EdgeKey[S]) bool) bool {
	for _, owner := range owners {
		if owner != nil && match(EdgeKey[S](owner.key)) {
			return true
		}
	}
	return false
}

// TouchesProtectedEndpoints reports whether a retained reset still requires
// a committed Vertex preimage for any matching endpoint.
func (owners StoredEdgeResetBatch[S, T]) TouchesProtectedEndpoints(match func(S) bool) bool {
	for _, owner := range owners {
		if owner != nil && (owner.protectedEndpoints != nil && (match(owner.key.Tail) || match(owner.key.Head)) ||
			owner.putEndpoints != nil && owner.putEndpoints.dependsOn(match)) {
			return true
		}
	}
	return false
}

// TouchesWrittenEndpoints reports whether this Put owns matching Vertex rows.
func (owners StoredEdgeResetBatch[S, T]) TouchesWrittenEndpoints(match func(S) bool) bool {
	for _, owner := range owners {
		if owner != nil && owner.putEndpoints != nil && owner.putEndpoints.touches(match) {
			return true
		}
	}
	return false
}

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

// StorageRetainedEdgeResetsPublished acknowledges the selected floor,
// topology and endpoint rows of an original retained WAL owner.
func (c *GraphCache[S, T]) StorageRetainedEdgeResetsPublished(previous, published graphstore.EdgeTombstoneWitness, owners StoredEdgeResetBatch[S, T]) error {
	c.mu.Lock()
	c.publicationGate.Lock()
	defer c.releaseStagedEdges()
	return c.finishStorageEdgeResetsLocked(previous, published, owners)
}

func (c *GraphCache[S, T]) finishStorageEdgeResetsLocked(previous, published graphstore.EdgeTombstoneWitness, owners StoredEdgeResetBatch[S, T]) error {
	if err := c.storageEdgeResetsPublishedLocked(previous, published, owners); err != nil {
		return err
	}
	for _, owner := range owners {
		if err := owner.storagePublishedLocked(); err != nil {
			return err
		}
	}
	if len(owners) != 0 && owners[0].putEndpoints != nil {
		return owners[0].putEndpoints.storagePublishedLocked()
	}
	return nil
}

func (c *GraphCache[S, T]) storageEdgeResetsPublishedLocked(previous, published graphstore.EdgeTombstoneWitness, owners StoredEdgeResetBatch[S, T]) error {
	if c.storage == nil {
		return graphstore.ErrGenerationChanged
	}
	changed := make(map[EdgeKey[S]]pendingEdgeFloorEdit)
	topology := make(map[EdgeKey[S]]pendingEdgeTopologyEdit)
	for _, owner := range owners {
		if owner == nil || owner.cache != c {
			return c.storage.fence(fmt.Errorf("%w: published reset has no applied Edge owner", graphstore.ErrInvalidRow))
		}
		if owner.floorOwner == nil {
			continue
		}
		key := EdgeKey[S](owner.key)
		pending := pendingEdgeFloorEdit{owner: owner.floorOwner, edgeCausalOverlay: owner.floorEdit()}
		if !pending.before.sameFloors(pending.after) {
			changed[key] = pending
		}
		if c.recordsPendingEdgeTopologyLocked() && pending.changesTopology() {
			topology[key] = pendingEdgeTopologyEdit{pendingEdgeFloorEdit: pending, lineage: owner.lineage}
		}
	}
	return c.acknowledgePendingEdgeEditsLocked(previous, published, changed, topology, nil)
}

func (o *StoredEdgeResetOwner[S, T]) floorEdit() edgeCausalOverlay {
	return edgeCausalOverlay{before: o.before.edgeCausalPreimage, after: o.after.edgeCausalPreimage}
}

// TryApplyStoredTerminalEdgePut owns a clean peer Put whose accepted D3
// transition leaves no retained bucket. The serving owner holds its mutation
// cut and must repair this exact owner on definite WAL refusal.
func (c *GraphCache[S, T]) TryApplyStoredTerminalEdgePut(
	ctx context.Context, item EdgeItem[S], stamp hlc.Timestamp,
) (*StoredEdgeResetOwner[S, T], error) {
	owner, _, err := c.tryApplyStoredPeerEdgePut(ctx, item, stamp, false)
	return owner, err
}

// TryApplyStoredPeerEdgePut retains the exact WAL owner of a clean singleton
// peer Put when it can prove the committed predecessor. A zero outcome leaves
// the caller on the ordinary Put path.
func (c *GraphCache[S, T]) TryApplyStoredPeerEdgePut(
	ctx context.Context, item EdgeItem[S], stamp hlc.Timestamp,
) (*StoredEdgeResetOwner[S, T], PutOutcome, error) {
	return c.tryApplyStoredPeerEdgePut(ctx, item, stamp, true)
}

func (c *GraphCache[S, T]) tryApplyStoredPeerEdgePut(
	ctx context.Context, item EdgeItem[S], stamp hlc.Timestamp, allowUnprojected bool,
) (*StoredEdgeResetOwner[S, T], PutOutcome, error) {
	if stamp == (hlc.Timestamp{}) || item.DerivedAggregate || c.publicationGate == nil {
		return nil, 0, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.publicationGate.Lock()
	defer c.publicationGate.Unlock()
	now := c.applicationTime()
	if c.storage == nil || c.storage.expectedGeneration != 0 || c.storage.graphSnapshotReplay {
		return nil, 0, nil
	}
	key := EdgeKey[S]{Tail: item.Tail, Head: item.Head}
	unprojected := allowUnprojected && c.usesSettledUnprojectedEdgeHeadersLocked() &&
		c.edges.bucket(key.Tail, key.Head) == nil
	op := putWriteAt(item.Expiration, item.CausalBarrier, now)
	if !unprojected && op != barrierWrite {
		return nil, 0, nil
	}
	view, err := c.storedEdgeResetView(ctx)
	if err != nil || view == nil {
		return nil, 0, err
	}
	if unprojected {
		plan, outcome, err := c.planSettledEdgePutLocked(ctx, view, key, nil, item, stamp, op, now)
		if err := errors.Join(err, ctx.Err(), view.Close()); err != nil {
			return nil, 0, err
		}
		if plan.reader == nil {
			return nil, outcome, nil
		}
		if err := c.checkUnprojectedEdgeRetirementsLocked(1); err != nil {
			return nil, 0, c.storage.fence(err)
		}
		c.applyStoredEdgeResetPlan(plan, false)
		return plan.reader.reset, outcome, nil
	}
	reset := storedReset{dropThrough: stamp, watermark: stamp}
	plan, err := c.planStoredEdgeResetOverPending(ctx, view, key, reset, barrierWrite, now, time.Time{})
	if err := errors.Join(err, ctx.Err(), view.Close()); err != nil {
		return nil, 0, err
	}
	if plan.reader == nil || !plan.reader.reset.effect.removeHeader || len(plan.reader.sources) != 0 {
		return nil, 0, nil
	}
	c.applyStoredEdgeResetPlan(plan, false)
	return plan.reader.reset, PutOutcomeExpired, nil
}

// BeginStoredPeerEdgePutsOverPending prepares live and nonterminal expired
// Puts across distinct existing Edges with independently retained Adds.
// The serving caller proves the pending owners under its publication cut.
// A nil transaction declines the request without applying it.
// committedEndpoints additionally proves that pending effects leave the
// relevant Vertex rows unchanged, allowing reads from the selected cut.
func (c *GraphCache[S, T]) BeginStoredPeerEdgePutsOverPending(
	ctx context.Context, items []EdgeItem[S], stamp hlc.Timestamp, committedEndpoints bool,
) (*EdgeResetTransaction[S, T], error) {
	if len(items) == 0 || stamp == (hlc.Timestamp{}) || c.publicationGate == nil {
		return nil, nil
	}
	c.mu.Lock()
	c.publicationGate.Lock()
	transferred := false
	defer func() {
		if !transferred {
			c.releaseStagedEdges()
		}
	}()
	view, err := c.storedEdgeResetView(ctx)
	if err != nil || view == nil {
		return nil, err
	}
	now := c.applicationTime()
	var endpointPreimages map[S]storedEdgeEndpointBefore
	certifyEndpoints := committedEndpoints && !slices.ContainsFunc(items, func(item EdgeItem[S]) bool { return !item.NoEndpointCreation })
	if committedEndpoints {
		endpointPreimages = make(map[S]storedEdgeEndpointBefore)
	}
	if certifyEndpoints {
		if err := c.checkAppliedVertexTombstoneWitness(ctx, view); err != nil {
			return nil, errors.Join(err, view.Close())
		}
	}
	seen := make(map[EdgeKey[S]]struct{}, len(items))
	plans := make([]plannedStoredEdgeReset[S, T], 0, len(items))
	hasPendingAdds := false
	for _, item := range items {
		key := EdgeKey[S]{Tail: item.Tail, Head: item.Head}
		if item.DerivedAggregate {
			return nil, view.Close()
		}
		if _, duplicate := seen[key]; duplicate {
			return nil, view.Close()
		}
		seen[key] = struct{}{}
		op := putWriteAt(item.Expiration, item.CausalBarrier, now)
		reset := storedReset{dropThrough: stamp, watermark: stamp}
		if op == resetWrite {
			live, err := c.storedResetEndpointsLive(ctx, view, key, now, endpointPreimages, certifyEndpoints)
			if err != nil || !live {
				return nil, errors.Join(err, view.Close())
			}
			reset.hasReplacement = true
			reset.replacement = weightValue{value: item.Weight, expiration: item.Expiration, hlc: stamp}
		}
		plan, err := c.planStoredEdgeResetOverPending(ctx, view, key, reset, op, now, time.Time{})
		if err != nil || plan.reader == nil || plan.reader.reset.effect.removeHeader {
			// A D3 reset over pending Adds must keep a committed Source.
			return nil, errors.Join(err, view.Close())
		}
		if certifyEndpoints && op == resetWrite {
			plan.reader.reset.protectedEndpoints = &[2]storedEdgeEndpointBefore{endpointPreimages[key.Tail], endpointPreimages[key.Head]}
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
	outcomes := make([]PutOutcome, len(plans))
	for i, plan := range plans {
		outcomes[i] = plan.effect.putOutcome()
	}
	tx := c.newPendingEdgeResetTransaction(plans, outcomes)
	transferred = true
	return tx, nil
}

func (c *GraphCache[S, T]) storedResetEndpointsLive(
	ctx context.Context, view *graphstore.ReadView, key EdgeKey[S], now time.Time, preimages map[S]storedEdgeEndpointBefore, checkPrimary bool,
) (bool, error) {
	if preimages == nil {
		return c.vertices.HasAt(key.Tail, now) && c.vertices.HasAt(key.Head, now), nil
	}
	for _, endpoint := range [...]S{key.Tail, key.Head} {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		before, known := preimages[endpoint]
		if !known {
			var err error
			before, err = c.readStoredResetEndpoint(ctx, view, endpoint, checkPrimary)
			if err != nil {
				return false, c.onlineStorageError(ctx, err)
			}
			preimages[endpoint] = before
		}
		if !before.present || !cache.IsLiveAt(before.meta.Expiration, now) {
			return false, nil
		}
	}
	return true, nil
}

func (c *GraphCache[S, T]) readStoredResetEndpoint(
	ctx context.Context, view *graphstore.ReadView, key S, checkPrimary bool,
) (storedEdgeEndpointBefore, error) {
	rows := c.storage.rows
	if checkPrimary && c.storage.receiptVertexHeaders {
		header, present, err := rows.GetVertexHeader(ctx, view.Snapshot, view.Generation, key)
		return storedEdgeEndpointBefore{meta: header.Metadata, present: present, receiptHeader: &header}, err
	}
	meta, present, err := rows.GetVertexMetadata(view.Snapshot, view.Generation, key)
	if err != nil {
		return storedEdgeEndpointBefore{}, err
	}
	if checkPrimary {
		// The serving owner proved the applied faults leave this Vertex
		// unchanged. Their pending Edges can still change its incidence.
		_, err = readVertexPrimaryMatching(rows, view.Snapshot, view.Generation, key, meta, present)
	}
	return storedEdgeEndpointBefore{meta: meta, present: present}, err
}

// BeginStoredPeerEdgeDeletesOverPending prepares point Deletes with live D4.
// A terminal Delete is eligible only when it masks all committed and pending
// Sources. A nonnil transaction accepts every requested Edge, in order.
func (c *GraphCache[S, T]) BeginStoredPeerEdgeDeletesOverPending(
	ctx context.Context, keys []EdgeKey[S], stamp hlc.Timestamp, expiration time.Time,
) (*EdgeResetTransaction[S, T], error) {
	tx, _, err := c.prepareStoredEdgeDeletesOverPending(ctx, keys, stamp, expiration, false)
	return tx, err
}

// PrepareStoredLocalEdgeDeletesOverPending shares the exact peer preimage
// planner and also admits local causal growth. Duplicate slots see the
// previous slot's result without claiming another copy of the original rows.
func (c *GraphCache[S, T]) PrepareStoredLocalEdgeDeletesOverPending(
	ctx context.Context, keys []EdgeKey[S], stamp hlc.Timestamp, expiration time.Time,
) (*EdgeResetTransaction[S, T], DeleteOutcomes, error) {
	return c.prepareStoredEdgeDeletesOverPending(ctx, keys, stamp, expiration, true)
}

func (c *GraphCache[S, T]) prepareStoredEdgeDeletesOverPending(
	ctx context.Context, keys []EdgeKey[S], stamp hlc.Timestamp, expiration time.Time, local bool,
) (*EdgeResetTransaction[S, T], DeleteOutcomes, error) {
	if len(keys) == 0 || stamp == (hlc.Timestamp{}) || c.publicationGate == nil {
		return nil, nil, nil
	}
	c.mu.Lock()
	c.publicationGate.Lock()
	transferred := false
	defer func() {
		if !transferred {
			c.releaseStagedEdges()
		}
	}()
	now := c.applicationTime()
	if !now.Before(expiration) {
		return nil, nil, nil
	}
	view, err := c.storedEdgeResetView(ctx)
	if err != nil || view == nil {
		return nil, nil, err
	}
	remaining := make(map[EdgeKey[S]]bool, len(keys))
	plans := make([]plannedStoredEdgeReset[S, T], 0, len(keys))
	var outcomes DeleteOutcomes
	if local {
		outcomes = make(DeleteOutcomes, len(keys))
	}
	hasPendingAdds := false
	newCausal := 0
	for i, key := range keys {
		if existed, duplicate := remaining[key]; duplicate {
			if !local {
				return nil, nil, view.Close()
			}
			outcomes[i] = DeleteOutcome{Accepted: true, Existed: existed}
			continue
		}
		plan, err := c.planStoredEdgeResetOverPending(ctx, view, key, storedReset{dropThrough: stamp}, deleteWrite, now, expiration)
		if err != nil || plan.reader == nil {
			return nil, nil, errors.Join(err, view.Close())
		}
		owner := plan.reader.reset
		remaining[key] = owner.after.present
		if local {
			outcomes[i] = DeleteOutcome{Accepted: true, Existed: owner.before.present}
			if !owner.before.state().hasEdgeCausalIdentity() {
				newCausal++
			}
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
	if err := c.checkEdgeCausalGrowthLocked(newCausal); err != nil {
		return nil, nil, err
	}
	tx := c.newPendingEdgeResetTransaction(plans, nil)
	transferred = true
	return tx, outcomes, nil
}

func (c *GraphCache[S, T]) newPendingEdgeResetTransaction(plans []plannedStoredEdgeReset[S, T], outcomes []PutOutcome) *EdgeResetTransaction[S, T] {
	owners := make(StoredEdgeResetBatch[S, T], len(plans))
	for i, plan := range plans {
		owner := plan.reader.reset
		owner.cache = c
		owners[i] = owner
	}
	return &EdgeResetTransaction[S, T]{cache: c, plans: plans, owners: owners, outcomes: outcomes}
}

func (c *GraphCache[S, T]) storedEdgeResetView(ctx context.Context) (*graphstore.ReadView, error) {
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
	if err := store.checkAppliedEdgeTombstoneCut(ctx, view); err != nil {
		return nil, c.onlineStorageError(ctx, errors.Join(err, view.Close()))
	}
	return view, nil
}

type plannedStoredEdgeReset[S comparable, T any] struct {
	key     EdgeKey[S]
	bucket  *weight
	reader  *pendingStoredEdgeReader[S, T]
	summary graph.EdgeSummary
	effect  causalEffect
}

func (c *GraphCache[S, T]) planStoredEdgeResetOverPending(
	ctx context.Context, view *graphstore.ReadView, key EdgeKey[S], reset storedReset, op causalWrite, now, deadline time.Time,
) (plan plannedStoredEdgeReset[S, T], err error) {
	if c.storage.hasPendingEdgeFloor(key) || c.storage.pendingEdgeTopology.edits[key].owner != nil ||
		c.storage.hasContributionEdgeDependencyLocked(key) {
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
	var before edgeCausalPreimage
	if c.appliedEdgeTombstoneWitness().Certified() {
		before, err = readStoredEdgeCausalFloors(ctx, c.storage.rows, view, physicalKey, header, true)
		if err != nil {
			return plan, c.onlineStorageError(ctx, err)
		}
	} else {
		before = c.appliedEdgeCausalPreimageLocked(key, header, true)
	}
	effect := before.state().transition(op, reset.dropThrough, now)
	if effect == supersededWrite || !header.HLC.Less(reset.dropThrough) {
		return plan, nil
	}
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
	reader, summary, err := pending.planOverlappingReset(ctx, view, reset, before, op, now, deadline, true)
	if err != nil && !errors.Is(err, ctx.Err()) {
		err = c.storage.fence(err)
	}
	return plannedStoredEdgeReset[S, T]{
		key: key, bucket: bucket, reader: reader, summary: summary, effect: effect,
	}, err
}

func (c *GraphCache[S, T]) applyStoredEdgeResetPlan(plan plannedStoredEdgeReset[S, T], selected bool) {
	bucket, next := plan.bucket, plan.reader
	owner := next.reset
	if bucket == nil && (owner.before.present || owner.after.present) {
		if owner.unprojected {
			c.storage.unprojectedEdgeCount--
		}
		next.reelideAfterAck = owner.unprojected || owner.reelideAfterAck
		bucket = newStoredWeight(owner.before.header, plan.summary)
		bucket.makeCold()
		if owner.after.present {
			tail, head, canonical := c.dict.internPair(plan.key.Tail, plan.key.Head)
			c.edges.mu.Lock()
			c.edges.insertBucketLocked(tail, head, bucket)
			c.edges.edgeCount++
			c.edges.noteIncomingEdgeLocked(head)
			c.edges.mu.Unlock()
			c.onEdgeAddedLocked(true, tail, head, canonical.Head)
		}
	}
	if bucket != nil {
		bucket.mu.Lock()
		owner.cache = c
		bucket.reader = next
		if bucket.changes == nil {
			bucket.changes = make(sourceChanges, 1)
		}
		bucket.changes[graphstore.SourceID{}] = sourceChange{source: owner.after.reset.row, deleted: !owner.effect.replacement.present}
		bucket.fold, bucket.storedSummaryInvalid = plan.summary, false
		bucket.lastHLC, bucket.lastOrdinal = owner.after.header.HLC, owner.after.header.LastOrdinal
		for _, row := range next.sources {
			row.owner.isolated.Store(true)
		}
		bucket.mu.Unlock()
		if owner.effect.removeHeader {
			c.storage.retainDetachedReset(next.base.key, bucket)
			c.removeEdgeBucketLocked(plan.key.Tail, plan.key.Head)
		}
	}
	overlay := next.reset.floorEdit()
	c.applyEdgeCausalOverlayLocked(plan.key, overlay)
	if c.appliedEdgeTombstoneWitness().Certified() {
		floorChanged := !overlay.before.sameFloors(overlay.after)
		topologyChanged := overlay.changesTopology() && c.recordsPendingEdgeTopologyLocked()
		if floorChanged || topologyChanged {
			next.reset.floorOwner = &edgeFloorPublication{}
		}
		if floorChanged {
			// A selected reset already owns the updated deadline rows.
			// Its witness acknowledgement samples that new cut.
			c.storage.retainEdgeFloorEditLocked(plan.key, next.reset.floorOwner, overlay, selected)
		}
		if topologyChanged {
			c.storage.pendingEdgeTopology.retain(plan.key, pendingEdgeTopologyEdit{
				pendingEdgeFloorEdit: pendingEdgeFloorEdit{owner: next.reset.floorOwner, edgeCausalOverlay: overlay},
				lineage:              next.reset.lineage,
			})
		}
	}
}

func (r *pendingStoredEdgeReader[S, T]) planOverlappingReset(
	ctx context.Context, view *graphstore.ReadView, reset storedReset, applied edgeCausalPreimage, op causalWrite, now, deadline time.Time, requireLiveEndpoints bool,
) (*pendingStoredEdgeReader[S, T], graph.EdgeSummary, error) {
	var summary graph.EdgeSummary
	if view.Lineage() != r.lineage {
		return nil, summary, graphstore.ErrGenerationChanged
	}
	owner, err := prepareStoredEdgeResetOwner(ctx, r.base, view, reset, op, now, deadline)
	if err != nil || owner == nil {
		return nil, summary, err
	}
	owner.reelideAfterAck = r.reelideAfterAck
	before := owner.before
	// A clean equal reset can reapply its original payload and prune rows.
	// An overlapping Add requires distinct before/after evidence.
	if (before.equal(owner.after) && len(r.sources) != 0) || !before.edgeCausalPreimage.equal(applied) {
		return nil, summary, nil
	}
	rows := r.base.store.rows
	if reset.hasReplacement && requireLiveEndpoints {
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
	err = projected.walkReset(ctx, view, before.header, before.present, func(id graphstore.SourceID, source graphstore.Source) error {
		summary.AddSource(source.Weight, source.Expiration, id.ContribID != (ContribID{}))
		return nil
	})
	return &projected, summary, err
}

func (r *pendingStoredEdgeReader[S, T]) visitResetPinned(ctx context.Context, view *graphstore.ReadView, header graphstore.Edge, present bool, visit func(graphstore.SourceID, graphstore.Source) error) error {
	cut, err := r.reset.verifiedCut(ctx, view)
	if err != nil {
		return err
	}
	if cut.header != header || cut.present != present || !r.resetPending && !cut.equal(r.reset.after) {
		return graphstore.ErrInvalidRow
	}
	return r.walkReset(ctx, view, header, present, visit)
}

func (r *pendingStoredEdgeReader[S, T]) walkReset(ctx context.Context, view *graphstore.ReadView, header graphstore.Edge, present bool, visit func(graphstore.SourceID, graphstore.Source) error) error {
	reset := r.reset.effect
	if reset.replacement.present {
		if err := visit(graphstore.SourceID{}, reset.replacement.row); err != nil {
			return err
		}
	}
	if !present {
		return ctx.Err()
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

// Pending Adds retain the reset's before/after proof until their WAL
// publications finish.
func (o *StoredEdgeResetOwner[S, T]) storagePublishedLocked() (err error) {
	var bucket *weight
	if o.effect.removeHeader {
		bucket = o.store.detachedReset(o.key)
	} else {
		bucket = o.cache.edges.bucket(o.key.Tail, o.key.Head)
	}
	if bucket == nil {
		return nil
	}
	bucket.mu.Lock()
	var settleUnprojected bool
	defer func() {
		bucket.mu.Unlock()
		if settleUnprojected {
			if settleErr := o.cache.reelideSettledEdgeLocked(EdgeKey[S](o.key), bucket, o.lineage); settleErr != nil {
				err = o.store.fence(settleErr)
			}
		}
	}()
	pending, ok := bucket.reader.(*pendingStoredEdgeReader[S, T])
	if !ok || pending.reset != o || !pending.resetPending {
		return nil
	}
	delete(bucket.changes, graphstore.SourceID{})
	if len(pending.sources) == 0 {
		if o.effect.removeHeader {
			o.store.releaseDetachedReset(o.key, bucket)
		} else if pending.reelideAfterAck {
			settleUnprojected = true
		} else {
			bucket.releaseWeightLocked()
		}
		return nil
	}
	next := *pending
	next.resetPending = false
	bucket.reader = &next
	return nil
}
