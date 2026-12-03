package graphcache

import (
	"context"
	"errors"
	"fmt"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
)

// A private recovery cut also omits resident D3 before its handoff. Raw
// compatibility writers may use their map only after explicit materialization.
func (c *GraphCache[S, T]) edgeBarrierProjectionOmittedLocked() bool {
	store := c.storage
	return store != nil && (store.omitsSettledEdgeBarriers || store.startupEdgeFloors != nil && store.startupEdgeFloors.omitBarriers)
}

// The caller either captures its own exact WAL predecessor or uses the
// existing replay scratch. A lookup alone cannot authorize a raw mutation.
func (c *GraphCache[S, T]) checkEdgeFloorProducerLocked(captures bool) error {
	if !c.edgeBarrierProjectionOmittedLocked() || c.hasEdgeFloorReplayLocked() {
		return nil
	}
	if captures && c.storage.readsSettledEdgeBarrierPoints && c.readsCertifiedServingEdgeFloorsLocked() {
		return nil
	}
	return errStoredEdgeAddNeedsOwner
}

func (c *GraphCache[S, T]) edgeBarrierForCausalStateLocked(key EdgeKey[S]) (hlc.Timestamp, bool) {
	store := c.storage
	if store == nil || !store.readsSettledEdgeBarrierPoints {
		if c.edgeBarrierProjectionOmittedLocked() {
			return hlc.Timestamp{}, false
		}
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
	cut, err := c.acknowledgedEdgeBarrierCutLocked(ctx, view)
	if err != nil {
		return hlc.Timestamp{}, err
	}
	store := c.storage
	if store.hasContributionEdgeDependencyLocked(key) {
		return hlc.Timestamp{}, errStoredEdgeAddNeedsOwner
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

func (c *GraphCache[S, T]) acknowledgedEdgeBarrierCutLocked(ctx context.Context, view *graphstore.ReadView) (*appliedEdgeFloorCut, error) {
	if err := c.StorageError(); err != nil {
		return nil, err
	}
	store := c.storage
	if store == nil || !store.readsSettledEdgeBarrierPoints || !c.readsCertifiedServingEdgeFloorsLocked() {
		return nil, graphstore.ErrGenerationChanged
	}
	if err := store.checkReadView(view); err != nil {
		return nil, err
	}
	cut := store.edgeFloors.Load()
	witness, err := view.EdgeTombstoneWitness(ctx)
	if err != nil {
		return nil, err
	}
	if cut == nil || witness != cut.witness {
		return nil, graphstore.ErrGenerationChanged
	}
	census, err := view.EdgeFloorCensus(ctx)
	if err != nil {
		return nil, err
	}
	if census != cut.census {
		return nil, fmt.Errorf("%w: Edge barrier census differs from the acknowledged cut", graphstore.ErrInvalidRow)
	}
	return cut, nil
}

// The graph lock protects both families of accepted owners. Generation export
// already contains their applied buckets, so it also needs their D3 postimages.
func (c *GraphCache[S, T]) streamStorageGenerationEdgeBarriers(ctx context.Context, source *graphstore.ReadView,
	emit func(graphstore.EdgeKey[S], hlc.Timestamp) error,
) error {
	if err := c.StorageError(); err != nil {
		return err
	}
	store := c.storage
	if !c.readsCertifiedServingEdgeFloorsLocked() || store.checkReadView(source) != nil {
		return graphstore.ErrGenerationChanged
	}
	// Generation export owns the current Graph publication cut. A changed
	// floor witness on it signals an unacknowledged durable write.
	if err := store.checkAppliedEdgeTombstoneCut(ctx, source); err != nil {
		return c.onlineStorageError(ctx, err)
	}
	cut := store.edgeFloors.Load()
	var edits map[graphstore.EdgeKey[S]]graphstore.EdgeBarrierEdit
	if len(store.pendingEdgeFloors) != 0 || len(store.contributionEdgeRetirements) != 0 {
		edits = make(map[graphstore.EdgeKey[S]]graphstore.EdgeBarrierEdit)
	}
	for key, pending := range store.pendingEdgeFloors {
		if pending.before.barrier == pending.after.barrier {
			continue
		}
		if pending.owner == nil {
			return store.fence(fmt.Errorf("%w: Edge barrier edit lacks its WAL owner", graphstore.ErrInvalidRow))
		}
		edits[graphstore.EdgeKey[S](key)] = graphstore.EdgeBarrierEdit{Before: pending.before.barrier, After: pending.after.barrier}
	}
	for key, retirement := range store.contributionEdgeRetirements {
		if retirement.before.barrier == retirement.after.barrier {
			continue
		}
		edge := graphstore.EdgeKey[S](key)
		if _, overlapping := edits[edge]; overlapping {
			return errStoredEdgeAddNeedsOwner
		}
		edits[edge] = graphstore.EdgeBarrierEdit{Before: retirement.before.barrier, After: retirement.after.barrier}
	}
	for row, err := range store.rows.VerifiedEdgeBarriers(ctx, source.Rows(), edits) {
		if err != nil {
			return c.onlineStorageError(ctx, err)
		}
		if err := emit(graphstore.EdgeKey[S]{Tail: row.Key.Tail, Head: row.Key.Head}, row.Floor.HLC); err != nil {
			return err
		}
	}
	if store.edgeFloors.Load() != cut {
		return graphstore.ErrGenerationChanged
	}
	return ctx.Err()
}
