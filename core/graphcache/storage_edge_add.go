package graphcache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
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
	sources []graphstore.SourceEntry
}

// Clean cold buckets have certified retained sums. When their Sources are
// all live, requests that append strictly in canonical order can update each
// sum with one float32 addition per item. Two new tail Sources can also be
// folded in reverse request order. A bucket touched by one disordered Add
// can stream its canonical fold without owning the old Sources.
func (s *stagedEdgeAdd[S, T]) planStoredEdgeAppend(ctx context.Context, items []EdgeItem[S], ts hlc.Timestamp, now time.Time) (err error) {
	c := s.cache
	if c.storage == nil {
		return errors.New("graphcache: committed Edge Add requires bound storage")
	}
	if err := c.StorageError(); err != nil {
		return err
	}
	if !c.storage.sourceOrderVerified.Load() {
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
	type insertion struct {
		bucket *storedEdgeAppendBucket[S]
		index  int
	}
	var insertions []insertion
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
		row := graphstore.SourceEntry{
			ID: id, Source: graphstore.Source{HLC: ts, Weight: item.Weight, Expiration: item.Expiration},
		}
		last := true
		if len(bucket.sources) == 0 {
			last, err = rows.SourceFollowsBucket(ctx, view, physical, id, ts)
			if err != nil {
				return err
			}
		} else {
			previous := &bucket.sources[len(bucket.sources)-1]
			switch bytes.Compare(previous.ID.ContribID[:], id.ContribID[:]) {
			case 0:
				return nil
			case 1:
				if len(items) != 2 {
					return nil
				}
				// Both Adds have the same HLC. If the smaller ID follows the
				// committed tail, only the two incoming Sources need reordering.
				follows, err := rows.SourceFollowsBucket(ctx, view, physical, id, ts)
				if err != nil || !follows {
					return err
				}
				before := bucket.plan.before
				before.mu.Lock()
				bucket.summary = before.stored
				before.mu.Unlock()
				bucket.summary.AddSource(row.Source.Weight, row.Source.Expiration, true)
				// The common append below folds the original first Add last.
				row, bucket.sources[0] = bucket.sources[0], row
			}
		}
		bucket.sources = append(bucket.sources, row)
		if !last {
			insertions = append(insertions, insertion{bucket, index})
			continue
		}
		bucket.summary.AddSource(row.Source.Weight, row.Source.Expiration, true)
		results[index] = EdgeAddOutcome{Effective: bucket.summary.Weight, Accepted: true}
	}
	// A disordered Add must be folded between the original Sources. If its
	// bucket is touched again, later request outcomes also need that postimage.
	// Leave those batches to the ordinary planner.
	for _, insert := range insertions {
		if len(insert.bucket.sources) != 1 {
			return nil
		}
	}
	for _, insert := range insertions {
		bucket := insert.bucket
		key := graphstore.EdgeKey[S](bucket.plan.key)
		bucket.summary, err = rows.SummarizeEdgeWithAdd(ctx, view, key, bucket.header, bucket.sources[0], now)
		if err != nil {
			return err
		}
		results[insert.index] = EdgeAddOutcome{Effective: bucket.summary.Weight, Accepted: true}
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

func (s *stagedEdgeAdd[S, T]) prepareStoredAppendBucket(key EdgeKey[S], now time.Time) (*storedEdgeAppendBucket[S], error) {
	c := s.cache
	before := c.edges.bucket(key.Tail, key.Head)
	if before == nil {
		return nil, nil
	}
	before.mu.Lock()
	summary := before.stored
	ready := before.cold && !before.storedSummaryInvalid && summary.Count > 0 && cache.IsLiveAt(summary.Earliest, now)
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

// RetainStoredEdgeAppend keeps the admitted postimages in the applied graph
// when their WAL write definitely did not publish. The ordinary repair writer
// and any intervening peer edit then see the same Sources and change journals.
// The caller must still own the stage and the service publication gate.
func (tx *EdgeAddTransaction[S, T]) RetainStoredEdgeAppend() error {
	if tx == nil || tx.closed || tx.stage.storedAppend == nil {
		return errStorageStageClosed
	}
	stage := tx.stage
	now := stage.vertex.applicationTime
	for _, retained := range stage.storedAppend.buckets {
		plan := retained.plan
		bucket := cloneWeightForStaging(plan.before, now)
		if err := stage.cache.StorageError(); err != nil {
			return err
		}
		if bucket == nil || len(bucket.values) != plan.before.stored.Count ||
			math.Float32bits(bucket.sum) != math.Float32bits(plan.before.stored.Weight) {
			return stage.cache.storage.fence(fmt.Errorf("%w: Edge Add recovery preimage changed", graphstore.ErrInvalidRow))
		}
		for _, row := range retained.sources {
			source := weightFromSource(row)
			bucket.values = append(bucket.values, source)
			bucket.changes.note(source, false)
		}
		// A single new Source can sort between old ones. An intervening edit
		// must observe the canonical slice as well as its original effective sum.
		bucket.needsSort = true
		bucket.flushLockedAt(now)
		if len(bucket.values) != retained.summary.Count || math.Float32bits(bucket.sum) != math.Float32bits(retained.summary.Weight) {
			return stage.cache.storage.fence(fmt.Errorf("%w: Edge Add recovery postimage changed", graphstore.ErrInvalidRow))
		}
		stage.cache.edges.mu.Lock()
		stage.cache.edges.tf[plan.tailID][plan.headID] = bucket
		stage.cache.edges.mu.Unlock()
		plan.after = bucket
	}
	stage.storedAppend = nil
	return nil
}
