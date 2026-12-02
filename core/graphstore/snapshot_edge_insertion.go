package graphstore

import (
	"bytes"
	"context"
	"iter"
	"math"
	"time"

	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

// SnapshotEdgeInsertion is the single cold bucket certified by a complete
// comparison on one reserved generation cut.
type SnapshotEdgeInsertion[K comparable] struct {
	key    EdgeKey[K]
	source SourceEntry
	fold   graph.EdgeSummary
}

// Descriptor exposes only the cold bucket state needed during activation.
func (p *SnapshotEdgeInsertion[K]) Descriptor() (EdgeKey[K], SourceID, graph.EdgeSummary) {
	return p.key, p.source.ID, p.fold
}

// MatchesSource binds the canonical disk proof to the caller's protected
// Source witness, including its full HLC, deadline and weight bits.
func (p *SnapshotEdgeInsertion[K]) MatchesSource(key EdgeKey[K], source SourceEntry) bool {
	return p != nil && p.key == key && p.source.ID == source.ID && p.source.Source.Equal(source.Source)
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
	var source SourceEntry
	hidden := r.Recovery(staged)
	for row, err := range hidden.Sources(ctx, key) {
		if err != nil {
			return nil, err
		}
		if !source.ID.IsReset() || row.ID.Ordinal != 0 || row.ID.ContribID == ([24]byte{}) ||
			row.Source.HLC == (hlc.Timestamp{}) || row.Source.DerivedAggregate || !row.Source.Expiration.IsZero() ||
			row.Source.Weight == 0 || math.IsNaN(float64(row.Source.Weight)) || math.IsInf(float64(row.Source.Weight), 0) {
			return nil, nil
		}
		source = row
	}
	if source.ID.IsReset() {
		return nil, nil
	}
	before, after, err := r.snapshotEdgeTopologyChanges(active, staged, key, oldStats, newStats)
	if err != nil || before == nil {
		return nil, err
	}
	if err := r.stageExpectedSnapshotEdgeRows(staged.generation, key, source, after); err != nil {
		return nil, err
	}
	matched, err := compareGraphRecords(ctx,
		withoutSnapshotEdgeRecords(staged.domainRecords(ctx, graphDomain), after),
		withoutSnapshotEdgeRecords(active.domainRecords(ctx, graphDomain), before), nil, nil)
	if err != nil || !matched || len(before) != 0 || len(after) != 0 {
		return nil, err
	}
	fold, err := hidden.SummarizeEdgeSources(ctx, key, header, at)
	if err != nil || fold.Count != 1 || fold.Retained.Count != 1 ||
		math.Float32bits(fold.Weight) != math.Float32bits(source.Source.Weight) {
		return nil, err
	}
	return &SnapshotEdgeInsertion[K]{key: key, source: source, fold: fold.EdgeSummary}, nil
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
	before, after = make(map[string][]byte, 3), make(map[string][]byte, 7)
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

func (r *Rows[K, V]) stageExpectedSnapshotEdgeRows(gen uint64, key EdgeKey[K], source SourceEntry, expect map[string][]byte) error {
	primary, incoming, err := r.edgeKeys(gen, key)
	if err != nil {
		return err
	}
	tuple, err := r.sourceTuple(gen, sourceFamily, key, source.ID)
	if err != nil {
		return err
	}
	sourceKey, err := sourceTupleCodec.Encode(tuple)
	if err != nil {
		return err
	}
	order, err := tuple.orderKey(source.Source.HLC)
	if err != nil {
		return err
	}
	expect[string(primary)] = encodeEdge(Edge{})
	expect[string(incoming)] = nil
	expect[string(sourceKey)] = encodeSource(source.Source)
	expect[string(order)] = nil
	return nil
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
