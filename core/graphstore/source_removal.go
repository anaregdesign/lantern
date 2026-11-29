package graphstore

import (
	"context"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/tarp"
)

// SourceRemoval is the postimage of filtering one committed bucket. It keeps
// a header, a summary and the selection predicate, regardless of bucket size.
// The caller serializes graph changes from planning through publication.
type SourceRemoval[K comparable] struct {
	key        EdgeKey[K]
	generation uint64
	before     Edge
	after      Edge
	keep       func(SourceID, Source) bool
	total      int
	remaining  graph.EdgeSummary
}

func (p SourceRemoval[K]) Header() Edge { return p.after }

func (p SourceRemoval[K]) Remaining() graph.EdgeSummary { return p.remaining }

// PlanSourceRemoval folds the selected survivors in the canonical float32
// order. The supplied headers and predicate belong to this pinned edit. Keep
// must be deterministic and use the caller's sampled application time.
func (r *Rows[K, V]) PlanSourceRemoval(ctx context.Context, view *ReadView, key EdgeKey[K], before, after Edge, now time.Time, keep func(SourceID, Source) bool) (SourceRemoval[K], error) {
	if keep == nil {
		return SourceRemoval[K]{}, fmt.Errorf("%w: missing source retention rule", ErrInvalidRow)
	}
	total := 0
	summary, err := r.SummarizeEdgeSources(ctx, view.Snapshot, view.Generation, key, before, now, func(id SourceID, source Source) bool {
		total++
		return keep(id, source)
	})
	if err != nil {
		return SourceRemoval[K]{}, err
	}
	return SourceRemoval[K]{key: key, generation: view.Generation, before: before, after: after, keep: keep, total: total, remaining: summary.Retained}, nil
}

// StageSourceRemoval streams the same predicate into the caller's atomic
// batch. Lantern retains no list of the affected Sources. The publication gate
// may allow unrelated service commits but must exclude conflicting graph writes.
func (r *Rows[K, V]) StageSourceRemoval(ctx context.Context, snap *tarp.Snapshot, b Writer, gen uint64, plan SourceRemoval[K]) error {
	if plan.generation != gen || plan.keep == nil {
		return fmt.Errorf("%w: source edit crossed a graph generation", ErrInvalidRow)
	}
	header, found, err := r.GetEdge(snap, gen, plan.key)
	if err != nil {
		return err
	}
	if !found || header != plan.before {
		return fmt.Errorf("%w: source edit header changed before publication", ErrInvalidRow)
	}
	var total, kept int
	for entry, err := range r.Sources(ctx, snap, gen, plan.key) {
		if err != nil {
			return err
		}
		if entry.ID.Ordinal > header.LastOrdinal {
			return fmt.Errorf("%w: invalid source ordinal", ErrInvalidRow)
		}
		total++
		if plan.keep(entry.ID, entry.Source) {
			kept++
			continue
		}
		if err := r.ReplaceSource(b, gen, plan.key, entry.ID, &entry.Source, nil); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if total != plan.total || kept != plan.remaining.Count {
		return fmt.Errorf("%w: source edit differs from its ordered plan", ErrInvalidRow)
	}
	if kept == 0 {
		return r.DeleteEdge(b, gen, plan.key)
	}
	if plan.after != header {
		return r.UpdateEdge(b, gen, plan.key, plan.after)
	}
	return nil
}
