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

// weightReaderLoader binds an ordinary cold read to the exact typed keys
// captured with the bucket. Only an edit journal retains a reader.
type weightReaderLoader func() weightReader

func (w *weight) sourceReader(load weightReaderLoader) weightReader {
	if w.reader != nil {
		return w.reader
	}
	if load == nil {
		return nil
	}
	return load()
}

type storedEdgeReader[S comparable, T any] struct {
	store *storageResidency[S, T]
	key   graphstore.EdgeKey[S]
}

type edgeReaderBinding[S comparable] struct {
	store any
	load  func(EdgeKey[S]) weightReader
}

func (s *storageResidency[S, T]) bindEdgeReaders(edges *edgeCache[S]) {
	edges.readerBinding.Store(&edgeReaderBinding[S]{
		store: s,
		load:  func(key EdgeKey[S]) weightReader { return &storedEdgeReader[S, T]{store: s, key: key} },
	})
}

// edgeSourceLookup carries the typed lookup by value. Its load method can be
// borrowed by a weight operation without allocating a closure per cached read.
type edgeSourceLookup[S comparable] struct {
	binding *edgeReaderBinding[S]
	key     EdgeKey[S]
}

func (c *edgeCache[S]) edgeReader(tail, head S) edgeSourceLookup[S] {
	return edgeSourceLookup[S]{binding: c.readerBinding.Load(), key: EdgeKey[S]{Tail: tail, Head: head}}
}

func (r edgeSourceLookup[S]) load() weightReader {
	if r.binding == nil {
		return nil
	}
	return r.binding.load(r.key)
}

func (s *storageResidency[S, T]) ownsEdgeReaders(edges *edgeCache[S]) bool {
	binding := edges.readerBinding.Load()
	return binding != nil && binding.store == s
}

// bindWeight installs a cold bucket descriptor after its exact contents have
// been committed. Keep its Put floor, count and aggregate metadata, which
// support causal checks and preflight budgets without loading a source.
func bindWeight(w *weight) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.releaseWeightLocked()
}

func (w *weight) releaseWeightLocked() {
	w.reader = nil
	w.changes = nil
	if w.cold {
		return
	}
	w.storedSummaryInvalid = false
	var retained graph.EdgeSummary
	for _, v := range w.values {
		retained.AddSource(v.value, v.expiration, !v.contribID.IsZero())
	}
	// The resident aggregate is authoritative until publication, including its exact float32 bits.
	retained.Weight = w.fold.Weight
	w.fold = retained
	w.makeCold()
}

// projectStoredBucket installs the retained summary only. The durable planner
// already computed the result on its pinned cut, independently of residency.
func projectStoredBucket(header graphstore.Edge, summary graph.EdgeSummary) *weight {
	if summary.Count == 0 {
		return nil
	}
	bucket := newStoredWeight(header, summary)
	bucket.makeCold()
	return bucket
}

func newStoredWeight(header graphstore.Edge, summary graph.EdgeSummary) *weight {
	return &weight{lastHLC: header.HLC, lastOrdinal: header.LastOrdinal, fold: summary}
}

// Caller owns the bucket lock or a newly allocated, unpublished bucket.
func (w *weight) makeCold() {
	w.cold = true
	w.values = nil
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
	base            *storedEdgeReader[S, T]
	generation      uint64
	lineage         uint64
	revision        uint64
	header          graphstore.Edge
	appliedAt       time.Time
	sources         []storedEdgeAppendSource
	reset           *StoredEdgeResetOwner[S, T]
	resetPending    bool
	pruneExpired    bool
	expiryOwner     *storedEdgeAddOwnership
	created         bool
	sharedHeader    bool
	reelideAfterAck bool // The durable header originally had no resident bucket.
	ordinaryEdit    *ordinaryStoredAppendEdit
}

func (r *pendingStoredEdgeReader[S, T]) visitPinned(ctx context.Context, view *graphstore.ReadView, header graphstore.Edge, present bool, visit func(graphstore.SourceID, graphstore.Source) error) error {
	if r.reset != nil {
		return r.visitResetPinned(ctx, view, header, present, visit)
	}
	if err := r.validateBase(ctx, view, header, present); err != nil {
		return err
	}
	if edit := r.ordinaryEdit; edit != nil {
		next := visit
		visit = func(id graphstore.SourceID, source graphstore.Source) error {
			if edit.changes[id].deleted || !edit.cutoff.IsZero() && !cache.IsLiveAt(source.Expiration, edit.cutoff) {
				return nil
			}
			return next(id, source)
		}
	}
	if !present {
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
	if !present && r.ordinaryEdit != nil && r.ordinaryEdit.retiredBase != nil {
		before, err := readStoredEdgeCausalFloors(ctx, r.base.store.rows, view, r.base.key, header, present)
		if err != nil {
			return err
		}
		if !before.equal(*r.ordinaryEdit.retiredBase) {
			return fmt.Errorf("%w: retired pending Add preimage changed", graphstore.ErrInvalidRow)
		}
		return r.base.store.rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, r.base.key)
	}
	sameGeneration := view.Generation == r.generation
	if !present && !r.created || present && (r.sharedHeader || r.ordinaryEdit != nil || !sameGeneration) && header != r.header {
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
		if !found && (pending.before == nil || r.allowsAbsentPreimage(pending.ID)) {
			continue
		}
		return fmt.Errorf("%w: pending Add Source changed during physical replacement", graphstore.ErrInvalidRow)
	}
	return nil
}

func (r *pendingStoredEdgeReader[S, T]) visit(visit func(graphstore.SourceID, graphstore.Source) error) error {
	return r.base.readHeader(r.allowsAbsentBase(), func(view *graphstore.ReadView, header graphstore.Edge, present bool) error {
		return r.visitPinned(context.Background(), view, header, present, visit)
	})
}

func (r *pendingStoredEdgeReader[S, T]) summaryAt(now time.Time) (graph.EdgeSummary, error) {
	var summary graph.EdgeSummary
	err := r.base.readHeader(r.allowsAbsentBase(), func(view *graphstore.ReadView, header graphstore.Edge, present bool) error {
		var err error
		summary, err = r.summaryOnCut(view, header, present, now)
		return err
	})
	return summary, err
}

func (r *pendingStoredEdgeReader[S, T]) summaryOnCut(view *graphstore.ReadView, header graphstore.Edge, present bool, now time.Time) (graph.EdgeSummary, error) {
	var summary graph.EdgeSummary
	err := r.visitPinned(context.Background(), view, header, present, func(id graphstore.SourceID, source graphstore.Source) error {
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

func (w *weight) coldSummaryLocked(now time.Time, load weightReaderLoader) (graph.EdgeSummary, error) {
	if !w.storedSummaryInvalid && (w.fold.Earliest.IsZero() || now.Before(w.fold.Earliest)) {
		return w.fold, nil
	}
	reader := w.sourceReader(load)
	if reader == nil {
		return graph.EdgeSummary{}, graphstore.ErrInvalidRow
	}
	return reader.summaryAt(now)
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

func (w *weight) editForResetLocked(ts hlc.Timestamp, now time.Time, load weightReaderLoader) bool {
	// Small buckets are cheap to own. Keep their point-write journal and
	// avoid paying for an additional order-index probe.
	if !w.cold || w.fold.Count <= weightCompactMin {
		return w.editLocked(now, load)
	}
	header := graphstore.Edge{HLC: w.lastHLC, LastOrdinal: w.lastOrdinal}
	reader := w.sourceReader(load)
	if reader == nil {
		return false
	}
	follows, err := reader.resetFollowsSources(header, ts)
	if err != nil {
		return false
	}
	if !follows {
		reader, ordered := reader.(interface {
			liveAddsAfterReset(graphstore.Edge, hlc.Timestamp, time.Time) ([]weightValue, bool, error)
		})
		if !ordered {
			return w.editLocked(now, load)
		}
		kept, verified, err := reader.liveAddsAfterReset(header, ts, now)
		if err != nil {
			return false
		}
		if !verified {
			return w.editLocked(now, load)
		}
		w.values = kept
	}
	// The caller installs a complete surviving postimage. storeEdgeLocked
	// reconciles discarded physical Sources directly on every WAL attempt.
	w.cold = false
	return true
}

func (w *weight) editLocked(now time.Time, load weightReaderLoader) bool {
	if !w.cold {
		return true
	}
	reader := w.sourceReader(load)
	if reader == nil {
		return false
	}
	values, err := reader.values()
	if err != nil {
		return false
	}
	w.beginEdit(values, now)
	return true
}
