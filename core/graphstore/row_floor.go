package graphstore

import (
	"context"
	"fmt"
	"iter"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func (r *Rows[K, V]) floorKey(gen uint64, key FloorKey[K]) ([]byte, error) {
	family := byte(key.Kind)
	edge := EdgeKey[K]{Tail: key.Tail, Head: key.Head}
	var zero K
	var noID [24]byte
	switch key.Kind {
	case VertexBarrier, VertexTombstone:
		if key.Tail == zero && key.Head == zero && key.ContribID == noID {
			return r.vertexKey(gen, family, key.Key)
		}
	case EdgeBarrier, EdgeTombstone:
		if key.Key == zero && key.ContribID == noID {
			return r.edgeKey(gen, family, edge)
		}
	case ContributionTombstone:
		if key.Key == zero && key.ContribID != noID {
			return r.sourceKey(gen, family, edge, SourceID{ContribID: key.ContribID})
		}
	}
	return nil, fmt.Errorf("%w: invalid causal identity", ErrInvalidRow)
}

func validateFloor(kind FloorKind, f Floor) error {
	isBarrier := kind == VertexBarrier || kind == EdgeBarrier
	if f.HLC == (hlc.Timestamp{}) || isBarrier != f.Expiration.IsZero() {
		return fmt.Errorf("%w: invalid floor or retention deadline", ErrInvalidRow)
	}
	return nil
}

func checkFloorWidth(width int64) error {
	if width != rowcodec.MetadataSize {
		return fmt.Errorf("%w: invalid causal row size", ErrInvalidRow)
	}
	return nil
}

func decodeFloor(kind FloorKind, data []byte) (Floor, error) {
	if err := checkFloorWidth(int64(len(data))); err != nil {
		return Floor{}, err
	}
	expiry, ts, err := rowcodec.ParseMetadata(data)
	if err != nil {
		return Floor{}, err
	}
	f := Floor{ts, expiry}
	return f, validateFloor(kind, f)
}

func (r *Rows[K, V]) GetFloor(snap *tarp.Snapshot, gen uint64, k FloorKey[K]) (Floor, bool, error) {
	return r.getFloor(context.Background(), snap, gen, k)
}

func (r *Rows[K, V]) getFloor(ctx context.Context, snap *tarp.Snapshot, gen uint64, k FloorKey[K]) (Floor, bool, error) {
	key, err := r.floorKey(gen, k)
	if err != nil {
		return Floor{}, false, err
	}
	return readFloor(ctx, snap, key, k.Kind)
}

func readFloor(ctx context.Context, snap *tarp.Snapshot, key []byte, kind FloorKind) (Floor, bool, error) {
	return rowcodec.ReadSized(ctx, snap, key, func(data []byte) (Floor, error) {
		return decodeFloor(kind, data)
	}, nil, checkFloorWidth)
}

func scanFloorRows(ctx context.Context, snap *tarp.Snapshot, prefix []byte) iter.Seq2[tarp.Entry, error] {
	return scanCausalRows(ctx, snap, snap.KeysPrefix(ctx, prefix), checkFloorWidth)
}

// Keep the full scan's DATA verification without loading wrong-width values.
func scanCausalRows(ctx context.Context, snap *tarp.Snapshot, keys iter.Seq2[[]byte, error], checkWidth func(int64) error) iter.Seq2[tarp.Entry, error] {
	return func(yield func(tarp.Entry, error) bool) {
		for key, err := range keys {
			if err != nil {
				yield(tarp.Entry{}, err)
				return
			}
			value, err := snap.GetDataWithAdmission(ctx, key, checkWidth)
			if !yield(tarp.Entry{Key: key, Value: value}, err) || err != nil {
				return
			}
		}
	}
}

func (r *Rows[K, V]) PutFloor(b Writer, gen uint64, k FloorKey[K], f Floor) error {
	key, err := r.floorKey(gen, k)
	if err != nil {
		return err
	}
	if err := validateFloor(k.Kind, f); err != nil {
		return err
	}
	b.Put(key, rowcodec.AppendMetadata(nil, f.Expiration, f.HLC))
	return nil
}

func (r *Rows[K, V]) DeleteFloor(b Writer, gen uint64, k FloorKey[K]) error {
	key, err := r.floorKey(gen, k)
	if err != nil {
		return err
	}
	b.Delete(key)
	return nil
}

func (r *Rows[K, V]) decodeFloorKey(kind FloorKind, key []byte) (FloorKey[K], error) {
	out := FloorKey[K]{Kind: kind}
	var edge rowcodec.EdgeTuple
	switch kind {
	case VertexBarrier, VertexTombstone:
		tuple, err := rowcodec.VertexTupleCodec.Decode(key)
		if err != nil {
			return out, err
		}
		out.Key, err = r.decodeKey(tuple.Key)
		return out, err
	case EdgeBarrier, EdgeTombstone:
		tuple, err := rowcodec.EdgeTupleCodec.Decode(key)
		if err != nil {
			return out, err
		}
		edge = tuple
	case ContributionTombstone:
		tuple, err := rowcodec.SourceTupleCodec.Decode(key)
		if err != nil {
			return out, err
		}
		id, err := sourceIdentity(tuple.Kind, tuple.Identity)
		if err != nil || id.ContribID == ([24]byte{}) {
			return out, fmt.Errorf("%w: invalid causal source", ErrInvalidRow)
		}
		edge = tuple.Edge
		out.ContribID = id.ContribID
	}
	k, err := r.decodeEdgeKey(edge)
	out.Tail, out.Head = k.Tail, k.Head
	return out, err
}

// Floors visits retained causal rows, including expired tombstones whose
// physical reclamation is pending. A single pinned snapshot covers all kinds.
func (r *Rows[K, V]) Floors(ctx context.Context, snap *tarp.Snapshot, gen uint64) iter.Seq2[FloorEntry[K], error] {
	return func(yield func(FloorEntry[K], error) bool) {
		for kind := VertexBarrier; kind <= ContributionTombstone; kind++ {
			for row, err := range r.FloorsOfKind(ctx, snap, gen, kind) {
				if !yield(row, err) || err != nil {
					return
				}
			}
		}
	}
}

// FloorsOfKind walks one causal family in logical identity order on the pinned generation.
func (r *Rows[K, V]) FloorsOfKind(ctx context.Context, snap *tarp.Snapshot, gen uint64, kind FloorKind) iter.Seq2[FloorEntry[K], error] {
	return func(yield func(FloorEntry[K], error) bool) {
		if kind < VertexBarrier || kind > ContributionTombstone {
			yield(FloorEntry[K]{}, ErrInvalidRow)
			return
		}
		p, err := rowcodec.FamilyPrefix(gen, byte(kind))
		if err != nil {
			yield(FloorEntry[K]{}, err)
			return
		}
		for row, err := range scanFloorRows(ctx, snap, p) {
			if err != nil {
				yield(FloorEntry[K]{}, err)
				return
			}
			key, err := r.decodeFloorKey(kind, row.Key)
			if err != nil {
				yield(FloorEntry[K]{}, fmt.Errorf("%w: decode causal key: %w", ErrInvalidRow, err))
				return
			}
			floor, err := decodeFloor(kind, row.Value)
			if err != nil {
				yield(FloorEntry[K]{}, err)
				return
			}
			if !yield(FloorEntry[K]{key, floor}, nil) {
				return
			}
		}
	}
}
