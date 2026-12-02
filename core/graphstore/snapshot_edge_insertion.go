package graphstore

import (
	"bytes"
	"context"
	"iter"
	"maps"
	"math"
	"time"

	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

// SnapshotEdgeInsertion is the single cold bucket certified by a complete
// comparison on one reserved generation cut.
type SnapshotEdgeInsertion[K comparable] struct {
	key     EdgeKey[K]
	sources map[[24]byte]Source
	fold    graph.EdgeSummary
}

// Descriptor exposes only the cold bucket state needed during activation.
func (p *SnapshotEdgeInsertion[K]) Descriptor() (EdgeKey[K], graph.EdgeSummary) {
	return p.key, p.fold
}

// SourceIDs visits the inserted Contribution identities for final floor checks.
func (p *SnapshotEdgeInsertion[K]) SourceIDs() iter.Seq[[24]byte] {
	return maps.Keys(p.sources)
}

// MatchesSources binds the whole canonical disk proof to the caller's
// protected Source witnesses, including full HLC, deadlines and weight bits.
func (p *SnapshotEdgeInsertion[K]) MatchesSources(key EdgeKey[K], sources map[[24]byte]Source) bool {
	return p != nil && p.key == key && maps.EqualFunc(p.sources, sources, Source.Equal)
}

// CompareSnapshotEdgeInsertion allows one new non-self protected Add-only
// bucket between unchanged, permanent endpoints. The caller certifies the
// protected wire provenance and the active RAM projection. A nil plan
// leaves ordinary recovery available.
func (r *Rows[K, V]) CompareSnapshotEdgeInsertion(
	ctx context.Context, active, staged GenerationRows, at time.Time,
) (*SnapshotEdgeInsertion[K], error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if at.IsZero() || active.generationCut == nil || staged.generationCut == nil ||
		active.snapshot == nil || active.snapshot != staged.snapshot || active.generation == staged.generation ||
		active.hidden || !staged.hidden {
		return nil, nil
	}
	oldStats, found, err := readTopologyStats(active.snapshot, active.generation)
	if err != nil || !found || oldStats.Edges == math.MaxUint64 {
		return nil, err
	}
	newStats, found, err := readTopologyStats(staged.snapshot, staged.generation)
	if err != nil || !found || newStats.Edges != oldStats.Edges+1 {
		return nil, err
	}
	key, found, err := r.firstInsertedEdge(ctx, active, staged)
	if err != nil || !found || key.Tail == key.Head {
		return nil, err
	}
	if err := r.VerifyNoEdgeRows(ctx, active.snapshot, active.generation, key); err != nil {
		return nil, err
	}
	for _, endpoint := range [...]K{key.Tail, key.Head} {
		meta, found, err := r.GetVertexMetadata(active.snapshot, active.generation, endpoint)
		if err != nil || !found || !meta.Expiration.IsZero() {
			return nil, err
		}
	}
	for _, kind := range [...]FloorKind{EdgeBarrier, EdgeTombstone, ContributionTombstone} {
		prefix, err := r.edgeKey(active.generation, byte(kind), key)
		if err != nil {
			return nil, err
		}
		lower, upper := tarp.PrefixRange(prefix)
		for _, err := range active.snapshot.KeysRange(ctx, lower, upper) {
			return nil, err
		}
	}
	header, found, err := r.GetEdge(staged.snapshot, staged.generation, key)
	if err != nil || !found || header != (Edge{}) {
		return nil, err
	}
	prefix, err := r.edgeKey(staged.generation, sourceFamily, key)
	if err != nil {
		return nil, err
	}
	pairBytes := snapshotSourceAppendPairBytes(len(prefix) + sourceIdentitySize)
	sourceLimit := min(MaxSnapshotSourceAppends, MaxSnapshotSourceAppendKeyBytes/pairBytes)
	sources := make(map[[24]byte]Source)
	hidden := r.Recovery(staged)
	for row, err := range hidden.Sources(ctx, key) {
		if err != nil {
			return nil, err
		}
		if len(sources) == sourceLimit || row.ID.Ordinal != 0 || row.ID.ContribID == ([24]byte{}) ||
			row.Source.HLC == (hlc.Timestamp{}) || row.Source.DerivedAggregate || !row.Source.Expiration.IsZero() ||
			row.Source.Weight == 0 || math.IsNaN(float64(row.Source.Weight)) || math.IsInf(float64(row.Source.Weight), 0) {
			return nil, nil
		}
		if _, duplicate := sources[row.ID.ContribID]; duplicate {
			return nil, nil
		}
		sources[row.ID.ContribID] = row.Source
	}
	if len(sources) == 0 {
		return nil, nil
	}
	before, after, err := r.snapshotEdgeTopologyChanges(active, staged, key, oldStats, newStats)
	if err != nil || before == nil {
		return nil, err
	}
	primary, incoming, err := r.edgeKeys(staged.generation, key)
	if err != nil {
		return nil, err
	}
	after[string(primary)] = encodeEdge(header)
	after[string(incoming)] = nil
	insertions, err := r.SourceInsertions(staged.generation, key, len(sources), func(id [24]byte) (Source, bool) {
		source, found := sources[id]
		return source, found
	})
	if err != nil {
		return nil, err
	}
	matched, err := compareGraphRecords(ctx,
		withoutSnapshotEdgeRecords(staged.domainRecords(ctx, graphDomain), after),
		withoutSnapshotEdgeRecords(active.domainRecords(ctx, graphDomain), before), insertions, nil)
	if err != nil || !matched || len(before) != 0 || len(after) != 0 {
		return nil, err
	}
	fold, err := hidden.SummarizeEdgeSources(ctx, key, header, at)
	if err != nil || fold.Count != len(sources) || fold.Retained.Count != len(sources) {
		return nil, err
	}
	return &SnapshotEdgeInsertion[K]{key: key, sources: sources, fold: fold.EdgeSummary}, nil
}

func (r *Rows[K, V]) firstInsertedEdge(ctx context.Context, active, staged GenerationRows) (EdgeKey[K], bool, error) {
	var zero EdgeKey[K]
	edgeKeys := func(view GenerationRows) iter.Seq2[[]byte, error] {
		prefix := appendRowHeader(nil, rowHeader{Domain: graphDomain, Generation: view.generation, Family: edgeFamily})
		lower, upper := tarp.PrefixRange(prefix)
		return view.snapshot.KeysRange(ctx, lower, upper)
	}
	next, stop := iter.Pull2(edgeKeys(active))
	defer stop()
	for key, err := range edgeKeys(staged) {
		if err != nil {
			return zero, false, err
		}
		old, err, more := next()
		if err != nil {
			return zero, false, err
		}
		const generationPrefix = 1 + 8
		if len(key) <= generationPrefix || more && len(old) <= generationPrefix {
			return zero, false, ErrInvalidRow
		}
		order := -1
		if more {
			order = bytes.Compare(key[generationPrefix:], old[generationPrefix:])
		}
		switch {
		case order < 0:
			// Several canonical row keys share these endpoints. Bound their
			// aggregate retained proof bytes before decoding the tuple.
			if len(key) > MaxSnapshotSourceAppendKeyBytes/8 {
				return zero, false, ctx.Err()
			}
			tuple, err := edgeTupleCodec.Decode(key)
			if err != nil {
				return zero, false, ErrInvalidRow
			}
			edge, err := r.decodeEdgeKey(tuple)
			return edge, err == nil, err
		case order > 0:
			return zero, false, ctx.Err()
		}
	}
	return zero, false, ctx.Err()
}

// The topology totals and both endpoint degree rows are the only existing
// records this lane can replace. A zero old degree has no physical row.
func (r *Rows[K, V]) snapshotEdgeTopologyChanges(
	active, staged GenerationRows, key EdgeKey[K], oldStats, newStats TopologyStats,
) (before, after map[string][]byte, err error) {
	before, after = make(map[string][]byte, 3), make(map[string][]byte, 5)
	want := oldStats
	want.Edges++
	for i, endpoint := range [...]K{key.Tail, key.Head} {
		degree, err := r.GetTopologyDegree(active.snapshot, active.generation, endpoint)
		if err != nil || degree.Out > oldStats.Edges || degree.In > oldStats.Edges {
			return nil, nil, err
		}
		prior, err := r.vertexKey(active.generation, topologyFamily, endpoint)
		if err != nil {
			return nil, nil, err
		}
		if degree != (TopologyDegree{}) {
			before[string(prior)] = encodeTopologyCounts(degree.In, degree.Out)
		}
		if i == 0 {
			if degree.Out == 0 {
				want.NonemptyTails++
			}
			degree.Out++
		} else {
			degree.In++
		}
		next, err := r.vertexKey(staged.generation, topologyFamily, endpoint)
		if err != nil {
			return nil, nil, err
		}
		after[string(next)] = encodeTopologyCounts(degree.In, degree.Out)
	}
	if want != newStats {
		return nil, nil, nil
	}
	prior := appendRowHeader(nil, rowHeader{Domain: graphDomain, Generation: active.generation, Family: topologyFamily})
	next := appendRowHeader(nil, rowHeader{Domain: graphDomain, Generation: staged.generation, Family: topologyFamily})
	before[string(prior)] = encodeTopologyCounts(oldStats.NonemptyTails, oldStats.Edges)
	after[string(next)] = encodeTopologyCounts(want.NonemptyTails, want.Edges)
	return before, after, nil
}

func withoutSnapshotEdgeRecords(records iter.Seq2[tarp.Entry, error], expect map[string][]byte) iter.Seq2[tarp.Entry, error] {
	return func(yield func(tarp.Entry, error) bool) {
		for row, err := range records {
			if err == nil {
				if value, found := expect[string(row.Key)]; found && bytes.Equal(value, row.Value) {
					delete(expect, string(row.Key))
					continue
				}
			}
			if !yield(row, err) || err != nil {
				return
			}
		}
	}
}
