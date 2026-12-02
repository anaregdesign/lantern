package graphcache

import (
	"context"
	"crypto/sha256"
	"errors"
	"slices"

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

type storedVertexTerminalPreimage struct {
	cut    storedVertexCut
	before []storedVertexBefore // Aligned to the stage's unique accepted keys.
	floor  graphstore.Floor
}

func (c *GraphCache[S, T]) supportsStagedVertexTerminalLocked() bool {
	return c.storage != nil && c.storage.expectedGeneration == 0 && !c.storage.recoveryExpired &&
		c.searchIndex == nil && c.storage.readsSettledVertexBarriers() && c.readsSettledVertexTombstones()
}

func (s *stagedVertexMutation[S, T]) storedTerminalPreimage(cut storedVertexCut, before map[S]storedVertexBefore, floor graphstore.Floor) *storedVertexTerminalPreimage {
	if len(s.keys) == 0 || floor.HLC == (hlc.Timestamp{}) {
		return nil
	}
	candidate := &storedVertexTerminalPreimage{cut: cut, floor: floor, before: make([]storedVertexBefore, len(s.keys))}
	for i, key := range s.keys {
		prior, slot := before[key], s.slots[key]
		if prior.present != slot.present ||
			prior.present && (!slot.cold || !slot.expiration.Equal(prior.meta.Expiration) || !prior.meta.HLC.Less(floor.HLC)) {
			return nil
		}
		candidate.before[i] = prior
	}
	return candidate
}

// OwnRejectedPutEffects transfers the final applied effects of an accepted
// Put with D3 effects to the original WAL after a definite rejection. Effects
// are the final accepted postimages in first-key order. A nonzero lineage
// certifies the scope. An absence owner is returned only for final D3 keys.
// The caller owns the serving publication gate and stage locks until Commit.
func (tx *VertexPutTransaction[S, T]) OwnRejectedPutEffects(ctx context.Context, effects []VertexItem[S, T], stamp hlc.Timestamp, equal func(T, T) bool) (uint64, *StoredVertexAbsence[S, T], error) {
	if tx == nil || tx.closed || tx.terminal == nil || len(tx.stage.keys) != len(effects) ||
		tx.terminal.floor.HLC != stamp || !tx.terminal.floor.Expiration.IsZero() {
		return 0, nil, nil
	}
	stage := tx.stage
	var terminal []int
	for i, effect := range effects {
		if stage.keys[i] != effect.Key || stage.ownsVertexRemoval(effect.Key) != effect.CausalBarrier {
			return 0, nil, nil
		}
		if effect.CausalBarrier {
			terminal = append(terminal, i)
			continue
		}
		if tx.terminal.before[i].hasFloors() || equal == nil || !stage.cache.matchesStoredLiveVertexPutLocked(effect.Key, stamp, effect.Expiration, func(value T) bool {
			return equal(effect.Value, value)
		}) {
			return 0, nil, nil
		}
	}
	lineage, owner, err := stage.ownRejectedVertexEffects(ctx, tx.terminal, terminal)
	if err != nil || lineage == 0 {
		return 0, nil, err
	}
	for _, effect := range effects {
		if !effect.CausalBarrier {
			// A final live slot may have canceled an earlier slot's D3.
			// The certified committed preimage was floor-free, so there
			// is no durable barrier to mask or remove.
			stage.cache.releaseVertexBarrierEditLocked(effect.Key, hlc.Timestamp{})
			// The original WAL holds the detached value used by repair.
			stage.cache.vertices.PutWithExpiration(effect.Key, effect.Value, effect.Expiration)
		}
	}
	return lineage, owner, nil
}

// OwnRejectedTombstones transfers the accepted applied D4 postimages of
// an admitted, definitely rejected Delete to its original WAL. Keys are the
// unique accepted wire keys, in first-appearance order. The caller owns the
// serving publication gate and this stage's locks until it commits.
func (tx *VertexDeleteTransaction[S, T]) OwnRejectedTombstones(ctx context.Context, keys []S, floor graphstore.Floor) (*StoredVertexAbsence[S, T], error) {
	if tx == nil || tx.closed || tx.terminal == nil || !slices.Equal(tx.stage.keys, keys) ||
		floor.Expiration.IsZero() || tx.terminal.floor.HLC != floor.HLC || !tx.terminal.floor.Expiration.Equal(floor.Expiration) {
		return nil, nil
	}
	terminal := make([]int, len(keys))
	for i := range keys {
		terminal[i] = i
	}
	_, owner, err := tx.stage.ownRejectedVertexEffects(ctx, tx.terminal, terminal)
	return owner, err
}

func (s *stagedVertexMutation[S, T]) ownRejectedVertexEffects(ctx context.Context, candidate *storedVertexTerminalPreimage, terminal []int) (uint64, *StoredVertexAbsence[S, T], error) {
	c := s.cache
	if !s.applied || c.hasPendingVertexAbsencesLocked() {
		return 0, nil, nil
	}
	for _, i := range terminal {
		key := s.keys[i]
		if !s.ownsVertexRemoval(key) {
			return 0, nil, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}
	view, err := c.storage.read()
	if err != nil {
		return 0, nil, c.onlineStorageError(ctx, err)
	}
	if vertexCutOf(view) != candidate.cut {
		if err := view.Close(); err != nil {
			return 0, nil, c.onlineStorageError(ctx, err)
		}
		return 0, nil, nil
	}
	lineage := view.Lineage()
	var owner *StoredVertexAbsence[S, T]
	if len(terminal) != 0 {
		owner = &StoredVertexAbsence[S, T]{
			cache: c, storage: c.storage, lineage: lineage,
			terminal: tombstoneEntry{ts: candidate.floor.HLC, expiration: candidate.floor.Expiration},
			before:   make(map[S]storedVertexAbsenceRow, len(terminal)),
		}
		for _, i := range terminal {
			key := s.keys[i]
			if err = ctx.Err(); err != nil {
				break
			}
			var row storedVertexAbsenceRow
			row, err = owner.physicalRowFromMetadata(view, key, candidate.before[i])
			if err != nil {
				break
			}
			owner.before[key] = row
		}
	}
	if err = errors.Join(err, view.Close()); err != nil {
		return 0, nil, c.onlineStorageError(ctx, err)
	}
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}
	if owner != nil {
		for key := range owner.before {
			if !owner.matchesAppliedTerminalLocked(key) {
				return 0, nil, nil
			}
		}
		if err := owner.registerLocked(); err != nil {
			return 0, nil, err
		}
		s.absence = owner
	}
	return lineage, owner, nil
}

var ErrStoredVertexAbsencePending = errors.New("graphcache: Vertex absence awaits its original WAL owner")

func (c *GraphCache[S, T]) pendingVertexAbsenceLocked(key S) *StoredVertexAbsence[S, T] {
	if c.storage == nil {
		return nil
	}
	return c.storage.vertexAbsences[key]
}

func (c *GraphCache[S, T]) hasPendingVertexAbsencesLocked() bool {
	return c.storage != nil && len(c.storage.vertexAbsences) != 0
}

// Register a request's entire footprint before making any absence visible.
// The serving queue bounds the pending operations. The index stores only
// their owned keys and is empty when all original WALs have selected.
func (o *StoredVertexAbsence[S, T]) registerLocked() error {
	if o.storage == nil || o.cache.storage != o.storage || len(o.before) == 0 {
		return ErrStoredVertexAbsencePending
	}
	for key := range o.before {
		if o.storage.vertexAbsences[key] != nil {
			return ErrStoredVertexAbsencePending
		}
	}
	if o.storage.vertexAbsences == nil {
		o.storage.vertexAbsences = make(map[S]*StoredVertexAbsence[S, T], len(o.before))
	}
	for key := range o.before {
		o.storage.vertexAbsences[key] = o
	}
	return nil
}

func (o *StoredVertexAbsence[S, T]) registeredLocked() bool {
	if o.storage == nil || o.cache.storage != o.storage || len(o.before) == 0 {
		return false
	}
	for key := range o.before {
		if o.storage.vertexAbsences[key] != o {
			return false
		}
	}
	return true
}

func (o *StoredVertexAbsence[S, T]) releaseLocked() {
	for key := range o.before {
		if o.storage.vertexAbsences[key] == o {
			delete(o.storage.vertexAbsences, key)
		}
	}
	if len(o.storage.vertexAbsences) == 0 {
		o.storage.vertexAbsences = nil
	}
}

func (o *StoredVertexAbsence[S, T]) owns(key S) bool {
	if o == nil {
		return false
	}
	_, found := o.before[key]
	return found
}

type storedVertexFloors struct {
	barrier, tombstone graphstore.Floor
}

func (o *StoredVertexAbsence[S, T]) afterFloors(key S) storedVertexFloors {
	before := o.before[key].preimage
	switch {
	case o.terminal.ts == (hlc.Timestamp{}):
		// The floor-free Delete clears D3 and preserves D4.
		return storedVertexFloors{tombstone: before.tombstone}
	case o.terminal.expiration.IsZero():
		// An accepted born-expired Put places D3 and clears D4.
		return storedVertexFloors{barrier: o.terminal.floor()}
	default:
		// An accepted Delete clears D3. D4 can keep an earlier deadline
		// at equal HLC or keep a higher elapsed predecessor altogether.
		old := tombstoneEntry{ts: before.tombstone.HLC, expiration: before.tombstone.Expiration}
		retained, _ := old.replace(o.terminal.ts, o.terminal.expiration)
		return storedVertexFloors{tombstone: retained.floor()}
	}
}

func equalStoredVertexFloor(a, b graphstore.Floor) bool {
	return a.HLC == b.HLC && a.Expiration.Equal(b.Expiration)
}

func (o *StoredVertexAbsence[S, T]) matchesAppliedTerminalLocked(key S) bool {
	c := o.cache
	if _, _, present, _ := c.vertices.PeekResident(key); present || c.vertexHLC[key] != (hlc.Timestamp{}) {
		return false
	}
	before := o.before[key].preimage
	barrier := before.barrier
	if edit, changed := c.appliedVertexBarrierOverrideLocked(key); changed {
		barrier = edit
	}
	tombstone := c.vertexTombstoneBeforeApplyLocked(key, before.tombstone)
	want := o.afterFloors(key)
	return equalStoredVertexFloor(barrier, want.barrier) && tombstone.matchesFloor(want.tombstone) &&
		c.matchesSettledVertexTombstoneLocked(key, want.tombstone)
}

// StoreTerminalRows stages the exact D3 or D4 effect after verifying the
// entire owned scope against the borrowed WAL view.
func (o *StoredVertexAbsence[S, T]) StoreTerminalRows(ctx context.Context, view *graphstore.ReadView, rows *graphstore.Rows[S, T], batch graphstore.Writer, keys StorageKeys[S], floor graphstore.Floor) error {
	o.cache.mu.RLock()
	defer o.cache.mu.RUnlock()
	if !o.registeredLocked() || !o.matchesScope(keys) ||
		o.terminal.ts == (hlc.Timestamp{}) || !o.terminal.matchesFloor(floor) {
		return ErrStoredVertexAbsencePending
	}
	for key := range o.before {
		if !o.matchesAppliedTerminalLocked(key) {
			return ErrStoredVertexAbsencePending
		}
	}
	if err := o.checkPinned(ctx, view); err != nil {
		return err
	}
	for key, before := range o.before {
		if err := ctx.Err(); err != nil {
			return err
		}
		if before.preimage.present {
			if err := rows.DeleteVertex(batch, view.Generation, key); err != nil {
				return err
			}
		}
		after := o.afterFloors(key)
		floorKey := graphstore.FloorKey[S]{Kind: graphstore.VertexBarrier, Key: key}
		if err := storeOwnedVertexFloor(rows, batch, view.Generation, floorKey, before.preimage.barrier, after.barrier); err != nil {
			return err
		}
		floorKey.Kind = graphstore.VertexTombstone
		if err := storeOwnedVertexFloor(rows, batch, view.Generation, floorKey, before.preimage.tombstone, after.tombstone); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func storeOwnedVertexFloor[S comparable, T any](rows *graphstore.Rows[S, T], batch graphstore.Writer, generation uint64, key graphstore.FloorKey[S], before, after graphstore.Floor) error {
	if equalStoredVertexFloor(before, after) {
		return nil
	}
	return storeFloor(rows, batch, generation, key, tombstoneEntry{ts: after.HLC, expiration: after.Expiration})
}

func (c *GraphCache[S, T]) prepareStoredVertexAbsenceLocked(ctx context.Context, keys []S, before map[S]storedVertexBefore) (_ *StoredVertexAbsence[S, T], err error) {
	if c.storage == nil {
		return nil, errors.New("graphcache: floor-free staging requires bound storage")
	}
	if c.hasPendingVertexAbsencesLocked() {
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
	if c.hasPendingVertexAbsencesLocked() {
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

func (o *StoredVertexAbsence[S, T]) matchesCut(view *graphstore.ReadView) bool {
	return view != nil && view.Database() == o.storage.db && view.Lineage() == o.lineage
}

func (o *StoredVertexAbsence[S, T]) checkPinned(ctx context.Context, view *graphstore.ReadView) error {
	if !o.matchesCut(view) {
		return graphstore.ErrGenerationChanged
	}
	for key, expected := range o.before {
		if err := o.checkPinnedRow(ctx, view, key, expected); err != nil {
			return err
		}
	}
	return nil
}

func (o *StoredVertexAbsence[S, T]) checkPinnedRow(ctx context.Context, view *graphstore.ReadView, key S, expected storedVertexAbsenceRow) error {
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
	return nil
}

func (c *GraphCache[S, T]) checkPendingVertexAbsencesLocked(ctx context.Context, view *graphstore.ReadView) error {
	if c.storage == nil {
		return nil
	}
	for key, owner := range c.storage.vertexAbsences {
		before, found := owner.before[key]
		if !found || !owner.matchesCut(view) {
			return graphstore.ErrGenerationChanged
		}
		if err := owner.checkPinnedRow(ctx, view, key, before); err != nil {
			return err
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
	if !o.registeredLocked() || !o.matchesScope(keys) || o.terminal.ts != (hlc.Timestamp{}) {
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
	if !o.registeredLocked() || !o.matchesScope(keys) {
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
		want := o.afterFloors(key)
		if err == nil && (after.preimage.present || !equalStoredVertexFloor(after.preimage.barrier, want.barrier) ||
			!equalStoredVertexFloor(after.preimage.tombstone, want.tombstone)) {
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
		after := o.afterFloors(key)
		o.cache.releaseVertexBarrierEditLocked(key, after.barrier.HLC)
		if o.terminal.ts != (hlc.Timestamp{}) {
			o.cache.releaseVertexTombstoneEditLocked(key, after.tombstone)
		}
	}
	o.releaseLocked()
}
