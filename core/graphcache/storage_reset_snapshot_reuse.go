package graphcache

import (
	"math"

	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphstore"
)

type snapshotProtectedReset[S comparable] struct {
	key      graphstore.EdgeKey[S]
	source   graphstore.Source
	seen     bool
	eligible bool
}

func (s *VertexGraphSnapshot[S, T]) recordProtectedReset(key graphstore.EdgeKey[S], source graphstore.Source, protected bool) {
	if s.coldBase == nil || !s.coldBase.reuseDescriptors {
		return
	}
	if s.protectedReset.seen || !protected {
		s.protectedReset = snapshotProtectedReset[S]{seen: true}
		return
	}
	s.protectedReset = snapshotProtectedReset[S]{key: key, source: source, seen: true, eligible: true}
}

// PrepareProtectedResetReuse binds the accepted protected Reset to both
// complete row cuts before requesting a projection update after selection.
// The caller owns the completed hidden builder. Its remaining writes are
// service rows, and the selector rechecks the reserved active revision.
func (s *VertexGraphSnapshot[S, T]) PrepareProtectedResetReuse(
	c *GraphCache[S, T], active *graphstore.ReadView, staged graphstore.GenerationRows,
) (func() (func(bool), error), error) {
	reset := s.protectedReset
	if !s.finished || s.failure != nil || !reset.eligible || !s.coldBase.CanReuseDescriptors(active) {
		return nil, nil
	}
	before, matched, err := s.rows.CompareSnapshotEdgeReset(s.ctx, active.Rows(), staged, reset.key, reset.source)
	if err != nil || !matched {
		return nil, err
	}
	reuse := c.prepareSnapshotEdgeResetReuse(active.Database(), reset.key, before, reset.source)
	if reuse == nil {
		return nil, nil
	}
	return reuse.begin, nil
}

// SnapshotEdgeResetReuse holds the serving preimages and certified
// replacements of cold buckets through one durable selector.
type SnapshotEdgeResetReuse[S comparable, T any] struct {
	*snapshotSourceFoldReuse[S, T]
}

// PrepareSnapshotEdgeResetReuse captures the serving buckets matching the
// verified Graph comparison on the caller's reserved active cut.
func (c *GraphCache[S, T]) PrepareSnapshotEdgeResetReuse(
	db *graphstore.DB, resets *graphstore.SnapshotEdgeResets[S],
) *SnapshotEdgeResetReuse[S, T] {
	if resets == nil || resets.Count() == 0 {
		return nil
	}
	counts := make(map[graphstore.EdgeKey[S]]int, resets.Count())
	for key := range resets.Keys() {
		counts[key] = 1
	}
	proofs, store := c.captureAddedSourceFolds(db, counts)
	if len(proofs) != resets.Count() {
		return nil
	}
	for i := range proofs {
		proof := &proofs[i]
		before, after, found := resets.Sources(proof.key)
		if !found || !proof.prepareReset(before, after) {
			return nil
		}
	}
	return &SnapshotEdgeResetReuse[S, T]{snapshotSourceFoldReuse: &snapshotSourceFoldReuse[S, T]{cache: c, store: store, proofs: proofs}}
}

func (c *GraphCache[S, T]) prepareSnapshotEdgeResetReuse(
	db *graphstore.DB, key graphstore.EdgeKey[S], before, after graphstore.Source,
) *snapshotSourceFoldReuse[S, T] {
	proofs, store := c.captureAddedSourceFolds(db, map[graphstore.EdgeKey[S]]int{key: 1})
	if len(proofs) != 1 || !proofs[0].prepareReset(before, after) {
		return nil
	}
	return &snapshotSourceFoldReuse[S, T]{cache: c, store: store, proofs: proofs}
}

func (p *snapshotAddedSourceFold[S]) prepareReset(before, after graphstore.Source) bool {
	var previous graph.EdgeSummary
	previous.AddSource(before.Weight, before.Expiration, false)
	if p.header != (graphstore.Edge{HLC: before.HLC}) || p.before.Count != 1 ||
		math.Float32bits(p.before.Weight) != math.Float32bits(previous.Weight) || !matchesStoredSummary(p.before, previous) {
		return false
	}
	p.after.AddSource(after.Weight, after.Expiration, false)
	p.nextHeader.HLC = after.HLC
	return true
}
