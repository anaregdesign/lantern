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
	proofs, store := c.captureAddedSourceFolds(active.Database(), map[graphstore.EdgeKey[S]]int{reset.key: 1})
	if len(proofs) != 1 {
		return nil, nil
	}
	proof := &proofs[0]
	var previous graph.EdgeSummary
	previous.AddSource(before.Weight, before.Expiration, false)
	if proof.header != (graphstore.Edge{HLC: before.HLC}) || proof.before.Count != 1 ||
		math.Float32bits(proof.before.Weight) != math.Float32bits(previous.Weight) || !matchesStoredSummary(proof.before, previous) {
		return nil, nil
	}
	proof.after.AddSource(reset.source.Weight, reset.source.Expiration, false)
	proof.nextHeader.HLC = reset.source.HLC
	reuse := &snapshotSourceFoldReuse[S, T]{cache: c, store: store, proofs: proofs}
	return reuse.begin, nil
}
