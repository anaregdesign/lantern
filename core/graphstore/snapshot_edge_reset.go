package graphstore

import (
	"bytes"
	"context"
	"iter"
	"maps"
	"math"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

// SnapshotEdgeResets binds exact replacements of permanent Reset Sources on
// one pair of Graph cuts. The serving projection needs independent certification.
type SnapshotEdgeResets[K comparable] struct {
	changes map[EdgeKey[K]]snapshotResetSources
}

type snapshotResetSources struct {
	before, after Source
}

// Count returns the number of replaced Edge buckets.
func (p *SnapshotEdgeResets[K]) Count() int { return len(p.changes) }

// Keys visits the distinct affected Edge buckets.
func (p *SnapshotEdgeResets[K]) Keys() iter.Seq[EdgeKey[K]] { return maps.Keys(p.changes) }

// Sources returns the exact prior and selected Reset rows of one bucket.
func (p *SnapshotEdgeResets[K]) Sources(key EdgeKey[K]) (Source, Source, bool) {
	change, found := p.changes[key]
	return change.before, change.after, found
}

// CompareGraphSourceAppendsAndResets accepts protected appends and exact
// replacements of permanent Reset Sources in disjoint buckets under one budget.
// Each replacement must be live at the frozen Snapshot application instant.
// Wrong indexed widths fail before DATA instead of comparing as differences.
// The caller certifies protected native input. Only a first changed Edge
// header opens the Reset comparison, so equal and append-only cuts do no second scan.
func (r *Rows[K, V]) CompareGraphSourceAppendsAndResets(
	ctx context.Context, staged, active GenerationRows, at time.Time,
) (map[EdgeKey[K]]int, *SnapshotEdgeResets[K], bool, error) {
	if !snapshotResetCutsMatch(active, staged) {
		return nil, nil, false, ctx.Err()
	}
	stagedRecords, activeRecords := staged.snapshotGraphDomain(ctx), active.snapshotGraphDomain(ctx)
	counts, matched, candidate, err := r.compareSnapshotResetCandidate(ctx, stagedRecords, activeRecords, staged.generation, at)
	if err != nil || matched || !candidate {
		return counts, nil, matched, err
	}
	counts, resets, err := r.compareSnapshotEdgeResetRecords(ctx, active, staged, activeRecords, stagedRecords, at)
	return counts, resets, resets != nil, err
}

func (r *Rows[K, V]) compareSnapshotResetCandidate(
	ctx context.Context, staged, active iter.Seq2[tarp.Entry, error], generation uint64, at time.Time,
) (map[EdgeKey[K]]int, bool, bool, error) {
	var candidate bool
	counts, matched, err := r.compareWithGraphSourceAppends(generation, at, nil, func(inserts *GraphSourceInsertions) (bool, error) {
		return compareGraphRecordsWithChange(ctx, staged, active, inserts, false, func(next, previous tarp.Entry) (bool, error) {
			_, candidate = r.changedSnapshotResetKey(next, previous)
			return false, nil
		})
	})
	return counts, matched, candidate, err
}

func (r *Rows[K, V]) compareSnapshotEdgeResetRecords(
	ctx context.Context, active, staged GenerationRows, activeRecords, stagedRecords iter.Seq2[tarp.Entry, error], at time.Time,
) (map[EdgeKey[K]]int, *SnapshotEdgeResets[K], error) {
	activeRows, stagedRows := make(map[string][]byte), make(map[string][]byte)
	proof := &SnapshotEdgeResets[K]{changes: make(map[EdgeKey[K]]snapshotResetSources)}
	var budget snapshotSourceProofBudget
	addReset := func(next, previous tarp.Entry) (bool, error) {
		if budget.count == MaxSnapshotSourceAppends {
			return false, nil
		}
		key, candidate := r.changedSnapshotResetKey(next, previous)
		if !candidate || key.Tail == key.Head {
			return false, nil
		}
		if _, duplicate := proof.changes[key]; duplicate {
			return false, nil
		}
		before, after, found, err := r.snapshotResetPreimages(ctx, active, staged, key, at)
		if err != nil || !found {
			return false, err
		}
		oldRows, err := r.snapshotResetRecords(active.generation, key, before)
		if err != nil {
			return false, err
		}
		newRows, err := r.snapshotResetRecords(staged.generation, key, after)
		if err != nil {
			return false, err
		}
		// Both Edge headers arrive before either Source family. Require
		// their exact bytes now and consume the primary/order witnesses
		// as the same raw comparison reaches them on each cut.
		if !oldRows.matchesHeader(previous) || !newRows.matchesHeader(next) {
			return false, nil
		}
		if !budget.reserve(oldRows.keyBytes() + newRows.keyBytes()) {
			return false, nil
		}
		oldRows.expectSources(activeRows)
		newRows.expectSources(stagedRows)
		proof.changes[key] = snapshotResetSources{before, after}
		return true, nil
	}
	counts, matched, err := r.compareWithGraphSourceAppendBudget(staged.generation, at, &budget, func(key EdgeKey[K], _ SourceEntry) bool {
		_, reset := proof.changes[key]
		return !reset
	}, func(insertions *GraphSourceInsertions) (bool, error) {
		return compareGraphRecordsWithChange(ctx,
			withoutSnapshotEdgeRecords(stagedRecords, stagedRows),
			withoutSnapshotEdgeRecords(activeRecords, activeRows), insertions, false, addReset)
	})
	if err != nil || !matched || proof.Count() == 0 || len(activeRows)+len(stagedRows) != 0 {
		return nil, nil, err
	}
	return counts, proof, nil
}

func (r *Rows[K, V]) changedSnapshotResetKey(next, previous tarp.Entry) (EdgeKey[K], bool) {
	var zero EdgeKey[K]
	const familyOffset = 1 + 8
	if len(next.Key) <= familyOffset || next.Key[familyOffset] != rowcodec.EdgeFamily {
		return zero, false
	}
	after, err := decodeEdge(next.Value)
	if err != nil || after.LastOrdinal != 0 {
		return zero, false
	}
	before, err := decodeEdge(previous.Value)
	if err != nil || before.LastOrdinal != 0 || before.HLC == (hlc.Timestamp{}) || !before.HLC.Less(after.HLC) {
		return zero, false
	}
	tuple, err := rowcodec.EdgeTupleCodec.Decode(next.Key)
	if err != nil {
		return zero, false
	}
	key, err := r.decodeEdgeKey(tuple)
	return key, err == nil
}

func snapshotResetCutsMatch(active, staged GenerationRows) bool {
	return active.generationCut != nil && staged.generationCut != nil && active.snapshot != nil &&
		active.snapshot == staged.snapshot && active.generation != staged.generation && !active.hidden && staged.hidden
}

// CompareSnapshotEdgeReset proves that the entire Graph change replaces one
// permanent Reset Source in an existing bucket. The caller owns wire
// provenance and the clean applied projection. A false match leaves the
// detached Snapshot restore available.
func (r *Rows[K, V]) CompareSnapshotEdgeReset(
	ctx context.Context, active, staged GenerationRows, key EdgeKey[K], next Source,
) (before Source, matched bool, err error) {
	if err := ctx.Err(); err != nil {
		return Source{}, false, err
	}
	if !snapshotResetCutsMatch(active, staged) || key.Tail == key.Head || !next.Expiration.IsZero() || !isSnapshotResetSource(next) {
		return Source{}, false, nil
	}
	previous, found, err := r.singleSnapshotReset(ctx, active, key, time.Time.IsZero)
	if err != nil || !found || !previous.HLC.Less(next.HLC) {
		return Source{}, false, err
	}
	selected, found, err := r.singleSnapshotReset(ctx, staged, key, time.Time.IsZero)
	if err != nil || !found || !selected.Equal(next) {
		return Source{}, false, err
	}
	oldRows, err := r.snapshotResetRecords(active.generation, key, previous)
	if err != nil {
		return Source{}, false, err
	}
	newRows, err := r.snapshotResetRecords(staged.generation, key, next)
	if err != nil {
		return Source{}, false, err
	}
	if oldRows.keyBytes()+newRows.keyBytes() > MaxSnapshotSourceAppendKeyBytes {
		return Source{}, false, nil
	}
	oldExpected, newExpected := make(map[string][]byte, 3), make(map[string][]byte, 3)
	oldExpected[string(oldRows.header.Key)] = oldRows.header.Value
	newExpected[string(newRows.header.Key)] = newRows.header.Value
	oldRows.expectSources(oldExpected)
	newRows.expectSources(newExpected)
	equal, err := compareGraphRecords(ctx,
		withoutSnapshotEdgeRecords(staged.snapshotGraphDomain(ctx), newExpected),
		withoutSnapshotEdgeRecords(active.snapshotGraphDomain(ctx), oldExpected), nil, false)
	return previous, equal && len(oldExpected) == 0 && len(newExpected) == 0, err
}

func (r *Rows[K, V]) snapshotResetPreimages(ctx context.Context, active, staged GenerationRows, key EdgeKey[K], at time.Time) (Source, Source, bool, error) {
	before, found, err := r.singleSnapshotReset(ctx, active, key, time.Time.IsZero)
	if err != nil || !found {
		return Source{}, Source{}, false, err
	}
	after, found, err := r.singleSnapshotReset(ctx, staged, key, func(deadline time.Time) bool {
		return cache.IsLiveAt(deadline, at)
	})
	return before, after, found && before.HLC.Less(after.HLC), err
}

func (r *Rows[K, V]) singleSnapshotReset(
	ctx context.Context, cut GenerationRows, key EdgeKey[K], acceptDeadline func(time.Time) bool,
) (Source, bool, error) {
	header, present, err := r.GetEdge(cut.snapshot, cut.generation, key)
	if err != nil || !present || header.LastOrdinal != 0 || header.HLC == (hlc.Timestamp{}) {
		return Source{}, false, err
	}
	for _, kind := range [...]FloorKind{EdgeBarrier, EdgeTombstone} {
		_, found, err := r.GetFloor(cut.snapshot, cut.generation, FloorKey[K]{Kind: kind, Tail: key.Tail, Head: key.Head})
		if err != nil || found {
			return Source{}, false, err
		}
	}
	var reset Source
	for row, err := range r.Recovery(cut).Sources(ctx, key) {
		if err != nil {
			return Source{}, false, err
		}
		if reset.HLC != (hlc.Timestamp{}) || !row.ID.IsReset() || row.Source.HLC != header.HLC ||
			!acceptDeadline(row.Source.Expiration) || !isSnapshotResetSource(row.Source) {
			return Source{}, false, nil
		}
		reset = row.Source
	}
	return reset, reset.HLC != (hlc.Timestamp{}), ctx.Err()
}

func isSnapshotResetSource(source Source) bool {
	weight := float64(source.Weight)
	return source.HLC != (hlc.Timestamp{}) && !source.DerivedAggregate &&
		weight != 0 && !math.IsNaN(weight) && !math.IsInf(weight, 0)
}

type snapshotResetRecords struct {
	header, primary, order tarp.Entry
}

func (r snapshotResetRecords) matchesHeader(header tarp.Entry) bool {
	return bytes.Equal(r.header.Key, header.Key) && bytes.Equal(r.header.Value, header.Value)
}

func (r snapshotResetRecords) keyBytes() int {
	return len(r.header.Key) + len(r.primary.Key) + len(r.order.Key)
}

func (r snapshotResetRecords) expectSources(expected map[string][]byte) {
	expected[string(r.primary.Key)] = r.primary.Value
	expected[string(r.order.Key)] = r.order.Value
}

func (r *Rows[K, V]) snapshotResetRecords(generation uint64, key EdgeKey[K], source Source) (snapshotResetRecords, error) {
	header, err := r.edgeKey(generation, rowcodec.EdgeFamily, key)
	if err != nil {
		return snapshotResetRecords{}, err
	}
	tuple, err := r.sourceTuple(generation, rowcodec.SourceFamily, key, SourceID{})
	if err != nil {
		return snapshotResetRecords{}, err
	}
	primary, err := rowcodec.SourceTupleCodec.Encode(tuple)
	if err != nil {
		return snapshotResetRecords{}, err
	}
	order, err := tuple.OrderKey(source.HLC)
	if err != nil {
		return snapshotResetRecords{}, err
	}
	return snapshotResetRecords{
		header:  tarp.Entry{Key: header, Value: encodeEdge(Edge{HLC: source.HLC})},
		primary: tarp.Entry{Key: primary, Value: encodeSource(source)},
		order:   tarp.Entry{Key: order},
	}, nil
}
