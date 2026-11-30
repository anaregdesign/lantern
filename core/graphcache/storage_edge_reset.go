package graphcache

import (
	"context"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

// pendingStoredResetReader describes a live Put's applied image without
// owning the retained Source suffix. The reset row and deadlines are fixed
// at application; newer explicit Sources remain in the selected graph cut.
type pendingStoredResetReader[S comparable, T any] struct {
	base         *storedEdgeReader[S, T]
	lineage      uint64
	before       graphstore.Edge
	after        graphstore.Edge
	beforeReset  graphstore.Source
	reset        graphstore.Source
	hadReset     bool
	pruneThrough time.Time
}

type storedLiveResetPlanner interface {
	planLiveReset(graphstore.Edge, weightValue, time.Time) (weightReader, graph.EdgeSummary, error)
}

// Caller owns w.mu. Small buckets and other journal types continue through
// the existing resident path.
func (w *weight) applyStoredLiveResetLocked(reset weightValue, now time.Time) (handled, applied bool) {
	if !w.cold || reset.hlc == (hlc.Timestamp{}) || !cache.IsLiveAt(reset.expiration, now) || w.stored.Count <= weightCompactMin {
		return false, false
	}
	planner, ok := w.reader.(storedLiveResetPlanner)
	if !ok {
		return false, false
	}
	header := graphstore.Edge{HLC: w.lastHLC, LastOrdinal: w.lastOrdinal}
	reader, summary, err := planner.planLiveReset(header, reset, now)
	if err != nil {
		return true, false
	}
	if summary.Count == 0 {
		return false, false
	}
	if reader == nil {
		// A complete reset owns just one Source and can use the normal
		// resident replacement writer without a pinned repair journal.
		w.cold, w.needsSort = false, false
		w.values = []weightValue{reset}
		w.changes = nil
	} else {
		w.reader = reader
		w.changes = sourceChanges{graphstore.SourceID{}: {source: reset.sourceEntry().Source}}
		w.stored, w.storedSummaryInvalid = summary, false
	}
	w.sum, w.minExp, w.lastFlushLen = summary.Weight, summary.Earliest, summary.Count
	w.lastHLC = reset.hlc
	return true, true
}

func (r *storedEdgeReader[S, T]) planLiveReset(expected graphstore.Edge, reset weightValue, now time.Time) (weightReader, graph.EdgeSummary, error) {
	if !r.store.sourceOrderVerified.Load() {
		return nil, graph.EdgeSummary{}, nil
	}
	var plan weightReader
	var summary graph.EdgeSummary
	err := r.read(func(view *graphstore.ReadView, header graphstore.Edge) error {
		if header != expected {
			return graphstore.ErrInvalidRow
		}
		var err error
		plan, summary, err = r.planLiveResetOn(view, header, reset, now, now)
		return err
	})
	return plan, summary, err
}

// Repeated Puts to the same Edge share the pinned base and need no resident
// intermediate result. A later application cannot restore pruned deadlines.
func (r *pendingStoredResetReader[S, T]) planLiveReset(expected graphstore.Edge, reset weightValue, now time.Time) (weightReader, graph.EdgeSummary, error) {
	var plan weightReader
	var summary graph.EdgeSummary
	cutoff := now
	if r.pruneThrough.After(cutoff) {
		cutoff = r.pruneThrough
	}
	err := r.base.read(func(view *graphstore.ReadView, header graphstore.Edge) error {
		if expected != r.after {
			return graphstore.ErrInvalidRow
		}
		if _, _, err := r.committedReset(view, header); err != nil {
			return err
		}
		var err error
		plan, summary, err = r.base.planLiveResetOn(view, header, reset, now, cutoff)
		return err
	})
	return plan, summary, err
}

func (r *storedEdgeReader[S, T]) planLiveResetOn(view *graphstore.ReadView, header graphstore.Edge, reset weightValue, now, cutoff time.Time) (weightReader, graph.EdgeSummary, error) {
	plan := &pendingStoredResetReader[S, T]{
		base: r, lineage: view.Lineage(), before: header,
		after: graphstore.Edge{HLC: reset.hlc, LastOrdinal: header.LastOrdinal},
		reset: reset.sourceEntry().Source, pruneThrough: cutoff,
	}
	var summary graph.EdgeSummary
	err := plan.walk(context.Background(), view, header, func(id graphstore.SourceID, source graphstore.Source) error {
		if cache.IsLiveAt(source.Expiration, now) {
			summary.AddSource(source.Weight, source.Expiration, id.ContribID != (ContribID{}))
		}
		return nil
	})
	if err != nil || summary.Count == 1 {
		return nil, summary, err
	}
	plan.beforeReset, plan.hadReset, err = r.store.rows.GetSource(view.Snapshot, view.Generation, r.key, graphstore.SourceID{})
	return plan, summary, err
}

func (r *pendingStoredResetReader[S, T]) checkCut(view *graphstore.ReadView) error {
	if view.Database() != r.base.store.db || view.Lineage() != r.lineage {
		return graphstore.ErrGenerationChanged
	}
	return nil
}

func (r *pendingStoredResetReader[S, T]) committedReset(view *graphstore.ReadView, header graphstore.Edge) (graphstore.Source, bool, error) {
	if err := r.checkCut(view); err != nil {
		return graphstore.Source{}, false, err
	}
	old, found, err := r.base.store.rows.GetSource(view.Snapshot, view.Generation, r.base.key, graphstore.SourceID{})
	if err != nil {
		return graphstore.Source{}, false, err
	}
	if header == r.before && found == r.hadReset && (!found || old.Equal(r.beforeReset)) ||
		header == r.after && found && old.Equal(r.reset) {
		return old, found, nil
	}
	return graphstore.Source{}, false, fmt.Errorf("%w: committed Edge reset changed before repair", graphstore.ErrInvalidRow)
}

func (r *pendingStoredResetReader[S, T]) keeps(id graphstore.SourceID, row graphstore.Source) bool {
	return id.ContribID != (ContribID{}) && r.after.HLC.Less(row.HLC) && cache.IsLiveAt(row.Expiration, r.pruneThrough)
}

func (r *pendingStoredResetReader[S, T]) walk(ctx context.Context, view *graphstore.ReadView, header graphstore.Edge, visit func(graphstore.SourceID, graphstore.Source) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := visit(graphstore.SourceID{}, r.reset); err != nil {
		return err
	}
	return r.base.store.rows.VisitOrderedEdgeSourcesAfter(ctx, view, r.base.key, header, r.after.HLC, func(id graphstore.SourceID, row graphstore.Source) error {
		if r.keeps(id, row) {
			return visit(id, row)
		}
		return nil
	})
}

func (r *pendingStoredResetReader[S, T]) visitPinned(ctx context.Context, view *graphstore.ReadView, header graphstore.Edge, present bool, visit func(graphstore.SourceID, graphstore.Source) error) error {
	if !present {
		return graphstore.ErrInvalidRow
	}
	if _, _, err := r.committedReset(view, header); err != nil {
		return err
	}
	return r.walk(ctx, view, header, visit)
}

func (r *pendingStoredResetReader[S, T]) visit(visit func(graphstore.SourceID, graphstore.Source) error) error {
	return r.base.read(func(view *graphstore.ReadView, header graphstore.Edge) error {
		return r.visitPinned(context.Background(), view, header, true, visit)
	})
}

func (r *pendingStoredResetReader[S, T]) summaryAt(now time.Time) (graph.EdgeSummary, error) {
	var summary graph.EdgeSummary
	err := r.visit(func(id graphstore.SourceID, source graphstore.Source) error {
		if cache.IsLiveAt(source.Expiration, now) {
			summary.AddSource(source.Weight, source.Expiration, id.ContribID != (ContribID{}))
		}
		return nil
	})
	return summary, err
}

func (r *pendingStoredResetReader[S, T]) values() ([]weightValue, error) {
	var values []weightValue
	err := r.visit(func(id graphstore.SourceID, source graphstore.Source) error {
		values = append(values, weightFromSource(graphstore.SourceEntry{ID: id, Source: source}))
		return nil
	})
	return values, err
}

func (*pendingStoredResetReader[S, T]) resetFollowsSources(graphstore.Edge, hlc.Timestamp) (bool, error) {
	return false, nil
}

// Store only the new reset row and removals. Retained Source and order rows
// already belong to the active cut and survive both batch and spooled writes.
func (r *pendingStoredResetReader[S, T]) storeRows(ctx context.Context, rows *graphstore.Rows[S, T], snapshot *tarp.Snapshot, batch graphstore.Writer, generation uint64) error {
	key := r.base.key
	return r.base.store.withBorrowedRows(snapshot, generation, func(view *graphstore.ReadView) error {
		header, found, err := rows.GetEdge(snapshot, generation, key)
		if err != nil {
			return err
		}
		if !found {
			return graphstore.ErrInvalidRow
		}
		old, hadReset, err := r.committedReset(view, header)
		if err != nil {
			return err
		}
		resetID := graphstore.SourceID{}
		for row, err := range rows.Sources(ctx, snapshot, generation, key) {
			if err != nil {
				return err
			}
			if row.ID.Ordinal > header.LastOrdinal {
				return graphstore.ErrInvalidRow
			}
			if row.ID != resetID && !r.keeps(row.ID, row.Source) {
				if err := rows.ReplaceSource(batch, generation, key, row.ID, &row.Source, nil); err != nil {
					return err
				}
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !hadReset || !old.Equal(r.reset) {
			var before *graphstore.Source
			if hadReset {
				before = &old
			}
			if err := rows.ReplaceSource(batch, generation, key, resetID, before, &r.reset); err != nil {
				return err
			}
		}
		return rows.UpdateEdge(batch, generation, key, r.after)
	})
}
