package graphcache

import (
	"context"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/tarp"
)

type storedWeightRead uint8

const (
	readStoredSources storedWeightRead = iota
	readStoredSummary
)

// Raw sources belong to the caller's temporary edit or snapshot. An ordered
// summary can be read without borrowing source payloads into the weight.
type storedWeight struct {
	values  []weightValue
	summary graphstore.EdgeSummary
}

// bindWeight installs a cold bucket descriptor after its exact contents have
// been committed. Keep its Put floor, count and aggregate metadata, which
// support causal checks and preflight budgets without loading a source.
func (s *storageResidency[S, T]) bindWeight(key graphstore.EdgeKey[S], w *weight) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cold {
		return
	}
	w.storedSummaryInvalid = false
	w.changes = nil
	w.storedSummary = graphstore.EdgeSummary{}
	for _, v := range w.values {
		w.storedSummary.AddSource(v.value, v.expiration, !v.contribID.IsZero())
	}
	w.storedSummary.Weight = w.sum
	s.bindWeightLoader(key, w)
}

// Caller owns the bucket lock or a newly allocated, unpublished bucket.
func (s *storageResidency[S, T]) bindWeightLoader(key graphstore.EdgeKey[S], w *weight) {
	w.cold = true
	w.values = nil
	if w.load != nil {
		return
	}
	w.load = func(read storedWeightRead, now time.Time) (storedWeight, error) {
		var state storedWeight
		err := s.db.WithCommittedSnapshot(func(g uint64, snap *tarp.Snapshot) error {
			e, found, err := s.rows.GetEdge(snap, g, key)
			if err != nil {
				return err
			}
			if !found {
				return graphstore.ErrInvalidRow
			}
			if read == readStoredSummary {
				state.summary, err = s.rows.FoldEdgeSources(context.Background(), snap, g, key, e, now, nil)
				return err
			}
			for row, err := range s.rows.EdgeSources(context.Background(), snap, g, key, e) {
				if err != nil {
					return err
				}
				src := row.Source
				state.values = append(state.values, weightValue{value: src.Weight, expiration: src.Expiration, hlc: src.HLC, contribID: row.ID.ContribID, ordinal: row.ID.Ordinal, derivedAggregate: src.DerivedAggregate})
			}
			return nil
		})
		if err != nil {
			return storedWeight{}, s.fence(err)
		}
		return state, nil
	}
}

func (w *weight) storedSummaryUsableAt(now time.Time) bool {
	deadline := w.storedSummary.Earliest
	return w.cold && !w.storedSummaryInvalid && (deadline.IsZero() || now.Before(deadline))
}

// A read borrows one bucket for its duration. A writer retains the loaded
// rows until the graph/relay commit succeeds or its staged candidate aborts.
func (w *weight) loadLocked(now time.Time) bool {
	if !w.cold || w.values != nil {
		return true
	}
	state, err := w.load(readStoredSources, now)
	if err != nil {
		return false
	}
	w.values = state.values
	w.needsSort = true
	w.flushLockedAt(now)
	return true
}

func (w *weight) releaseReadLocked() {
	if w.cold {
		w.values = nil
	}
}

func (w *weight) editLocked(now time.Time) bool {
	if w.cold {
		w.changes = make(sourceChanges)
	}
	if !w.loadLocked(now) {
		return false
	}
	w.cold = false
	return true
}
