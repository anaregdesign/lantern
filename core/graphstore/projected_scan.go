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

// LiveVertexRange performs one ordered Tarp scan. Keys-only consumers inspect
// the fixed expiration metadata and never decode the application value.
func (r *Rows[K, V]) LiveVertexRange(ctx context.Context, cut GenerationRows, lower, upper string, after *K, reverse, keysOnly bool, now time.Time) iter.Seq2[VertexEntry[K, V], error] {
	return func(yield func(VertexEntry[K, V], error) bool) {
		var zero VertexEntry[K, V]
		family := rowcodec.VertexFamily
		if keysOnly {
			family = rowcodec.VertexMetadataFamily
		}
		p, err := rowcodec.FamilyPrefix(cut.generation, family)
		if err != nil {
			yield(zero, err)
			return
		}
		bounds := projectedBounds(p, lower, upper)
		if after != nil {
			cursor, err := r.vertexKey(cut.generation, family, *after)
			if err != nil {
				yield(zero, err)
				return
			}
			bounds = bounds.after(cursor, reverse)
		}
		scan := cut.snapshot.ScanRange(ctx, bounds.lower, bounds.upper, scanOptions(reverse)...)
		if keysOnly {
			scan = projectedEntries(ctx, cut.snapshot, bounds, reverse)
		}
		for row, err := range scan {
			if err != nil {
				yield(zero, err)
				return
			}
			var v Vertex[V]
			if keysOnly {
				v.Expiration, v.HLC, err = parseVertexProjection(row.Value)
			} else {
				v.Expiration, v.HLC, err = rowcodec.ParseMetadata(row.Value)
			}
			if err != nil {
				yield(zero, err)
				return
			}
			if !cache.IsLiveAt(v.Expiration, now) {
				continue
			}
			k, err := r.decodeVertexKey(row.Key)
			if err != nil {
				yield(zero, err)
				return
			}
			if !keysOnly {
				v.Value, err = r.decodeVertexValue(k, v.Expiration, row.Value[rowcodec.MetadataSize:])
				if err != nil {
					yield(zero, err)
					return
				}
			}
			if !yield(VertexEntry[K, V]{k, v}, nil) {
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
	return func(yield func(K, error) bool) {
		var zero K
		p, err := rowcodec.FamilyPrefix(cut.generation, rowcodec.VertexFamily)
		if err != nil {
			yield(zero, err)
			return
		}
		bounds := projectedBounds(p, lower, upper)
		if after != nil {
			k, err := r.vertexKey(cut.generation, rowcodec.VertexFamily, *after)
			if err != nil {
				yield(zero, err)
				return
			}
			bounds = bounds.after(k, reverse)
		}
		for key, err := range cut.snapshot.KeysRange(ctx, bounds.lower, bounds.upper, scanOptions(reverse)...) {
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
			for key, err := range cut.snapshot.KeysRange(ctx, bounds.lower, bounds.upper) {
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
		for key, err := range cut.snapshot.KeysRange(ctx, bounds.lower, bounds.upper) {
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
