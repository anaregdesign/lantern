package graphcache

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

type storedEdgeAppend[S comparable] struct {
	generation uint64
	key        graphstore.EdgeKey[S]
	header     graphstore.Edge
	id         graphstore.SourceID
	source     graphstore.Source
}

// A clean cold bucket has a certified retained sum. If every retained Source
// is live and the new Source sorts last, one float32 addition gives exactly
// the canonical fold. Other TTL or causal orderings use the full planner.
func (s *stagedEdgeAdd[S, T]) planStoredEdgeAppend(ctx context.Context, item EdgeItem[S], ts hlc.Timestamp, now time.Time) (err error) {
	c := s.cache
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.storage == nil {
		return errors.New("graphcache: committed Edge Add requires bound storage")
	}
	if err := c.StorageError(); err != nil {
		return err
	}
	if item.ContribID.IsZero() || !c.storage.sourceOrderVerified.Load() || !cache.IsLiveAt(item.Expiration, now) ||
		c.edgeAddEffectLocked(item.Tail, item.Head, item.ContribID, ts, now) != appendSource {
		return nil
	}
	before := c.edges.bucket(item.Tail, item.Head)
	if before == nil {
		return nil
	}
	before.mu.Lock()
	summary := before.stored
	ready := before.cold && !before.storedSummaryInvalid && summary.Count > 0 && cache.IsLiveAt(summary.Earliest, now)
	header := graphstore.Edge{HLC: before.lastHLC, LastOrdinal: before.lastOrdinal}
	before.mu.Unlock()
	if !ready {
		return nil
	}
	view, err := c.storage.db.Read()
	if err != nil {
		return c.storage.fence(err)
	}
	defer func() {
		if closeErr := view.Close(); closeErr != nil {
			err = c.storage.fence(errors.Join(err, closeErr))
		}
		if err != nil && !errors.Is(err, ctx.Err()) {
			err = c.storage.fence(err)
		}
	}()
	rows := c.storage.rows
	key := graphstore.EdgeKey[S]{Tail: item.Tail, Head: item.Head}
	current, found, err := rows.GetEdge(view.Snapshot, view.Generation, key)
	if err != nil {
		return err
	}
	if !found || current != header {
		return fmt.Errorf("%w: committed Edge Add header differs from its projection", graphstore.ErrInvalidRow)
	}
	id := graphstore.SourceID{ContribID: item.ContribID}
	old, found, err := rows.GetSource(view.Snapshot, view.Generation, key, id)
	if err != nil {
		return err
	}
	if found {
		if cache.IsLiveAt(old.Expiration, now) {
			s.results = EdgeAddOutcomes{{Effective: summary.Weight}}
			return nil
		}
		return nil
	}
	last, err := rows.SourceFollowsBucket(ctx, view, key, id, ts)
	if err != nil || !last {
		return err
	}
	tailID, headID, found := c.edges.lookupIDs(item.Tail, item.Head)
	if !found {
		return fmt.Errorf("%w: committed Edge Add dictionary drift", graphstore.ErrInvalidRow)
	}
	summary.AddSource(item.Weight, item.Expiration, true)
	s.plans = []*stagedEdgeAddPlan[S]{{
		key: EdgeKey[S](key), tailID: tailID, headID: headID,
		before: before, after: c.storage.projectStoredBucket(key, header, summary),
	}}
	s.storedAppend = &storedEdgeAppend[S]{
		generation: view.Generation, key: key, header: header, id: id,
		source: graphstore.Source{HLC: ts, Weight: item.Weight, Expiration: item.Expiration},
	}
	s.results = EdgeAddOutcomes{{Effective: summary.Weight, Accepted: true}}
	return nil
}

// The service publication gate keeps graph rows stable while Search may
// advance a service-only revision. Recheck the affected header and identity.
func (s *stagedEdgeAdd[S, T]) stageSourceAppend(rows *graphstore.Rows[S, T], snap *tarp.Snapshot, b graphstore.Writer, gen uint64) error {
	e := s.storedAppend
	if gen != e.generation {
		return fmt.Errorf("%w: Edge Add crossed a graph generation", graphstore.ErrInvalidRow)
	}
	current, found, err := rows.GetEdge(snap, gen, e.key)
	if err != nil {
		return err
	}
	if !found || current != e.header {
		return fmt.Errorf("%w: Edge Add header changed before publication", graphstore.ErrInvalidRow)
	}
	_, found, err = rows.GetSource(snap, gen, e.key, e.id)
	if err != nil {
		return err
	}
	if found {
		return fmt.Errorf("%w: Edge Add source changed before publication", graphstore.ErrInvalidRow)
	}
	return rows.ReplaceSource(b, gen, e.key, e.id, nil, &e.source)
}

// RetainStoredEdgeAppend keeps the admitted postimage in the applied graph
// when its WAL write definitely did not publish. The ordinary repair writer
// and any intervening peer edit then see the same Source and change journal.
// The caller must still own the stage and the service publication gate.
func (tx *EdgeAddTransaction[S, T]) RetainStoredEdgeAppend() error {
	if tx == nil || tx.closed || tx.stage.storedAppend == nil {
		return errStorageStageClosed
	}
	stage := tx.stage
	plan := stage.plans[0]
	now := stage.vertex.applicationTime
	bucket := cloneWeightForStaging(plan.before, now)
	if err := stage.cache.StorageError(); err != nil {
		return err
	}
	if bucket == nil || len(bucket.values) != plan.before.stored.Count ||
		math.Float32bits(bucket.sum) != math.Float32bits(plan.before.stored.Weight) {
		return stage.cache.storage.fence(fmt.Errorf("%w: Edge Add recovery preimage changed", graphstore.ErrInvalidRow))
	}
	appendPlan := stage.storedAppend
	source := weightValue{
		value: appendPlan.source.Weight, expiration: appendPlan.source.Expiration,
		hlc: appendPlan.source.HLC, contribID: appendPlan.id.ContribID,
	}
	bucket.values = append(bucket.values, source)
	bucket.changes.note(source, false)
	bucket.sum = stage.results[0].Effective
	bucket.noteExpirationLocked(source.expiration)
	stage.cache.edges.mu.Lock()
	stage.cache.edges.tf[plan.tailID][plan.headID] = bucket
	stage.cache.edges.mu.Unlock()
	plan.after = bucket
	stage.storedAppend = nil
	return nil
}
