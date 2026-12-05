package graphcache

import (
	"context"
	"errors"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
)

func (s *storageResidency[S, T]) tracksVertexBarrierEdits() bool {
	return s != nil && s.trackVertexBarrierEdits && !s.graphSnapshotReplay
}

// The serving cache reads acknowledged D3 from its active cut. Private
// recovery, materialized replay and a detached image whose floors require
// physical expiry normalization still use the in-memory projection.
func (s *storageResidency[S, T]) readsSettledVertexBarriers() bool {
	return s.tracksVertexBarrierEdits() && !s.materializedVertexFloors.barriers
}

func (s *storageResidency[S, T]) tracksReplayVertexBarriers() bool {
	return s != nil && s.vertexFloorReplay.TracksBarriers()
}

func (c *GraphCache[S, T]) readsSettledVertexTombstones() bool {
	return c.vertexDeadlinesOwnMembership && c.storage != nil &&
		!c.storage.graphSnapshotReplay && !c.storage.materializedVertexFloors.tombstones
}

type appliedVertexBarrier[S comparable] struct {
	key   S
	stamp hlc.Timestamp
	known bool
}

// applyVertexBarrierPreimageLocked installs the exact D3 for one key while
// its causal state is changing. Ordinary operations discard the working value
// after applying; only an actual edit belongs in the WAL overlay.
func (c *GraphCache[S, T]) applyVertexBarrierPreimageLocked(key S, stamp hlc.Timestamp) {
	if c.storage.readsSettledVertexBarriers() || c.storage.tracksReplayVertexBarriers() {
		if edited, ok := c.vertexBarrierEdits[key]; ok {
			stamp = edited
		}
		c.applyingVertexBarrier = appliedVertexBarrier[S]{key: key, stamp: stamp, known: true}
	}
}

func (c *GraphCache[S, T]) releaseVertexBarrierPreimageLocked() {
	if c.storage.readsSettledVertexBarriers() || c.storage.tracksReplayVertexBarriers() {
		c.applyingVertexBarrier = appliedVertexBarrier[S]{}
	}
}

func (c *GraphCache[S, T]) vertexBarrierForApplyLocked(key S) hlc.Timestamp {
	if c.storage.readsSettledVertexBarriers() || c.storage.tracksReplayVertexBarriers() {
		if c.applyingVertexBarrier.known && c.applyingVertexBarrier.key == key {
			return c.applyingVertexBarrier.stamp
		}
		if c.storage.tracksReplayVertexBarriers() {
			stamp, _ := c.vertexBarrierFromReplayLocked(key)
			return stamp
		}
		return c.vertexBarrierEdits[key]
	}
	return c.vertexCausalBarriers[key]
}

// installSettledVertexBarrierLocked handles startup and committed expiry.
// Their before/after floor proof already belongs to the durable store.
func (c *GraphCache[S, T]) installSettledVertexBarrierLocked(key S, before, after hlc.Timestamp, knownIdentity bool) {
	if !c.storage.readsSettledVertexBarriers() {
		c.installVertexCausalBarrierLocked(key, after, knownIdentity)
		return
	}
	if stamp, edited := c.vertexBarrierEdits[key]; edited {
		if stamp == after {
			c.releaseVertexBarrierEditLocked(key, stamp)
		}
		return
	}
	if before != (hlc.Timestamp{}) || after == (hlc.Timestamp{}) {
		return
	}
	c.vertexBarrierCount++
	_, clocked := c.vertexHLC[key]
	_, tombstone := c.vertexTombstoneDeadlineLocked(key)
	c.updateVertexCausalIdentityLocked(key, knownIdentity || clocked || tombstone, true)
}

func (c *GraphCache[S, T]) appliedVertexBarrierOverrideLocked(key S) (graphstore.Floor, bool) {
	if c.storage.tracksReplayVertexBarriers() {
		stamp, _ := c.vertexBarrierFromReplayLocked(key)
		return graphstore.Floor{HLC: stamp}, true
	}
	if !c.storage.readsSettledVertexBarriers() {
		return graphstore.Floor{HLC: c.vertexCausalBarriers[key]}, true
	}
	stamp, changed := c.vertexBarrierEdits[key]
	return graphstore.Floor{HLC: stamp}, changed
}

func (c *GraphCache[S, T]) appliedVertexBarrierFromCutLocked(view *graphstore.ReadView, key S) (graphstore.Floor, error) {
	if c.storage.tracksReplayVertexBarriers() {
		stamp, err := c.vertexBarrierFromReplayLocked(key)
		return graphstore.Floor{HLC: stamp}, err
	}
	if floor, overridden := c.appliedVertexBarrierOverrideLocked(key); overridden {
		return floor, nil
	}
	if c.vertexBarrierCount == 0 {
		return graphstore.Floor{}, nil
	}
	if view == nil {
		return graphstore.Floor{}, c.storage.fence(graphstore.ErrGenerationChanged)
	}
	floor, _, err := c.storage.rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[S]{Kind: graphstore.VertexBarrier, Key: key})
	if err != nil {
		return graphstore.Floor{}, c.storage.fence(err)
	}
	return floor, nil
}

func (c *GraphCache[S, T]) vertexBarrierFromReplayLocked(key S) (hlc.Timestamp, error) {
	stamp, err := c.storage.vertexFloorReplay.GetBarrier(context.Background(), key)
	if err != nil {
		return hlc.Timestamp{}, c.storage.fence(err)
	}
	return stamp, nil
}

func (c *GraphCache[S, T]) storeReplayedVertexBarrierLocked(key S, stamp hlc.Timestamp) bool {
	if err := c.storage.vertexFloorReplay.PutBarrier(context.Background(), key, stamp); err != nil {
		_ = c.storage.fence(err)
		return false
	}
	if c.applyingVertexBarrier.known && c.applyingVertexBarrier.key == key {
		c.applyingVertexBarrier.stamp = stamp
	}
	return true
}

func (c *GraphCache[S, T]) trackVertexBarrierEditLocked(key S, stamp hlc.Timestamp) {
	if !c.storage.tracksVertexBarrierEdits() {
		return
	}
	if c.vertexBarrierEdits == nil {
		c.vertexBarrierEdits = make(map[S]hlc.Timestamp)
	}
	c.vertexBarrierEdits[key] = stamp
}

// Settled membership comes from the applied D4 cut when it is certified.
// Pending WAL edits override presence and absence. Materialized modes use
// their own retained deadlines.
func (c *GraphCache[S, T]) vertexTombstoneDeadlineLocked(key S) (time.Time, bool) {
	if c.storage != nil && c.storage.vertexFloorReplay != nil {
		floor, _ := c.vertexTombstoneFromReplayLocked(key)
		return floor.Expiration, floor.HLC != (hlc.Timestamp{})
	}
	if c.durableVertexTombstones.active {
		if edit, changed := c.vertexTombstoneEdits[key]; changed {
			return edit.expiration, edit.ts != (hlc.Timestamp{})
		}
		if c.storage.recoveryVertexTombstones != nil {
			if c.durableVertexTombstones.count == 0 {
				return time.Time{}, false
			}
			floor, found, err := c.storage.recoveryVertexTombstones.GetFloor(graphstore.FloorKey[S]{Kind: graphstore.VertexTombstone, Key: key})
			if err != nil {
				_ = c.storage.fence(err)
				return time.Time{}, false
			}
			if !found || !floor.Expiration.After(c.storage.recoveryAt) {
				return time.Time{}, false
			}
			return floor.Expiration, true
		}
		var floor graphstore.Floor
		err := c.storage.db.WithReadView(func(view *graphstore.ReadView) (err error) {
			floor, err = c.appliedVertexTombstoneFromCutLocked(view, key)
			return err
		})
		if err != nil {
			_ = c.storage.fence(err)
		}
		if !c.AppliedVertexTombstoneWitness().Certified() && c.storage.recoveryExpired && !floor.Expiration.After(c.storage.recoveryAt) {
			return time.Time{}, false
		}
		return floor.Expiration, floor.HLC != (hlc.Timestamp{})
	}
	if c.vertexDeadlinesOwnMembership {
		return c.vertexTombstoneDeadlines.deadline(key)
	}
	marker, present := c.vertexTombstones[key]
	return marker.expiration, present
}

// An already admitted implicit endpoint owner needs absence on its borrowed
// writer cut. The applied edit takes precedence; settled D4 membership on a
// certified cut comes from the durable row. The legacy and normalization
// paths still have a separate applied membership projection.
func (c *GraphCache[S, T]) hasAppliedVertexTombstoneOnCutLocked(ctx context.Context, view *graphstore.ReadView, key S) (bool, error) {
	if c.readsSettledVertexTombstones() && !c.storage.recoveryExpired {
		if edit, changed := c.vertexTombstoneEdits[key]; changed {
			return edit.ts != (hlc.Timestamp{}), nil
		}
		if err := c.checkAppliedVertexTombstoneWitness(ctx, view); err != nil {
			return false, err
		}
		floor, certified, err := c.storage.rows.CertifiedVertexTombstone(ctx, view.Rows(), key)
		if err != nil {
			return false, c.onlineStorageError(ctx, err)
		}
		if certified {
			return floor.HLC != (hlc.Timestamp{}), nil
		}
	}
	_, present := c.vertexTombstoneDeadlineLocked(key)
	return present, nil
}

func (c *GraphCache[S, T]) vertexTombstoneCountLocked() int {
	if c.durableVertexTombstones.active {
		return c.durableVertexTombstones.count
	}
	if c.vertexDeadlinesOwnMembership {
		return c.vertexTombstoneDeadlines.Len()
	}
	return len(c.vertexTombstones)
}

func (c *GraphCache[S, T]) rangeVertexTombstoneDeadlinesLocked(ctx context.Context, view *graphstore.ReadView, visit func(S, time.Time) error) error {
	if c.durableVertexTombstones.active {
		return c.visitVertexTombstonesLocked(ctx, view, func(key S, entry tombstoneEntry) error {
			return visit(key, entry.expiration)
		})
	}
	if c.vertexDeadlinesOwnMembership {
		// Standalone reclamation can remove visited keys and move heap
		// entries. Iterate the position map to keep unvisited keys stable.
		for key := range c.vertexTombstoneDeadlines.positions {
			deadline, _ := c.vertexTombstoneDeadlines.deadline(key)
			if err := visit(key, deadline); err != nil {
				return err
			}
		}
		return ctx.Err()
	}
	for key, marker := range c.vertexTombstones {
		if err := visit(key, marker.expiration); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (c *GraphCache[S, T]) setVertexTombstoneProjectionLocked(key S, entry tombstoneEntry) {
	previous, _ := c.vertexTombstoneDeadlines.deadline(key)
	c.setVertexTombstoneProjectionFromPreimageLocked(key, previous, entry)
}

func (c *GraphCache[S, T]) setVertexTombstoneProjectionFromPreimageLocked(key S, previous time.Time, entry tombstoneEntry) {
	if c.storage != nil && c.storage.vertexFloorReplay != nil {
		c.storeReplayedVertexTombstoneLocked(key, previous, entry)
		return
	}
	if !c.readsSettledVertexTombstones() {
		if c.vertexTombstones == nil {
			c.vertexTombstones = make(map[S]tombstoneEntry)
		}
		c.vertexTombstones[key] = entry
	}
	// The durable codec requires a finite D4 deadline. Direct Core writes
	// can still carry an untimed applied floor before storage admission.
	c.setVertexTombstoneDeadlineLocked(key, previous, entry.expiration, c.vertexDeadlinesOwnMembership || !entry.expiration.IsZero())
}

func (c *GraphCache[S, T]) clearVertexTombstoneProjectionFromPreimageLocked(key S, deadline time.Time) {
	if c.storage != nil && c.storage.vertexFloorReplay != nil {
		c.storeReplayedVertexTombstoneLocked(key, deadline, tombstoneEntry{})
		return
	}
	delete(c.vertexTombstones, key)
	c.setVertexTombstoneDeadlineLocked(key, deadline, time.Time{}, false)
}

func (c *GraphCache[S, T]) appliedVertexTombstoneFromCutLocked(view *graphstore.ReadView, key S) (graphstore.Floor, error) {
	if c.storage != nil && c.storage.vertexFloorReplay != nil {
		return c.vertexTombstoneFromReplayLocked(key)
	}
	if !c.readsSettledVertexTombstones() {
		return c.vertexTombstones[key].floor(), nil
	}
	if edit, changed := c.vertexTombstoneEdits[key]; changed {
		return edit.floor(), nil
	}
	if c.durableVertexTombstones.active {
		if view == nil {
			return graphstore.Floor{}, c.storage.fence(graphstore.ErrGenerationChanged)
		}
		ctx := context.Background()
		if err := c.checkAppliedVertexTombstoneWitness(ctx, view); err != nil {
			return graphstore.Floor{}, err
		}
		floor, certified, err := c.storage.rows.CertifiedVertexTombstone(ctx, view.Rows(), key)
		if err != nil || !certified {
			return graphstore.Floor{}, c.storage.fence(errors.Join(err, graphstore.ErrInvalidRow))
		}
		return floor, nil
	}
	if c.vertexTombstoneDeadlines.Len() == 0 {
		return graphstore.Floor{}, nil
	}
	if view == nil {
		if _, retained := c.vertexTombstoneDeadlines.deadline(key); !retained {
			return graphstore.Floor{}, nil
		}
		return graphstore.Floor{}, c.storage.fence(graphstore.ErrGenerationChanged)
	}
	floor, _, err := c.storage.rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[S]{Kind: graphstore.VertexTombstone, Key: key})
	if err != nil {
		return graphstore.Floor{}, c.storage.fence(err)
	}
	return c.appliedVertexTombstoneFromCommittedLocked(key, floor)
}

func (c *GraphCache[S, T]) appliedVertexTombstoneFromCommittedLocked(key S, floor graphstore.Floor) (graphstore.Floor, error) {
	if c.storage != nil && c.storage.vertexFloorReplay != nil {
		return c.vertexTombstoneFromReplayLocked(key)
	}
	if !c.readsSettledVertexTombstones() {
		return c.vertexTombstones[key].floor(), nil
	}
	if edit, changed := c.vertexTombstoneEdits[key]; changed {
		return edit.floor(), nil
	}
	if !c.matchesSettledVertexTombstoneLocked(key, floor) {
		return graphstore.Floor{}, c.storage.fence(graphstore.ErrInvalidRow)
	}
	return floor, nil
}

func (c *GraphCache[S, T]) matchesSettledVertexTombstoneLocked(key S, floor graphstore.Floor) bool {
	deadline, retained := c.vertexTombstoneDeadlineLocked(key)
	return retained == (floor.HLC != (hlc.Timestamp{})) && deadline.Equal(floor.Expiration)
}

func (c *GraphCache[S, T]) vertexTombstoneBeforeApplyLocked(key S, floor graphstore.Floor) tombstoneEntry {
	if c.storage != nil && c.storage.vertexFloorReplay != nil {
		floor, _ := c.vertexTombstoneFromReplayLocked(key)
		return tombstoneEntry{ts: floor.HLC, expiration: floor.Expiration}
	}
	if !c.readsSettledVertexTombstones() {
		return c.vertexTombstones[key]
	}
	if edit, changed := c.vertexTombstoneEdits[key]; changed {
		return edit
	}
	return tombstoneEntry{ts: floor.HLC, expiration: floor.Expiration}
}

func (c *GraphCache[S, T]) trackVertexTombstoneEditLocked(key S, previous time.Time, entry tombstoneEntry) {
	if !c.readsSettledVertexTombstones() {
		return
	}
	if c.vertexTombstoneEdits == nil {
		c.vertexTombstoneEdits = make(map[S]tombstoneEntry)
	}
	c.vertexTombstoneEdits[key] = entry
	minimum := c.durableVertexTombstones.oldest
	if c.durableVertexTombstones.active && !previous.IsZero() && minimum.Equal(previous) && !minimum.Equal(entry.expiration) {
		if err := c.refreshDurableVertexTombstoneOldestLocked(); err != nil {
			_ = c.storage.fence(err)
		}
	}
}

func (old tombstoneEntry) floor() graphstore.Floor {
	return graphstore.Floor{HLC: old.ts, Expiration: old.expiration}
}

func (old tombstoneEntry) matchesFloor(floor graphstore.Floor) bool {
	return old.ts == floor.HLC && old.expiration.Equal(floor.Expiration)
}

// BeginStorageGraphSnapshotReplay reconstructs the mutable floor state needed
// by legacy materialized replay, then suspends the ordinary WAL journal. The
// serving owner excludes graph traffic until a full generation is selected.
func (c *GraphCache[S, T]) BeginStorageGraphSnapshotReplay(ctx context.Context) error {
	return c.beginStorageGraphSnapshotReplay(ctx, false)
}

// BeginStorageGraphSnapshotFloorReplay admits a sealed GraphOnly stream
// containing only Edge D3 and D4. The caller verifies that scope before
// starting replay. Other body effects require the ordinary admission path.
func (c *GraphCache[S, T]) BeginStorageGraphSnapshotFloorReplay(ctx context.Context) error {
	return c.beginStorageGraphSnapshotReplay(ctx, true)
}

func (c *GraphCache[S, T]) beginStorageGraphSnapshotReplay(ctx context.Context, floorsOnly bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx.Err() != nil || c.storage == nil {
		return ctx.Err()
	}
	if err := c.StorageError(); err != nil {
		return err
	}
	durableBase := c.storage.settledEdgeHeaderLineage != 0
	if durableBase && !floorsOnly {
		return graphstore.ErrGenerationChanged
	}
	if c.storage.graphSnapshotReplay {
		if replay := c.storage.edgeFloorReplay; replay != nil {
			if err := replay.Validate(ctx); err != nil {
				return c.onlineStorageError(ctx, err)
			}
		}
		return nil
	}
	if durableBase {
		if !c.cleanUnprojectedEdgeSnapshotLocked() || c.edges.count() != 0 || c.storage.unprojectedEdgeCount < 0 ||
			!c.storage.omitsPermanentConnectedVertices || !c.storage.omitsSettledEdgeBarriers {
			return graphstore.ErrGenerationChanged
		}
	}
	if len(c.storage.pendingEdgeFloors) != 0 || len(c.storage.pendingContributionDeletes) != 0 {
		return graphstore.ErrGenerationChanged
	}
	if c.edgeBarrierProjectionOmittedLocked() && !c.appliedEdgeTombstoneWitness().Certified() {
		return graphstore.ErrGenerationChanged
	}
	var dense *cache.Cache[S, T]
	if c.storage.omitsPermanentIsolatedVertices {
		if c.publicationGate == nil {
			return graphstore.ErrGenerationChanged
		}
		c.publicationGate.Lock()
		defer c.publicationGate.Unlock()
		var err error
		dense, err = c.prepareVertexReplayBaseLocked(ctx, !durableBase)
		if err != nil {
			return err
		}
	}
	var overlay *graphstore.VertexFloorReplayOverlay[S, T]
	var edgeReplay *graphstore.EdgeFloorReplayOverlay[S, T]
	edgeReplayStats := replayEdgeFloorStats{durableBase: durableBase}
	defer func() {
		if overlay != nil && c.storage.vertexFloorReplay != overlay {
			overlay.Close()
		}
		if edgeReplay != nil && c.storage.edgeFloorReplay != edgeReplay {
			edgeReplay.Close()
		}
	}()
	if witness := c.appliedEdgeTombstoneWitness(); witness.Certified() {
		var err error
		edgeReplay, err = c.storage.rows.BeginEdgeFloorReplay(ctx, c.storage.db, witness)
		if err != nil {
			return c.onlineStorageError(ctx, err)
		}
		if durableBase {
			topology, err := edgeReplay.VerifyBaseTopology(ctx, c.storage.settledEdgeHeaderLineage)
			if err != nil {
				return err
			}
			if topology.Edges != uint64(c.storage.unprojectedEdgeCount) {
				return graphstore.ErrGenerationChanged
			}
		}
		for key, retirement := range c.storage.contributionEdgeRetirements {
			before, after := retirement.before, retirement.after
			if err := edgeReplay.Retire(ctx, graphstore.EdgeKey[S](key),
				graphstore.EdgeCausalFloors{Barrier: before.barrier, Tombstone: before.tombstone.floor()},
				graphstore.EdgeCausalFloors{Barrier: after.barrier, Tombstone: after.tombstone.floor()}); err != nil {
				return c.onlineStorageError(ctx, err)
			}
		}
		edgeReplayStats.barriers = c.appliedEdgeBarrierCountLocked()
		edgeReplayStats.oldest, err = edgeReplay.OldestTombstone(ctx)
		if err != nil {
			return c.onlineStorageError(ctx, err)
		}
	}
	if c.SupportsMutationStaging() && c.durableVertexTombstones.active {
		var err error
		settledBarriers := c.storage.readsSettledVertexBarriers()
		overlay, err = c.storage.rows.BeginVertexFloorReplay(ctx, c.storage.db, c.AppliedVertexTombstoneWitness(), settledBarriers)
		if err != nil {
			return err
		}
		for key, edit := range c.vertexTombstoneEdits {
			if err := overlay.PutTombstone(ctx, key, edit.floor()); err != nil {
				return err
			}
		}
		if settledBarriers {
			for key, stamp := range c.vertexBarrierEdits {
				if err := overlay.PutBarrier(ctx, key, stamp); err != nil {
					return err
				}
			}
			var count int
			if err := overlay.VisitBarriers(ctx, func(S, hlc.Timestamp) error {
				count++
				return nil
			}); err != nil {
				return c.onlineStorageError(ctx, err)
			}
			if count != c.vertexBarrierCount {
				return c.storage.fence(graphstore.ErrInvalidRow)
			}
		}
	}
	if err := c.materializeVertexFloorsForReplayLocked(ctx, overlay != nil, overlay.TracksBarriers()); err != nil {
		return err
	}
	if !durableBase || c.edgeContributionTombstones.Len() != 0 {
		if err := c.materializeContributionTombstonesForReplayLocked(ctx); err != nil {
			return err
		}
	}
	if dense != nil {
		c.vertices = dense
	}
	if overlay == nil {
		c.durableVertexTombstones = durableVertexTombstoneStats{}
	} else {
		c.storage.vertexFloorReplay = overlay
		c.vertexTombstoneEdits = nil
		if overlay.TracksBarriers() {
			c.vertexBarrierEdits = nil
		}
	}
	c.storage.edgeFloorReplay = edgeReplay
	c.storage.edgeFloorReplayStats = edgeReplayStats
	c.storage.graphSnapshotReplay = true
	return nil
}

func (c *GraphCache[S, T]) materializeVertexFloorsForReplayLocked(ctx context.Context, hasD4Overlay, hasD3Overlay bool) (err error) {
	needBarriers := !hasD3Overlay && c.storage.readsSettledVertexBarriers() && c.vertexBarrierCount != 0
	needTombstones := !hasD4Overlay && c.readsSettledVertexTombstones() && c.vertexTombstoneCountLocked() != 0
	if !needBarriers && !needTombstones {
		return nil
	}
	view, err := c.storage.read()
	if err != nil {
		return c.storage.fence(err)
	}
	defer func() {
		if closeErr := view.Close(); closeErr != nil {
			err = errors.Join(err, c.storage.fence(closeErr))
		}
	}()
	var barriers map[S]hlc.Timestamp
	var tombstones map[S]tombstoneEntry
	var deadlines indexedCausalDeadlineHeap[S, struct{}]
	if needBarriers {
		barriers = make(map[S]hlc.Timestamp, c.vertexBarrierCount)
		if err := c.visitVertexBarriersLocked(ctx, view, func(key S, stamp hlc.Timestamp) error {
			barriers[key] = stamp
			return nil
		}); err != nil {
			return err
		}
		if len(barriers) != c.vertexBarrierCount {
			return c.storage.fence(graphstore.ErrInvalidRow)
		}
	}
	if needTombstones {
		tombstones = make(map[S]tombstoneEntry, c.vertexTombstoneCountLocked())
		if err := c.visitVertexTombstonesLocked(ctx, view, func(key S, marker tombstoneEntry) error {
			tombstones[key] = marker
			if c.durableVertexTombstones.active {
				deadlines.upsert(key, marker.expiration, struct{}{})
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if err := view.Close(); err != nil {
		return c.storage.fence(err)
	}
	if needBarriers {
		c.vertexCausalBarriers = barriers
	}
	if needTombstones {
		c.vertexTombstones = tombstones
	}
	if c.durableVertexTombstones.active && !hasD4Overlay {
		c.vertexTombstoneDeadlines = deadlines
	}
	return nil
}

// visitVertexBarriersLocked streams the settled floor family with the exact
// applied WAL edits. Only pending identities need scratch membership.
func (c *GraphCache[S, T]) visitVertexBarriersLocked(ctx context.Context, view *graphstore.ReadView, visit func(S, hlc.Timestamp) error) (err error) {
	if c.storage.tracksReplayVertexBarriers() {
		return c.storage.vertexFloorReplay.VisitBarriers(ctx, visit)
	}
	if !c.storage.readsSettledVertexBarriers() {
		for key, stamp := range c.vertexCausalBarriers {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := visit(key, stamp); err != nil {
				return err
			}
		}
		return ctx.Err()
	}
	if c.vertexBarrierCount == 0 {
		return ctx.Err()
	}
	if view == nil {
		view, err = c.storage.read()
		if err != nil {
			return c.storage.fence(err)
		}
		defer func() {
			if closeErr := view.Close(); closeErr != nil {
				err = errors.Join(err, c.storage.fence(closeErr))
			}
		}()
	}
	var seen map[S]struct{}
	for row, err := range c.storage.rows.FloorsOfKind(ctx, view.Snapshot, view.Generation, graphstore.VertexBarrier) {
		if err != nil {
			return c.onlineStorageError(ctx, err)
		}
		key, stamp := row.Key.Key, row.Floor.HLC
		if edited, changed := c.vertexBarrierEdits[key]; changed {
			if seen == nil {
				seen = make(map[S]struct{})
			}
			seen[key] = struct{}{}
			stamp = edited
		}
		if stamp != (hlc.Timestamp{}) {
			if err := visit(key, stamp); err != nil {
				return err
			}
		}
	}
	for key, stamp := range c.vertexBarrierEdits {
		if _, done := seen[key]; !done && stamp != (hlc.Timestamp{}) {
			if err := visit(key, stamp); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

// visitVertexTombstonesLocked walks the full applied D4 family on one cut.
// Temporary membership only tracks touched edits; settled stamps stay on disk.
func (c *GraphCache[S, T]) visitVertexTombstonesLocked(ctx context.Context, view *graphstore.ReadView, visit func(S, tombstoneEntry) error) (err error) {
	if c.storage != nil && c.storage.vertexFloorReplay != nil {
		return c.storage.vertexFloorReplay.VisitTombstones(ctx, func(key S, floor graphstore.Floor) error {
			return visit(key, tombstoneEntry{ts: floor.HLC, expiration: floor.Expiration})
		})
	}
	if !c.readsSettledVertexTombstones() {
		for key, marker := range c.vertexTombstones {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := visit(key, marker); err != nil {
				return err
			}
		}
		return ctx.Err()
	}
	count := c.vertexTombstoneCountLocked()
	if count == 0 && view == nil && !c.durableVertexTombstones.active {
		return ctx.Err()
	}
	if view == nil {
		view, err = c.storage.read()
		if err != nil {
			return c.storage.fence(err)
		}
		defer func() {
			if closeErr := view.Close(); closeErr != nil {
				err = errors.Join(err, c.storage.fence(closeErr))
			}
		}()
	}
	if c.durableVertexTombstones.active {
		if err := c.checkAppliedVertexTombstoneWitness(ctx, view); err != nil {
			return err
		}
	}
	var seen map[S]struct{}
	emit := func(key S, floor graphstore.Floor) error {
		if !c.durableVertexTombstones.active && !c.matchesSettledVertexTombstoneLocked(key, floor) {
			return c.storage.fence(graphstore.ErrInvalidRow)
		}
		if floor.HLC == (hlc.Timestamp{}) {
			return nil
		}
		count--
		return visit(key, tombstoneEntry{ts: floor.HLC, expiration: floor.Expiration})
	}
	for row, err := range c.storage.rows.FloorsOfKind(ctx, view.Snapshot, view.Generation, graphstore.VertexTombstone) {
		if err != nil {
			return c.onlineStorageError(ctx, err)
		}
		key := row.Key.Key
		floor := row.Floor
		if edit, changed := c.vertexTombstoneEdits[key]; changed {
			if seen == nil {
				seen = make(map[S]struct{})
			}
			seen[key] = struct{}{}
			floor = edit.floor()
		}
		if err := emit(key, floor); err != nil {
			return err
		}
	}
	for key, edit := range c.vertexTombstoneEdits {
		if _, done := seen[key]; !done {
			if err := emit(key, edit.floor()); err != nil {
				return err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if count != 0 {
		return c.storage.fence(graphstore.ErrInvalidRow)
	}
	return nil
}

// StorageVertexFloorPublished acknowledges the exact terminal floor selected
// by an independently owned WAL writer. The absolute deadline distinguishes
// a D4 tombstone from a permanent D3 barrier and is part of the proof.
func (c *GraphCache[S, T]) StorageVertexFloorPublished(key S, floor graphstore.Floor) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if floor.Expiration.IsZero() {
		c.releaseVertexBarrierEditLocked(key, floor.HLC)
	} else {
		c.releaseVertexTombstoneEditLocked(key, floor)
	}
}

func (c *GraphCache[S, T]) releaseVertexBarrierEditLocked(key S, stamp hlc.Timestamp) {
	if current, found := c.vertexBarrierEdits[key]; found && current == stamp {
		delete(c.vertexBarrierEdits, key)
		if len(c.vertexBarrierEdits) == 0 {
			c.vertexBarrierEdits = nil
		}
	}
}

func (c *GraphCache[S, T]) releaseVertexTombstoneEditLocked(key S, floor graphstore.Floor) {
	if current, found := c.vertexTombstoneEdits[key]; found && current.matchesFloor(floor) {
		delete(c.vertexTombstoneEdits, key)
		if len(c.vertexTombstoneEdits) == 0 {
			c.vertexTombstoneEdits = nil
		}
	}
}

// Generic writers witness both floor families on one selected cut. Hold only
// request-sized matched keys and preserve pending edits on a failed read.
func (c *GraphCache[S, T]) acknowledgeVertexFloorEditsLocked(keys []S, admitted func(S) bool) {
	if len(c.vertexBarrierEdits) == 0 && len(c.vertexTombstoneEdits) == 0 {
		return
	}
	type floorAck struct {
		key                S
		barrier, tombstone bool
	}
	var view *graphstore.ReadView
	var matched []floorAck
	var readErr error
	for _, key := range keys {
		stamp, barrierEdited := c.vertexBarrierEdits[key]
		tombstone, tombstoneEdited := c.vertexTombstoneEdits[key]
		if !barrierEdited && !tombstoneEdited || admitted != nil && !admitted(key) {
			continue
		}
		if view == nil {
			view, readErr = c.storage.read()
			if readErr != nil {
				return
			}
		}
		ack := floorAck{key: key}
		if barrierEdited {
			floor, found, err := c.storage.rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[S]{Kind: graphstore.VertexBarrier, Key: key})
			if err != nil {
				readErr = err
				break
			}
			ack.barrier = stamp == floor.HLC && found == (stamp != (hlc.Timestamp{}))
		}
		if tombstoneEdited {
			floor, found, err := c.storage.rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[S]{Kind: graphstore.VertexTombstone, Key: key})
			if err != nil {
				readErr = err
				break
			}
			ack.tombstone = tombstone.matchesFloor(floor) && found == (tombstone.ts != (hlc.Timestamp{}))
		}
		if ack.barrier || ack.tombstone {
			matched = append(matched, ack)
		}
	}
	if view == nil || view.Close() != nil || readErr != nil {
		return
	}
	for _, ack := range matched {
		if ack.barrier {
			c.releaseVertexBarrierEditLocked(ack.key, c.vertexBarrierEdits[ack.key])
		}
		if ack.tombstone {
			c.releaseVertexTombstoneEditLocked(ack.key, c.vertexTombstoneEdits[ack.key].floor())
		}
	}
}
