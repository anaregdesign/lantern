package graphcache

import (
	"context"
	"time"

	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
)

type appliedEdgeKind uint8

const (
	// The current complete topology establishes absence when neither a
	// bucket nor a scoped terminal owner claims this key.
	appliedEdgeMissing appliedEdgeKind = iota
	appliedEdgeCold
	appliedEdgeDirty
	appliedEdgeOwnedAbsence
)

type appliedEdgePreimage struct {
	edgeCausalPreimage
	kind           appliedEdgeKind
	summary        graph.EdgeSummary
	summaryInvalid bool
}

// edgeCausalPreimage is the predecessor for a single Edge edit. Its header
// includes the Source ordinal and distinguishes a zero HLC from absence.
type edgeCausalPreimage struct {
	present   bool
	header    graphstore.Edge
	barrier   hlc.Timestamp
	tombstone tombstoneEntry
}

func (p edgeCausalPreimage) state() causalState {
	return causalState{watermark: p.header.HLC, hasWatermark: p.present, barrier: p.barrier, tombstone: p.tombstone}
}

func (p edgeCausalPreimage) equal(other edgeCausalPreimage) bool {
	return p.present == other.present && p.header == other.header && p.barrier == other.barrier &&
		p.tombstone.matchesFloor(other.tombstone.floor())
}

func (p edgeCausalPreimage) matchesNormalized(committed edgeCausalPreimage, now time.Time) bool {
	// Snapshot normalization can drop an elapsed D4 before physical cleanup.
	if p.tombstone.ts == (hlc.Timestamp{}) && !committed.tombstone.expiration.After(now) {
		committed.tombstone = tombstoneEntry{}
	}
	return p.equal(committed)
}

type edgeCausalOverlay struct {
	before, after edgeCausalPreimage
}

func (p edgeCausalPreimage) retireBucket() edgeCausalOverlay {
	after := p
	if p.header.HLC != (hlc.Timestamp{}) && (after.barrier == (hlc.Timestamp{}) || after.barrier.Less(p.header.HLC)) {
		after.barrier = p.header.HLC
	}
	after.present, after.header = false, graphstore.Edge{}
	return edgeCausalOverlay{before: p, after: after}
}

// applyEdgeCausalOverlayLocked installs the accepted floors and accounts for
// the union with the bucket HLC after the caller edits the bucket.
func (c *GraphCache[S, T]) applyEdgeCausalOverlayLocked(key EdgeKey[S], overlay edgeCausalOverlay) {
	before, after := overlay.before, overlay.after
	if before.barrier != after.barrier {
		if after.barrier == (hlc.Timestamp{}) {
			delete(c.edgeCausalBarriers, key)
			if len(c.edgeCausalBarriers) == 0 {
				c.edgeCausalBarriers = nil
			}
		} else {
			if c.edgeCausalBarriers == nil {
				c.edgeCausalBarriers = make(map[EdgeKey[S]]hlc.Timestamp)
			}
			c.edgeCausalBarriers[key] = after.barrier
		}
	}
	if !before.tombstone.matchesFloor(after.tombstone.floor()) {
		if after.tombstone.ts == (hlc.Timestamp{}) {
			c.edgeTombstoneDeadlines.remove(key)
		} else {
			c.edgeTombstoneDeadlines.upsert(key, after.tombstone.expiration, after.tombstone.ts)
		}
		c.accountEdgeTombstoneDeadlineLocked(key, before.tombstone.expiration, after.tombstone.expiration)
	}
	c.updateEdgeCausalIdentityLocked(key, before.state().hasEdgeCausalIdentity(), after.state().hasEdgeCausalIdentity())
}

func stageEdgeCausalFloors[S comparable, T any](
	rows *graphstore.Rows[S, T], batch graphstore.Writer, generation uint64, edge graphstore.EdgeKey[S], overlay edgeCausalOverlay,
) error {
	before, after := overlay.before, overlay.after
	key := graphstore.FloorKey[S]{Kind: graphstore.EdgeBarrier, Tail: edge.Tail, Head: edge.Head}
	if before.barrier != after.barrier {
		if err := storeFloor(rows, batch, generation, key, tombstoneEntry{ts: after.barrier}); err != nil {
			return err
		}
	}
	if !before.tombstone.matchesFloor(after.tombstone.floor()) {
		key.Kind = graphstore.EdgeTombstone
		return storeFloor(rows, batch, generation, key, after.tombstone)
	}
	return nil
}

func (c *GraphCache[S, T]) appliedEdgeCausalPreimageLocked(key EdgeKey[S], header graphstore.Edge, present bool) edgeCausalPreimage {
	tombstone, _ := c.edgeTombstoneLocked(key)
	return edgeCausalPreimage{
		present: present, header: header, barrier: c.edgeCausalBarriers[key], tombstone: tombstone,
	}
}

func edgeBucketHeader(bucket *weight) graphstore.Edge {
	bucket.mu.Lock()
	defer bucket.mu.Unlock()
	return graphstore.Edge{HLC: bucket.lastHLC, LastOrdinal: bucket.lastOrdinal}
}

// Take the resident witness before comparing it with a committed view. The
// cache lock keeps the adjacency and owner fixed. The bucket lock stabilizes
// its fold and journal, which ordinary readers can also access.
func (c *GraphCache[S, T]) appliedEdgePreimageLocked(key EdgeKey[S], bucket *weight) appliedEdgePreimage {
	if c.storage != nil && c.storage.detachedReset(graphstore.EdgeKey[S](key)) != nil {
		return appliedEdgePreimage{kind: appliedEdgeOwnedAbsence}
	}
	if bucket == nil {
		return appliedEdgePreimage{kind: appliedEdgeMissing, edgeCausalPreimage: c.appliedEdgeCausalPreimageLocked(key, graphstore.Edge{}, false)}
	}
	bucket.mu.Lock()
	defer bucket.mu.Unlock()
	if !bucket.cold || bucket.changes != nil {
		return appliedEdgePreimage{kind: appliedEdgeDirty}
	}
	return appliedEdgePreimage{
		kind:               appliedEdgeCold,
		edgeCausalPreimage: c.appliedEdgeCausalPreimageLocked(key, graphstore.Edge{HLC: bucket.lastHLC, LastOrdinal: bucket.lastOrdinal}, true),
		summary:            bucket.fold,
		summaryInvalid:     bucket.storedSummaryInvalid,
	}
}

func (p appliedEdgePreimage) agreesWithCommitted(header graphstore.Edge, present bool) bool {
	if !present {
		return p.kind == appliedEdgeMissing
	}
	return p.kind == appliedEdgeCold && p.header == header
}

func readStoredEdgeCausalPreimage[S comparable, T any](ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, key graphstore.EdgeKey[S]) (edgeCausalPreimage, error) {
	header, present, err := rows.GetEdge(view.Snapshot, view.Generation, key)
	if err != nil {
		return edgeCausalPreimage{}, err
	}
	return readStoredEdgeCausalFloors(ctx, rows, view, key, header, present)
}

func readStoredEdgeCausalFloors[S comparable, T any](
	ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, key graphstore.EdgeKey[S], header graphstore.Edge, present bool,
) (edgeCausalPreimage, error) {
	floors, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), key)
	if err != nil {
		return edgeCausalPreimage{}, err
	}
	return edgeCausalPreimage{
		header:    header,
		present:   present,
		barrier:   floors.Barrier,
		tombstone: tombstoneEntry{ts: floors.Tombstone.HLC, expiration: floors.Tombstone.Expiration},
	}, nil
}

func (s causalState) hasEdgeCausalIdentity() bool {
	return s.watermark != (hlc.Timestamp{}) || s.barrier != (hlc.Timestamp{}) || s.tombstone.ts != (hlc.Timestamp{})
}
