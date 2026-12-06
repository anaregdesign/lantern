package graphcache

import (
	"context"
	"errors"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
)

type peerVertexPutPlan[S comparable, T any] struct {
	before   map[S]storedVertexBefore
	stage    *stagedVertexMutation[S, T]
	repair   *StoredVertexPutRepair[S, T]
	outcomes []PutOutcome
	accepted []int
	final    []int
}

// BeginStoredGraphOnlyPeerVertexPut prepares a replica Put on a certified
// committed cut. Its immutable items must remain valid until Commit or Abort.
// The caller excludes pending writes that can change the preimages or incidence and
// calls ApplyPreparedPeerPut after the complete WAL attempt is admitted.
func (c *GraphCache[S, T]) BeginStoredGraphOnlyPeerVertexPut(
	ctx context.Context, items []VertexItem[S, T], stamp hlc.Timestamp, equal func(T, T) bool,
) (*VertexPutTransaction[S, T], error) {
	if len(items) == 0 || stamp == (hlc.Timestamp{}) || equal == nil {
		return nil, ErrStoredVertexPutPreimage
	}
	c.mu.Lock()
	if c.publicationGate == nil || !c.supportsStagedVertexTerminalLocked() || !c.usesSettledUnprojectedEdgeHeadersLocked() {
		c.mu.Unlock()
		return nil, ErrStoredVertexPutPreimage
	}
	c.publicationGate.Lock()
	c.searchCommitMu.Lock()
	transferred := false
	defer func() {
		if !transferred {
			c.unlockStagedVertexBegin()
		}
	}()
	plan, err := c.prepareOwnedPeerVertexPutsLocked(ctx, items, stamp, equal, vertexOmissionPermanentConnected)
	if err != nil {
		return nil, err
	}
	if plan.outcomes == nil {
		return nil, ErrStoredVertexPutPreimage
	}
	stage := plan.stage
	if stage == nil {
		stage = &stagedVertexMutation[S, T]{cache: c}
	} else {
		stage.bindCheckedVertexPreimages(stage.keys, plan.before, plan.repair.lineage)
	}
	transferred = true
	return &VertexPutTransaction[S, T]{
		stage: stage, result: VertexPutStageResult{Outcomes: plan.outcomes},
		peer: &peerVertexPutStage[S, T]{items: items, stamp: stamp, accepted: plan.accepted, before: plan.before},
	}, nil
}

type peerVertexPutStage[S comparable, T any] struct {
	items    []VertexItem[S, T]
	stamp    hlc.Timestamp
	accepted []int
	before   map[S]storedVertexBefore
	absence  *StoredVertexAbsence[S, T]
}

// ApplyPreparedPeerPut installs the admitted effects while the publication
// cut is still held. The caller may abort the stage before the WAL selects it.
func (tx *VertexPutTransaction[S, T]) ApplyPreparedPeerPut() {
	if tx == nil || tx.closed || tx.peer == nil || tx.stage.applied {
		panic("graphcache: prepared peer Vertex Put applied in invalid state")
	}
	p := tx.peer
	if len(p.accepted) != 0 {
		tx.stage.applyPutLocked(p.items, p.accepted, tx.result.Outcomes, p.stamp, p.before)
	}
}

// TryApplyOwnedPeerVertexPuts uses one committed cut for both admission and
// the original WAL's postimages. The serving publisher excludes earlier
// pending owners touching these keys. Nil outcomes decline before apply.
func (c *GraphCache[S, T]) TryApplyOwnedPeerVertexPuts(
	ctx context.Context, items []VertexItem[S, T], stamp hlc.Timestamp, equal func(T, T) bool,
) ([]PutOutcome, []int, *StoredVertexPutRepair[S, T], error) {
	return c.tryApplyOwnedPeerVertexPuts(ctx, items, stamp, equal, vertexOmissionIsolated)
}

// TryApplyGraphOnlyPeerVertexPuts can acquire a permanent connected
// preimage. The caller excludes pending Vertex writes and incident Edge effects.
func (c *GraphCache[S, T]) TryApplyGraphOnlyPeerVertexPuts(
	ctx context.Context, items []VertexItem[S, T], stamp hlc.Timestamp, equal func(T, T) bool,
) ([]PutOutcome, []int, *StoredVertexPutRepair[S, T], error) {
	return c.tryApplyOwnedPeerVertexPuts(ctx, items, stamp, equal, vertexOmissionPermanentConnected)
}

func (c *GraphCache[S, T]) tryApplyOwnedPeerVertexPuts(
	ctx context.Context, items []VertexItem[S, T], stamp hlc.Timestamp, equal func(T, T) bool, scope vertexOmissionScope,
) ([]PutOutcome, []int, *StoredVertexPutRepair[S, T], error) {
	if len(items) == 0 || stamp == (hlc.Timestamp{}) || equal == nil {
		return nil, nil, nil, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.supportsStagedVertexTerminalLocked() {
		return nil, nil, nil, nil
	}
	if c.publicationGate != nil {
		c.publicationGate.Lock()
		defer c.publicationGate.Unlock()
	}
	plan, err := c.prepareOwnedPeerVertexPutsLocked(ctx, items, stamp, equal, scope)
	if err != nil {
		return nil, nil, nil, err
	}
	if plan.stage == nil {
		return plan.outcomes, nil, nil, nil
	}
	if err := plan.stage.retainPeerVertexPutAbsenceLocked(plan.repair); err != nil {
		return nil, nil, nil, err
	}
	plan.stage.applyPutLocked(items, plan.accepted, plan.outcomes, stamp, plan.before)
	plan.stage.clearCanceledPeerBarriersLocked(items, plan)
	return plan.outcomes, plan.final, plan.repair, nil
}

func (c *GraphCache[S, T]) prepareOwnedPeerVertexPutsLocked(
	ctx context.Context, items []VertexItem[S, T], stamp hlc.Timestamp, equal func(T, T) bool, scope vertexOmissionScope,
) (peerVertexPutPlan[S, T], error) {
	if err := c.StorageError(); err != nil {
		return peerVertexPutPlan[S, T]{}, err
	}
	if err := ctx.Err(); err != nil {
		return peerVertexPutPlan[S, T]{}, err
	}
	view, err := c.storage.read()
	if err != nil {
		return peerVertexPutPlan[S, T]{}, c.onlineStorageError(ctx, err)
	}
	plan, err := c.planOwnedPeerVertexPutsLocked(ctx, view, items, stamp, equal, scope)
	if closeErr := view.Close(); closeErr != nil {
		return peerVertexPutPlan[S, T]{}, c.storage.fence(errors.Join(err, closeErr))
	}
	if err != nil && !errors.Is(err, ErrStoredVertexAbsencePending) && !errors.Is(err, ErrStoredVertexPutPreimage) {
		err = c.onlineStorageError(ctx, err)
	}
	if err != nil {
		return peerVertexPutPlan[S, T]{}, err
	}
	return plan, ctx.Err()
}

func (s *stagedVertexMutation[S, T]) retainPeerVertexPutAbsenceLocked(repair *StoredVertexPutRepair[S, T]) error {
	if repair.absence != nil {
		if err := repair.absence.registerLocked(); err != nil {
			return err
		}
		s.absence = repair.absence
	}
	return nil
}

func (s *stagedVertexMutation[S, T]) clearCanceledPeerBarriersLocked(items []VertexItem[S, T], plan peerVertexPutPlan[S, T]) {
	for _, i := range plan.final {
		key := items[i].Key
		if plan.outcomes[i] == PutOutcomeAppliedAndLive && plan.before[key].barrier.HLC == (hlc.Timestamp{}) {
			// A preceding slot's D3 was canceled by this final live slot.
			s.cache.releaseVertexBarrierEditLocked(key, hlc.Timestamp{})
		}
	}
}

func (c *GraphCache[S, T]) planOwnedPeerVertexPutsLocked(
	ctx context.Context, view *graphstore.ReadView, items []VertexItem[S, T], stamp hlc.Timestamp, equal func(T, T) bool, scope vertexOmissionScope,
) (plan peerVertexPutPlan[S, T], err error) {
	before, err := c.exactVertexPreimagesWithOmissionLocked(ctx, view, vertexItemKeys(items), scope, nil)
	if err != nil || before == nil {
		return plan, err
	}
	now := c.applicationTime()
	outcomes := make([]PutOutcome, len(items))
	accepted, _ := c.planVertexPutsLocked(items, stamp, before, now, outcomes)
	if !c.storage.omitsPermanentIsolatedVertices {
		if !hasTerminalVertexPut(accepted, outcomes) {
			return plan, nil
		}
		if len(items) == 1 && items[0].CausalBarrier {
			prior := before[items[0].Key]
			if prior.hasFloors() || !prior.meta.HLC.Less(stamp) {
				return plan, nil // Preserve the dense singleton floor fallback.
			}
		}
	}
	plan.outcomes = outcomes
	if len(accepted) == 0 {
		return plan, nil
	}
	plan.before, plan.accepted = before, accepted
	plan.final = finalVertexIndexes(items, accepted)
	plan.stage, err = c.prepareStagedVertexMutationLocked(vertexKeysAt(items, accepted), nil, nil, now, before)
	if err != nil {
		return plan, err
	}
	plan.repair, err = c.capturePeerVertexPutRepairLocked(ctx, view, items, stamp, equal, plan)
	return plan, err
}

func (c *GraphCache[S, T]) capturePeerVertexPutRepairLocked(
	ctx context.Context, view *graphstore.ReadView, items []VertexItem[S, T], stamp hlc.Timestamp, equal func(T, T) bool, plan peerVertexPutPlan[S, T],
) (*StoredVertexPutRepair[S, T], error) {
	repair := &StoredVertexPutRepair[S, T]{lineage: view.Lineage(), cache: c, storage: c.storage, stamp: stamp, equalLive: equal}
	for _, i := range plan.final {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		item := items[i]
		before := plan.before[item.Key]
		terminal := plan.outcomes[i] == PutOutcomeExpired
		if !terminal && before.connected == nil && before.receiptHeader == nil && !before.hasFloors() && (!before.present || before.meta.HLC.Less(stamp)) {
			continue // Ordinary live replacement uses its stamp-ordered writer.
		}
		physical, err := c.storage.checkedVertexRowFromMetadata(ctx, view, item.Key, before)
		if err != nil {
			return nil, err
		}
		if terminal {
			if repair.absence == nil {
				repair.absence = &StoredVertexAbsence[S, T]{
					cache: c, storage: c.storage, lineage: view.Lineage(), terminal: tombstoneEntry{ts: stamp},
					before: make(map[S]storedVertexPhysicalRow),
				}
			}
			repair.absence.before[item.Key] = physical
			continue
		}
		if repair.liveReplacements == nil {
			repair.liveReplacements = make(map[S]storedVertexLiveReplacement[T])
		}
		repair.liveReplacements[item.Key] = storedVertexLiveReplacement[T]{
			before: physical, value: item.Value, expiration: item.Expiration,
		}
	}
	return repair, nil
}

// BeginStoredGraphOnlyPeerVertexBarrierOverLivePut prepares a newer explicit
// D3 over an applied finite Put. The serving publisher excludes other writes
// to this Vertex and its incidence until selection. Abort leaves the earlier
// Put in charge of its original postimage.
func (c *GraphCache[S, T]) BeginStoredGraphOnlyPeerVertexBarrierOverLivePut(
	ctx context.Context, key S, stamp hlc.Timestamp, lineage uint64, earlier StoredVertexPutWitness[T],
) (*VertexPutTransaction[S, T], error) {
	c.mu.Lock()
	if c.publicationGate == nil || !c.usesSettledUnprojectedEdgeHeadersLocked() || !c.readsCommittedEndpointIncidenceLocked() {
		c.mu.Unlock()
		return nil, ErrStoredVertexPutPreimage
	}
	c.publicationGate.Lock()
	c.searchCommitMu.Lock()
	transferred := false
	defer func() {
		if !transferred {
			c.unlockStagedVertexBegin()
		}
	}()
	tx, err := c.preparePeerVertexBarrierOverLivePutLocked(ctx, key, stamp, lineage, earlier, true)
	if err != nil {
		return nil, err
	}
	transferred = true
	return tx, nil
}

// ApplyOwnedPeerVertexBarrierOverLivePut retains an applied D3 for the
// embedded profile. Either owner may select first while its exact absence
// masks both possible durable preimages.
func (c *GraphCache[S, T]) ApplyOwnedPeerVertexBarrierOverLivePut(
	ctx context.Context, key S, stamp hlc.Timestamp, lineage uint64, earlier StoredVertexPutWitness[T],
) (*StoredVertexAbsence[S, T], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.publicationGate != nil {
		c.publicationGate.Lock()
		defer c.publicationGate.Unlock()
	}
	tx, err := c.preparePeerVertexBarrierOverLivePutLocked(ctx, key, stamp, lineage, earlier, false)
	if err != nil {
		return nil, err
	}
	owner := tx.peer.absence
	if err := owner.registerLocked(); err != nil {
		return nil, err
	}
	tx.stage.absence = owner
	tx.ApplyPreparedPeerPut()
	return owner, nil
}

func (c *GraphCache[S, T]) preparePeerVertexBarrierOverLivePutLocked(
	ctx context.Context, key S, stamp hlc.Timestamp, lineage uint64, earlier StoredVertexPutWitness[T], certified bool,
) (*VertexPutTransaction[S, T], error) {
	if !c.supportsStagedVertexTerminalLocked() || !c.storage.readsOmittedVertexSlots() ||
		!c.storage.omitsFiniteIsolatedVertices || c.storage.hasDetachedReset.Load() ||
		earlier.Stamp == (hlc.Timestamp{}) || !earlier.Stamp.Less(stamp) || earlier.Expiration.IsZero() ||
		earlier.Matches == nil || !c.isolatedVertexLocked(key) {
		return nil, ErrStoredVertexPutPreimage
	}
	if c.pendingVertexAbsenceLocked(key) != nil ||
		!c.matchesStoredLiveVertexPutLocked(key, earlier.Stamp, earlier.Expiration, earlier.Matches) {
		return nil, ErrStoredVertexPutPreimage
	}

	var physical storedVertexPhysicalRow
	err := c.withStoredVertexPreimageCut(ctx, lineage, func(view *graphstore.ReadView) error {
		if certified {
			if err := c.checkStoredPeerBarrierIsolation(ctx, view, key); err != nil {
				return err
			}
		}
		var err error
		physical, _, err = c.storage.physicalVertexRow(view, key)
		if err != nil {
			return c.onlineStorageError(ctx, err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	before := physical.preimage
	if !before.present || before.hasFloors() || before.meta.Expiration.IsZero() || !before.meta.HLC.Less(earlier.Stamp) {
		return nil, ErrStoredVertexPutPreimage
	}
	applied := map[S]storedVertexBefore{key: {present: true, meta: graphstore.VertexMetadata{
		HLC: earlier.Stamp, Expiration: earlier.Expiration,
	}}}
	items := []VertexItem[S, T]{{Key: key, CausalBarrier: true}}
	outcomes := []PutOutcome{PutOutcomeSuperseded}
	now := c.applicationTime()
	accepted, _ := c.planVertexPutsLocked(items, stamp, applied, now, outcomes)
	if len(accepted) != 1 || outcomes[0] != PutOutcomeExpired {
		return nil, ErrStoredVertexPutPreimage
	}
	stage, err := c.prepareStagedVertexMutationLocked([]S{key}, nil, nil, now, applied)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	owner := &StoredVertexAbsence[S, T]{
		cache: c, storage: c.storage, lineage: lineage, terminal: tombstoneEntry{ts: stamp},
		before: map[S]storedVertexPhysicalRow{key: physical},
	}
	if !certified {
		owner.earlierPut = &storedVertexEarlierPut[T]{meta: applied[key].meta, value: c.appliedVertexSlotLocked(key).value}
	}
	return &VertexPutTransaction[S, T]{
		stage: stage, result: VertexPutStageResult{Outcomes: outcomes},
		peer: &peerVertexPutStage[S, T]{items: items, stamp: stamp, before: applied, accepted: accepted, absence: owner},
	}, nil
}

func (c *GraphCache[S, T]) checkStoredPeerBarrierIsolation(ctx context.Context, view *graphstore.ReadView, key S) error {
	degree, err := c.committedEndpointIncidenceLocked(ctx, view, key)
	if err != nil {
		return err
	}
	if degree != (graphstore.TopologyDegree{}) {
		return ErrStoredVertexPutPreimage
	}
	return nil
}
