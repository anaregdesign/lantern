package graphstore

import (
	"context"
	"crypto/sha256"
	"fmt"
	"hash"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

// SourceRemoval is the postimage of filtering one committed bucket. It keeps
// a header, a summary and a predicate or a bounded set of admitted survivors.
// The caller serializes graph changes from planning through publication.
type SourceRemoval[K comparable] struct {
	key        EdgeKey[K]
	generation uint64
	before     Edge
	after      Edge
	keep       func(SourceID, Source) bool
	total      int
	remaining  graph.EdgeSummary
	retirement *MaskedEdgeSourceRetirement[K]
}

func (p SourceRemoval[K]) Header() Edge { return p.after }

func (p SourceRemoval[K]) Remaining() graph.EdgeSummary { return p.remaining }

// RetiresScope reports whether the selected commit requires a retirement slot.
func (p SourceRemoval[K]) RetiresScope() bool { return p.retirement != nil }

// CopiesSurvivors reports whether the selected mask still has to write these
// survivor rows in the final publication.
func (p *SourceRemoval[K]) CopiesSurvivors() bool {
	return p != nil && p.retirement.CopiesSurvivors()
}

// PromoteSourceRemoval prewrites the same survivors without changing the
// prepared Delete postimage or its sampled application time.
func (r *Rows[K, V]) PromoteSourceRemoval(ctx context.Context, budget *EdgeSourceRetirementBudget, plan *SourceRemoval[K]) error {
	if plan == nil {
		return nil
	}
	return r.PromoteMaskedEdgeSourceRetirement(ctx, budget, plan.retirement)
}

// PlanSourceRemoval folds the selected survivors in the canonical float32
// order. The supplied headers and predicate belong to this pinned edit. Keep
// must be deterministic and use the caller's sampled application time.
func (r *Rows[K, V]) PlanSourceRemoval(ctx context.Context, view *ReadView, key EdgeKey[K], before, after Edge, now time.Time, keep func(SourceID, Source) bool) (SourceRemoval[K], error) {
	if keep == nil {
		return SourceRemoval[K]{}, fmt.Errorf("%w: missing source retention rule", ErrInvalidRow)
	}
	return r.planSourceRemoval(ctx, view, key, before, after, now, keep)
}

// PlanSourceRemovalWithRetirement stages a whole bucket or an admitted Source
// suffix by replacing its incarnation. The keep predicate for the streaming
// fallback must match the selected mask: no Sources for wholeScope, otherwise
// only live explicit Sources strictly newer than through.
func (r *Rows[K, V]) PlanSourceRemovalWithRetirement(ctx context.Context, view *ReadView, key EdgeKey[K], before, after Edge, now time.Time,
	through hlc.Timestamp, wholeScope bool, budget *EdgeSourceRetirementBudget, keep func(SourceID, Source) bool,
) (SourceRemoval[K], error) {
	if keep == nil {
		return SourceRemoval[K]{}, fmt.Errorf("%w: missing source retention rule", ErrInvalidRow)
	}
	if budget == nil {
		return r.planSourceRemoval(ctx, view, key, before, after, now, keep)
	}
	entry := EdgeEntry[K]{Key: key, Edge: before}
	var retirement *MaskedEdgeSourceRetirement[K]
	var err error
	if wholeScope {
		retirement, err = r.prepareWholeEdgeSourceRetirement(ctx, view, entry, now)
	} else {
		retirement, err = r.PrepareMaskedEdgeSourceRetirement(ctx, view, entry, now, through, budget)
	}
	if err != nil {
		return SourceRemoval[K]{}, err
	}
	if retirement != nil {
		remaining, err := retirement.Summary(ctx, nil)
		if err != nil {
			return SourceRemoval[K]{}, err
		}
		return SourceRemoval[K]{key: key, generation: view.Generation, before: before, after: after,
			keep: keep, remaining: remaining, retirement: retirement}, nil
	}
	return r.planSourceRemoval(ctx, view, key, before, after, now, keep)
}

func (r *Rows[K, V]) planSourceRemoval(ctx context.Context, view *ReadView, key EdgeKey[K], before, after Edge, now time.Time,
	keep func(SourceID, Source) bool,
) (SourceRemoval[K], error) {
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
	if plan.retirement != nil {
		entry := EdgeEntry[K]{Key: plan.key, Edge: header}
		var after *Edge
		if plan.remaining.Count != 0 {
			after = &plan.after
		}
		return r.StageMaskedEdgeSourceRetirement(ctx, b, entry, plan.retirement, after, nil)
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
	if total != kept {
		return r.TouchEdgeSourceRevision(ctx, b, gen, plan.key, header)
	}
	return nil
}

// ExpiredSourceDigest identifies exact selected Source bytes independently of
// the physical generation. It excludes every Source live at the cutoff.
type ExpiredSourceDigest [sha256.Size]byte

// WalkExpiredEdgeSources visits expired rows in identity order and returns
// their digest. A visitor may prepare row edits, which the caller must discard
// if this operation fails or its digest differs from the planned preimage.
func (r *Rows[K, V]) WalkExpiredEdgeSources(ctx context.Context, snap *tarp.Snapshot, gen uint64, key EdgeKey[K], cutoff time.Time, visit func(SourceEntry) error) (ExpiredSourceDigest, error) {
	digest := sha256.New()
	for row, err := range r.Sources(ctx, snap, gen, key) {
		if err != nil {
			return ExpiredSourceDigest{}, err
		}
		if cache.IsLiveAt(row.Source.Expiration, cutoff) {
			continue
		}
		if err := writeSourceDigest(digest, row); err != nil {
			return ExpiredSourceDigest{}, err
		}
		if visit != nil {
			if err := visit(row); err != nil {
				return ExpiredSourceDigest{}, err
			}
		}
	}
	return ExpiredSourceDigest(digest.Sum(nil)), ctx.Err()
}

// RetainedExpiredEdgeSourceDigest proves a nonempty, wholly elapsed Source
// postimage of a retained header. Exclude must identify only the exact prior
// rows the caller will remove in the same commit. A live or empty survivor
// set is ineligible. The digest binds every surviving identity and value.
func (r *Rows[K, V]) RetainedExpiredEdgeSourceDigest(
	ctx context.Context, view *ReadView, entry EdgeEntry[K], cutoff time.Time,
	exclude func(SourceEntry) (bool, error),
) (ExpiredSourceDigest, bool, error) {
	if err := r.CheckIncomingEdge(view.Snapshot, view.Generation, entry.Key); err != nil {
		return ExpiredSourceDigest{}, false, err
	}
	digest := sha256.New()
	var scan edgeSourceRetirementScan
	var retained, live bool
	fold := edgeSourceFold{retirement: &scan, visit: func(id SourceID, source Source) error {
		row := SourceEntry{ID: id, Source: source}
		if exclude != nil {
			skip, err := exclude(row)
			if err != nil || skip {
				return err
			}
		}
		if cache.IsLiveAt(source.Expiration, cutoff) {
			live = true
			return nil
		}
		retained = true
		return writeSourceDigest(digest, row)
	}}
	if err := r.scanVerifiedEdgeSources(ctx, view.Snapshot, view.Generation, entry.Key, entry.Edge, &fold); err != nil {
		return ExpiredSourceDigest{}, false, err
	}
	if err := r.checkEdgeSourceRetirementCoverage(ctx, view.Snapshot, view.Generation, entry.Key, scan.seen, nil); err != nil {
		return ExpiredSourceDigest{}, false, err
	}
	return ExpiredSourceDigest(digest.Sum(nil)), retained && !live, ctx.Err()
}

func writeSourceDigest(digest hash.Hash, row SourceEntry) error {
	kind, identity, err := row.ID.diskIdentity()
	if err != nil {
		return err
	}
	digest.Write([]byte{kind})
	digest.Write(identity[:])
	digest.Write(encodeSource(row.Source))
	return nil
}
