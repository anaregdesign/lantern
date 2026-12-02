package graphcache

import (
	"context"
	"crypto/sha256"
	"errors"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

// StoredVertexAbsence owns an applied terminal Vertex effect until its WAL
// selects. Only that effect can write the removal and clear the absence.
type StoredVertexAbsence[S comparable, T any] struct {
	cache    *GraphCache[S, T]
	storage  *storageResidency[S, T]
	lineage  uint64
	before   map[S]storedVertexAbsenceRow
	terminal tombstoneEntry // A zero deadline denotes a permanent D3 barrier.
}

type storedVertexAbsenceRow struct {
	preimage storedVertexBefore
	payload  [sha256.Size]byte
}

type storedVertexTerminalPreimage[S comparable] struct {
	key    S
	cut    storedVertexCut
	before storedVertexBefore
	floor  graphstore.Floor
}

func (c *GraphCache[S, T]) supportsStagedVertexTerminalLocked() bool {
	return c.storage != nil && c.storage.expectedGeneration == 0 && !c.storage.recoveryExpired &&
		c.searchIndex == nil && c.storage.readsSettledVertexBarriers() && c.readsSettledVertexTombstones()
}

func (s *stagedVertexMutation[S, T]) storedTerminalPreimage(key S, cut storedVertexCut, before storedVertexBefore, floor graphstore.Floor) *storedVertexTerminalPreimage[S] {
	slot := s.slots[key]
	if !before.present || !slot.present || !slot.cold || !slot.expiration.Equal(before.meta.Expiration) ||
		before.hasFloors() || !before.meta.HLC.Less(floor.HLC) || floor.HLC == (hlc.Timestamp{}) {
		return nil
	}
	return &storedVertexTerminalPreimage[S]{key: key, cut: cut, before: before, floor: floor}
}

// OwnRejectedBarrier transfers an already-applied singleton expired Put to its
// WAL owner after an admitted, definitely rejected append. The caller owns
// the serving publication gate and this stage's locks until it commits.
func (tx *VertexPutTransaction[S, T]) OwnRejectedBarrier(ctx context.Context, key S, stamp hlc.Timestamp) (*StoredVertexAbsence[S, T], error) {
	if tx == nil || tx.closed || tx.terminal == nil || tx.terminal.key != key ||
		tx.terminal.floor.HLC != stamp || !tx.terminal.floor.Expiration.IsZero() ||
		tx.stage.cache.vertexBarrierEdits[key] != stamp {
		return nil, nil
	}
	return tx.stage.ownRejectedVertexTerminal(ctx, tx.terminal)
}

// OwnRejectedTombstone transfers an already-applied singleton Delete to its
// WAL owner after an admitted, definitely rejected append. The caller owns
// the serving publication gate and this stage's locks until it commits.
func (tx *VertexDeleteTransaction[S, T]) OwnRejectedTombstone(ctx context.Context, key S, floor graphstore.Floor) (*StoredVertexAbsence[S, T], error) {
	if tx == nil || tx.closed || tx.terminal == nil || tx.terminal.key != key ||
		tx.terminal.floor.HLC != floor.HLC || !tx.terminal.floor.Expiration.Equal(floor.Expiration) ||
		!tx.stage.cache.vertexTombstoneEdits[key].matchesFloor(floor) {
		return nil, nil
	}
	return tx.stage.ownRejectedVertexTerminal(ctx, tx.terminal)
}

func (s *stagedVertexMutation[S, T]) ownRejectedVertexTerminal(ctx context.Context, candidate *storedVertexTerminalPreimage[S]) (*StoredVertexAbsence[S, T], error) {
	c, key := s.cache, candidate.key
	if !s.applied || !s.ownsVertexRemoval(key) || c.pendingVertexAbsenceLocked() != nil {
		return nil, nil
	}
	if _, _, present, _ := c.vertices.PeekResident(key); present {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	view, err := c.storage.read()
	if err != nil {
		return nil, c.onlineStorageError(ctx, err)
	}
	if vertexCutOf(view) != candidate.cut {
		if err := view.Close(); err != nil {
			return nil, c.onlineStorageError(ctx, err)
		}
		return nil, nil
	}
	owner := &StoredVertexAbsence[S, T]{
		cache: c, storage: c.storage, lineage: view.Lineage(),
		terminal: tombstoneEntry{ts: candidate.floor.HLC, expiration: candidate.floor.Expiration},
	}
	row, err := owner.physicalRowFromMetadata(view, key, candidate.before)
	if err = errors.Join(err, view.Close()); err != nil {
		return nil, c.onlineStorageError(ctx, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	owner.before = map[S]storedVertexAbsenceRow{key: row}
	c.storage.vertexAbsence = owner
	s.absence = owner
	return owner, nil
}

var ErrStoredVertexAbsencePending = errors.New("graphcache: Vertex absence awaits its original WAL owner")

func (c *GraphCache[S, T]) pendingVertexAbsenceLocked() *StoredVertexAbsence[S, T] {
	if c.storage == nil {
		return nil
	}
	return c.storage.vertexAbsence
}

func (o *StoredVertexAbsence[S, T]) owns(key S) bool {
	if o == nil {
		return false
	}
	_, found := o.before[key]
	return found
}

func (o *StoredVertexAbsence[S, T]) afterBarrier() graphstore.Floor {
	if o.terminal.expiration.IsZero() {
		return o.terminal.floor()
	}
	return graphstore.Floor{}
}

func (o *StoredVertexAbsence[S, T]) afterTombstone(key S) graphstore.Floor {
	if !o.terminal.expiration.IsZero() {
		return o.terminal.floor()
	}
	return o.before[key].preimage.tombstone
}

// CheckTerminalPreimage proves the singleton owner and its primary presence
// on the borrowed WAL cut before the caller writes its D3 or D4 postimage.
func (o *StoredVertexAbsence[S, T]) CheckTerminalPreimage(ctx context.Context, view *graphstore.ReadView, key S, floor graphstore.Floor) (bool, error) {
	o.cache.mu.RLock()
	defer o.cache.mu.RUnlock()
	before, owned := o.before[key]
	if o.cache.pendingVertexAbsenceLocked() != o || len(o.before) != 1 || !owned ||
		o.terminal.ts == (hlc.Timestamp{}) || !o.terminal.matchesFloor(floor) {
		return false, ErrStoredVertexAbsencePending
	}
	if floor.Expiration.IsZero() {
		if o.cache.vertexBarrierEdits[key] != floor.HLC {
			return false, ErrStoredVertexAbsencePending
		}
	} else if !o.cache.vertexTombstoneEdits[key].matchesFloor(floor) {
		return false, ErrStoredVertexAbsencePending
	}
	if _, _, present, _ := o.cache.vertices.PeekResident(key); present {
		return false, ErrStoredVertexAbsencePending
	}
	return before.preimage.present, o.checkPinned(ctx, view)
}

func (c *GraphCache[S, T]) prepareStoredVertexAbsenceLocked(ctx context.Context, keys []S, before map[S]storedVertexBefore) (_ *StoredVertexAbsence[S, T], err error) {
	if c.storage == nil {
		return nil, errors.New("graphcache: floor-free staging requires bound storage")
	}
	if c.storage.vertexAbsence != nil {
		return nil, ErrStoredVertexAbsencePending
	}
	view, err := c.storage.read()
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, view.Close()) }()
	return c.prepareStoredVertexAbsenceOnCutLocked(ctx, view, keys, func(key S, physical storedVertexBefore) bool {
		return physical == before[key]
	})
}

func (c *GraphCache[S, T]) prepareStoredVertexAbsenceOnCutLocked(ctx context.Context, view *graphstore.ReadView, keys []S, matches func(S, storedVertexBefore) bool) (*StoredVertexAbsence[S, T], error) {
	if c.storage.vertexAbsence != nil {
		return nil, ErrStoredVertexAbsencePending
	}
	owner := &StoredVertexAbsence[S, T]{
		cache: c, storage: c.storage, lineage: view.Lineage(),
		before: make(map[S]storedVertexAbsenceRow, len(keys)),
	}
	for _, key := range keys {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if owner.owns(key) {
			continue
		}
		physical, err := owner.physicalRow(view, key)
		if err != nil {
			return nil, err
		}
		_, expiry, present, cold := c.vertices.PeekResident(key)
		if !matches(key, physical.preimage) ||
			present != physical.preimage.present || present && (!cold || !expiry.Equal(physical.preimage.meta.Expiration)) {
			return nil, graphstore.ErrInvalidRow
		}
		owner.before[key] = physical
	}
	return owner, ctx.Err()
}

func (o *StoredVertexAbsence[S, T]) physicalRow(view *graphstore.ReadView, key S) (storedVertexAbsenceRow, error) {
	before, err := o.storage.readStoredVertexBefore(view.Snapshot, view.Generation, key)
	if err != nil {
		return storedVertexAbsenceRow{}, err
	}
	return o.physicalRowFromMetadata(view, key, before)
}

func (o *StoredVertexAbsence[S, T]) physicalRowFromMetadata(view *graphstore.ReadView, key S, before storedVertexBefore) (storedVertexAbsenceRow, error) {
	vertex, found, err := o.storage.rows.GetVertexBytes(view.Snapshot, view.Generation, key)
	if err != nil {
		return storedVertexAbsenceRow{}, err
	}
	if found != before.present || found && (vertex.HLC != before.meta.HLC || !vertex.Expiration.Equal(before.meta.Expiration)) {
		return storedVertexAbsenceRow{}, graphstore.ErrInvalidRow
	}
	return storedVertexAbsenceRow{preimage: before, payload: sha256.Sum256(vertex.Value)}, nil
}

func (o *StoredVertexAbsence[S, T]) checkPinned(ctx context.Context, view *graphstore.ReadView) error {
	if view == nil || view.Database() != o.storage.db || view.Lineage() != o.lineage {
		return graphstore.ErrGenerationChanged
	}
	for key, expected := range o.before {
		if err := ctx.Err(); err != nil {
			return err
		}
		physical, err := o.physicalRow(view, key)
		if err != nil {
			return err
		}
		if physical != expected {
			return graphstore.ErrInvalidRow
		}
	}
	return nil
}

func (o *StoredVertexAbsence[S, T]) matchesScope(keys StorageKeys[S]) bool {
	if len(keys.Edges) != 0 || len(keys.Contributions) != 0 {
		return false
	}
	seen := make(map[S]struct{}, len(o.before))
	for _, key := range keys.Vertices {
		if !o.owns(key) {
			return false
		}
		seen[key] = struct{}{}
	}
	return len(seen) == len(o.before)
}

// StoreRows repairs only the original Delete, after the reversible stage closed.
func (o *StoredVertexAbsence[S, T]) StoreRows(ctx context.Context, rows *graphstore.Rows[S, T], snap *tarp.Snapshot, batch graphstore.Writer, generation uint64, keys StorageKeys[S]) error {
	o.cache.mu.RLock()
	defer o.cache.mu.RUnlock()
	return o.storeRowsLocked(ctx, rows, snap, batch, generation, keys)
}

func (o *StoredVertexAbsence[S, T]) storeRowsLocked(ctx context.Context, rows *graphstore.Rows[S, T], snap *tarp.Snapshot, batch graphstore.Writer, generation uint64, keys StorageKeys[S]) error {
	if o.cache.pendingVertexAbsenceLocked() != o || !o.matchesScope(keys) || o.terminal.ts != (hlc.Timestamp{}) {
		return ErrStoredVertexAbsencePending
	}
	return o.storage.withBorrowedRows(snap, generation, func(view *graphstore.ReadView) error {
		if err := o.checkPinned(ctx, view); err != nil {
			return err
		}
		for key, row := range o.before {
			if _, _, present, _ := o.cache.vertices.PeekResident(key); present {
				return ErrStoredVertexAbsencePending
			}
			if row.preimage.present {
				if err := rows.DeleteVertex(batch, generation, key); err != nil {
					return err
				}
			}
			if row.preimage.barrier.HLC != (hlc.Timestamp{}) {
				if err := rows.DeleteFloor(batch, generation, graphstore.FloorKey[S]{Kind: graphstore.VertexBarrier, Key: key}); err != nil {
					return err
				}
			}
		}
		return ctx.Err()
	})
}

// StorageVerticesPublished acknowledges only this owner after the WAL selects.
func (o *StoredVertexAbsence[S, T]) StorageVerticesPublished(keys StorageKeys[S]) {
	o.cache.mu.Lock()
	defer o.cache.mu.Unlock()
	o.acknowledgeLocked(keys)
}

func (o *StoredVertexAbsence[S, T]) acknowledgeLocked(keys StorageKeys[S]) {
	if o.cache.pendingVertexAbsenceLocked() != o || !o.matchesScope(keys) {
		return
	}
	view, err := o.storage.read()
	if err != nil {
		_ = o.storage.fence(err)
		return
	}
	if view.Lineage() != o.lineage {
		_ = o.storage.fence(errors.Join(graphstore.ErrGenerationChanged, view.Close()))
		return
	}
	for key := range o.before {
		after, err := o.physicalRow(view, key)
		barrier, tombstone := o.afterBarrier(), o.afterTombstone(key)
		if err == nil && (after.preimage.present || after.preimage.barrier != barrier ||
			after.preimage.tombstone.HLC != tombstone.HLC || !after.preimage.tombstone.Expiration.Equal(tombstone.Expiration)) {
			err = graphstore.ErrInvalidRow
		}
		if err != nil {
			_ = o.storage.fence(errors.Join(err, view.Close()))
			return
		}
	}
	if err := view.Close(); err != nil {
		_ = o.storage.fence(err)
		return
	}
	for key := range o.before {
		o.cache.releaseVertexBarrierEditLocked(key, o.afterBarrier().HLC)
		if !o.terminal.expiration.IsZero() {
			o.cache.releaseVertexTombstoneEditLocked(key, o.terminal.floor())
		}
	}
	o.storage.vertexAbsence = nil
}
