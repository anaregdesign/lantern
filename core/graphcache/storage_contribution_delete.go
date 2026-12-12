package graphcache

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func (s *stagedEdgeContributionDelete[S, T]) planStoredLocked(ctx context.Context, keys []EdgeContributionKey[S]) (err error) {
	c := s.base.cache
	if c.storage == nil {
		return errors.New("graphcache: stored contribution Delete requires a storage binding")
	}
	if s.preimage.preservesTopology() && !c.usesSettledUnprojectedEdgeHeadersLocked() {
		return errStoredEdgeAddNeedsOwner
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
		}
	}()
	err = s.prepareStoredBuckets(ctx, view, keys)
	if err != nil && !errors.Is(err, ctx.Err()) && !errors.Is(err, errStoredEdgeAddNeedsOwner) {
		return c.storage.fence(err)
	}
	return err
}

func (s *stagedEdgeContributionDelete[S, T]) planPendingStoredLocked(
	ctx context.Context, keys []EdgeContributionKey[S], owners map[EdgeKey[S]]AppliedEdgeRemovals[S],
) error {
	c := s.base.cache
	if c.storage == nil || !c.usesSettledUnprojectedEdgeHeadersLocked() || !c.durableContributionTombstones.active {
		return errStoredEdgeAddNeedsOwner
	}
	var accepted []EdgeContributionKey[S]
	settled := make(map[EdgeKey[S]]bool)
	err := c.storage.db.WithReadView(func(view *graphstore.ReadView) error {
		if err := c.checkContributionTombstoneWitness(ctx, view); err != nil {
			return err
		}
		for index, key := range keys {
			if err := ctx.Err(); err != nil {
				return err
			}
			edge := EdgeKey[S]{Tail: key.Tail, Head: key.Head}
			owner, pendingScope := owners[edge]
			if pendingScope {
				edit := owner.causal[edge]
				pending := c.storage.pendingExistingEdgeAppends[edge]
				if !owner.tracksExistingAppend(edit) || !pending.original.matchesTopology(owner.pendingTopologyEdit(edit)) ||
					pending.terminal != nil || c.storage.hasContributionEdgeDependencyLocked(edge) {
					return errStoredEdgeAddNeedsOwner
				}
				if pending.retired != nil && !c.storage.pendingEdgeTopology.edits[edge].matchesTopology(pending.rebasedTopology()) {
					return errStoredEdgeAddNeedsOwner
				}
			}
			allowed, err := s.storedDeleteAllowed(ctx, view, key)
			if err != nil {
				return err
			}
			if allowed {
				s.accepted = append(s.accepted, IndexedEdgeContributionDelete[S]{Index: index, Key: key})
				accepted = append(accepted, key)
				if !pendingScope {
					settled[edge] = false
				}
			}
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, errStoredEdgeAddNeedsOwner) || errors.Is(err, ctx.Err()) {
			return err
		}
		return c.storage.fence(err)
	}
	if len(accepted) == 0 {
		return errStoredEdgeAddNeedsOwner
	}
	point, folds, err := c.captureAppliedContributionDeletes(ctx, accepted, s.base.ts, s.base.expireAt, s.now, s.preimage, settled)
	if err != nil {
		return err
	}
	for physical := range point.buckets {
		key := EdgeKey[S](physical)
		if terminal, ok := point.settled[key]; ok {
			if terminal {
				before := point.edgeBefore[key]
				s.base.plans = append(s.base.plans, &stagedEdgeDeletePlan[S]{key: key, causalBefore: before})
			}
			continue
		}
		fold := folds[key]
		if fold.bucket == nil {
			return errStoredEdgeAddNeedsOwner
		}
		if fold.terminal == nil {
			continue
		}
		before := fold.terminal.cut.before.withBucket(fold.bucket)
		plan, err := s.base.planBucketLocked(key, &before)
		if err != nil {
			return err
		}
		// Keep the original cold bucket itself for rollback, without
		// cloning its journal or retaining a complete adjacency map.
		s.base.storedProjection = true
		s.base.plans = append(s.base.plans, plan)
	}
	seen := make(map[EdgeContributionKey[S]]struct{}, len(accepted))
	for _, item := range s.accepted {
		key := item.Key
		edge := EdgeKey[S]{Tail: key.Tail, Head: key.Head}
		id := graphstore.SourceID{ContribID: key.ContribID}
		_, removed := folds[edge].removed[id]
		if _, ok := point.settled[edge]; ok || point.preserveTopology {
			before := point.buckets[graphstore.EdgeKey[S](edge)][id]
			removed = before.found && cache.IsLiveAt(before.source.Expiration, s.now)
		}
		_, duplicate := seen[key]
		seen[key] = struct{}{}
		s.base.outcomes[item.Index] = DeleteOutcome{Accepted: true, Existed: removed && !duplicate}
	}
	s.point, s.pendingFolds = point, folds
	return nil
}

func (s *stagedEdgeContributionDelete[S, T]) prepareStoredBuckets(ctx context.Context, view *graphstore.ReadView, keys []EdgeContributionKey[S]) error {
	c := s.base.cache
	storage := c.storage
	if err := storage.checkAppliedEdgeTombstoneCut(ctx, view); err != nil {
		return err
	}
	if c.durableContributionTombstones.active {
		if err := c.checkContributionTombstoneWitness(ctx, view); err != nil {
			return err
		}
	}
	s.stored = make(map[EdgeKey[S]]map[graphstore.SourceID]graphstore.Source)
	s.base.stored = &storedEdgeDeletes[S]{generation: view.Generation, edits: make(map[EdgeKey[S]]storedEdgeDeleteEdit[S])}
	for index, key := range keys {
		if err := ctx.Err(); err != nil {
			return err
		}
		allowed, err := s.storedDeleteAllowed(ctx, view, key)
		if err != nil {
			return err
		}
		if !allowed {
			continue
		}
		s.base.outcomes[index].Accepted = true
		s.accepted = append(s.accepted, IndexedEdgeContributionDelete[S]{Index: index, Key: key})
		pair := EdgeKey[S]{Tail: key.Tail, Head: key.Head}
		physical := graphstore.EdgeKey[S](pair)
		removed, planned := s.stored[pair]
		if !planned {
			if storage.pendingExistingEdgeAppends[pair].original.owner != nil {
				return errStoredEdgeAddNeedsOwner
			}
			committed, err := c.readSettledEdgeWritePreimageLocked(ctx, view, pair)
			if err != nil {
				return err
			}
			preimage := c.appliedEdgeHeaderLocked(pair, c.edges.bucket(pair.Tail, pair.Head))
			if s.preimage.preservesTopology() {
				if preimage.kind != appliedEdgeUnprojected || committed.present && s.preimage == contributionDeleteAbsentEdges {
					return errStoredEdgeAddNeedsOwner
				}
				if !committed.present {
					if err := storage.rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, physical); err != nil {
						return err
					}
				}
			}
			if preimage.kind == appliedEdgeOwnedAbsence {
				return errStoredEdgeAddNeedsOwner
			}
			edit := storedEdgeDeleteEdit[S]{causal: edgeCausalOverlay{before: committed, after: committed}}
			if committed.present && preimage.kind == appliedEdgeUnprojected && c.usesSettledUnprojectedEdgeHeadersLocked() {
				if err := s.base.checkUnprojectedHeaderLocked(ctx, view, pair, committed.header); err != nil {
					return err
				}
				edit.unprojected = true
			} else if err := committed.requireCompleteProjection(preimage); err != nil {
				return err
			}
			s.stored[pair] = nil
			s.base.stored.edits[pair] = edit
		}
		if !s.base.stored.edits[pair].causal.before.present {
			continue
		}
		id := graphstore.SourceID{ContribID: key.ContribID}
		if _, found := removed[id]; found {
			continue
		}
		source, found, err := storage.rows.GetSource(view.Snapshot, view.Generation, physical, id)
		if err != nil {
			return err
		}
		if found {
			if removed == nil {
				removed = make(map[graphstore.SourceID]graphstore.Source)
				s.stored[pair] = removed
			}
			removed[id] = source
			s.base.outcomes[index].Existed = cache.IsLiveAt(source.Expiration, s.now)
		}
	}
	for pair, removed := range s.stored {
		if len(removed) == 0 {
			continue
		}
		edit := s.base.stored.edits[pair]
		var committed *edgeCausalPreimage
		if c.readsCertifiedServingEdgeFloorsLocked() {
			committed = &edit.causal.before
		}
		plan, err := s.base.planBucketLocked(pair, committed)
		if err != nil {
			return err
		}
		physical := graphstore.EdgeKey[S](pair)
		var survives bool
		if edit.unprojected {
			survives, err = hasStoredContributionSurvivor(ctx, storage.rows, view, physical, removed)
			if err != nil {
				return err
			}
		} else {
			header := edit.causal.before.header
			summary, foldErr := storage.rows.SummarizeEdgeSources(ctx, view.Snapshot, view.Generation, physical, header, s.now, func(id graphstore.SourceID, _ graphstore.Source) bool {
				_, deleting := removed[id]
				return !deleting
			})
			if foldErr != nil {
				return foldErr
			}
			plan.after = projectStoredBucket(header, summary.Retained)
			survives = plan.after != nil
		}
		if !survives {
			if s.preimage.preservesTopology() {
				return errStoredEdgeAddNeedsOwner
			}
			edit.causal = edit.causal.before.retireBucket()
			if edit.unprojected {
				s.base.stored.terminalUnprojected = append(s.base.stored.terminalUnprojected, physical)
			}
		}
		s.base.stored.edits[pair] = edit
		s.base.plans = append(s.base.plans, plan)
	}
	if err := c.checkUnprojectedEdgeRetirementsLocked(len(s.base.stored.terminalUnprojected)); err != nil {
		return err
	}
	return s.base.planStoredDeleteTopology(ctx, view)
}

func (s *stagedEdgeContributionDelete[S, T]) storedDeleteAllowed(ctx context.Context, view *graphstore.ReadView, key EdgeContributionKey[S]) (bool, error) {
	c := s.base.cache
	if c.durableContributionTombstones.active {
		floor, err := c.storage.rows.CertifiedContributionTombstone(ctx, view.Rows(), contributionDeleteFloor(key))
		if err != nil {
			return false, err
		}
		if edit, pending := c.residentContributionFloorLocked(key); pending && !edit.matchesFloor(floor) {
			return false, errStoredEdgeAddNeedsOwner
		}
		state := causalState{contribution: tombstoneEntry{ts: floor.HLC, expiration: floor.Expiration}}
		return state.transition(contributionDeleteWrite, s.base.ts, s.now) == removeSource, nil
	}
	floor, found, err := c.storage.rows.GetFloor(view.Snapshot, view.Generation, contributionDeleteFloor(key))
	if err != nil {
		return false, err
	}
	live := found && !floor.Expiration.IsZero() && s.now.Before(floor.Expiration)
	resident, _ := c.edgeContributionTombstoneLocked(key)
	residentLive := !resident.expiration.IsZero() && s.now.Before(resident.expiration)
	if live != residentLive || live && (floor.HLC != resident.ts || !floor.Expiration.Equal(resident.expiration)) {
		return false, fmt.Errorf("%w: committed contribution tombstone differs from the cache", graphstore.ErrInvalidRow)
	}
	state := causalState{contribution: tombstoneEntry{ts: floor.HLC, expiration: floor.Expiration}}
	return state.transition(contributionDeleteWrite, s.base.ts, s.now) == removeSource, nil
}

func contributionDeleteFloor[S comparable](key EdgeContributionKey[S]) graphstore.FloorKey[S] {
	return graphstore.FloorKey[S]{Kind: graphstore.ContributionTombstone, Tail: key.Tail, Head: key.Head, ContribID: key.ContribID}
}

func (s *stagedEdgeContributionDelete[S, T]) storeContributionRows(ctx context.Context, rows *graphstore.Rows[S, T], snapshot *tarp.Snapshot, batch graphstore.Writer, generation uint64) error {
	// The serving publication gate excludes intervening graph writes. Search
	// can advance the application revision with service rows on the same cut.
	if generation != s.base.stored.generation {
		return fmt.Errorf("%w: contribution Delete crossed a graph generation", graphstore.ErrInvalidRow)
	}
	if err := s.base.cache.StorageError(); err != nil {
		return err
	}
	for _, change := range s.durablePlan.changes {
		if err := storeFloor(rows, batch, generation, contributionDeleteFloor(change.key), change.after); err != nil {
			return err
		}
	}
	for key, before := range s.original {
		if err := ctx.Err(); err != nil {
			return err
		}
		after, present := s.base.cache.edgeContributionTombstoneLocked(key)
		if present == before.set && after.ts == before.value.ts && after.expiration.Equal(before.value.expiration) {
			continue
		}
		if err := storeFloor(rows, batch, generation, contributionDeleteFloor(key), after); err != nil {
			return err
		}
	}
	return s.base.cache.storage.withBorrowedEdgeFloorCut(ctx, snapshot, generation, func(view *graphstore.ReadView) error {
		return s.storeContributionSources(ctx, rows, view, batch)
	})
}

func (s *stagedEdgeContributionDelete[S, T]) storeContributionSources(
	ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, batch graphstore.Writer,
) error {
	stored := s.base.stored
	stored.endpointRelease = nil
	if err := s.base.checkStoredDeleteTopology(ctx, rows, view); err != nil {
		return err
	}
	generation := view.Generation
	if s.preimage.preservesTopology() {
		for key, edit := range stored.edits {
			if !edit.causal.before.present {
				if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, generation, graphstore.EdgeKey[S](key)); err != nil {
					return err
				}
			}
		}
	}
	for _, plan := range s.base.plans {
		if err := ctx.Err(); err != nil {
			return err
		}
		key := graphstore.EdgeKey[S](plan.key)
		removed := s.stored[plan.key]
		edit := stored.edits[plan.key]
		current, err := readStoredEdgeCausalPreimage(ctx, rows, view, key)
		if err != nil {
			return err
		}
		if !current.equal(edit.causal.before) {
			return fmt.Errorf("%w: contribution Delete Edge predecessor changed before publication", graphstore.ErrInvalidRow)
		}
		if edit.unprojected {
			if err := s.base.checkUnprojectedHeaderLocked(ctx, view, plan.key, current.header); err != nil {
				return err
			}
		}
		for id, original := range removed {
			current, found, err := rows.GetSource(view.Snapshot, generation, key, id)
			if err != nil {
				return err
			}
			if !found || !original.Equal(current) {
				return fmt.Errorf("%w: contribution Delete source changed before publication", graphstore.ErrInvalidRow)
			}
			if err := rows.ReplaceSource(batch, generation, key, id, &original, nil); err != nil {
				return err
			}
		}
		if edit.unprojected || !edit.causal.after.present {
			survives, err := hasStoredContributionSurvivor(ctx, rows, view, key, removed)
			if err != nil {
				return err
			}
			if survives != edit.causal.after.present {
				return fmt.Errorf("%w: contribution Delete survivor changed before publication", graphstore.ErrInvalidRow)
			}
		}
		if edit.causal.after.present {
			if len(removed) != 0 {
				if err := rows.TouchEdgeSourceRevision(ctx, batch, generation, key, current.header); err != nil {
					return err
				}
			}
			continue
		}
		if err := rows.DeleteEdge(batch, generation, key); err != nil {
			return err
		}
		if err := stageEdgeCausalFloors(rows, batch, generation, key, edit.causal); err != nil {
			return err
		}
	}
	return s.base.planStoredEndpointReleaseLocked(ctx, view)
}

// ErrStoredContributionDeletePreimage means a point Delete needs its exact
// applied Source view before it can accept a graph-first effect.
var ErrStoredContributionDeletePreimage = errors.New("graphcache: contribution Delete requires an exact applied Source preimage")

// PendingContributionDeleteBlocksAppend reports a retryable dependency for
// the exact ordinary Append owner. The relay can refuse the WAL attempt before
// opening a storage writer while the conflicting point Delete still owns it.
func (c *GraphCache[S, T]) PendingContributionDeleteBlocksAppend(keys StorageKeys[S]) bool {
	owner := keys.EdgeRemovals
	if owner.floorOwner == nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.storage == nil {
		return false
	}
	for _, edge := range keys.Edges {
		edit := owner.causal[edge]
		pending := c.storage.pendingExistingEdgeAppends[edge]
		if owner.tracksExistingAppend(edit) && pending.original.matchesTopology(owner.pendingTopologyEdit(edit)) &&
			(c.storage.pendingContributionDeletes[edge] != 0 || pending.terminal != nil && !pending.terminal.acknowledged) {
			return true
		}
	}
	return false
}

// AppliedContributionDeletes holds the committed preimages of the exact
// identities accepted by a graph-first Delete. The applied Edge bucket can
// contain unpublished effects from other origins and is never a row source.
type AppliedContributionDeletes[S comparable, T any] struct {
	storage                     *storageResidency[S, T]
	lineage                     uint64
	stamp                       hlc.Timestamp
	expiration, applicationTime time.Time
	buckets                     map[graphstore.EdgeKey[S]]map[graphstore.SourceID]appliedContributionSource
	edgeBefore                  map[EdgeKey[S]]edgeCausalPreimage
	settled                     map[EdgeKey[S]]bool // certified omitted buckets, true for a terminal edit
	edgeFloorsPending           bool
	ordinaryFolds               bool
	floorOnly                   bool
	preserveTopology            bool
	terminalAppends             map[EdgeKey[S]]*terminalAppendDelete
	retirements                 map[EdgeKey[S]]edgeCausalOverlay // last complete writer attempt
}

// FloorOnly reports that the captured Original proved every accepted pair
// absent in both cuts and cannot remove any Source or change incidence.
func (p *AppliedContributionDeletes[S, T]) FloorOnly() bool {
	return p != nil && p.floorOnly
}

// TouchesEdges reports whether this exact point writer accepted any Source
// or tombstone edits on a bucket addressed by another writer.
func (p *AppliedContributionDeletes[S, T]) TouchesEdges(match func(EdgeKey[S]) bool) bool {
	for key := range p.buckets {
		if match(EdgeKey[S](key)) {
			return true
		}
	}
	return false
}

type appliedContributionSource struct {
	source graphstore.Source
	found  bool
}

func (c *GraphCache[S, T]) captureAppliedContributionDeletes(
	ctx context.Context, keys []EdgeContributionKey[S], stamp hlc.Timestamp, expiration, applicationTime time.Time,
	preimage contributionDeletePreimage, settled map[EdgeKey[S]]bool,
) (*AppliedContributionDeletes[S, T], map[EdgeKey[S]]ordinaryContributionFold, error) {
	if c.storage == nil {
		return nil, nil, errors.New("graphcache: applied contribution Delete requires bound storage")
	}
	if err := c.StorageError(); err != nil {
		return nil, nil, err
	}
	plan := &AppliedContributionDeletes[S, T]{
		storage: c.storage, stamp: stamp, expiration: expiration, applicationTime: applicationTime,
		buckets: make(map[graphstore.EdgeKey[S]]map[graphstore.SourceID]appliedContributionSource),
		settled: settled, preserveTopology: preimage == contributionDeletePendingSharedAbsences,
	}
	if len(keys) == 0 {
		return plan, nil, nil
	}
	for _, key := range keys {
		edge := EdgeKey[S]{Tail: key.Tail, Head: key.Head}
		append := c.storage.pendingExistingEdgeAppends[edge]
		topology := c.storage.pendingEdgeTopology.edits[edge]
		if append.terminal != nil || topology.owner != nil && (append.retired == nil || !topology.matchesTopology(append.rebasedTopology())) {
			return nil, nil, errStoredEdgeAddNeedsOwner
		}
	}
	var folds map[EdgeKey[S]]ordinaryContributionFold
	err := c.storage.db.WithReadView(func(view *graphstore.ReadView) error {
		if err := c.storage.checkAppliedEdgeTombstoneCut(ctx, view); err != nil {
			return err
		}
		plan.lineage = view.Lineage()
		if c.appliedEdgeTombstoneWitness().Certified() {
			plan.edgeBefore = make(map[EdgeKey[S]]edgeCausalPreimage)
			plan.floorOnly = c.usesSettledUnprojectedEdgeHeadersLocked() && len(settled) == 0 && preimage == contributionDeleteCache
		} else if c.storage.settledEdgeHeaderLineage != 0 {
			return graphstore.ErrGenerationChanged
		}
		for _, key := range keys {
			edge := graphstore.EdgeKey[S]{Tail: key.Tail, Head: key.Head}
			ids := plan.buckets[edge]
			if ids == nil {
				ids = make(map[graphstore.SourceID]appliedContributionSource)
				plan.buckets[edge] = ids
				if plan.edgeBefore != nil {
					before, err := readStoredEdgeCausalPreimage(ctx, c.storage.rows, view, edge)
					if err != nil {
						return err
					}
					edgeKey := EdgeKey[S](edge)
					if _, settled := plan.settled[edgeKey]; settled {
						header, present, err := c.readSettledUnprojectedEdgeHeaderLocked(ctx, view, edgeKey)
						if err != nil {
							return err
						}
						if !matchesEdgeTopology(before, header, present) {
							return fmt.Errorf("%w: settled C2 header differs from its causal cut", graphstore.ErrInvalidRow)
						}
						if plan.preserveTopology && present {
							return errStoredEdgeAddNeedsOwner
						}
					} else {
						absent, err := c.checkAppliedContributionHeaderLocked(ctx, view, edge, before)
						if err != nil {
							return err
						}
						plan.floorOnly = plan.floorOnly && absent
					}
					plan.edgeBefore[EdgeKey[S](edge)] = before
				}
			}
			id := graphstore.SourceID{ContribID: key.ContribID}
			if _, exists := ids[id]; exists {
				continue
			}
			before, found, err := c.storage.rows.GetSource(view.Snapshot, view.Generation, edge, id)
			if err != nil {
				return err
			}
			ids[id] = appliedContributionSource{source: before, found: found}
		}
		if plan.edgeBefore != nil {
			if err := c.planSettledContributionRetirementsLocked(ctx, view, plan); err != nil {
				return err
			}
			var err error
			folds, err = c.planOrdinaryContributionFoldsLocked(ctx, view, plan, applicationTime, preimage)
			if err != nil {
				return err
			}
			for edge := range plan.buckets {
				key := EdgeKey[S](edge)
				fold := folds[key]
				if c.storage.pendingEdgeTopology.edits[key].owner != nil && fold.terminal == nil {
					return errStoredEdgeAddNeedsOwner
				}
				plan.ordinaryFolds = plan.ordinaryFolds || fold.edit != nil
			}
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrStoredContributionDeletePreimage) || errors.Is(err, errStoredEdgeAddNeedsOwner) || errors.Is(err, ctx.Err()) {
			return nil, nil, err
		}
		return nil, nil, c.storage.fence(err)
	}
	return plan, folds, nil
}

// A mixed point writer owns selected Sources without projecting the clean
// bucket. A terminal change can transfer occupancy to the existing C2
// retirement owner when neither endpoint requires descriptor release.
func (c *GraphCache[S, T]) planSettledContributionRetirementsLocked(
	ctx context.Context, view *graphstore.ReadView, plan *AppliedContributionDeletes[S, T],
) error {
	count := 0
	for key := range plan.settled {
		physical := graphstore.EdgeKey[S](key)
		targets := plan.buckets[physical]
		var removesSource bool
		for _, source := range targets {
			removesSource = removesSource || source.found
		}
		if !removesSource {
			continue
		}
		survives, err := hasStoredContributionSurvivor(ctx, c.storage.rows, view, physical, targets)
		if err != nil {
			return err
		}
		if survives {
			continue
		}
		for _, endpoint := range [...]S{key.Tail, key.Head} {
			if _, release := c.retirableStoredEndpointLocked(endpoint, false); release {
				return errStoredEdgeAddNeedsOwner
			}
		}
		plan.settled[key] = true
		count++
	}
	return c.checkUnprojectedEdgeRetirementsLocked(count)
}

// The ordinary applied path edits a resident bucket. A selected header
// alone does not prove which Sources remain logically visible after
// independent unpublished writes.
// Report certified absence only when neither the applied graph nor the
// selected OUT, IN and Source rows can contribute a topology edit.
func (c *GraphCache[S, T]) checkAppliedContributionHeaderLocked(ctx context.Context, view *graphstore.ReadView, edge graphstore.EdgeKey[S], before edgeCausalPreimage) (bool, error) {
	store := c.storage
	if store.settledEdgeHeaderLineage == 0 {
		return false, nil
	}
	if view.Lineage() != store.settledEdgeHeaderLineage {
		return false, graphstore.ErrGenerationChanged
	}
	if store.detachedReset(edge) != nil {
		return false, ErrStoredContributionDeletePreimage
	}
	bucket := c.edges.bucket(edge.Tail, edge.Head)
	if bucket == nil {
		if before.present || store.hasContributionEdgeDependencyLocked(EdgeKey[S](edge)) {
			return false, ErrStoredContributionDeletePreimage
		}
		err := store.rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, edge)
		return err == nil, err
	}
	bucket.mu.Lock()
	defer bucket.mu.Unlock()
	if pending, ok := bucket.reader.(*pendingStoredEdgeReader[S, T]); ok && pending.requiresOwnedStorage() {
		return false, ErrStoredContributionDeletePreimage
	}
	return false, nil
}

func (s *storageResidency[S, T]) hasContributionEdgeDependencyLocked(key EdgeKey[S]) bool {
	_, retired := s.contributionEdgeRetirements[key]
	return retired || s.pendingContributionDeletes[key] != 0
}

type contributionEdgeRetirement[S comparable] struct {
	edgeCausalOverlay
	key             EdgeKey[S]
	appliedAt       time.Time
	endpointRelease terminalEndpointMask
}

// matchesSettledContributionRetirementIncidenceLocked explains a selected
// degree surplus with acknowledged point Deletes that still retain expired
// physical Sources. Only the mismatch path needs to inspect these owners.
func (c *GraphCache[S, T]) matchesSettledContributionRetirementIncidenceLocked(
	view *graphstore.ReadView, key S, committed, applied graphstore.TopologyDegree,
) (bool, error) {
	store := c.storage
	if len(store.contributionEdgeRetirements) == 0 || committed == applied || committed.In < applied.In || committed.Out < applied.Out {
		return false, nil
	}
	want := graphstore.TopologyDegree{In: committed.In - applied.In, Out: committed.Out - applied.Out}
	retired, err := c.settledContributionRetirementIncidenceLocked(view, key)
	return retired == want, err
}

func (c *GraphCache[S, T]) settledContributionRetirementIncidenceLocked(view *graphstore.ReadView, key S) (graphstore.TopologyDegree, error) {
	store := c.storage
	var retiredDegree graphstore.TopologyDegree
	for edge, retirement := range store.contributionEdgeRetirements {
		if edge.Tail != key && edge.Head != key || !retirement.before.present || retirement.after.present ||
			store.pendingContributionDeletes[edge] != 0 {
			continue
		}
		physical := graphstore.EdgeKey[S](edge)
		header, found, err := store.rows.GetEdge(view.Snapshot, view.Generation, physical)
		if err != nil {
			return graphstore.TopologyDegree{}, err
		}
		// The graph lock already holds topology stable. Vertex reads may
		// also hold the resident cache latch, so avoid the edge cache lock.
		tailID, headID, endpoints := c.edges.lookupIDs(edge.Tail, edge.Head)
		if !found || header != retirement.before.header || endpoints && c.edges.tf[tailID].get(headID) != nil {
			return graphstore.TopologyDegree{}, fmt.Errorf("%w: settled Contribution retirement differs from Edge incidence", graphstore.ErrInvalidRow)
		}
		if err := store.rows.CheckIncomingEdge(view.Snapshot, view.Generation, physical); err != nil {
			return graphstore.TopologyDegree{}, err
		}
		if edge.Tail == key {
			retiredDegree.Out++
		}
		if edge.Head == key {
			retiredDegree.In++
		}
	}
	return retiredDegree, nil
}

func (s *storageResidency[S, T]) installContributionEdgeRetirementLocked(
	key EdgeKey[S], physical, applied edgeCausalPreimage, at time.Time,
) {
	if physical.equal(applied) {
		s.clearContributionEdgeRetirementLocked(key)
		return
	}
	if s.contributionEdgeRetirements == nil {
		s.contributionEdgeRetirements = make(map[EdgeKey[S]]contributionEdgeRetirement[S])
	}
	next := contributionEdgeRetirement[S]{
		edgeCausalOverlay: edgeCausalOverlay{before: physical, after: applied}, key: key, appliedAt: at,
	}
	if prior, found := s.contributionEdgeRetirements[key]; found &&
		prior.before.present && physical.present && prior.before.header == physical.header &&
		!prior.after.present && !applied.present && prior.appliedAt.Equal(at) {
		// A floor-only rewrite keeps the exact physical retirement owner.
		next.key = prior.key
		next.endpointRelease = prior.endpointRelease
	}
	s.contributionEdgeRetirements[key] = next
}

func (s *storageResidency[S, T]) clearContributionEdgeRetirementLocked(key EdgeKey[S]) {
	delete(s.contributionEdgeRetirements, key)
	if len(s.contributionEdgeRetirements) == 0 {
		s.contributionEdgeRetirements = nil
	}
}

func (p *AppliedContributionDeletes[S, T]) retainEdgeFloorDependenciesLocked() {
	if p == nil || p.storage.edgeFloors.Load() == nil || len(p.buckets) == 0 {
		return
	}
	p.edgeFloorsPending = true
	if p.storage.pendingContributionDeletes == nil {
		p.storage.pendingContributionDeletes = make(map[EdgeKey[S]]int)
		p.storage.pendingContributionWriters = make(map[*AppliedContributionDeletes[S, T]]struct{})
	}
	p.storage.pendingContributionWriters[p] = struct{}{}
	for edge := range p.buckets {
		p.storage.pendingContributionDeletes[EdgeKey[S](edge)]++
	}
}

// StorageContributionEdgeFloorsPublished acknowledges the precise physical
// retirements of this point writer. The applied and physical last Source can
// belong to different requests when independent Deletes commit out of order.
func (c *GraphCache[S, T]) StorageContributionEdgeFloorsPublished(previous, published graphstore.EdgeTombstoneWitness, owner *AppliedContributionDeletes[S, T]) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.storageContributionEdgeFloorsPublishedLocked(previous, published, owner)
}

// UsesPendingContributionAppend keeps this point writer independent of the
// outstanding Add's publication and journal cleanup.
func (tx *EdgeContributionDeleteTransaction[S, T]) UsesPendingContributionAppend() bool {
	return tx != nil && tx.stage.point != nil
}

// StoragePendingContributionEdgesPublished acknowledges the scoped point
// writer without dropping the original Add's journal. The transaction owns
// Graph visibility through the caller's final publication outcome.
func (tx *EdgeContributionDeleteTransaction[S, T]) StoragePendingContributionEdgesPublished(previous, published graphstore.EdgeTombstoneWitness) error {
	return tx.stage.base.cache.storageContributionEdgeFloorsPublishedLocked(previous, published, tx.stage.point)
}

func (c *GraphCache[S, T]) storageContributionEdgeFloorsPublishedLocked(previous, published graphstore.EdgeTombstoneWitness, owner *AppliedContributionDeletes[S, T]) error {
	if c.storage == nil || owner == nil || owner.storage != c.storage {
		return graphstore.ErrGenerationChanged
	}
	if !owner.edgeFloorsPending {
		return c.StorageEdgeTombstonesPublished(previous, published)
	}
	if _, registered := c.storage.pendingContributionWriters[owner]; !registered {
		return c.storage.fence(fmt.Errorf("%w: contribution retirement has no matching applied owner", graphstore.ErrInvalidRow))
	}
	if owner.retirements == nil {
		return c.storage.fence(fmt.Errorf("%w: contribution retirement has no completed row stage", graphstore.ErrInvalidRow))
	}
	for edge := range owner.buckets {
		if c.storage.pendingContributionDeletes[EdgeKey[S](edge)] == 0 {
			return c.storage.fence(fmt.Errorf("%w: missing applied contribution floor dependency", graphstore.ErrInvalidRow))
		}
	}
	floorsChanged := false
	for _, edit := range owner.retirements {
		floorsChanged = floorsChanged || !edit.before.sameFloors(edit.after)
	}
	if !previous.Certified() || !published.Certified() || floorsChanged != (previous != published) {
		return c.storage.fence(fmt.Errorf("%w: contribution retirement disagrees with the published Edge witness", graphstore.ErrInvalidRow))
	}
	if len(owner.retirements) != 0 || owner.ordinaryFolds {
		rebases := make(map[EdgeKey[S]]pendingExistingEdgeAppend)
		var cleanup []func()
		if err := c.acknowledgeEdgeFloorCut(previous, published, func(view *graphstore.ReadView, before, after graphstore.EdgeFloorCensus) error {
			if len(owner.retirements) != 0 {
				if err := c.verifyPublishedEdgeFloorEdits(view, owner.retirements, before, after); err != nil {
					return err
				}
				if err := c.preparePendingEdgeAppendRetirementsLocked(view, owner.retirements, rebases); err != nil {
					return err
				}
			}
			if err := c.verifyTerminalAppendDeletesLocked(view, owner); err != nil {
				return err
			}
			if owner.ordinaryFolds {
				var err error
				cleanup, err = c.ordinaryContributionCleanupLocked(context.Background(), view, owner)
				return err
			}
			return nil
		}); err != nil {
			return err
		}
		c.installPendingEdgeAppendRetirementsLocked(rebases)
		for _, terminal := range owner.terminalAppends {
			terminal.acknowledged = true
		}
		for _, release := range cleanup {
			release()
		}
	} else if err := c.StorageEdgeTombstonesPublished(previous, published); err != nil {
		return err
	}
	for key, physical := range owner.retirements {
		if applied, retained := c.storage.contributionEdgeRetirements[key]; retained {
			c.storage.installContributionEdgeRetirementLocked(key, physical.after, applied.after, applied.appliedAt)
		}
	}
	owner.releaseEdgeFloorDependenciesLocked()
	return nil
}

func (owner *AppliedContributionDeletes[S, T]) releaseEdgeFloorDependenciesLocked() {
	if owner == nil || !owner.edgeFloorsPending {
		return
	}
	storage := owner.storage
	for edge := range owner.buckets {
		key := EdgeKey[S](edge)
		storage.pendingContributionDeletes[key]--
		if storage.pendingContributionDeletes[key] == 0 {
			delete(storage.pendingContributionDeletes, key)
		}
	}
	if len(storage.pendingContributionDeletes) == 0 {
		storage.pendingContributionDeletes = nil
		storage.pendingContributionWriters = nil
	} else {
		delete(storage.pendingContributionWriters, owner)
	}
	owner.edgeFloorsPending = false
	owner.terminalAppends = nil
	owner.retirements = nil
}

// StoreRows stages a graph-first contribution Delete on the current commit
// cut. A later committed replacement of the same identity is preserved during
// retry. Other Sources and both endpoint rows are outside this operation.
func (p *AppliedContributionDeletes[S, T]) StoreRows(
	ctx context.Context, rows *graphstore.Rows[S, T], snapshot *tarp.Snapshot, batch graphstore.Writer, generation uint64,
	_ StorageKeys[S],
) error {
	return p.storeRows(ctx, rows, snapshot, batch, generation, false)
}

func (p *AppliedContributionDeletes[S, T]) storeRows(
	ctx context.Context, rows *graphstore.Rows[S, T], snapshot *tarp.Snapshot, batch graphstore.Writer, generation uint64,
	exactPreimage bool,
) error {
	p.retirements = nil
	if fault := p.storage.fault.Load(); fault != nil {
		return *fault
	}
	if len(p.buckets) == 0 {
		return ctx.Err()
	}
	return p.storage.withBorrowedEdgeFloorCut(ctx, snapshot, generation, func(view *graphstore.ReadView) error {
		if view.Lineage() != p.lineage {
			return graphstore.ErrGenerationChanged
		}
		retirements := make(map[EdgeKey[S]]edgeCausalOverlay)
		for edge, ids := range p.buckets {
			key := EdgeKey[S](edge)
			terminal := p.terminalAppends[key]
			retained := terminal != nil && terminal.cut.after.present
			wantRetired, settled := p.settled[key]
			checkExact := exactPreimage || retained || settled || p.preserveTopology
			if checkExact {
				before, err := readStoredEdgeCausalPreimage(ctx, rows, view, edge)
				if err != nil {
					return err
				}
				if !before.equal(p.edgeBefore[key]) {
					return fmt.Errorf("%w: scoped contribution Delete Edge preimage changed", graphstore.ErrInvalidRow)
				}
				if settled || p.preserveTopology {
					if err := checkStoredEdgeTopology(ctx, rows, view, edge, before.present); err != nil {
						return err
					}
				}
			}
			if err := p.storeBucket(ctx, rows, view, batch, edge, ids, retirements, checkExact); err != nil {
				return err
			}
			if _, retired := retirements[key]; settled && retired != wantRetired {
				return ErrStoredContributionDeletePreimage
			}
			if terminal != nil {
				if retained {
					if err := verifyRetainedTerminalAppendSources(ctx, rows, view, edge, terminal, ids); err != nil {
						return err
					}
				} else if terminal.cut.before.present {
					staged, found := retirements[key]
					if !found || !staged.before.equal(terminal.cut.before) || !staged.after.equal(terminal.cut.after) {
						return ErrStoredContributionDeletePreimage
					}
				} else if err := checkTerminalAppendAbsence(ctx, rows, view, edge, terminal.cut.before); err != nil {
					return err
				}
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		p.retirements = retirements
		return nil
	})
}

func (p *AppliedContributionDeletes[S, T]) storeBucket(
	ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, batch graphstore.Writer,
	edge graphstore.EdgeKey[S], ids map[graphstore.SourceID]appliedContributionSource, retirements map[EdgeKey[S]]edgeCausalOverlay, exactPreimage bool,
) error {
	snapshot, generation := view.Snapshot, view.Generation
	removed := make(map[graphstore.SourceID]struct{})
	for id, before := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := p.storeFloor(rows, snapshot, batch, generation, edge, id); err != nil {
			return err
		}
		if !before.found && !exactPreimage {
			continue
		}
		source, found, err := rows.GetSource(snapshot, generation, edge, id)
		if err != nil {
			return err
		}
		if exactPreimage && (found != before.found || found && !source.Equal(before.source)) {
			return fmt.Errorf("%w: scoped contribution Delete Source preimage changed", graphstore.ErrInvalidRow)
		}
		if !found || !source.Equal(before.source) {
			continue
		}
		if err := rows.ReplaceSource(batch, generation, edge, id, &source, nil); err != nil {
			return err
		}
		removed[id] = struct{}{}
	}
	if len(removed) == 0 {
		return nil
	}
	survives, err := hasStoredContributionSurvivor(ctx, rows, view, edge, removed)
	if err != nil {
		return err
	}
	if survives {
		header, present, err := rows.GetEdge(snapshot, generation, edge)
		if err != nil {
			return err
		}
		if !present {
			return fmt.Errorf("%w: contribution Delete found a Source without an Edge", graphstore.ErrInvalidRow)
		}
		return rows.TouchEdgeSourceRevision(ctx, batch, generation, edge, header)
	}
	if p.preserveTopology {
		return ErrStoredContributionDeletePreimage
	}
	preimage, err := readStoredEdgeCausalPreimage(ctx, rows, view, edge)
	if err != nil {
		return err
	}
	if !preimage.present {
		return fmt.Errorf("%w: contribution Delete found a Source without an Edge", graphstore.ErrInvalidRow)
	}
	if err := rows.DeleteEdge(batch, generation, edge); err != nil {
		return err
	}
	retirement := preimage.retireBucket()
	if err := stageEdgeCausalFloors(rows, batch, generation, edge, retirement); err != nil {
		return err
	}
	retirements[EdgeKey[S](edge)] = retirement
	return nil
}

// A retained Source, including an expired one awaiting GC, owns its header.
// A terminal edit reads through at most the Sources it removes and the first survivor.
func hasStoredContributionSurvivor[S comparable, T, Removed any](
	ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, key graphstore.EdgeKey[S], removed map[graphstore.SourceID]Removed,
) (bool, error) {
	for source, err := range rows.Sources(ctx, view.Snapshot, view.Generation, key) {
		if err != nil {
			return false, err
		}
		if _, deleting := removed[source.ID]; !deleting {
			return true, nil
		}
	}
	return false, ctx.Err()
}

func (p *AppliedContributionDeletes[S, T]) storeFloor(
	rows *graphstore.Rows[S, T], snapshot *tarp.Snapshot, batch graphstore.Writer, generation uint64,
	edge graphstore.EdgeKey[S], id graphstore.SourceID,
) error {
	if !p.applicationTime.Before(p.expiration) {
		return nil
	}
	key := contributionDeleteFloor(EdgeContributionKey[S]{Tail: edge.Tail, Head: edge.Head, ContribID: id.ContribID})
	old, _, err := rows.GetFloor(snapshot, generation, key)
	if err != nil {
		return err
	}
	next, changed := (tombstoneEntry{ts: old.HLC, expiration: old.Expiration}).replace(p.stamp, p.expiration)
	if !changed {
		return nil
	}
	return storeFloor(rows, batch, generation, key, next)
}
