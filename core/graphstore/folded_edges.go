package graphstore

import (
	"bytes"
	"context"
	"fmt"
	"iter"
	"strings"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/tarp"
)

type FoldedEdge[K comparable] struct {
	Key    EdgeKey[K]
	Detail EdgeDetail
}

type orderedSource struct {
	tail, head string
	entry      SourceEntry
}

func scanOrderedSources(ctx context.Context, snap *tarp.Snapshot, bounds scanBounds, charge func(int) error) iter.Seq2[orderedSource, error] {
	return func(yield func(orderedSource, error) bool) {
		for row, err := range snap.ScanRange(ctx, bounds.lower, bounds.upper) {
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
			tuple, err := sourceTupleCodec.Decode(row.Key)
			if err != nil {
				yield(orderedSource{}, fmt.Errorf("%w: decode source key: %w", ErrInvalidRow, err))
				return
			}
			id, err := sourceIdentity(tuple)
			if err != nil {
				yield(orderedSource{}, err)
				return
			}
			value, err := decodeAdd(row.Value)
			if err != nil {
				yield(orderedSource{}, err)
				return
			}
			if !yield(orderedSource{tuple.Edge.Tail, tuple.Edge.Head, SourceEntry{id, value}}, nil) {
				return
			}
		}
	}
}

// EdgeBucket groups a committed header with its retained contributions.
// The bucket is borrowed until the caller advances the iterator.
type EdgeBucket[K comparable] struct {
	EdgeEntry[K]
	sources []SourceEntry
}

// AllSources enumerates the borrowed bucket's contributions by identity.
func (b EdgeBucket[K]) AllSources() iter.Seq[SourceEntry] {
	return func(yield func(SourceEntry) bool) {
		if source, exists := b.Edge.ResetSource(); exists && !yield(SourceEntry{Source: source}) {
			return
		}
		for _, entry := range b.sources {
			if !yield(entry) {
				return
			}
		}
	}
}

// SourceCount returns the retained contribution count including any reset.
func (b EdgeBucket[K]) SourceCount() int {
	count := len(b.sources)
	if b.Edge.inlineSource != nil {
		count++
	}
	return count
}

// RetainedSummary folds every retained source, including those whose deadline
// passed after commit. The caller supplies scratch storage reusable across
// buckets; the returned slice contains the sorted entries.
func (b EdgeBucket[K]) RetainedSummary(scratch []SourceEntry) (EdgeSummary, []SourceEntry) {
	scratch = scratch[:0]
	if b.Edge.inlineSource != nil {
		scratch = append(scratch, SourceEntry{Source: *b.Edge.inlineSource})
	}
	scratch = append(scratch, b.sources...)
	return foldSources(scratch), scratch
}

// EdgeBuckets merges the Edge and Source families in physical order, verifying
// that every Add has an owning header and belongs to its ordinal range.
func (r *Rows[K, V]) EdgeBuckets(ctx context.Context, snap *tarp.Snapshot, gen uint64, tailPrefix string) iter.Seq2[EdgeBucket[K], error] {
	return func(yield func(EdgeBucket[K], error) bool) {
		var zero EdgeBucket[K]
		edgePrefix, err := familyPrefix(gen, edgeFamily)
		if err != nil {
			yield(zero, err)
			return
		}
		sourcePrefix, err := familyPrefix(gen, sourceFamily)
		if err != nil {
			yield(zero, err)
			return
		}
		prefix := tarp.EncodeOrderedStringPrefix(tailPrefix)
		edges := prefixBounds(append(edgePrefix, prefix...))
		sources := prefixBounds(append(sourcePrefix, prefix...))
		next, stop := iter.Pull2(scanOrderedSources(ctx, snap, sources, nil))
		defer stop()
		source, scanErr, has := next()
		var scratch []SourceEntry
		for row, err := range snap.ScanRange(ctx, edges.lower, edges.upper) {
			if err != nil {
				yield(zero, err)
				return
			}
			pair, err := edgeTupleCodec.Decode(row.Key)
			if err != nil {
				yield(zero, fmt.Errorf("%w: decode edge key: %w", ErrInvalidRow, err))
				return
			}
			edge, err := decodeEdge(row.Value)
			if err != nil {
				yield(zero, err)
				return
			}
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
			if !yield(EdgeBucket[K]{EdgeEntry: EdgeEntry[K]{k, edge}, sources: scratch}, nil) {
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

// BackupEdges emits nonzero live sums with graph-only backup expiration.
// The caller checks endpoint visibility. Certified cuts stream the order
// projection without bucket scratch.
func (r *Rows[K, V]) BackupEdges(ctx context.Context, snap *tarp.Snapshot, gen uint64, tailPrefix string, now time.Time) iter.Seq2[FoldedEdge[K], error] {
	return func(yield func(FoldedEdge[K], error) bool) {
		ready, err := hasSourceOrder(snap, gen)
		if err != nil {
			yield(FoldedEdge[K]{}, err)
			return
		}
		if ready {
			err := r.walkOrderedEdges(ctx, snap, gen, tailPrefix, now, false, func(entry EdgeEntry[K], summary EdgeSummary, _ edgeRecoveryStats) bool {
				detail := summary.backupDetail()
				return !detail.Found || yield(FoldedEdge[K]{entry.Key, detail}, nil)
			})
			if err != nil {
				yield(FoldedEdge[K]{}, err)
			}
			return
		}
		var scratch []SourceEntry
		for bucket, err := range r.EdgeBuckets(ctx, snap, gen, tailPrefix) {
			if err != nil {
				yield(FoldedEdge[K]{}, err)
				return
			}
			scratch = scratch[:0]
			for source := range bucket.AllSources() {
				if cache.IsLiveAt(source.Source.Expiration, now) {
					scratch = append(scratch, source)
				}
			}
			if d := foldSources(scratch).backupDetail(); d.Found && !yield(FoldedEdge[K]{bucket.Key, d}, nil) {
				return
			}
		}
	}
}

func (r *Rows[K, V]) walkOrderedEdges(ctx context.Context, snap *tarp.Snapshot, gen uint64, tailPrefix string, now time.Time, recovery bool, yield func(EdgeEntry[K], EdgeSummary, edgeRecoveryStats) bool) error {
	order, err := familyPrefix(gen, sourceOrderFamily)
	if err != nil {
		return err
	}
	edges, err := familyPrefix(gen, edgeFamily)
	if err != nil {
		return err
	}
	prefix := tarp.EncodeOrderedStringPrefix(tailPrefix)
	o := prefixBounds(append(append([]byte(nil), order...), prefix...)).after(order, false)
	e := prefixBounds(append(edges, prefix...))
	next, stop := iter.Pull2(scanSourceOrder(ctx, snap, o, recovery))
	defer stop()
	physical, scanErr, has := next()
	for row, err := range snap.ScanRange(ctx, e.lower, e.upper) {
		if err != nil {
			return err
		}
		pair, err := edgeTupleCodec.Decode(row.Key)
		if err != nil {
			return fmt.Errorf("%w: decode edge key: %w", ErrInvalidRow, err)
		}
		edge, err := decodeEdge(row.Value)
		if err != nil {
			return err
		}
		pair.Header.Family = sourceOrderFamily
		bucket, err := edgeTupleCodec.Encode(pair)
		if err != nil {
			return err
		}
		fold := edgeSourceFold{inline: edge.inlineSource, now: now}
		var stats edgeRecoveryStats
		if recovery {
			fold.recovery = &stats
		}
		for has && scanErr == nil {
			if !bytes.HasPrefix(physical, bucket) {
				if bytes.Compare(physical, bucket) < 0 {
					return fmt.Errorf("%w: Source order without Edge", ErrInvalidRow)
				}
				break
			}
			ordered, err := decodeSourceOrderKey(physical)
			if err != nil {
				return err
			}
			if err := fold.add(snap, ordered, edge.LastOrdinal, nil); err != nil {
				return err
			}
			physical, scanErr, has = next()
		}
		if scanErr != nil {
			return scanErr
		}
		key, err := r.decodeEdgeKey(pair)
		if err != nil {
			return err
		}
		detail := fold.finish()
		if !yield(EdgeEntry[K]{key, edge}, detail, stats) {
			return nil
		}
	}
	if scanErr == nil && has {
		return fmt.Errorf("%w: Source order without Edge", ErrInvalidRow)
	}
	return scanErr
}
