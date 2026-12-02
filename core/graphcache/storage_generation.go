package graphcache

import (
	"context"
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
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.publicationGate != nil {
		c.publicationGate.Lock()
		defer c.publicationGate.Unlock()
	} else {
		c.edges.pinWeights()
		defer c.edges.unpinWeights()
	}
	var source *graphstore.ReadView
	if c.storage != nil {
		var err error
		source, err = c.storage.read()
		if err != nil {
			return c.storage.fence(err)
		}
		defer source.Close()
	}
	chunk := target.NewBatch(ctx, 512, 4<<20)
	g := target.ID()
	now := c.applicationTime()
	absence := c.pendingVertexAbsenceLocked()
	if absence != nil {
		if err := absence.checkPinned(ctx, source); err != nil {
			return err
		}
	}
	c.migrateExpiredVertexHLCToBarriersLocked(now, source)
	if err := c.StorageError(); err != nil {
		return err
	}
	if err := c.writeStorageGenerationVertices(ctx, rows, chunk, source, now); err != nil {
		return err
	}
	c.edges.rangeBuckets(func(tail, head S, w *weight) bool {
		if chunk.Err() != nil {
			return false
		}
		key := graphstore.EdgeKey[S]{Tail: tail, Head: head}
		edge := graphstore.Edge{}
		w.mu.Lock()
		if source != nil && w.cold {
			edge.HLC, edge.LastOrdinal = w.lastHLC, w.lastOrdinal
			reader := w.reader
			w.mu.Unlock()
			err := c.storage.streamColdEdge(ctx, chunk, rows, source, key, edge, now, reader)
			if err != nil && err != ctx.Err() {
				err = c.storage.fence(err)
			}
			chunk.Check(err)
			return chunk.Err() == nil
		}
		edge.HLC, edge.LastOrdinal = w.lastHLC, w.lastOrdinal
		for _, v := range w.values {
			if chunk.Err() != nil {
				break
			}
			row := v.sourceEntry()
			chunk.Check(rows.ReplaceSource(chunk, g, key, row.ID, nil, &row.Source))
		}
		w.mu.Unlock()
		chunk.Check(rows.PutEdge(chunk, g, key, edge))
		return chunk.Err() == nil
	})
	if err := c.visitVertexBarriersLocked(ctx, source, func(k S, ts hlc.Timestamp) error {
		if err := chunk.Err(); err != nil {
			return err
		}
		return rows.PutFloor(chunk, g, graphstore.FloorKey[S]{Kind: graphstore.VertexBarrier, Key: k}, graphstore.Floor{HLC: ts})
	}); err != nil {
		return err
	}
	for k, ts := range c.edgeCausalBarriers {
		if chunk.Err() != nil {
			return chunk.Err()
		}
		chunk.Check(rows.PutFloor(chunk, g, graphstore.FloorKey[S]{Kind: graphstore.EdgeBarrier, Tail: k.Tail, Head: k.Head}, graphstore.Floor{HLC: ts}))
	}
	if err := c.visitVertexTombstonesLocked(ctx, source, func(k S, t tombstoneEntry) error {
		if err := chunk.Err(); err != nil {
			return err
		}
		if t.expiration.After(now) {
			return rows.PutFloor(chunk, g, graphstore.FloorKey[S]{Kind: graphstore.VertexTombstone, Key: k}, t.floor())
		}
		return nil
	}); err != nil {
		return err
	}
	for k, t := range c.edgeTombstones {
		if chunk.Err() != nil {
			return chunk.Err()
		}
		if t.expiration.After(now) {
			chunk.Check(rows.PutFloor(chunk, g, graphstore.FloorKey[S]{Kind: graphstore.EdgeTombstone, Tail: k.Tail, Head: k.Head}, graphstore.Floor{HLC: t.ts, Expiration: t.expiration}))
		}
	}
	for k, t := range c.edgeContributionTombstones {
		if chunk.Err() != nil {
			return chunk.Err()
		}
		if t.expiration.After(now) {
			chunk.Check(rows.PutFloor(chunk, g, graphstore.FloorKey[S]{Kind: graphstore.ContributionTombstone, Tail: k.Tail, Head: k.Head, ContribID: k.ContribID}, graphstore.Floor{HLC: t.ts, Expiration: t.expiration}))
		}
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

func (c *GraphCache[S, T]) writeStorageGenerationVertices(ctx context.Context, rows *graphstore.Rows[S, T], chunk *graphstore.GenerationBatch, source *graphstore.ReadView, now time.Time) error {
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
	if err := chunk.Err(); err != nil || liveCold == 0 {
		return err
	}
	if source == nil {
		return graphstore.ErrInvalidRow
	}

	// A missing slot can be an applied Delete, even without a floor.
	// Warm replacements and new Vertices were written above.
	selectCold := func(key S) bool {
		_, expiry, present, cold := c.vertices.PeekResident(key)
		return present && cold && !c.pendingVertexAbsenceLocked().owns(key) && cache.IsLiveAt(expiry, now)
	}
	copiedCold := 0
	for raw, err := range c.storage.rows.VerifiedVertexBytesMatching(ctx, source.Snapshot, source.Generation, selectCold) {
		if err != nil {
			return c.onlineStorageError(ctx, err)
		}
		_, expiry, _, _ := c.vertices.PeekResident(raw.Key)
		if !raw.Vertex.Expiration.Equal(expiry) {
			return c.storage.fence(fmt.Errorf("%w: cold Vertex deadline changed", graphstore.ErrInvalidRow))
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
	// The verified scan emits each physical key once, and the key codec is
	// reversible. Counting the matched cold slots also catches missing rows.
	if copiedCold != liveCold {
		return c.storage.fence(fmt.Errorf("%w: missing committed row for a live cold Vertex", graphstore.ErrInvalidRow))
	}
	return ctx.Err()
}

// streamColdEdge copies a pinned bucket one Source at a time. The destination
// remains hidden even when one bucket needs several durable staging chunks.
func (s *storageResidency[S, T]) streamColdEdge(ctx context.Context, chunk *graphstore.GenerationBatch, rows *graphstore.Rows[S, T], source *graphstore.ReadView, key graphstore.EdgeKey[S], edge graphstore.Edge, now time.Time, reader weightReader) error {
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
	for row, err := range s.rows.Sources(ctx, source.Snapshot, source.Generation, key) {
		if err != nil {
			return err
		}
		if row.ID.Ordinal > stored.LastOrdinal {
			return graphstore.ErrInvalidRow
		}
		if cache.IsLiveAt(row.Source.Expiration, now) {
			chunk.Check(rows.ReplaceSource(chunk, chunk.ID(), key, row.ID, nil, &row.Source))
			if chunk.Err() != nil {
				return nil
			}
		}
	}
	chunk.Check(rows.PutEdge(chunk, chunk.ID(), key, edge))
	return nil
}
