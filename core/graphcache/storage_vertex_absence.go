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
	cache      *GraphCache[S, T]
	storage    *storageResidency[S, T]
	lineage    uint64
	before     map[S]storedVertexPhysicalRow
	terminal   tombstoneEntry // A zero deadline denotes a permanent D3 barrier.
	earlierPut *storedVertexEarlierPut[T]
}

// An overlapping singleton D3 can select before or after its witnessed live
// Put. No other successor to the original committed preimage is admissible.
type storedVertexEarlierPut[T any] struct {
	meta  graphstore.VertexMetadata
	value T
}

type storedVertexPayloadIdentity struct {
	digest [sha256.Size]byte
	bytes  uint64
}

type storedVertexPhysicalRow struct {
	preimage storedVertexBefore
	payload  storedVertexPayloadIdentity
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
		// The checked committed preimage carries the deadline when no slot
		// exists. Only a resident cold descriptor can witness it separately.
		if prior.present != (slot.present || slot.omitted) || prior.omitted != slot.omitted ||
			prior.present && (!prior.meta.HLC.Less(floor.HLC) ||
				!slot.omitted && (!slot.cold || !slot.expiration.Equal(prior.meta.Expiration))) {
			return nil
		}
		candidate.before[i] = prior
	}
	return candidate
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
	repair, err := tx.stage.ownRejectedVertexEffects(ctx, tx.terminal, terminal, nil)
	if repair == nil {
		return nil, err
	}
	return repair.absence, err
}

func (s *stagedVertexMutation[S, T]) ownRejectedVertexEffects(ctx context.Context, candidate *storedVertexTerminalPreimage, terminal, liveReplacements []int) (*StoredVertexPutRepair[S, T], error) {
	c := s.cache
	if !s.applied {
		return nil, nil
	}
	for _, key := range s.keys {
		if c.pendingVertexAbsenceLocked(key) != nil {
			return nil, ErrStoredVertexAbsencePending
		}
	}
	for _, i := range terminal {
		key := s.keys[i]
		if !s.ownsVertexRemoval(key) {
			return nil, nil
		}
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
	lineage := view.Lineage()
	repair := &StoredVertexPutRepair[S, T]{lineage: lineage}
	if len(liveReplacements) != 0 {
		repair.cache, repair.storage, repair.stamp = c, c.storage, candidate.floor.HLC
		repair.liveReplacements = make(map[S]storedVertexLiveReplacement[T], len(liveReplacements))
		for _, i := range liveReplacements {
			var before storedVertexPhysicalRow
			before, err = s.captureOwnedVertexRow(ctx, view, candidate, i)
			if err != nil {
				break
			}
			repair.liveReplacements[s.keys[i]] = storedVertexLiveReplacement[T]{before: before}
		}
	}
	var owner *StoredVertexAbsence[S, T]
	if err == nil && len(terminal) != 0 {
		owner = &StoredVertexAbsence[S, T]{
			cache: c, storage: c.storage, lineage: lineage,
			terminal: tombstoneEntry{ts: candidate.floor.HLC, expiration: candidate.floor.Expiration},
			before:   make(map[S]storedVertexPhysicalRow, len(terminal)),
		}
		for _, i := range terminal {
			var before storedVertexPhysicalRow
			before, err = s.captureOwnedVertexRow(ctx, view, candidate, i)
			if err != nil {
				break
			}
			owner.before[s.keys[i]] = before
		}
	}
	if err = errors.Join(err, view.Close()); err != nil {
		return nil, c.onlineStorageError(ctx, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if owner != nil {
		for key := range owner.before {
			if !owner.matchesAppliedTerminalLocked(key) {
				return nil, nil
			}
		}
		if err := owner.registerLocked(); err != nil {
			return nil, err
		}
		s.absence = owner
		repair.absence = owner
	}
	return repair, nil
}

func (s *stagedVertexMutation[S, T]) captureOwnedVertexRow(ctx context.Context, view *graphstore.ReadView, candidate *storedVertexTerminalPreimage, index int) (storedVertexPhysicalRow, error) {
	if err := ctx.Err(); err != nil {
		return storedVertexPhysicalRow{}, err
	}
	key, before := s.keys[index], candidate.before[index]
	physical, err := s.cache.storage.checkedVertexRowFromMetadata(ctx, view, key, before)
	if err == nil && before.connected != nil && physical.payload != before.connected.payload {
		return storedVertexPhysicalRow{}, graphstore.ErrInvalidRow
	}
	return physical, err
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
	return c.matchesAppliedVertexFloorsLocked(key, o.before[key].preimage, o.afterFloors(key))
}

func (c *GraphCache[S, T]) matchesAppliedVertexFloorsLocked(key S, before storedVertexBefore, want storedVertexFloors) bool {
	barrier := before.barrier
	if edit, changed := c.appliedVertexBarrierOverrideLocked(key); changed {
		barrier = edit
	}
	tombstone := c.vertexTombstoneBeforeApplyLocked(key, before.tombstone)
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
	return o.storeExactAbsenceRowsLocked(ctx, view, rows, batch)
}

// The fresh stage owns the publication lock, and the original repair owns
// the pending absence index. Each caller proves its scope before writing.
func (o *StoredVertexAbsence[S, T]) storeExactAbsenceRowsLocked(
	ctx context.Context, view *graphstore.ReadView, rows *graphstore.Rows[S, T], batch graphstore.Writer,
) error {
	for key := range o.before {
		if !o.matchesAppliedTerminalLocked(key) {
			return &storedWritePreimageMismatch{cause: ErrStoredVertexAbsencePending}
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

func (c *GraphCache[S, T]) prepareStoredVertexAbsenceLocked(ctx context.Context, keys []S, before map[S]storedVertexBefore, cut *storedVertexCut) (_ *StoredVertexAbsence[S, T], err error) {
	if c.storage == nil {
		return nil, errors.New("graphcache: floor-free staging requires bound storage")
	}
	if cut == nil && c.hasPendingVertexAbsencesLocked() {
		return nil, ErrStoredVertexAbsencePending
	}
	view, err := c.storage.read()
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, view.Close()) }()
	if cut != nil && *cut != vertexCutOf(view) {
		return nil, graphstore.ErrGenerationChanged
	}
	return c.prepareStoredVertexAbsenceOnCutLocked(ctx, view, keys, func(key S, physical storedVertexBefore) error {
		if physical != before[key].physicalOnly() {
			return graphstore.ErrInvalidRow
		}
		return nil
	}, func(key S) bool {
		return before[key].omitted
	})
}

func (c *GraphCache[S, T]) prepareStoredVertexAbsenceOnCutLocked(
	ctx context.Context, view *graphstore.ReadView, keys []S, matches func(S, storedVertexBefore) error, omitted func(S) bool,
) (*StoredVertexAbsence[S, T], error) {
	owner := &StoredVertexAbsence[S, T]{
		cache: c, storage: c.storage, lineage: view.Lineage(),
		before: make(map[S]storedVertexPhysicalRow, len(keys)),
	}
	for _, key := range keys {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if c.pendingVertexAbsenceLocked(key) != nil {
			return nil, ErrStoredVertexAbsencePending
		}
		if owner.owns(key) {
			continue
		}
		physical, err := c.storage.checkedVertexRow(ctx, view, key)
		if err != nil {
			return nil, err
		}
		_, expiry, present, cold := c.vertices.PeekResident(key)
		physicallyOmitted := omitted != nil && omitted(key)
		if err := matches(key, physical.preimage); err != nil {
			return nil, err
		}
		if (present || physicallyOmitted) != physical.preimage.present ||
			present && (physicallyOmitted || !cold || !expiry.Equal(physical.preimage.meta.Expiration)) {
			return nil, graphstore.ErrInvalidRow
		}
		owner.before[key] = physical
	}
	return owner, ctx.Err()
}

func (s *storageResidency[S, T]) physicalVertexRow(view *graphstore.ReadView, key S) (storedVertexPhysicalRow, []byte, error) {
	before, err := s.readStoredVertexBefore(view.Snapshot, view.Generation, key)
	if err != nil {
		return storedVertexPhysicalRow{}, nil, err
	}
	return s.physicalVertexRowFromMetadata(view, key, before)
}

func (s *storageResidency[S, T]) checkedVertexRow(ctx context.Context, view *graphstore.ReadView, key S) (storedVertexPhysicalRow, error) {
	before, err := s.readStoredVertexBefore(view.Snapshot, view.Generation, key)
	if err != nil {
		return storedVertexPhysicalRow{}, err
	}
	return s.checkedVertexRowFromMetadata(ctx, view, key, before)
}

func (s *storageResidency[S, T]) checkedVertexRowFromMetadata(ctx context.Context, view *graphstore.ReadView, key S, before storedVertexBefore) (storedVertexPhysicalRow, error) {
	if !s.receiptVertexHeaders {
		row, _, err := s.physicalVertexRowFromMetadata(view, key, before)
		return row, err
	}
	header, err := readVertexHeaderMatching(ctx, s.rows, view.Snapshot, view.Generation, key,
		storedEdgeEndpointBefore{meta: before.meta, present: before.present, receiptHeader: before.receiptHeader})
	if err != nil {
		return storedVertexPhysicalRow{}, err
	}
	payload := storedVertexPayloadIdentity{digest: header.PayloadDigest, bytes: header.PayloadBytes}
	if !before.present {
		// Use the same canonical absent preimage as the full reader.
		payload.digest = sha256.Sum256(nil)
	}
	return storedVertexPhysicalRow{preimage: before.physicalOnly(), payload: payload}, nil
}

// The primary bytes are for immediate verification on this cut. Owners keep
// the compact preimage and digest after the pin scope ends.
func (s *storageResidency[S, T]) physicalVertexRowFromMetadata(view *graphstore.ReadView, key S, before storedVertexBefore) (storedVertexPhysicalRow, []byte, error) {
	vertex, found, err := s.rows.GetVertexBytes(view.Snapshot, view.Generation, key)
	if err != nil {
		return storedVertexPhysicalRow{}, nil, err
	}
	if found != before.present || found && (vertex.HLC != before.meta.HLC || !vertex.Expiration.Equal(before.meta.Expiration)) {
		return storedVertexPhysicalRow{}, nil, graphstore.ErrInvalidRow
	}
	payload := storedVertexPayloadIdentity{digest: sha256.Sum256(vertex.Value), bytes: uint64(len(vertex.Value))}
	return storedVertexPhysicalRow{preimage: before.physicalOnly(), payload: payload}, vertex.Value, nil
}

func (o *StoredVertexAbsence[S, T]) matchesCut(view *graphstore.ReadView) bool {
	return view != nil && view.Database() == o.storage.db && view.Lineage() == o.lineage
}

func (o *StoredVertexAbsence[S, T]) checkPinned(ctx context.Context, view *graphstore.ReadView) error {
	if !o.matchesCut(view) {
		return &storedWritePreimageMismatch{cause: graphstore.ErrGenerationChanged}
	}
	for key, expected := range o.before {
		if err := o.checkPinnedRow(ctx, view, key, expected); err != nil {
			return err
		}
	}
	return nil
}

func (o *StoredVertexAbsence[S, T]) checkPinnedRow(ctx context.Context, view *graphstore.ReadView, key S, expected storedVertexPhysicalRow) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	earlier := o.earlierPut
	if earlier == nil {
		physical, err := o.storage.checkedVertexRow(ctx, view, key)
		if err == nil && physical != expected {
			return &storedWritePreimageMismatch{cause: graphstore.ErrInvalidRow}
		}
		return err
	}
	physical, value, err := o.storage.physicalVertexRow(view, key)
	if err != nil {
		return err
	}
	if physical == expected {
		return nil
	}
	if len(o.before) != 1 || !physical.preimage.present || physical.preimage.hasFloors() ||
		physical.preimage.meta.HLC != earlier.meta.HLC || !physical.preimage.meta.Expiration.Equal(earlier.meta.Expiration) {
		return graphstore.ErrInvalidRow
	}
	matches, err := o.storage.rows.ValueMatches(earlier.value, value)
	if err != nil {
		return err
	}
	if !matches {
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
	o.acknowledgeSelectedAbsenceLocked()
}

func (o *StoredVertexAbsence[S, T]) acknowledgeSelectedAbsenceLocked() {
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
		after, err := o.storage.checkedVertexRow(context.Background(), view, key)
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
