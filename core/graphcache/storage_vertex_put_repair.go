package graphcache

import (
	"context"
	"errors"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
)

// StoredVertexPutRepair certifies staged postimages owned by the original Put.
// Live keys need exact custody for floor clears or equal-HLC replacements.
type StoredVertexPutRepair[S comparable, T any] struct {
	lineage          uint64
	absence          *StoredVertexAbsence[S, T]
	cache            *GraphCache[S, T]
	storage          *storageResidency[S, T]
	stamp            hlc.Timestamp
	liveReplacements map[S]storedVertexLiveReplacement[T]
	equalLive        func(T, T) bool
}

// Lineage identifies the committed graph used to classify the owned Put.
func (o *StoredVertexPutRepair[S, T]) Lineage() uint64 { return o.lineage }

// Absence returns the final D3 keys owned by this Put, when any.
func (o *StoredVertexPutRepair[S, T]) Absence() *StoredVertexAbsence[S, T] {
	return o.absence
}

// HoldsLivePreimage reports whether a live postimage requires the exact
// predecessor until its owner selects the WAL.
func (o *StoredVertexPutRepair[S, T]) HoldsLivePreimage(key S) bool {
	if o == nil {
		return false
	}
	_, held := o.liveReplacements[key]
	return held
}

// OwnRejectedPutEffects transfers the final applied effects of an accepted
// Put with D3 effects to the original WAL after a definite rejection. Effects
// are the final accepted postimages in first-key order. A non-nil result
// certifies the scope. It holds an absence owner only for final D3 keys.
// The caller owns the serving publication gate and stage locks until Commit.
func (tx *VertexPutTransaction[S, T]) OwnRejectedPutEffects(ctx context.Context, effects []VertexItem[S, T], stamp hlc.Timestamp, equal func(T, T) bool) (*StoredVertexPutRepair[S, T], error) {
	if tx == nil || tx.closed || tx.terminal == nil || len(tx.stage.keys) != len(effects) ||
		tx.terminal.floor.HLC != stamp || !tx.terminal.floor.Expiration.IsZero() {
		return nil, nil
	}
	stage := tx.stage
	var terminal, liveReplacements []int
	for i, effect := range effects {
		if stage.keys[i] != effect.Key || stage.ownsVertexRemoval(effect.Key) != effect.CausalBarrier {
			return nil, nil
		}
		if effect.CausalBarrier {
			terminal = append(terminal, i)
			continue
		}
		if equal == nil || !stage.cache.matchesStoredLiveVertexPutLocked(effect.Key, stamp, effect.Expiration, func(value T) bool {
			return equal(effect.Value, value)
		}) {
			return nil, nil
		}
		if before := tx.terminal.before[i]; before.hasFloors() || before.connected != nil || before.receiptHeader != nil {
			if !stage.cache.matchesAppliedVertexFloorsLocked(effect.Key, before, storedVertexFloors{}) {
				return nil, nil
			}
			liveReplacements = append(liveReplacements, i)
		}
	}
	repair, err := stage.ownRejectedVertexEffects(ctx, tx.terminal, terminal, liveReplacements)
	if err != nil || repair == nil {
		return nil, err
	}
	for i, effect := range effects {
		if !effect.CausalBarrier {
			if floor, holds := repair.liveReplacements[effect.Key]; holds {
				floor.value, floor.expiration = effect.Value, effect.Expiration
				repair.liveReplacements[effect.Key] = floor
			}
			if tx.terminal.before[i].barrier.HLC == (hlc.Timestamp{}) {
				// A final live slot may have canceled an earlier slot's
				// D3. Release that edit only if committed D3 was absent.
				stage.cache.releaseVertexBarrierEditLocked(effect.Key, hlc.Timestamp{})
			}
			// The original WAL holds the detached value used by repair.
			stage.cache.vertices.PutWithExpiration(effect.Key, effect.Value, effect.Expiration)
		}
	}
	if len(repair.liveReplacements) != 0 {
		repair.equalLive = equal
	}
	return repair, nil
}

type storedVertexLiveReplacement[T any] struct {
	before     storedVertexPhysicalRow
	value      T
	expiration time.Time
}

// StoreLiveReplacement writes one exact live replacement and any preceding
// floor removals from the immutable WAL inputs. The caller holds the serving
// publication gate through selection and acknowledgement.
func (o *StoredVertexPutRepair[S, T]) StoreLiveReplacement(
	ctx context.Context, view *graphstore.ReadView, rows *graphstore.Rows[S, T], batch graphstore.Writer,
	key S,
) (bool, error) {
	if o == nil {
		return false, nil
	}
	post, owned := o.liveReplacements[key]
	if !owned {
		return false, nil
	}
	if err := ctx.Err(); err != nil {
		return true, err
	}
	c := o.cache
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.storage != o.storage || !o.matchesLiveReplacementCut(view) {
		return true, graphstore.ErrGenerationChanged
	}
	if err := c.StorageError(); err != nil {
		return true, err
	}
	if !o.matchesLiveReplacementLocked(key, post) {
		return true, ErrStoredVertexPutPreimage
	}
	physical, err := o.storage.checkedVertexRow(ctx, view, key)
	if err != nil {
		return true, err
	}
	if physical != post.before {
		return true, graphstore.ErrInvalidRow
	}
	if err := rows.PutVertex(batch, view.Generation, key, graphstore.Vertex[T]{Value: post.value, Expiration: post.expiration, HLC: o.stamp}); err != nil {
		return true, err
	}
	floor := graphstore.FloorKey[S]{Kind: graphstore.VertexBarrier, Key: key}
	if err := storeOwnedVertexFloor(rows, batch, view.Generation, floor, post.before.preimage.barrier, graphstore.Floor{}); err != nil {
		return true, err
	}
	floor.Kind = graphstore.VertexTombstone
	return true, storeOwnedVertexFloor(rows, batch, view.Generation, floor, post.before.preimage.tombstone, graphstore.Floor{})
}

// StorageLiveReplacementPublished releases the applied state only after the
// store selects the original live payload and both floors are absent.
// The caller still owns the serving publication gate.
func (o *StoredVertexPutRepair[S, T]) StorageLiveReplacementPublished(key S) bool {
	if o == nil {
		return false
	}
	post, owned := o.liveReplacements[key]
	if !owned {
		return false
	}
	c := o.cache
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.storage != o.storage || !o.matchesLiveReplacementLocked(key, post) {
		_ = o.storage.fence(ErrStoredVertexPutPreimage)
		return true
	}
	view, err := o.storage.read()
	if err != nil {
		_ = o.storage.fence(err)
		return true
	}
	if err := o.checkLiveReplacementSelected(view, key, post); err != nil {
		_ = o.storage.fence(errors.Join(err, view.Close()))
		return true
	}
	c.releaseVertexBarrierEditLocked(key, hlc.Timestamp{})
	c.releaseVertexTombstoneEditLocked(key, graphstore.Floor{})
	c.releasePublishedVerticesOnCutLocked([]S{key}, view)
	if err := view.Close(); err != nil {
		_ = o.storage.fence(err)
	}
	return true
}

func (o *StoredVertexPutRepair[S, T]) matchesLiveReplacementCut(view *graphstore.ReadView) bool {
	return view != nil && view.Database() == o.storage.db && view.Lineage() == o.lineage
}

func (o *StoredVertexPutRepair[S, T]) matchesLiveReplacementLocked(key S, post storedVertexLiveReplacement[T]) bool {
	return o.cache.pendingVertexAbsenceLocked(key) == nil &&
		o.cache.matchesStoredLiveVertexPutLocked(key, o.stamp, post.expiration, func(value T) bool {
			return o.equalLive(post.value, value)
		}) && o.cache.matchesAppliedVertexFloorsLocked(key, post.before.preimage, storedVertexFloors{})
}

func (o *StoredVertexPutRepair[S, T]) checkLiveReplacementSelected(view *graphstore.ReadView, key S, post storedVertexLiveReplacement[T]) error {
	if !o.matchesLiveReplacementCut(view) {
		return graphstore.ErrGenerationChanged
	}
	vertex, present, err := o.storage.rows.GetVertex(view.Snapshot, view.Generation, key)
	if err != nil {
		return err
	}
	if !present || vertex.HLC != o.stamp || !vertex.Expiration.Equal(post.expiration) || !o.equalLive(post.value, vertex.Value) {
		return graphstore.ErrInvalidRow
	}
	floors, err := o.storage.readVertexFloors(view.Snapshot, view.Generation, key, storedVertexBefore{})
	if err == nil && floors.hasFloors() {
		err = graphstore.ErrInvalidRow
	}
	return err
}
