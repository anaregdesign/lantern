package graphcache

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
)

// WriteStorageGeneration writes a complete graph to an unpublished generation.
// The caller excludes concurrent publication, stages its service records and
// decides when to publish.
// Space used for encoding is bounded by a chunk plus the current row.
func (c *GraphCache[S, T]) WriteStorageGeneration(ctx context.Context, rows *graphstore.Rows[S, T], target *graphstore.Generation) error {
	return c.writeStorageGeneration(ctx, rows, target, nil, false)
}

// WriteGraphOnlyReplayStorageGeneration reports the exact export sample so the
// detached restore of this normalized replay cannot reinterpret expiry.
func (c *GraphCache[S, T]) WriteGraphOnlyReplayStorageGeneration(ctx context.Context, rows *graphstore.Rows[S, T], target *graphstore.Generation) (time.Time, error) {
	var at time.Time
	err := c.writeStorageGeneration(ctx, rows, target, &at, true)
	return at, err
}

func (c *GraphCache[S, T]) writeStorageGeneration(ctx context.Context, rows *graphstore.Rows[S, T], target *graphstore.Generation, exportAt *time.Time, graphOnlyReplay bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.publicationGate != nil {
		c.publicationGate.Lock()
		defer c.publicationGate.Unlock()
	} else {
		c.edges.pinWeights()
		defer c.edges.unpinWeights()
	}
	finite := c.storage != nil && c.storage.omitsPermanentIsolatedVertices && c.storage.omitsFiniteIsolatedVertices
	exactSparseBase := c.storage.readsOmittedVertexSlots() && c.storage.expectedGeneration == 0 && target.Database() == c.storage.db
	var source *graphstore.ReadView
	if c.storage != nil {
		var err error
		if finite || exactSparseBase || graphOnlyReplay {
			if target.Database() != c.storage.db || c.storage.expectedGeneration != 0 {
				return graphstore.ErrGenerationChanged
			}
			source, err = target.PinBase(ctx)
			if err != nil {
				return err
			}
		} else {
			source, err = c.storage.read()
			if err != nil {
				return c.storage.fence(err)
			}
		}
		defer source.Close()
	}
	chunk := target.NewBatch(ctx, 512, 4<<20)
	g := target.ID()
	now := c.applicationTime()
	if graphOnlyReplay && (c.storage == nil || !c.storage.graphSnapshotReplay) {
		return graphstore.ErrGenerationChanged
	}
	durableFloorReplay := c.hasEdgeFloorReplayLocked() && c.storage.edgeFloorReplayStats.durableBase
	if durableFloorReplay && !graphOnlyReplay {
		return graphstore.ErrGenerationChanged
	}
	if graphOnlyReplay && c.hasEdgeFloorReplayLocked() {
		if err := c.storage.edgeFloorReplay.ValidateExportBase(ctx, source); err != nil {
			if errors.Is(err, graphstore.ErrGenerationChanged) {
				return err
			}
			return c.onlineStorageError(ctx, err)
		}
	}
	if exportAt != nil {
		*exportAt = now
	}
	if err := c.checkPendingVertexAbsencesLocked(ctx, source); err != nil {
		return err
	}
	if finite || durableFloorReplay {
		if err := c.writeStorageGenerationVertexBarriers(ctx, rows, chunk, source); err != nil {
			return err
		}
	} else {
		c.migrateExpiredVertexHLCToBarriersLocked(now, source)
		if err := c.StorageError(); err != nil {
			return err
		}
	}
	switch {
	case durableFloorReplay:
		if err := c.writeStorageGenerationReplayVertexBase(ctx, rows, chunk, source, now); err != nil {
			return err
		}
	case finite:
		if err := c.writeStorageGenerationFiniteVertices(ctx, rows, chunk, source, now, exactSparseBase); err != nil {
			return err
		}
	default:
		if err := c.writeStorageGenerationVertices(ctx, rows, chunk, source, now, exactSparseBase); err != nil {
			return err
		}
	}
	if err := c.writeStorageGenerationEdges(ctx, rows, chunk, source, now, graphOnlyReplay); err != nil {
		return err
	}
	if !finite && !durableFloorReplay {
		if err := c.writeStorageGenerationVertexBarriers(ctx, rows, chunk, source); err != nil {
			return err
		}
	}
	if err := c.writeStorageGenerationEdgeBarriers(ctx, rows, chunk, source); err != nil {
		return err
	}
	if err := c.visitVertexTombstonesLocked(ctx, source, func(k S, t tombstoneEntry) error {
		if err := chunk.Err(); err != nil {
			return err
		}
		if t.expiration.After(now) {
			chunk.Check(rows.PutFloor(chunk, g, graphstore.FloorKey[S]{Kind: graphstore.VertexTombstone, Key: k}, t.floor()))
		}
		return chunk.Err()
	}); err != nil {
		return err
	}
	if err := c.writeStorageGenerationEdgeTombstones(ctx, rows, chunk, source, now); err != nil {
		return err
	}
	if err := c.visitContributionTombstonesLocked(ctx, source, func(key EdgeContributionKey[S], floor tombstoneEntry) error {
		if floor.expiration.After(now) {
			chunk.Check(rows.PutFloor(chunk, g, contributionDeleteFloor(key), floor.floor()))
		}
		return chunk.Err()
	}); err != nil {
		return err
	}
	if err := c.StorageError(); err != nil {
		return err
	}
	chunk.Check(rows.MarkIncomingEdgeIndex(chunk, g))
	chunk.Check(rows.MarkSourceOrder(chunk, g))
	if err := chunk.Flush(); err != nil {
		return err
	}
	return target.BuildTopologyStats(ctx)
}

func (c *GraphCache[S, T]) writeStorageGenerationEdges(ctx context.Context, rows *graphstore.Rows[S, T],
	chunk *graphstore.GenerationBatch, source *graphstore.ReadView, now time.Time, graphOnlyReplay bool,
) error {
	var orderedReplay bool
	if graphOnlyReplay && c.hasEdgeFloorReplayLocked() {
		var err error
		orderedReplay, err = c.storage.rows.Recovery(source.Rows()).HasSourceOrder()
		if err != nil {
			return c.onlineStorageError(ctx, err)
		}
		if orderedReplay {
			if err := c.writeGraphOnlyReplayEdgeBase(ctx, rows, chunk, source, now); err != nil {
				return err
			}
		}
	}
	c.edges.rangeBuckets(func(tail, head S, w *weight) bool {
		if chunk.Err() != nil {
			return false
		}
		key := graphstore.EdgeKey[S]{Tail: tail, Head: head}
		if orderedReplay {
			// The ordered base walk already wrote every surviving committed
			// key. Only replay-created buckets remain in the projection.
			_, found, err := c.storage.rows.GetEdge(source.Snapshot, source.Generation, key)
			if err != nil {
				chunk.Check(c.onlineStorageError(ctx, err))
				return false
			}
			if found {
				return true
			}
			if err := c.storage.rows.VerifyNoEdgeRows(ctx, source.Snapshot, source.Generation, key); err != nil {
				chunk.Check(c.onlineStorageError(ctx, err))
				return false
			}
		}
		return c.stageStorageGenerationEdge(ctx, rows, chunk, source, key, now, w, orderedReplay)
	})
	return chunk.Err()
}

func (c *GraphCache[S, T]) stageStorageGenerationEdge(ctx context.Context, rows *graphstore.Rows[S, T],
	chunk *graphstore.GenerationBatch, source *graphstore.ReadView, key graphstore.EdgeKey[S], now time.Time, w *weight, ordered bool,
) bool {
	w.mu.Lock()
	header := graphstore.Edge{HLC: w.lastHLC, LastOrdinal: w.lastOrdinal}
	if source != nil && w.cold {
		reader := w.reader
		w.mu.Unlock()
		if err := c.storage.streamColdEdge(ctx, chunk, rows, source, key, header, now, reader, ordered); err != nil {
			if err != ctx.Err() {
				err = c.storage.fence(err)
			}
			chunk.Check(err)
		}
		return chunk.Err() == nil
	}
	for _, value := range w.values {
		if chunk.Err() != nil {
			break
		}
		row := value.sourceEntry()
		chunk.Check(rows.ReplaceSource(chunk, chunk.ID(), key, row.ID, nil, &row.Source))
	}
	w.mu.Unlock()
	chunk.Check(rows.PutEdge(chunk, chunk.ID(), key, header))
	return chunk.Err() == nil
}

// Stream the certified D4 base and overlay accepted effects already present in
// the exported graph. Contribution retirement preserves Edge D4. The caller's
// graph lock and publication gate keep the borrowed cut and owners stable.
func (c *GraphCache[S, T]) streamStorageGenerationEdgeTombstones(ctx context.Context, source *graphstore.ReadView,
	emit func(graphstore.EdgeKey[S], graphstore.Floor) error,
) error {
	store := c.storage
	if !c.readsCertifiedServingEdgeFloorsLocked() || store.checkReadView(source) != nil {
		return graphstore.ErrGenerationChanged
	}
	if c.edgeTombstoneDeadlines.Len() != 0 {
		return store.fence(fmt.Errorf("%w: omitted Edge deadline profile has resident floors", graphstore.ErrInvalidRow))
	}
	if err := store.checkAppliedEdgeTombstoneCut(ctx, source); err != nil {
		return c.onlineStorageError(ctx, err)
	}
	expected := store.edgeFloors.Load().census
	var scanned graphstore.EdgeFloorCensus
	var matched int
	for row, err := range store.rows.VerifiedEdgeTombstones(ctx, source.Rows()) {
		if err != nil {
			return c.onlineStorageError(ctx, err)
		}
		noteRecoveredEdgeFloors(&scanned, graphstore.EdgeCausalFloors{Tombstone: row.Floor})
		key := graphstore.EdgeKey[S]{Tail: row.Key.Tail, Head: row.Key.Head}
		floor := row.Floor
		if edit, pending := store.pendingEdgeFloors[EdgeKey[S](key)]; pending {
			if !edit.before.tombstone.matchesFloor(floor) {
				return store.fence(fmt.Errorf("%w: exported Edge floor differs from its pending predecessor", graphstore.ErrInvalidRow))
			}
			matched++
			floor = edit.after.tombstone.floor()
		}
		if err := emit(key, floor); err != nil {
			return err
		}
	}
	if scanned.Tombstones != expected.Tombstones || !scanned.OldestDeadline.Equal(expected.OldestDeadline) {
		return store.fence(fmt.Errorf("%w: exported Edge floors differ from the applied census", graphstore.ErrInvalidRow))
	}
	// A nonempty predecessor must have matched exactly once in the unique
	// durable keys above. Empty predecessors supply only new applied floors.
	for key, edit := range store.pendingEdgeFloors {
		if edit.before.tombstone.ts != (hlc.Timestamp{}) {
			matched--
			continue
		}
		if err := emit(graphstore.EdgeKey[S](key), edit.after.tombstone.floor()); err != nil {
			return err
		}
	}
	if matched != 0 {
		return store.fence(fmt.Errorf("%w: missing committed Edge floor for an accepted edit", graphstore.ErrInvalidRow))
	}
	return ctx.Err()
}

func (c *GraphCache[S, T]) writeStorageGenerationVertexBarriers(ctx context.Context, rows *graphstore.Rows[S, T], chunk *graphstore.GenerationBatch, source *graphstore.ReadView) error {
	return c.visitVertexBarriersLocked(ctx, source, func(key S, stamp hlc.Timestamp) error {
		if err := chunk.Err(); err != nil {
			return err
		}
		chunk.Check(rows.PutFloor(chunk, chunk.ID(), graphstore.FloorKey[S]{Kind: graphstore.VertexBarrier, Key: key}, graphstore.Floor{HLC: stamp}))
		return chunk.Err()
	})
}

// The finite omission path normalizes expiry only in the unpublished cut.
// Walk the applied D3 family first, then let larger elapsed Vertex clocks
// overwrite it while streaming primary/projection pairs. No expired-key map
// or second pass over Vertex rows is needed.
func (c *GraphCache[S, T]) writeStorageGenerationFiniteVertices(ctx context.Context, rows *graphstore.Rows[S, T], chunk *graphstore.GenerationBatch, source *graphstore.ReadView, now time.Time, exactSparseBase bool) error {
	sparse := c.storage.readsOmittedVertexSlots()
	omitted := c.vertexCountLocked() - c.vertices.Count()
	if omitted < 0 || !sparse && omitted != 0 {
		return c.storage.fence(fmt.Errorf("%w: Vertex residency disagrees with the applied census", graphstore.ErrInvalidRow))
	}
	expectedCold := 0
	c.vertices.RangeResident(func(key S, value T, expiry time.Time, cold bool) bool {
		if chunk.Err() != nil {
			return false
		}
		if cold {
			expectedCold++
			return true
		}
		stamp := c.vertexHLC[key]
		if cache.IsLiveAt(expiry, now) {
			chunk.Check(rows.PutVertex(chunk, chunk.ID(), key, graphstore.Vertex[T]{Value: value, Expiration: expiry, HLC: stamp}))
		} else {
			chunk.Check(c.stageStorageGenerationExpiryBarrier(rows, chunk, source, key, stamp))
		}
		return chunk.Err() == nil
	})
	if err := chunk.Err(); err != nil {
		return err
	}
	selectCold := func(key S) bool {
		if c.pendingVertexAbsenceLocked(key) != nil {
			return false
		}
		_, _, present, cold := c.vertices.PeekResident(key)
		return sparse && !present || cold
	}
	var reclaimed time.Time
	seenCold, seenOmitted := 0, 0
	for raw, err := range c.storage.rows.VerifiedVertexBytesMatching(ctx, source.Snapshot, source.Generation, selectCold) {
		if err != nil {
			return c.onlineStorageError(ctx, err)
		}
		_, expiry, present, _ := c.vertices.PeekResident(raw.Key)
		if present {
			if !expiry.Equal(raw.Vertex.Expiration) {
				return c.storage.fence(fmt.Errorf("%w: cold Vertex deadline changed", graphstore.ErrInvalidRow))
			}
			seenCold++
		} else {
			if !c.isolatedVertexLocked(raw.Key) {
				if err := c.checkConnectedSnapshotExportVertexLocked(ctx, source, raw, exactSparseBase); err != nil {
					return err
				}
			}
			seenOmitted++
		}
		if !cache.IsLiveAt(raw.Vertex.Expiration, now) {
			if raw.Vertex.Expiration.After(reclaimed) {
				reclaimed = raw.Vertex.Expiration
			}
			chunk.Check(c.stageStorageGenerationExpiryBarrier(rows, chunk, source, raw.Key, raw.Vertex.HLC))
		} else {
			value, err := c.storage.rows.DecodeVertexBytes(raw.Key, raw.Vertex)
			if err != nil {
				return c.storage.fence(err)
			}
			chunk.Check(rows.PutVertex(chunk, chunk.ID(), raw.Key, value))
		}
		if err := chunk.Err(); err != nil {
			return err
		}
	}
	if seenCold != expectedCold || seenOmitted != omitted {
		return c.storage.fence(fmt.Errorf("%w: committed cold Vertex rows disagree with the applied census", graphstore.ErrInvalidRow))
	}
	return c.writeStorageGenerationVertexExpiryWatermark(ctx, chunk, source, reclaimed)
}

// Edge-floor-only replay preserves the checked Vertex base. Normalize elapsed
// Vertices directly into the hidden generation without allocating descriptors.
func (c *GraphCache[S, T]) writeStorageGenerationReplayVertexBase(ctx context.Context, rows *graphstore.Rows[S, T],
	chunk *graphstore.GenerationBatch, source *graphstore.ReadView, now time.Time,
) error {
	var count int
	var reclaimed time.Time
	for row, err := range c.storage.rows.Recovery(source.Rows()).Vertices(ctx) {
		if err != nil {
			return c.onlineStorageError(ctx, err)
		}
		count++
		if cache.IsLiveAt(row.Vertex.Expiration, now) {
			chunk.Check(rows.PutVertex(chunk, chunk.ID(), row.Key, row.Vertex))
		} else {
			if row.Vertex.Expiration.After(reclaimed) {
				reclaimed = row.Vertex.Expiration
			}
			chunk.Check(c.stageStorageGenerationExpiryBarrier(rows, chunk, source, row.Key, row.Vertex.HLC))
		}
		if err := chunk.Err(); err != nil {
			return err
		}
	}
	if count != c.vertexCountLocked() {
		return c.storage.fence(fmt.Errorf("%w: replay Vertex base differs from its applied census", graphstore.ErrInvalidRow))
	}
	return c.writeStorageGenerationVertexExpiryWatermark(ctx, chunk, source, reclaimed)
}

func (c *GraphCache[S, T]) writeStorageGenerationVertexExpiryWatermark(ctx context.Context,
	chunk *graphstore.GenerationBatch, source *graphstore.ReadView, reclaimed time.Time,
) error {
	inherited, err := graphstore.VertexExpiryWatermark(ctx, source.Snapshot, source.Generation)
	if err != nil {
		return c.onlineStorageError(ctx, err)
	}
	if inherited.After(reclaimed) {
		reclaimed = inherited
	}
	if reclaimed.IsZero() {
		return ctx.Err()
	}
	return graphstore.StageVertexExpiryWatermark(ctx, source.Snapshot, chunk, chunk.ID(), reclaimed)
}

func (c *GraphCache[S, T]) stageStorageGenerationExpiryBarrier(rows *graphstore.Rows[S, T], chunk *graphstore.GenerationBatch, source *graphstore.ReadView, key S, stamp hlc.Timestamp) error {
	if stamp == (hlc.Timestamp{}) {
		return nil
	}
	prior, err := c.appliedVertexBarrierFromCutLocked(source, key)
	if err != nil || prior.HLC != (hlc.Timestamp{}) && !prior.HLC.Less(stamp) {
		return err
	}
	return rows.PutFloor(chunk, chunk.ID(), graphstore.FloorKey[S]{Kind: graphstore.VertexBarrier, Key: key}, graphstore.Floor{HLC: stamp})
}

func (c *GraphCache[S, T]) writeStorageGenerationVertices(ctx context.Context, rows *graphstore.Rows[S, T], chunk *graphstore.GenerationBatch, source *graphstore.ReadView, now time.Time, exactSparseBase bool) error {
	liveCold := 0
	c.vertices.RangeResidentAt(now, func(key S, value T, expiry time.Time, cold bool) bool {
		if err := ctx.Err(); err != nil {
			chunk.Check(err)
			return false
		}
		if cold {
			liveCold++
		} else {
			vertex := graphstore.Vertex[T]{Value: value, Expiration: expiry, HLC: c.vertexHLC[key]}
			chunk.Check(rows.PutVertex(chunk, chunk.ID(), key, vertex))
		}
		return chunk.Err() == nil
	})
	sparse := c.storage.readsOmittedVertexSlots()
	if err := chunk.Err(); err != nil || liveCold == 0 && !sparse {
		return err
	}
	if source == nil {
		return graphstore.ErrInvalidRow
	}
	if sparse {
		omitted := c.vertexCountLocked() - c.vertices.Count()
		if omitted < 0 {
			return c.storage.fence(fmt.Errorf("%w: Vertex residency exceeds the applied census", graphstore.ErrInvalidRow))
		}
		// Omitted vertices are permanent and the applied count already
		// excludes exact pending removals.
		liveCold += omitted
	}

	// Warm replacements and new Vertices were written above. An exact
	// pending Delete suppresses its original row, including when its
	// descriptor was omitted before the Delete.
	selectCold := func(key S) bool {
		if c.pendingVertexAbsenceLocked(key) != nil {
			return false
		}
		_, expiry, present, cold := c.vertices.PeekResident(key)
		if !present {
			return sparse
		}
		return cold && cache.IsLiveAt(expiry, now)
	}
	copiedCold := 0
	for raw, err := range c.storage.rows.VerifiedVertexBytesMatching(ctx, source.Snapshot, source.Generation, selectCold) {
		if err != nil {
			return c.onlineStorageError(ctx, err)
		}
		_, expiry, present, _ := c.vertices.PeekResident(raw.Key)
		if present && !raw.Vertex.Expiration.Equal(expiry) {
			return c.storage.fence(fmt.Errorf("%w: cold Vertex deadline changed", graphstore.ErrInvalidRow))
		}
		if !present && !c.permanentIsolatedVertexLocked(raw.Key, raw.Vertex.Expiration) {
			if err := c.checkConnectedSnapshotExportVertexLocked(ctx, source, raw, exactSparseBase); err != nil {
				return err
			}
		}
		vertex, err := c.storage.rows.DecodeVertexBytes(raw.Key, raw.Vertex)
		if err != nil {
			return c.storage.fence(err)
		}
		chunk.Check(rows.PutVertex(chunk, chunk.ID(), raw.Key, vertex))
		if err := chunk.Err(); err != nil {
			return err
		}
		copiedCold++
	}
	// The verified primary/projection walk emits each physical key once.
	// The applied count also catches a missing pair or an unowned old row
	// for which no descriptor is available to cross-check the lookup.
	if copiedCold != liveCold {
		return c.storage.fence(fmt.Errorf("%w: committed cold Vertex rows disagree with the applied census", graphstore.ErrInvalidRow))
	}
	return ctx.Err()
}

func (c *GraphCache[S, T]) checkConnectedSnapshotExportVertexLocked(
	ctx context.Context, source *graphstore.ReadView, raw graphstore.VertexEntry[S, []byte], exactSparseBase bool,
) error {
	if !raw.Vertex.Expiration.IsZero() || c.isolatedVertexLocked(raw.Key) {
		return c.storage.fence(fmt.Errorf("%w: ineligible omitted Vertex descriptor", graphstore.ErrInvalidRow))
	}
	if !exactSparseBase {
		return graphstore.ErrGenerationChanged
	}
	err := c.checkOmittedConnectedSnapshotVertexLocked(ctx, source, raw.Key, raw.Vertex)
	if err != nil && !errors.Is(err, graphstore.ErrGenerationChanged) {
		return c.onlineStorageError(ctx, err)
	}
	return err
}

// streamColdEdge copies a pinned bucket one Source at a time. The destination
// remains hidden even when one bucket needs several durable staging chunks.
func (s *storageResidency[S, T]) streamColdEdge(ctx context.Context, chunk *graphstore.GenerationBatch, rows *graphstore.Rows[S, T], source *graphstore.ReadView, key graphstore.EdgeKey[S], edge graphstore.Edge, now time.Time, reader weightReader, ordered bool) error {
	stored, found, err := s.rows.GetEdge(source.Snapshot, source.Generation, key)
	if err != nil {
		return err
	}
	matches := found && stored == edge
	switch pending := reader.(type) {
	case *pendingStoredEdgeReader[S, T]:
		matches = matches || !found && pending.created
		if pending.reset != nil {
			matches = found && edge == pending.reset.after.header
		}
	case *pendingStoredResetReader[S, T]:
		matches = found && edge == pending.after
	}
	if !matches {
		return graphstore.ErrInvalidRow
	}
	if pending, ok := reader.(interface {
		visitPinned(context.Context, *graphstore.ReadView, graphstore.Edge, bool, func(graphstore.SourceID, graphstore.Source) error) error
	}); ok {
		// Copy the applied postimage, including Sources whose deadlines have
		// elapsed since application. This matches the resident dirty-bucket path.
		err := pending.visitPinned(ctx, source, stored, found, func(id graphstore.SourceID, value graphstore.Source) error {
			chunk.Check(rows.ReplaceSource(chunk, chunk.ID(), key, id, nil, &value))
			return chunk.Err()
		})
		if chunk.Err() != nil {
			return nil // The destination, not the source storage, owns this failure.
		}
		if err != nil {
			return err
		}
		chunk.Check(rows.PutEdge(chunk, chunk.ID(), key, edge))
		return nil
	}
	stage := func(id graphstore.SourceID, value graphstore.Source) error {
		if cache.IsLiveAt(value.Expiration, now) {
			chunk.Check(rows.ReplaceSource(chunk, chunk.ID(), key, id, nil, &value))
		}
		return chunk.Err()
	}
	if ordered {
		err := s.rows.VisitOrderedEdgeSources(ctx, source, key, stored, stage)
		if chunk.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
	} else {
		for row, err := range s.rows.Sources(ctx, source.Snapshot, source.Generation, key) {
			if err != nil {
				return err
			}
			if row.ID.Ordinal > stored.LastOrdinal {
				return graphstore.ErrInvalidRow
			}
			if err := stage(row.ID, row.Source); err != nil {
				return nil
			}
		}
	}
	chunk.Check(rows.PutEdge(chunk, chunk.ID(), key, edge))
	return nil
}
