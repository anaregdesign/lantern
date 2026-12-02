package graphcache

import (
	"context"
	"crypto/sha256"
	"errors"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

// StoredVertexAbsence owns one local floor-free Delete until its WAL selects.
// Only that Delete can write its physical removal and clear its applied absence.
type StoredVertexAbsence[S comparable, T any] struct {
	cache   *GraphCache[S, T]
	storage *storageResidency[S, T]
	lineage uint64
	before  map[S]storedVertexAbsenceRow
}

type storedVertexAbsenceRow struct {
	preimage storedVertexBefore
	payload  [sha256.Size]byte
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
	if o.cache.pendingVertexAbsenceLocked() != o || !o.matchesScope(keys) {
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
	for key, before := range o.before {
		after, err := o.physicalRow(view, key)
		if err == nil && (after.preimage.present || after.preimage.barrier.HLC != (hlc.Timestamp{}) ||
			after.preimage.tombstone != before.preimage.tombstone) {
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
		o.cache.releaseVertexBarrierEditLocked(key, hlc.Timestamp{})
	}
	o.storage.vertexAbsence = nil
}
