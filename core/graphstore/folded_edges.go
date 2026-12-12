package graphstore

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"iter"
	"time"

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

// OrderedFoldedEdges streams nonzero live sums for a tail prefix and leaves
// endpoint visibility to the caller. A cut without an order marker may serve
// a prefix only after proving that it contains no primary Sources.
func (r *Rows[K, V]) OrderedFoldedEdges(ctx context.Context, view GenerationRows, tailPrefix string, now time.Time) iter.Seq2[FoldedEdge[K], error] {
	return func(yield func(FoldedEdge[K], error) bool) {
		ready, err := view.hasSourceOrder()
		if err != nil {
			yield(FoldedEdge[K]{}, err)
			return
		}
		if !ready {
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
		}

		err = r.walkOrderedEdges(ctx, view.snapshot, view.generation, tailPrefix, now, false, func(entry EdgeEntry[K], summary graph.EdgeSummary, _ edgeRecoveryStats) bool {
			return summary.Weight == 0 || yield(FoldedEdge[K]{entry.Key, sourceDetail(summary)}, nil)
		})
		if err != nil {
			yield(FoldedEdge[K]{}, err)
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
