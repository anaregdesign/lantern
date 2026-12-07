package graphstore

import (
	"context"
	"fmt"
	"iter"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/tarp"
)

// projectedBounds narrows the next ordered tuple field to [lower,upper).
// The caller's limits are raw projected bytes; the bounds themselves need
// not be valid user identities.
func projectedBounds(prefix []byte, lower, upper string) scanBounds {
	bounds := prefixBounds(prefix)
	if lower != "" {
		bounds.lower = append(append([]byte(nil), prefix...), tarp.EncodeOrderedStringPrefix(lower)...)
	}
	if upper != "" {
		bounds.upper = append(append([]byte(nil), prefix...), tarp.EncodeOrderedStringPrefix(upper)...)
	}
	return bounds
}

// LiveVertexRange walks headers in order. Keys-only consumers never read
// attachments. Value consumers verify both families on the same cut.
func (r *Rows[K, V]) LiveVertexRange(ctx context.Context, cut GenerationRows, lower, upper string, after *K, reverse, keysOnly bool, now time.Time) iter.Seq2[VertexEntry[K, V], error] {
	return r.liveVertexRange(ctx, cut, lower, upper, after, reverse, keysOnly, now, nil, nil)
}

// LiveVertexRangeWithReadCharge produces full values in the same order as
// LiveVertexRange. admitKey runs before reconstructing each physical key,
// including both keys of elapsed rows. Before fetching an attachment, charge
// receives its matched header and encoded key width from the same cut.
// Successful reads verify the pair before evaluating liveness or decoding.
func (r *Rows[K, V]) LiveVertexRangeWithReadCharge(ctx context.Context, cut GenerationRows, lower, upper string, after *K, reverse bool, now time.Time,
	admitKey func(int) error, charge func(K, VertexHeader, int) error,
) iter.Seq2[VertexEntry[K, V], error] {
	return r.liveVertexRange(ctx, cut, lower, upper, after, reverse, false, now, charge, admitKey)
}

// LiveVertexKeyRangeWithReadAdmission visits live keys on one cut and admits
// the encoded key before reconstruction. It charges every visited key, even
// when the fixed-size header later proves the Vertex has expired.
func (r *Rows[K, V]) LiveVertexKeyRangeWithReadAdmission(ctx context.Context, cut GenerationRows,
	lower, upper string, after *K, reverse bool, now time.Time, admit func(int) error,
) iter.Seq2[VertexEntry[K, V], error] {
	return r.liveVertexRange(ctx, cut, lower, upper, after, reverse, true, now, nil, admit)
}

func (r *Rows[K, V]) liveVertexRange(ctx context.Context, cut GenerationRows, lower, upper string, after *K, reverse, keysOnly bool, now time.Time,
	charge func(K, VertexHeader, int) error, admitKey func(int) error,
) iter.Seq2[VertexEntry[K, V], error] {
	return func(yield func(VertexEntry[K, V], error) bool) {
		var zero VertexEntry[K, V]
		rangeBounds := func(family byte, p []byte) (scanBounds, error) {
			bounds := projectedBounds(p, lower, upper)
			if after != nil {
				cursor, err := r.vertexKey(cut.generation, family, *after)
				if err != nil {
					return scanBounds{}, err
				}
				bounds = bounds.after(cursor, reverse)
			}
			return bounds, nil
		}
		if !keysOnly {
			for row, err := range r.vertexRecordsInBounds(ctx, cut.snapshot, cut.generation, reverse, nil, rangeBounds, charge, admitKey) {
				if err != nil {
					yield(zero, err)
					return
				}
				if !cache.IsLiveAt(row.Vertex.Expiration, now) {
					continue
				}
				vertex, err := r.DecodeVertexBytes(row.Key, row.Vertex)
				if err != nil {
					yield(zero, err)
					return
				}
				if !yield(VertexEntry[K, V]{row.Key, vertex}, nil) {
					return
				}
			}
			return
		}
		p, err := rowcodec.FamilyPrefix(cut.generation, rowcodec.VertexMetadataFamily)
		if err != nil {
			yield(zero, err)
			return
		}
		bounds, err := rangeBounds(rowcodec.VertexMetadataFamily, p)
		if err != nil {
			yield(zero, err)
			return
		}
		keys := keysInBounds(ctx, cut.snapshot, bounds, reverse, admitKey)
		for row, err := range projectedEntries(ctx, cut.snapshot, keys, false) {
			if err != nil {
				yield(zero, err)
				return
			}
			expiration, stamp, err := parseVertexProjection(row.Value)
			if err != nil {
				yield(zero, err)
				return
			}
			if !cache.IsLiveAt(expiration, now) {
				continue
			}
			k, err := r.decodeVertexKey(row.Key)
			if err != nil {
				yield(zero, err)
				return
			}
			if !yield(VertexEntry[K, V]{k, Vertex[V]{Expiration: expiration, HLC: stamp}}, nil) {
				return
			}
		}
	}
}

func (r *Rows[K, V]) decodeVertexKey(raw []byte) (K, error) {
	var zero K
	tuple, err := rowcodec.VertexTupleCodec.Decode(raw)
	if err != nil {
		return zero, fmt.Errorf("%w: decode vertex key: %w", ErrInvalidRow, err)
	}
	k, err := r.decodeKey(tuple.Key)
	if err != nil {
		return zero, fmt.Errorf("%w: decode vertex identity: %w", ErrInvalidRow, err)
	}
	return k, nil
}

// VertexKeysRange visits keys only. A caller enforcing data policy can
// select admitted key ranges before reading potentially private values.
func (r *Rows[K, V]) VertexKeysRange(ctx context.Context, cut GenerationRows, lower, upper string, after *K, reverse bool) iter.Seq2[K, error] {
	return r.VertexKeysRangeWithReadAdmission(ctx, cut, lower, upper, after, reverse, nil)
}

// VertexKeysRangeWithReadAdmission visits the same index keys and admits
// each width before the encoded key is reconstructed.
func (r *Rows[K, V]) VertexKeysRangeWithReadAdmission(
	ctx context.Context, cut GenerationRows, lower, upper string, after *K, reverse bool, admit func(int) error,
) iter.Seq2[K, error] {
	return func(yield func(K, error) bool) {
		var zero K
		p, err := rowcodec.FamilyPrefix(cut.generation, rowcodec.VertexMetadataFamily)
		if err != nil {
			yield(zero, err)
			return
		}
		bounds := projectedBounds(p, lower, upper)
		if after != nil {
			k, err := r.vertexKey(cut.generation, rowcodec.VertexMetadataFamily, *after)
			if err != nil {
				yield(zero, err)
				return
			}
			bounds = bounds.after(k, reverse)
		}
		for key, err := range keysInBounds(ctx, cut.snapshot, bounds, reverse, admit) {
			if err != nil {
				yield(zero, err)
				return
			}
			k, err := r.decodeVertexKey(key)
			if err != nil {
				yield(zero, err)
				return
			}
			if !yield(k, nil) {
				return
			}
		}
	}
}

// EdgeTailsRange seeks distinct actual tails within the projected interval.
// Lower is inclusive so a pair cursor can resume within its last tail.
func (r *Rows[K, V]) EdgeTailsRange(ctx context.Context, cut GenerationRows, lower, upper string) iter.Seq2[K, error] {
	return r.EdgeTailsRangeWithReadAdmission(ctx, cut, lower, upper, nil)
}

// EdgeTailsRangeWithReadAdmission reserves each distinct tail's first encoded
// Edge key before Tarp reconstructs it. The key includes the first Head.
func (r *Rows[K, V]) EdgeTailsRangeWithReadAdmission(
	ctx context.Context, cut GenerationRows, lower, upper string, admit func(int) error,
) iter.Seq2[K, error] {
	return func(yield func(K, error) bool) {
		var zero K
		p, err := rowcodec.FamilyPrefix(cut.generation, rowcodec.EdgeFamily)
		if err != nil {
			yield(zero, err)
			return
		}
		bounds := projectedBounds(p, lower, upper)
		for {
			var first []byte
			for key, err := range keysInBounds(ctx, cut.snapshot, bounds, false, admit) {
				if err != nil {
					yield(zero, err)
					return
				}
				first = key
				break
			}
			if first == nil {
				return
			}
			tuple, err := rowcodec.EdgeTupleCodec.Decode(first)
			if err != nil {
				yield(zero, fmt.Errorf("%w: decode edge tuple: %w", ErrInvalidRow, err))
				return
			}
			tail, err := r.decodeKey(tuple.Tail)
			if err != nil {
				yield(zero, fmt.Errorf("%w: decode tail identity: %w", ErrInvalidRow, err))
				return
			}
			if !yield(tail, nil) {
				return
			}
			tailPrefix, err := rowcodec.VertexTupleCodec.Encode(rowcodec.VertexTuple{Header: tuple.Header, Key: tuple.Tail})
			if err != nil {
				yield(zero, err)
				return
			}
			_, bounds.lower = tarp.PrefixRange(tailPrefix)
		}
	}
}

// EdgeHeadsRange walks a half-open interval of heads on one exact tail.
// Passing after resumes strictly past that head.
func (r *Rows[K, V]) EdgeHeadsRange(ctx context.Context, cut GenerationRows, tail K, lower, upper string, after *K) iter.Seq2[K, error] {
	return r.edgeHeadsRange(ctx, cut, tail, lower, upper, after, nil)
}

// EdgeHeadsRangeWithReadAdmission visits the same range as EdgeHeadsRange
// and reserves the full encoded Edge key before Tarp reconstructs it.
func (r *Rows[K, V]) EdgeHeadsRangeWithReadAdmission(
	ctx context.Context, cut GenerationRows, tail K, lower, upper string, after *K, admit func(int) error,
) iter.Seq2[K, error] {
	return r.edgeHeadsRange(ctx, cut, tail, lower, upper, after, admit)
}

func (r *Rows[K, V]) edgeHeadsRange(ctx context.Context, cut GenerationRows, tail K, lower, upper string, after *K, admit func(int) error) iter.Seq2[K, error] {
	return func(yield func(K, error) bool) {
		var zero K
		p, err := r.vertexKey(cut.generation, rowcodec.EdgeFamily, tail)
		if err != nil {
			yield(zero, err)
			return
		}
		bounds := projectedBounds(p, lower, upper)
		if after != nil {
			k, err := r.edgeKey(cut.generation, rowcodec.EdgeFamily, EdgeKey[K]{Tail: tail, Head: *after})
			if err != nil {
				yield(zero, err)
				return
			}
			bounds = bounds.after(k, false)
		}
		for key, err := range keysInBounds(ctx, cut.snapshot, bounds, false, admit) {
			if err != nil {
				yield(zero, err)
				return
			}
			tuple, err := rowcodec.EdgeTupleCodec.Decode(key)
			if err != nil {
				yield(zero, fmt.Errorf("%w: decode edge tuple: %w", ErrInvalidRow, err))
				return
			}
			head, err := r.decodeKey(tuple.Head)
			if err != nil {
				yield(zero, fmt.Errorf("%w: decode head identity: %w", ErrInvalidRow, err))
				return
			}
			if !yield(head, nil) {
				return
			}
		}
	}
}
