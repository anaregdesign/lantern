package graphcache

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

type appliedEdgeKind uint8

const (
	// No applied bucket or scoped terminal owner is resident for this key.
	// The selected primary, rather than this state, decides durable absence.
	appliedEdgeUnprojected appliedEdgeKind = iota
	appliedEdgeCold
	appliedEdgeDirty
	appliedEdgeOwnedAbsence
)

type appliedEdgePreimage struct {
	edgeCausalPreimage
	kind           appliedEdgeKind
	summary        graph.EdgeSummary
	summaryInvalid bool
}

// edgeCausalPreimage is the predecessor for a single Edge edit. Its header
// includes the Source ordinal and distinguishes a zero HLC from absence.
type edgeCausalPreimage struct {
	present   bool
	header    graphstore.Edge
	barrier   hlc.Timestamp
	tombstone tombstoneEntry
}

func (p edgeCausalPreimage) state() causalState {
	return causalState{watermark: p.header.HLC, hasWatermark: p.present, barrier: p.barrier, tombstone: p.tombstone}
}

func (p edgeCausalPreimage) equal(other edgeCausalPreimage) bool {
	return p.present == other.present && p.header == other.header && p.sameFloors(other)
}

func (p edgeCausalPreimage) sameFloors(other edgeCausalPreimage) bool {
	return p.barrier == other.barrier && p.tombstone.matchesFloor(other.tombstone.floor())
}

func (p edgeCausalPreimage) matchesNormalized(committed edgeCausalPreimage, now time.Time) bool {
	// Snapshot normalization can drop an elapsed D4 before physical cleanup.
	if p.tombstone.ts == (hlc.Timestamp{}) && !committed.tombstone.expiration.After(now) {
		committed.tombstone = tombstoneEntry{}
	}
	return p.equal(committed)
}

type edgeCausalOverlay struct {
	before, after edgeCausalPreimage
}

type appliedEdgeCausalEdit struct {
	edgeCausalOverlay
	settled          bool
	applied          bool
	promoted         bool
	settleProjection bool
	projectedBucket  *weight
}

func (r AppliedEdgeRemovals[S]) settledPreimage(key EdgeKey[S]) (edgeCausalPreimage, bool) {
	edit, found := r.causal[key]
	if !found || !edit.settled {
		return edgeCausalPreimage{}, false
	}
	return edit.before, true
}

// The admitted postimage of a prior slot is the next slot's predecessor.
// An uncertified standalone storage binding still takes its applied before
// image from the current projection, before the write changes the bucket.
func (c *GraphCache[S, T]) edgeWritePreimageLocked(key EdgeKey[S], owner *AppliedEdgeRemovals[S]) (edgeCausalPreimage, bool, error) {
	if c.hasEdgeFloorReplayLocked() {
		before, err := c.replayedEdgePreimageLocked(key)
		return before, true, err
	}
	if owner == nil || owner.causal == nil {
		if err := c.checkEdgeFloorProducerLocked(false); err != nil {
			return edgeCausalPreimage{}, false, err
		}
		return edgeCausalPreimage{}, false, nil
	}
	edit := owner.causal[key]
	if edit.applied {
		return edit.after, true, nil
	}
	if edit.settled {
		return edit.before, true, nil
	}
	if c.edgeBarrierProjectionOmittedLocked() {
		return edgeCausalPreimage{}, false, errStoredEdgeAddNeedsOwner
	}
	header, present := c.appliedEdgeBucketHeaderLocked(key)
	return c.appliedEdgeCausalPreimageLocked(key, header, present), true, nil
}

// Admission uses the committed per-key cut plus the preceding accepted
// slots of this operation. Other uncommitted overlays never enter this fold.
func (c *GraphCache[S, T]) edgeAdmissionStateLocked(key EdgeKey[S], owner *AppliedEdgeRemovals[S]) causalState {
	if owner != nil {
		edit := owner.causal[key]
		if edit.settled && edit.applied {
			return edit.after.state()
		}
		if before, settled := owner.settledPreimage(key); settled {
			return before.state()
		}
	}
	return c.edgeCausalStateLocked(key.Tail, key.Head)
}

// prepareAppliedEdgeCausalEditsLocked captures the exact storage predecessor
// before a graph-first operation can mutate the resident bucket and floors.
func (c *GraphCache[S, T]) prepareAppliedEdgeCausalEditsLocked(
	ctx context.Context, keys []EdgeKey[S], owner *AppliedEdgeRemovals[S],
) error {
	return c.prepareAppliedEdgeCausalEditsOnCutLocked(ctx, keys, owner, nil, nil)
}

func (c *GraphCache[S, T]) prepareAppliedEdgeCausalEditsOnCutLocked(
	ctx context.Context, keys []EdgeKey[S], owner *AppliedEdgeRemovals[S], prepare func(*graphstore.ReadView) error, putPromotionAt *time.Time,
) error {
	if owner == nil || c.storage == nil || len(keys) == 0 {
		return nil
	}
	return c.withAppliedEdgeWriteCutLocked(ctx, func(view *graphstore.ReadView) error {
		if prepare != nil {
			if err := prepare(view); err != nil {
				return err
			}
		}
		return c.captureAppliedEdgeCausalEditsLocked(ctx, view, keys, owner, putPromotionAt, putPromotionAt != nil)
	})
}

func (c *GraphCache[S, T]) withAppliedEdgeWriteCutLocked(
	ctx context.Context, visit func(*graphstore.ReadView) error,
) (err error) {
	if err := c.checkEdgeFloorProducerLocked(true); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := c.StorageError(); err != nil {
		return err
	}
	view, err := c.storage.read()
	if err != nil {
		return c.storage.fence(err)
	}
	defer func() {
		if closeErr := view.Close(); closeErr != nil {
			err = c.storage.fence(errors.Join(err, closeErr))
		} else if err != nil && err != ErrStoredEdgeAddAwaitingReset &&
			!errors.Is(err, ctx.Err()) && !errors.Is(err, errStoredEdgeAddNeedsOwner) &&
			!errors.Is(err, ErrEdgeEndpointNotLive) && !errors.Is(err, ErrStoredVertexPutPreimage) && !errors.Is(err, ErrStoredVertexAbsencePending) {
			err = c.storage.fence(err)
		}
	}()
	if err := c.storage.checkAppliedEdgeTombstoneCut(ctx, view); err != nil {
		return err
	}
	return visit(view)
}

func (c *GraphCache[S, T]) captureAppliedEdgeCausalEditsLocked(
	ctx context.Context, view *graphstore.ReadView, keys []EdgeKey[S], owner *AppliedEdgeRemovals[S],
	projectionAt *time.Time, settleNew bool,
) error {
	owner.lineage = view.Lineage()
	owner.causal = make(map[EdgeKey[S]]appliedEdgeCausalEdit, len(keys))
	certified := c.appliedEdgeTombstoneWitness().Certified() && !c.storage.recoveryExpired
	for _, key := range keys {
		if _, captured := owner.causal[key]; captured {
			continue
		}
		if c.storage.hasPendingEdgeFloor(key) || c.storage.pendingEdgeTopology.edits[key].owner != nil ||
			c.storage.pendingExistingEdgeAppends[key].original.owner != nil || c.storage.hasContributionEdgeDependencyLocked(key) {
			return errStoredEdgeAddNeedsOwner
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		before, err := readStoredEdgeCausalPreimage(ctx, c.storage.rows, view, graphstore.EdgeKey[S](key))
		if err != nil {
			return err
		}
		if !before.present && (owner.protectedEndpoints != nil || settleNew) {
			if err := c.storage.rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, graphstore.EdgeKey[S](key)); err != nil {
				return err
			}
		}
		edit := appliedEdgeCausalEdit{
			edgeCausalOverlay: edgeCausalOverlay{before: before},
			settled:           certified,
			settleProjection:  certified && !before.present && settleNew,
		}
		if certified {
			applied := c.appliedEdgeHeaderLocked(key, c.edges.bucket(key.Tail, key.Head))
			if applied.kind == appliedEdgeOwnedAbsence || applied.kind == appliedEdgeDirty {
				return errStoredEdgeAddNeedsOwner
			}
			if !applied.agreesWithCommitted(before.header, before.present) {
				if projectionAt == nil || !before.present || applied.kind != appliedEdgeUnprojected || !c.usesSettledUnprojectedEdgeHeadersLocked() {
					return fmt.Errorf("%w: graph-first Edge differs from its applied causal preimage", graphstore.ErrInvalidRow)
				}
				bucket, err := c.prepareEdgeWritePromotionLocked(ctx, view, key, before, *projectionAt)
				if err != nil {
					return err
				}
				edit.promoted, edit.settleProjection, edit.projectedBucket = true, true, bucket
			}
		}
		owner.causal[key] = edit
	}
	return ctx.Err()
}

// Record the final accepted image of this key. Repeated slots share the
// original predecessor and replace the postimage in request order.
func (c *GraphCache[S, T]) recordAppliedEdgeCausalEditLocked(key EdgeKey[S], owner *AppliedEdgeRemovals[S], after edgeCausalPreimage) {
	if owner == nil || owner.causal == nil {
		return
	}
	edit := owner.causal[key]
	edit.after = after
	edit.applied = true
	owner.causal[key] = edit
	if edit.settled && owner.floorOwner != nil {
		c.storage.retainEdgeFloorEditLocked(key, owner.floorOwner, edit.edgeCausalOverlay, false)
		if c.recordsPendingEdgeTopologyLocked() {
			pending := owner.pendingTopologyEdit(edit)
			c.storage.pendingEdgeTopology.retain(key, pending)
			if owner.tracksExistingAppend(edit) {
				if c.storage.pendingExistingEdgeAppends == nil {
					c.storage.pendingExistingEdgeAppends = make(map[EdgeKey[S]]pendingExistingEdgeAppend)
				}
				c.storage.pendingExistingEdgeAppends[key] = pendingExistingEdgeAppend{original: pending}
			}
		}
	}
}

func (c *GraphCache[S, T]) storeAppliedEdgeCausalFloors(
	ctx context.Context, rows *graphstore.Rows[S, T], snapshot *tarp.Snapshot, batch graphstore.Writer,
	generation uint64, keys map[EdgeKey[S]]struct{}, owner AppliedEdgeRemovals[S],
) error {
	if c.storage == nil {
		return graphstore.ErrGenerationChanged
	}
	for key := range keys {
		pending := c.storage.pendingExistingEdgeAppends[key]
		if pending.terminal != nil && (!pending.terminal.acknowledged || c.storage.pendingContributionDeletes[key] != 0) {
			// The foreign writer can already have selected a new Edge witness
			// without having acknowledged this exact terminal handoff.
			return errStoredEdgeAddNeedsOwner
		}
	}
	return c.storage.withBorrowedEdgeFloorCut(ctx, snapshot, generation, func(view *graphstore.ReadView) error {
		if view.Lineage() != owner.lineage {
			return graphstore.ErrGenerationChanged
		}
		if owner.protectedEndpoints != nil {
			if err := c.checkStoredProtectedEdgePutEndpoints(ctx, rows, view, keys, owner.protectedEndpoints); err != nil {
				return err
			}
		}
		if owner.disjointEndpointPreimages != nil {
			if err := c.checkStoredDisjointEdgeEndpoints(ctx, view, keys, owner.disjointEndpointPreimages); err != nil {
				return err
			}
		}
		for key := range keys {
			edit, found := owner.causal[key]
			if !found || !edit.applied {
				return fmt.Errorf("%w: graph-first Edge has no accepted causal effect", graphstore.ErrInvalidRow)
			}
			pending := c.storage.pendingExistingEdgeAppends[key]
			if pending.terminal != nil {
				if !owner.tracksExistingAppend(edit) || !pending.original.matchesTopology(owner.pendingTopologyEdit(edit)) {
					return errStoredEdgeAddNeedsOwner
				}
				if err := c.verifyTerminalAppendCutLocked(ctx, view, key, pending); err != nil {
					return err
				}
				continue
			}
			if owner.floorOwner != nil && edit.settled && !edit.before.sameFloors(edit.after) {
				pending := c.storage.pendingEdgeFloors[key]
				if !pending.matches(owner.floorOwner, edit.edgeCausalOverlay) {
					return fmt.Errorf("%w: graph-first Edge differs from its pending floor owner", graphstore.ErrInvalidRow)
				}
			}
			if owner.floorOwner != nil && edit.settled && edit.changesTopology() && c.recordsPendingEdgeTopologyLocked() {
				want := pendingEdgeTopologyEdit{
					pendingEdgeFloorEdit: pendingEdgeFloorEdit{owner: owner.floorOwner, edgeCausalOverlay: edit.edgeCausalOverlay},
					lineage:              owner.lineage,
				}
				if !c.storage.pendingEdgeTopology.edits[key].matchesTopology(want) {
					return fmt.Errorf("%w: graph-first Edge differs from its pending topology owner", graphstore.ErrInvalidRow)
				}
			}
			header, present := c.appliedEdgeBucketHeaderLocked(key)
			if header != edit.after.header || present != edit.after.present {
				return fmt.Errorf("%w: graph-first Edge header differs from the accepted effect", graphstore.ErrInvalidRow)
			}
			physical := graphstore.EdgeKey[S](key)
			before, err := readStoredEdgeCausalPreimage(ctx, rows, view, physical)
			if err != nil {
				return err
			}
			if !before.equal(edit.before) {
				if !owner.tracksExistingAppend(edit) || pending.retired == nil ||
					!pending.original.matchesTopology(owner.pendingTopologyEdit(edit)) || !before.equal(*pending.retired) {
					return fmt.Errorf("%w: graph-first Edge causal preimage changed before publication", graphstore.ErrInvalidRow)
				}
				if err := rows.VerifyNoEdgeRows(ctx, snapshot, generation, physical); err != nil {
					return err
				}
			}
			if edit.settleProjection {
				if _, err := checkSettledEdgeHeaderIndexes(ctx, rows, view); err != nil {
					return err
				}
				if err := checkStoredEdgeTopology(ctx, rows, view, physical, before.present); err != nil {
					return err
				}
			} else if !before.present && (owner.protectedEndpoints != nil || owner.disjointEndpointPreimages != nil) {
				if err := rows.VerifyNoEdgeRows(ctx, snapshot, generation, physical); err != nil {
					return err
				}
			}
			if owner.preservesFloors {
				continue
			}
			if err := stageEdgeCausalFloors(rows, batch, generation, physical, edit.edgeCausalOverlay); err != nil {
				return err
			}
		}
		return ctx.Err()
	})
}

func (c *GraphCache[S, T]) appliedEdgeBucketHeaderLocked(key EdgeKey[S]) (graphstore.Edge, bool) {
	bucket := c.edges.bucket(key.Tail, key.Head)
	if bucket == nil {
		return graphstore.Edge{}, false
	}
	return edgeBucketHeader(bucket), true
}

func (p edgeCausalPreimage) retireBucket() edgeCausalOverlay {
	after := p
	after.barrier = graphstore.EdgeRetirementBarrier(p.barrier, p.header.HLC)
	after.present, after.header = false, graphstore.Edge{}
	return edgeCausalOverlay{before: p, after: after}
}

func (p edgeCausalPreimage) afterDelete(bucket *weight, stamp hlc.Timestamp, deadline time.Time) edgeCausalPreimage {
	return p.withBucket(bucket).afterDeleteFloors(stamp, deadline)
}

func (p edgeCausalPreimage) afterDeleteFloors(stamp hlc.Timestamp, deadline time.Time) edgeCausalPreimage {
	if !stamp.Less(p.barrier) {
		p.barrier = hlc.Timestamp{}
	}
	if retained, accepted := p.tombstone.replace(stamp, deadline); accepted {
		p.tombstone = retained
	}
	return p
}

func (p edgeCausalPreimage) afterFloorFreeDelete() edgeCausalPreimage {
	p = p.withBucket(nil)
	p.barrier = hlc.Timestamp{}
	return p
}

func (p edgeCausalPreimage) withBucket(bucket *weight) edgeCausalPreimage {
	if bucket == nil {
		return p.withHeader(graphstore.Edge{}, false)
	}
	return p.withHeader(edgeBucketHeader(bucket), true)
}

func (p edgeCausalPreimage) withHeader(header graphstore.Edge, present bool) edgeCausalPreimage {
	p.present, p.header = present, graphstore.Edge{}
	if present {
		p.header = header
	}
	return p
}

// applyEdgeCausalOverlayLocked installs the accepted floors and accounts for
// the union with the bucket HLC after the caller edits the bucket.
func (c *GraphCache[S, T]) applyEdgeCausalOverlayLocked(key EdgeKey[S], overlay edgeCausalOverlay) {
	c.applyEdgeCausalOverlayWithUndoLocked(key, overlay, nil)
}

func (c *GraphCache[S, T]) applyEdgeCausalOverlayWithUndoLocked(
	key EdgeKey[S], overlay edgeCausalOverlay, undo *stagedIndexedDeadlineUndo[EdgeKey[S], hlc.Timestamp],
) {
	before, after := overlay.before, overlay.after
	retire := before.present && !after.present
	if (retire || !before.sameFloors(after)) && c.hasEdgeFloorReplayLocked() {
		if !c.storeReplayedEdgeTransitionLocked(key,
			graphstore.EdgeCausalFloors{Barrier: before.barrier, Tombstone: before.tombstone.floor()},
			graphstore.EdgeCausalFloors{Barrier: after.barrier, Tombstone: after.tombstone.floor()}, retire) {
			return
		}
	}
	if before.barrier != after.barrier {
		c.setEdgeBarrierProjectionLocked(key, after.barrier)
	}
	if !before.tombstone.matchesFloor(after.tombstone.floor()) {
		c.setEdgeTombstoneProjectionLocked(key, after.tombstone, undo)
		c.accountEdgeTombstoneDeadlineLocked(key, before.tombstone.expiration, after.tombstone.expiration)
	}
	c.updateEdgeCausalIdentityLocked(key, before.state().hasEdgeCausalIdentity(), after.state().hasEdgeCausalIdentity())
}

func (c *GraphCache[S, T]) setEdgeBarrierProjectionLocked(key EdgeKey[S], barrier hlc.Timestamp) {
	if c.storage != nil && c.storage.omitsSettledEdgeBarriers {
		// The caller still owns the causal edit and its accounting. Its
		// original WAL or staged row writer owns the durable replacement.
		return
	}
	if barrier == (hlc.Timestamp{}) {
		delete(c.edgeCausalBarriers, key)
		if len(c.edgeCausalBarriers) == 0 {
			c.edgeCausalBarriers = nil
		}
		return
	}
	if c.edgeCausalBarriers == nil {
		c.edgeCausalBarriers = make(map[EdgeKey[S]]hlc.Timestamp)
	}
	c.edgeCausalBarriers[key] = barrier
}

func (c *GraphCache[S, T]) restoreEdgeTombstoneProjectionLocked(key EdgeKey[S], before tombstoneEntry) {
	c.setEdgeTombstoneProjectionLocked(key, before, nil)
}

func (c *GraphCache[S, T]) setEdgeTombstoneProjectionLocked(
	key EdgeKey[S], floor tombstoneEntry, undo *stagedIndexedDeadlineUndo[EdgeKey[S], hlc.Timestamp],
) {
	if c.storage != nil && c.storage.omitsSettledEdgeTombstoneDeadlines {
		return
	}
	heap := &c.edgeTombstoneDeadlines
	switch {
	case floor.ts == (hlc.Timestamp{}) && undo == nil:
		heap.remove(key)
	case floor.ts == (hlc.Timestamp{}):
		undo.remove(heap, key)
	case undo == nil:
		heap.upsert(key, floor.expiration, floor.ts)
	default:
		undo.upsert(heap, key, floor.expiration, floor.ts)
	}
}

func stageEdgeCausalFloors[S comparable, T any](
	rows *graphstore.Rows[S, T], batch graphstore.Writer, generation uint64, edge graphstore.EdgeKey[S], overlay edgeCausalOverlay,
) error {
	before, after := overlay.before, overlay.after
	key := graphstore.FloorKey[S]{Kind: graphstore.EdgeBarrier, Tail: edge.Tail, Head: edge.Head}
	if before.barrier != after.barrier {
		if err := storeFloor(rows, batch, generation, key, tombstoneEntry{ts: after.barrier}); err != nil {
			return err
		}
	}
	if !before.tombstone.matchesFloor(after.tombstone.floor()) {
		key.Kind = graphstore.EdgeTombstone
		return storeFloor(rows, batch, generation, key, after.tombstone)
	}
	return nil
}

func (c *GraphCache[S, T]) appliedEdgeCausalPreimageLocked(key EdgeKey[S], header graphstore.Edge, present bool) edgeCausalPreimage {
	tombstone, _ := c.edgeTombstoneLocked(key)
	return edgeCausalPreimage{
		present: present, header: header, barrier: c.edgeCausalBarriers[key], tombstone: tombstone,
	}
}

func edgeBucketHeader(bucket *weight) graphstore.Edge {
	bucket.mu.Lock()
	defer bucket.mu.Unlock()
	return graphstore.Edge{HLC: bucket.lastHLC, LastOrdinal: bucket.lastOrdinal}
}

// Take the resident witness before comparing it with a committed view. The
// cache lock keeps the adjacency and owner fixed. The bucket lock stabilizes
// its fold and journal, which ordinary readers can also access.
func (c *GraphCache[S, T]) appliedEdgePreimageLocked(key EdgeKey[S], bucket *weight) appliedEdgePreimage {
	applied := c.appliedEdgeHeaderLocked(key, bucket)
	if applied.kind == appliedEdgeCold || applied.kind == appliedEdgeUnprojected {
		applied.edgeCausalPreimage = c.appliedEdgeCausalPreimageLocked(key, applied.header, applied.present)
	}
	return applied
}

func (c *GraphCache[S, T]) appliedEdgeHeaderLocked(key EdgeKey[S], bucket *weight) appliedEdgePreimage {
	if c.storage != nil && c.storage.detachedReset(graphstore.EdgeKey[S](key)) != nil {
		return appliedEdgePreimage{kind: appliedEdgeOwnedAbsence}
	}
	if bucket == nil {
		return appliedEdgePreimage{kind: appliedEdgeUnprojected}
	}
	bucket.mu.Lock()
	defer bucket.mu.Unlock()
	if !bucket.cold || bucket.changes != nil {
		return appliedEdgePreimage{kind: appliedEdgeDirty}
	}
	return appliedEdgePreimage{
		kind:               appliedEdgeCold,
		edgeCausalPreimage: edgeCausalPreimage{header: graphstore.Edge{HLC: bucket.lastHLC, LastOrdinal: bucket.lastOrdinal}, present: true},
		summary:            bucket.fold,
		summaryInvalid:     bucket.storedSummaryInvalid,
	}
}

func (p appliedEdgePreimage) agreesWithCommitted(header graphstore.Edge, present bool) bool {
	if !present {
		return p.kind == appliedEdgeUnprojected
	}
	return p.kind == appliedEdgeCold && p.header == header
}

// readSettledEdgeWritePreimageLocked borrows the attempt's selected cut.
// A pending edit has its own predecessor and cannot use this reader.
func (c *GraphCache[S, T]) readSettledEdgeWritePreimageLocked(ctx context.Context, view *graphstore.ReadView, key EdgeKey[S]) (edgeCausalPreimage, error) {
	if c.storage.hasPendingEdgeFloor(key) || c.storage.pendingEdgeTopology.edits[key].owner != nil ||
		c.storage.hasContributionEdgeDependencyLocked(key) {
		return edgeCausalPreimage{}, errStoredEdgeAddNeedsOwner
	}
	return readStoredEdgeCausalPreimage(ctx, c.storage.rows, view, graphstore.EdgeKey[S](key))
}

// Clean writes still need a complete applied topology for installation and
// rollback. Keep this check separate from the durable predecessor decision.
// A checked primary without a resident bucket must never become an insert.
func (p edgeCausalPreimage) requireCompleteProjection(applied appliedEdgePreimage) error {
	if p.present && applied.kind == appliedEdgeUnprojected {
		return fmt.Errorf("%w: committed Edge has no applied topology descriptor", graphstore.ErrInvalidRow)
	}
	if !applied.agreesWithCommitted(p.header, p.present) {
		return fmt.Errorf("%w: committed Edge differs from its applied topology", graphstore.ErrInvalidRow)
	}
	return nil
}

func readStoredEdgeCausalPreimage[S comparable, T any](ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, key graphstore.EdgeKey[S]) (edgeCausalPreimage, error) {
	header, present, err := rows.GetEdge(view.Snapshot, view.Generation, key)
	if err != nil {
		return edgeCausalPreimage{}, err
	}
	return readStoredEdgeCausalFloors(ctx, rows, view, key, header, present)
}

func readStoredEdgeCausalFloors[S comparable, T any](
	ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, key graphstore.EdgeKey[S], header graphstore.Edge, present bool,
) (edgeCausalPreimage, error) {
	floors, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), key)
	if err != nil {
		return edgeCausalPreimage{}, err
	}
	return edgeCausalPreimage{
		header:    header,
		present:   present,
		barrier:   floors.Barrier,
		tombstone: tombstoneEntry{ts: floors.Tombstone.HLC, expiration: floors.Tombstone.Expiration},
	}, nil
}

func (s causalState) hasEdgeCausalIdentity() bool {
	return s.watermark != (hlc.Timestamp{}) || s.barrier != (hlc.Timestamp{}) || s.tombstone.ts != (hlc.Timestamp{})
}
