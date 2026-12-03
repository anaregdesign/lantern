package graphcache

import (
	"context"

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
	kind           appliedEdgeKind
	header         graphstore.Edge
	summary        graph.EdgeSummary
	summaryInvalid bool
}

// Take the resident witness before comparing it with a committed view. The
// cache lock keeps the adjacency and owner fixed. The bucket lock stabilizes
// its fold and journal, which ordinary readers can also access.
func (c *GraphCache[S, T]) appliedEdgePreimageLocked(key EdgeKey[S], bucket *weight) appliedEdgePreimage {
	if c.storage.detachedReset(graphstore.EdgeKey[S](key)) != nil {
		return appliedEdgePreimage{kind: appliedEdgeOwnedAbsence}
	}
	if bucket == nil {
		return appliedEdgePreimage{kind: appliedEdgeMissing}
	}
	bucket.mu.Lock()
	defer bucket.mu.Unlock()
	if !bucket.cold || bucket.changes != nil {
		return appliedEdgePreimage{kind: appliedEdgeDirty}
	}
	return appliedEdgePreimage{
		kind:           appliedEdgeCold,
		header:         graphstore.Edge{HLC: bucket.lastHLC, LastOrdinal: bucket.lastOrdinal},
		summary:        bucket.fold,
		summaryInvalid: bucket.storedSummaryInvalid,
	}
}

func (p appliedEdgePreimage) agreesWithCommitted(header graphstore.Edge, present bool) bool {
	if !present {
		return p.kind == appliedEdgeMissing
	}
	return p.kind == appliedEdgeCold && p.header == header
}

func readStoredEdgeCausalState[S comparable, T any](ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, key graphstore.EdgeKey[S], edge graphstore.Edge) (causalState, error) {
	floors, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), key)
	if err != nil {
		return causalState{}, err
	}
	return causalState{
		watermark: edge.HLC,
		barrier:   floors.Barrier,
		tombstone: tombstoneEntry{ts: floors.Tombstone.HLC, expiration: floors.Tombstone.Expiration},
	}, nil
}

func (s causalState) hasEdgeCausalIdentity() bool {
	return s.watermark != (hlc.Timestamp{}) || s.barrier != (hlc.Timestamp{}) || s.tombstone.ts != (hlc.Timestamp{})
}
