package graphstore

import (
	"context"
	"math"

	"github.com/anaregdesign/lantern/core/hlc"
)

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
	if active.generationCut == nil || staged.generationCut == nil || active.snapshot == nil ||
		active.snapshot != staged.snapshot || active.generation == staged.generation || active.hidden || !staged.hidden ||
		key.Tail == key.Head || !isPermanentSnapshotReset(next) {
		return Source{}, false, nil
	}
	previous, found, err := r.singleSnapshotReset(ctx, active, key)
	if err != nil || !found || !previous.HLC.Less(next.HLC) {
		return Source{}, false, err
	}
	selected, found, err := r.singleSnapshotReset(ctx, staged, key)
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
	var keyBytes int
	for _, records := range [...]map[string][]byte{oldRows, newRows} {
		for raw := range records {
			if len(raw) > MaxSnapshotSourceAppendKeyBytes-keyBytes {
				return Source{}, false, nil
			}
			keyBytes += len(raw)
		}
	}
	equal, err := compareGraphRecords(ctx,
		withoutSnapshotEdgeRecords(staged.domainRecords(ctx, graphDomain), newRows),
		withoutSnapshotEdgeRecords(active.domainRecords(ctx, graphDomain), oldRows), nil, nil)
	return previous, equal && len(oldRows) == 0 && len(newRows) == 0, err
}

func (r *Rows[K, V]) singleSnapshotReset(ctx context.Context, cut GenerationRows, key EdgeKey[K]) (Source, bool, error) {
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
		if reset.HLC != (hlc.Timestamp{}) || !row.ID.IsReset() || row.Source.HLC != header.HLC || !isPermanentSnapshotReset(row.Source) {
			return Source{}, false, nil
		}
		reset = row.Source
	}
	return reset, reset.HLC != (hlc.Timestamp{}), ctx.Err()
}

func isPermanentSnapshotReset(source Source) bool {
	weight := float64(source.Weight)
	return source.HLC != (hlc.Timestamp{}) && source.Expiration.IsZero() && !source.DerivedAggregate &&
		weight != 0 && !math.IsNaN(weight) && !math.IsInf(weight, 0)
}

func (r *Rows[K, V]) snapshotResetRecords(generation uint64, key EdgeKey[K], source Source) (map[string][]byte, error) {
	header, err := r.edgeKey(generation, edgeFamily, key)
	if err != nil {
		return nil, err
	}
	tuple, err := r.sourceTuple(generation, sourceFamily, key, SourceID{})
	if err != nil {
		return nil, err
	}
	primary, err := sourceTupleCodec.Encode(tuple)
	if err != nil {
		return nil, err
	}
	order, err := tuple.orderKey(source.HLC)
	if err != nil {
		return nil, err
	}
	return map[string][]byte{
		string(header):  encodeEdge(Edge{HLC: source.HLC}),
		string(primary): encodeSource(source),
		string(order):   nil,
	}, nil
}
