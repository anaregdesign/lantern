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
	generation     uint64
	edits          map[EdgeKey[S]]graphstore.SourceRemoval[S]
	retainedBefore map[EdgeKey[S]]bool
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
	view, err := c.storage.read()
	if err != nil {
		return c.storage.fence(err)
	}
	defer func() {
		if closeErr := view.Close(); closeErr != nil {
			err = errors.Join(err, c.storage.fence(closeErr))
		}
		if err != nil && !errors.Is(err, ctx.Err()) && !errors.Is(err, errStoredEdgeAddNeedsOwner) {
			err = c.storage.fence(err)
		}
	}()
	if err := c.storage.checkAppliedEdgeTombstoneCut(ctx, view); err != nil {
		return err
	}
	s.stored = &storedEdgeDeletes[S]{
		generation:     view.Generation,
		edits:          make(map[EdgeKey[S]]graphstore.SourceRemoval[S]),
		retainedBefore: make(map[EdgeKey[S]]bool),
	}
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
			decision, err := readCommittedEdgeDelete(ctx, c.storage.rows, view, physical, s.ts, now)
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
			preimage := c.appliedEdgePreimageLocked(key, plan.before)
			if preimage.kind == appliedEdgeOwnedAbsence {
				return errStoredEdgeAddNeedsOwner
			}
			if !preimage.agreesWithCommitted(decision.header, decision.present) {
				return fmt.Errorf("%w: committed Edge differs from its projection", graphstore.ErrInvalidRow)
			}
			state := decision.causal
			if c.appliedEdgeTombstoneWitness().Certified() {
				applied := c.edgeCausalStateLocked(key.Tail, key.Head)
				// An image normalized at its Snapshot application sample
				// can lack an elapsed floor awaiting physical cleanup.
				if !state.tombstone.expiration.After(now) && applied.tombstone.ts == (hlc.Timestamp{}) {
					state.tombstone = tombstoneEntry{}
				}
				if state.barrier != applied.barrier || !state.tombstone.matchesFloor(applied.tombstone.floor()) {
					return fmt.Errorf("%w: committed Edge floors differ from the applied union", graphstore.ErrInvalidRow)
				}
			}
			s.stored.retainedBefore[key] = state.hasEdgeCausalIdentity()
			if decision.present {
				keep := func(id graphstore.SourceID, source graphstore.Source) bool {
					return id.ContribID != ([24]byte{}) && addWrite.admits(source.HLC, s.ts) && cache.IsLiveAt(source.Expiration, now)
				}
				after := graphstore.Edge{LastOrdinal: decision.header.LastOrdinal}
				edit, err := c.storage.rows.PlanSourceRemoval(ctx, view, physical, decision.header, after, now, keep)
				if err != nil {
					return err
				}
				s.stored.edits[key] = edit
				plan.after = projectStoredBucket(edit.Header(), edit.Remaining())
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

type committedEdgeDelete struct {
	header            graphstore.Edge
	causal            causalState
	present, accepted bool
}

// Prove the header and causal decision before scanning any retained Sources.
// The caller must also match the applied topology on this view.
func readCommittedEdgeDelete[S comparable, T any](ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, key graphstore.EdgeKey[S], ts hlc.Timestamp, now time.Time) (committedEdgeDelete, error) {
	header, present, err := rows.GetEdge(view.Snapshot, view.Generation, key)
	if err != nil {
		return committedEdgeDelete{}, err
	}
	state, err := readStoredEdgeCausalState(ctx, rows, view, key, header)
	if err != nil {
		return committedEdgeDelete{}, err
	}
	state.hasWatermark = present
	return committedEdgeDelete{header: header, causal: state, present: present, accepted: state.transition(deleteWrite, ts, now) == installDelete}, nil
}

func (s *stagedEdgeDelete[S, T]) checkCausalCapacityLocked() error {
	if s.stored != nil && s.cache.appliedEdgeTombstoneWitness().Certified() {
		requested := 0
		for _, plan := range s.plans {
			retained, proven := s.stored.retainedBefore[plan.key]
			if !proven {
				return fmt.Errorf("%w: missing committed Edge causal membership", graphstore.ErrInvalidRow)
			}
			if !retained {
				requested++
			}
		}
		return s.cache.checkEdgeCausalGrowthLocked(requested)
	}
	accepted := make([]EdgeKey[S], len(s.plans))
	for i, plan := range s.plans {
		accepted[i] = plan.key
	}
	return s.cache.checkEdgeCausalCapacityLocked(accepted)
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
		floor, _ := s.cache.edgeTombstoneLocked(key)
		if err := storeFloor(rows, b, gen, fk, floor); err != nil {
			return err
		}
	}
	return ctx.Err()
}
