package graphcache

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/tarp"
)

type storedEdgeDeletes[S comparable] struct {
	generation          uint64
	edits               map[EdgeKey[S]]storedEdgeDeleteEdit[S]
	terminalUnprojected []graphstore.EdgeKey[S]
	endpointRelease     []S
	retirementBudget    *graphstore.EdgeSourceRetirementBudget
}

type storedEdgeDeleteDegree struct {
	before  graphstore.TopologyDegree
	removed graphstore.TopologyDegree
}

type terminalEdgeTopology[S comparable] map[S]storedEdgeDeleteDegree

func (proof terminalEdgeTopology[S]) permitsRetiringEndpoint(key S) bool {
	if proof == nil {
		return true // The caller still checks its complete applied topology.
	}
	degree, found := proof[key]
	return found && degree.before == degree.removed
}

type storedEdgeDeleteEdit[S comparable] struct {
	causal      edgeCausalOverlay
	removal     graphstore.SourceRemoval[S]
	unprojected bool
}

// StorageEdgesPublished acknowledges a successful durable commit while the
// transaction still owns graph visibility. Only certified terminal edits can
// release endpoint descriptors.
func (tx *EdgeDeleteTransaction[S, T]) StorageEdgesPublished() {
	if tx != nil && !tx.closed {
		tx.stage.storageTerminalEdgesPublished()
	}
}

// PromoteSourceRetirement prewrites the same prepared survivors. The
// reversible Delete projection and its request outcomes already own this cut.
func (tx *EdgeDeleteTransaction[S, T]) PromoteSourceRetirement(ctx context.Context) (bool, error) {
	if tx == nil || tx.closed || tx.stage.stored == nil || !tx.stage.applied {
		return false, nil
	}
	s, stored := tx.stage, tx.stage.stored
	budget := stored.retirementBudget
	if budget.HasCandidate() || !slices.ContainsFunc(s.plans, func(plan *stagedEdgeDeletePlan[S]) bool {
		edit := stored.edits[plan.key]
		return edit.removal.CopiesSurvivors()
	}) {
		return false, nil
	}
	if err := budget.BeginCandidatePromotion(ctx, s.cache.storage.db); err != nil {
		return false, err
	}
	for _, plan := range s.plans {
		edit := stored.edits[plan.key]
		if err := s.cache.storage.rows.PromoteSourceRemoval(ctx, budget, &edit.removal); err != nil {
			return false, err
		}
		stored.edits[plan.key] = edit
	}
	return true, budget.FinishCandidatePromotion()
}

func (s *stagedEdgeDelete[S, T]) storageTerminalEdgesPublished() {
	if !s.applied || s.undo.retiredEndpoints == nil {
		return
	}
	if s.stored != nil && s.cache.storage.settledEdgeHeaderLineage != 0 {
		for _, endpoint := range s.stored.endpointRelease {
			if expiry, eligible := s.cache.retirableStoredEndpointLocked(endpoint, false); eligible && s.cache.vertices.Detach(endpoint) {
				s.undo.retiredEndpoints = append(s.undo.retiredEndpoints, retiredEdgeEndpoint[S]{key: endpoint, expiration: expiry})
			}
		}
		return
	}
	for _, plan := range s.plans {
		if plan.before == nil || !s.retiresStoredEdge(plan) {
			continue
		}
		for _, endpoint := range [...]S{plan.key.Tail, plan.key.Head} {
			if !s.topology.permitsRetiringEndpoint(endpoint) {
				continue
			}
			s.retireStoredEndpointLocked(endpoint)
		}
	}
}

func (s *stagedEdgeDelete[S, T]) retireStoredEndpointLocked(endpoint S) {
	// The writer proves persisted isolation. A staged Delete may run
	// alongside a known disjoint unpublished edit; retain any descriptor
	// still incident to its applied topology.
	if expiry, retired := s.cache.retireIsolatedStoredEndpointLocked(endpoint); retired {
		s.undo.retiredEndpoints = append(s.undo.retiredEndpoints, retiredEdgeEndpoint[S]{key: endpoint, expiration: expiry})
	}
}

func (s *stagedEdgeDelete[S, T]) planStoredDeletes(
	ctx context.Context, keys []EdgeKey[S], now time.Time, wholeBucket bool, prefix *storedEdgePrefixSelection[S],
) (err error) {
	c := s.cache
	if c.storage == nil {
		return errors.New("graphcache: committed Edge Delete requires bound storage")
	}
	if err := c.StorageError(); err != nil {
		return err
	}
	if prefix != nil && !c.usesSettledUnprojectedEdgeHeadersLocked() {
		return ErrStoredEdgePrefixPreimage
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
	if err := c.storage.checkAppliedEdgeTombstoneCut(ctx, view); err != nil {
		return s.storedDeletePlanError(ctx, err)
	}
	if prefix != nil {
		keys, err = s.selectStoredEdgePrefixKeys(ctx, view, now, prefix)
		if err != nil || len(keys) == 0 {
			return err
		}
		prefix.keys = keys
	}
	s.allocateOutcomes(len(keys))
	err = s.planStoredDeletesWithBudget(ctx, view, keys, now, wholeBucket)
	if err == nil && prefix != nil && len(s.accepted) != len(keys) {
		err = fmt.Errorf("%w: admitted Edge prefix changed on its pinned cut", graphstore.ErrInvalidRow)
	}
	return s.storedDeletePlanError(ctx, err)
}

func (s *stagedEdgeDelete[S, T]) storedDeletePlanError(ctx context.Context, err error) error {
	if err != nil && !errors.Is(err, errStoredEdgeAddNeedsOwner) {
		return s.cache.onlineStorageError(ctx, err)
	}
	return err
}

func (s *stagedEdgeDelete[S, T]) planStoredDeletesWithBudget(
	ctx context.Context, view *graphstore.ReadView, keys []EdgeKey[S], now time.Time, wholeBucket bool,
) error {
	budget := graphstore.NewEdgeSourceRetirementBudget()
	err := s.planStoredDeletesAt(ctx, view, keys, now, wholeBucket, budget)
	if !errors.Is(err, graphstore.ErrSourceRetirementStagedLimit) {
		return err
	}
	if err := budget.Close(); err != nil {
		return err
	}
	budget, err = s.cache.storage.db.BeginEdgeSourceCandidate(ctx)
	if err != nil {
		return err
	}
	clear(s.outcomes)
	s.accepted = s.accepted[:0]
	s.plans = s.plans[:0]
	return s.planStoredDeletesAt(ctx, view, keys, now, wholeBucket, budget)
}

func (s *stagedEdgeDelete[S, T]) storedDeletePreimage(
	ctx context.Context, view *graphstore.ReadView, key EdgeKey[S], now time.Time,
) (edgeCausalPreimage, bool, error) {
	before, err := s.cache.readSettledEdgeWritePreimageLocked(ctx, view, key)
	return before, err == nil && (s.expireAt.IsZero() || before.state().transition(deleteWrite, s.ts, now) == installDelete), err
}

func (s *stagedEdgeDelete[S, T]) planStoredDeletesAt(ctx context.Context, view *graphstore.ReadView,
	keys []EdgeKey[S], now time.Time, wholeBucket bool, budget *graphstore.EdgeSourceRetirementBudget,
) error {
	c := s.cache
	s.stored = &storedEdgeDeletes[S]{
		generation:       view.Generation,
		edits:            make(map[EdgeKey[S]]storedEdgeDeleteEdit[S]),
		retirementBudget: budget,
	}
	// Later accepted occurrences see the physical postimage. A bucket with
	// surviving Source identities may have zero weight and no projection.
	accepted := make(map[EdgeKey[S]]bool)
	floorFree := s.expireAt.IsZero()
	retiringScopes := 0
	for i, key := range keys {
		if err := ctx.Err(); err != nil {
			return err
		}
		remains, seen := accepted[key]
		if seen {
			s.outcomes[i].Existed = remains
		} else {
			physical := graphstore.EdgeKey[S](key)
			before, allowed, err := s.storedDeletePreimage(ctx, view, key, now)
			if err != nil {
				return err
			}
			if !allowed {
				continue
			}
			var committed *edgeCausalPreimage
			if c.readsCertifiedServingEdgeFloorsLocked() {
				committed = &before
			}
			plan, err := s.planBucketLocked(key, committed)
			if err != nil {
				return err
			}
			preimage := c.appliedEdgeHeaderLocked(key, plan.before)
			if preimage.kind == appliedEdgeOwnedAbsence {
				return errStoredEdgeAddNeedsOwner
			}
			var edit storedEdgeDeleteEdit[S]
			if before.present && preimage.kind == appliedEdgeUnprojected && c.usesSettledUnprojectedEdgeHeadersLocked() {
				if err := s.checkUnprojectedHeaderLocked(ctx, view, key, before.header); err != nil {
					return err
				}
				edit.unprojected = true
			} else if err := before.requireCompleteProjection(preimage); err != nil {
				return err
			}
			if before.present {
				keep := func(id graphstore.SourceID, source graphstore.Source) bool {
					return !floorFree && !wholeBucket && id.ContribID != ([24]byte{}) && addWrite.admits(source.HLC, s.ts) && cache.IsLiveAt(source.Expiration, now)
				}
				after := graphstore.Edge{LastOrdinal: before.header.LastOrdinal}
				var removal graphstore.SourceRemoval[S]
				if edit.unprojected && budget != nil {
					removal, err = c.storage.rows.PlanSourceRemovalWithRetirement(ctx, view, physical, before.header, after, now, s.ts, floorFree || wholeBucket, budget, keep)
				} else {
					removal, err = c.storage.rows.PlanSourceRemoval(ctx, view, physical, before.header, after, now, keep)
				}
				if err != nil {
					return err
				}
				edit.removal = removal
				if removal.RetiresScope() {
					retiringScopes++
				}
			} else if err := c.storage.rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, physical); err != nil {
				return err
			}
			remaining := edit.removal.Remaining()
			header := edit.removal.Header()
			if !edit.unprojected {
				plan.after = projectStoredBucket(header, remaining)
			}
			edit.causal = edgeCausalOverlay{before: before}
			if floorFree {
				edit.causal.after = plan.causalBefore.afterFloorFreeDelete()
			} else {
				edit.causal.after = plan.causalBefore.withHeader(header, remaining.Count != 0).afterDeleteFloors(s.ts, s.expireAt)
			}
			if edit.unprojected && !edit.causal.after.present {
				s.stored.terminalUnprojected = append(s.stored.terminalUnprojected, physical)
			}
			s.stored.edits[key] = edit
			s.plans = append(s.plans, plan)
			s.outcomes[i].Existed = before.present
			accepted[key] = edit.causal.after.present
		}
		s.outcomes[i].Accepted = true
		s.accepted = append(s.accepted, IndexedEdgeDelete[S]{Index: i, Key: key})
	}
	if err := budget.CheckSourceRetirementCapacity(ctx, view, retiringScopes); err != nil {
		return err
	}
	if err := c.checkUnprojectedEdgeRetirementsLocked(len(s.stored.terminalUnprojected)); err != nil {
		return err
	}
	return s.planStoredDeleteTopology(ctx, view)
}

func (s *stagedEdgeDelete[S, T]) checkUnprojectedHeaderLocked(
	ctx context.Context, view *graphstore.ReadView, key EdgeKey[S], expected graphstore.Edge,
) error {
	header, present, err := s.cache.readSettledUnprojectedEdgeHeaderLocked(ctx, view, key)
	if err != nil {
		return err
	}
	if !present || header != expected {
		return fmt.Errorf("%w: stored Delete differs from its settled Edge header", graphstore.ErrInvalidRow)
	}
	return nil
}

// Repeated request slots share a plan and a retained Source keeps its bucket.
func (s *stagedEdgeDelete[S, T]) planStoredDeleteTopology(ctx context.Context, view *graphstore.ReadView) (err error) {
	s.storedProjection = true
	s.topology, err = s.cache.readTerminalEdgeTopology(ctx, view.Snapshot, view.Generation, s.terminalStoredEdges())
	return err
}

func (s *stagedEdgeDelete[S, T]) terminalStoredEdges() iter.Seq[graphstore.EdgeKey[S]] {
	return func(yield func(graphstore.EdgeKey[S]) bool) {
		for _, plan := range s.plans {
			if s.retiresStoredEdge(plan) && !yield(graphstore.EdgeKey[S](plan.key)) {
				return
			}
		}
	}
}

func (s *stagedEdgeDelete[S, T]) planStoredEndpointReleaseLocked(ctx context.Context, view *graphstore.ReadView) (err error) {
	if s.cache.storage.settledEdgeHeaderLineage == 0 || len(s.topology) == 0 {
		return ctx.Err()
	}
	s.stored.endpointRelease, err = s.cache.planCertifiedTerminalEndpointReleaseLocked(ctx, view, s.topology, s.terminalStoredEdges())
	return err
}

func (s *stagedEdgeDelete[S, T]) retiresStoredEdge(plan *stagedEdgeDeletePlan[S]) bool {
	if s.stored != nil {
		edit := s.stored.edits[plan.key].causal
		return edit.before.present && !edit.after.present
	}
	return plan.causalBefore.present && plan.after == nil
}

// Read the exact incoming memberships and only the endpoint degrees
// affected by these distinct retirements from the caller's selected cut.
func (c *GraphCache[S, T]) readTerminalEdgeTopology(
	ctx context.Context, snap *tarp.Snapshot, gen uint64, retired iter.Seq[graphstore.EdgeKey[S]],
) (terminalEdgeTopology[S], error) {
	rows := c.storage.rows
	var endpoints terminalEdgeTopology[S]
	var stats graphstore.TopologyStats
	for key := range retired {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if endpoints == nil {
			var ready bool
			var err error
			stats, ready, err = rows.GetTopologyStats(snap, gen)
			if err != nil {
				return nil, err
			}
			if !ready {
				if c.storage.topologyRequired {
					return nil, fmt.Errorf("%w: selected topology lost its completion record", graphstore.ErrInvalidRow)
				}
				// Standalone bindings may stage a Delete before installation.
				return nil, ctx.Err()
			}
			endpoints = make(terminalEdgeTopology[S])
		}
		if err := rows.CheckIncomingEdge(snap, gen, key); err != nil {
			return nil, err
		}
		tail := endpoints[key.Tail]
		tail.removed.Out++
		endpoints[key.Tail] = tail
		head := endpoints[key.Head]
		head.removed.In++
		endpoints[key.Head] = head
	}
	for key, degree := range endpoints {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		before, err := rows.GetTopologyDegree(snap, gen, key)
		if err != nil {
			return nil, err
		}
		if before.In < degree.removed.In || before.Out < degree.removed.Out || before.In > stats.Edges || before.Out > stats.Edges {
			return nil, fmt.Errorf("%w: terminal Edge edits differ from the selected topology degree", graphstore.ErrInvalidRow)
		}
		degree.before = before
		endpoints[key] = degree
	}
	return endpoints, ctx.Err()
}

// Recheck the selected projection before a terminal write. The adjacency
// rows and degree changes themselves are co-published by GraphStore.
func (s *stagedEdgeDelete[S, T]) checkStoredDeleteTopology(ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView) error {
	if s.topology == nil {
		return nil
	}
	snap, gen := view.Snapshot, view.Generation
	ready, err := rows.HasTopologyStats(snap, gen)
	if err != nil {
		return err
	}
	if !ready {
		return fmt.Errorf("%w: selected topology lost its completion record", graphstore.ErrInvalidRow)
	}
	for key, degree := range s.topology {
		if err := ctx.Err(); err != nil {
			return err
		}
		before, err := rows.GetTopologyDegree(snap, gen, key)
		if err != nil {
			return err
		}
		if before != degree.before {
			return fmt.Errorf("%w: Edge Delete topology preimage changed before publication", graphstore.ErrInvalidRow)
		}
	}
	for _, plan := range s.plans {
		if err := ctx.Err(); err != nil {
			return err
		}
		if s.retiresStoredEdge(plan) {
			if err := rows.CheckIncomingEdge(snap, gen, graphstore.EdgeKey[S](plan.key)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *stagedEdgeDelete[S, T]) checkCausalCapacityLocked() error {
	if s.stored != nil && s.cache.appliedEdgeTombstoneWitness().Certified() {
		requested := 0
		for _, plan := range s.plans {
			if !plan.causalBefore.state().hasEdgeCausalIdentity() {
				requested++
			}
		}
		return s.cache.checkEdgeCausalGrowthLocked(requested)
	}
	accepted := make([]EdgeKey[S], len(s.plans))
	for i, plan := range s.plans {
		accepted[i] = plan.key
	}
	return s.cache.checkEdgeCausalCapacityOnCutLocked(accepted, &s.fallback)
}

func (s *stagedEdgeDelete[S, T]) storeDeleteRows(ctx context.Context, rows *graphstore.Rows[S, T], snap *tarp.Snapshot, b graphstore.Writer, gen uint64) error {
	if gen != s.stored.generation {
		return fmt.Errorf("%w: Edge Delete crossed a graph generation", graphstore.ErrInvalidRow)
	}
	if err := s.cache.StorageError(); err != nil {
		return err
	}
	return s.cache.storage.withBorrowedEdgeFloorCut(ctx, snap, gen, func(view *graphstore.ReadView) error {
		s.stored.endpointRelease = nil
		if err := s.checkStoredDeleteTopology(ctx, rows, view); err != nil {
			return err
		}
		for _, plan := range s.plans {
			if err := ctx.Err(); err != nil {
				return err
			}
			key := graphstore.EdgeKey[S](plan.key)
			edit := s.stored.edits[plan.key]
			current, err := readStoredEdgeCausalPreimage(ctx, rows, view, key)
			if err != nil {
				return err
			}
			if !current.equal(edit.causal.before) {
				return fmt.Errorf("%w: Edge Delete causal preimage changed before publication", graphstore.ErrInvalidRow)
			}
			if edit.unprojected {
				if err := s.checkUnprojectedHeaderLocked(ctx, view, plan.key, edit.causal.before.header); err != nil {
					return err
				}
			}
			if edit.causal.before.present {
				if err := rows.StageSourceRemoval(ctx, snap, b, gen, edit.removal); err != nil {
					return err
				}
			} else if err := rows.VerifyNoEdgeRows(ctx, snap, gen, key); err != nil {
				return err
			}
			if err := stageEdgeCausalFloors(rows, b, gen, key, edit.causal); err != nil {
				return err
			}
		}
		return s.planStoredEndpointReleaseLocked(ctx, view)
	})
}
