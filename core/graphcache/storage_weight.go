package graphcache

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
)

// A cold read folds sources on disk. Only edits and decomposition requests
// need an owned slice of payloads.
type weightReader interface {
	summaryAt(time.Time) (graph.EdgeSummary, error)
	resetFollowsSources(graphstore.Edge, hlc.Timestamp) (bool, error)
	values() ([]weightValue, error)
}

type storedEdgeReader[S comparable, T any] struct {
	store *storageResidency[S, T]
	key   graphstore.EdgeKey[S]
}

// bindWeight installs a cold bucket descriptor after its exact contents have
// been committed. Keep its Put floor, count and aggregate metadata, which
// support causal checks and preflight budgets without loading a source.
func (s *storageResidency[S, T]) bindWeight(key graphstore.EdgeKey[S], w *weight) {
	w.mu.Lock()
	defer w.mu.Unlock()
	s.releaseWeightLocked(key, w)
}

// A whole-state install can transfer a cold descriptor from a detached
// projection. Its summary still describes the selected rows, but future
// source reads and faults now belong to the serving store.
func (s *storageResidency[S, T]) bindGenerationWeight(key graphstore.EdgeKey[S], w *weight) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if r, ok := w.reader.(*storedEdgeReader[S, T]); !ok || r.store != s || r.key != key {
		w.reader = &storedEdgeReader[S, T]{store: s, key: key}
	}
	s.releaseWeightLocked(key, w)
}

func (s *storageResidency[S, T]) releaseWeightLocked(key graphstore.EdgeKey[S], w *weight) {
	switch pending := w.reader.(type) {
	case *pendingStoredEdgeReader[S, T]:
		w.reader = pending.base
	case *pendingStoredResetReader[S, T]:
		w.reader = pending.base
	}
	w.changes = nil
	if w.cold {
		return
	}
	w.storedSummaryInvalid = false
	w.stored = graph.EdgeSummary{}
	for _, v := range w.values {
		w.stored.AddSource(v.value, v.expiration, !v.contribID.IsZero())
	}
	// The resident aggregate is authoritative until publication, including its exact float32 bits.
	w.stored.Weight = w.sum
	s.bindWeightLoader(key, w)
}

// projectStoredBucket installs the retained summary only. The durable planner
// already computed the result on its pinned cut, independently of residency.
func (s *storageResidency[S, T]) projectStoredBucket(key graphstore.EdgeKey[S], header graphstore.Edge, summary graph.EdgeSummary) *weight {
	if summary.Count == 0 {
		return nil
	}
	bucket := newStoredWeight(header, summary)
	s.bindWeightLoader(key, bucket)
	return bucket
}

func newStoredWeight(header graphstore.Edge, summary graph.EdgeSummary) *weight {
	return &weight{lastHLC: header.HLC, lastOrdinal: header.LastOrdinal, sum: summary.Weight, minExp: summary.Earliest, lastFlushLen: summary.Count, stored: summary}
}

// Caller owns the bucket lock or a newly allocated, unpublished bucket.
func (s *storageResidency[S, T]) bindWeightLoader(key graphstore.EdgeKey[S], w *weight) {
	w.cold = true
	w.values = nil
	if w.reader == nil {
		w.reader = &storedEdgeReader[S, T]{store: s, key: key}
	}
}

func (r *storedEdgeReader[S, T]) read(visit func(*graphstore.ReadView, graphstore.Edge) error) error {
	return r.readHeader(false, func(view *graphstore.ReadView, header graphstore.Edge, _ bool) error {
		return visit(view, header)
	})
}

func (r *storedEdgeReader[S, T]) readHeader(allowAbsent bool, visit func(*graphstore.ReadView, graphstore.Edge, bool) error) (err error) {
	view, err := r.store.read()
	if err != nil {
		return r.store.fence(err)
	}
	defer func() {
		if closeErr := view.Close(); closeErr != nil {
			err = r.store.fence(errors.Join(err, closeErr))
		}
	}()
	header, found, err := r.store.rows.GetEdge(view.Snapshot, view.Generation, r.key)
	if err != nil {
		return r.store.fence(err)
	}
	if !found && !allowAbsent {
		return r.store.fence(graphstore.ErrInvalidRow)
	}
	if err := visit(view, header, found); err != nil {
		return r.store.fence(err)
	}
	return nil
}

func (r *storedEdgeReader[S, T]) summaryAt(now time.Time) (graph.EdgeSummary, error) {
	var summary graph.EdgeSummary
	err := r.read(func(view *graphstore.ReadView, header graphstore.Edge) error {
		var err error
		edge := graphstore.EdgeEntry[S]{Key: r.key, Edge: header}
		summary, err = r.store.rows.LiveSourceSummary(context.Background(), view.Rows(), edge, now, r.store.sourceOrderVerified.Load())
		return err
	})
	return summary, err
}

func (r *storedEdgeReader[S, T]) resetFollowsSources(expected graphstore.Edge, stamp hlc.Timestamp) (bool, error) {
	if !r.store.sourceOrderVerified.Load() {
		return false, nil
	}
	var follows bool
	err := r.read(func(view *graphstore.ReadView, header graphstore.Edge) error {
		if header != expected {
			return graphstore.ErrInvalidRow
		}
		var err error
		follows, err = r.store.rows.SourceFollowsBucket(context.Background(), view, r.key, graphstore.SourceID{}, stamp)
		return err
	})
	return follows, err
}

func (r *storedEdgeReader[S, T]) liveAddsAfterReset(expected graphstore.Edge, stamp hlc.Timestamp, now time.Time) ([]weightValue, bool, error) {
	if !r.store.sourceOrderVerified.Load() {
		return nil, false, nil
	}
	var values []weightValue
	err := r.read(func(view *graphstore.ReadView, header graphstore.Edge) error {
		if header != expected {
			return graphstore.ErrInvalidRow
		}
		return r.store.rows.VisitOrderedEdgeSourcesAfter(context.Background(), view, r.key, header, stamp, func(id graphstore.SourceID, source graphstore.Source) error {
			if id.ContribID != (ContribID{}) && cache.IsLiveAt(source.Expiration, now) {
				values = append(values, weightFromSource(graphstore.SourceEntry{ID: id, Source: source}))
			}
			return nil
		})
	})
	return values, true, err
}

func (r *storedEdgeReader[S, T]) values() ([]weightValue, error) {
	var values []weightValue
	err := r.read(func(view *graphstore.ReadView, header graphstore.Edge) error {
		for row, err := range r.store.rows.Sources(context.Background(), view.Snapshot, view.Generation, r.key) {
			if err != nil {
				return err
			}
			if row.ID.Ordinal > header.LastOrdinal {
				return graphstore.ErrInvalidRow
			}
			values = append(values, weightFromSource(row))
		}
		return nil
	})
	return values, err
}

// pendingStoredEdgeReader owns the applied Add rows whose original WAL
// append definitely failed. Other operations see those rows on top of the
// same committed graph lineage until a successful publication makes them durable.
type pendingStoredEdgeReader[S comparable, T any] struct {
	base         *storedEdgeReader[S, T]
	generation   uint64
	lineage      uint64
	revision     uint64
	header       graphstore.Edge
	appliedAt    time.Time
	sources      []storedEdgeAppendSource
	reset        *StoredEdgeResetOwner[S, T]
	resetPending bool
	pruneExpired bool
	expiryOwner  *storedEdgeAddOwnership
	created      bool
	sharedHeader bool
}

func (r *pendingStoredEdgeReader[S, T]) visitPinned(ctx context.Context, view *graphstore.ReadView, header graphstore.Edge, present bool, visit func(graphstore.SourceID, graphstore.Source) error) error {
	if r.reset != nil {
		return r.visitResetPinned(ctx, view, header, present, visit)
	}
	if err := r.validateBase(ctx, view, header, present); err != nil {
		return err
	}
	if !present {
		if !r.created {
			return graphstore.ErrInvalidRow
		}
		for _, row := range r.sources {
			if err := visit(row.ID, row.Source); err != nil {
				return err
			}
		}
		return ctx.Err()
	}
	return mergeStoredEdgeAppendSources(ctx, r.base.store.rows, view, r.base.key, header, r.sources, r.appliedAt,
		visit, func(row storedEdgeAppendSource) error { return visit(row.ID, row.Source) })
}

// A physical copy can change the generation without replacing the applied
// image. Prove the journal still applies to its exact affected rows. A
// publication may already have written the exact pending postimage before
// the graph stage releases the journal.
func (r *pendingStoredEdgeReader[S, T]) validateBase(ctx context.Context, view *graphstore.ReadView, header graphstore.Edge, present bool) error {
	if view.Database() != r.base.store.db || view.Lineage() != r.lineage {
		return graphstore.ErrGenerationChanged
	}
	sameGeneration := view.Generation == r.generation
	if (r.sharedHeader || !sameGeneration) && (present && header != r.header || !present && !r.created) {
		return fmt.Errorf("%w: pending Add Edge header changed before publication", graphstore.ErrInvalidRow)
	}
	if !present && r.sharedHeader {
		return r.base.store.rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, r.base.key)
	}
	if sameGeneration {
		return nil
	}
	for _, pending := range r.sources {
		if err := ctx.Err(); err != nil {
			return err
		}
		source, found, err := r.base.store.rows.GetSource(view.Snapshot, view.Generation, r.base.key, pending.ID)
		if err != nil {
			return err
		}
		if found && present && (source.Equal(pending.Source) || pending.before != nil && source.Equal(*pending.before)) {
			continue
		}
		if !found && pending.before == nil {
			continue
		}
		return fmt.Errorf("%w: pending Add Source changed during physical replacement", graphstore.ErrInvalidRow)
	}
	return nil
}

func (r *pendingStoredEdgeReader[S, T]) visit(visit func(graphstore.SourceID, graphstore.Source) error) error {
	return r.base.readHeader(r.created, func(view *graphstore.ReadView, header graphstore.Edge, present bool) error {
		return r.visitPinned(context.Background(), view, header, present, visit)
	})
}

func (r *pendingStoredEdgeReader[S, T]) summaryAt(now time.Time) (graph.EdgeSummary, error) {
	var summary graph.EdgeSummary
	err := r.visit(func(id graphstore.SourceID, source graphstore.Source) error {
		if cache.IsLiveAt(source.Expiration, now) {
			summary.AddSource(source.Weight, source.Expiration, id.ContribID != (ContribID{}))
		}
		return nil
	})
	return summary, err
}

func (r *pendingStoredEdgeReader[S, T]) values() ([]weightValue, error) {
	var values []weightValue
	err := r.visit(func(id graphstore.SourceID, source graphstore.Source) error {
		values = append(values, weightFromSource(graphstore.SourceEntry{ID: id, Source: source}))
		return nil
	})
	return values, err
}

func (r *pendingStoredEdgeReader[S, T]) resetFollowsSources(graphstore.Edge, hlc.Timestamp) (bool, error) {
	// A reset must reconcile the journal's Sources as well as committed rows.
	return false, nil
}

func (w *weight) coldSummaryLocked(now time.Time) (graph.EdgeSummary, error) {
	if !w.storedSummaryInvalid && (w.stored.Earliest.IsZero() || now.Before(w.stored.Earliest)) {
		return w.stored, nil
	}
	return w.reader.summaryAt(now)
}

// beginEdit owns the retained rows and carries any already applied changes
// into the next mutation journal.
func (w *weight) beginEdit(values []weightValue, now time.Time) {
	w.values = values
	if w.changes == nil {
		w.changes = make(sourceChanges)
	}
	w.needsSort = true
	w.cold = false
	w.flushLockedAt(now)
}

func (w *weight) editForResetLocked(ts hlc.Timestamp, now time.Time) bool {
	// Small buckets are cheap to own. Keep their point-write journal and
	// avoid paying for an additional order-index probe.
	if !w.cold || w.stored.Count <= weightCompactMin {
		return w.editLocked(now)
	}
	header := graphstore.Edge{HLC: w.lastHLC, LastOrdinal: w.lastOrdinal}
	follows, err := w.reader.resetFollowsSources(header, ts)
	if err != nil {
		return false
	}
	if !follows {
		reader, ordered := w.reader.(interface {
			liveAddsAfterReset(graphstore.Edge, hlc.Timestamp, time.Time) ([]weightValue, bool, error)
		})
		if !ordered {
			return w.editLocked(now)
		}
		kept, verified, err := reader.liveAddsAfterReset(header, ts, now)
		if err != nil {
			return false
		}
		if !verified {
			return w.editLocked(now)
		}
		w.values = kept
	}
	// The caller installs a complete surviving postimage. storeEdgeLocked
	// reconciles discarded physical Sources directly on every WAL attempt.
	w.cold = false
	return true
}

func (w *weight) editLocked(now time.Time) bool {
	if !w.cold {
		return true
	}
	values, err := w.reader.values()
	if err != nil {
		return false
	}
	w.beginEdit(values, now)
	return true
}
