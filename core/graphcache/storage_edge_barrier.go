package graphcache

import (
	"context"
	"errors"
	"fmt"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
)

func (c *GraphCache[S, T]) edgeBarrierForCausalStateLocked(key EdgeKey[S]) (hlc.Timestamp, bool) {
	store := c.storage
	if store == nil || !store.readsSettledEdgeBarrierPoints {
		return c.edgeCausalBarriers[key], true
	}
	var stamp hlc.Timestamp
	ctx := context.Background()
	err := store.db.WithReadView(func(view *graphstore.ReadView) error {
		var err error
		stamp, err = c.appliedEdgeBarrierFromCutLocked(ctx, view, key)
		return err
	})
	if err != nil {
		if !errors.Is(err, graphstore.ErrGenerationChanged) && !errors.Is(err, errStoredEdgeAddNeedsOwner) {
			_ = store.fence(err)
		}
		return hlc.Timestamp{}, false
	}
	return stamp, true
}

// The caller owns the graph lock and the borrowed pin. Read D3 only from the
// acknowledged physical cut and apply at most this key's original WAL edit.
// An unpublished physical cut can differ while its WAL awaits acknowledgement.
func (c *GraphCache[S, T]) appliedEdgeBarrierFromCutLocked(ctx context.Context, view *graphstore.ReadView, key EdgeKey[S]) (hlc.Timestamp, error) {
	if err := c.StorageError(); err != nil {
		return hlc.Timestamp{}, err
	}
	store := c.storage
	if store == nil || !store.readsSettledEdgeBarrierPoints || !c.readsCertifiedServingEdgeFloorsLocked() {
		return hlc.Timestamp{}, graphstore.ErrGenerationChanged
	}
	if err := store.checkReadView(view); err != nil {
		return hlc.Timestamp{}, err
	}
	if store.hasContributionEdgeDependencyLocked(key) {
		return hlc.Timestamp{}, errStoredEdgeAddNeedsOwner
	}
	cut := store.edgeFloors.Load()
	witness, err := view.EdgeTombstoneWitness(ctx)
	if err != nil {
		return hlc.Timestamp{}, err
	}
	if cut == nil || witness != cut.witness {
		return hlc.Timestamp{}, graphstore.ErrGenerationChanged
	}
	census, err := view.EdgeFloorCensus(ctx)
	if err != nil {
		return hlc.Timestamp{}, err
	}
	if census != cut.census {
		return hlc.Timestamp{}, fmt.Errorf("%w: Edge barrier census differs from the acknowledged cut", graphstore.ErrInvalidRow)
	}
	floor, _, err := store.rows.GetFloor(view.Snapshot, view.Generation,
		graphstore.FloorKey[S]{Kind: graphstore.EdgeBarrier, Tail: key.Tail, Head: key.Head})
	if err != nil {
		return hlc.Timestamp{}, err
	}
	if store.edgeFloors.Load() != cut {
		return hlc.Timestamp{}, graphstore.ErrGenerationChanged
	}
	if pending, found := store.pendingEdgeFloors[key]; found {
		if pending.owner == nil || pending.before.barrier != floor.HLC {
			return hlc.Timestamp{}, fmt.Errorf("%w: Edge barrier differs from its pending WAL preimage", graphstore.ErrInvalidRow)
		}
		return pending.after.barrier, nil
	}
	return floor.HLC, nil
}
