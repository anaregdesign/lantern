package graphcache

import (
	"context"
	"errors"
	"fmt"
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
