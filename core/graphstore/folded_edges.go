package graphstore

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"iter"
	"strings"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/tarp"
)

type FoldedEdge[K comparable] struct {
	Key    EdgeKey[K]
	Detail EdgeDetail
}

type orderedSource struct {
	tail, head  string
	incarnation uint64
	entry       SourceEntry
}

func scanOrderedSources(ctx context.Context, snap *tarp.Snapshot, ranges iter.Seq2[scanBounds, error], charge func(int) error) iter.Seq2[orderedSource, error] {
	return func(yield func(orderedSource, error) bool) {
		for bounds, err := range ranges {
			if err != nil {
				yield(orderedSource{}, err)
				return
			}
			keys := snap.KeysRange(ctx, bounds.lower, bounds.upper)
			for row, err := range rowcodec.ScanSized(ctx, snap, keys, checkSourceValueWidth) {
				if err != nil {
					yield(orderedSource{}, err)
					return
				}
				if charge != nil {
					if err := charge(len(row.Key) + len(row.Value)); err != nil {
						yield(orderedSource{}, err)
						return
					}
				}
				tuple, entry, err := decodeSourceRow(row)
				if err != nil {
					yield(orderedSource{}, err)
					return
				}
				if !yield(orderedSource{tuple.Edge.Tail, tuple.Edge.Head, tuple.Incarnation, entry}, nil) {
					return
				}
			}
		}
	}
}

// EdgeBucket groups a committed header with all of its weighted sources.
// Sources is borrowed until the caller advances the iterator.
type EdgeBucket[K comparable] struct {
	EdgeEntry[K]
	Sources []SourceEntry
}

// RetainedSummary folds every retained source, including those whose deadline
// passed after commit. The caller supplies scratch storage reusable across
// buckets; the returned slice contains the sorted entries.
func (b EdgeBucket[K]) RetainedSummary(scratch []SourceEntry) (graph.EdgeSummary, []SourceEntry) {
	scratch = append(scratch[:0], b.Sources...)
	return foldSources(scratch), scratch
}

// EdgeBuckets merges the Edge and Source families in physical order, verifying
// that every Add has an owning header and belongs to its ordinal range.
func (r *Rows[K, V]) EdgeBuckets(ctx context.Context, snap *tarp.Snapshot, gen uint64, tailPrefix string) iter.Seq2[EdgeBucket[K], error] {
	return func(yield func(EdgeBucket[K], error) bool) {
		var zero EdgeBucket[K]
		edgePrefix, err := rowcodec.FamilyPrefix(gen, rowcodec.EdgeFamily)
		if err != nil {
			yield(zero, err)
			return
		}
		sourcePrefix, err := rowcodec.FamilyPrefix(gen, rowcodec.SourceFamily)
		if err != nil {
			yield(zero, err)
			return
		}
		prefix := tarp.EncodeOrderedStringPrefix(tailPrefix)
		edges := prefixBounds(append(edgePrefix, prefix...))
		sources, err := sourceRanges(ctx, snap, gen, rowcodec.SourceFamily, prefixBounds(append(sourcePrefix, prefix...)))
		if err != nil {
			yield(zero, err)
			return
		}
		next, stop := iter.Pull2(scanOrderedSources(ctx, snap, sources, nil))
		defer stop()
		source, scanErr, has := next()
		var scratch []SourceEntry
		keys := snap.KeysRange(ctx, edges.lower, edges.upper)
		for row, err := range rowcodec.ScanSized(ctx, snap, keys, checkEdgeValueWidth) {
			if err != nil {
				yield(zero, err)
				return
			}
			pair, err := rowcodec.EdgeTupleCodec.Decode(row.Key)
			if err != nil {
				yield(zero, fmt.Errorf("%w: decode edge key: %w", ErrInvalidRow, err))
				return
			}
			header, err := decodeSourceSelectionHeader(row.Value)
			if err != nil {
				yield(zero, err)
				return
			}
			edge := header.edge
			scratch = scratch[:0]
			for has && scanErr == nil {
				cmp := strings.Compare(source.tail, pair.Tail)
				if cmp == 0 {
					cmp = strings.Compare(source.head, pair.Head)
				}
				if cmp > 0 {
					break
				}
				if cmp < 0 {
					yield(zero, fmt.Errorf("%w: source without edge", ErrInvalidRow))
					return
				}
				if source.incarnation != header.incarnation {
					yield(zero, fmt.Errorf("%w: Source outside selected incarnation", ErrInvalidRow))
					return
				}
				if source.entry.ID.Ordinal > edge.LastOrdinal {
					yield(zero, fmt.Errorf("%w: Add ordinal exceeds Edge high-water mark", ErrInvalidRow))
					return
				}
				scratch = append(scratch, source.entry)
				source, scanErr, has = next()
			}
			if scanErr != nil {
				yield(zero, scanErr)
				return
			}
			k, err := r.decodeEdgeKey(pair)
			if err != nil {
				yield(zero, fmt.Errorf("%w: decode edge identity: %w", ErrInvalidRow, err))
				return
			}
			if !yield(EdgeBucket[K]{EdgeEntry: EdgeEntry[K]{k, edge}, Sources: scratch}, nil) {
				return
			}
		}
		if scanErr != nil {
			yield(zero, scanErr)
		} else if has {
			yield(zero, fmt.Errorf("%w: source without edge", ErrInvalidRow))
		}
	}
}

// FoldedEdges emits nonzero live sums and leaves endpoint visibility to the
// caller. Certified cuts stream the order projection without bucket scratch.
func (r *Rows[K, V]) FoldedEdges(ctx context.Context, view GenerationRows, tailPrefix string, now time.Time) iter.Seq2[FoldedEdge[K], error] {
	return r.foldedEdges(ctx, view, tailPrefix, now, false)
}

// OrderedFoldedEdges folds a prefix without materializing its Source buckets.
// An unmarked cut may have no matching Sources, as on a newly initialized
// graph. It cannot stream unverified Sources.
func (r *Rows[K, V]) OrderedFoldedEdges(ctx context.Context, view GenerationRows, tailPrefix string, now time.Time) iter.Seq2[FoldedEdge[K], error] {
	return r.foldedEdges(ctx, view, tailPrefix, now, true)
}

func (r *Rows[K, V]) foldedEdges(ctx context.Context, view GenerationRows, tailPrefix string, now time.Time, requireOrder bool) iter.Seq2[FoldedEdge[K], error] {
	return func(yield func(FoldedEdge[K], error) bool) {
		ready, err := view.hasSourceOrder()
		if err != nil {
			yield(FoldedEdge[K]{}, err)
			return
		}
		if ready {
			err := r.walkOrderedEdges(ctx, view.snapshot, view.generation, tailPrefix, now, false, func(entry EdgeEntry[K], summary graph.EdgeSummary, _ edgeRecoveryStats) bool {
				return summary.Weight == 0 || yield(FoldedEdge[K]{entry.Key, sourceDetail(summary)}, nil)
			})
			if err != nil {
				yield(FoldedEdge[K]{}, err)
			}
			return
		}
		if requireOrder {
			prefix, err := rowcodec.FamilyPrefix(view.generation, rowcodec.SourceFamily)
			if err != nil {
				yield(FoldedEdge[K]{}, err)
				return
			}
			prefix = append(prefix, tarp.EncodeOrderedStringPrefix(tailPrefix)...)
			for _, err := range view.snapshot.KeysPrefix(ctx, prefix) {
				if err == nil {
					err = fmt.Errorf("%w: missing certified Source order", ErrInvalidRow)
				}
				yield(FoldedEdge[K]{}, err)
				return
			}
			// With no primary Sources on this cut, the fallback can validate
			// any Edge headers without collecting a Source bucket.
		}

		var scratch []SourceEntry
		for bucket, err := range r.EdgeBuckets(ctx, view.snapshot, view.generation, tailPrefix) {
			if err != nil {
				yield(FoldedEdge[K]{}, err)
				return
			}
			scratch = scratch[:0]
			for _, source := range bucket.Sources {
				if cache.IsLiveAt(source.Source.Expiration, now) {
					scratch = append(scratch, source)
				}
			}
			if d := sourceDetail(foldSources(scratch)); d.Found && !yield(FoldedEdge[K]{bucket.Key, d}, nil) {
				return
			}
		}
	}
}

func (r *Rows[K, V]) walkOrderedEdges(ctx context.Context, snap *tarp.Snapshot, gen uint64, tailPrefix string, now time.Time, recovery bool, yield func(EdgeEntry[K], graph.EdgeSummary, edgeRecoveryStats) bool) error {
	order, err := rowcodec.FamilyPrefix(gen, rowcodec.SourceOrderFamily)
	if err != nil {
		return err
	}
	edges, err := rowcodec.FamilyPrefix(gen, rowcodec.EdgeFamily)
	if err != nil {
		return err
	}
	prefix := tarp.EncodeOrderedStringPrefix(tailPrefix)
	o := prefixBounds(append(append([]byte(nil), order...), prefix...)).after(order, false)
	e := prefixBounds(append(edges, prefix...))
	ranges, err := sourceRanges(ctx, snap, gen, rowcodec.SourceOrderFamily, o)
	if err != nil {
		return err
	}
	decodeHeader := decodeSourceSelectionHeader
	checkHeaderWidth := checkEdgeValueWidth
	if recovery {
		decodeHeader = decodeScopedEdge
		checkHeaderWidth = rowcodec.RequireValueWidth(scopedEdgeValueBytes, "scoped Edge header")
	}
	next, stop := iter.Pull2(scanSourceOrder(ctx, snap, ranges, recovery))
	defer stop()
	physical, scanErr, has := next()
	keys := snap.KeysRange(ctx, e.lower, e.upper)
	for row, err := range rowcodec.ScanSized(ctx, snap, keys, checkHeaderWidth) {
		if err != nil {
			return err
		}
		pair, err := rowcodec.EdgeTupleCodec.Decode(row.Key)
		if err != nil {
			return fmt.Errorf("%w: decode edge key: %w", ErrInvalidRow, err)
		}
		header, err := decodeHeader(row.Value)
		if err != nil {
			return err
		}
		edge := header.edge
		keyExtra := rowcodec.SourceIdentitySize
		if header.incarnation != 0 {
			keyExtra += 8
		}
		primary := make([]byte, len(row.Key), len(row.Key)+keyExtra)
		copy(primary, row.Key)
		primary[len(order)-1] = rowcodec.SourceFamily
		if header.incarnation != 0 {
			primary = binary.BigEndian.AppendUint64(primary, header.incarnation)
		}
		// The order scan already fixes the generation and family. Match
		// its bucket after that header using the primary's encoded scope.
		scope := primary[len(order):]
		fold := edgeSourceFold{now: now}
		var stats edgeRecoveryStats
		if recovery {
			fold.recovery = &stats
		}
		for has && scanErr == nil {
			locator := physical[len(order):]
			if !bytes.HasPrefix(locator, scope) {
				if bytes.Compare(locator, scope) < 0 {
					return fmt.Errorf("%w: Source order without Edge", ErrInvalidRow)
				}
				break
			}
			if err := fold.add(ctx, snap, primary, locator[len(scope):], edge.LastOrdinal, nil); err != nil {
				return err
			}
			physical, scanErr, has = next()
		}
		if scanErr != nil {
			return scanErr
		}
		if recovery && uint64(stats.retained.Count) != header.sourcePairs {
			return fmt.Errorf("%w: retained Source count differs from the selected Edge census", ErrInvalidRow)
		}
		key, err := r.decodeEdgeKey(pair)
		if err != nil {
			return err
		}
		detail := fold.live
		if !yield(EdgeEntry[K]{key, edge}, detail, stats) {
			return nil
		}
	}
	if scanErr == nil && has {
		return fmt.Errorf("%w: Source order without Edge", ErrInvalidRow)
	}
	return scanErr
}
