package graphstore

import (
	"context"
	"fmt"
	"iter"
	"time"

	"github.com/anaregdesign/tarp"
)

// EdgeRecoverySummary describes one retained bucket at a pinned cut.
// Count includes a live reset source. An Edge may have live Sources and zero weight.
// RetainedAdds counts the physical Add rows, including expired rows.
// Retained summarizes all retained contributions, including expired ones.
type EdgeRecoverySummary[K comparable] struct {
	EdgeEntry[K]
	EdgeSummary
	RetainedAdds uint64
	Retained     EdgeSummary
	Expired      bool
}

type edgeRecoveryStats struct {
	sources  uint64
	retained EdgeSummary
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
		err = r.walkOrderedEdges(ctx, snap, gen, "", now, true, func(edge EdgeEntry[K], summary EdgeSummary, stats edgeRecoveryStats) bool {
			sources += stats.sources
			stopped = !yield(orderedEdgeSummary(edge, summary, stats), nil)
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

func orderedEdgeSummary[K comparable](edge EdgeEntry[K], summary EdgeSummary, stats edgeRecoveryStats) EdgeRecoverySummary[K] {
	return EdgeRecoverySummary[K]{
		EdgeEntry: edge, EdgeSummary: summary,
		RetainedAdds: stats.sources, Retained: stats.retained, Expired: stats.expired,
	}
}

func scanSourceOrder(ctx context.Context, snap *tarp.Snapshot, bounds scanBounds, verify bool) iter.Seq2[[]byte, error] {
	if !verify {
		return snap.KeysRange(ctx, bounds.lower, bounds.upper)
	}
	return func(yield func([]byte, error) bool) {
		for row, err := range snap.ScanRange(ctx, bounds.lower, bounds.upper) {
			if err == nil && len(row.Value) != 0 {
				err = fmt.Errorf("%w: nonempty Source order key", ErrInvalidRow)
			}
			if !yield(row.Key, err) || err != nil {
				return
			}
		}
	}
}

func verifyRecoverySourceCount(ctx context.Context, snap *tarp.Snapshot, gen, count uint64) error {
	prefix, err := familyPrefix(gen, sourceFamily)
	if err != nil {
		return err
	}
	bounds := prefixBounds(prefix)
	// Every distinct projected key already resolved to its canonical identity
	// and HLC. The counts must agree to rule out uncovered Source rows.
	for _, err := range snap.KeysRange(ctx, bounds.lower, bounds.upper) {
		if err != nil {
			return err
		}
		if count == 0 {
			return fmt.Errorf("%w: Source missing from order projection", ErrInvalidRow)
		}
		count--
	}
	if count != 0 {
		return fmt.Errorf("%w: inconsistent Source order count", ErrInvalidRow)
	}
	return ctx.Err()
}
