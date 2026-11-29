package graphcache

import (
	"context"
	"errors"
	"time"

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
	if w.cold {
		return
	}
	w.storedSummaryInvalid = false
	w.stored = graph.EdgeSummary{}
	w.changes = nil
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
	bucket := &weight{lastHLC: header.HLC, lastOrdinal: header.LastOrdinal, sum: summary.Weight, minExp: summary.Earliest, lastFlushLen: summary.Count, stored: summary}
	s.bindWeightLoader(key, bucket)
	return bucket
}

// Caller owns the bucket lock or a newly allocated, unpublished bucket.
func (s *storageResidency[S, T]) bindWeightLoader(key graphstore.EdgeKey[S], w *weight) {
	w.cold = true
	w.values = nil
	if w.reader == nil {
		w.reader = &storedEdgeReader[S, T]{store: s, key: key}
	}
}

func (r *storedEdgeReader[S, T]) read(visit func(*graphstore.ReadView, graphstore.Edge) error) (err error) {
	view, err := r.store.db.Read()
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
	if !found {
		return r.store.fence(graphstore.ErrInvalidRow)
	}
	if err := visit(view, header); err != nil {
		return r.store.fence(err)
	}
	return nil
}

func (r *storedEdgeReader[S, T]) summaryAt(now time.Time) (graph.EdgeSummary, error) {
	var summary graph.EdgeSummary
	err := r.read(func(view *graphstore.ReadView, header graphstore.Edge) error {
		var err error
		edge := graphstore.EdgeEntry[S]{Key: r.key, Edge: header}
		summary, err = r.store.rows.LiveSourceSummary(context.Background(), view.Snapshot, view.Generation, edge, now, r.store.sourceOrderVerified.Load())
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

func (w *weight) coldSummaryLocked(now time.Time) (graph.EdgeSummary, error) {
	if !w.storedSummaryInvalid && (w.stored.Earliest.IsZero() || now.Before(w.stored.Earliest)) {
		return w.stored, nil
	}
	return w.reader.summaryAt(now)
}

// beginEdit owns the retained rows and journals only identities changed by this edit.
func (w *weight) beginEdit(values []weightValue, now time.Time) {
	w.values = values
	w.changes = make(sourceChanges)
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
		return w.editLocked(now)
	}
	// No old Source survives. The caller installs a complete resident postimage,
	// which storeEdgeLocked can reconcile against disk on every WAL attempt.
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
