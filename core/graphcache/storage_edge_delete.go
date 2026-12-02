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

type storedEdgeDeletes[S comparable] struct {
	generation uint64
	edits      map[EdgeKey[S]]graphstore.SourceRemoval[S]
}

// StorageEdgesPublished acknowledges a successful durable commit while the
// transaction still owns graph visibility. Only certified terminal edits can
// release endpoint descriptors.
func (tx *EdgeDeleteTransaction[S, T]) StorageEdgesPublished() {
	if tx == nil || tx.closed || !tx.stage.applied || tx.stage.undo.retiredEndpoints == nil {
		return
	}
	s := tx.stage
	for _, plan := range s.plans {
		if plan.before == nil || plan.after != nil {
			continue
		}
		for _, endpoint := range [...]S{plan.key.Tail, plan.key.Head} {
			if expiry, retired := s.cache.retireIsolatedStoredEndpointLocked(endpoint); retired {
				s.undo.retiredEndpoints = append(s.undo.retiredEndpoints, retiredEdgeEndpoint[S]{key: endpoint, expiration: expiry})
			}
		}
	}
}

func (s *stagedEdgeDelete[S, T]) planStoredDeletes(ctx context.Context, keys []EdgeKey[S], now time.Time) (err error) {
	c := s.cache
	if c.storage == nil {
		return errors.New("graphcache: committed Edge Delete requires bound storage")
	}
	if err := c.StorageError(); err != nil {
		return err
	}
	view, err := c.storage.db.Read()
	if err != nil {
		return c.storage.fence(err)
	}
	defer func() {
		err = errors.Join(err, view.Close())
		if err != nil && !errors.Is(err, ctx.Err()) {
			err = c.storage.fence(err)
		}
	}()
	s.stored = &storedEdgeDeletes[S]{generation: view.Generation, edits: make(map[EdgeKey[S]]graphstore.SourceRemoval[S])}
	// Only accepted keys need a projected bucket. Later occurrences see that
	// postimage, including a zero-sum bucket with surviving original IDs.
	accepted := make(map[EdgeKey[S]]bool)
	for i, key := range keys {
		if err := ctx.Err(); err != nil {
			return err
		}
		remains, seen := accepted[key]
		if seen {
			s.outcomes[i].Existed = remains
		} else {
			physical := graphstore.EdgeKey[S](key)
			decision, err := planCommittedEdgeDelete(ctx, c.storage.rows, view, physical, s.ts, now)
			if err != nil {
				return err
			}
			if !decision.accepted {
				continue
			}
			plan, err := s.planBucketLocked(key)
			if err != nil {
				return err
			}
			if decision.present != (plan.before != nil) || decision.present && !matchesStoredDeleteHeader(plan.before, decision.header) {
				return fmt.Errorf("%w: committed Edge differs from its projection", graphstore.ErrInvalidRow)
			}
			if decision.present {
				s.stored.edits[key] = decision.edit
				plan.after = projectStoredBucket(decision.edit.Header(), decision.edit.Remaining())
			}
			s.plans = append(s.plans, plan)
			s.outcomes[i].Existed = decision.present
			accepted[key] = plan.after != nil
		}
		s.outcomes[i].Accepted = true
		s.accepted = append(s.accepted, IndexedEdgeDelete[S]{Index: i, Key: key})
	}
	return ctx.Err()
}

type committedEdgeDelete[S comparable] struct {
	header            graphstore.Edge
	present, accepted bool
	edit              graphstore.SourceRemoval[S]
}

// The authoritative decision and source edit use only the pinned rows. The
// caller reflects the result in the existing RAM topology for its other users.
func planCommittedEdgeDelete[S comparable, T any](ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, key graphstore.EdgeKey[S], ts hlc.Timestamp, now time.Time) (committedEdgeDelete[S], error) {
	var plan committedEdgeDelete[S]
	header, present, err := rows.GetEdge(view.Snapshot, view.Generation, key)
	if err != nil {
		return plan, err
	}
	fk := graphstore.FloorKey[S]{Kind: graphstore.EdgeBarrier, Tail: key.Tail, Head: key.Head}
	barrier, _, err := rows.GetFloor(view.Snapshot, view.Generation, fk)
	if err != nil {
		return plan, err
	}
	fk.Kind = graphstore.EdgeTombstone
	tomb, _, err := rows.GetFloor(view.Snapshot, view.Generation, fk)
	if err != nil {
		return plan, err
	}
	state := causalState{watermark: header.HLC, hasWatermark: present, barrier: barrier.HLC, tombstone: tombstoneEntry{ts: tomb.HLC, expiration: tomb.Expiration}}
	plan.header, plan.present = header, present
	plan.accepted = state.transition(deleteWrite, ts, now) == installDelete
	if !plan.accepted || !present {
		return plan, nil
	}
	keep := func(id graphstore.SourceID, source graphstore.Source) bool {
		return id.ContribID != ([24]byte{}) && addWrite.admits(source.HLC, ts) && cache.IsLiveAt(source.Expiration, now)
	}
	plan.edit, err = rows.PlanSourceRemoval(ctx, view, key, header, graphstore.Edge{LastOrdinal: header.LastOrdinal}, now, keep)
	return plan, err
}

func (s *stagedEdgeDelete[S, T]) storeDeleteRows(ctx context.Context, rows *graphstore.Rows[S, T], snap *tarp.Snapshot, b graphstore.Writer, gen uint64) error {
	if gen != s.stored.generation {
		return fmt.Errorf("%w: Edge Delete crossed a graph generation", graphstore.ErrInvalidRow)
	}
	if err := s.cache.StorageError(); err != nil {
		return err
	}
	for _, plan := range s.plans {
		if err := ctx.Err(); err != nil {
			return err
		}
		key := plan.key
		if removal, ok := s.stored.edits[key]; ok {
			if err := rows.StageSourceRemoval(ctx, snap, b, gen, removal); err != nil {
				return err
			}
		}
		fk := graphstore.FloorKey[S]{Kind: graphstore.EdgeBarrier, Tail: key.Tail, Head: key.Head}
		if err := storeFloor(rows, b, gen, fk, tombstoneEntry{ts: s.cache.edgeCausalBarriers[key]}); err != nil {
			return err
		}
		fk.Kind = graphstore.EdgeTombstone
		if err := storeFloor(rows, b, gen, fk, s.cache.edgeTombstones[key]); err != nil {
			return err
		}
	}
	return ctx.Err()
}
