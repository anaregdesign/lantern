package graphcache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

type storedEdgeAppend[S comparable] struct {
	generation uint64
	buckets    []*storedEdgeAppendBucket[S]
}

type storedEdgeAppendBucket[S comparable] struct {
	plan    *stagedEdgeAddPlan[S]
	header  graphstore.Edge
	summary graph.EdgeSummary
	sources []storedEdgeAppendSource
}

type storedEdgeAppendSource struct {
	graphstore.SourceEntry
	requestIndex int
	prefixIndex  int
}

func compareStoredAppendSources(a, b storedEdgeAppendSource) int {
	return bytes.Compare(a.ID.ContribID[:], b.ID.ContribID[:])
}

// Clean cold buckets have certified retained sums. When their Sources are
// all live, requests that append strictly in canonical order can update each
// sum with one float32 addition per item. For an inversion or an insert
// before the committed tail, every request prefix gets its own exact fold.
// Pending Sources stay in memory; committed Sources stream from the cut.
func (s *stagedEdgeAdd[S, T]) planStoredEdgeAppend(ctx context.Context, items []EdgeItem[S], ts hlc.Timestamp, now time.Time) (err error) {
	c := s.cache
	if c.storage == nil {
		return errors.New("graphcache: committed Edge Add requires bound storage")
	}
	if err := c.StorageError(); err != nil {
		return err
	}
	if ts == (hlc.Timestamp{}) || c.storage.recoveryExpired || !c.storage.sourceOrderVerified.Load() {
		return nil
	}
	var view *graphstore.ReadView
	defer func() {
		if view != nil {
			err = errors.Join(err, view.Close())
		}
		if err != nil && !errors.Is(err, ctx.Err()) {
			err = c.storage.fence(err)
		}
	}()
	rows := c.storage.rows
	byKey := make(map[EdgeKey[S]]*storedEdgeAppendBucket[S], len(items))
	buckets := make([]*storedEdgeAppendBucket[S], 0, len(items))
	results := make(EdgeAddOutcomes, len(items))
	for index, item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		if item.ContribID.IsZero() || !cache.IsLiveAt(item.Expiration, now) ||
			c.edgeAddEffectLocked(item.Tail, item.Head, item.ContribID, ts, now) != appendSource {
			return nil
		}
		key := EdgeKey[S]{Tail: item.Tail, Head: item.Head}
		physical := graphstore.EdgeKey[S](key)
		bucket := byKey[key]
		if bucket == nil {
			bucket, err = s.prepareStoredAppendBucket(key, now)
			if err != nil || bucket == nil {
				return err
			}
			if view == nil {
				view, err = c.storage.db.Read()
				if err != nil {
					return err
				}
			}
			actual, found, err := rows.GetEdge(view.Snapshot, view.Generation, physical)
			if err != nil {
				return err
			}
			if !found || actual != bucket.header {
				return fmt.Errorf("%w: committed Edge Add header differs from its projection", graphstore.ErrInvalidRow)
			}
			byKey[key] = bucket
			buckets = append(buckets, bucket)
		}

		id := graphstore.SourceID{ContribID: item.ContribID}
		old, found, err := rows.GetSource(view.Snapshot, view.Generation, physical, id)
		if err != nil {
			return err
		}
		if found {
			if len(items) == 1 && cache.IsLiveAt(old.Expiration, now) {
				s.results = EdgeAddOutcomes{{Effective: bucket.summary.Weight}}
			}
			return nil
		}
		bucket.sources = append(bucket.sources, storedEdgeAppendSource{
			SourceEntry: graphstore.SourceEntry{ID: id, Source: graphstore.Source{
				HLC: ts, Weight: item.Weight, Expiration: item.Expiration,
			}},
			requestIndex: index,
			prefixIndex:  len(bucket.sources),
		})
	}
	for _, bucket := range buckets {
		accepted, err := foldStoredEdgeAppend(ctx, rows, view, now, bucket, results)
		if err != nil || !accepted {
			return err
		}
	}
	for _, bucket := range buckets {
		plan := bucket.plan
		plan.after = c.storage.projectStoredBucket(graphstore.EdgeKey[S](plan.key), bucket.header, bucket.summary)
		s.plans = append(s.plans, plan)
	}
	s.storedAppend = &storedEdgeAppend[S]{generation: view.Generation, buckets: buckets}
	s.results = results
	return nil
}

func foldStoredEdgeAppend[S comparable, T any](ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, now time.Time, b *storedEdgeAppendBucket[S], results EdgeAddOutcomes) (bool, error) {
	sources := b.sources
	ordered := slices.IsSortedFunc(sources, compareStoredAppendSources)
	if !ordered {
		slices.SortFunc(sources, compareStoredAppendSources)
	}
	for i := 1; i < len(sources); i++ {
		if sources[i-1].ID == sources[i].ID {
			return false, nil
		}
	}
	key := graphstore.EdgeKey[S](b.plan.key)
	first := sources[0]
	tail, err := rows.SourceFollowsBucket(ctx, view, key, first.ID, first.Source.HLC)
	if err != nil {
		return false, err
	}
	if tail && ordered {
		for _, row := range sources {
			b.summary.AddSource(row.Source.Weight, row.Source.Expiration, true)
			results[row.requestIndex] = EdgeAddOutcome{Effective: b.summary.Weight, Accepted: true}
		}
		return true, nil
	}
	if len(sources) == 1 {
		b.summary, err = rows.SummarizeEdgeWithAdd(ctx, view, key, b.header, first.SourceEntry, now)
		if err != nil {
			return false, err
		}
		results[first.requestIndex] = EdgeAddOutcome{Effective: b.summary.Weight, Accepted: true}
		return true, nil
	}

	// Earlier prefixes need only their rounded sum. The final prefix also
	// supplies the retained bucket's TTL and Source identity accounting.
	weights := make([]float32, len(sources)-1)
	var committedPrefix float32
	if tail {
		committedPrefix = b.summary.Weight
	} else {
		b.summary = graph.EdgeSummary{}
	}
	// Prefixes untouched by any new Source still share the committed sum.
	// Initialize each prefix only when it first diverges from that sum.
	started := len(weights)
	addPending := func(row storedEdgeAppendSource) {
		for i := row.prefixIndex; i < started; i++ {
			weights[i] = committedPrefix
		}
		started = min(started, row.prefixIndex)
		for i := row.prefixIndex; i < len(weights); i++ {
			weights[i] += row.Source.Weight
		}
		b.summary.AddSource(row.Source.Weight, row.Source.Expiration, true)
	}
	if tail {
		for _, row := range sources {
			addPending(row)
		}
	} else {
		err := mergeStoredEdgeAppendSources(ctx, rows, view, key, b.header, sources, func(id graphstore.SourceID, old graphstore.Source) error {
			if cache.IsLiveAt(old.Expiration, now) {
				if started != 0 {
					committedPrefix += old.Weight
				}
				for i := started; i < len(weights); i++ {
					weights[i] += old.Weight
				}
				b.summary.AddSource(old.Weight, old.Expiration, id.ContribID != (ContribID{}))
			}
			return nil
		}, func(row storedEdgeAppendSource) error {
			addPending(row)
			return nil
		})
		if err != nil {
			return false, err
		}
	}
	for _, row := range sources {
		weight := b.summary.Weight
		if row.prefixIndex < len(weights) {
			weight = weights[row.prefixIndex]
		}
		results[row.requestIndex] = EdgeAddOutcome{Effective: weight, Accepted: true}
	}
	return true, nil
}

// mergeStoredEdgeAppendSources merges ordered, explicit Adds with the pinned
// rows. An identical publication already visible in storage is emitted once.
func mergeStoredEdgeAppendSources[S comparable, T any](ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, key graphstore.EdgeKey[S], header graphstore.Edge, sources []storedEdgeAppendSource, stored func(graphstore.SourceID, graphstore.Source) error, pending func(storedEdgeAppendSource) error) error {
	next := 0
	err := rows.VisitOrderedEdgeSources(ctx, view, key, header, func(id graphstore.SourceID, source graphstore.Source) error {
		for next < len(sources) {
			row := sources[next]
			if source.HLC.Less(row.Source.HLC) {
				break
			}
			if row.Source.HLC == source.HLC {
				order := bytes.Compare(row.ID.ContribID[:], id.ContribID[:])
				if order > 0 {
					break
				}
				if order == 0 {
					if !row.Source.Equal(source) {
						return fmt.Errorf("%w: pending Source differs from its published row", graphstore.ErrInvalidRow)
					}
					next++
					return pending(row)
				}
			}
			if err := pending(row); err != nil {
				return err
			}
			next++
		}
		return stored(id, source)
	})
	if err != nil {
		return err
	}
	for _, row := range sources[next:] {
		if err := pending(row); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (s *stagedEdgeAdd[S, T]) prepareStoredAppendBucket(key EdgeKey[S], now time.Time) (*storedEdgeAppendBucket[S], error) {
	c := s.cache
	before := c.edges.bucket(key.Tail, key.Head)
	if before == nil {
		return nil, nil
	}
	before.mu.Lock()
	summary := before.stored
	ready := before.cold && before.changes == nil && !before.storedSummaryInvalid && summary.Count > 0 && cache.IsLiveAt(summary.Earliest, now)
	header := graphstore.Edge{HLC: before.lastHLC, LastOrdinal: before.lastOrdinal}
	before.mu.Unlock()
	if !ready {
		return nil, nil
	}
	tailID, headID, found := c.edges.lookupIDs(key.Tail, key.Head)
	if !found {
		return nil, fmt.Errorf("%w: committed Edge Add dictionary drift", graphstore.ErrInvalidRow)
	}
	plan := &stagedEdgeAddPlan[S]{key: key, tailID: tailID, headID: headID, before: before}
	return &storedEdgeAppendBucket[S]{plan: plan, header: header, summary: summary}, nil
}

// The service publication gate keeps graph rows stable while Search may
// advance a service-only revision. Recheck the affected header and identities.
func (s *stagedEdgeAdd[S, T]) stageSourceAppend(rows *graphstore.Rows[S, T], snap *tarp.Snapshot, b graphstore.Writer, gen uint64) error {
	e := s.storedAppend
	if gen != e.generation {
		return fmt.Errorf("%w: Edge Add crossed a graph generation", graphstore.ErrInvalidRow)
	}
	for _, bucket := range e.buckets {
		key := graphstore.EdgeKey[S](bucket.plan.key)
		current, found, err := rows.GetEdge(snap, gen, key)
		if err != nil {
			return err
		}
		if !found || current != bucket.header {
			return fmt.Errorf("%w: Edge Add header changed before publication", graphstore.ErrInvalidRow)
		}
		for _, source := range bucket.sources {
			_, found, err := rows.GetSource(snap, gen, key, source.ID)
			if err != nil {
				return err
			}
			if found {
				return fmt.Errorf("%w: Edge Add source changed before publication", graphstore.ErrInvalidRow)
			}
			if err := rows.ReplaceSource(b, gen, key, source.ID, nil, &source.Source); err != nil {
				return err
			}
		}
	}
	return nil
}

// RetainStoredEdgeAppend keeps pending Sources in a cold applied-view journal
// when their WAL write definitely did not publish. The ordinary repair writer
// and any intervening peer edit see the same applied rows and exact outcomes.
// The caller must still own the stage and the service publication gate.
func (tx *EdgeAddTransaction[S, T]) RetainStoredEdgeAppend() error {
	if tx == nil || tx.closed || tx.stage.storedAppend == nil {
		return errStorageStageClosed
	}
	stage := tx.stage
	for _, retained := range stage.storedAppend.buckets {
		plan := retained.plan
		bucket := plan.after
		bucket.mu.Lock()
		bucket.changes = make(sourceChanges, len(retained.sources))
		for _, row := range retained.sources {
			bucket.changes[row.ID] = sourceChange{source: row.Source}
		}
		bucket.reader = &pendingStoredEdgeReader[S, T]{
			base:       &storedEdgeReader[S, T]{store: stage.cache.storage, key: graphstore.EdgeKey[S](plan.key)},
			generation: stage.storedAppend.generation,
			appliedAt:  stage.vertex.applicationTime,
			sources:    retained.sources,
		}
		bucket.mu.Unlock()
	}
	stage.storedAppend = nil
	return nil
}
