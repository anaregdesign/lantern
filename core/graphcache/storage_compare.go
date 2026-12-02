package graphcache

import (
	"bytes"
	"context"
	"errors"
	"math"
	"time"

	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
)

// MatchesStorageGeneration verifies the complete retained graph against a
// pinned cut before retrying a failed Snapshot. A deadline can pass while the
// attempt is faulted; elapsed rows still participate until GC has committed
// their removal. This check never compacts, hydrates or changes the graph.
func (c *GraphCache[S, T]) MatchesStorageGeneration(ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView) (bool, error) {
	return c.matchesStorageGeneration(ctx, rows, view, false, nil)
}

// MatchesCleanStorageGeneration verifies a clean applied view for direct
// Snapshot staging. The ordered Edge proof uses constant Source workspace
// regardless of the largest retained bucket.
func (c *GraphCache[S, T]) MatchesCleanStorageGeneration(ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView) (bool, error) {
	return c.matchesStorageGeneration(ctx, rows, view, true, nil)
}

func (c *GraphCache[S, T]) matchesStorageGeneration(ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, clean bool, adds map[EdgeContributionKey[S]]StoredEdgeAddSnapshotSource[S, T]) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if view == nil || rows == nil {
		return false, errors.New("graphcache: missing storage comparison cut")
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.publicationGate != nil {
		c.publicationGate.Lock()
		defer c.publicationGate.Unlock()
	}
	if err := c.StorageError(); err != nil {
		return false, err
	}
	if clean && (c.storage == nil || view.Database() != c.storage.db) {
		return false, nil
	}
	if c.storage != nil && c.storage.hasDetachedReset.Load() {
		// An absent Edge after its Delete commits still has an applied
		// original owner to repair, even when its visible graph matches.
		return false, nil
	}
	var vertices, clocks int
	for row, err := range rows.VerifiedVertexBytes(ctx, view.Snapshot, view.Generation) {
		if err != nil {
			return false, err
		}
		value, expiry, present, cold := c.vertices.PeekResident(row.Key)
		if !present || !expiry.Equal(row.Vertex.Expiration) || c.vertexHLC[row.Key] != row.Vertex.HLC {
			return false, nil
		}
		if !cold {
			if equal, err := rows.ValueMatches(value, row.Vertex.Value); !equal || err != nil {
				return false, err
			}
		}
		vertices++
		if row.Vertex.HLC != (hlc.Timestamp{}) {
			clocks++
		}
	}
	if vertices != c.vertices.Count() || clocks != len(c.vertexHLC) {
		return false, nil
	}

	var matched bool
	var err error
	if clean {
		matched, err = c.matchesCleanStorageEdges(ctx, rows, view, adds)
	} else {
		matched, err = c.matchesStorageEdges(ctx, rows, view)
	}
	if err != nil || !matched {
		return false, err
	}

	var floors int
	for row, err := range rows.Floors(ctx, view.Snapshot, view.Generation) {
		if err != nil {
			return false, err
		}
		expected, ok := c.retainedFloor(row.Key)
		if !ok || expected.ts != row.Floor.HLC || !expected.expiration.Equal(row.Floor.Expiration) {
			return false, nil
		}
		floors++
	}
	if floors != len(c.vertexCausalBarriers)+len(c.edgeCausalBarriers)+len(c.vertexTombstones)+len(c.edgeTombstones)+len(c.edgeContributionTombstones) {
		return false, nil
	}
	// Nonresident payloads belong to the active durable revision. A retired
	// generation, a superseded same-generation read cut or a different DB
	// cannot vouch for those descriptors.
	if c.storage != nil {
		if view.Database() != c.storage.db {
			return false, nil
		}
		current, err := c.storage.db.Read()
		if err != nil {
			return false, err
		}
		same := current.Generation == view.Generation && current.Revision == view.Revision
		if err := current.Close(); err != nil || !same {
			return false, err
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return true, nil
}

func (c *GraphCache[S, T]) matchesCleanStorageEdges(ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, adds map[EdgeContributionKey[S]]StoredEdgeAddSnapshotSource[S, T]) (bool, error) {
	recovery := rows.Recovery(view.Rows())
	ordered, err := recovery.HasSourceOrder()
	if err != nil || !ordered {
		return false, err
	}
	for key, add := range adds {
		if add.owner == nil || add.owner.cache != c || add.owner.storage != c.storage || view.Lineage() != add.owner.lineage {
			return false, nil
		}
		actualKey, source, _ := add.Source()
		if actualKey.Tail != key.Tail || actualKey.Head != key.Head || source.ID.ContribID != key.ContribID {
			return false, nil
		}
	}
	matchedAdds := 0
	var edges int
	for row, err := range recovery.Edges(ctx, time.Time{}) {
		if err != nil {
			return false, err
		}
		bucket := c.edges.bucket(row.Key.Tail, row.Key.Head)
		if bucket == nil {
			return false, nil
		}
		bucket.mu.Lock()
		reader, cold := bucket.reader.(*storedEdgeReader[S, T])
		matches := bucket.cold && cold && reader.store == c.storage && reader.key == row.Key && len(bucket.changes) == 0 &&
			bucket.lastHLC == row.Edge.HLC && bucket.lastOrdinal == row.Edge.LastOrdinal && bucket.stored.Count == row.Retained.Count &&
			(bucket.storedSummaryInvalid || matchesStoredSummary(bucket.stored, row.Retained))
		if pending, dirty := bucket.reader.(*pendingStoredEdgeReader[S, T]); dirty && len(adds) != 0 {
			matches, err = c.matchesSnapshotAddBucket(ctx, rows, view, row, bucket, pending, adds)
			matchedAdds += len(pending.sources)
		}
		bucket.mu.Unlock()
		if err != nil || !matches {
			return false, err
		}
		edges++
	}
	return edges == c.edges.count() && matchedAdds == len(adds), nil
}

// The caller holds the bucket and graph locks. A trailing ordered suffix on
// a permanent bucket lets the retained fold reuse the verified summary.
// Snapshot staging evaluates Source liveness separately at its frozen time.
func (c *GraphCache[S, T]) matchesSnapshotAddBucket(ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView,
	row graphstore.EdgeRecoverySummary[S], bucket *weight, pending *pendingStoredEdgeReader[S, T],
	adds map[EdgeContributionKey[S]]StoredEdgeAddSnapshotSource[S, T],
) (bool, error) {
	if !bucket.cold || pending.base.store != c.storage || pending.base.key != row.Key ||
		pending.generation != view.Generation || pending.lineage != view.Lineage() || pending.revision > view.Revision ||
		pending.reset != nil || pending.resetPending || pending.pruneExpired || pending.expiryOwner != nil ||
		pending.created || pending.sharedHeader || pending.header != row.Edge ||
		bucket.lastHLC != row.Edge.HLC || bucket.lastOrdinal != row.Edge.LastOrdinal ||
		len(pending.sources) == 0 || len(pending.sources) != len(bucket.changes) ||
		row.Retained.Count == 0 || !row.Retained.Earliest.IsZero() {
		return false, nil
	}
	first := pending.sources[0]
	tail, err := rows.SourceFollowsBucket(ctx, view, row.Key, first.ID, first.Source.HLC)
	if err != nil || !tail {
		return false, err
	}
	expected := row.Retained
	for i, edit := range pending.sources {
		if i != 0 {
			prev := pending.sources[i-1]
			if edit.Source.HLC.Less(prev.Source.HLC) ||
				(edit.Source.HLC == prev.Source.HLC && bytes.Compare(prev.ID.ContribID[:], edit.ID.ContribID[:]) >= 0) {
				return false, nil
			}
		}
		add, ok := adds[EdgeContributionKey[S]{Tail: row.Key.Tail, Head: row.Key.Head, ContribID: edit.ID.ContribID}]
		if !ok || !add.owner.matches(edit) || !add.MatchesHeader(row.Edge) {
			return false, nil
		}
		_, source, requestIndex := add.Source()
		if edit.requestIndex != requestIndex {
			return false, nil
		}
		change, found := bucket.changes[source.ID]
		if edit.ID != source.ID || !edit.Source.Equal(source.Source) || edit.before != nil ||
			!found || change.deleted || !change.source.Equal(source.Source) {
			return false, nil
		}
		if _, found, err := rows.GetSource(view.Snapshot, view.Generation, row.Key, source.ID); err != nil || found {
			return false, err
		}
		expected.AddSource(source.Source.Weight, source.Source.Expiration, true)
	}
	return bucket.stored.Count == expected.Count && (bucket.storedSummaryInvalid || matchesStoredSummary(bucket.stored, expected)), nil
}

func (c *GraphCache[S, T]) matchesStorageEdges(ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView) (bool, error) {
	var edges int
	var scratch []graphstore.SourceEntry
	for row, err := range rows.EdgeBuckets(ctx, view.Snapshot, view.Generation, "") {
		if err != nil {
			return false, err
		}
		bucket := c.edges.bucket(row.Key.Tail, row.Key.Head)
		if bucket == nil || !matchesStorageWeight(bucket, row, &scratch) {
			return false, nil
		}
		edges++
	}
	return edges == c.edges.count(), nil
}

func matchesStorageWeight[K comparable](w *weight, row graphstore.EdgeBucket[K], scratch *[]graphstore.SourceEntry) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	edge, sources := row.Edge, row.Sources
	if w.lastHLC != edge.HLC || w.lastOrdinal != edge.LastOrdinal {
		return false
	}
	want := len(sources)
	if w.cold {
		if w.stored.Count != want {
			return false
		}
		if len(w.changes) > 0 {
			matched := 0
			for _, source := range sources {
				if pending, ok := w.changes[source.ID]; ok {
					if pending.deleted || !source.Source.Equal(pending.source) {
						return false
					}
					matched++
				}
			}
			if matched != len(w.changes) {
				return false
			}
		}
		// Online reclamation can invalidate a derived summary without
		// retaining a second copy of the bucket. The outer comparison
		// also verifies that this is the active committed storage cut.
		if w.storedSummaryInvalid {
			return true
		}
		summary, folded := row.RetainedSummary(*scratch)
		*scratch = folded
		return matchesStoredSummary(w.stored, summary)
	}
	if len(w.values) != want {
		return false
	}
	// Hot rows may have been changed by the failed attempt. Their causal
	// fold order differs from their physical order, so match by source ID.
	retained := make(map[graphstore.SourceID]graphstore.Source, want)
	for _, item := range sources {
		retained[item.ID] = item.Source
	}
	for _, v := range w.values {
		entry := v.sourceEntry()
		if stored, ok := retained[entry.ID]; !ok || !entry.Source.Equal(stored) {
			return false
		}
		delete(retained, entry.ID)
	}
	return len(retained) == 0
}

func matchesStoredSummary(cached, summary graph.EdgeSummary) bool {
	sameWeight := cached.Weight == summary.Weight || math.IsNaN(float64(cached.Weight)) && math.IsNaN(float64(summary.Weight))
	return sameWeight && cached.Explicit == summary.Explicit && cached.Permanent == summary.Permanent &&
		cached.Earliest.Equal(summary.Earliest) && cached.Latest.Equal(summary.Latest)
}

func (c *GraphCache[S, T]) retainedFloor(k graphstore.FloorKey[S]) (tombstoneEntry, bool) {
	edge := EdgeKey[S]{Tail: k.Tail, Head: k.Head}
	switch k.Kind {
	case graphstore.VertexBarrier:
		ts, ok := c.vertexCausalBarriers[k.Key]
		return tombstoneEntry{ts: ts}, ok
	case graphstore.EdgeBarrier:
		ts, ok := c.edgeCausalBarriers[edge]
		return tombstoneEntry{ts: ts}, ok
	case graphstore.VertexTombstone:
		v, ok := c.vertexTombstones[k.Key]
		return v, ok
	case graphstore.EdgeTombstone:
		v, ok := c.edgeTombstones[edge]
		return v, ok
	case graphstore.ContributionTombstone:
		v, ok := c.edgeContributionTombstones[EdgeContributionKey[S]{Tail: k.Tail, Head: k.Head, ContribID: k.ContribID}]
		return v, ok
	}
	return tombstoneEntry{}, false
}
