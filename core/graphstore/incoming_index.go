package graphstore

import (
	"context"
	"fmt"
	"iter"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/tarp"
)

func (r *Rows[K, V]) edgeKeys(gen uint64, k EdgeKey[K]) (primary, incoming []byte, err error) {
	tuple, err := r.edgeTuple(gen, rowcodec.EdgeFamily, k)
	if err != nil {
		return nil, nil, err
	}
	primary, err = rowcodec.EdgeTupleCodec.Encode(tuple)
	if err != nil {
		return nil, nil, err
	}
	incoming, err = encodeIncomingEdgeKey(tuple)
	return primary, incoming, err
}

func encodeIncomingEdgeKey(tuple rowcodec.EdgeTuple) ([]byte, error) {
	tuple.Header.Family = rowcodec.IncomingEdgeFamily
	tuple.Tail, tuple.Head = tuple.Head, tuple.Tail
	return rowcodec.EdgeTupleCodec.Encode(tuple)
}

// MarkIncomingEdgeIndex records that a generation has a complete incoming
// projection. A generation builder must stage all its Edge headers first.
func (r *Rows[K, V]) MarkIncomingEdgeIndex(b Writer, gen uint64) error {
	marker, err := rowcodec.FamilyPrefix(gen, rowcodec.IncomingEdgeFamily)
	if err != nil {
		return err
	}
	b.Put(marker, nil)
	return nil
}

// HasIncomingEdgeIndex reports whether the pinned generation has a complete
// projection. Rows written by an interrupted backfill may precede its marker.
func (r *Rows[K, V]) HasIncomingEdgeIndex(snap *tarp.Snapshot, gen uint64) (bool, error) {
	return hasIncomingEdgeIndex(snap, gen)
}

func hasIncomingEdgeIndex(snap *tarp.Snapshot, gen uint64) (bool, error) {
	marker, err := rowcodec.FamilyPrefix(gen, rowcodec.IncomingEdgeFamily)
	if err != nil {
		return false, err
	}
	return rowcodec.ReadEmpty(context.Background(), snap, marker, "incoming index marker")
}

// CheckIncomingEdge verifies one retained pair's exact projection row.
// The caller checks the primary and the topology completion record on this cut.
func (r *Rows[K, V]) CheckIncomingEdge(snap *tarp.Snapshot, gen uint64, key EdgeKey[K]) error {
	_, incoming, err := r.edgeKeys(gen, key)
	if err != nil {
		return err
	}
	found, err := rowcodec.ReadEmpty(context.Background(), snap, incoming, "incoming Edge row")
	if err == nil && !found {
		err = fmt.Errorf("%w: retained Edge has no incoming row", ErrInvalidRow)
	}
	return err
}

// IncomingEdges visits the projected pairs for one exact head, ordered by
// tail. It reads only keys. Check HasIncomingEdgeIndex on the same snapshot,
// and use the primary rows to evaluate Edge liveness.
func (r *Rows[K, V]) IncomingEdges(ctx context.Context, snap *tarp.Snapshot, gen uint64, head K) iter.Seq2[EdgeKey[K], error] {
	return r.incomingEdges(ctx, snap, gen, head, nil)
}

// IncomingEdgesWithReadAdmission visits the same pairs as IncomingEdges.
// It passes the full encoded incoming key width to admit before reconstruction.
func (r *Rows[K, V]) IncomingEdgesWithReadAdmission(
	ctx context.Context, snap *tarp.Snapshot, gen uint64, head K, admit func(int) error,
) iter.Seq2[EdgeKey[K], error] {
	return r.incomingEdges(ctx, snap, gen, head, admit)
}

func (r *Rows[K, V]) incomingEdges(ctx context.Context, snap *tarp.Snapshot, gen uint64, head K, admit func(int) error) iter.Seq2[EdgeKey[K], error] {
	return func(yield func(EdgeKey[K], error) bool) {
		prefix, err := r.vertexKey(gen, rowcodec.IncomingEdgeFamily, head)
		if err != nil {
			yield(EdgeKey[K]{}, err)
			return
		}
		for key, err := range keysInBounds(ctx, snap, prefixBounds(prefix), false, admit) {
			if err != nil {
				yield(EdgeKey[K]{}, err)
				return
			}
			tuple, err := rowcodec.EdgeTupleCodec.Decode(key)
			if err != nil {
				yield(EdgeKey[K]{}, fmt.Errorf("%w: decode incoming edge key: %w", ErrInvalidRow, err))
				return
			}
			tuple.Tail, tuple.Head = tuple.Head, tuple.Tail
			edge, err := r.decodeEdgeKey(tuple)
			if err != nil {
				yield(EdgeKey[K]{}, fmt.Errorf("%w: decode incoming edge identity: %w", ErrInvalidRow, err))
				return
			}
			if !yield(edge, nil) {
				return
			}
		}
	}
}

// EnsureIncomingEdgeIndex backfills the active graph before serving. All
// chunks share the same pinned set of Edge keys and the DB writer gate.
// Interrupted chunks can be retried because they contain only derived keys.
// Publishing the completion marker does not advance the application revision.
func (r *Rows[K, V]) EnsureIncomingEdgeIndex(ctx context.Context, db *DB) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	if err := db.available(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	snap, err := db.raw.Snapshot()
	if err != nil {
		return err
	}
	defer snap.Close()

	gen := db.head.active
	if present, err := r.HasIncomingEdgeIndex(snap, gen); err != nil || present {
		return err
	}
	db.interruptKeyOrder()
	primary, err := rowcodec.FamilyPrefix(gen, rowcodec.EdgeFamily)
	if err != nil {
		return err
	}
	bounds := prefixBounds(primary)
	const pageBytes = 1 << 20
	var batch tarp.WriteBatch
	var size uint64
	for key, err := range snap.KeysRange(ctx, bounds.lower, bounds.upper) {
		if err != nil {
			return err
		}
		tuple, err := rowcodec.EdgeTupleCodec.Decode(key)
		if err != nil {
			return fmt.Errorf("%w: decode primary edge key: %w", ErrInvalidRow, err)
		}
		incoming, err := encodeIncomingEdgeKey(tuple)
		if err != nil {
			return err
		}
		recordBytes, err := rowSize(gen, incoming, nil)
		if err != nil {
			return err
		}
		if batch.Len() > 0 && (batch.Len() >= 512 || size+recordBytes > pageBytes) {
			if err := db.apply(&batch); err != nil {
				return err
			}
			batch.Reset()
			size = 0
		}
		batch.Put(incoming, nil)
		if recordBytes > pageBytes {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := db.apply(&batch); err != nil {
				return err
			}
			// Do not retain the wide arena while decoding the next primary key.
			batch = tarp.WriteBatch{}
			continue
		}
		size += recordBytes
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.MarkIncomingEdgeIndex(&batch, gen); err != nil {
		return err
	}
	return db.apply(&batch)
}
