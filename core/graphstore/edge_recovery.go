package graphstore

import (
	"context"
	"fmt"
	"iter"
	"time"

	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/tarp"
)

// EdgeRecoverySummary describes one retained bucket at a pinned cut.
// EdgeSummary describes the live sources. Retained also includes expired
// rows awaiting physical reclamation.
type EdgeRecoverySummary[K comparable] struct {
	EdgeEntry[K]
	graph.EdgeSummary
	Retained graph.EdgeSummary
	Expired  bool
}

type edgeRecoveryStats struct {
	retained graph.EdgeSummary
	expired  bool
}

// EdgeRecoverySummaries streams every Edge header and its live aggregate
// from a marked cut. Exhaust the sequence to verify that every physically
// retained Source is represented exactly once by the order projection.
func (r *Rows[K, V]) EdgeRecoverySummaries(ctx context.Context, snap *tarp.Snapshot, gen uint64, now time.Time) iter.Seq2[EdgeRecoverySummary[K], error] {
	return func(yield func(EdgeRecoverySummary[K], error) bool) {
		var zero EdgeRecoverySummary[K]
		ready, err := hasSourceOrder(snap, gen)
		if err == nil && !ready {
			err = fmt.Errorf("%w: Source order missing at recovery cut", ErrInvalidRow)
		}
		if err != nil {
			yield(zero, err)
			return
		}
		var sources uint64
		var stopped bool
		err = r.walkOrderedEdges(ctx, snap, gen, "", now, true, func(edge EdgeEntry[K], live graph.EdgeSummary, stats edgeRecoveryStats) bool {
			sources += uint64(stats.retained.Count)
			stopped = !yield(orderedEdgeSummary(edge, live, stats), nil)
			return !stopped
		})
		if err == nil && !stopped {
			err = verifyRecoverySourceCount(ctx, snap, gen, sources)
		}
		if err != nil {
			yield(zero, err)
		}
	}
}

func orderedEdgeSummary[K comparable](edge EdgeEntry[K], live graph.EdgeSummary, stats edgeRecoveryStats) EdgeRecoverySummary[K] {
	return EdgeRecoverySummary[K]{
		EdgeEntry: edge, EdgeSummary: live, Retained: stats.retained, Expired: stats.expired,
	}
}

func scanSourceOrder(ctx context.Context, snap *tarp.Snapshot, ranges iter.Seq2[scanBounds, error], verify bool) iter.Seq2[[]byte, error] {
	return func(yield func([]byte, error) bool) {
		checkWidth := rowcodec.RequireValueWidth(0, "Source order key")
		for bounds, err := range ranges {
			if err != nil {
				yield(nil, err)
				return
			}
			if !verify {
				for key, err := range snap.KeysRange(ctx, bounds.lower, bounds.upper) {
					if !yield(key, err) || err != nil {
						return
					}
				}
				continue
			}
			keys := snap.KeysRange(ctx, bounds.lower, bounds.upper)
			for row, err := range rowcodec.ScanSized(ctx, snap, keys, checkWidth) {
				if !yield(row.Key, err) || err != nil {
					return
				}
			}
		}
	}
}

func verifyRecoverySourceCount(ctx context.Context, snap *tarp.Snapshot, gen, count uint64) error {
	prefix, err := rowcodec.FamilyPrefix(gen, rowcodec.SourceFamily)
	if err != nil {
		return err
	}
	ranges, err := sourceRanges(ctx, snap, gen, rowcodec.SourceFamily, prefixBounds(prefix))
	if err != nil {
		return err
	}
	// Every distinct projected key already resolved to its canonical identity
	// and HLC. The counts must agree to rule out uncovered Source rows.
	for bounds, err := range ranges {
		if err != nil {
			return err
		}
		for _, err := range snap.KeysRange(ctx, bounds.lower, bounds.upper) {
			if err != nil {
				return err
			}
			if count == 0 {
				return fmt.Errorf("%w: Source missing from order projection", ErrInvalidRow)
			}
			count--
		}
	}
	if count != 0 {
		return fmt.Errorf("%w: inconsistent Source order count", ErrInvalidRow)
	}
	return ctx.Err()
}
