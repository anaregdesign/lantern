package graphcache

import (
	"context"
	"errors"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
)

// IndexedEdgeContributionDelete identifies every causally admitted request
// position, including an absent or duplicated contribution.
type IndexedEdgeContributionDelete[S comparable] = IndexedDelete[EdgeContributionKey[S]]

func validateEdgeContributionKeys[S comparable](keys []EdgeContributionKey[S], ts hlc.Timestamp, expiration time.Time) error {
	for _, key := range keys {
		if key.ContribID.IsZero() {
			return errors.New("graphcache: contribution deletion requires a nonzero ContribID")
		}
	}
	if len(keys) > 0 && ts != (hlc.Timestamp{}) && expiration.IsZero() {
		return errors.New("graphcache: causal contribution deletion requires a D4 deadline")
	}
	return nil
}

func (c *GraphCache[S, T]) residentContributionFloorLocked(key EdgeContributionKey[S]) (tombstoneEntry, bool) {
	entry, present := c.edgeContributionTombstones.lookup(key)
	return tombstoneEntry{ts: entry.value, expiration: entry.deadline}, present
}

func (c *GraphCache[S, T]) edgeContributionTombstoneLocked(key EdgeContributionKey[S]) (tombstoneEntry, bool) {
	floor, present, _ := c.appliedContributionTombstoneLocked(key)
	return floor, present
}

func (c *GraphCache[S, T]) edgeContributionTombstoneLockedAt(key EdgeContributionKey[S], now time.Time) bool {
	tombstone, ok, err := c.appliedContributionTombstoneLocked(key)
	return err != nil || ok && !tombstone.expiration.IsZero() && now.Before(tombstone.expiration)
}

func (c *GraphCache[S, T]) edgeContributionDeleteAllowedLockedAt(key EdgeContributionKey[S], ts hlc.Timestamp, now time.Time) bool {
	floor, _ := c.edgeContributionTombstoneLocked(key)
	return (causalState{contribution: floor}).transition(contributionDeleteWrite, ts, now) == removeSource
}

func edgeContributionEstimatedBytes[S comparable](key EdgeContributionKey[S]) uint64 {
	return causalEdgeContributionBaseBytes + causalEdgeContributionDeadlineBaseBytes +
		2*(causalKeyPayloadBytes(key.Tail)+causalKeyPayloadBytes(key.Head))
}

func (c *GraphCache[S, T]) setEdgeContributionTombstoneLocked(key EdgeContributionKey[S], ts hlc.Timestamp, expiration, now time.Time) {
	if ts == (hlc.Timestamp{}) || !now.Before(expiration) {
		return
	}
	old, _ := c.edgeContributionTombstoneLocked(key)
	retained, ok := old.replace(ts, expiration)
	if !ok {
		return
	}
	if c.edgeContributionTombstones.upsert(key, retained.expiration, retained.ts) {
		c.recordNewEdgeContributionTombstoneLocked(key)
	}
}

func (c *GraphCache[S, T]) recordNewEdgeContributionTombstoneLocked(key EdgeContributionKey[S]) {
	c.contributionTombstonesPresent.Store(true)
	c.edgeContributionTombstoneBytes += edgeContributionEstimatedBytes(key)
	c.updateEdgeCausalHighWaterLocked()
	c.updateEdgeCausalBytesHighWaterLocked()
}

func (c *GraphCache[S, T]) clearEdgeContributionTombstoneLocked(key EdgeContributionKey[S]) {
	if c.edgeContributionTombstones.remove(key) {
		c.edgeContributionTombstoneBytes -= edgeContributionEstimatedBytes(key)
		if c.edgeContributionTombstones.Len() == 0 {
			c.contributionTombstonesPresent.Store(false)
		}
	}
}

// removeEdgeContributionLocked never subtracts from the aggregate. It
// recalculates source rows and retains an LWW Put floor if the last Add row
// disappeared with its bucket.
func (c *GraphCache[S, T]) removeEdgeContributionLocked(key EdgeContributionKey[S], now time.Time, owner *AppliedContributionDeletes[S, T]) bool {
	tailID, headID, found := c.edges.lookupIDs(key.Tail, key.Head)
	if !found {
		return false
	}
	edge := EdgeKey[S]{Tail: key.Tail, Head: key.Head}
	replaying := c.hasEdgeFloorReplayLocked()
	var replayBefore edgeCausalPreimage
	if replaying {
		var err error
		replayBefore, err = c.replayedEdgePreimageLocked(edge)
		if err != nil || !replayBefore.present {
			return false
		}
	}
	c.edges.mu.Lock()
	bucket := c.edges.tf[tailID].get(headID)
	if bucket == nil {
		c.edges.mu.Unlock()
		return false
	}
	existed, empty := bucket.removeContributionAt(key.ContribID, now, c.edges.edgeReader(key.Tail, key.Head).load)
	var retirement edgeCausalOverlay
	if empty {
		switch {
		case replaying:
			retirement = replayBefore.retireBucket()
		case owner != nil && owner.edgeFloorsPending:
			physical := owner.edgeBefore[edge]
			before := physical
			before.present, before.header = true, edgeBucketHeader(bucket)
			retirement = before.retireBucket()
			c.storage.installContributionEdgeRetirementLocked(edge, physical, retirement.after, now)
		default:
			retirement = c.appliedEdgeCausalPreimageLocked(edge, edgeBucketHeader(bucket), true).retireBucket()
			if c.storage != nil && retirement.before.barrier != retirement.after.barrier {
				c.storage.readsSettledEdgeBarrierPoints = false
			}
		}
		c.edges.deleteLocked(tailID, headID)
	}
	c.edges.mu.Unlock()
	if empty {
		c.applyEdgeCausalOverlayLocked(edge, retirement)
		c.onEdgeDeletedLocked(tailID, headID, key.Head)
	}
	return existed
}

// DeleteEdgeContributionsHLCDecisionsChecked atomically deletes individual Add
// identities with index-aligned observations. Even a missing accepted identity
// acquires a D4 tombstone to fence a delayed Add. Duplicate items observe
// their own turn in the batch. Capacity errors leave all state unchanged.
func (c *GraphCache[S, T]) DeleteEdgeContributionsHLCDecisionsChecked(
	keys []EdgeContributionKey[S], ts hlc.Timestamp, expiration time.Time,
) (DeleteOutcomes, error) {
	outcomes, _, err := c.deleteEdgeContributionsHLC(keys, ts, expiration, true, false)
	return outcomes, err
}

// DeleteEdgeContributionsHLCDecisions is the replication-safe counterpart:
// already-committed effects bypass this receiver's local admission budget.
func (c *GraphCache[S, T]) DeleteEdgeContributionsHLCDecisions(
	keys []EdgeContributionKey[S], ts hlc.Timestamp, expiration time.Time,
) (DeleteOutcomes, error) {
	outcomes, _, err := c.deleteEdgeContributionsHLC(keys, ts, expiration, false, false)
	return outcomes, err
}

// ApplyContributionDeletesCapturingRows applies the current graph decision
// and captures exact committed Source preimages before touching the graph.
// The serving caller must serialize plan, apply, and WAL repair. Strict
// local calls enforce the usual causal capacity before applying.
func (c *GraphCache[S, T]) ApplyContributionDeletesCapturingRows(
	keys []EdgeContributionKey[S], ts hlc.Timestamp, expiration time.Time, strict bool,
) (DeleteOutcomes, *AppliedContributionDeletes[S, T], error) {
	return c.deleteEdgeContributionsHLC(keys, ts, expiration, strict, true)
}

func (c *GraphCache[S, T]) deleteEdgeContributionsHLC(
	keys []EdgeContributionKey[S], ts hlc.Timestamp, expiration time.Time, strict, capture bool,
) (DeleteOutcomes, *AppliedContributionDeletes[S, T], error) {
	if err := validateEdgeContributionKeys(keys, ts, expiration); err != nil {
		return nil, nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(keys) != 0 {
		if c.hasEdgeFloorReplayLocked() && c.storage.edgeFloorReplayStats.durableBase {
			return nil, nil, graphstore.ErrGenerationChanged
		}
		if err := c.checkEdgeFloorProducerLocked(capture); err != nil {
			return nil, nil, err
		}
	}
	now := c.applicationTime()
	accepted := make([]EdgeContributionKey[S], 0, len(keys))
	acceptedIndexes := make([]int, 0, len(keys))
	for i, key := range keys {
		if c.edgeContributionDeleteAllowedLockedAt(key, ts, now) {
			accepted = append(accepted, key)
			acceptedIndexes = append(acceptedIndexes, i)
		}
	}
	if err := c.StorageError(); err != nil {
		return nil, nil, err
	}
	if strict && ts != (hlc.Timestamp{}) && now.Before(expiration) {
		if err := c.checkEdgeContributionCausalCapacityLocked(accepted); err != nil {
			return nil, nil, err
		}
	}
	var storage *AppliedContributionDeletes[S, T]
	var folds map[EdgeKey[S]]ordinaryContributionFold
	if capture {
		var err error
		storage, folds, err = c.captureAppliedContributionDeletes(context.Background(), accepted, ts, expiration, now, contributionDeleteCache, nil)
		if err != nil {
			return nil, nil, err
		}
	}
	plan, err := c.planDurableContributionTombstonesLocked(context.Background(), accepted, ts, expiration, now)
	if err != nil {
		return nil, nil, err
	}
	outcomes := make(DeleteOutcomes, len(keys))
	storage.retainEdgeFloorDependenciesLocked()
	for key, fold := range folds {
		if fold.terminal != nil {
			c.applyTerminalContributionFoldLocked(key, fold, storage, now)
		} else {
			fold.apply()
		}
	}
	for i, key := range accepted {
		index := acceptedIndexes[i]
		var existed bool
		if fold, streamed := folds[EdgeKey[S]{Tail: key.Tail, Head: key.Head}]; streamed {
			id := graphstore.SourceID{ContribID: key.ContribID}
			_, existed = fold.removed[id]
			delete(fold.removed, id)
		} else {
			existed = c.removeEdgeContributionLocked(key, now, storage)
		}
		outcomes[index] = DeleteOutcome{Accepted: true, Existed: existed}
		if c.storage != nil && c.storage.edgeFloorReplay != nil {
			if err := c.StorageError(); err != nil {
				return nil, nil, err
			}
		}
		if !c.durableContributionTombstones.active {
			c.setEdgeContributionTombstoneLocked(key, ts, expiration, now)
		}
	}
	for _, change := range plan.changes {
		c.edgeContributionTombstones.upsert(change.key, change.after.expiration, change.after.ts)
		if change.before.ts == (hlc.Timestamp{}) {
			c.accountNewContributionFloorLocked(change.key)
		}
	}
	if len(plan.changes) != 0 {
		c.durableContributionTombstones.oldest = plan.oldest
	}
	return outcomes, storage, nil
}

// ApplySnapshotEdgeContributionTombstoneHLC installs an unexpired D4 floor
// before replaying live edge contributions. Remote snapshot apply must not be
// refused solely because this replica's local causal budget is exhausted.
func (c *GraphCache[S, T]) ApplySnapshotEdgeContributionTombstoneHLC(
	key EdgeContributionKey[S], ts hlc.Timestamp, expiration time.Time,
) error {
	if !time.Now().Before(expiration) {
		return nil
	}
	_, err := c.DeleteEdgeContributionsHLCDecisions([]EdgeContributionKey[S]{key}, ts, expiration)
	return err
}

type stagedEdgeContributionDelete[S comparable, T any] struct {
	base           *stagedEdgeDelete[S, T]
	point          *AppliedContributionDeletes[S, T]
	pendingFolds   map[EdgeKey[S]]ordinaryContributionFold
	pendingUndo    []func()
	stored         map[EdgeKey[S]]map[graphstore.SourceID]graphstore.Source
	accepted       []IndexedEdgeContributionDelete[S]
	now            time.Time
	original       map[EdgeContributionKey[S]]stagedValue[tombstoneEntry]
	tombstones     stagedIndexedDeadlineUndo[EdgeContributionKey[S], hlc.Timestamp]
	tombstoneBytes uint64
	durableBefore  durableContributionTombstones
	durablePlan    contributionTombstonePlan[S]
	preimage       contributionDeletePreimage
}

type contributionDeletePreimage uint8

const (
	contributionDeleteCache contributionDeletePreimage = iota
	contributionDeleteStored
	contributionDeleteAbsentEdges
	contributionDeletePreserveTopology
	contributionDeletePendingSharedAbsences
)

func (p contributionDeletePreimage) preservesTopology() bool {
	return p == contributionDeleteAbsentEdges || p == contributionDeletePreserveTopology
}

// EdgeContributionDeleteTransaction holds both visibility gates until its
// enclosing durable WAL publication commits or aborts.
type EdgeContributionDeleteTransaction[S comparable, T any] struct {
	stage *stagedEdgeContributionDelete[S, T]
	stagedMutationLifecycle
}

func (c *GraphCache[S, T]) PrepareEdgeContributionDelete(
	keys []EdgeContributionKey[S], ts hlc.Timestamp, expiration time.Time,
) (*EdgeContributionDeleteTransaction[S, T], error) {
	return c.prepareEdgeContributionDelete(context.Background(), keys, ts, expiration, true, contributionDeleteCache, nil)
}

func (c *GraphCache[S, T]) PrepareReplicatedEdgeContributionDelete(
	keys []EdgeContributionKey[S], ts hlc.Timestamp, expiration time.Time,
) (*EdgeContributionDeleteTransaction[S, T], error) {
	return c.prepareEdgeContributionDelete(context.Background(), keys, ts, expiration, false, contributionDeleteCache, nil)
}

// PrepareStoredEdgeContributionDelete stages an exact Delete on the committed
// storage binding. Serving must exclude graph writers through publication
// and prove that no pending effect changes its required preimages.
func (c *GraphCache[S, T]) PrepareStoredEdgeContributionDelete(
	ctx context.Context, keys []EdgeContributionKey[S], ts hlc.Timestamp, expiration time.Time,
) (*EdgeContributionDeleteTransaction[S, T], error) {
	return c.prepareEdgeContributionDelete(ctx, keys, ts, expiration, true, contributionDeleteStored, nil)
}

// PrepareStoredReplicatedEdgeContributionDelete stages accepted effects under
// the same preimage contract, without reapplying the receiver's local quota.
func (c *GraphCache[S, T]) PrepareStoredReplicatedEdgeContributionDelete(
	ctx context.Context, keys []EdgeContributionKey[S], ts hlc.Timestamp, expiration time.Time,
) (*EdgeContributionDeleteTransaction[S, T], error) {
	return c.prepareEdgeContributionDelete(ctx, keys, ts, expiration, false, contributionDeleteStored, nil)
}

// TryPrepareStoredContributionDeleteOnAbsentEdges stages only C2 floors.
// The caller excludes pending Edge writers on these pairs. This stage uses
// neither their endpoint rows nor the degree or incidence of other pairs.
func (c *GraphCache[S, T]) TryPrepareStoredContributionDeleteOnAbsentEdges(
	ctx context.Context, keys []EdgeContributionKey[S], ts hlc.Timestamp, expiration time.Time, local bool,
) (*EdgeContributionDeleteTransaction[S, T], error) {
	return c.tryPrepareStoredContributionDelete(ctx, keys, ts, expiration, local, contributionDeleteAbsentEdges)
}

// TryPrepareStoredContributionDeletePreservingTopology admits only absent
// pairs or settled unprojected buckets that retain a physical Source.
// The caller proves that no pending publication owns any of these pairs.
func (c *GraphCache[S, T]) TryPrepareStoredContributionDeletePreservingTopology(
	ctx context.Context, keys []EdgeContributionKey[S], ts hlc.Timestamp, expiration time.Time, local bool,
) (*EdgeContributionDeleteTransaction[S, T], error) {
	return c.tryPrepareStoredContributionDelete(ctx, keys, ts, expiration, local, contributionDeletePreserveTopology)
}

func (c *GraphCache[S, T]) tryPrepareStoredContributionDelete(
	ctx context.Context, keys []EdgeContributionKey[S], ts hlc.Timestamp, expiration time.Time, local bool, preimage contributionDeletePreimage,
) (*EdgeContributionDeleteTransaction[S, T], error) {
	tx, err := c.prepareEdgeContributionDelete(ctx, keys, ts, expiration, local, preimage, nil)
	if errors.Is(err, errStoredEdgeAddNeedsOwner) {
		return nil, nil
	}
	return tx, err
}

// PrepareStoredEdgeContributionDeleteOverPending borrows the original ordinary
// Append owners under the Graph gate. A nil transaction leaves the caller's
// established path available. The transaction changes only the requested Sources
// and preserves the outstanding Append's own relay outcome. With sharedAbsences,
// non-owned pairs must be absent and owned pairs must keep their selected topology.
func (c *GraphCache[S, T]) PrepareStoredEdgeContributionDeleteOverPending(
	ctx context.Context, keys []EdgeContributionKey[S], ts hlc.Timestamp, expiration time.Time, local bool,
	owners map[EdgeKey[S]]AppliedEdgeRemovals[S], sharedAbsences bool,
) (*EdgeContributionDeleteTransaction[S, T], error) {
	if len(owners) == 0 {
		return nil, nil
	}
	preimage := contributionDeleteStored
	if sharedAbsences {
		preimage = contributionDeletePendingSharedAbsences
	}
	tx, err := c.prepareEdgeContributionDelete(ctx, keys, ts, expiration, local, preimage, owners)
	if errors.Is(err, errStoredEdgeAddNeedsOwner) || errors.Is(err, ErrStoredContributionDeletePreimage) {
		return nil, nil
	}
	return tx, err
}

func (c *GraphCache[S, T]) BeginEdgeContributionDelete(
	keys []EdgeContributionKey[S], ts hlc.Timestamp, expiration time.Time,
) (*EdgeContributionDeleteTransaction[S, T], error) {
	tx, err := c.PrepareEdgeContributionDelete(keys, ts, expiration)
	if err != nil {
		return nil, err
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			tx.Abort()
			panic(recovered)
		}
	}()
	tx.Apply()
	return tx, nil
}

func (c *GraphCache[S, T]) BeginReplicatedEdgeContributionDelete(
	keys []EdgeContributionKey[S], ts hlc.Timestamp, expiration time.Time,
) (*EdgeContributionDeleteTransaction[S, T], error) {
	tx, err := c.PrepareReplicatedEdgeContributionDelete(keys, ts, expiration)
	if err != nil {
		return nil, err
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			tx.Abort()
			panic(recovered)
		}
	}()
	tx.Apply()
	return tx, nil
}

func (c *GraphCache[S, T]) prepareEdgeContributionDelete(
	ctx context.Context, keys []EdgeContributionKey[S], ts hlc.Timestamp, expiration time.Time, strict bool, preimage contributionDeletePreimage,
	owners map[EdgeKey[S]]AppliedEdgeRemovals[S],
) (*EdgeContributionDeleteTransaction[S, T], error) {
	if c.publicationGate == nil || c.dict == nil {
		return nil, errors.New("graphcache: staged contribution Delete requires a publication gate and dictionary")
	}
	if err := validateEdgeContributionKeys(keys, ts, expiration); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.publicationGate.Lock()
	owned := true
	defer func() {
		if owned {
			c.publicationGate.Unlock()
			c.mu.Unlock()
		}
	}()
	now := c.applicationTime()
	base := &stagedEdgeDelete[S, T]{
		cache: c, outcomes: make(DeleteOutcomes, len(keys)), ts: ts, expireAt: expiration,
	}
	stage := &stagedEdgeContributionDelete[S, T]{
		base: base, now: now, preimage: preimage,
		accepted: make([]IndexedEdgeContributionDelete[S], 0, len(keys)),
	}
	stored := preimage != contributionDeleteCache
	var err error
	if len(owners) != 0 {
		err = stage.planPendingStoredLocked(ctx, keys, owners)
	} else if stored {
		err = stage.planStoredLocked(ctx, keys)
	} else {
		if c.storage != nil {
			edges := make([]EdgeKey[S], 0, len(keys))
			for _, key := range keys {
				edges = append(edges, EdgeKey[S]{Tail: key.Tail, Head: key.Head})
			}
			err = base.prepareFallbackCausalEditsLocked(ctx, edges)
		}
		if err == nil {
			err = stage.planCacheLocked(keys)
		}
	}
	if err != nil {
		return nil, err
	}
	accepted := make([]EdgeContributionKey[S], 0, len(stage.accepted))
	for _, entry := range stage.accepted {
		accepted = append(accepted, entry.Key)
	}
	if strict && ts != (hlc.Timestamp{}) && now.Before(expiration) {
		if err := c.checkEdgeContributionCausalCapacityLocked(accepted); err != nil {
			return nil, err
		}
	}
	stage.durablePlan, err = c.planDurableContributionTombstonesLocked(ctx, accepted, ts, expiration, now)
	if err != nil {
		return nil, err
	}
	stage.durableBefore = c.durableContributionTombstones
	if err := base.captureBucketUndoLocked(); err != nil {
		return nil, err
	}
	if stored && !c.durableContributionTombstones.active {
		stage.original = make(map[EdgeContributionKey[S]]stagedValue[tombstoneEntry], len(stage.accepted))
		for _, entry := range stage.accepted {
			value, set := c.edgeContributionTombstoneLocked(entry.Key)
			stage.original[entry.Key] = stagedValue[tombstoneEntry]{value: value, set: set}
		}
	}
	stage.tombstones.capture(&c.edgeContributionTombstones)
	stage.tombstoneBytes = c.edgeContributionTombstoneBytes
	owned = false
	return &EdgeContributionDeleteTransaction[S, T]{stage: stage}, nil
}

func (s *stagedEdgeContributionDelete[S, T]) planCacheLocked(keys []EdgeContributionKey[S]) error {
	c := s.base.cache
	plans := make(map[EdgeKey[S]]*stagedEdgeDeletePlan[S])
	for index, key := range keys {
		if !c.edgeContributionDeleteAllowedLockedAt(key, s.base.ts, s.now) {
			continue
		}
		s.base.outcomes[index].Accepted = true
		s.accepted = append(s.accepted, IndexedEdgeContributionDelete[S]{Index: index, Key: key})
		pair := EdgeKey[S]{Tail: key.Tail, Head: key.Head}
		plan := plans[pair]
		if plan == nil {
			var err error
			plan, err = s.base.planBucketLocked(pair, nil)
			if err != nil {
				return err
			}
			plan.after, err = c.cloneWeightForStaging(plan.before, pair, s.now)
			if err != nil {
				return err
			}
			plans[pair] = plan
			s.base.plans = append(s.base.plans, plan)
		}
		if plan.after != nil {
			removed, empty := plan.after.removeContributionAt(key.ContribID, s.now, nil)
			s.base.outcomes[index].Existed = removed
			if empty {
				plan.after = nil
			}
		}
	}
	return c.StorageError()
}

func (s *stagedEdgeDelete[S, T]) planBucketLocked(pair EdgeKey[S], committed *edgeCausalPreimage) (*stagedEdgeDeletePlan[S], error) {
	c := s.cache
	plan := &stagedEdgeDeletePlan[S]{key: pair, before: c.edges.bucket(pair.Tail, pair.Head)}
	if committed != nil {
		plan.causalBefore = *committed
	} else if before, settled := s.fallback.settledPreimage(pair); settled {
		plan.causalBefore = before
	} else {
		var header graphstore.Edge
		if plan.before != nil {
			header = edgeBucketHeader(plan.before)
		}
		plan.causalBefore = c.appliedEdgeCausalPreimageLocked(pair, header, plan.before != nil)
	}
	if plan.before == nil {
		return plan, nil
	}
	var found bool
	plan.tailID, plan.headID, found = c.edges.lookupIDs(pair.Tail, pair.Head)
	if !found {
		return nil, errors.New("graphcache: staged contribution Delete dictionary drift")
	}
	if c.headByTail != nil {
		if c.headByTail[plan.tailID] == nil {
			return nil, errors.New("graphcache: staged contribution Delete head index missing")
		}
		if id, ok := c.headByTail[plan.tailID].byKey[c.prefixKeys.encode(pair.Head)]; !ok || id != plan.headID {
			return nil, errors.New("graphcache: staged contribution Delete head projection drift")
		}
	}
	return plan, nil
}

func (tx *EdgeContributionDeleteTransaction[S, T]) Result() DeleteOutcomes {
	return append(DeleteOutcomes{}, tx.stage.base.outcomes...)
}

func (s *stagedEdgeContributionDelete[S, T]) applyLocked() {
	base := s.base
	if base.applied {
		panic("graphcache: staged contribution Delete applied twice")
	}
	base.applied = true
	complete := false
	defer func() {
		if !complete {
			s.rollbackLocked()
		}
	}()
	c := base.cache
	if c.durableContributionTombstones.active {
		for _, change := range s.durablePlan.changes {
			s.tombstones.upsert(&c.edgeContributionTombstones, change.key, change.after.expiration, change.after.ts)
			if change.before.ts == (hlc.Timestamp{}) {
				c.accountNewContributionFloorLocked(change.key)
			}
		}
		if len(s.durablePlan.changes) != 0 {
			c.durableContributionTombstones.oldest = s.durablePlan.oldest
		}
	} else {
		for _, entry := range s.accepted {
			key := entry.Key
			if base.ts == (hlc.Timestamp{}) || !s.now.Before(base.expireAt) {
				continue
			}
			old, _ := c.edgeContributionTombstoneLocked(key)
			retained, ok := old.replace(base.ts, base.expireAt)
			if ok && s.tombstones.upsert(&c.edgeContributionTombstones, key, retained.expiration, retained.ts) {
				c.recordNewEdgeContributionTombstoneLocked(key)
			}
		}
	}
	if s.point != nil {
		s.point.retainEdgeFloorDependenciesLocked()
		for key, terminal := range s.point.settled {
			if !terminal {
				continue
			}
			before := s.point.edgeBefore[key]
			c.storage.unprojectedEdgeCount--
			s.pendingUndo = append(s.pendingUndo, func() {
				c.storage.unprojectedEdgeCount++
				c.storage.clearContributionEdgeRetirementLocked(key)
			})
			c.storage.installContributionEdgeRetirementLocked(key, before, before.retireBucket().after, s.now)
		}
		for key, fold := range s.pendingFolds {
			if fold.terminal != nil {
				// A previous, acknowledged C2 can have rebased this
				// Append onto selected absence. Restore its exact pending
				// incidence on abort together with the original Append.
				before := c.storage.pendingExistingEdgeAppends[key]
				topology := c.storage.pendingEdgeTopology.edits[key]
				s.pendingUndo = append(s.pendingUndo, func() {
					c.storage.pendingExistingEdgeAppends[key] = before
					c.storage.clearContributionEdgeRetirementLocked(key)
					if topology.owner != nil {
						c.storage.pendingEdgeTopology.retain(key, topology)
					}
				})
				c.retainTerminalContributionFoldLocked(key, fold.terminal, s.point, s.now)
				continue
			}
			s.pendingUndo = append(s.pendingUndo, fold.undo())
			fold.apply()
		}
	}
	base.applyStoredOccupancyLocked()
	for _, plan := range base.plans {
		after := plan.causalBefore.withBucket(plan.after)
		base.applyBucketLocked(plan)
		if base.stored != nil && base.stored.edits[plan.key].unprojected {
			// A physically retained Source can own an entirely unprojected header.
			after = base.stored.edits[plan.key].causal.after
		} else if plan.before != nil && plan.after == nil || s.point != nil && s.point.settled[plan.key] {
			after = plan.causalBefore.retireBucket().after
		}
		base.stageEdgeFloorProjectionLocked(plan, after)
	}
	complete = true
}

func (s *stagedEdgeContributionDelete[S, T]) rollbackLocked() {
	if !s.base.applied {
		return
	}
	c := s.base.cache
	for _, undo := range s.pendingUndo {
		undo()
	}
	s.point.releaseEdgeFloorDependenciesLocked()
	s.tombstones.restore(&c.edgeContributionTombstones)
	c.edgeContributionTombstoneBytes = s.tombstoneBytes
	c.durableContributionTombstones = s.durableBefore
	c.contributionTombstonesPresent.Store(c.contributionTombstoneCountLocked() > 0)
	s.base.rollbackLocked()
}

func (tx *EdgeContributionDeleteTransaction[S, T]) Apply() {
	if tx == nil || tx.closed || tx.stage.base.applied {
		panic("graphcache: staged contribution Delete applied in invalid state")
	}
	tx.stage.applyLocked()
}

func (tx *EdgeContributionDeleteTransaction[S, T]) Commit() {
	if tx == nil || tx.closed || !tx.stage.base.applied {
		panic("graphcache: staged contribution Delete committed after close")
	}
	defer tx.stage.releaseEdit()
	tx.stagedMutationLifecycle.commit(tx.stage.base.cache.releaseStagedEdges)
}

func (tx *EdgeContributionDeleteTransaction[S, T]) Abort() {
	if tx == nil || tx.closed {
		return
	}
	defer tx.stage.releaseEdit()
	tx.stagedMutationLifecycle.abort(tx.stage.rollbackLocked, tx.stage.base.cache.releaseStagedEdges)
}

func (s *stagedEdgeContributionDelete[S, T]) releaseEdit() {
	s.base.releaseEdit()
	s.stored = nil
	s.point = nil
	s.pendingFolds = nil
	s.pendingUndo = nil
	s.accepted = nil
	s.original = nil
	s.durablePlan = contributionTombstonePlan[S]{}
	s.tombstones = stagedIndexedDeadlineUndo[EdgeContributionKey[S], hlc.Timestamp]{}
}
