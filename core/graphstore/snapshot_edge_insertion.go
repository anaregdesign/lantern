package graphstore

import (
	"bytes"
	"context"
	"errors"
	"iter"
	"maps"
	"time"

	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/graphstore/internal/topology"
	"github.com/anaregdesign/tarp"
)

// SnapshotEdgeInsertions owns a bounded change to the cold Edge projection.
type SnapshotEdgeInsertions[K comparable] struct {
	buckets []snapshotInsertedBucket[K]
	sources map[EdgeKey[K]]map[[24]byte]Source
	appends map[EdgeKey[K]]int
}

type snapshotInsertedBucket[K comparable] struct {
	key  EdgeKey[K]
	fold graph.EdgeSummary
}

// Buckets visits newly added buckets in canonical Edge key order.
func (p *SnapshotEdgeInsertions[K]) Buckets() iter.Seq2[EdgeKey[K], graph.EdgeSummary] {
	return func(yield func(EdgeKey[K], graph.EdgeSummary) bool) {
		for _, bucket := range p.buckets {
			if !yield(bucket.key, bucket.fold) {
				return
			}
		}
	}
}

// SourceIDs exposes the exact inserted Contribution identities of a bucket.
func (p *SnapshotEdgeInsertions[K]) SourceIDs(key EdgeKey[K]) iter.Seq[[24]byte] {
	return maps.Keys(p.sources[key])
}

// ExistingSourceAppends returns the counts of accepted appends per old bucket.
func (p *SnapshotEdgeInsertions[K]) ExistingSourceAppends() map[EdgeKey[K]]int {
	return maps.Clone(p.appends)
}

// MatchesSources binds the complete raw diff to the caller's protected replay
// witnesses. It also distinguishes newly created and existing buckets.
func (p *SnapshotEdgeInsertions[K]) MatchesSources(newKeys map[EdgeKey[K]]bool, count int, lookup func(EdgeKey[K], [24]byte) (Source, bool)) bool {
	if p == nil || len(p.buckets) != len(newKeys) {
		return false
	}
	for _, bucket := range p.buckets {
		if !newKeys[bucket.key] {
			return false
		}
	}
	matched := 0
	for key, sources := range p.sources {
		for id, source := range sources {
			want, found := lookup(key, id)
			if !found || !source.Equal(want) {
				return false
			}
			matched++
		}
	}
	return matched == count
}

// VerifySnapshotInsertedSources rechecks the accepted additions at selection.
// The complete raw comparison has already proved the other Graph rows on this
// reserved generation. These point reads only visit the bounded witness.
func (r *Rows[K, V]) VerifySnapshotInsertedSources(ctx context.Context, snap *tarp.Snapshot, gen uint64, plan *SnapshotEdgeInsertions[K]) error {
	if plan == nil || len(plan.buckets) == 0 {
		return ErrGenerationChanged
	}
	for edge, sources := range plan.sources {
		selected, err := r.edgeSourceScopeOnCut(ctx, snap, gen, edge)
		if err != nil {
			return err
		}
		if !selected.found {
			return ErrGenerationChanged
		}
		for id, source := range sources {
			tuple, err := selected.sourceTuple(SourceID{ContribID: id})
			if err != nil {
				return err
			}
			primary, err := tuple.PrimaryKey()
			if err != nil {
				return err
			}
			order, err := tuple.OrderKey(source.HLC)
			if err != nil {
				return err
			}
			for _, row := range [...]struct{ key, value []byte }{{primary, encodeSource(source)}, {order, nil}} {
				actual, err := snap.GetContext(ctx, row.key)
				if errors.Is(err, tarp.ErrNotFound) || err == nil && !bytes.Equal(actual, row.value) {
					return ErrGenerationChanged
				}
				if err != nil {
					return err
				}
			}
		}
	}
	return ctx.Err()
}

// CompareSnapshotEdgeInsertions allows bounded new non-self protected Add-only
// buckets between unchanged permanent endpoints. The same proof may append
// Sources to existing buckets. The caller certifies wire provenance and the
// active RAM projection. A nil plan leaves ordinary recovery available.
func (r *Rows[K, V]) CompareSnapshotEdgeInsertions(
	ctx context.Context, active, staged GenerationRows, at time.Time,
) (*SnapshotEdgeInsertions[K], error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if at.IsZero() || active.generationCut == nil || staged.generationCut == nil ||
		active.snapshot == nil || active.snapshot != staged.snapshot || active.generation == staged.generation ||
		active.hidden || !staged.hidden {
		return nil, nil
	}
	oldStats, found, err := topology.ReadStats(active.snapshot, active.generation)
	if err != nil || !found {
		return nil, err
	}
	newStats, found, err := topology.ReadStats(staged.snapshot, staged.generation)
	if err != nil || !found {
		return nil, err
	}
	return r.compareSnapshotEdgeInsertionRecords(ctx, active, staged, at, oldStats, newStats,
		active.snapshotGraphDomain(ctx), staged.snapshotGraphDomain(ctx), nil)
}

func (r *Rows[K, V]) compareSnapshotEdgeInsertionRecords(
	ctx context.Context, active, staged GenerationRows, at time.Time, oldStats, newStats TopologyStats,
	activeRecords, stagedRecords iter.Seq2[tarp.Entry, error], budget *snapshotSourceProofBudget,
) (*SnapshotEdgeInsertions[K], error) {
	if budget == nil {
		budget = new(snapshotSourceProofBudget)
	}
	if newStats.Edges <= oldStats.Edges || newStats.Edges-oldStats.Edges > uint64(MaxSnapshotSourceAppends-budget.count) {
		return nil, ctx.Err()
	}
	keys, err := r.viewInsertedEdges(ctx, active, staged, int(newStats.Edges-oldStats.Edges))
	if err != nil || len(keys) == 0 {
		return nil, err
	}
	before, after, err := r.snapshotEdgeTopologyChanges(active, staged, keys, oldStats, newStats)
	if err != nil || before == nil {
		return nil, err
	}
	newKeys := make(map[EdgeKey[K]]struct{}, len(keys))
	for _, key := range keys {
		ready, err := r.addSnapshotEdgePair(ctx, active, staged, key, after)
		if err != nil || !ready {
			return nil, err
		}
		newKeys[key] = struct{}{}
	}
	// A mixed plan also charges the exact primary/incoming/topology rows
	// held while the common Source and order checks run.
	if budget.count != 0 {
		for _, proof := range []map[string][]byte{before, after} {
			for key, value := range proof {
				size := len(key) + len(value)
				if size > MaxSnapshotSourceAppendKeyBytes-budget.keyBytes {
					return nil, ctx.Err()
				}
				budget.keyBytes += size
			}
		}
	}
	sources := make(map[EdgeKey[K]]map[[24]byte]Source)
	counts, matched, err := r.compareWithGraphSourceAppendBudget(staged.generation, at, budget, func(key EdgeKey[K], row SourceEntry) bool {
		if _, inserted := newKeys[key]; inserted && (!row.Source.Expiration.IsZero() || row.Source.Weight == 0 || row.Source.DerivedAggregate) {
			return false
		}
		rows := sources[key]
		if rows == nil {
			rows = make(map[[24]byte]Source)
			sources[key] = rows
		}
		rows[row.ID.ContribID] = row.Source
		return true
	}, func(insertions *GraphSourceInsertions) (bool, error) {
		return compareGraphRecords(ctx,
			withoutSnapshotEdgeRecords(stagedRecords, after),
			withoutSnapshotEdgeRecords(activeRecords, before), insertions, false)
	})
	if err != nil || !matched || len(before) != 0 || len(after) != 0 {
		return nil, err
	}
	hidden := r.Recovery(staged)
	plan := &SnapshotEdgeInsertions[K]{sources: sources, appends: counts}
	for _, key := range keys {
		count := counts[key]
		if count == 0 {
			return nil, nil
		}
		fold, err := hidden.SummarizeEdgeSources(ctx, key, Edge{}, at)
		if err != nil || fold.Count != count || fold.Retained.Count != count {
			return nil, err
		}
		plan.buckets = append(plan.buckets, snapshotInsertedBucket[K]{key: key, fold: fold.EdgeSummary})
		delete(counts, key)
	}
	for key := range counts {
		if _, found, err := r.GetEdge(active.snapshot, active.generation, key); err != nil || !found {
			return nil, err
		}
	}
	return plan, ctx.Err()
}

func (r *Rows[K, V]) viewInsertedEdges(ctx context.Context, active, staged GenerationRows, count int) ([]EdgeKey[K], error) {
	edgeKeys := func(view GenerationRows) iter.Seq2[[]byte, error] {
		prefix := rowcodec.AppendHeader(nil, rowcodec.Header{Domain: rowcodec.GraphDomain, Generation: view.generation, Family: rowcodec.EdgeFamily})
		lower, upper := tarp.PrefixRange(prefix)
		return view.snapshot.KeysRange(ctx, lower, upper)
	}
	next, stop := iter.Pull2(edgeKeys(active))
	defer stop()
	old, err, more := next()
	if err != nil {
		return nil, err
	}
	keys := make([]EdgeKey[K], 0, count)
	var keyBytes int
	for raw, err := range edgeKeys(staged) {
		if err != nil {
			return nil, err
		}
		const generationPrefix = 1 + 8
		if len(raw) <= generationPrefix || more && len(old) <= generationPrefix {
			return nil, ErrInvalidRow
		}
		order := -1
		if more {
			order = bytes.Compare(raw[generationPrefix:], old[generationPrefix:])
		}
		switch {
		case order < 0:
			// Every bucket needs at least one canonical Source pair. Bound
			// the retained keys before collecting their Source witnesses.
			cost := snapshotSourceAppendPairBytes(len(raw) + rowcodec.SourceIdentitySize)
			if cost > MaxSnapshotSourceAppendKeyBytes-keyBytes {
				return nil, ctx.Err()
			}
			tuple, err := rowcodec.EdgeTupleCodec.Decode(raw)
			if err != nil {
				return nil, ErrInvalidRow
			}
			key, err := r.decodeEdgeKey(tuple)
			if err != nil || key.Tail == key.Head {
				return nil, err
			}
			keys = append(keys, key)
			keyBytes += cost
			if len(keys) == count {
				// The complete row comparison still rejects any additional
				// insertion, removal or unplanned change.
				return keys, ctx.Err()
			}
		case order > 0:
			return nil, ctx.Err()
		default:
			old, err, more = next()
			if err != nil {
				return nil, err
			}
		}
	}
	return nil, ctx.Err()
}

func (r *Rows[K, V]) addSnapshotEdgePair(ctx context.Context, active, staged GenerationRows, key EdgeKey[K], after map[string][]byte) (bool, error) {
	if err := r.VerifyNoEdgeRows(ctx, active.snapshot, active.generation, key); err != nil {
		return false, err
	}
	for _, kind := range [...]FloorKind{EdgeBarrier, EdgeTombstone, ContributionTombstone} {
		prefix, err := r.edgeKey(active.generation, byte(kind), key)
		if err != nil {
			return false, err
		}
		lower, upper := tarp.PrefixRange(prefix)
		for _, err := range active.snapshot.KeysRange(ctx, lower, upper) {
			return false, err
		}
	}
	header, found, err := r.GetEdge(staged.snapshot, staged.generation, key)
	if err != nil || !found || header != (Edge{}) {
		return false, err
	}
	primary, incoming, err := r.edgeKeys(staged.generation, key)
	if err != nil {
		return false, err
	}
	after[string(primary)] = encodeEdge(header)
	after[string(incoming)] = nil
	return true, ctx.Err()
}

// Each endpoint's preimage is checked once. Shared endpoints combine their
// degree increments, and each first outgoing Edge changes the total once.
func (r *Rows[K, V]) snapshotEdgeTopologyChanges(
	active, staged GenerationRows, keys []EdgeKey[K], oldStats, newStats TopologyStats,
) (before, after map[string][]byte, err error) {
	before, after = make(map[string][]byte), make(map[string][]byte)
	degrees := make(map[K]TopologyDegree)
	want := oldStats
	want.Edges += uint64(len(keys))
	for _, key := range keys {
		for i, endpoint := range [...]K{key.Tail, key.Head} {
			degree, seen := degrees[endpoint]
			if !seen {
				meta, found, err := r.GetVertexMetadata(active.snapshot, active.generation, endpoint)
				if err != nil || !found || !meta.Expiration.IsZero() {
					return nil, nil, err
				}
				degree, err = r.GetTopologyDegree(active.snapshot, active.generation, endpoint)
				if err != nil || degree.Out > oldStats.Edges || degree.In > oldStats.Edges {
					return nil, nil, err
				}
				if degree != (TopologyDegree{}) {
					prior, err := r.vertexKey(active.generation, rowcodec.TopologyFamily, endpoint)
					if err != nil {
						return nil, nil, err
					}
					before[string(prior)] = topology.EncodeCounts(degree.In, degree.Out)
				}
			}
			if i == 0 {
				if degree.Out == 0 {
					want.NonemptyTails++
				}
				degree.Out++
			} else {
				degree.In++
			}
			degrees[endpoint] = degree
		}
	}
	if want != newStats {
		return nil, nil, nil
	}
	for endpoint, degree := range degrees {
		next, err := r.vertexKey(staged.generation, rowcodec.TopologyFamily, endpoint)
		if err != nil {
			return nil, nil, err
		}
		after[string(next)] = topology.EncodeCounts(degree.In, degree.Out)
	}
	prior := rowcodec.AppendHeader(nil, rowcodec.Header{Domain: rowcodec.GraphDomain, Generation: active.generation, Family: rowcodec.TopologyFamily})
	next := rowcodec.AppendHeader(nil, rowcodec.Header{Domain: rowcodec.GraphDomain, Generation: staged.generation, Family: rowcodec.TopologyFamily})
	before[string(prior)] = topology.EncodeCounts(oldStats.NonemptyTails, oldStats.Edges)
	after[string(next)] = topology.EncodeCounts(want.NonemptyTails, want.Edges)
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
