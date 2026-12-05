package graphcache

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

// StorageKeys identifies the graph portion of one service publication. Edge
// keys may include written endpoint payloads. Only explicit Vertex keys
// authorize deleting a Vertex row or publishing its causal floors. An
// applied Edge removal scope belongs to the original graph-first publication.
type StorageKeys[S comparable] struct {
	Vertices             []S
	Edges                []EdgeKey[S]
	Contributions        []EdgeContributionKey[S]
	SkipImplicitVertices bool
	EdgeRemovals         AppliedEdgeRemovals[S]
}

// StorageRowWriter adds graph rows to the caller's commit alongside its log
// and receipt rows. An open transaction already holds the visibility locks.
type StorageRowWriter[S comparable, T any] interface {
	StoreRows(context.Context, *graphstore.Rows[S, T], *tarp.Snapshot, graphstore.Writer, uint64, StorageKeys[S]) error
}

// StoreRows stages the touched graph keys on the caller's borrowed committed
// cut. To encode every row of a different generation use WriteStorageGeneration.
func (c *GraphCache[S, T]) StoreRows(ctx context.Context, rows *graphstore.Rows[S, T], snapshot *tarp.Snapshot, batch graphstore.Writer, generation uint64, keys StorageKeys[S]) error {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.publicationGate != nil {
		c.publicationGate.Lock()
		defer c.publicationGate.Unlock()
	}
	return c.storeRowsLocked(ctx, rows, snapshot, batch, generation, keys)
}

func (c *GraphCache[S, T]) storeRowsLocked(ctx context.Context, rows *graphstore.Rows[S, T], snapshot *tarp.Snapshot, batch graphstore.Writer, generation uint64, keys StorageKeys[S]) error {
	return c.storeRowsWithRemovalsLocked(ctx, rows, snapshot, batch, generation, keys, storageRemovals[S]{edge: keys.EdgeRemovals})
}

// AppliedEdgeRemovals records which retained Edge buckets a graph-first
// mutation removed and the causal cuts of accepted ordinary Put/Delete edits.
// Its zero value carries no ownership information.
// The serving owner holds the graph publication cut through apply and uses
// this evidence only for the original mutation's WAL append and repair.
type AppliedEdgeRemovals[S comparable] struct {
	byKey                     map[EdgeKey[S]]struct{}
	exact                     bool
	lineage                   uint64
	causal                    map[EdgeKey[S]]appliedEdgeCausalEdit
	preservesFloors           bool
	floorOwner                *edgeFloorPublication
	protectedEndpoints        map[S]storedLogicalEndpoint
	disjointEndpointPreimages map[S]storedVertexPhysicalRow
	// An ordinary Append still owns these postimages if terminal C2
	// independently consumes the accepted Sources and Edge header.
	appendEndpointRevivals EdgeEndpointRevivals[S]
}

// EdgeWritesWithoutRemovals proves a write leaves Edge removals to other
// owners. Add cannot remove a bucket even when it retires expired Sources.
func EdgeWritesWithoutRemovals[S comparable]() AppliedEdgeRemovals[S] {
	return AppliedEdgeRemovals[S]{exact: true}
}

// EdgeAppendsPreservingCausalFloors records that an Add owns neither bucket
// removal nor a change to the Edge D3/D4 floors on the selected cut.
func EdgeAppendsPreservingCausalFloors[S comparable]() AppliedEdgeRemovals[S] {
	return AppliedEdgeRemovals[S]{exact: true, preservesFloors: true}
}

// HasWriteScope reports whether this operation declared exact Edge custody.
func (r AppliedEdgeRemovals[S]) HasWriteScope() bool {
	return r.exact
}

// HasProtectedEndpointPreimage reports whether an ordinary Put still owns
// the endpoint preimage required by its exact WAL writer.
func (r AppliedEdgeRemovals[S]) HasProtectedEndpointPreimage() bool {
	return r.protectedEndpoints != nil
}

// ChangesEdgeMembership reports whether this accepted WAL writer changes the
// selected header's presence at key.
func (r AppliedEdgeRemovals[S]) ChangesEdgeMembership(key EdgeKey[S]) bool {
	edit := r.causal[key]
	return r.floorOwner != nil && edit.settled && edit.applied && edit.changesTopology()
}

func (r *AppliedEdgeRemovals[S]) record(key EdgeKey[S]) {
	if r.byKey == nil {
		r.byKey = make(map[EdgeKey[S]]struct{})
	}
	r.byKey[key] = struct{}{}
}

// An open stage can prove which physical rows it removed. The zero Edge
// scope preserves legacy writers that still own a complete projection.
type storageRemovals[S comparable] struct {
	ownsVertexRemoval func(S) bool
	edge              AppliedEdgeRemovals[S]
}

func (c *GraphCache[S, T]) storeRowsWithRemovalsLocked(ctx context.Context, rows *graphstore.Rows[S, T], snapshot *tarp.Snapshot, batch graphstore.Writer, generation uint64, keys StorageKeys[S], removals storageRemovals[S]) error {
	if c.storage != nil && (c.storage.omitsSettledEdgeBarriers || c.storage.omitsSettledEdgeTombstoneDeadlines) &&
		len(keys.Edges)+len(keys.Contributions) != 0 && removals.edge.causal == nil && !removals.edge.preservesFloors {
		return errStoredEdgeAddNeedsOwner
	}
	vertices := make(map[S]bool, len(keys.Vertices))
	edges := make(map[EdgeKey[S]]struct{}, len(keys.Edges))
	for _, key := range keys.Vertices {
		vertices[key] = true
	}
	for _, key := range keys.Edges {
		edges[key] = struct{}{}
	}
	for _, key := range keys.Contributions {
		edges[EdgeKey[S]{Tail: key.Tail, Head: key.Head}] = struct{}{}
		fk := graphstore.FloorKey[S]{Kind: graphstore.ContributionTombstone, Tail: key.Tail, Head: key.Head, ContribID: key.ContribID}
		floor, _ := c.edgeContributionTombstoneLocked(key)
		if err := storeFloor(rows, batch, generation, fk, floor); err != nil {
			return err
		}
	}
	if removals.edge.causal != nil && len(edges) != 0 {
		if err := c.storeAppliedEdgeCausalFloors(ctx, rows, snapshot, batch, generation, edges, removals.edge); err != nil {
			return err
		}
	}
	for key := range edges {
		if err := ctx.Err(); err != nil {
			return err
		}
		if removals.edge.causal != nil && c.storage.pendingExistingEdgeAppends[key].terminal != nil {
			// The checked writer cut already proved this original append is
			// consumed by another WAL. Preserve its accepted indexes only.
			continue
		}
		if !keys.SkipImplicitVertices {
			for _, endpoint := range [...]S{key.Tail, key.Head} {
				if !vertices[endpoint] {
					vertices[endpoint] = false
				}
			}
		}
		if err := c.storeEdgeLocked(ctx, rows, snapshot, batch, generation, key, removals); err != nil {
			return err
		}
		if removals.edge.causal != nil || removals.edge.preservesFloors {
			continue
		}
		fk := graphstore.FloorKey[S]{Kind: graphstore.EdgeBarrier, Tail: key.Tail, Head: key.Head}
		if err := storeFloor(rows, batch, generation, fk, tombstoneEntry{ts: c.edgeCausalBarriers[key]}); err != nil {
			return err
		}
		fk.Kind = graphstore.EdgeTombstone
		floor, _ := c.edgeTombstoneLocked(key)
		if err := storeFloor(rows, batch, generation, fk, floor); err != nil {
			return err
		}
	}
	for key := range removals.edge.appendEndpointRevivals {
		if !vertices[key] {
			vertices[key] = false
		}
	}
	for key, withFloors := range vertices {
		if err := ctx.Err(); err != nil {
			return err
		}
		if c.pendingVertexAbsenceLocked(key) != nil {
			return ErrStoredVertexAbsencePending
		}
		slot := c.appliedVertexSlotLocked(key)
		var err error
		if revival, owned := removals.edge.appendEndpointRevivals[key]; owned {
			if keys.SkipImplicitVertices || withFloors || slot.kind != appliedVertexWarm ||
				c.vertexHLC[key] != revival.stamp || !slot.expiration.Equal(revival.expiration) {
				return fmt.Errorf("%w: ordinary Edge Add revival changed before repair", graphstore.ErrInvalidRow)
			}
			err = rows.PutVertex(batch, generation, key, graphstore.Vertex[T]{Expiration: revival.expiration, HLC: revival.stamp})
		} else if slot.kind == appliedVertexWarm {
			err = rows.PutVertex(batch, generation, key, graphstore.Vertex[T]{Value: slot.value, Expiration: slot.expiration, HLC: c.vertexHLC[key]})
		} else if withFloors && slot.kind == appliedVertexMissing {
			if removals.ownsVertexRemoval != nil && !removals.ownsVertexRemoval(key) {
				continue // A staged operation did not accept this absence.
			}
			err = rows.DeleteVertex(batch, generation, key)
		}
		if err != nil {
			return err
		}
		if !withFloors {
			// Reviving an endpoint preserves any accepted Vertex floors.
			continue
		}
		fk := graphstore.FloorKey[S]{Kind: graphstore.VertexBarrier, Key: key}
		stamp, writeBarrier := c.vertexCausalBarriers[key], true
		if c.storage.tracksVertexBarrierEdits() {
			stamp, writeBarrier = c.vertexBarrierEdits[key]
		}
		if writeBarrier {
			if err := storeFloor(rows, batch, generation, fk, tombstoneEntry{ts: stamp}); err != nil {
				return err
			}
		}
		fk.Kind = graphstore.VertexTombstone
		tombstone, writeTombstone := c.vertexTombstones[key], true
		if c.readsSettledVertexTombstones() {
			tombstone, writeTombstone = c.vertexTombstoneEdits[key]
		}
		if writeTombstone {
			if err := storeFloor(rows, batch, generation, fk, tombstone); err != nil {
				return err
			}
		}
	}
	if err := c.StorageError(); err != nil {
		return err
	}
	return ctx.Err()
}

func storeFloor[S comparable, T any](rows *graphstore.Rows[S, T], batch graphstore.Writer, generation uint64, key graphstore.FloorKey[S], entry tombstoneEntry) error {
	if entry.ts == (hlc.Timestamp{}) {
		return rows.DeleteFloor(batch, generation, key)
	}
	return rows.PutFloor(batch, generation, key, graphstore.Floor{HLC: entry.ts, Expiration: entry.expiration})
}

func (c *GraphCache[S, T]) storeEdgeLocked(ctx context.Context, rows *graphstore.Rows[S, T], snapshot *tarp.Snapshot, batch graphstore.Writer, generation uint64, key EdgeKey[S], removals storageRemovals[S]) error {
	if c.storage != nil && c.storage.detachedReset(graphstore.EdgeKey[S](key)) != nil {
		return errStoredEdgeAddNeedsOwner
	}
	bucket := c.edges.bucket(key.Tail, key.Head)
	if bucket != nil {
		bucket.mu.Lock()
		cold := bucket.cold
		pending, _ := bucket.reader.(*pendingStoredEdgeReader[S, T])
		if pending != nil && pending.requiresOwnedStorage() {
			bucket.mu.Unlock()
			return errStoredEdgeAddNeedsOwner
		}
		reset, retainedReset := bucket.reader.(*pendingStoredResetReader[S, T])
		if cold && retainedReset {
			defer bucket.mu.Unlock()
			return reset.storeRows(ctx, rows, snapshot, batch, generation)
		}
		if retainedReset {
			if err := reset.base.store.withBorrowedRows(snapshot, generation, reset.checkCut); err != nil {
				bucket.mu.Unlock()
				return err
			}
		}
		if bucket.changes != nil && !retainedReset {
			defer bucket.mu.Unlock()
			if pending != nil && removals.edge.preservesFloors && removals.edge.causal[key].promoted {
				// The original Add cannot settle its header while the point
				// writer still owns it. Refuse before selecting any rows.
				if c.storage.pendingContributionDeletes[key] != 0 {
					return errStoredEdgeAddNeedsOwner
				}
				if cold {
					if err := pending.checkOrdinaryAppendSources(ctx, snapshot, generation); err != nil {
						return err
					}
				}
			}
			if pending != nil && generation != pending.generation {
				if err := pending.validateRepairBase(ctx, snapshot, generation, cold); err != nil {
					return err
				}
			}
			if pending != nil {
				var cutoff time.Time
				if pending.pruneExpired {
					cutoff = pending.appliedAt
				}
				if pending.ordinaryEdit != nil && cutoff.Before(pending.ordinaryEdit.cutoff) {
					cutoff = pending.ordinaryEdit.cutoff
				}
				if !cutoff.IsZero() {
					if _, err := retireStoredEdgeSources(ctx, rows, snapshot, batch, generation, key, cutoff, func(id graphstore.SourceID) bool {
						_, replacing := bucket.changes[id]
						return replacing
					}); err != nil {
						return err
					}
				}
			}
			present := true
			// A scoped foreign delete can remove the final committed Source
			// while this resident journal still has a pending local Source.
			if !cold || pending != nil && pending.allowsAbsentBase() {
				_, found, err := rows.GetEdge(snapshot, generation, graphstore.EdgeKey[S](key))
				if err != nil {
					return err
				}
				present = found
			}
			return writeSourceChanges(bucket, rows, snapshot, batch, generation, key, present)
		}
		bucket.mu.Unlock()
		if cold {
			return nil
		}
	}
	if bucket == nil {
		if c.storage != nil && removals.edge.exact {
			if _, removed := removals.edge.byKey[key]; !removed {
				// A staged floor-only effect may target a truly absent row.
				// A missing descriptor cannot remove a still-selected Edge.
				_, found, err := rows.GetEdge(snapshot, generation, graphstore.EdgeKey[S](key))
				if err != nil {
					return err
				}
				if found {
					return fmt.Errorf("%w: committed Edge has no applied removal", graphstore.ErrInvalidRow)
				}
				return nil
			}
		}
		if err := rows.DeleteSources(ctx, snapshot, batch, generation, key); err != nil {
			return err
		}
		return rows.DeleteEdge(batch, generation, key)
	}
	edge, sources := storageEdge(bucket)
	for entry, err := range rows.Sources(ctx, snapshot, generation, key) {
		if err != nil {
			return err
		}
		next, keep := sources[entry.ID]
		var after *graphstore.Source
		if keep {
			delete(sources, entry.ID)
			if entry.Source.Equal(next) {
				continue
			}
			after = &next
		}
		if err := rows.ReplaceSource(batch, generation, key, entry.ID, &entry.Source, after); err != nil {
			return err
		}
	}
	for id, source := range sources {
		if err := rows.ReplaceSource(batch, generation, key, id, nil, &source); err != nil {
			return err
		}
	}
	return rows.PutEdge(batch, generation, key, edge)
}

func (r *pendingStoredEdgeReader[S, T]) validateRepairBase(ctx context.Context, snapshot *tarp.Snapshot, generation uint64, cold bool) (err error) {
	return r.base.store.withBorrowedRows(snapshot, generation, func(view *graphstore.ReadView) error {
		if view.Lineage() != r.lineage {
			return graphstore.ErrGenerationChanged
		}
		// Intervening edits may legitimately change the committed preimage of
		// a resident bucket. Its current mutation journal owns the postimage.
		if !cold {
			return nil
		}
		header, found, err := r.base.store.rows.GetEdge(snapshot, generation, r.base.key)
		if err != nil {
			return err
		}
		return r.validateBase(ctx, view, header, found)
	})
}

// storedWritePreimageMismatch identifies a failed comparison against an
// otherwise readable committed cut. Keep raw storage errors distinct.
type storedWritePreimageMismatch struct{ cause error }

func (e *storedWritePreimageMismatch) Error() string { return e.cause.Error() }
func (e *storedWritePreimageMismatch) Unwrap() error { return e.cause }

func (s *storageResidency[S, T]) withBorrowedRows(snapshot *tarp.Snapshot, generation uint64, visit func(*graphstore.ReadView) error) (err error) {
	// UpdateRows holds the writer gate. Read pins the currently selected cut
	// without taking that gate, so this certificate names the borrowed rows.
	view, err := s.read()
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := view.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()
	if view.Generation != generation || view.Snapshot.Sequence() != snapshot.Sequence() {
		return &storedWritePreimageMismatch{cause: graphstore.ErrGenerationChanged}
	}
	return visit(view)
}

func storageEdge(bucket *weight) (graphstore.Edge, map[graphstore.SourceID]graphstore.Source) {
	bucket.mu.Lock()
	defer bucket.mu.Unlock()
	edge := graphstore.Edge{HLC: bucket.lastHLC, LastOrdinal: bucket.lastOrdinal}
	sources := make(map[graphstore.SourceID]graphstore.Source, len(bucket.values))
	for _, v := range bucket.values {
		entry := v.sourceEntry()
		sources[entry.ID] = entry.Source
	}
	return edge, sources
}

var errStorageStageClosed = errors.New("graphcache: storage capture requires an applied, open graph transaction")
