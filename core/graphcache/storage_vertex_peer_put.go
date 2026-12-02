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

// TryApplyOwnedPeerVertexPuts uses one committed cut for both admission and
// the original WAL's postimages. The serving publisher excludes earlier
// pending owners touching these keys. Nil outcomes decline before apply.
func (c *GraphCache[S, T]) TryApplyOwnedPeerVertexPuts(
	ctx context.Context, items []VertexItem[S, T], stamp hlc.Timestamp, equal func(T, T) bool,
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
	if err := c.StorageError(); err != nil {
		return nil, nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}
	view, err := c.storage.read()
	if err != nil {
		return nil, nil, nil, c.onlineStorageError(ctx, err)
	}
	plan, err := c.planOwnedPeerVertexPutsLocked(ctx, view, items, stamp, equal)
	if closeErr := view.Close(); closeErr != nil {
		return nil, nil, nil, c.storage.fence(errors.Join(err, closeErr))
	}
	if err != nil {
		if errors.Is(err, ErrStoredVertexAbsencePending) {
			return nil, nil, nil, err
		}
		return nil, nil, nil, c.onlineStorageError(ctx, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}
	if plan.stage == nil {
		return plan.outcomes, nil, nil, nil
	}
	if plan.repair.absence != nil {
		if err := plan.repair.absence.registerLocked(); err != nil {
			return nil, nil, nil, err
		}
		plan.stage.absence = plan.repair.absence
	}
	plan.stage.applyPutLocked(items, plan.accepted, plan.outcomes, stamp, plan.before)
	for _, i := range plan.final {
		key := items[i].Key
		if plan.outcomes[i] == PutOutcomeAppliedAndLive && plan.before[key].barrier.HLC == (hlc.Timestamp{}) {
			// A preceding slot's D3 was canceled by this final live slot.
			c.releaseVertexBarrierEditLocked(key, hlc.Timestamp{})
		}
	}
	return plan.outcomes, plan.final, plan.repair, nil
}

func (c *GraphCache[S, T]) planOwnedPeerVertexPutsLocked(
	ctx context.Context, view *graphstore.ReadView, items []VertexItem[S, T], stamp hlc.Timestamp, equal func(T, T) bool,
) (plan peerVertexPutPlan[S, T], err error) {
	before, err := c.exactPeerVertexPreimagesLocked(ctx, view, vertexItemKeys(items))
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
		if !terminal && !before.hasFloors() && (!before.present || before.meta.HLC.Less(stamp)) {
			continue // Ordinary live replacement uses its stamp-ordered writer.
		}
		physical, err := c.storage.physicalVertexRowFromMetadata(view, item.Key, before)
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
